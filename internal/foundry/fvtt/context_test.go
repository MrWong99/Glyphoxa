package fvtt

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// gapContext is a context that notes how long the reader went without
// asking whether it has ended: the longest stretch of a Read that nothing
// could have interrupted.
type gapContext struct {
	context.Context
	mu      sync.Mutex
	last    time.Time
	longest time.Duration
	asked   int
}

func (g *gapContext) Err() error {
	g.mu.Lock()
	now := time.Now()
	if !g.last.IsZero() {
		g.longest = max(g.longest, now.Sub(g.last))
	}
	g.last = now
	g.asked++
	g.mu.Unlock()
	return g.Context.Err()
}

// many is n archive entries of the same data under numbered names.
func many(n int, pattern string, data []byte) []entry {
	entries := make([]entry, n)
	for i := range entries {
		entries[i] = entry{fmt.Sprintf(pattern, i), data}
	}
	return entries
}

// slowUploads are the uploads a Read takes longest over, one for every path
// through the reader. Each is a function, so that only one fixture is held
// at a time.
func slowUploads(t testing.TB) map[string]func() []File {
	t.Helper()
	// scale multiplies the fixtures for a full-scale run; light divides the
	// ones that are many small pieces for the race detector, under which
	// each piece takes ten times as long and proves the same.
	scale, light := 1, 1
	switch {
	case fullScale():
		scale = 4
	case raceEnabled:
		light = 8
	}
	journal := entry{"j.json", mustJSON(t, journalWithID("j", "J"))}
	zipped := func(entries []entry) []File {
		return []File{{Name: "w.zip", Data: zipOf(t, append(entries, journal)...)}}
	}
	nedb := func(lines, pad int) []byte {
		// One _id over and over: every line is validated and its head
		// decoded, and only the last one counts.
		line := `{"_id":"aaaaaaaaaaaaaaaa","name":"J","pages":[],"z":"` + strings.Repeat("z", pad) + `"}` + "\n"
		return []byte(strings.Repeat(line, lines))
	}
	large := []byte(`{"_id":"big","name":"B","pages":[],"z":` + filler(int(MaxDocumentBytes)-mib) + `}`)
	return map[string]func() []File{
		// A document at the size cap that is all brackets, nested as deep as
		// encoding/json goes, in a member the model steps over: the text that
		// is slowest to validate and to skip.
		"zip of deep documents": func() []File {
			unit := strings.Repeat("[", 9990) + strings.Repeat("]", 9990) + ","
			deep := []byte(`{"_id":"deep","name":"D","pages":[],"walls":[` + strings.Repeat(unit, (int(MaxDocumentBytes)-mib)/len(unit)) + `1]}`)
			return zipped(many(max(1, 2*scale/light), "d/%03d.json", deep))
		},
		"nedb of one id, zipped": func() []File {
			return zipped([]entry{{"w/data/journal.db", nedb(max(4, 30*scale/light), mib-64)}})
		},
		"nedb of one id, loose": func() []File {
			return []File{{Name: "journal.db", Data: nedb(max(4, 30*scale/light), mib-64)}}
		},
		"nedb of short lines": func() []File {
			return []File{{Name: "journal.db", Data: nedb(100_000*scale/light, 0)}}
		},
		// Documents that are all filler, at the size cap and many small.
		"zip of large documents": func() []File {
			return zipped(many(max(1, 2*scale/light), "d/%03d.json", large))
		},
		"zip of many documents": func() []File {
			doc := []byte(`{"_id":"s","name":"S","pages":[],"z":` + filler(16<<10) + `}`)
			return zipped(many(2000*scale/light, "d/%05d.json", doc))
		},
		"loose large document": func() []File {
			return []File{{Name: "big.json", Data: large}}
		},
		"leveldb": func() []File {
			docs := map[string]any{}
			for i := range max(3, 12*scale/light) {
				id := fmt.Sprintf("j%015d", i)
				docs["!journal!"+id] = obj{"_id": id, "name": "J", "pages": []any{}, "z": make([]obj, mib/3)}
			}
			return zipped(levelDB(t, "w/data/journal", true, docs))
		},
		// An archive index at both of its caps: opening it is one stretch.
		"archive at the entry limit": func() []File {
			lim := defaultLimits()
			nameLen := int(lim.directory)/lim.entries - centralHeaderLen - 8
			entries := make([]entry, lim.entries-200)
			for i := range entries {
				entries[i] = entry{name: fmt.Sprintf("a/%0*d.png", nameLen, i)}
			}
			return zipped(entries)
		},
		// A table whose every key has a block of its own: the index that
		// checkLevelDB walks and goleveldb loads is as long as the data.
		"leveldb of tiny blocks": func() []File {
			// 10 MiB of table, just under the cap on a database's entries,
			// which leaves no room to scale.
			return zipped(tinyBlockDB(t, "w/data/journal", (MaxDatabaseEntries-10_000)/light))
		},
		"leveldb log": func() []File {
			doc := map[string]any{"!journal!abc": obj{"_id": "abc", "name": "J", "pages": []any{}}}
			return zipped(logOnlyDB(t, "w/data/journal", int(defaultLimits().databaseLog>>20)-1, doc))
		},
	}
}

// TestReadContextDeadline: whatever a Read is busy with, it returns soon
// after its context ends, with the context's error and no World.
//
// What is asserted by default is free of the clock, because a clock on a
// busy machine proves nothing: every upload is read once with a context that
// ends after half the looks the whole Read takes at it, and must return at
// the very next look; and how often the reader looks is held against the
// work the upload is. The same uploads are then read under a real deadline
// of 20 ms, where only the shape of the answer is checked: a World and no
// error, or the deadline's error and no World, never anything in between.
//
// How long the reader went without a look, and how late it returned, are
// logged, and asserted only in a full-scale run (see timed), which is to be
// made on a machine that is doing nothing else.
func TestReadContextDeadline(t *testing.T) {
	const (
		deadline = 20 * time.Millisecond
		// within is how long after the deadline a Read may return, gap how
		// long it may go without consulting its context. The longest stretch
		// nothing interrupts is encoding/json validating one document at the
		// size cap: 35 ms when it is flat, 65 to 130 ms measured when it is
		// nested as deep as encoding/json goes.
		within = 250 * time.Millisecond
		gap    = 250 * time.Millisecond
	)
	for name, build := range slowUploads(t) {
		files := build()
		var work int
		for _, f := range files {
			work += len(f.Data)
		}

		// Up to three times, for the run a busy machine did not stretch.
		var (
			whole *gapContext
			full  time.Duration
		)
		for range 3 {
			whole = &gapContext{Context: context.Background()}
			start := time.Now()
			_, err := ReadContext(whole, files)
			full = time.Since(start)
			if err != nil {
				t.Errorf("%s: err = %v without a deadline", name, err)
			}
			if !timed() || whole.longest <= gap {
				break
			}
		}
		if timed() && whole.longest > gap {
			t.Errorf("%s: the context was not consulted for %v, want at most %v", name, whole.longest, gap)
		}
		// Every fixture is megabytes of work at the least, whatever it
		// deflates to; a reader that looked a handful of times has a loop
		// that does not look at all.
		if whole.asked < 20 {
			t.Errorf("%s: the context was consulted %d times over %d bytes of upload, want at least 20", name, whole.asked, work)
		}

		// Ended halfway, by the count of looks: no clock involved.
		half := &countdownContext{Context: context.Background(), left: whole.asked / 2}
		if w, err := ReadContext(half, files); !errors.Is(err, context.Canceled) || w != nil {
			t.Errorf("%s: ended at the %d. look of %d: err = %v (world %v), want context.Canceled and no world", name, whole.asked/2+1, whole.asked, err, w != nil)
		}
		if half.after > 1 {
			t.Errorf("%s: ended at the %d. look of %d: the reader looked %d more times before returning", name, whole.asked/2+1, whole.asked, half.after)
		}

		// Under a real deadline, the best of five: a busy machine can delay
		// any one of them.
		late, runs := time.Duration(-1), 1
		if timed() {
			runs = 5
		}
		for range runs {
			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			start := time.Now()
			w, err := ReadContext(ctx, files)
			took := time.Since(start)
			cancel()
			if err == nil {
				// It was done before the deadline fell, or as it fell: the
				// last look a Read takes is before it returns, not after.
				if w == nil {
					t.Fatalf("%s: neither a world nor an error after %v", name, took)
				}
				continue
			}
			if !errors.Is(err, context.DeadlineExceeded) || w != nil {
				t.Fatalf("%s: err = %v (world %v) after %v, want context.DeadlineExceeded and no world", name, err, w != nil, took)
			}
			if late < 0 || took < late {
				late = took
			}
			if late <= within {
				break
			}
		}
		stopped := "beat the deadline"
		if late >= 0 {
			stopped = fmt.Sprintf("stopped after %v", late.Round(100*time.Microsecond))
		}
		t.Logf("%-26s %8v in full, consulted %5d times, longest stretch %8v; under a %v deadline: %s",
			name, full.Round(time.Millisecond), whole.asked, whole.longest.Round(100*time.Microsecond), deadline, stopped)
		if !timed() {
			continue
		}
		if late > deadline+within {
			t.Errorf("%s: returned %v after the start under a %v deadline, want within %v of it", name, late, deadline, within)
		}
		if full > 4*deadline && late < 0 {
			t.Errorf("%s: takes %v but was never stopped by the deadline", name, full)
		}
	}
}

// TestReadContextCanceled: a context that has ended already stops the Read
// before it starts, and Read itself is ReadContext without one.
func TestReadContextCanceled(t *testing.T) {
	t.Parallel()
	files := []File{{Name: "j.json", Data: mustJSON(t, journalWithID("j", "J"))}}
	ctx, cancel := context.WithCancel(context.Background())
	if w, err := ReadContext(ctx, files); err != nil || len(w.Journals) != 1 {
		t.Fatalf("live context: err = %v", err)
	}
	cancel()
	w, err := ReadContext(ctx, files)
	if !errors.Is(err, context.Canceled) || w != nil {
		t.Errorf("canceled context: err = %v (world %v), want context.Canceled and no world", err, w != nil)
	}
	if errors.Is(err, ErrTooLarge) || errors.Is(err, ErrNoDocuments) {
		t.Errorf("canceled context: err = %v also reads as an error about the upload", err)
	}
	if w, err := Read(files); err != nil || len(w.Journals) != 1 {
		t.Errorf("Read: err = %v", err)
	}
}

// TestReadContextStopsEveryLoop cancels after the context was consulted n
// times, for every n a Read gets to: wherever the reader is then, the next
// thing it does is return the context's error.
func TestReadContextStopsEveryLoop(t *testing.T) {
	t.Parallel()
	docs := map[string]any{}
	for i := range 40 {
		id := fmt.Sprintf("j%015d", i)
		docs["!journal!"+id] = obj{"_id": id, "name": "J", "pages": []string{"p"}}
		docs["!journal.pages!"+id+".p"] = obj{"_id": "p", "name": "P", "text": obj{"content": strings.Repeat("x", 4<<10)}}
	}
	entries := levelDB(t, "w/data/journal", true, docs)
	entries = append(entries, entry{"w/data/actors.db", []byte(strings.Repeat(`{"_id":"a","name":"A","type":"npc","prototypeToken":{}}`+"\n", 3000))})
	entries = append(entries, many(30, "d/%02d.json", mustJSON(t, obj{"name": "J", "pages": []any{}, "z": strings.Repeat("z", 8<<10)}))...)
	// Large enough for the decoder to report its work from inside them.
	entries = append(entries, many(4, "z/%02d.json", mustJSON(t, obj{"name": "J", "pages": []any{}, "walls": make([]obj, 40<<10), "z": strings.Repeat("z", 40<<10)}))...)
	files := []File{{Name: "w.zip", Data: zipOf(t, entries...)}, {Name: "scenes.db", Data: []byte(strings.Repeat(`{"_id":"s","name":"S"}`+"\n", 3000))}}

	whole := &gapContext{Context: context.Background()}
	if _, err := ReadContext(whole, files); err != nil {
		t.Fatal(err)
	}
	if whole.asked < 50 {
		t.Fatalf("the context was consulted %d times over the whole Read, want every loop to", whole.asked)
	}
	stride := 1
	if raceEnabled {
		stride = 5
	}
	for n := 0; n < whole.asked; n += stride {
		ctx := &countdownContext{Context: context.Background(), left: n}
		w, err := ReadContext(ctx, files)
		if !errors.Is(err, context.Canceled) || w != nil {
			t.Fatalf("ended at the %d. look: err = %v (world %v), want context.Canceled and no world", n+1, err, w != nil)
		}
		if ctx.after > 1 {
			t.Fatalf("ended at the %d. look: the reader looked %d more times before returning", n+1, ctx.after)
		}
	}
}

// countdownContext ends when it has been asked left times.
type countdownContext struct {
	context.Context
	left  int
	after int
}

func (c *countdownContext) Err() error {
	if c.left > 0 {
		c.left--
		return nil
	}
	c.after++
	return context.Canceled
}

// TestReaderPacesTheCollector: with the collector's own pacing switched off,
// which is what a large live heap amounts to, the reader's garbage must
// still not pile up. Every path that drops memory in bulk is read with only
// the reader's pacer left to ask for collections.
func TestReaderPacesTheCollector(t *testing.T) {
	uploads := slowUploads(t)
	for name, limit := range map[string]uint64{
		// gcPace of garbage, the piece being worked on and the next one
		// arriving: a document of 16 MiB and its successor, a database with
		// its log replayed.
		"zip of large documents": 64,
		"zip of deep documents":  64,
		"zip of many documents":  40,
		"nedb of one id, zipped": 40,
		"leveldb":                72,
		// The table (10 MiB), its index twice (goleveldb's copy and the one
		// checkLevelDB walked) and the pace.
		"leveldb of tiny blocks": 88,
		"leveldb log":            48,
	} {
		files := uploads[name]()
		runtime.GC()
		old := debug.SetGCPercent(-1)
		r := newReader(defaultLimits())
		var err error
		peak := peakHeap(t, func() { err = r.readAll(files) })
		debug.SetGCPercent(old)
		if err != nil {
			t.Errorf("%s: err = %v", name, err)
		}
		t.Logf("%s: %d collections asked for", name, r.pacer.forced)
		checkPeak(t, name+", collector off", peak, limit)
	}
}

// emptyDynamicBlocks builds a raw deflate stream of at least padding bytes of
// back-to-back empty dynamic Huffman blocks followed by a final stored block
// holding content. Each dynamic block emits zero bytes while forcing
// compress/flate to rebuild a 15-bit Huffman link table on every block
// (~36 KiB allocated per ~36 compressed bytes, roughly 980×).
func emptyDynamicBlocks(padding int, content []byte) []byte {
	var out []byte
	var cur uint64
	nbits := uint(0)
	write := func(val uint64, n uint) {
		cur |= val << nbits
		nbits += n
		for nbits >= 8 {
			out = append(out, byte(cur))
			cur >>= 8
			nbits -= 8
		}
	}

	// Build a complete lit/len tree with max length 15 that forces 128 link
	// tables of 64 uint32 entries in compress/flate (32 KiB + slice headers):
	//   1 code of len 1 (sym 256, EOB)   = 1/2
	//   1 code of len 2 (sym 0)          = 1/4
	//   255 codes of len 10 (sym 1..255) = 255/1024
	//   1 code each of len 11..14        = 1/2048 + 1/4096 + 1/8192 + 1/16384
	//   2 codes of len 15                = 2/32768
	//   Total: 263 symbols (HLIT = 6).
	// Put EOB at sym 256 (len 1), and the 11..15 tail at sym 257..262 so syms
	// 1..255 are one contiguous run of length 10 compressed with clen 16.
	//
	// Code-length alphabet (all lengths <= 6 so each fits in 3 bits):
	//   sym 16: len 1 (code 0)      [1/2]
	//   sym 10: len 2 (code 10)     [1/4]
	//   sym 1:  len 4 (code 1100)   [1/16]
	//   sym 2:  len 4 (code 1101)   [1/16]
	//   sym 11: len 5 (code 11100)  [1/32]
	//   sym 12: len 5 (code 11101)  [1/32]
	//   sym 13: len 5 (code 11110)  [1/32]
	//   sym 14: len 6 (code 111110) [1/64]
	//   sym 15: len 6 (code 111111) [1/64]
	// RFC 1951 code-length order:
	clOrder := [19]int{16, 17, 18, 0, 8, 7, 9, 6, 10, 5, 11, 4, 12, 3, 13, 2, 14, 1, 15}
	clLen := [19]int{16: 1, 10: 2, 1: 4, 2: 4, 11: 5, 12: 5, 13: 5, 14: 6, 15: 6}
	// Canonical codes reversed LSB-first for deflate bit writing:
	rev := func(code uint64, n uint) uint64 {
		var r uint64
		for i := range n {
			r |= ((code >> (n - 1 - i)) & 1) << i
		}
		return r
	}
	writeSym := func(code uint64, n uint) { write(rev(code, n), n) }

	for len(out) < padding {
		write(0, 1)  // BFINAL = 0
		write(2, 2)  // BTYPE = dynamic
		write(6, 5)  // HLIT = 6 (263 lit/len codes: 0..262)
		write(0, 5)  // HDIST = 0 (1 dist code)
		write(15, 4) // HCLEN = 15 (19 clen codes)
		for _, sym := range clOrder {
			write(uint64(clLen[sym]), 3)
		}
		// sym 0: len 2 (code 1101)
		writeSym(0b1101, 4)
		// sym 1..255: 255 × len 10 = one sym 10 + 42×6 + 2 = 255
		writeSym(0b10, 2) // 1 × 10
		for range 42 {
			writeSym(0, 1) // clen 16: repeat prev
			write(3, 2)    // 3 + 3 = 6 times (42*6 = 252)
		}
		// 2 more tens (total 1 + 252 + 2 = 255):
		writeSym(0b10, 2)
		writeSym(0b10, 2)
		// sym 256 (EOB): len 1 (code 1100)
		writeSym(0b1100, 4)
		// sym 257..262: 11, 12, 13, 14, 15, 15
		writeSym(0b11100, 5)
		writeSym(0b11101, 5)
		writeSym(0b11110, 5)
		writeSym(0b111110, 6)
		writeSym(0b111111, 6)
		writeSym(0b111111, 6)
		// dist sym 0: len 1 (code 1100)
		writeSym(0b1100, 4)
		// Block data: EOB (sym 256 has len 1, canonical code 0).
		write(0, 1)
	}

	// Final stored block: write BFINAL=1, BTYPE=00, then byte-align before
	// LEN/NLEN and content.
	write(1, 3)
	if nbits > 0 {
		out = append(out, byte(cur))
	}
	out = append(out, byte(len(content)), byte(len(content)>>8), byte(^len(content)), byte(^len(content)>>8))
	out = append(out, content...)
	return out
}

// TestAssetInflationPacesTheCollector: with the collector's own pacing
// switched off, inflating an image asset whose deflate stream is back-to-back
// empty dynamic blocks must still stay bounded by the asset pacer (#744).
// Not parallel: it switches off GC pacing and measures the process heap.
func TestAssetInflationPacesTheCollector(t *testing.T) {
	const padding = 256 << 10
	doc := mustJSON(t, journalWithID("j", "J"))
	img := []byte("png")
	data := zipOfRaw(t,
		rawEntry{"w/j.json", emptyBlocks(0, doc), doc},
		rawEntry{"w/a.png", emptyDynamicBlocks(padding, img), img},
	)
	w, err := Read([]File{{Name: "w.zip", Data: data}})
	if err != nil {
		t.Fatal(err)
	}

	var got []byte
	var ok bool
	runtime.GC()
	old := debug.SetGCPercent(-1)
	peak := peakHeap(t, func() { got, ok = w.Asset("a.png") })
	debug.SetGCPercent(old)
	if !ok || string(got) != "png" {
		t.Fatalf("a.png = %q, %v", got, ok)
	}
	// gcPace (16 MiB) + at most ~4.6 MiB allocated between two 4 KiB polls +
	// headroom. Without assetPollEvery this peaked at ~143 MiB; without
	// pacer.tick() at read.go:425 it peaks at ~291 MiB.
	checkPeak(t, "empty dynamic blocks asset, collector off", peak, 32)
}

// tinyBlockDB writes a compacted LevelDB database of keys values, one table
// block to each, and one journal among them.
func tinyBlockDB(t testing.TB, dir string, keys int) []entry {
	t.Helper()
	tmp := t.TempDir()
	db, err := leveldb.OpenFile(tmp, &opt.Options{BlockSize: 1, CompactionTableSize: 1 << 30, WriteBuffer: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	batch := new(leveldb.Batch)
	batch.Put([]byte("!journal!abc"), mustJSON(t, obj{"_id": "abc", "name": "J", "pages": []any{}}))
	for i := range keys {
		batch.Put([]byte(fmt.Sprintf("zzz%07d", i)), []byte("1"))
	}
	if err := db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.CompactRange(util.Range{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return levelFiles(t, tmp, dir)
}

// TestDecoderConsultsTheContext: stepping over the parts of a document the
// model does not keep is work the context can end. One document of four
// megabytes, nearly all of it a member that is skipped, used to be two
// stretches nothing could interrupt (the validation and the decode); the
// decode now looks at the context as it goes. Counted in looks, not in time.
func TestDecoderConsultsTheContext(t *testing.T) {
	t.Parallel()
	const size = 4 << 20
	for name, skipped := range map[string]string{
		"an array of objects": filler(size),
		"nested arrays":       strings.Repeat("[", 5000) + filler(size) + strings.Repeat("]", 5000),
		"an object":           `{"a":` + filler(size) + `}`,
	} {
		doc := []byte(`{"_id":"big","name":"B","pages":[],"walls":` + skipped + `}`)
		for where, files := range map[string][]File{
			"loose":    {{Name: "big.json", Data: doc}},
			"zipped":   {{Name: "w.zip", Data: zipOf(t, entry{"big.json", doc})}},
			"nedb":     {{Name: "journal.db", Data: append(doc, '\n')}},
			"nedb zip": {{Name: "w.zip", Data: zipOf(t, entry{"w/data/journal.db", append(doc, '\n')})}},
		} {
			whole := &gapContext{Context: context.Background()}
			w, err := ReadContext(whole, files)
			if err != nil || len(w.Journals) != 1 {
				t.Errorf("%s, %s: err = %v", name, where, err)
				continue
			}
			// One look for every pollEvery bytes stepped over, give or take
			// what the reader looks around the document.
			if want := len(skipped) / pollEvery / 2; whole.asked < want {
				t.Errorf("%s, %s: the context was consulted %d times over a document of %d bytes, want at least %d", name, where, whole.asked, len(doc), want)
			}
			// Ended in the middle of the decode: no document comes of it.
			for _, at := range []int{whole.asked / 2, whole.asked * 3 / 4, whole.asked - 2} {
				ctx := &countdownContext{Context: context.Background(), left: at}
				w, err := ReadContext(ctx, files)
				if !errors.Is(err, context.Canceled) || w != nil {
					t.Errorf("%s, %s: ended at the %d. look of %d: err = %v (world %v), want context.Canceled and no world", name, where, at+1, whole.asked, err, w != nil)
				}
				if ctx.after > 1 {
					t.Errorf("%s, %s: ended at the %d. look of %d: the reader looked %d more times before returning", name, where, at+1, whole.asked, ctx.after)
				}
			}
		}
	}
}

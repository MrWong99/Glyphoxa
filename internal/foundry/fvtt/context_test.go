package fvtt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
		// As much YAML as an upload may hold, of the text yaml.v3 is slowest
		// on, and one document nested as deep as yaml.v3 goes.
		"yaml": func() []File {
			lim := defaultLimits()
			doc := yamlUnit{"zz: {", "-,"}.admitted(lim)
			deep := []byte("name: x\npages: []\nzz: " + strings.Repeat("[", 9000) + strings.Repeat("]", 9000) + "\nyy: " + strings.Repeat("b ", 100<<10) + "\n")
			n := (int(lim.yamlTotal) - len(deep)) / len(doc) / light
			return zipped(append(many(n, "y/y%03d.yml", doc), entry{"y/deep.yml", deep}))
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
			// 21 MiB of table; the directory's cap leaves no room to scale.
			return zipped(tinyBlockDB(t, "w/data/journal", 400_000/light))
		},
		"leveldb log": func() []File {
			doc := map[string]any{"!journal!abc": obj{"_id": "abc", "name": "J", "pages": []any{}}}
			return zipped(logOnlyDB(t, "w/data/journal", int(defaultLimits().databaseLog>>20)-1, doc))
		},
	}
}

// TestReadContextDeadline: whatever a Read is busy with, it returns soon
// after its context ends, with the context's error and no World. The
// longest stretch between two looks at the context is what "soon" is made
// of, so that is measured too, on a Read that runs to its end.
func TestReadContextDeadline(t *testing.T) {
	// How long after a 20 ms deadline a Read may return, and how long it may
	// go without consulting its context. The race detector slows the
	// uninterruptible pieces (one inflate chunk, one validation) tenfold,
	// and a CI runner is no stopwatch.
	const deadline = 20 * time.Millisecond
	within, gap := 150*time.Millisecond, 100*time.Millisecond
	if !timed() {
		within, gap = 1500*time.Millisecond, time.Second
	}
	for name, build := range slowUploads(t) {
		files := build()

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
			if whole.longest <= gap {
				break
			}
		}
		if whole.longest > gap {
			t.Errorf("%s: the context was not consulted for %v, want at most %v", name, whole.longest, gap)
		}

		// The best of five: a busy machine can delay any one of them.
		late := time.Duration(-1)
		for range 5 {
			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			start := time.Now()
			w, err := ReadContext(ctx, files)
			took := time.Since(start)
			cancel()
			if took < deadline {
				// Faster than the deadline on this machine: nothing to stop.
				if err != nil {
					t.Errorf("%s: err = %v from a Read that beat its deadline", name, err)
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
		if late > within {
			t.Errorf("%s: returned %v after a %v deadline, want within %v", name, late, deadline, within)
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
	entries = append(entries, many(30, "y/%02d.yml", []byte("name: Y\npages: []\nz: "+strings.Repeat("y", 8<<10)+"\n"))...)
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
		// arriving: a document of 16 MiB and its successor, a YAML parse of
		// 21 MiB, a database with its log replayed.
		"yaml":                   72,
		"zip of large documents": 64,
		"zip of many documents":  40,
		"nedb of one id, zipped": 40,
		"leveldb":                72,
		// The table (21 MiB), its index twice (goleveldb's copy and the one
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
	files, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	var out []entry
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(tmp, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, entry{dir + "/" + f.Name(), data})
	}
	return out
}

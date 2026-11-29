package fvtt

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strings"
	"testing"

	"github.com/syndtr/goleveldb/leveldb/journal"
)

// emptyBlocks is a raw deflate stream of padding bytes of empty stored
// blocks followed by content: megabytes that inflate to a few bytes, which
// is work nothing that counts the output can see.
func emptyBlocks(padding int, content []byte) []byte {
	const empty = "\x00\x00\x00\xff\xff" // not final, stored, zero bytes long
	var buf bytes.Buffer
	buf.WriteString(strings.Repeat(empty, padding/len(empty)))
	buf.WriteByte(1) // final, stored
	_ = binary.Write(&buf, binary.LittleEndian, uint16(len(content)))
	_ = binary.Write(&buf, binary.LittleEndian, ^uint16(len(content)))
	buf.Write(content)
	return buf.Bytes()
}

// rawEntry is an archive entry given as its deflate stream.
type rawEntry struct {
	name    string
	stream  []byte
	content []byte
}

func zipOfRaw(t testing.TB, entries ...rawEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		w, err := zw.CreateRaw(&zip.FileHeader{
			Name: e.name, Method: zip.Deflate, CRC32: crc32.ChecksumIEEE(e.content),
			CompressedSize64: uint64(len(e.stream)), UncompressedSize64: uint64(len(e.content)),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(e.stream); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestEmptyBlocksInflateAsWritten: the fixture is a stream any inflater
// accepts, so what the tests below refuse is its cost and not its form.
func TestEmptyBlocksInflateAsWritten(t *testing.T) {
	t.Parallel()
	got, err := io.ReadAll(flate.NewReader(bytes.NewReader(emptyBlocks(1<<16, []byte("{}")))))
	if err != nil || string(got) != "{}" {
		t.Fatalf("inflated %q, %v", got, err)
	}
}

// lookContext is a context that ends after a number of looks at it, and
// tells a hook of every look.
type lookContext struct {
	context.Context
	looks, end int
	look       func(ended bool)
}

func (c *lookContext) Err() error {
	c.looks++
	ended := c.end > 0 && c.looks >= c.end
	if c.look != nil {
		c.look(ended)
	}
	if ended {
		return context.Canceled
	}
	return nil
}

// meterStride is the most compressed bytes that may be read between two
// looks at the context: pollEvery, and the piece the inflater reads at once.
const meterStride = pollEvery + 8<<10

// TestCompressedBytesArePolled: an entry of empty deflate blocks is megabytes
// of work that yields two bytes. The reader used to charge and poll by what
// came out, so it never looked at its context while such an entry inflated
// (3.4 s for 60 MiB). It now looks every pollEvery compressed bytes, and a
// context that ends stops the entry within one such stride: counted in
// bytes, not in time.
func TestCompressedBytesArePolled(t *testing.T) {
	t.Parallel()
	const padding = 4 << 20
	doc := mustJSON(t, journalWithID("j", "J"))
	for _, name := range []string{"w/j.json", "w/data/journal.db", "w/data/journal/CURRENT"} {
		data := zipOfRaw(t, rawEntry{name, emptyBlocks(padding, doc), doc})
		files := []File{{Name: "w.zip", Data: data}}

		// Unhurried, the context is consulted as often as the compressed
		// bytes ask for.
		whole := &lookContext{Context: context.Background()}
		r := newReader(defaultLimits())
		r.ctx = whole
		if err := r.readAll(files); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if want := padding / meterStride; whole.looks < want {
			t.Errorf("%s: the context was consulted %d times over %d compressed bytes, want at least %d", name, whole.looks, padding, want)
		}

		// Ended a quarter of the way, the Read stops within one stride.
		r = newReader(defaultLimits())
		var before, at int64
		half := &lookContext{Context: context.Background(), end: whole.looks / 4}
		half.look = func(ended bool) {
			if r.meter == nil {
				return
			}
			if ended && at == 0 {
				at = r.meter.read
			} else if !ended {
				before = r.meter.read
			}
		}
		r.ctx = half
		err := r.readAll(files)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%s: err = %v, want the context's", name, err)
		}
		if at-before > meterStride || r.meter.read-at > meterStride {
			t.Errorf("%s: %d compressed bytes between the last two looks and %d after the context ended, want at most %d",
				name, at-before, r.meter.read-at, meterStride)
		}
		if r.meter.read > padding*3/4 {
			t.Errorf("%s: %d compressed bytes read of %d: the Read did not stop early", name, r.meter.read, padding)
		}
	}
}

// TestAssetsAreMetered: an asset is inflated after the Read, by the
// converter, through the same meter. Once the context the World was read
// under has ended, an asset is not there, and finding that out costs one
// stride of compressed bytes; and however often assets are asked for, no
// more compressed bytes are read than the archive's allowance.
func TestAssetsAreMetered(t *testing.T) {
	t.Parallel()
	const padding = 2 << 20
	doc := mustJSON(t, journalWithID("j", "J"))
	img := []byte("png")
	data := zipOfRaw(t,
		rawEntry{"w/j.json", emptyBlocks(0, doc), doc},
		rawEntry{"w/a.png", emptyBlocks(padding, img), img},
		rawEntry{"w/b.png", emptyBlocks(padding, img), img},
	)
	read := func(ctx context.Context) (*World, *meteredSource) {
		r := newReader(defaultLimits())
		r.ctx = ctx
		if err := r.readAll([]File{{Name: "w.zip", Data: data}}); err != nil {
			t.Fatal(err)
		}
		w, err := r.finish()
		if err != nil {
			t.Fatal(err)
		}
		return w, r.meter
	}

	ctx, cancel := context.WithCancel(context.Background())
	w, meter := read(ctx)
	if got, ok := w.Asset("a.png"); !ok || string(got) != "png" {
		t.Fatalf("a.png = %q, %v", got, ok)
	}
	cancel()
	at := meter.read
	if _, ok := w.Asset("b.png"); ok {
		t.Error("b.png was inflated after the context had ended")
	}
	if spent := meter.read - at; spent > meterStride {
		t.Errorf("%d compressed bytes read after the context had ended, want at most %d", spent, meterStride)
	}

	// Alternating between two assets inflates each anew every time. Their
	// declared sizes are three bytes, so the allowance of inflated bytes
	// never ends it; the allowance of compressed bytes does.
	w, meter = read(context.Background())
	budget := int64(meterFactor*len(data) + meterSlack)
	served := 0
	for i := range 40 {
		if _, ok := w.Asset(fmt.Sprintf("%c.png", 'a'+i%2)); ok {
			served++
		}
	}
	if meter.read > budget+meterStride {
		t.Errorf("%d compressed bytes read, want at most the allowance of %d", meter.read, budget)
	}
	if served == 0 || served > 2*meterFactor+1 {
		t.Errorf("%d of 40 lookups served, want some and no more than the allowance covers", served)
	}
}

// TestOverlappingEntriesAreRefused: two directory records over the same
// compressed bytes are one stream to store and two to inflate, and nineteen
// thousand of them over 200 KiB were minutes of work in a megabyte. No tool
// writes such an archive. It is refused from the records alone: nothing is
// inflated.
func TestOverlappingEntriesAreRefused(t *testing.T) {
	t.Parallel()
	doc := mustJSON(t, journalWithID("j", "J"))
	honest := zipOf(t, entry{"a.json", doc}, entry{"b.json", doc})
	if _, err := Read([]File{{Name: "w.zip", Data: honest}}); err != nil {
		t.Fatalf("the honest archive: %v", err)
	}
	// Point the second record at the first entry: same bytes, same checksum.
	bomb := bytes.Clone(honest)
	first := bytes.Index(bomb, centralHeaderSignature)
	second := first + 4 + bytes.Index(bomb[first+4:], centralHeaderSignature)
	const localOffset = 42
	copy(bomb[second+localOffset:second+localOffset+4], bomb[first+localOffset:first+localOffset+4])
	zr, err := zip.NewReader(bytes.NewReader(bomb), int64(len(bomb)))
	if err != nil || len(zr.File) != 2 {
		t.Fatalf("the fixture is no archive of two entries: %v", err)
	}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("the fixture: %v", err)
		}
		if got, err := io.ReadAll(rc); err != nil || !bytes.Equal(got, doc) {
			t.Fatalf("the fixture: entry %s does not inflate: %v", f.Name, err)
		}
	}
	r := newReader(defaultLimits())
	if err := r.readAll([]File{{Name: "w.zip", Data: bomb}}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
	if r.inflated != 0 {
		t.Errorf("%d bytes were inflated before the archive was refused", r.inflated)
	}

	// Entries that merely touch do not overlap, and empty ones have no bytes
	// to share.
	if overlapping(zr.File[:1]) || !overlapping(zr.File) {
		t.Error("overlapping: wrong on the fixture")
	}
}

// TestOverlongNeDBLineRefusesTheUpload: a NeDB line over the document cap
// was passed over, which let the line before it stand: the journal as it was
// before the GM hid it, or before it was deleted. Which document a line
// belongs to cannot be told without reading it, so the upload is refused.
func TestOverlongNeDBLineRefusesTheUpload(t *testing.T) {
	t.Parallel()
	lim := smallLimits() // one document: 16 KiB
	pad := strings.Repeat("x", 17<<10)
	old := `{"_id":"jHist00000000001","name":"Old name","content":"<p>old</p>","permission":{"default":2}}`
	other := `{"_id":"jSeen00000000001","name":"Seen","content":"<p>x</p>","permission":{"default":2}}`
	for name, last := range map[string]string{
		"hidden since":  `{"_id":"jHist00000000001","name":"New","content":"` + pad + `","permission":{"default":0}}`,
		"deleted since": `{"_id":"jHist00000000001","$$deleted":true,"pad":"` + pad + `"}`,
	} {
		for _, tail := range []string{"\n", "", "\n" + other + "\n"} {
			data := []byte(old + "\n" + last + tail)
			for kind, files := range map[string][]File{
				"zipped": {{Name: "w.zip", Data: zipOf(t, entry{"w/data/journal.db", data})}},
				"loose":  {{Name: "journal.db", Data: data}},
			} {
				if w, err := readWith(files, lim); !errors.Is(err, ErrTooLarge) || w != nil {
					t.Errorf("%s, %s, tail %q: Read = %v, %v, want ErrTooLarge", name, kind, tail, w, err)
				}
			}
		}
	}
	// A line of exactly the cap is read.
	fits := `{"_id":"jHist00000000001","name":"New","content":"","permission":{"default":0}}`
	fits = strings.Replace(fits, `"content":""`, `"content":"`+strings.Repeat("x", int(lim.document)-len(fits))+`"`, 1)
	w, err := readWith([]File{{Name: "journal.db", Data: []byte(old + "\n" + fits + "\n")}}, lim)
	if err != nil || len(w.Journals) != 1 || w.Journals[0].Name != "New" {
		t.Fatalf("a line of the cap's size: %v, %+v", err, w)
	}
}

// TestDatabaseEntriesAreCapped: goleveldb replays a log into a memtable and
// skips hidden versions inside one call, at a cost per entry that cannot be
// interrupted or paced from here. So a directory's entries are counted, in
// its logs and in its tables, and one entry over the cap refuses the upload
// before the database is opened.
func TestDatabaseEntriesAreCapped(t *testing.T) {
	t.Parallel()
	lim := smallLimits()
	lim.expanded, lim.database, lim.databaseLog = 16<<20, 4<<20, 4<<20
	lim.databaseEntries = 1000
	puts := func(n int) [][2]string {
		out := [][2]string{{"!journal!abc", string(mustJSON(t, obj{"_id": "abc", "name": "J", "pages": []any{}}))}}
		for i := 1; i < n; i++ {
			out = append(out, [2]string{fmt.Sprintf("zzz%07d", i), "1"})
		}
		return out
	}
	for _, compact := range []bool{false, true} {
		at := levelDBRaw(t, "w/data/journal", compact, puts(lim.databaseEntries)...)
		w, err := readWith([]File{{Name: "w.zip", Data: zipOf(t, at...)}}, lim)
		if err != nil || len(w.Journals) != 1 {
			t.Fatalf("compact %v, at the cap: %v", compact, err)
		}
		over := levelDBRaw(t, "w/data/journal", compact, puts(lim.databaseEntries+1)...)
		if _, err := readWith([]File{{Name: "w.zip", Data: zipOf(t, over...)}}, lim); !errors.Is(err, ErrTooLarge) {
			t.Errorf("compact %v, one over the cap: err = %v, want ErrTooLarge", compact, err)
		}
	}

	// The count is taken by the check that runs before the database is
	// opened, and versions of one key count each: 1,001 puts of one key in a
	// log are 1,001 entries.
	var log bytes.Buffer
	jw := journal.NewWriter(&log)
	for seq := range lim.databaseEntries + 1 {
		batch := make([]byte, 0, 32)
		batch = binary.LittleEndian.AppendUint64(batch, uint64(seq+1))
		batch = binary.LittleEndian.AppendUint32(batch, 1)
		batch = append(batch, batchPut, 1, 'k', 1, 'v')
		w, err := jw.Next()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(batch); err != nil {
			t.Fatal(err)
		}
	}
	if err := jw.Close(); err != nil {
		t.Fatal(err)
	}
	c := &levelCheck{entries: lim.databaseEntries, item: func(int) error { return nil }}
	if err := c.log(log.Bytes()); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a log of %d versions of one key: err = %v, want ErrTooLarge", lim.databaseEntries+1, err)
	}
	c = &levelCheck{entries: lim.databaseEntries + 1, item: func(int) error { return nil }}
	if err := c.log(log.Bytes()); err != nil {
		t.Errorf("the same log under a cap one higher: %v", err)
	}
}

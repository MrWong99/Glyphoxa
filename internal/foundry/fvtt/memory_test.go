package fvtt

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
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

// The tests in this file hold Read to the memory contract: whatever the
// upload, what one Read adds to the heap stays bounded. They sample the heap
// while Read runs on the inputs that used to take gigabytes. None of them is
// parallel: the heap is the process's, and a neighbour's allocations would
// be counted.
//
// FVTT_FULL_SCALE=1 runs the bombs at the production limits instead of the
// scaled-down sizes the default suite uses.

const mib = 1 << 20

func fullScale() bool { return os.Getenv("FVTT_FULL_SCALE") != "" }

// peakHeap runs fn and returns how far the heap in use rose above where it
// stood before, sampled every millisecond. The input fn reads is allocated
// by the caller beforehand, so it is part of the baseline, not of the rise.
func peakHeap(t testing.TB, fn func()) uint64 {
	t.Helper()
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	base, peak := m.HeapInuse, m.HeapInuse
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var s runtime.MemStats
		for {
			runtime.ReadMemStats(&s)
			peak = max(peak, s.HeapInuse)
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	fn()
	close(stop)
	wg.Wait()
	return peak - min(peak, base)
}

// filler returns about n bytes of the JSON that costs the most heap per byte
// when decoded generically: empty objects in an array.
func filler(n int) string {
	return "[" + strings.Repeat("{},", n/3) + "{}]"
}

func checkPeak(t *testing.T, what string, peak uint64, limitMiB uint64) {
	t.Helper()
	t.Logf("%s: heap rose by %.1f MiB (bound %d MiB)", what, float64(peak)/mib, limitMiB)
	if peak > limitMiB*mib {
		t.Errorf("%s: heap rose by %.1f MiB, want at most %d MiB", what, float64(peak)/mib, limitMiB)
	}
}

// TestHeapNeDBFiller is the review's first reproduction: a collection file
// whose lines each carry a megabyte of filler beside a real document. It
// deflates a thousandfold, and decoding every line whole (and keeping them
// all until the file ended) took 30 bytes of heap per byte of file.
func TestHeapNeDBFiller(t *testing.T) {
	lines := 16
	if fullScale() {
		lines = 200 // 200 MiB, most of what the expansion budget lets through
	}
	var db strings.Builder
	for i := range lines {
		fmt.Fprintf(&db, `{"_id":"j%d","name":"x","content":"y","z":%s}`+"\n", i, filler(mib))
	}
	archived := zipOf(t, entry{"w/data/journal.db", []byte(db.String())})
	loose := []byte(db.String())
	if len(archived) > len(loose)/100 {
		t.Fatalf("fixture: %d bytes of zip for %d bytes of lines is not a bomb", len(archived), len(loose))
	}
	for name, file := range map[string]File{
		"zipped": {Name: "w.zip", Data: archived},
		"loose":  {Name: "journal.db", Data: loose},
	} {
		var (
			w   *World
			err error
		)
		peak := peakHeap(t, func() { w, err = Read([]File{file}) })
		if lines > 100 && name == "zipped" {
			// Two passes over 200 MiB is more than the expansion budget.
			if !errors.Is(err, ErrTooLarge) {
				t.Errorf("%s: err = %v, want ErrTooLarge", name, err)
			}
		} else if err != nil || len(w.Journals) != lines {
			t.Fatalf("%s: err = %v", name, err)
		}
		// One line at a time: the megabyte being read, and what the journals
		// keep. The old reader took 30 MiB per line here.
		checkPeak(t, name+" journal.db", peak, 12)
		runtime.KeepAlive(w)
	}
}

// TestHeapSingleDocumentFiller: one document just under the per-document
// limit, nearly all of it a member the model never reads.
func TestHeapSingleDocumentFiller(t *testing.T) {
	doc := []byte(`{"name":"x","pages":[],"z":` + filler(int(MaxDocumentBytes)-64) + `}`)
	if int64(len(doc)) > MaxDocumentBytes {
		t.Fatalf("fixture is %d bytes, over the document limit", len(doc))
	}
	var (
		w   *World
		err error
	)
	peak := peakHeap(t, func() { w, err = Read([]File{{Name: "a.json", Data: doc}}) })
	if err != nil || len(w.Journals) != 1 {
		t.Fatalf("loose: err = %v", err)
	}
	// Nothing is copied: the filler is stepped over in place.
	checkPeak(t, "loose 16 MiB document", peak, 4)

	archived := zipOf(t, entry{"a.json", doc})
	peak = peakHeap(t, func() { w, err = Read([]File{{Name: "w.zip", Data: archived}}) })
	if err != nil || len(w.Journals) != 1 {
		t.Fatalf("zipped: err = %v", err)
	}
	// The inflated document, once.
	checkPeak(t, "zipped 16 MiB document", peak, 16+4)
}

// TestHeapKeptMemberFiller puts the filler where the model does read: a
// journal's pages. That cannot be skipped, so it has to end in ErrTooLarge
// when the decoded budget is spent, having allocated no more than the budget.
func TestHeapKeptMemberFiller(t *testing.T) {
	for name, member := range map[string]string{
		"pages":     `"pages":` + filler(int(MaxDocumentBytes)-64),
		"ownership": `"pages":[],"ownership":{` + strings.Repeat(`"u":1,`, int(MaxDocumentBytes)/6-64) + `"v":1}`,
		"adventure": `"actors":[],"scenes":[],"journal":` + filler(int(MaxDocumentBytes)-64),
	} {
		doc := []byte(`{"name":"x",` + member + `}`)
		var err error
		peak := peakHeap(t, func() { _, err = Read([]File{{Name: "a.json", Data: doc}}) })
		if !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: err = %v, want ErrTooLarge", name, err)
		}
		// The decoded budget is 24 MiB of estimated cost; the estimate has to
		// be an upper bound on the heap for this to hold.
		checkPeak(t, name+" filler", peak, 32)
	}
}

// TestDecodedBudgetIsSharedAcrossDocuments: many documents that each fit
// must not add up past the budget.
func TestDecodedBudgetIsSharedAcrossDocuments(t *testing.T) {
	t.Parallel()
	lim := smallLimits() // decoded 256 KiB
	lim.expanded, lim.entries = 64<<20, 10000
	var files []File
	for i := range 200 {
		files = append(files, File{
			Name: fmt.Sprintf("j%d.json", i),
			Data: []byte(fmt.Sprintf(`{"_id":"j%d","name":"x","pages":[{"text":{"content":%q}}]}`, i, strings.Repeat("a", 4<<10))),
		})
	}
	if _, err := readWith(files[:20], lim); err != nil {
		t.Fatalf("20 documents of 4 KiB: %v", err)
	}
	if _, err := readWith(files, lim); !errors.Is(err, ErrTooLarge) {
		t.Errorf("200 documents of 4 KiB against 256 KiB: err = %v, want ErrTooLarge", err)
	}
}

// TestHeapYAMLFiller is the review's YAML reproduction: just under the old
// 4 MiB limit, each of these cost 330 to 490 MiB.
func TestHeapYAMLFiller(t *testing.T) {
	for _, element := range []string{"[],", "0,", "{},", "a,"} {
		for name, size := range map[string]int{"old limit": 4*mib - 64, "new limit": 2*mib - 64} {
			doc := []byte("name: x\npages: []\nz: [" + strings.Repeat(element, size/len(element)) + "]\n")
			var err error
			peak := peakHeap(t, func() { _, err = Read([]File{{Name: "j.yml", Data: doc}}) })
			if !errors.Is(err, ErrNoDocuments) {
				t.Errorf("%q at the %s: err = %v, want the file ignored", element, name, err)
			}
			checkPeak(t, fmt.Sprintf("yaml %q at the %s", element, name), peak, 2)
		}
	}
}

// TestHeapYAMLAtTheNodeLimit parses the most nodes the estimate lets
// through, which is the most a YAML document can cost.
func TestHeapYAMLAtTheNodeLimit(t *testing.T) {
	lim := defaultLimits()
	// "a," is one indicator, so three estimated nodes, per real node.
	elements := (lim.yamlNodes - 64) / 3
	doc := []byte("name: x\npages: []\nz: [" + strings.Repeat("a,", elements) + "]\n")
	if est := yamlNodeEstimate(doc); est > lim.yamlNodes {
		t.Fatalf("fixture estimates %d nodes, over the limit %d", est, lim.yamlNodes)
	}
	var (
		w   *World
		err error
	)
	peak := peakHeap(t, func() { w, err = Read([]File{{Name: "j.yml", Data: doc}}) })
	if err != nil || len(w.Journals) != 1 {
		t.Fatalf("err = %v", err)
	}
	checkPeak(t, "yaml at the node limit", peak, 40)
}

// TestYAMLLimits pins what the YAML caps let through and what they stop.
func TestYAMLLimits(t *testing.T) {
	t.Parallel()
	lim := smallLimits() // yaml 8 KiB, 3000 estimated nodes
	journal := "name: Y\n_id: y\npages:\n  - name: P\n    text:\n      content: >-\n        "
	read := func(doc string) (*World, error) {
		return readWith([]File{{Name: "j.yml", Data: []byte(doc)}}, lim)
	}
	// Prose is long and has few indicators: 7 KiB of it passes.
	w, err := read(journal + strings.Repeat("lorem ipsum dolor sit amet ", 250) + "\n")
	if err != nil || len(w.Journals[0].Pages) != 1 || len(w.Journals[0].Pages[0].HTML) < 6000 {
		t.Fatalf("a text-heavy YAML journal was not read: %v", err)
	}
	// Few bytes, many nodes: refused before the parse.
	if _, err := read("name: Y\npages: []\nz: [" + strings.Repeat("a,", 2000) + "]\n"); !errors.Is(err, ErrNoDocuments) {
		t.Errorf("node-heavy YAML: err = %v, want the file ignored", err)
	}
	// Under the node cap but in a member the model keeps: decoded, charged.
	lim.yamlNodes, lim.decoded = 30000, 16<<10
	if _, err := read("name: Y\npages: [" + strings.Repeat("{},", 900) + "]\n"); !errors.Is(err, ErrTooLarge) {
		t.Errorf("kept-member YAML filler: err = %v, want ErrTooLarge", err)
	}
	// An alias bomb where the model reads: every value an alias expands to
	// is charged, so it ends in ErrTooLarge instead of in a tree.
	lim.decoded = 256 << 10
	bomb := "o: &o {" + strings.Repeat("u: 1, ", 20) + "v: 1}\n" +
		"p: &p {ownership: *o}\n" +
		"d: &d {name: x, pages: [" + strings.Repeat("*p, ", 20) + "*p]}\n" +
		"actors: []\nscenes: []\njournal: [" + strings.Repeat("*d, ", 200) + "*d]\n"
	if _, err := read(bomb); !errors.Is(err, ErrTooLarge) {
		t.Errorf("alias bomb in kept members: err = %v, want ErrTooLarge", err)
	}
	// The same fan-out where the model does not read is never expanded.
	nested := "a: &a [{}, {}, {}, {}, {}, {}, {}, {}, {}, {}]\n"
	prev := "a"
	for _, n := range []string{"b", "c", "d", "e", "f", "g"} {
		nested += n + ": &" + n + " [" + strings.Repeat("*"+prev+", ", 9) + "*" + prev + "]\n"
		prev = n
	}
	if w, err := read("name: Y\n" + nested + "pages: []\nsystem: {junk: *" + prev + "}\n"); err != nil || len(w.Journals) != 1 {
		t.Errorf("alias bomb in a skipped member: err = %v, want it never expanded", err)
	}
	// In an actor's system data it is expanded only as far as one subtree
	// may grow, then dropped.
	actor := "name: A\ntype: npc\nprototypeToken: {name: A}\n" + nested + "system: {details: *" + prev + ", bio: kept}\n"
	w, err = read(actor)
	if err != nil || len(w.Actors) != 1 || w.Actors[0].System["details"] != nil || w.Actors[0].System["bio"] != "kept" {
		t.Errorf("alias bomb in system data: err = %v, world = %+v", err, w)
	}
}

// logOnlyDB writes a LevelDB database whose write-ahead log holds docs plus
// fillerMiB megabytes under keys outside every collection, and returns its
// files as they are while the database is open: closing it would flush the
// log into a table.
func logOnlyDB(t testing.TB, dir string, fillerMiB int, docs map[string]any) []entry {
	t.Helper()
	tmp := t.TempDir()
	db, err := leveldb.OpenFile(tmp, &opt.Options{WriteBuffer: 1 << 30})
	if err != nil {
		t.Fatalf("leveldb open: %v", err)
	}
	defer db.Close()
	for key, doc := range docs {
		if err := db.Put([]byte(key), mustJSON(t, doc), nil); err != nil {
			t.Fatal(err)
		}
	}
	value := bytes.Repeat([]byte("a"), mib)
	for i := range fillerMiB {
		if err := db.Put([]byte(fmt.Sprintf("zzz%05d", i)), value, nil); err != nil {
			t.Fatal(err)
		}
	}
	files, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	var out []entry
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".ldb") {
			t.Fatalf("fixture: %s was flushed to a table", dir)
		}
		data, err := os.ReadFile(filepath.Join(tmp, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, entry{name: dir + "/" + f.Name(), data: data})
	}
	return out
}

// TestHeapLevelDBLog is the review's log reproduction. Read-only recovery
// replays the log into memory, so the log has a cap of its own: over it the
// world is refused, under it the replay costs one more copy, not four.
func TestHeapLevelDBLog(t *testing.T) {
	doc := map[string]any{"!journal!abc": obj{"_id": "abc", "name": "J", "pages": []any{}}}
	lim := defaultLimits()

	over := zipOf(t, logOnlyDB(t, "w/data/journal", int(lim.databaseLog>>20)+1, doc)...)
	var err error
	peak := peakHeap(t, func() { _, err = Read([]File{{Name: "w.zip", Data: over}}) })
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("log over the cap: err = %v, want ErrTooLarge", err)
	}
	checkPeak(t, "log over the cap", peak, 2)

	under := zipOf(t, logOnlyDB(t, "w/data/journal", int(lim.databaseLog>>20)-1, doc)...)
	if len(under) > mib {
		t.Fatalf("fixture is %d bytes, not a bomb", len(under))
	}
	var w *World
	peak = peakHeap(t, func() { w, err = Read([]File{{Name: "w.zip", Data: under}}) })
	if err != nil || len(w.Journals) != 1 {
		t.Fatalf("log under the cap: err = %v", err)
	}
	// 7 MiB of log: the file, the replayed copy, and goleveldb's record
	// buffer (one 1 MiB record at a time, with slack).
	checkPeak(t, "7 MiB log", peak, 24)
}

// TestHeapLevelDBManifest: goleveldb turns every record of a manifest into
// bookkeeping of fifteen times its size, tables that do not exist included.
// A manifest of 25 MiB, which deflates to under two, cost 370 MiB. Manifests
// have a cap of their own, far above any real one.
func TestHeapLevelDBManifest(t *testing.T) {
	lim := defaultLimits()
	ikey := "k\x01\x00\x00\x00\x00\x00\x00\x00"
	// A manifest of about size bytes that adds table after table.
	manifest := func(size int) []byte {
		rec := append(uv(tagComparer), lenBytes(comparer)...)
		for i := 0; len(rec) < size-64; i++ {
			rec = append(rec, uv(tagAddedTable, 0, uint64(i+10), 1)...)
			rec = append(rec, lenBytes(ikey)...)
			rec = append(rec, lenBytes(ikey)...)
		}
		return manifestOf(t, rec)
	}
	upload := func(size int) []File {
		return []File{{Name: "w.zip", Data: zipOf(t,
			entry{"w/data/journal/CURRENT", []byte("MANIFEST-000001\n")},
			entry{"w/data/journal/MANIFEST-000001", manifest(size)},
			entry{"j.json", mustJSON(t, journalWithID("j", "J"))})}}
	}

	over := upload(int(lim.manifest) + 64<<10)
	r := newReader(lim)
	var err error
	peak := peakHeap(t, func() { err = r.readAll(over) })
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("manifest over the cap: err = %v, want ErrTooLarge", err)
	}
	if r.inflated != 0 {
		t.Errorf("manifest over the cap: inflated %d bytes before refusing", r.inflated)
	}
	checkPeak(t, "manifest over the cap", peak, 2)

	under := upload(int(lim.manifest) - 64<<10)
	var w *World
	peak = peakHeap(t, func() { w, err = Read(under) })
	if err != nil || len(w.Journals) != 1 || w.IgnoredFiles != 1 {
		t.Fatalf("manifest under the cap: err = %v, want the journal read and the database ignored", err)
	}
	checkPeak(t, "manifest at the cap", peak, 32)

	// The old directory cap as the only one: what this used to cost.
	if fullScale() {
		lim.manifest = lim.database
		big := upload(25 * mib)
		peak = peakHeap(t, func() { _, err = readWith(big, lim) })
		t.Logf("a 25 MiB manifest without the cap: err = %v, heap rose by %.1f MiB", err, float64(peak)/mib)
	}
}

// TestLevelDBDirectoryCaps pins both per-directory caps, on declared sizes,
// before anything is inflated.
func TestLevelDBDirectoryCaps(t *testing.T) {
	t.Parallel()
	lim := smallLimits() // database 256 KiB, log 128 KiB
	lim.expanded = 64 << 20
	current := entry{"w/data/journal/CURRENT", []byte("MANIFEST-000001\n")}
	for name, files := range map[string][]entry{
		"one log over the log cap":   {current, {"w/data/journal/000002.log", make([]byte, 129<<10)}},
		"logs adding up over it":     {current, {"w/data/journal/000002.log", make([]byte, 65<<10)}, {"w/data/journal/000003.log", make([]byte, 65<<10)}},
		"tables over the directory":  {current, {"w/data/journal/000004.ldb", make([]byte, 200<<10)}, {"w/data/journal/000005.ldb", make([]byte, 57<<10)}},
		"manifest over the director": {current, {"w/data/journal/MANIFEST-000001", make([]byte, 257<<10)}},
	} {
		r := newReader(lim)
		err := r.readAll([]File{{Name: "w.zip", Data: zipOf(t, files...)}})
		if !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: err = %v, want ErrTooLarge", name, err)
		}
		if r.inflated != 0 {
			t.Errorf("%s: inflated %d bytes before refusing", name, r.inflated)
		}
	}
	// Files that are not the database's (LOG, LOCK, strays) do not count.
	r := newReader(lim)
	err := r.readAll([]File{{Name: "w.zip", Data: zipOf(t, current, entry{"w/data/journal/LOG", make([]byte, 300<<10)},
		entry{"j.json", mustJSON(t, journalWithID("j", "J"))})}})
	if err != nil || len(r.world.Journals) != 1 {
		t.Errorf("stray file in a database directory: err = %v", err)
	}
}

// TestHeapLevelDBDocuments: a compacted database of documents that are
// mostly filler. They are decoded one at a time and their filler skipped.
func TestHeapLevelDBDocuments(t *testing.T) {
	docs := map[string]any{}
	for i := range 24 {
		id := fmt.Sprintf("j%015d", i)
		docs["!journal!"+id] = obj{"_id": id, "name": "J", "pages": []any{}, "z": make([]obj, mib/3)} // 1.7 MiB of nulls
	}
	data := zipOf(t, levelDB(t, "w/data/journal", true, docs)...)
	var (
		w   *World
		err error
	)
	peak := peakHeap(t, func() { w, err = Read([]File{{Name: "w.zip", Data: data}}) })
	if err != nil || len(w.Journals) != 24 {
		t.Fatalf("err = %v", err)
	}
	// The table (snappy shrinks the filler to a few MiB), one value at a time
	// and the garbage of the blocks already passed. Decoded whole and kept,
	// as before, this was 24 x 30 MiB.
	checkPeak(t, "40 MiB of LevelDB documents", peak, 48)
}

// centralDirectoryBomb builds a file that archive/zip reads as an archive of
// n entries with no content: the zip magic, n central directory records with
// a name of nameLen bytes each, and an end record. declared is the record
// count the end record claims; archive/zip only compares it modulo 65536.
func centralDirectoryBomb(n, nameLen int, declared uint16) []byte {
	var buf bytes.Buffer
	buf.WriteString("PK\x03\x04")
	record := make([]byte, centralHeaderLen+nameLen)
	copy(record, centralHeaderSignature)
	binary.LittleEndian.PutUint16(record[centralHeaderNameLen:], uint16(nameLen))
	for i := range nameLen {
		record[centralHeaderLen+i] = 'a'
	}
	for range n {
		buf.Write(record)
	}
	size := buf.Len() - 4
	end := make([]byte, 22)
	copy(end, "PK\x05\x06")
	binary.LittleEndian.PutUint16(end[8:], declared)
	binary.LittleEndian.PutUint16(end[10:], declared)
	binary.LittleEndian.PutUint32(end[12:], uint32(size))
	binary.LittleEndian.PutUint32(end[16:], 4)
	buf.Write(end)
	return buf.Bytes()
}

// TestHeapCentralDirectoryBomb: archive/zip allocates a record for every
// central directory header it finds before anyone can count them, so they
// are counted in the raw bytes first.
func TestHeapCentralDirectoryBomb(t *testing.T) {
	// The fixture is only a bomb if archive/zip really reads it.
	const sane = 3000
	zr, err := zip.NewReader(bytes.NewReader(centralDirectoryBomb(sane, 1, sane)), int64(len(centralDirectoryBomb(sane, 1, sane))))
	if err != nil || len(zr.File) != sane {
		t.Fatalf("fixture: archive/zip read %v entries, err = %v", zr, err)
	}
	n := 400_000
	if fullScale() {
		n = 1_390_000 // 64 MiB, the request cap
	}
	for name, data := range map[string][]byte{
		"count that matches modulo 65536": centralDirectoryBomb(n, 1, uint16(n%65536)),
		"count that does not match":       centralDirectoryBomb(n, 1, 1),
		"few records, long names":         centralDirectoryBomb(600, 60000, 600),
	} {
		var err error
		peak := peakHeap(t, func() { _, err = Read([]File{{Name: "w.zip", Data: data}}) })
		if !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: err = %v, want ErrTooLarge", name, err)
		}
		// archive/zip takes about 200 bytes per record: 80 MiB for these.
		checkPeak(t, fmt.Sprintf("%s (%.0f MiB)", name, float64(len(data))/mib), peak, 2)
	}
}

// TestHeapArchiveAtTheEntryLimit reads the largest directory that is let
// through: the entry cap with names that use up the directory cap.
func TestHeapArchiveAtTheEntryLimit(t *testing.T) {
	lim := defaultLimits()
	nameLen := int(lim.directory)/lim.entries - centralHeaderLen - 1
	data := centralDirectoryBomb(lim.entries-1, nameLen, uint16((lim.entries-1)%65536))
	var err error
	peak := peakHeap(t, func() { _, err = Read([]File{{Name: "w.zip", Data: data}}) })
	if !errors.Is(err, ErrNoDocuments) {
		t.Fatalf("err = %v, want the archive opened and found empty", err)
	}
	checkPeak(t, "archive at the entry and directory limits", peak, 16)
}

// TestArchiveCapsAddUpAcrossFiles: sixty-four uploads of a zip each must not
// get sixty-four times the allowance.
func TestArchiveCapsAddUpAcrossFiles(t *testing.T) {
	t.Parallel()
	lim := smallLimits() // 50 entries
	var files []File
	for i := range 6 {
		entries := []entry{{fmt.Sprintf("j%d.json", i), mustJSON(t, journalWithID(fmt.Sprint("j", i), "J"))}}
		for k := range 9 {
			entries = append(entries, entry{fmt.Sprintf("a/%d-%d.png", i, k), nil})
		}
		files = append(files, File{Name: fmt.Sprintf("w%d.zip", i), Data: zipOf(t, entries...)})
	}
	if _, err := readWith(files[:5], lim); err != nil {
		t.Errorf("5 zips of 10 entries: %v", err)
	}
	if _, err := readWith(files, lim); !errors.Is(err, ErrTooLarge) {
		t.Errorf("6 zips of 10 entries against a cap of 50: err = %v, want ErrTooLarge", err)
	}
	// Loose files count too.
	var loose []File
	for i := range 51 {
		loose = append(loose, File{Name: fmt.Sprintf("j%d.json", i), Data: mustJSON(t, journalWithID(fmt.Sprint("j", i), "J"))})
	}
	if _, err := readWith(loose, lim); !errors.Is(err, ErrTooLarge) {
		t.Errorf("51 loose files: err = %v, want ErrTooLarge", err)
	}
}

// TestHeapWorstCaseFullScale stacks everything Read may hold at once, at the
// production limits, inside one 64 MiB upload: a decoded model at its
// budget, an archive index at its caps, and a world database at its caps
// with a log to replay and a document of the maximum size in it. It reports
// the heap in absolute terms, the upload included, because that is what the
// pod's limit is counted in. Opt-in: it builds a hundred megabytes of
// fixture.
func TestHeapWorstCaseFullScale(t *testing.T) {
	if !fullScale() {
		t.Skip("FVTT_FULL_SCALE not set")
	}
	lim := defaultLimits()
	upload := worstCaseUpload(t, lim)
	var m runtime.MemStats
	runtime.GC()
	debug.FreeOSMemory()
	runtime.ReadMemStats(&m)
	base := m.HeapInuse
	var (
		w   *World
		err error
	)
	rise := peakHeap(t, func() { w, err = Read(upload) })
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Read: heap in use %.1f MiB before (the upload), peak %.1f MiB, rise %.1f MiB", float64(base)/mib, float64(base+rise)/mib, float64(rise)/mib)
	runtime.GC()
	runtime.ReadMemStats(&m)
	t.Logf("after Read: %.1f MiB in use, of which the World and its index are %.1f MiB", float64(m.HeapInuse)/mib, float64(m.HeapInuse-min(m.HeapInuse, base))/mib)
	for _, wait := range []time.Duration{100 * time.Millisecond, 2 * time.Second} {
		time.Sleep(wait)
		runtime.GC()
		runtime.ReadMemStats(&m)
		t.Logf("after %v more: %.1f MiB over the upload", wait, float64(m.HeapInuse-min(m.HeapInuse, base))/mib)
	}
	assetRise := peakHeap(t, func() {
		for range 3 {
			if _, ok := w.Asset("w/map.png"); !ok {
				t.Errorf("asset not served")
			}
		}
	})
	t.Logf("World.Asset on a %d MiB asset: rise %.1f MiB", lim.asset>>20, float64(assetRise)/mib)
	if peak := float64(base+rise) / mib; peak > 256 {
		t.Errorf("Read peaked at %.1f MiB with a 64 MiB upload, want under 256 MiB to leave the converter its share of 384", peak)
	}
	runtime.KeepAlive(upload)
}

// worstCaseUpload builds the upload of TestHeapWorstCaseFullScale. It is a
// function of its own so that nothing of the fixture but the upload itself
// is still referenced when the heap is measured.
func worstCaseUpload(t *testing.T, lim limits) []File {
	t.Helper()
	noise := func(n int) []byte {
		// Incompressible, so that it costs upload bytes like real data.
		b := make([]byte, n)
		x := uint64(88172645463325252)
		for i := range b {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			b[i] = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-_"[x&63]
		}
		return b
	}

	// File 1: journals whose text fills the decoded budget. Text deflates, so
	// this costs the upload almost nothing.
	var texts []entry
	page := strings.Repeat("lorem ipsum dolor sit amet ", 37000) // 1 MiB
	for i := range int(lim.decoded>>20) - 2 {
		texts = append(texts, entry{fmt.Sprintf("j/%d.json", i), []byte(fmt.Sprintf(`{"_id":"t%d","name":"T","pages":[{"text":{"content":%q}}]}`, i, page))})
	}
	// An archive index at both caps.
	nameLen := int(lim.directory)/lim.entries - centralHeaderLen - 8
	for i := range lim.entries - 200 {
		texts = append(texts, entry{fmt.Sprintf("a/%0*d.png", nameLen, i), nil})
	}
	first := zipOf(t, texts...)

	// File 2: a world database at its caps. Tables of incompressible
	// documents, one of them of the maximum size, and a log just under its
	// cap.
	tmp := t.TempDir()
	db, err := leveldb.OpenFile(tmp, &opt.Options{WriteBuffer: 1 << 30, Compression: opt.NoCompression})
	if err != nil {
		t.Fatal(err)
	}
	put := func(key string, pad int) {
		doc := fmt.Sprintf(`{"_id":%q,"name":"J","pages":[],"z":%q}`, key, noise(pad))
		if err := db.Put([]byte("!journal!"+key), []byte(doc), nil); err != nil {
			t.Fatal(err)
		}
	}
	put("big", int(lim.document)-mib)
	for i := range 7 {
		put(fmt.Sprintf("m%d", i), mib)
	}
	if err := db.CompactRange(util.Range{}); err != nil {
		t.Fatal(err)
	}
	for i := range int(lim.databaseLog>>20) - 1 {
		if err := db.Put([]byte(fmt.Sprintf("zzz%05d", i)), noise(mib), nil); err != nil {
			t.Fatal(err)
		}
	}
	files, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	var world []entry
	total := 0
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(tmp, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		total += len(data)
		world = append(world, entry{"w/data/journal/" + f.Name(), data})
	}
	_ = db.Close()
	t.Logf("database directory: %.1f MiB", float64(total)/mib)
	// A "map image" the size of the asset limit that deflates to nothing.
	world = append(world, entry{"w/map.png", append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, int(lim.asset)-8)...)})
	second := zipOf(t, world...)

	// Pad the upload to the request cap with a loose asset.
	const requestCap = 64 * mib
	pad := requestCap - len(first) - len(second)
	if pad < 0 {
		t.Fatalf("fixture is %d bytes over the request cap", -pad)
	}
	t.Logf("upload: %.1f + %.1f + %.1f MiB", float64(len(first))/mib, float64(len(second))/mib, float64(pad)/mib)
	return []File{{Name: "t.zip", Data: first}, {Name: "w.zip", Data: second}, {Name: "pad.bin", Data: noise(pad)}}
}

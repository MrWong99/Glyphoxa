package fvtt

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/journal"
	"github.com/syndtr/goleveldb/leveldb/storage"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// obj is a JSON object literal.
type obj = map[string]any

func mustJSON(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// entry is one file of a test archive. Order is preserved, so a test can
// show that the reader does not depend on it.
type entry struct {
	name string
	data []byte
}

func zipOf(t testing.TB, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		w, err := zw.Create(e.name)
		if err != nil {
			t.Fatalf("zip create %q: %v", e.name, err)
		}
		if _, err := w.Write(e.data); err != nil {
			t.Fatalf("zip write %q: %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

// levelDB writes a real LevelDB database with goleveldb and returns its files
// as archive entries under dir. Without compaction everything stays in the
// write-ahead log, which is how a freshly saved world looks.
func levelDB(t testing.TB, dir string, compact bool, docs map[string]any) []entry {
	t.Helper()
	tmp := t.TempDir()
	db, err := leveldb.OpenFile(tmp, nil)
	if err != nil {
		t.Fatalf("leveldb open: %v", err)
	}
	for key, doc := range docs {
		if err := db.Put([]byte(key), mustJSON(t, doc), nil); err != nil {
			t.Fatalf("leveldb put: %v", err)
		}
	}
	if compact {
		if err := db.CompactRange(util.Range{}); err != nil {
			t.Fatalf("leveldb compact: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("leveldb close: %v", err)
	}
	out := levelFiles(t, tmp, dir)
	tables := 0
	for _, e := range out {
		if strings.HasSuffix(e.name, ".ldb") {
			tables++
		}
	}
	if compact && tables == 0 {
		t.Fatalf("fixture: compaction wrote no table")
	}
	if !compact && tables != 0 {
		t.Fatalf("fixture: expected a log-only database, found %d tables", tables)
	}
	return out
}

// levelFiles returns the files of the LevelDB directory tmp as archive
// entries under dir, without the tables its manifest no longer lists.
//
// goleveldb removes the table a compaction replaced from a goroutine of its
// own, and neither CompactRange nor Close waits for that: about one fixture
// in a hundred still held the old table next to the new one, which made a
// database of 21 MiB one of 42 MiB, over the cap on a database directory,
// and a test that read it fail with ErrTooLarge once in a long while. What a
// fixture holds must not depend on that race, so the dead tables are left
// out here, by the manifest's own account of which ones are live.
func levelFiles(t testing.TB, tmp, dir string) []entry {
	t.Helper()
	files, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	data := map[string][]byte{}
	for _, f := range files {
		if data[f.Name()], err = os.ReadFile(filepath.Join(tmp, f.Name())); err != nil {
			t.Fatal(err)
		}
	}
	live := map[int64]bool{}
	jr := journal.NewReader(bytes.NewReader(data[strings.TrimSpace(string(data["CURRENT"]))]), nil, true, true)
	for {
		rr, err := jr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("fixture: manifest of %s: %v", dir, err)
		}
		record, err := io.ReadAll(rr)
		if err != nil {
			t.Fatalf("fixture: manifest of %s: %v", dir, err)
		}
		for c := (cursor{data: record}); !c.done(); {
			switch c.uvarint() {
			case tagComparer:
				c.bytes()
			case tagJournalNum, tagNextFileNum, tagSeqNum, tagPrevJournalNum:
				c.uvarint()
			case tagCompactPointer:
				c.level()
				c.bytes()
			case tagDeletedTable:
				c.level()
				delete(live, int64(c.uvarint()))
			case tagAddedTable:
				c.level()
				live[int64(c.uvarint())] = true
				c.uvarint()
				c.bytes()
				c.bytes()
			default:
				c.failed = true
			}
			if c.failed {
				t.Fatalf("fixture: manifest of %s does not parse", dir)
			}
		}
	}
	var out []entry
	for _, f := range files {
		if fd, ok := parseLevelName(strings.ToLower(f.Name())); ok && fd.Type == storage.TypeTable && !live[fd.Num] {
			continue
		}
		out = append(out, entry{name: dir + "/" + f.Name(), data: data[f.Name()]})
	}
	return out
}

func readZip(t testing.TB, entries ...entry) *World {
	t.Helper()
	w, err := Read([]File{{Name: "world.zip", Data: zipOf(t, entries...)}})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return w
}

func readDoc(t testing.TB, name string, doc any) *World {
	t.Helper()
	w, err := Read([]File{{Name: name, Data: mustJSON(t, doc)}})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return w
}

// smallLimits are production's limits scaled down so a bomb fits in a test.
func smallLimits() limits {
	return limits{
		expanded: 64 << 10, entries: 50, directory: 16 << 10,
		document: 16 << 10,
		database: 256 << 10, databaseLog: 128 << 10, manifest: 64 << 10, databaseEntries: 200_000,
		decoded: 256 << 10, subtree: 200,
		asset: 8 << 10, assetWork: 64 << 10,
	}
}

// timed reports whether this run can hold a test to a time measured on a
// developer's machine: only a full-scale run, on a machine that is doing
// nothing else, and not under the race detector. Everywhere else the times
// are logged and held to bounds twenty times wider at least, which a
// machine at any load keeps.
func timed() bool { return fullScale() && !raceEnabled }

// allocated runs fn and returns the bytes the process allocated meanwhile,
// garbage included. Not for parallel tests: a neighbour's allocations would
// be counted.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

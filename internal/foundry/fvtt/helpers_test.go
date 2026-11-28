package fvtt

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/syndtr/goleveldb/leveldb"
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
	files, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	var out []entry
	tables := 0
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(tmp, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(f.Name(), ".ldb") {
			tables++
		}
		out = append(out, entry{name: dir + "/" + f.Name(), data: data})
	}
	if compact && tables == 0 {
		t.Fatalf("fixture: compaction wrote no table")
	}
	if !compact && tables != 0 {
		t.Fatalf("fixture: expected a log-only database, found %d tables", tables)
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
		document: 16 << 10, yaml: 8 << 10, yamlNodes: 3000, yamlTotal: 32 << 10, yamlSniffed: 16 << 10,
		database: 256 << 10, databaseLog: 128 << 10, manifest: 64 << 10,
		decoded: 256 << 10, subtree: 200,
		asset: 8 << 10, assetWork: 64 << 10,
	}
}

package fvtt

import (
	"errors"
	"strings"
	"testing"
)

func checkReadResult(t *testing.T, w *World, err error) {
	t.Helper()
	if err != nil {
		if !errors.Is(err, ErrNoDocuments) && !errors.Is(err, ErrTooLarge) {
			t.Fatalf("Read returned an error outside its contract: %v", err)
		}
		return
	}
	if len(w.Journals)+len(w.Actors)+len(w.Scenes) == 0 {
		t.Fatalf("Read succeeded with no documents")
	}
	// Every asset reference must be safe to look up, found or not.
	for _, j := range w.Journals {
		for _, p := range j.Pages {
			w.Asset(p.Src)
		}
	}
	for _, s := range w.Scenes {
		for _, l := range s.Levels {
			w.Asset(l.Src)
		}
	}
}

// FuzzRead feeds arbitrary bytes under arbitrary names: Read must answer
// with a World or one of its two errors, never a panic.
func FuzzRead(f *testing.F) {
	f.Add("j.json", mustJSON(f, journalV13()))
	f.Add("s.json", mustJSON(f, sceneV13()))
	f.Add("s14.json", mustJSON(f, sceneV14()))
	f.Add("adv.json", mustJSON(f, adventure()))
	f.Add("a.yml", []byte("name: Akra\ntype: character\nprototypeToken: {name: Akra}\nsystem: {details: {biography: {value: x}}}\n"))
	f.Add("a.txt", []byte("name: Akra\ntype: character\nprototypeToken: {name: Akra}\n"))
	f.Add("journal.db", []byte(`{"_id":"j1","name":"x","content":"y"}`+"\n"+`{"_id":"j1","$$deleted":true}`+"\n"))
	f.Add("world.json", []byte(`{"title":"t","system":"s"}`))
	f.Add("w.zip", zipOf(f, entry{"w/j.json", mustJSON(f, journalWithID("j", "J"))}, entry{"../a.png", []byte("x")}))
	f.Add("w.zip", zipOf(f, worldEntries(f, false)...))
	f.Add("w.zip", zipOf(f, worldEntries(f, true)...))
	f.Fuzz(func(t *testing.T, name string, data []byte) {
		w, err := readWith([]File{{Name: name, Data: data}}, smallLimits())
		checkReadResult(t, w, err)
	})
}

// FuzzLevelDB mutates the files of a database directory. goleveldb is not
// written for hostile input, so this is the target that matters most: a
// panic or a runaway allocation here is a crashed pod.
func FuzzLevelDB(f *testing.F) {
	lim := smallLimits()
	lim.expanded = 1 << 20
	lim.document = 256 << 10
	run := func(t testing.TB, current []byte, manifestName string, manifest []byte, tableName string, table []byte, logName string, log []byte) (*World, error) {
		entries := []entry{{"w/data/journal/CURRENT", current}}
		// The names are fuzzed too, but only as file names inside the
		// database directory: a "/" would move the file out of it.
		for _, file := range []entry{{manifestName, manifest}, {tableName, table}, {logName, log}} {
			if file.name != "" && !strings.ContainsAny(file.name, "/\\") {
				entries = append(entries, entry{"w/data/journal/" + file.name, file.data})
			}
		}
		return readWith([]File{{Name: "w.zip", Data: zipOf(t, entries...)}}, lim)
	}
	for _, compact := range []bool{false, true} {
		journal, _, _, _ := worldDocs()
		var (
			current, manifest, table, log    []byte
			manifestName, tableName, logName string
		)
		for _, e := range levelDB(f, "d", compact, journal) {
			switch base := strings.TrimPrefix(e.name, "d/"); {
			case base == "CURRENT":
				current = e.data
			case strings.HasPrefix(base, "MANIFEST-"):
				manifestName, manifest = base, e.data
			case strings.HasSuffix(base, ".ldb"):
				tableName, table = base, e.data
			case strings.HasSuffix(base, ".log") && (len(e.data) > 0 || logName == ""):
				logName, log = base, e.data
			}
		}
		// A seed that does not read would leave the fuzzer mutating a
		// database it can never get past the front door of.
		w, err := run(f, current, manifestName, manifest, tableName, table, logName, log)
		if err != nil || len(w.Journals) != 2 {
			f.Fatalf("seed (compact=%v) does not read: %v", compact, err)
		}
		f.Add(current, manifestName, manifest, tableName, table, logName, log)
	}
	f.Fuzz(func(t *testing.T, current []byte, manifestName string, manifest []byte, tableName string, table []byte, logName string, log []byte) {
		w, err := run(t, current, manifestName, manifest, tableName, table, logName, log)
		checkReadResult(t, w, err)
	})
}

package fvtt

import (
	"archive/zip"
	"bytes"
	"errors"
	"strings"
	"testing"
)

// storedZipOf is zipOf with every entry stored uncompressed.
func storedZipOf(t testing.TB, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: e.name, Method: zip.Store})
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

// TestEveryDropIsCounted: whatever of an upload is not in the World shows in
// its counts. A caller that sees IgnoredFiles at zero may take a reference to
// a document it does not find for a reference to nothing; were a journal
// dropped without a count, the Note that points at it would lose the only
// thing that made it private.
//
// Every case holds a scene the players may see, and where the format allows
// it a private journal that is not read.
func TestEveryDropIsCounted(t *testing.T) {
	t.Parallel()
	lim := smallLimits() // one document: 16 KiB
	scene := entry{"docs/s.json", mustJSON(t, obj{
		"_id": "sScene0000000001", "name": "S", "width": 100, "height": 100, "grid": obj{"type": 1, "size": 50}, "walls": []any{},
		"ownership": obj{"default": 2}, "notes": []any{obj{"_id": "n1", "entryId": "jGone00000000001", "text": "label"}},
	})}
	sceneFile := File{Name: "s.json", Data: scene.data}
	public := `{"_id":"jSeen00000000001","name":"Seen","content":"<p>x</p>","permission":{"default":2}}`
	private := func(pad int) string {
		return `{"_id":"jGone00000000001","name":"Gone","content":"` + strings.Repeat("x", pad) + `","permission":{"default":0}}`
	}
	gone := obj{"_id": "jGone00000000001", "name": "Gone", "pages": []any{}, "ownership": obj{"default": 0}}
	seen := obj{"_id": "jSeen00000000001", "name": "Seen", "pages": []any{"pSeen00000000001"}, "ownership": obj{"default": 2}}
	page := obj{"_id": "pSeen00000000001", "name": "P", "type": "text", "text": obj{"content": "<p>x</p>"}}
	journalDB := levelDB(t, "journal", false, map[string]any{"!journal!jGone00000000001": gone})
	inner := zipOf(t, entry{"j.json", mustJSON(t, gone)})

	cases := []struct {
		name             string
		files            []File
		ignored, dropped int
		journals         int
	}{
		// NeDB lines.
		{name: "a NeDB line over the document cap, beside a readable one",
			files:   []File{{Name: "w.zip", Data: zipOf(t, scene, entry{"w/data/journal.db", []byte(public + "\n" + private(17<<10) + "\n")})}},
			ignored: 1, dropped: 1, journals: 1},
		{name: "a NeDB line over the document cap, the only line (the file counts too)",
			files:   []File{{Name: "w.zip", Data: zipOf(t, scene, entry{"w/data/journal.db", []byte(private(17<<10) + "\n")})}},
			ignored: 2, dropped: 1},
		{name: "a NeDB line over the document cap, loose",
			files:   []File{sceneFile, {Name: "journal.db", Data: []byte(public + "\n" + private(17<<10))}},
			ignored: 1, dropped: 1, journals: 1},
		{name: "a NeDB line with an id that cannot be handed on",
			files:   []File{{Name: "w.zip", Data: zipOf(t, scene, entry{"w/data/journal.db", []byte(public + "\n" + `{"_id":"\ud800","name":"Gone","content":"x","permission":{"default":0}}` + "\n")})}},
			ignored: 1, dropped: 1, journals: 1},
		{name: "a NeDB line cut short in the middle of the file",
			files:   []File{{Name: "w.zip", Data: zipOf(t, scene, entry{"w/data/journal.db", []byte(private(8)[:40] + "\n" + public + "\n")})}},
			ignored: 1, dropped: 1, journals: 1},
		{name: "NeDB lines that are no objects",
			files:   []File{{Name: "w.zip", Data: zipOf(t, scene, entry{"w/data/journal.db", []byte("junk\n[1]\n\"s\"\n" + public + "\n")})}},
			ignored: 3, dropped: 3, journals: 1},
		// Foundry drops a last line an interrupted write left, too.
		{name: "a NeDB file whose last line is cut short",
			files:    []File{{Name: "w.zip", Data: zipOf(t, scene, entry{"w/data/journal.db", []byte(public + "\n" + private(8)[:40])})}},
			journals: 1},
		{name: "NeDB lines that are no documents to Foundry either",
			files: []File{{Name: "w.zip", Data: zipOf(t, scene, entry{"w/data/journal.db",
				[]byte(`{"$$indexCreated":{"fieldName":"name"}}` + "\n\n" + `{"name":"no id"}` + "\n" + public + "\n" + `{"_id":"jOld","$$deleted":true}` + "\n")})}},
			journals: 1},

		// LevelDB values.
		{name: "a LevelDB value that is not JSON, beside a good one",
			files: []File{{Name: "w.zip", Data: zipOf(t, append(levelDBRaw(t, "w/data/journal", true,
				[2]string{"!journal!jGone00000000001", `{"name":"Gone","pages":[],"ownership":{"default":0}`},
				[2]string{"!journal!jSeen00000000001", string(mustJSON(t, seen))},
				[2]string{"!journal.pages!jSeen00000000001.pSeen00000000001", string(mustJSON(t, page))},
			), scene)...)}},
			ignored: 1, dropped: 1, journals: 1},
		{name: "LevelDB values that are no objects, in the log",
			files: []File{{Name: "w.zip", Data: zipOf(t, append(levelDBRaw(t, "w/data/journal", false,
				[2]string{"!journal!jGone00000000001", ``}, [2]string{"!journal!jGone00000000002", `[]`}, [2]string{"!journal!jGone00000000003", `"x"`},
				[2]string{"!journal!jSeen00000000001", string(mustJSON(t, seen))},
				[2]string{"!journal.pages!jSeen00000000001.pSeen00000000001", string(mustJSON(t, page))},
			), scene)...)}},
			ignored: 3, dropped: 3, journals: 1},
		{name: "a LevelDB value over the document cap",
			files: []File{{Name: "w.zip", Data: zipOf(t, append(levelDBRaw(t, "w/data/journal", false,
				[2]string{"!journal!jGone00000000001", private(17 << 10)},
				[2]string{"!journal!jSeen00000000001", string(mustJSON(t, seen))},
			), scene)...)}},
			ignored: 1, dropped: 1, journals: 1},
		{name: "a LevelDB page that is not JSON",
			files: []File{{Name: "w.zip", Data: zipOf(t, append(levelDBRaw(t, "w/data/journal", true,
				[2]string{"!journal!jSeen00000000001", string(mustJSON(t, seen))},
				[2]string{"!journal.pages!jSeen00000000001.pSeen00000000001", `{"name":"P"`},
			), scene)...)}},
			ignored: 1, dropped: 1, journals: 1},
		// "a-b.p" sorts before "a.p", so the cursor has passed the page of
		// "a-b" when "a-b" is asked for.
		{name: "a LevelDB journal whose id sorts apart from its pages",
			files: []File{{Name: "w.zip", Data: zipOf(t, append(levelDBRaw(t, "w/data/journal", true,
				[2]string{"!journal!a", `{"name":"A","pages":["p"]}`}, [2]string{"!journal.pages!a.p", `{"name":"P"}`},
				[2]string{"!journal!a-b", `{"name":"AB","pages":["p"]}`}, [2]string{"!journal.pages!a-b.p", `{"name":"lost"}`},
			), scene)...)}},
			ignored: 1, dropped: 1, journals: 2},
		// Nothing is stored for the id: Foundry shows no such page either.
		{name: "a LevelDB journal listing a page that is not stored",
			files: []File{{Name: "w.zip", Data: zipOf(t, append(levelDBRaw(t, "w/data/journal", true,
				[2]string{"!journal!jSeen00000000001", `{"name":"Seen","pages":["pNone00000000001","pNone00000000001"]}`},
			), scene)...)}},
			journals: 1},

		// Archives.
		{name: "an upload that opens like a zip and is none",
			files:   []File{sceneFile, {Name: "world.zip", Data: []byte("PK\x03\x04 and then nothing a zip has")}},
			ignored: 1},
		{name: "a zip cut off before its directory",
			files:   []File{sceneFile, {Name: "world.zip", Data: inner[:len(inner)-30]}},
			ignored: 1},
		{name: "a zip inside the zip, by its name",
			files:   []File{{Name: "w.zip", Data: zipOf(t, scene, entry{"backup/world.ZIP", inner})}},
			ignored: 1},
		{name: "a zip inside the zip, stored under another name",
			files:   []File{{Name: "w.zip", Data: storedZipOf(t, scene, entry{"backup/world.bak", inner})}},
			ignored: 1},
		{name: "other archives, loose and inside",
			files:   []File{sceneFile, {Name: "world.tar.gz", Data: []byte("\x1f\x8b")}, {Name: "w.zip", Data: zipOf(t, entry{"w/old.7z", []byte("7z")}, entry{"w/old.rar", nil})}},
			ignored: 3},
		{name: "the same document name twice in one zip",
			files: []File{{Name: "w.zip", Data: zipOf(t, scene,
				entry{"w/j.json", mustJSON(t, journalWithID("jSeen00000000001", "Seen"))}, entry{"w/j.json", mustJSON(t, gone)})}},
			ignored: 1, journals: 1},
		{name: "the same NeDB and database file names twice in one zip",
			files: []File{{Name: "w.zip", Data: zipOf(t, append(append([]entry{scene,
				{"w/data/actors.db", nil}, {"w/data/actors.db", []byte(public + "\n")}},
				levelDB(t, "w/data/journal", false, map[string]any{"!journal!jSeen00000000001": seen})...),
				entry{"w/data/journal/CURRENT", []byte("MANIFEST-000009\n")})...)}},
			ignored: 2, journals: 1},
		// Two assets of one name are two pictures; one is kept, as before.
		{name: "the same asset name twice in one zip",
			files: []File{{Name: "w.zip", Data: zipOf(t, scene, entry{"w/map.png", []byte("a")}, entry{"w/MAP.png", []byte("b")}, entry{"w/map.png", []byte("c")})}}},

		// Database files where no database is.
		{name: "the files of a LevelDB database uploaded loose (LOG and LOCK hold no data)",
			files: func() []File {
				files := []File{sceneFile, {Name: "LOG", Data: []byte("log")}, {Name: "LOCK"}}
				for _, e := range journalDB {
					files = append(files, File{Name: strings.TrimPrefix(e.name, "journal/"), Data: e.data})
				}
				return files
			}(),
			ignored: 3}, // CURRENT, the manifest and the log
		{name: "a zip made inside the database's folder: CURRENT at its root",
			files: func() []File {
				entries := []entry{scene}
				for _, e := range journalDB {
					entries = append(entries, entry{strings.TrimPrefix(e.name, "journal/"), e.data})
				}
				return []File{{Name: "w.zip", Data: zipOf(t, entries...)}}
			}(),
			ignored: 3},
		{name: "tables and logs in a folder without CURRENT",
			files:   []File{{Name: "w.zip", Data: zipOf(t, scene, entry{"w/data/journal/000005.ldb", []byte("x")}, entry{"w/data/journal/000007.log", nil}, entry{"w/data/journal/MANIFEST-000004", nil})}},
			ignored: 3},

		// What the reader passes over by design, and says so in its
		// documentation: none of it is counted.
		{name: "collections and names this package does not read",
			files: []File{sceneFile, {Name: "notes.txt", Data: []byte("text")}, {Name: "w.zip", Data: zipOf(t, append(append(append([]entry{
				{"w/data/items.db", []byte(`{"_id":"i","name":"Sword"}` + "\n")},
				{"w/data/journal-old.db", []byte(private(8) + "\n")},
				{"w/data/j.jsonc", mustJSON(t, gone)}, {"w/data/j.json.bak", mustJSON(t, gone)},
				{"w/data/journal.db", []byte(private(8) + "\n")}, // stale: journal/ replaced it
			},
				levelDB(t, "w/data/journal", false, map[string]any{"!journal!jSeen00000000001": seen})...),
				levelDB(t, "w/data/items", false, map[string]any{"!items!i": obj{"name": "Sword"}})...),
				levelDB(t, "w/packs/journal", false, map[string]any{"!journal!jGone00000000001": gone})...)...)}},
			journals: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w, err := readWith(c.files, lim)
			if err != nil {
				t.Fatal(err)
			}
			if w.IgnoredFiles != c.ignored || w.DroppedDocuments != c.dropped || w.YAMLFiles != 0 {
				t.Errorf("IgnoredFiles = %d, DroppedDocuments = %d, YAMLFiles = %d, want %d, %d and 0", w.IgnoredFiles, w.DroppedDocuments, w.YAMLFiles, c.ignored, c.dropped)
			}
			if len(w.Scenes) != 1 || len(w.Journals) != c.journals {
				t.Errorf("%d scenes, %d journals, want 1 and %d", len(w.Scenes), len(w.Journals), c.journals)
			}
			for _, j := range w.Journals {
				if j.ID == "jGone00000000001" || j.Name == "Gone" {
					t.Errorf("journal %q (%s) was read: the fixture does not test what it means to", j.Name, j.ID)
				}
			}
			for _, name := range []string{"current", "manifest-000002", "000001.log", "000005.ldb", "backup/world.zip", "backup/world.bak", "world.tar.gz", "w/old.7z"} {
				if _, ok := w.Asset(name); ok {
					t.Errorf("%s is an asset: a database file or an archive is not something a document shows", name)
				}
			}
		})
	}
}

// TestUnreadableUploadIsNoWorld: when nothing was read, there is no World to
// carry the counts; the error says so.
func TestUnreadableUploadIsNoWorld(t *testing.T) {
	t.Parallel()
	for name, files := range map[string][]File{
		"a broken zip":           {{Name: "world.zip", Data: []byte("PK\x03\x04 and then nothing a zip has")}},
		"loose database files":   {{Name: "CURRENT", Data: []byte("MANIFEST-000002\n")}, {Name: "000003.log"}},
		"an archive of archives": {{Name: "w.zip", Data: zipOf(t, entry{"inner.zip", zipOf(t, entry{"j.json", mustJSON(t, journalWithID("j", "J"))})})}},
	} {
		if w, err := Read(files); !errors.Is(err, ErrNoDocuments) || w != nil {
			t.Errorf("%s: Read = %v, %v, want ErrNoDocuments", name, w, err)
		}
	}
}

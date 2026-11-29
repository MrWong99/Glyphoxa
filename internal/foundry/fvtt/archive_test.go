package fvtt

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"errors"
	"fmt"
	"hash/crc32"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// worldDocs is a v13 world as its LevelDB databases hold it: primary
// documents list their embedded documents by id.
func worldDocs() (journal, actors, scenes, folders map[string]any) {
	journal = map[string]any{
		"!journal!jMill000000000001": obj{"_id": "jMill000000000001", "name": "The Old Mill", "folder": "fLoc000000000001",
			"pages": []any{"pTwo000000000002", "pOne000000000001", "pGone00000000000"}, "ownership": obj{"default": 2, "gmUser0000000001": 3},
			"_stats": obj{"coreVersion": "13.351", "systemId": "dnd5e"}},
		"!journal.pages!jMill000000000001.pOne000000000001": obj{"_id": "pOne000000000001", "name": "Overview", "type": "text", "sort": 100,
			"text": obj{"format": 1, "content": "<p>See @UUID[JournalEntry.jInn0000000000001]{the inn}.</p>"}},
		"!journal.pages!jMill000000000001.pTwo000000000002": obj{"_id": "pTwo000000000002", "name": "Secrets", "type": "text", "sort": 200,
			"text": obj{"format": 1, "content": "<section class=\"secret\"><p>GM only</p></section>"}},
		"!journal!jInn0000000000001":                        obj{"_id": "jInn0000000000001", "name": "The Inn", "pages": []any{"pInn000000000001"}, "ownership": obj{"default": 0}},
		"!journal.pages!jInn0000000000001.pInn000000000001": obj{"_id": "pInn000000000001", "name": "Inn", "type": "text", "text": obj{"content": "<p>Ale</p>"}},
		// An orphan page of a deleted entry must not surface anywhere.
		"!journal.pages!jDead000000000001.pDead00000000001": obj{"_id": "pDead00000000001", "name": "Orphan"},
	}
	actors = map[string]any{
		"!actors!aOoze000000000001": obj{"_id": "aOoze000000000001", "name": "Gray Ooze", "type": "npc", "items": []any{"iAmorph000000001"},
			"system": obj{"details": obj{"biography": obj{"value": "<p>ooze</p>"}}}, "prototypeToken": obj{"name": "Ooze"}},
		"!actors.items!aOoze000000000001.iAmorph000000001": obj{"_id": "iAmorph000000001", "name": "Amorphous", "type": "feat"},
	}
	scenes = map[string]any{
		"!scenes!sMarsh00000000001": obj{"_id": "sMarsh00000000001", "name": "Saltmarsh", "width": 4000, "height": 3000, "padding": 0.25,
			"grid": obj{"type": 1, "size": 100}, "background": obj{"src": "worlds/myworld/maps/saltmarsh.webp"},
			"notes": []any{"nMill00000000001"}, "walls": []any{"wall000000000001"}, "levels": []any{}, "journal": "jMill000000000001"},
		"!scenes.notes!sMarsh00000000001.nMill00000000001": obj{"_id": "nMill00000000001", "entryId": "jMill000000000001", "x": 2150, "y": 1300, "text": "Mill"},
		"!scenes.walls!sMarsh00000000001.wall000000000001": obj{"_id": "wall000000000001", "c": []any{0, 0, 1, 1}},
		"!scenes!sTower00000000001": obj{"_id": "sTower00000000001", "name": "Tower", "width": 1000, "height": 1000,
			"grid": obj{"type": 1, "size": 100}, "levels": []any{"lTop000000000001", "lGround000000001"}, "notes": []any{}},
		"!scenes.levels!sTower00000000001.lGround000000001": obj{"_id": "lGround000000001", "name": "Ground", "sort": 1, "background": obj{"src": "worlds/myworld/maps/ground.webp"}},
		"!scenes.levels!sTower00000000001.lTop000000000001": obj{"_id": "lTop000000000001", "name": "Top", "sort": 2, "background": obj{"src": "worlds/myworld/maps/top.webp"}},
	}
	folders = map[string]any{
		"!folders!fLoc000000000001": obj{"_id": "fLoc000000000001", "name": "Locations", "type": "JournalEntry", "folder": nil, "sorting": "a"},
	}
	return journal, actors, scenes, folders
}

func worldEntries(t testing.TB, compact bool) []entry {
	t.Helper()
	journal, actors, scenes, folders := worldDocs()
	entries := []entry{
		{"myworld/world.json", mustJSON(t, obj{"id": "myworld", "title": "My World", "system": "dnd5e", "coreVersion": "13.351"})},
		{"myworld/maps/saltmarsh.webp", []byte("RIFF....WEBPsaltmarsh")},
		{"myworld/maps/ground.webp", []byte("RIFF....WEBPground")},
		// A stale NeDB file left behind by v11's migration: the LevelDB
		// directory beside it is authoritative.
		{"myworld/data/journal.db", []byte(`{"_id":"jStale","name":"Stale","content":"<p>old</p>"}` + "\n")},
		// An unpacked compendium is read: unpacking it and zipping the result
		// is how a GM hands one over. The pack databases are not (below).
		{"myworld/packs/monsters/_source/dragon.json", mustJSON(t, obj{"_id": "packActor", "name": "Dragon", "type": "npc", "items": []any{}, "system": obj{}, "_key": "!actors!packActor"})},
		{"myworld/data/journal/lost/000001.json", []byte(`{"pages":[]}`)},
		{"myworld/data/journal/LOG", []byte("log text")},
		{"myworld/data/journal/LOCK", nil},
		{"myworld/data/items.db", []byte(`{"_id":"i","name":"Sword"}` + "\n")},
	}
	entries = append(entries, levelDB(t, "myworld/data/journal", compact, journal)...)
	entries = append(entries, levelDB(t, "myworld/data/actors", compact, actors)...)
	entries = append(entries, levelDB(t, "myworld/data/scenes", compact, scenes)...)
	entries = append(entries, levelDB(t, "myworld/data/folders", compact, folders)...)
	// A pack database must be ignored even though it is named like a world one.
	entries = append(entries, levelDB(t, "myworld/packs/journal", compact, map[string]any{
		"!journal!packJournal": obj{"_id": "packJournal", "name": "Pack", "pages": []any{}},
	})...)
	return entries
}

func TestWorldZipLevelDB(t *testing.T) {
	t.Parallel()
	for name, compact := range map[string]bool{"log only": false, "compacted": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := readZip(t, worldEntries(t, compact)...)
			if w.Title != "My World" || w.System != "dnd5e" || w.CoreVersion != "13.351" {
				t.Errorf("manifest = %q %q %q", w.Title, w.System, w.CoreVersion)
			}
			if len(w.Journals) != 2 || len(w.Actors) != 2 || len(w.Scenes) != 2 || len(w.Folders) != 1 {
				t.Fatalf("got %d journals, %d actors, %d scenes, %d folders", len(w.Journals), len(w.Actors), len(w.Scenes), len(w.Folders))
			}
			if w.IgnoredFiles != 0 {
				t.Errorf("ignored = %d, want 0", w.IgnoredFiles)
			}
			inn, mill := w.Journals[0], w.Journals[1]
			if inn.Name != "The Inn" || len(inn.Pages) != 1 || inn.Pages[0].HTML != "<p>Ale</p>" {
				t.Errorf("inn = %+v", inn)
			}
			if mill.Folder != "fLoc000000000001" || !reflect.DeepEqual(mill.Ownership, Ownership{Known: true, Default: 2, Users: map[string]int{"gmUser0000000001": 3}}) {
				t.Errorf("mill = %+v", mill)
			}
			var pages []string
			for _, p := range mill.Pages {
				pages = append(pages, p.ID+":"+p.Name)
			}
			if !reflect.DeepEqual(pages, []string{"pOne000000000001:Overview", "pTwo000000000002:Secrets"}) {
				t.Errorf("pages = %v, want the two existing pages joined in sort order", pages)
			}
			if !strings.Contains(mill.Pages[0].HTML, "@UUID[JournalEntry.jInn0000000000001]") {
				t.Errorf("page html = %q", mill.Pages[0].HTML)
			}
			if a := w.Actors[0]; a.ID != "packActor" || a.Name != "Dragon" {
				t.Errorf("unpacked compendium actor = %+v", a)
			}
			if a := w.Actors[1]; a.ID != "aOoze000000000001" || a.TokenName != "Ooze" || a.System["details"] == nil {
				t.Errorf("actor = %+v", a)
			}
			marsh, tower := w.Scenes[0], w.Scenes[1]
			if !reflect.DeepEqual(marsh.Notes, []Note{{ID: "nMill00000000001", EntryID: "jMill000000000001", Text: "Mill", X: 2150, Y: 1300}}) {
				t.Errorf("notes = %+v", marsh.Notes)
			}
			if marsh.Journal != "jMill000000000001" || !reflect.DeepEqual(marsh.Levels, []Level{{Src: "worlds/myworld/maps/saltmarsh.webp"}}) {
				t.Errorf("marsh = %+v", marsh)
			}
			wantLevels := []Level{
				{ID: "lGround000000001", Name: "Ground", Src: "worlds/myworld/maps/ground.webp"},
				{ID: "lTop000000000001", Name: "Top", Src: "worlds/myworld/maps/top.webp"},
			}
			if !reflect.DeepEqual(tower.Levels, wantLevels) {
				t.Errorf("levels = %+v", tower.Levels)
			}
			if data, ok := w.Asset(marsh.Levels[0].Src); !ok || !bytes.HasSuffix(data, []byte("saltmarsh")) {
				t.Errorf("background not resolved from the archive")
			}
			if _, ok := w.Asset("worlds/myworld/maps/top.webp"); ok {
				t.Errorf("an image missing from the archive resolved")
			}
			// Database files never leak out as assets.
			for _, src := range []string{"myworld/data/journal/CURRENT", "CURRENT", "LOG", "myworld/data/journal/lost/000001.json"} {
				if _, ok := w.Asset(src); ok {
					t.Errorf("Asset(%q) served a database file", src)
				}
			}
		})
	}
}

func TestZipEntryOrderDoesNotMatter(t *testing.T) {
	t.Parallel()
	entries := worldEntries(t, false)
	forward := readZip(t, entries...)
	reversed := make([]entry, len(entries))
	for i, e := range entries {
		reversed[len(entries)-1-i] = e
	}
	backward := readZip(t, reversed...)
	forward.assets, backward.assets = nil, nil
	if !reflect.DeepEqual(forward, backward) {
		t.Errorf("the World depends on archive order")
	}
}

func TestWorldZipNeDB(t *testing.T) {
	t.Parallel()
	lines := func(docs ...any) []byte {
		var b bytes.Buffer
		for _, d := range docs {
			if s, ok := d.(string); ok {
				b.WriteString(s)
			} else {
				b.Write(mustJSON(t, d))
			}
			b.WriteByte('\n')
		}
		return b.Bytes()
	}
	w := readZip(t,
		entry{"old/world.json", mustJSON(t, obj{"name": "old", "title": "Old World", "system": "wfrp4e", "coreVersion": "9.280"})},
		entry{"old/data/journal.db", lines(
			obj{"$$indexCreated": obj{"fieldName": "name"}},
			obj{"_id": "j1", "name": "Draft", "content": "<p>first</p>", "permission": obj{"default": 0}},
			obj{"_id": "j2", "name": "Deleted", "content": "<p>x</p>"},
			"{ this line is torn",
			"",
			obj{"_id": "j1", "name": "Final", "content": "<p>second</p>", "permission": obj{"default": 2}},
			obj{"_id": "j2", "$$deleted": true},
			obj{"_id": "j3", "name": "Back", "content": "<p>a</p>"},
			obj{"_id": "j3", "$$deleted": true},
			obj{"_id": "j3", "name": "Back again", "content": "<p>b</p>"},
		)},
		entry{"old/data/actors.db", lines(obj{"_id": "a1", "name": "Hero", "type": "character", "data": obj{"details": obj{"biography": obj{"value": "<p>bio</p>"}}}, "token": obj{"name": "H"}})},
		entry{"old/data/scenes.db", lines(obj{"_id": "s1", "name": "Map", "img": "worlds/old/map.jpg", "width": 100, "height": 50, "gridType": 1, "grid": 50,
			"notes": []any{obj{"_id": "n1", "entryId": "j1", "x": 1, "y": 2}}})},
		entry{"old/data/folders.db", lines(obj{"_id": "f1", "name": "NPCs", "type": "Actor", "parent": "f0"})},
		entry{"old/data/items.db", lines(obj{"_id": "i1", "name": "Sword"})},
		entry{"old/data/messages.db", nil},
	)
	var names []string
	for _, j := range w.Journals {
		names = append(names, j.ID+"="+j.Name)
	}
	if !reflect.DeepEqual(names, []string{"j3=Back again", "j1=Final"}) {
		t.Errorf("journals = %v, want the last line per id and no tombstoned entry", names)
	}
	if w.Journals[1].Ownership.Default != 2 || w.Journals[1].Pages[0].HTML != "<p>second</p>" {
		t.Errorf("j1 = %+v", w.Journals[1])
	}
	if len(w.Actors) != 1 || w.Actors[0].TokenName != "H" || len(w.Scenes) != 1 || len(w.Scenes[0].Notes) != 1 {
		t.Errorf("actors/scenes = %+v / %+v", w.Actors, w.Scenes)
	}
	if w.Folders["f1"].Parent != "f0" {
		t.Errorf("folder = %+v", w.Folders["f1"])
	}
	// The torn line is not the file's last, so it is a document left out.
	if w.Title != "Old World" || w.System != "wfrp4e" || w.IgnoredFiles != 1 || w.DroppedDocuments != 1 {
		t.Errorf("title %q system %q ignored %d dropped %d", w.Title, w.System, w.IgnoredFiles, w.DroppedDocuments)
	}
}

// TestCorruptLevelDBDoesNotFallBackToNeDB: the NeDB file v11's migration
// leaves beside a LevelDB directory is the collection as it was before, with
// what the GM has hidden or deleted since. It is not read when the directory
// does not open either: an unreadable database leaves its collection out.
func TestCorruptLevelDBDoesNotFallBackToNeDB(t *testing.T) {
	t.Parallel()
	stale := entry{"w/data/journal.db", []byte(`{"_id":"j1","name":"Stale","content":"<p>old</p>","permission":{"default":2}}` + "\n")}
	scene := entry{"w/data/scenes.db", []byte(`{"_id":"s1","name":"S","width":10,"height":10}` + "\n")}
	whole := levelDB(t, "w/data/journal", true, map[string]any{
		"!journal!j1": obj{"_id": "j1", "name": "Hidden", "pages": []any{}, "ownership": obj{"default": 0}},
	})
	cut := slices.Clone(whole)
	tables := 0
	for i, e := range cut {
		if strings.HasSuffix(e.name, ".ldb") {
			cut[i].data = e.data[:len(e.data)-7]
			tables++
		}
	}
	if tables == 0 {
		t.Fatal("the fixture has no table to damage")
	}
	for name, dir := range map[string][]entry{
		"no manifest": {
			{"w/data/journal/CURRENT", []byte("MANIFEST-000001\n")},
			{"w/data/journal/MANIFEST-000001", []byte("not a manifest at all")},
		},
		"a cut table": cut,
		// The directory is in upper case, the file beside it is not.
		"another case": {
			{"w/data/Journal/CURRENT", []byte("MANIFEST-000001\n")},
			{"w/data/Journal/MANIFEST-000001", []byte("not a manifest at all")},
		},
		// CURRENT was lost on the way: the folder cannot be a database any
		// more, and the file beside it is still not the collection.
		"tables without CURRENT": {
			{"w/data/journal/000005.ldb", []byte("not a table")},
		},
		"only the lock and the log": {
			{"w/data/journal/LOCK", nil},
			{"w/data/journal/LOG", []byte("x")},
		},
	} {
		w := readZip(t, append([]entry{stale, scene}, dir...)...)
		if strings.Contains(name, "CURRENT") || strings.Contains(name, "lock") {
			if len(w.Journals) != 0 || len(w.Scenes) != 1 {
				t.Errorf("%s: journals = %+v, %d scenes, want no journal and the scene", name, w.Journals, len(w.Scenes))
			}
			continue
		}
		if len(w.Journals) != 0 {
			t.Errorf("%s: journals = %+v, want none: the stale file was read", name, w.Journals)
		}
		if len(w.Scenes) != 1 || w.IgnoredFiles != 1 {
			t.Errorf("%s: %d scenes, ignored = %d, want the scene and the unreadable database counted", name, len(w.Scenes), w.IgnoredFiles)
		}
	}
	// The control: the directory as it was written is read, and hides j1.
	w := readZip(t, append([]entry{stale, scene}, whole...)...)
	if len(w.Journals) != 1 || w.Journals[0].Name != "Hidden" || w.IgnoredFiles != 0 {
		t.Errorf("intact: journals = %+v, ignored = %d", w.Journals, w.IgnoredFiles)
	}
}

// TestStaleNeDBRefusedWhereverTheMigrationShows: any sign anywhere in the
// request that a collection was migrated to LevelDB keeps its NeDB file
// unread — an empty folder, files the reader does not count as a database,
// files one level down, a world.json at core 11 or later, or the database in
// another upload of the same request.
func TestStaleNeDBRefusedWhereverTheMigrationShows(t *testing.T) {
	t.Parallel()
	stale := entry{"w/data/journal.db", []byte(`{"_id":"j1","name":"Stale","content":"<p>old</p>","permission":{"default":2}}` + "\n")}
	scene := entry{"w/data/scenes.db", []byte(`{"_id":"s1","name":"S","width":10,"height":10}` + "\n")}
	for name, extra := range map[string][]entry{
		"an empty folder":      {{"w/data/journal/", nil}},
		"unknown files":        {{"w/data/journal/000007.dbtmp", []byte("x")}, {"w/data/journal/MANIFEST-000004.bak", []byte("x")}},
		"files one level down": {{"w/data/journal/old/000005.ldb", []byte("not a table")}},
	} {
		w := readZip(t, append([]entry{stale, scene}, extra...)...)
		if len(w.Journals) != 0 {
			t.Errorf("%s: journals = %+v, want none: the stale file was read", name, w.Journals)
		}
		if len(w.Scenes) != 1 {
			t.Errorf("%s: %d scenes, want the scene of a collection never migrated", name, len(w.Scenes))
		}
	}

	w := readZip(t, entry{"w/world.json", mustJSON(t, obj{"title": "W", "coreVersion": "13.351"})}, stale,
		entry{"w/j.json", mustJSON(t, journalWithID("j2", "Loose"))})
	if len(w.Journals) != 1 || w.Journals[0].Name != "Loose" {
		t.Errorf("core 13 world.json: journals = %+v, want only the loose document", w.Journals)
	}
	w = readZip(t, entry{"w/world.json", mustJSON(t, obj{"title": "W", "coreVersion": "10.291"})}, stale)
	if len(w.Journals) != 1 || w.Journals[0].Name != "Stale" {
		t.Errorf("core 10 world.json: journals = %+v, want the NeDB journal read", w.Journals)
	}

	intact := levelDB(t, "w/data/journal", true, map[string]any{
		"!journal!j9": obj{"_id": "j9", "name": "Hidden", "pages": []any{}, "ownership": obj{"default": 0}},
	})
	for _, second := range []File{
		{Name: "old.zip", Data: zipOf(t, stale)},
		{Name: "journal.db", Data: stale.data},
	} {
		w, err := Read([]File{{Name: "world.zip", Data: zipOf(t, intact...)}, second})
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		for _, j := range w.Journals {
			if j.Name == "Stale" {
				t.Errorf("%s beside a LevelDB journal in another upload: the stale file was read", second.Name)
			}
		}
		// And in the other order.
		w, err = Read([]File{second, {Name: "world.zip", Data: zipOf(t, intact...)}})
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		for _, j := range w.Journals {
			if j.Name == "Stale" {
				t.Errorf("%s before a LevelDB journal in another upload: the stale file was read", second.Name)
			}
		}
	}
}

func TestShallowestWorldManifestWins(t *testing.T) {
	t.Parallel()
	w := readZip(t,
		entry{"w/backups/old/world.json", mustJSON(t, obj{"title": "Backup"})},
		entry{"w/world.json", mustJSON(t, obj{"title": "Live", "system": "dnd5e"})},
		entry{"w/packs/x/world.json", mustJSON(t, obj{"title": "Pack"})},
		entry{"w/j.json", mustJSON(t, journalWithID("j", "J"))},
	)
	if w.Title != "Live" {
		t.Errorf("title = %q", w.Title)
	}
}

func TestZipLooseDocumentsAndIgnoredCount(t *testing.T) {
	t.Parallel()
	w := readZip(t,
		entry{"export/fvtt-JournalEntry-mill-AbCdEf0123456789.json", mustJSON(t, obj{"name": "Mill", "pages": []any{}})},
		entry{"export/actor.yaml", []byte("name: Akra\ntype: character\nprototypeToken: {name: Akra}\n_id: yamlA\n")},
		entry{"export/fvtt-Actor-akra-plainA0000000001.json", mustJSON(t, obj{"name": "Akra", "type": "character", "prototypeToken": obj{"name": "Akra"}})},
		entry{"export/table.json", mustJSON(t, obj{"results": []any{}})},
		entry{"export/broken.json", []byte("{")},
		entry{"export/lang/en.json", mustJSON(t, obj{"KEY": "value"})},
		entry{"export/module.json", mustJSON(t, obj{"id": "m"})},
		entry{"export/system.json", mustJSON(t, obj{"id": "s"})},
		entry{"export/package.json", mustJSON(t, obj{"name": "p"})},
		entry{"__MACOSX/export/._actor.yaml", []byte("\x00\x05\x16\x07")},
		entry{"export/.DS_Store", []byte("junk")},
		entry{"export/inner.zip", zipOf(t, entry{"j.json", mustJSON(t, journalWithID("nested", "Nested"))})},
		entry{"export/dir/", nil},
	)
	if len(w.Journals) != 1 || w.Journals[0].ID != "AbCdEf0123456789" {
		t.Errorf("journals = %+v, want only the export (nested zips stay closed)", w.Journals)
	}
	if len(w.Actors) != 1 || w.Actors[0].ID != "plainA0000000001" {
		t.Errorf("actors = %+v, want the JSON export and not the YAML one", w.Actors)
	}
	if w.IgnoredFiles != 5 || w.YAMLFiles != 1 || w.DroppedDocuments != 0 {
		t.Errorf("ignored = %d, YAML = %d, dropped = %d, want 5 (table.json, broken.json, lang/en.json, actor.yaml, inner.zip), 1 (macOS's ._actor.yaml is junk) and 0",
			w.IgnoredFiles, w.YAMLFiles, w.DroppedDocuments)
	}
	if _, ok := w.Asset("export/actor.yaml"); ok {
		t.Errorf("a YAML file is not an asset")
	}
	if _, ok := w.Asset("export/inner.zip"); ok {
		t.Errorf("a nested zip is an archive that was not opened, not an asset")
	}
}

func TestTraversalNamesAreHarmless(t *testing.T) {
	t.Parallel()
	w := readZip(t,
		entry{"../../etc/passwd", []byte("root:x:0:0")},
		entry{"/abs/journal.json", mustJSON(t, journalWithID("abs", "Absolute"))},
		entry{`..\..\windows\j2.json`, mustJSON(t, journalWithID("win", "Windows"))},
		entry{"a/../../b/./c.png", []byte("png")},
		entry{"..", []byte("x")},
		entry{"/", nil},
	)
	if len(w.Journals) != 2 {
		t.Errorf("journals = %+v", w.Journals)
	}
	if data, ok := w.Asset("etc/passwd"); !ok || string(data) != "root:x:0:0" {
		t.Errorf("the traversal entry should be an ordinary asset at its cleaned path")
	}
	if _, ok := w.Asset("../../../b/c.png"); !ok {
		t.Errorf("cleaned src should match the cleaned entry")
	}
}

func TestGarbageInputs(t *testing.T) {
	t.Parallel()
	good := zipOf(t, entry{"j.json", mustJSON(t, journalWithID("j", "J"))})
	inputs := map[string][]byte{
		"empty":            nil,
		"zip magic only":   []byte("PK\x03\x04"),
		"truncated zip":    good[:len(good)/2],
		"zip tail only":    good[len(good)/2:],
		"binary":           {0, 1, 2, 3, 0xff, 0xfe},
		"json scalar":      []byte("42"),
		"json null":        []byte("null"),
		"json string":      []byte(`"journal"`),
		"array of scalars": []byte("[1,2,3]"),
		"truncated json":   []byte(`{"pages":[{"name":"x"`),
		"bom only":         {0xEF, 0xBB, 0xBF},
		"alias bomb":       []byte("a: &a [x,x,x,x,x,x,x,x,x]\nb: &b [*a,*a,*a,*a,*a,*a,*a,*a,*a]\nc: &c [*b,*b,*b,*b,*b,*b,*b,*b,*b]\nd: &d [*c,*c,*c,*c,*c,*c,*c,*c,*c]\ne: &e [*d,*d,*d,*d,*d,*d,*d,*d,*d]\nf: &f [*e,*e,*e,*e,*e,*e,*e,*e,*e]\ng: [*f,*f,*f,*f,*f,*f,*f,*f,*f]\n"),
		"tab junk":         []byte("\t\t: : :\n- ]["),
		"yaml document":    []byte("name: Y\n_id: y\npages: []\n"),
		"nedb junk":        []byte("{\n}\n[]\n"),
	}
	for name, data := range inputs {
		for _, file := range []string{"upload", "upload.json", "upload.yml", "upload.txt", "upload.md", "upload.zip", "journal.db", "world.json"} {
			if _, err := Read([]File{{Name: file, Data: data}}); !errors.Is(err, ErrNoDocuments) {
				t.Errorf("%s as %s: err = %v, want ErrNoDocuments", name, file, err)
			}
		}
	}
}

func TestTooManyArchiveEntries(t *testing.T) {
	t.Parallel()
	entries := []entry{{"j.json", mustJSON(t, journalWithID("j", "J"))}}
	for i := range 50 {
		entries = append(entries, entry{fmt.Sprintf("assets/%d.png", i), nil})
	}
	if _, err := readWith([]File{{Name: "w.zip", Data: zipOf(t, entries...)}}, smallLimits()); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
	if _, err := readWith([]File{{Name: "w.zip", Data: zipOf(t, entries[:50]...)}}, smallLimits()); err != nil {
		t.Errorf("at the limit: %v", err)
	}
}

func TestZipBombs(t *testing.T) {
	t.Parallel()
	lim := smallLimits()
	zeros := make([]byte, 1<<20)
	spaces := bytes.Repeat([]byte(" "), 12<<10)
	journal := func(i int) entry {
		doc := append(mustJSON(t, journalWithID(fmt.Sprint("j", i), "J")), spaces...)
		return entry{fmt.Sprintf("docs/%d.json", i), doc}
	}
	var many []entry
	for i := range 10 {
		many = append(many, journal(i))
	}
	cases := map[string][]entry{
		"database log": {
			{"w/data/journal/CURRENT", []byte("MANIFEST-000001\n")},
			{"w/data/journal/000002.log", zeros},
		},
		"nedb":           {{"w/data/journal.db", zeros}},
		"many documents": many,
	}
	for name, entries := range cases {
		data := zipOf(t, entries...)
		if len(data) > 32<<10 {
			t.Fatalf("%s: fixture is %d bytes, not a bomb", name, len(data))
		}
		if _, err := readWith([]File{{Name: "w.zip", Data: data}}, lim); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: err = %v, want ErrTooLarge", name, err)
		}
	}

	// One oversized document is skipped, not fatal: the rest still imports.
	w, err := readWith([]File{{Name: "w.zip", Data: zipOf(t,
		entry{"big.json", append(mustJSON(t, journalWithID("big", "Big")), bytes.Repeat([]byte(" "), 20<<10)...)},
		entry{"ok.json", mustJSON(t, journalWithID("ok", "OK"))},
	)}}, lim)
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Journals) != 1 || w.Journals[0].ID != "ok" || w.IgnoredFiles != 1 {
		t.Errorf("journals = %+v ignored = %d", w.Journals, w.IgnoredFiles)
	}
}

// TestLyingZipHeader builds an entry whose header declares ten bytes while
// its deflate stream holds a megabyte. The entry is refused, and no more of
// it is inflated than it declared.
func TestLyingZipHeader(t *testing.T) {
	t.Parallel()
	payload := append(mustJSON(t, journalWithID("liar", "Liar")), bytes.Repeat([]byte(" "), 1<<20)...)
	var deflated bytes.Buffer
	fw, err := flate.NewWriter(&deflated, flate.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := fw.Close(); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	raw, err := zw.CreateRaw(&zip.FileHeader{
		Name: "liar.json", Method: zip.Deflate,
		CRC32: crc32.ChecksumIEEE(payload), CompressedSize64: uint64(deflated.Len()), UncompressedSize64: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Write(deflated.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	r := newReader(smallLimits())
	if err := r.readAll([]File{{Name: "w.zip", Data: buf.Bytes()}}); err != nil {
		t.Fatalf("err = %v, want the lying entry skipped", err)
	}
	if _, err := r.finish(); !errors.Is(err, ErrNoDocuments) || r.world.IgnoredFiles != 1 {
		t.Errorf("err = %v, ignored = %d, want the lying entry refused as one ignored file", err, r.world.IgnoredFiles)
	}
	// Ten declared bytes, and the one more that shows the stream runs on.
	if r.inflated > 11 {
		t.Errorf("inflated %d bytes of an entry declared as 10", r.inflated)
	}
}

func TestLevelDBValuesAreBudgeted(t *testing.T) {
	t.Parallel()
	// Compacted tables are snappy-compressed: a megabyte of padding per
	// document is a few kilobytes on disk, so the file sizes alone would let
	// it through.
	docs := map[string]any{}
	for i := range 8 {
		id := fmt.Sprintf("j%015d", i)
		docs["!journal!"+id] = obj{"_id": id, "name": "J", "pages": []any{}, "pad": strings.Repeat("a", 12<<10)}
	}
	data := zipOf(t, levelDB(t, "w/data/journal", true, docs)...)
	if len(data) > 32<<10 {
		t.Fatalf("fixture is %d bytes, not compressed enough to prove the point", len(data))
	}
	if _, err := readWith([]File{{Name: "w.zip", Data: data}}, smallLimits()); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
}

// TestLevelDBLeavesNoGoroutines is deliberately not parallel: it counts
// goroutines, and goleveldb starts two per open database.
func TestLevelDBLeavesNoGoroutines(t *testing.T) {
	data := zipOf(t, worldEntries(t, true)...)
	before := runtime.NumGoroutine()
	for range 20 {
		if _, err := Read([]File{{Name: "w.zip", Data: data}}); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(time.Minute)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Errorf("goroutines grew from %d to %d across 20 reads", before, after)
	}
}

func TestDatabaseMatcher(t *testing.T) {
	t.Parallel()
	in := databaseMatcher(map[string]bool{"w/data/journal": true, "w/data/journal/lost": true, "w/data/actors": true, "x": true})
	for path, want := range map[string]bool{
		"w/data/journal/current":      true,
		"w/data/journal/lost/000.ldb": true,
		"w/data/journal/a/b/c/d":      true,
		"w/data/actors/000001.log":    true,
		"x/y":                         true,
		// Sorts between "w/data/journal" and its children, but is a sibling.
		"w/data/journal-old/j.json": false,
		"w/data/journal.db":         false,
		"w/data/journal":            false,
		"w/data/scenes/current":     false,
		"xy/z":                      false,
		"a":                         false,
		"z/z":                       false,
	} {
		if got := in(path); got != want {
			t.Errorf("inDatabase(%q) = %v, want %v", path, got, want)
		}
	}
	if databaseMatcher(map[string]bool{})("a/b") {
		t.Errorf("an archive without databases matched one")
	}
}

func TestRootLevelCurrentIsNotADatabase(t *testing.T) {
	t.Parallel()
	w := readZip(t, entry{"CURRENT", []byte("MANIFEST-000001\n")}, entry{"j.json", mustJSON(t, journalWithID("j", "J"))})
	if len(w.Journals) != 1 {
		t.Errorf("a stray CURRENT at the root hid the upload's documents")
	}
}

// TestDeepPathsStayCheap guards the archive walk against paths chosen to make
// it quadratic: thousands of entries, each thousands of directories deep,
// under a database directory.
func TestDeepPathsStayCheap(t *testing.T) {
	t.Parallel()
	deep := strings.Repeat("d/", 2000)
	entries := []entry{
		{"j.json", mustJSON(t, journalWithID("j", "J"))},
		{"db/CURRENT", []byte("MANIFEST-000001\n")},
	}
	for i := range 2000 {
		entries = append(entries,
			entry{fmt.Sprintf("db/%sinternal-%d.png", deep, i), nil},
			entry{fmt.Sprintf("assets/%s%d.png", deep, i), nil})
	}
	data := zipOf(t, entries...)
	// 16 MiB of path names is more directory than production admits; the
	// walk behind that gate must be linear all the same.
	lim := defaultLimits()
	lim.directory = 64 << 20
	start := time.Now()
	w, err := readWith([]File{{Name: "w.zip", Data: data}}, lim)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := w.Asset("worlds/w/assets/" + deep + "7.png"); !ok {
		t.Errorf("deep asset not found")
	}
	if _, ok := w.Asset("db/" + deep + "internal-7.png"); ok {
		t.Errorf("a file under a database directory was indexed")
	}
	// Linear work is a few milliseconds; the quadratic walk this replaces
	// took minutes. The bound only has to tell those apart, on any machine.
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("reading took %v", took)
	}
}

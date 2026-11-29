package fvtt

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestDefaultLimitsAreTheExportedConstants(t *testing.T) {
	t.Parallel()
	l := defaultLimits()
	if l.expanded != MaxExpandedBytes || l.entries != MaxArchiveEntries || l.document != MaxDocumentBytes || l.asset != MaxAssetBytes {
		t.Fatalf("defaultLimits() = %+v, does not match the exported constants", l)
	}
}

// journalV13 is the shape a v13 right-click export has: no top-level _id, the
// id only in _stats.exportSource.uuid, ownership reduced to its default.
func journalV13() obj {
	return obj{
		"name": "The Old Mill",
		"pages": []any{
			obj{"_id": "pageB00000000000", "name": "Handout", "type": "image", "src": "worlds/w/assets/mill.webp",
				"image": obj{"caption": "The mill at dusk"}, "sort": 200000, "ownership": obj{"default": 2}},
			obj{"_id": "pageA00000000000", "name": "Overview", "type": "text", "title": obj{"show": false, "level": 1},
				"text": obj{"format": 1, "content": "<p>Hello</p>", "markdown": "stale"}, "sort": 100000, "ownership": obj{"default": -1}},
			obj{"_id": "pageC00000000000", "name": "Notes", "type": "text",
				"text": obj{"format": 2, "content": "<p>rendered</p>", "markdown": "# Notes"}, "sort": 300000},
		},
		"folder":    "folder0000000001",
		"ownership": obj{"default": 0},
		"_stats": obj{"coreVersion": "13.351", "systemId": "dnd5e", "compendiumSource": "Compendium.mod.pack.JournalEntry.abc",
			"exportSource": obj{"worldId": "w", "uuid": "JournalEntry.xxt7YT2t76JxNTel", "coreVersion": "13.351", "systemId": "dnd5e"}},
	}
}

func TestJournalExportWithoutTopLevelID(t *testing.T) {
	t.Parallel()
	w := readDoc(t, "whatever.json", journalV13())
	if len(w.Journals) != 1 {
		t.Fatalf("journals = %d, want 1", len(w.Journals))
	}
	j := w.Journals[0]
	if j.ID != "xxt7YT2t76JxNTel" || j.Name != "The Old Mill" || j.Folder != "folder0000000001" {
		t.Errorf("journal = %+v", j)
	}
	if !j.Ownership.Known || j.Ownership.Default != OwnershipNone {
		t.Errorf("ownership = %+v", j.Ownership)
	}
	if j.CompendiumSource != "Compendium.mod.pack.JournalEntry.abc" {
		t.Errorf("compendium source = %q", j.CompendiumSource)
	}
	want := []Page{
		{ID: "pageA00000000000", Name: "Overview", Type: "text", HTML: "<p>Hello</p>", ShowTitle: false,
			Ownership: Ownership{Known: true, Default: OwnershipInherit}, Sort: 100000},
		{ID: "pageB00000000000", Name: "Handout", Type: "image", ShowTitle: true, Src: "worlds/w/assets/mill.webp",
			Caption: "The mill at dusk", Ownership: Ownership{Known: true, Default: OwnershipObserver}, Sort: 200000},
		{ID: "pageC00000000000", Name: "Notes", Type: "text", HTML: "<p>rendered</p>", Markdown: "# Notes", ShowTitle: true, Sort: 300000},
	}
	if !reflect.DeepEqual(j.Pages, want) {
		t.Errorf("pages =\n%+v\nwant\n%+v", j.Pages, want)
	}
	if w.System != "dnd5e" || w.CoreVersion != "13.351" {
		t.Errorf("system/core = %q/%q", w.System, w.CoreVersion)
	}
}

func TestExportIDFromFileNameAndSynthesized(t *testing.T) {
	t.Parallel()
	// A v11 export: ownership stripped, no _stats.exportSource; the id is
	// only in the file name.
	v11 := obj{"name": "Cellar", "pages": []any{}, "flags": obj{"exportSource": obj{"world": "w", "system": "pf2e", "coreVersion": "11.315"}}}
	w, err := Read([]File{
		{Name: "fvtt-JournalEntry-cellar-AbCdEf0123456789.json", Data: mustJSON(t, v11)},
		{Name: "renamed.json", Data: mustJSON(t, obj{"name": "Attic", "pages": []any{}})},
		{Name: "renamed (1).json", Data: mustJSON(t, obj{"name": "Barn", "pages": []any{}})},
		// Not an id: wrong length.
		{Name: "fvtt-JournalEntry-short-abc.json", Data: mustJSON(t, obj{"name": "Dock", "pages": []any{}})},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, j := range w.Journals {
		got[j.Name] = j.ID
		if j.Ownership.Known {
			t.Errorf("%s: ownership known without an ownership field", j.Name)
		}
	}
	if got["Cellar"] != "AbCdEf0123456789" {
		t.Errorf("Cellar id = %q, want the file name's", got["Cellar"])
	}
	ids := map[string]bool{}
	for _, name := range []string{"Attic", "Barn", "Dock"} {
		if got[name] == "" || ids[got[name]] {
			t.Errorf("%s: id %q is empty or not unique", name, got[name])
		}
		ids[got[name]] = true
	}
	if w.System != "pf2e" || w.CoreVersion != "11.315" {
		t.Errorf("system/core = %q/%q, want the v11 flags.exportSource values", w.System, w.CoreVersion)
	}
}

func TestJournalV9(t *testing.T) {
	t.Parallel()
	w := readDoc(t, "j.json", obj{
		"_id": "j9", "name": "Old Entry", "content": "<p>v9 text</p>", "img": "worlds/w/pic.png",
		"permission": obj{"default": 2, "userA": 3, "bogus": "x"},
		"flags":      obj{"core": obj{"sourceId": "Compendium.world.pack.abc"}},
	})
	j := w.Journals[0]
	if !j.Ownership.Known || j.Ownership.Default != OwnershipObserver || !reflect.DeepEqual(j.Ownership.Users, map[string]int{"userA": 3, "bogus": OwnershipNone}) {
		t.Errorf("ownership = %+v", j.Ownership)
	}
	if j.CompendiumSource != "Compendium.world.pack.abc" {
		t.Errorf("compendium source = %q", j.CompendiumSource)
	}
	if len(j.Pages) != 2 {
		t.Fatalf("pages = %+v, want a text and an image page", j.Pages)
	}
	if p := j.Pages[0]; p.Type != "text" || p.HTML != "<p>v9 text</p>" || p.Name != "Old Entry" || p.Ownership.Default != OwnershipInherit {
		t.Errorf("text page = %+v", p)
	}
	if p := j.Pages[1]; p.Type != "image" || p.Src != "worlds/w/pic.png" {
		t.Errorf("image page = %+v", p)
	}
}

func TestActorVersions(t *testing.T) {
	t.Parallel()
	w, err := Read([]File{
		{Name: "a.json", Data: mustJSON(t, obj{
			"_id": "actorNew", "name": "Gray Ooze", "type": "npc", "folder": "f1",
			"system":         obj{"details": obj{"biography": obj{"value": "<p>ooze</p>", "public": ""}, "cr": 0.5}},
			"prototypeToken": obj{"name": "Ooze"},
			"items":          []any{obj{"_id": "i1", "name": "Amorphous"}},
			"ownership":      obj{"default": 1},
			"_key":           "!actors!actorNew",
		})},
		{Name: "b.json", Data: mustJSON(t, obj{
			"_id": "actorOld", "name": "Ancient", "type": "character",
			"data": obj{"details": obj{"biography": obj{"value": "<p>old</p>"}}}, "token": obj{"name": "Anc"}, "items": []any{},
			"permission": obj{"default": 0},
		})},
		// pf2e source style: no _stats, no prototypeToken, no _key.
		{Name: "c.json", Data: mustJSON(t, obj{
			"_id": "actorPf2", "name": "Barkeep", "type": "npc", "items": []any{},
			"system": obj{"details": obj{"publicNotes": "<p>pours</p>", "privateNotes": "<p>spy</p>"}},
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Actors) != 3 {
		t.Fatalf("actors = %d, want 3", len(w.Actors))
	}
	by := map[string]Actor{}
	for _, a := range w.Actors {
		by[a.ID] = a
	}
	if a := by["actorNew"]; a.TokenName != "Ooze" || a.Type != "npc" || a.Folder != "f1" || a.Ownership.Default != OwnershipLimited {
		t.Errorf("v10+ actor = %+v", a)
	}
	bio, _ := by["actorNew"].System["details"].(map[string]any)["biography"].(map[string]any)["value"].(string)
	if bio != "<p>ooze</p>" {
		t.Errorf("system biography = %q", bio)
	}
	if cr := by["actorNew"].System["details"].(map[string]any)["cr"]; cr != 0.5 {
		t.Errorf("cr = %#v, want float64 0.5", cr)
	}
	if a := by["actorOld"]; a.TokenName != "Anc" || a.System["details"] == nil {
		t.Errorf("v9 actor = %+v, want data as System and token.name", a)
	}
	if a := by["actorPf2"]; a.System["details"] == nil || a.Ownership.Known {
		t.Errorf("pf2e actor = %+v", a)
	}
}

func sceneV13() obj {
	return obj{
		"_id": "scene13", "name": "Saltmarsh",
		"background": obj{"src": "worlds/w/maps/saltmarsh.webp", "offsetX": 10, "offsetY": -20, "fit": "fill", "scaleX": 1, "scaleY": 1, "rotation": 0},
		"width":      4000, "height": 3000, "padding": 0.25,
		"grid": obj{"type": 1, "size": 70},
		"notes": []any{
			obj{"_id": "note1", "entryId": "j1", "pageId": "p1", "x": 2150, "y": 1300, "text": "Old Mill"},
			obj{"_id": "note2", "entryId": nil, "x": 5, "y": 6.5, "text": "Free text"},
			obj{"_id": "note3", "entryId": "j1", "x": "left", "y": 1},
			"not a note",
		},
		"walls": []any{}, "journal": "j1", "journalEntryPage": "p1", "folder": "sf", "ownership": obj{"default": 2},
		"shiftX": 999,
	}
}

func TestSceneV13(t *testing.T) {
	t.Parallel()
	s := readDoc(t, "s.json", sceneV13()).Scenes[0]
	want := Scene{
		ID: "scene13", Name: "Saltmarsh", Folder: "sf", Ownership: Ownership{Known: true, Default: 2},
		Width: 4000, Height: 3000, Padding: 0.25, GridType: 1, GridSize: 70, OffsetX: 10, OffsetY: -20,
		Journal: "j1", JournalPage: "p1",
		Levels: []Level{{Src: "worlds/w/maps/saltmarsh.webp"}},
		Notes: []Note{
			{ID: "note1", EntryID: "j1", PageID: "p1", Text: "Old Mill", X: 2150, Y: 1300},
			{ID: "note2", Text: "Free text", X: 5, Y: 6.5},
		},
	}
	if !reflect.DeepEqual(s, want) {
		t.Errorf("scene =\n%+v\nwant\n%+v", s, want)
	}
}

func TestSceneTransformed(t *testing.T) {
	t.Parallel()
	for name, bg := range map[string]obj{
		"scaleX":   {"src": "a.png", "scaleX": 1.5},
		"scaleY":   {"src": "a.png", "scaleY": 0.5},
		"rotation": {"src": "a.png", "rotation": 90},
		"fit":      {"src": "a.png", "fit": "contain"},
	} {
		s := readDoc(t, "s.json", obj{"name": name, "grid": obj{}, "walls": []any{}, "background": bg}).Scenes[0]
		if !s.Transformed {
			t.Errorf("%s: Transformed = false", name)
		}
	}
	plain := readDoc(t, "s.json", obj{"name": "plain", "grid": obj{}, "walls": []any{}, "background": obj{"src": "a.png"}}).Scenes[0]
	if plain.Transformed {
		t.Errorf("a background with no transform fields reports Transformed")
	}
	if plain.GridType != 1 || plain.GridSize != 0 || plain.Padding != 0.25 {
		t.Errorf("defaults = type %d size %d padding %v", plain.GridType, plain.GridSize, plain.Padding)
	}
}

func TestSceneV9(t *testing.T) {
	t.Parallel()
	s := readDoc(t, "s.json", obj{
		"_id": "scene9", "name": "Cave", "img": "worlds/w/cave.jpg", "width": 2000, "height": 1000, "padding": 0.1,
		"gridType": 2, "grid": 50, "shiftX": 7, "shiftY": 8, "walls": []any{}, "notes": []any{},
		"permission": obj{"default": 0},
	}).Scenes[0]
	if s.GridType != 2 || s.GridSize != 50 || s.OffsetX != 7 || s.OffsetY != 8 || s.Padding != 0.1 {
		t.Errorf("v9 scene = %+v", s)
	}
	if !reflect.DeepEqual(s.Levels, []Level{{Src: "worlds/w/cave.jpg"}}) {
		t.Errorf("levels = %+v", s.Levels)
	}
}

func sceneV14() obj {
	return obj{
		"_id": "scene14", "name": "Slums", "width": 5000, "height": 3000, "padding": 0, "shiftX": 3, "shiftY": 4,
		"grid": obj{"type": 0, "size": 100}, "initialLevel": "upper",
		"levels": []any{
			obj{"_id": "roof", "name": "Roof", "sort": 300, "background": obj{"src": "m/roof.webp"}, "textures": obj{"scaleX": 1}},
			obj{"_id": "cellar", "name": "Cellar", "sort": 50, "background": obj{"src": "m/cellar.webp"}},
			obj{"_id": "void", "name": "Void", "sort": 10, "background": obj{"src": nil}},
			obj{"_id": "upper", "name": "Upper", "sort": 200, "background": obj{"src": "m/upper.webp"}, "textures": obj{"scaleX": 2, "fit": "fill"}},
		},
		"notes": []any{}, "walls": []any{},
	}
}

func TestSceneV14Levels(t *testing.T) {
	t.Parallel()
	s := readDoc(t, "s.json", sceneV14()).Scenes[0]
	want := []Level{
		{ID: "upper", Name: "Upper", Src: "m/upper.webp"},
		{ID: "cellar", Name: "Cellar", Src: "m/cellar.webp"},
		{ID: "roof", Name: "Roof", Src: "m/roof.webp"},
	}
	if !reflect.DeepEqual(s.Levels, want) {
		t.Errorf("levels = %+v, want %+v", s.Levels, want)
	}
	if s.OffsetX != 3 || s.OffsetY != 4 {
		t.Errorf("offset = %v,%v, want the v14 shiftX/shiftY", s.OffsetX, s.OffsetY)
	}
	if !s.Transformed {
		t.Errorf("Transformed = false, want the initial level's textures.scaleX=2 to count")
	}
	if s.GridType != 0 {
		t.Errorf("grid type = %d, want gridless 0", s.GridType)
	}

	// Without initialLevel the lowest sort that has an image leads.
	doc := sceneV14()
	delete(doc, "initialLevel")
	s = readDoc(t, "s.json", doc).Scenes[0]
	if s.Levels[0].ID != "cellar" || s.Transformed {
		t.Errorf("first level = %+v transformed=%v, want cellar and no transform", s.Levels[0], s.Transformed)
	}
}

// TestGenericSystemData: the parts of an actor's system data a biography can
// live in are decoded whole, with the types encoding/json gives them, and
// the rest of it is not decoded at all.
func TestGenericSystemData(t *testing.T) {
	t.Parallel()
	journal := `{
		"name": "Disclaimer", "_id": "plainJournal0001",
		"pages": [{"_id": "plainPage0000001", "name": "Text", "type": "text", "sort": 100000,
			"text": {"format": 1, "content": "<p>Folded scalar</p>"}, "ownership": {"default": -1}}],
		"ownership": {"default": 2},
		"_stats": {"coreVersion": "12.331", "systemId": "dnd5e"},
		"_key": "!journal!plainJournal0001"}`
	actor := `{
		"name": "Akra", "type": "character", "_id": "plainActor000001",
		"system": {
			"details": {"biography": {"value": "<p>cleric</p>"}, "level": 3, "born": "2001-12-14", "hp": null, "1": "numeric key"},
			"attributes": {"hp": 12}},
		"prototypeToken": {"name": "Akra"},
		"_key": "!actors!plainActor000001"}`
	// Content decides, not the name: a document needs no extension.
	w, err := Read([]File{{Name: "disclaimer.json", Data: []byte(journal)}, {Name: "akra", Data: []byte(actor)}})
	if err != nil {
		t.Fatal(err)
	}
	j := w.Journals[0]
	if j.ID != "plainJournal0001" || j.Ownership.Default != 2 || len(j.Pages) != 1 {
		t.Fatalf("journal = %+v", j)
	}
	if p := j.Pages[0]; p.HTML != "<p>Folded scalar</p>" || p.Sort != 100000 || p.Ownership.Default != -1 {
		t.Errorf("page = %+v", p)
	}
	a := w.Actors[0]
	details := a.System["details"].(map[string]any)
	if level, ok := details["level"].(float64); !ok || level != 3 {
		t.Errorf("level = %#v, want float64(3)", details["level"])
	}
	if _, ok := details["born"].(string); !ok {
		t.Errorf("born = %#v, want a string", details["born"])
	}
	if v, present := details["hp"]; !present || v != nil {
		t.Errorf("hp = %#v, want a nil that is present", v)
	}
	if details["1"] != "numeric key" {
		t.Errorf("numeric key lost: %#v", details)
	}
	if _, kept := a.System["attributes"]; kept {
		t.Errorf("system data outside the biography's reach was decoded: %#v", a.System)
	}
	if w.CoreVersion != "12.331" {
		t.Errorf("core = %q", w.CoreVersion)
	}

	// A part of the system data that is too large is dropped by itself; the
	// actor and the parts beside it stay.
	lim := smallLimits() // a subtree of 200 values
	big := "[" + strings.Repeat("{},", 300) + "{}]"
	w, err = readWith([]File{{Name: "a.json", Data: []byte(`{"name":"A","type":"npc","prototypeToken":{"name":"A"},"system":{"details":` + big + `,"bio":"kept"}}`)}}, lim)
	if err != nil || len(w.Actors) != 1 || w.Actors[0].System["details"] != nil || w.Actors[0].System["bio"] != "kept" {
		t.Errorf("oversized system data: err = %v, world = %+v", err, w)
	}
}

func adventure() obj {
	return obj{
		"_id": "adv0000000000001", "name": " Tides ", "description": "<p>x</p>",
		"folders": []any{obj{"_id": "f1", "name": "NPCs", "type": "Actor", "folder": nil, "sorting": "a"},
			obj{"_id": "f2", "name": "Villains", "type": "Actor", "folder": "f1"}},
		"journal": []any{journalWithID("advJ", "Chapter 1"), "journal/Chapter_2.json"},
		"actors":  []any{obj{"_id": "advA", "name": "Villain", "type": "npc", "folder": "f2", "system": obj{}}},
		"scenes":  []any{obj{"_id": "advS", "name": "Docks", "width": 100, "height": 100}},
		"items":   []any{obj{"_id": "advI", "name": "Sword"}},
		"_key":    "!adventures!adv0000000000001",
	}
}

func journalWithID(id, name string) obj {
	return obj{"_id": id, "name": name, "pages": []any{obj{"_id": "p1", "name": "P", "type": "text", "text": obj{"content": "<p>" + name + "</p>"}}}}
}

func TestAdventure(t *testing.T) {
	t.Parallel()
	w := readDoc(t, "tides.json", adventure())
	if w.Title != "Tides" {
		t.Errorf("title = %q, want the adventure's name", w.Title)
	}
	if len(w.Journals) != 1 || len(w.Actors) != 1 || len(w.Scenes) != 1 {
		t.Fatalf("got %d journals, %d actors, %d scenes", len(w.Journals), len(w.Actors), len(w.Scenes))
	}
	if f := w.Folders["f2"]; f.Name != "Villains" || f.Parent != "f1" || f.Type != "Actor" {
		t.Errorf("folder f2 = %+v", f)
	}
	if len(w.Folders) != 2 || w.IgnoredFiles != 0 {
		t.Errorf("folders = %d ignored = %d", len(w.Folders), w.IgnoredFiles)
	}

	// Two adventures have no single title; a world.json overrules either way.
	other := adventure()
	other["_id"], other["name"] = "adv2", "Other"
	other["journal"] = []any{journalWithID("advJ2", "X")}
	two, err := Read([]File{{Name: "a.json", Data: mustJSON(t, adventure())}, {Name: "b.json", Data: mustJSON(t, other)}})
	if err != nil {
		t.Fatal(err)
	}
	if two.Title != "" {
		t.Errorf("title = %q with two adventures, want empty", two.Title)
	}
	titled, err := Read([]File{
		{Name: "a.json", Data: mustJSON(t, adventure())},
		{Name: "world.json", Data: mustJSON(t, obj{"title": "My World", "system": "pf2e", "coreVersion": "13.1"})},
	})
	if err != nil {
		t.Fatal(err)
	}
	if titled.Title != "My World" || titled.System != "pf2e" || titled.CoreVersion != "13.1" {
		t.Errorf("world.json not applied: %q %q %q", titled.Title, titled.System, titled.CoreVersion)
	}
}

func TestTopLevelArrayAndDuplicates(t *testing.T) {
	t.Parallel()
	w := readDoc(t, "all.json", []any{
		journalWithID("dup", "First"),
		journalWithID("dup", "Second"),
		journalWithID("b", "Beta"),
		journalWithID("a", "Beta"),
		journalWithID("c", "Alpha"),
		42, "noise", obj{"unrelated": true},
	})
	var got []string
	for _, j := range w.Journals {
		got = append(got, j.Name+"/"+j.ID)
	}
	want := []string{"Alpha/c", "Beta/a", "Beta/b", "First/dup"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("journals = %v, want %v (first duplicate wins, sorted by name then id)", got, want)
	}
}

func TestSniff(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		doc  obj
		want kind
	}{
		{"key journal", obj{"_key": "!journal!a"}, kindJournal},
		{"key actors", obj{"_key": "!actors!a"}, kindActor},
		{"key scenes", obj{"_key": "!scenes!a"}, kindScene},
		{"key folders", obj{"_key": "!folders!a"}, kindFolder},
		{"key adventures", obj{"_key": "!adventures!a"}, kindAdventure},
		{"key beats shape", obj{"_key": "!items!a", "pages": []any{}}, kindNone},
		{"embedded key alone", obj{"_key": "!journal.pages!a.b", "name": "p"}, kindNone},
		{"uuid journal", obj{"_stats": obj{"exportSource": obj{"uuid": "JournalEntry.abc"}}}, kindJournal},
		{"uuid actor", obj{"_stats": obj{"exportSource": obj{"uuid": "Actor.abc"}}}, kindActor},
		{"uuid scene", obj{"_stats": obj{"exportSource": obj{"uuid": "Scene.abc"}}}, kindScene},
		{"uuid item beats shape", obj{"_stats": obj{"exportSource": obj{"uuid": "Item.abc"}}, "pages": []any{}}, kindNone},
		{"shape journal", obj{"pages": []any{}}, kindJournal},
		{"shape journal v9", obj{"name": "x", "content": "<p></p>"}, kindJournal},
		{"shape chat message", obj{"name": "x", "content": "hi", "speaker": obj{}}, kindNone},
		{"shape macro", obj{"name": "x", "content": "hi", "type": "script"}, kindNone},
		{"shape actor token", obj{"prototypeToken": obj{}}, kindActor},
		{"shape actor items", obj{"type": "npc", "items": []any{}, "system": obj{}}, kindActor},
		{"shape actor v9", obj{"type": "npc", "token": obj{}, "data": obj{}}, kindActor},
		{"shape item", obj{"type": "weapon", "system": obj{}, "name": "Sword"}, kindNone},
		{"shape scene", obj{"grid": obj{}, "walls": []any{}}, kindScene},
		{"shape scene v14", obj{"grid": obj{}, "levels": []any{}}, kindScene},
		{"shape scene v9", obj{"gridType": 1, "grid": 100, "notes": []any{}}, kindScene},
		{"shape folder", obj{"sorting": "a", "type": "JournalEntry"}, kindFolder},
		{"shape folder bad type", obj{"sorting": "a", "type": "Nope"}, kindNone},
		{"shape adventure", obj{"actors": []any{}, "journal": []any{}, "scenes": []any{}}, kindAdventure},
		{"shape table", obj{"results": []any{}, "formula": "1d6"}, kindNone},
		{"empty", obj{}, kindNone},
	}
	for _, c := range cases {
		if got := sniff(c.doc); got != c.want {
			t.Errorf("%s: sniff = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestLenientTypes(t *testing.T) {
	t.Parallel()
	// Every field carries the wrong JSON type; none of it may be an error.
	w, err := Read([]File{
		{Name: "j.json", Data: mustJSON(t, obj{
			"_key": "!journal!weird", "name": 7, "folder": []any{1}, "ownership": "all", "_stats": "none", "flags": 3,
			"pages": []any{nil, 4, obj{"name": obj{}, "type": 9, "text": "plain", "title": "x", "sort": "first", "src": 1, "image": []any{}, "ownership": obj{"default": "x", "u": 2.4, "v": 99}},
				obj{"_id": "p", "text": obj{"format": "2", "markdown": "# no", "content": 5}},
				obj{"_id": "p"}},
		})},
		{Name: "a.json", Data: mustJSON(t, obj{"_key": "!actors!weird", "name": nil, "type": 1, "system": "x", "data": 5, "prototypeToken": "t", "token": []any{}})},
		{Name: "s.json", Data: mustJSON(t, obj{"_key": "!scenes!weird", "width": "wide", "height": 1e300, "padding": 7, "grid": "x", "background": "bg.png",
			"levels": obj{}, "notes": obj{}, "journal": 1, "initialLevel": 2, "shiftX": "a"})},
		{Name: "f.json", Data: mustJSON(t, obj{"_key": "!folders!weird", "name": 1, "type": nil, "folder": obj{}})},
	})
	if err != nil {
		t.Fatal(err)
	}
	j := w.Journals[0]
	if j.ID != "weird" || j.Name != "" || j.Folder != "" || j.Ownership.Known {
		t.Errorf("journal = %+v", j)
	}
	// The second "p" repeats an id and is dropped; the first one wins.
	if len(j.Pages) != 2 {
		t.Fatalf("pages = %+v", j.Pages)
	}
	if p := j.Pages[0]; p.Type != "text" || !p.ShowTitle || p.HTML != "" || !reflect.DeepEqual(p.Ownership, Ownership{Known: true, Users: map[string]int{"u": 0, "v": 0}}) {
		t.Errorf("page 0 = %+v", p)
	}
	if p := j.Pages[1]; p.Markdown != "" || p.HTML != "" {
		t.Errorf("page 1 = %+v, want a string format not to enable markdown", p)
	}
	if j.Pages[1].ID != "p" || j.Pages[0].ID == "" || j.Pages[0].ID == "p" {
		t.Errorf("page ids = %q %q, want a stand-in and p", j.Pages[0].ID, j.Pages[1].ID)
	}
	if a := w.Actors[0]; a.System != nil || a.TokenName != "" || a.Type != "" {
		t.Errorf("actor = %+v", a)
	}
	if s := w.Scenes[0]; s.Width != 0 || s.Height != 0 || s.Padding != 0.5 || s.GridSize != 0 || len(s.Levels) != 0 || len(s.Notes) != 0 || s.OffsetX != 0 {
		t.Errorf("scene = %+v", s)
	}
	if f := w.Folders["weird"]; f.Name != "" || f.Parent != "" {
		t.Errorf("folder = %+v", f)
	}
}

func TestSystemAndCoreVersionFallbacks(t *testing.T) {
	t.Parallel()
	doc := func(id, system, core string) obj {
		j := journalWithID(id, id)
		j["_stats"] = obj{"systemId": system, "coreVersion": core}
		return j
	}
	w := readDoc(t, "all.json", []any{
		doc("a", "pf2e", "9.280"), doc("b", "dnd5e", "13.351"), doc("c", "dnd5e", "12.331"), doc("d", "pf2e", "13.99"), doc("e", "", "garbage"),
	})
	if w.System != "dnd5e" {
		t.Errorf("system = %q, want the tie to go to the smaller id", w.System)
	}
	if w.CoreVersion != "13.351" {
		t.Errorf("core = %q, want the numerically highest", w.CoreVersion)
	}
}

func TestIgnoredAndEmpty(t *testing.T) {
	t.Parallel()
	if _, err := Read(nil); !errors.Is(err, ErrNoDocuments) {
		t.Errorf("Read(nil) = %v, want ErrNoDocuments", err)
	}
	// Folders alone are not a campaign.
	if _, err := Read([]File{{Name: "f.json", Data: mustJSON(t, obj{"_key": "!folders!f", "name": "x", "type": "Actor"})}}); !errors.Is(err, ErrNoDocuments) {
		t.Errorf("folders only: %v, want ErrNoDocuments", err)
	}
	w, err := Read([]File{
		{Name: "j.json", Data: mustJSON(t, journalWithID("j", "J"))},
		{Name: "table.json", Data: mustJSON(t, obj{"results": []any{}})},
		{Name: "broken.json", Data: []byte(`{"pages": [`)},
		{Name: "notes.yml", Data: []byte("just: prose\n")},
		{Name: "notes.md", Data: []byte("name: prose\npages: []\n")},
		{Name: "LICENSE", Data: []byte("name: prose\npages: []\n")},
		{Name: "module.json", Data: mustJSON(t, obj{"id": "m"})},
		{Name: "readme.txt", Data: []byte("hello there")},
		{Name: "map.png", Data: []byte("\x89PNG\r\n\x1a\n\x00\x00")},
		{Name: "untitled", Data: []byte(`{"nothing": "here"}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if w.IgnoredFiles != 4 || w.YAMLFiles != 1 {
		t.Errorf("ignored = %d, YAML = %d, want 4 (table.json, broken.json, notes.yml, the unnamed JSON) and 1", w.IgnoredFiles, w.YAMLFiles)
	}
	if len(w.Journals) != 1 {
		t.Errorf("%d journals, want 1: text that is not JSON is no document, whatever it would parse as", len(w.Journals))
	}
	// Text under another name than a document's is an asset like any other
	// file; a YAML file is not even that.
	for name, want := range map[string]bool{"readme.txt": true, "notes.md": true, "LICENSE": true, "notes.yml": false} {
		if _, ok := w.Asset(name); ok != want {
			t.Errorf("asset %s: found = %v, want %v", name, ok, want)
		}
	}
	if data, ok := w.Asset("worlds/w/map.png"); !ok || !strings.HasPrefix(string(data), "\x89PNG") {
		t.Errorf("a loose image upload should serve as an asset")
	}
}

// TestSystemDataIsPruned pins what of an actor's system data is decoded: the
// members a biography can live in, each only while it is small.
func TestSystemDataIsPruned(t *testing.T) {
	t.Parallel()
	big := make([]any, 2000)
	for i := range big {
		big[i] = float64(i)
	}
	actor := func(system obj) []File {
		return []File{{Name: "a.json", Data: mustJSON(t, obj{"_id": "a", "name": "Fat", "type": "npc", "items": []any{}, "system": system})}}
	}
	lim := smallLimits()
	lim.document, lim.expanded = 1<<20, 4<<20
	// Bulk outside the kept members costs nothing, however much there is.
	w, err := readWith(actor(obj{"junk": big, "attributes": obj{"hp": big}, "bio": "short"}), lim)
	if err != nil {
		t.Fatalf("junk beside the biography: %v", err)
	}
	if got := w.Actors[0].System; !reflect.DeepEqual(got, map[string]any{"bio": "short"}) {
		t.Errorf("system = %#v, want only the biography member", got)
	}
	// A kept member with more values than a biography ever has is dropped,
	// alone: its siblings stay.
	w, err = readWith(actor(obj{"details": obj{"junk": big}, "notes": "kept"}), lim)
	if err != nil {
		t.Fatalf("oversized details: %v", err)
	}
	if got := w.Actors[0].System; got["details"] != nil || got["notes"] != "kept" {
		t.Errorf("system = %#v, want details dropped and notes kept", got)
	}
	// No system data worth keeping is no system data.
	w, err = readWith(actor(obj{"junk": big}), lim)
	if err != nil || w.Actors[0].System != nil {
		t.Errorf("system = %#v, err = %v, want nil", w.Actors[0].System, err)
	}
}

func TestDeepNestingIsCapped(t *testing.T) {
	t.Parallel()
	deep := strings.Repeat(`{"a":`, 500) + `1` + strings.Repeat(`}`, 500)
	doc := `{"_id":"a","name":"Deep","type":"npc","items":[],"system":{"details":` + deep + `,"bio":"x"}}`
	w, err := Read([]File{{Name: "a.json", Data: []byte(doc)}})
	if err != nil {
		t.Fatal(err)
	}
	if sys := w.Actors[0].System; sys["details"] != nil || sys["bio"] != "x" {
		t.Errorf("system = %#v, want the too deeply nested member dropped", sys)
	}
	// The same nesting where the model expects documents: decoding stops at
	// the depth cap instead of following it down.
	nested := strings.Repeat(`{"pages":[`, 500) + strings.Repeat(`]}`, 500)
	if _, err := Read([]File{{Name: "j.json", Data: []byte(`{"_id":"j","name":"J","pages":[` + nested + `]}`)}}); err != nil {
		t.Errorf("deeply nested pages: %v", err)
	}
	// Past encoding/json's own nesting limit the document is simply not one.
	hostile := strings.Repeat("[", 200000)
	if _, err := Read([]File{{Name: "a.json", Data: []byte(hostile)}}); !errors.Is(err, ErrNoDocuments) {
		t.Errorf("err = %v", err)
	}
}

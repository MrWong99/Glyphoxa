package fvtt

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Tests for what happens when one id arrives more than once: the document
// that is kept answers for every copy's ownership.

func nedbLines(t testing.TB, docs ...any) []byte {
	t.Helper()
	var out []byte
	for _, d := range docs {
		out = append(append(out, mustJSON(t, d)...), '\n')
	}
	return out
}

func findPage(t testing.TB, j Journal, id string) Page {
	t.Helper()
	for _, p := range j.Pages {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("journal %q has no page %q (pages %v)", j.ID, id, pageNames(j))
	return Page{}
}

// withOwnership returns doc with its ownership set; nil leaves it out, as a
// v11 export does.
func withOwnership(doc obj, own any) obj {
	out := obj{}
	for k, v := range doc {
		out[k] = v
	}
	if own != nil {
		out["ownership"] = own
	}
	return out
}

func TestRepeatedPageCarriesTightestOwnership(t *testing.T) {
	t.Parallel()
	public := obj{"default": 2}
	cases := []struct {
		name          string
		journal       any
		first, second any
		want          Ownership
	}{
		{"hidden copy second", public, obj{"default": 2}, obj{"default": 0}, Ownership{Known: true, Default: 0}},
		{"hidden copy first", public, obj{"default": 0}, obj{"default": 3}, Ownership{Known: true, Default: 0}},
		{"inherit then hidden", public, obj{"default": -1}, obj{"default": 0}, Ownership{Known: true, Default: 0}},
		{"hidden then inherit", public, obj{"default": 0}, obj{"default": -1}, Ownership{Known: true, Default: 0}},
		{"explicit above the journal, then inherit", public, obj{"default": 3}, obj{"default": -1}, Ownership{Known: true, Default: 2}},
		{"inherit, then explicit above the journal", public, obj{"default": -1}, obj{"default": 3}, Ownership{Known: true, Default: 2}},
		{"both inherit", public, obj{"default": -1}, obj{"default": -1}, Ownership{Known: true, Default: OwnershipInherit}},
		{"inherit and absent", public, obj{"default": -1}, nil, Ownership{Known: true, Default: OwnershipInherit}},
		{"absent and inherit", public, nil, obj{"default": -1}, Ownership{}},
		{"both absent", public, nil, nil, Ownership{}},
		{"absent then hidden", public, nil, obj{"default": 0}, Ownership{Known: true, Default: 0}},
		{"hidden then absent", obj{"default": 3}, obj{"default": 0}, nil, Ownership{Known: true, Default: 0}},
		{"inherit under a journal without ownership", nil, obj{"default": 3}, obj{"default": -1}, Ownership{Known: true, Default: OwnershipNone}},
		{"inherit under a journal with a locked-out user", obj{"default": 3, "player": 0}, obj{"default": 3}, obj{"default": -1}, Ownership{Known: true, Default: 0}},
		{"identical with users", public, obj{"default": -1, "gm": 3}, obj{"default": -1, "gm": 3}, Ownership{Known: true, Default: OwnershipInherit, Users: map[string]int{"gm": 3}}},
		{"a user below the default", public, obj{"default": 2}, obj{"default": 2, "player": 0}, Ownership{Known: true, Default: 0}},
		{"a user who inherits", obj{"default": 1}, obj{"default": 2}, obj{"default": 2, "player": -1}, Ownership{Known: true, Default: 1}},
		{"users only differ upward", public, obj{"default": 2, "gm": 3}, obj{"default": 2, "other": 3}, Ownership{Known: true, Default: 2}},
	}
	for _, c := range cases {
		journal := withOwnership(obj{
			"_id": "jjjjjjjjjjjjjjjj", "name": "J",
			"pages": []any{
				withOwnership(obj{"_id": "p", "name": "kept", "text": obj{"content": "<p>kept</p>"}}, c.first),
				obj{"_id": "q", "name": "bystander", "ownership": obj{"default": 3}},
				withOwnership(obj{"_id": "p", "name": "dropped", "text": obj{"content": "<p>dropped</p>"}}, c.second),
			},
		}, c.journal)
		w := readDoc(t, "j.json", journal)
		p := findPage(t, w.Journals[0], "p")
		if p.Name != "kept" || p.HTML != "<p>kept</p>" {
			t.Errorf("%s: kept page is %q / %q, want the first listed", c.name, p.Name, p.HTML)
		}
		if !reflect.DeepEqual(p.Ownership, c.want) {
			t.Errorf("%s: ownership = %+v, want %+v", c.name, p.Ownership, c.want)
		}
		if q := findPage(t, w.Journals[0], "q"); !reflect.DeepEqual(q.Ownership, Ownership{Known: true, Default: 3}) {
			t.Errorf("%s: bystander page ownership = %+v, want it untouched", c.name, q.Ownership)
		}
		if len(w.Journals[0].Pages) != 2 {
			t.Errorf("%s: %d pages, want 2", c.name, len(w.Journals[0].Pages))
		}
	}
}

// Three copies, and the order they come in, must not matter: the result is
// the lowest of them.
func TestRepeatedPageManyCopies(t *testing.T) {
	t.Parallel()
	levels := []int{3, 2, 0, -1, 3}
	for shift := range levels {
		var pages []any
		for i := range levels {
			pages = append(pages, obj{"_id": "p", "name": "copy", "ownership": obj{"default": levels[(i+shift)%len(levels)]}})
		}
		w := readDoc(t, "j.json", obj{"_id": "j", "name": "J", "ownership": obj{"default": 2}, "pages": pages})
		if got, want := w.Journals[0].Pages[0].Ownership, (Ownership{Known: true, Default: 0}); !reflect.DeepEqual(got, want) {
			t.Errorf("shift %d: ownership = %+v, want %+v", shift, got, want)
		}
	}
}

func TestRepeatedPageOwnershipInEveryFormat(t *testing.T) {
	t.Parallel()
	const j = "jjjjjjjjjjjjjjjj"
	journal := obj{
		"_id": j, "name": "J", "ownership": obj{"default": 2},
		"pages": []any{
			obj{"_id": "p", "name": "kept", "ownership": obj{"default": 2}},
			obj{"_id": "p", "name": "dropped", "ownership": obj{"default": 0}},
		},
	}
	level := func(compact bool) []File {
		return []File{{Name: "w.zip", Data: zipOf(t, levelDB(t, "w/data/journal", compact, map[string]any{
			"!journal!" + j: obj{"_id": j, "name": "J", "ownership": obj{"default": 2}, "pages": []any{
				"p",
				// An inline document under the id of a stored one.
				obj{"_id": "p", "name": "dropped", "ownership": obj{"default": 0}},
			}},
			"!journal.pages!" + j + ".p": obj{"_id": "p", "name": "kept", "ownership": obj{"default": 2}},
		})...)}}
	}
	sources := map[string][]File{
		"json":  {{Name: "j.json", Data: mustJSON(t, journal)}},
		"array": {{Name: "docs.json", Data: mustJSON(t, []any{journal})}},
		"adventure": {{Name: "adv.json", Data: mustJSON(t, obj{
			"name": "Adv", "actors": []any{}, "folders": []any{}, "scenes": []any{}, "journal": []any{journal},
		})}},
		"nedb":          {{Name: "w.zip", Data: zipOf(t, entry{"w/data/journal.db", nedbLines(t, journal)})}},
		"leveldb log":   level(false),
		"leveldb table": level(true),
	}
	for name, files := range sources {
		w, err := Read(files)
		if err != nil {
			t.Errorf("%s: Read: %v", name, err)
			continue
		}
		if len(w.Journals) != 1 || len(w.Journals[0].Pages) != 1 {
			t.Errorf("%s: want one journal with one page, got %+v", name, w.Journals)
			continue
		}
		p := w.Journals[0].Pages[0]
		if want := (Ownership{Known: true, Default: 0}); p.Name != "kept" || !reflect.DeepEqual(p.Ownership, want) {
			t.Errorf("%s: page %q ownership = %+v, want the first page with %+v", name, p.Name, p.Ownership, want)
		}
	}
}

// docOwnerships lists every document's "kind/id/name" with its ownership.
func docOwnerships(w *World) map[string]Ownership {
	out := map[string]Ownership{}
	for _, d := range w.Journals {
		out["journal/"+d.ID+"/"+d.Name] = d.Ownership
	}
	for _, d := range w.Actors {
		out["actor/"+d.ID+"/"+d.Name] = d.Ownership
	}
	for _, d := range w.Scenes {
		out["scene/"+d.ID+"/"+d.Name] = d.Ownership
	}
	return out
}

func threeKinds(name string, own any) []any {
	return []any{
		withOwnership(obj{"_id": "dddddddddddddddd", "name": name, "pages": []any{}}, own),
		withOwnership(obj{"_id": "dddddddddddddddd", "name": name, "type": "npc", "prototypeToken": obj{}, "system": obj{}}, own),
		withOwnership(obj{"_id": "dddddddddddddddd", "name": name, "width": 10, "height": 10, "grid": obj{"type": 1, "size": 5}, "walls": []any{}}, own),
	}
}

func TestRepeatedDocumentCarriesTightestOwnership(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		first, second any
		want          Ownership
	}{
		{"hidden copy second", obj{"default": 2}, obj{"default": 0}, Ownership{Known: true, Default: 0}},
		{"hidden copy first", obj{"default": 0, "gm": 3}, obj{"default": 3}, Ownership{Known: true, Default: 0}},
		{"limited beats observer", obj{"default": 2}, obj{"default": 1}, Ownership{Known: true, Default: 1}},
		{"identical", obj{"default": 2, "gm": 3}, obj{"default": 2, "gm": 3}, Ownership{Known: true, Default: 2, Users: map[string]int{"gm": 3}}},
		{"users only differ upward", obj{"default": 2, "gm": 3}, obj{"default": 2, "other": 3}, Ownership{Known: true, Default: 2}},
		{"a user below the default", obj{"default": 2}, obj{"default": 2, "player": 0}, Ownership{Known: true, Default: 0}},
		{"both without ownership", nil, nil, Ownership{}},
		{"public then without ownership", obj{"default": 3}, nil, Ownership{Known: true, Default: OwnershipNone}},
		{"without ownership then public", nil, obj{"default": 3}, Ownership{Known: true, Default: OwnershipNone}},
		{"v9 permission", obj{"default": 2}, nil, Ownership{Known: true, Default: 0}},
	}
	for _, c := range cases {
		first, second := threeKinds("first", c.first), threeKinds("second", c.second)
		if c.name == "v9 permission" {
			second = threeKinds("second", nil)
			for _, d := range second {
				d.(obj)["permission"] = obj{"default": 0}
			}
		}
		adventure := func(docs []any) obj {
			return obj{"name": "A", "folders": []any{}, "journal": docs[0:1], "actors": docs[1:2], "scenes": docs[2:3]}
		}
		sources := map[string][]File{
			"one array": {{Name: "all.json", Data: mustJSON(t, append(append([]any{}, first...), second...))}},
			"two files": {
				{Name: "a.json", Data: mustJSON(t, first)},
				{Name: "b.json", Data: mustJSON(t, second)},
			},
			"two adventures": {
				{Name: "a.json", Data: mustJSON(t, adventure(first))},
				{Name: "b.json", Data: mustJSON(t, adventure(second))},
			},
			// The world's own databases are read before a loose export.
			"world and export": {{Name: "w.zip", Data: zipOf(t,
				entry{"w/exports/2024/all.json", mustJSON(t, second)},
				entry{"w/data/journal.db", nedbLines(t, first[0])},
				entry{"w/data/actors.db", nedbLines(t, first[1])},
				entry{"w/data/scenes.db", nedbLines(t, first[2])},
			)}},
			"two worlds in one zip": {{Name: "w.zip", Data: zipOf(t,
				entry{"a/data/journal.db", nedbLines(t, first[0])},
				entry{"a/data/actors.db", nedbLines(t, first[1])},
				entry{"a/data/scenes.db", nedbLines(t, first[2])},
				entry{"b/data/journal.db", nedbLines(t, second[0])},
				entry{"b/data/actors.db", nedbLines(t, second[1])},
				entry{"b/data/scenes.db", nedbLines(t, second[2])},
			)}},
		}
		for name, files := range sources {
			w, err := Read(files)
			if err != nil {
				t.Errorf("%s, %s: Read: %v", c.name, name, err)
				continue
			}
			want := map[string]Ownership{
				"journal/dddddddddddddddd/first": c.want,
				"actor/dddddddddddddddd/first":   c.want,
				"scene/dddddddddddddddd/first":   c.want,
			}
			if got := docOwnerships(w); !reflect.DeepEqual(got, want) {
				t.Errorf("%s, %s:\n got %+v\nwant %+v", c.name, name, got, want)
			}
		}
	}
}

func TestRepeatedDocumentAcrossLevelDBWorlds(t *testing.T) {
	t.Parallel()
	const id = "dddddddddddddddd"
	for name, compact := range map[string]bool{"log": false, "table": true} {
		var entries []entry
		for dir, level := range map[string]int{"a": 2, "b": 0} {
			pageLevel := OwnershipInherit
			if dir == "b" {
				pageLevel = OwnershipNone
			}
			entries = append(entries, levelDB(t, dir+"/data/journal", compact, map[string]any{
				"!journal!" + id:              obj{"_id": id, "name": dir, "ownership": obj{"default": level}, "pages": []any{"p"}},
				"!journal.pages!" + id + ".p": obj{"_id": "p", "name": "page of " + dir, "ownership": obj{"default": pageLevel}},
			})...)
			entries = append(entries, levelDB(t, dir+"/data/actors", compact, map[string]any{
				"!actors!" + id: obj{"_id": id, "name": dir, "type": "npc", "ownership": obj{"default": level}},
			})...)
			entries = append(entries, levelDB(t, dir+"/data/scenes", compact, map[string]any{
				"!scenes!" + id: obj{"_id": id, "name": dir, "width": 10, "height": 10, "ownership": obj{"default": level}},
			})...)
		}
		w := readZip(t, entries...)
		want := Ownership{Known: true, Default: 0}
		wantAll := map[string]Ownership{"journal/" + id + "/a": want, "actor/" + id + "/a": want, "scene/" + id + "/a": want}
		if got := docOwnerships(w); !reflect.DeepEqual(got, wantAll) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, wantAll)
		}
		// World a's page inherits a public journal; world b's copy of the
		// page is hidden outright.
		if p := findPage(t, w.Journals[0], "p"); p.Name != "page of a" || !reflect.DeepEqual(p.Ownership, want) {
			t.Errorf("%s: page %q ownership = %+v, want world a's page with %+v", name, p.Name, p.Ownership, want)
		}
	}
}

// Within one database two keys can hold values that claim the same _id.
func TestLevelDBValuesSharingAnID(t *testing.T) {
	t.Parallel()
	const id = "zzzzzzzzzzzzzzzz"
	for name, compact := range map[string]bool{"log": false, "table": true} {
		w := readZip(t, levelDB(t, "w/data/journal", compact, map[string]any{
			"!journal!aaaaaaaaaaaaaaaa": obj{"_id": id, "name": "first", "ownership": obj{"default": 2}, "pages": []any{}},
			"!journal!" + id:            obj{"name": "second", "ownership": obj{"default": 0, "gm": 3}, "pages": []any{}},
		})...)
		want := map[string]Ownership{"journal/" + id + "/first": {Known: true, Default: 0}}
		if got := docOwnerships(w); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, want)
		}
	}
}

// A second copy of a journal can hide a page the first copy shows.
func TestRepeatedJournalCarriesTightestPageOwnership(t *testing.T) {
	t.Parallel()
	copyOf := func(name string, own any, pages ...any) obj {
		return withOwnership(obj{"_id": "jjjjjjjjjjjjjjjj", "name": name, "pages": pages}, own)
	}
	page := func(id string, own any) obj {
		return withOwnership(obj{"_id": id, "name": id, "sort": 1}, own)
	}
	cases := []struct {
		name          string
		first, second obj
		journal       Ownership
		pages         map[string]Ownership
	}{
		{
			"page hidden in the second copy",
			copyOf("first", obj{"default": 2}, page("a", obj{"default": 2}), page("b", obj{"default": -1}), page("c", obj{"default": -1})),
			copyOf("second", obj{"default": 2}, page("b", obj{"default": 0}), page("a", obj{"default": 0}), page("only-second", obj{"default": 0})),
			Ownership{Known: true, Default: 2},
			map[string]Ownership{
				"a": {Known: true, Default: 0},
				"b": {Known: true, Default: 0},
				"c": {Known: true, Default: OwnershipInherit},
			},
		},
		{
			"page inherits a hidden second journal",
			copyOf("first", obj{"default": 2}, page("a", obj{"default": 3}), page("b", obj{"default": -1})),
			copyOf("second", obj{"default": 0}, page("a", obj{"default": -1}), page("b", obj{"default": -1})),
			Ownership{Known: true, Default: 0},
			map[string]Ownership{
				"a": {Known: true, Default: 0},
				"b": {Known: true, Default: OwnershipInherit},
			},
		},
		{
			"second copy lists the page twice",
			copyOf("first", obj{"default": 2}, page("a", obj{"default": 2})),
			copyOf("second", obj{"default": 2}, page("a", obj{"default": 2}), page("a", obj{"default": 1})),
			Ownership{Known: true, Default: 2},
			map[string]Ownership{"a": {Known: true, Default: 1}},
		},
		{
			"second copy without ownership",
			copyOf("first", obj{"default": 2}, page("a", obj{"default": 2}), page("b", nil)),
			copyOf("second", nil, page("a", nil), page("b", nil)),
			Ownership{Known: true, Default: 0},
			map[string]Ownership{"a": {Known: true, Default: 0}, "b": {}},
		},
	}
	for _, c := range cases {
		for name, files := range map[string][]File{
			"array":     {{Name: "all.json", Data: mustJSON(t, []any{c.first, c.second})}},
			"two files": {{Name: "a.json", Data: mustJSON(t, c.first)}, {Name: "b.json", Data: mustJSON(t, c.second)}},
		} {
			w, err := Read(files)
			if err != nil || len(w.Journals) != 1 {
				t.Errorf("%s, %s: Read: %v, world %+v", c.name, name, err, w)
				continue
			}
			j := w.Journals[0]
			if j.Name != "first" || !reflect.DeepEqual(j.Ownership, c.journal) {
				t.Errorf("%s, %s: journal %q ownership = %+v, want the first with %+v", c.name, name, j.Name, j.Ownership, c.journal)
			}
			got := map[string]Ownership{}
			for _, p := range j.Pages {
				got[p.ID] = p.Ownership
			}
			if !reflect.DeepEqual(got, c.pages) {
				t.Errorf("%s, %s: pages\n got %+v\nwant %+v", c.name, name, got, c.pages)
			}
		}
	}
}

// Within one NeDB file the lines for an id are that document's history, not
// copies of it: the last line is what the world holds, and an earlier, more
// restrictive state does not come back.
func TestNeDBHistoryIsNotMerged(t *testing.T) {
	t.Parallel()
	doc := func(level int) obj {
		return obj{"_id": "dddddddddddddddd", "name": "J", "ownership": obj{"default": level}, "content": "<p>x</p>"}
	}
	w := readZip(t, entry{"w/data/journal.db", nedbLines(t, doc(0), doc(1), doc(3))})
	if got, want := w.Journals[0].Ownership, (Ownership{Known: true, Default: 3}); !reflect.DeepEqual(got, want) {
		t.Errorf("ownership = %+v, want the last line's %+v", got, want)
	}
}

// A pin's visibility follows what it links to. When one note id is listed
// with two different links, nothing says which is meant, so no pin is made
// of it at all.
func TestRepeatedNoteWithAnotherLinkIsDropped(t *testing.T) {
	t.Parallel()
	note := func(id, text, entry, page string, placed bool) obj {
		n := obj{"text": text}
		if id != "" {
			n["_id"] = id
		}
		if entry != "" {
			n["entryId"] = entry
		}
		if page != "" {
			n["pageId"] = page
		}
		if placed {
			n["x"], n["y"] = 1, 1
		}
		return n
	}
	scene := func(name string, notes ...any) obj {
		return obj{"_id": "ssssssssssssssss", "name": name, "width": 100, "height": 100, "grid": obj{"type": 1, "size": 50}, "notes": notes, "walls": []any{}}
	}
	long := strings.Repeat("x", maxLineBytes+1)
	first := scene("first",
		note("same", "same link", "public", "p", true),
		note("same", "same link again", "public", "p", true),
		note("entry", "other entry", "public", "", true),
		note("entry", "other entry again", "hidden", "", true),
		note("page", "other page", "public", "p", true),
		note("page", "other page again", "public", "q", true),
		note("free", "free text", "", "", true),
		note("free", "free text, then linked", "hidden", "", true),
		// The first listing cannot be placed, the second can: its link still
		// has to agree with the first's.
		note("late", "unplaceable", "hidden", "", false),
		note("late", "placed", "public", "", true),
		note("long", "kept until a link too long to be one", "public", "", true),
		note("long", "over-long link", long, "", true),
		note("third", "one", "public", "", true),
		note("third", "two", "public", "", true),
		note("third", "three", "hidden", "", true),
		note("third", "four", "public", "", true),
		note("", "anonymous", "public", "", true),
		note("", "anonymous", "hidden", "", true),
		note("alone", "alone", "hidden", "", true),
	)
	want := []string{"same=same link", "note-17=anonymous", "note-18=anonymous", "alone=alone"}
	if got := noteTexts(readDoc(t, "s.json", first).Scenes[0]); !reflect.DeepEqual(got, want) {
		t.Errorf("notes = %v, want %v", got, want)
	}

	// A second copy of the whole scene.
	second := scene("second",
		note("same", "same", "public", "p", true),
		note("alone", "alone, linked elsewhere", "public", "", true),
		note("only-second", "not in the first copy", "public", "", true),
		note("note-17", "an id that looks like a stand-in", "elsewhere", "", true),
	)
	for name, files := range map[string][]File{
		"array":     {{Name: "all.json", Data: mustJSON(t, []any{first, second})}},
		"two files": {{Name: "a.json", Data: mustJSON(t, first)}, {Name: "b.json", Data: mustJSON(t, second)}},
	} {
		w, err := Read(files)
		if err != nil || len(w.Scenes) != 1 || w.Scenes[0].Name != "first" {
			t.Errorf("%s: Read: %v, %+v", name, err, w)
			continue
		}
		if got, want := noteTexts(w.Scenes[0]), []string{"same=same link", "note-18=anonymous"}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: notes = %v, want %v", name, got, want)
		}
	}
}

// A stand-in id is never one a document of the same parent really has: a
// reference to "page-1" must reach the page whose _id that is.
func TestStandInsNeverTakeARealID(t *testing.T) {
	t.Parallel()
	w := readDoc(t, "all.json", []any{
		obj{"_id": "jjjjjjjjjjjjjjjj", "name": "J", "pages": []any{
			obj{"name": "anonymous", "ownership": obj{"default": 3}},
			obj{"_id": "page-1", "name": "really page-1", "ownership": obj{"default": 0}},
			obj{"_id": "page-1-2", "name": "really page-1-2"},
			obj{"_id": "page-1", "name": "page-1 again", "ownership": obj{"default": 3}},
		}},
		obj{"_id": "ssssssssssssssss", "name": "S", "width": 100, "height": 100, "grid": obj{"type": 1, "size": 50}, "walls": []any{}, "notes": []any{
			obj{"text": "anonymous", "x": 1, "y": 1},
			obj{"_id": "note-1", "text": "really note-1", "x": 2, "y": 2},
		}},
	})
	if got, want := pageNames(w.Journals[0]), []string{"page-1-3=anonymous", "page-1=really page-1", "page-1-2=really page-1-2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("pages = %v, want %v", got, want)
	}
	if p := findPage(t, w.Journals[0], "page-1"); !reflect.DeepEqual(p.Ownership, Ownership{Known: true, Default: 0}) {
		t.Errorf("page-1 ownership = %+v, want hidden", p.Ownership)
	}
	if p := findPage(t, w.Journals[0], "page-1-3"); !reflect.DeepEqual(p.Ownership, Ownership{Known: true, Default: 3}) {
		t.Errorf("anonymous page ownership = %+v, want its own", p.Ownership)
	}
	if got, want := noteTexts(w.Scenes[0]), []string{"note-1-2=anonymous", "note-1=really note-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("notes = %v, want %v", got, want)
	}
}

// The same for whole documents: one without an id must not take an id a
// later document really has, which would make that one a "duplicate" and
// drop it.
func TestSynthesizedIDsNeverTakeARealID(t *testing.T) {
	t.Parallel()
	docs := func(k string, n int) (anon, real obj) {
		base := obj{"pages": []any{}}
		switch k {
		case "actor":
			base = obj{"type": "npc", "prototypeToken": obj{}, "system": obj{}}
		case "scene":
			base = obj{"width": 10, "height": 10, "grid": obj{"type": 1, "size": 5}, "walls": []any{}}
		}
		anon, real = obj{"name": "anonymous", "ownership": obj{"default": 3}}, obj{"name": "real", "_id": k + "-" + strconv.Itoa(n), "ownership": obj{"default": 0}}
		for key, v := range base {
			anon[key], real[key] = v, v
		}
		return anon, real
	}
	var all []any
	for i, k := range []string{"journal", "actor", "scene"} {
		anon, _ := docs(k, i+1)
		all = append(all, anon)
	}
	for i, k := range []string{"journal", "actor", "scene"} {
		_, real := docs(k, i+1)
		all = append(all, real)
	}
	for name, files := range map[string][]File{
		"array": {{Name: "all.json", Data: mustJSON(t, all)}},
		"two files": {
			{Name: "a.json", Data: mustJSON(t, all[:3])},
			{Name: "b.json", Data: mustJSON(t, all[3:])},
		},
	} {
		w, err := Read(files)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got := docOwnerships(w)
		if len(got) != 6 {
			t.Errorf("%s: %d documents, want 6: %+v", name, len(got), got)
		}
		for i, k := range []string{"journal", "actor", "scene"} {
			id := k + "-" + strconv.Itoa(i+1)
			if o, ok := got[k+"/"+id+"/real"]; !ok || !reflect.DeepEqual(o, Ownership{Known: true, Default: 0}) {
				t.Errorf("%s: %s %q: got %+v (present %v), want the real document, hidden; all: %+v", name, k, id, o, ok, got)
			}
		}
		seen := map[string]bool{}
		for key := range got {
			kindAndID := key[:strings.LastIndexByte(key, '/')]
			if seen[kindAndID] || strings.HasSuffix(kindAndID, "/") {
				t.Errorf("%s: id of %q is empty or taken twice", name, key)
			}
			seen[kindAndID] = true
		}
	}
}

// Foundry's ids are exact strings. Ids that differ in case, white space or
// Unicode normalization are different documents, and a reference is handed
// on exactly as written.
func TestIDsAreExactStrings(t *testing.T) {
	t.Parallel()
	ids := []string{
		"abcdefgh12345678", "ABCDEFGH12345678", "Abcdefgh12345678",
		" abcdefgh12345678", "abcdefgh12345678 ", "abcdefgh12345678\t", "abcdefgh12345678\n", "abcdefgh12345678\u00a0",
		"\ufeffabcdefgh12345678", "abcdefgh\u200b12345678",
		"caf\u00e9", "cafe\u0301", "CAF\u00c9", "\uff41bc", "abc", "\ufb01", "fi", "\u00df", "ss", "SS", "\u0131", "i", "I", "\u0130",
		"0", "00", "0x0", "1e0", "1", "null", "true", "~",
	}
	const holder = "holder"
	var journals, actors, scenes, pages, notes, levels, folders []any
	for i, id := range ids {
		n := strconv.Itoa(i)
		journals = append(journals, obj{"_id": id, "name": "j" + n, "folder": id, "pages": []any{}})
		actors = append(actors, obj{"_id": id, "name": "a" + n, "type": "npc", "folder": id, "prototypeToken": obj{}})
		scenes = append(scenes, obj{
			"_id": id, "name": "s" + n, "width": 10, "height": 10, "grid": obj{"type": 1, "size": 5}, "walls": []any{},
			"folder": id, "journal": id, "journalEntryPage": id,
		})
		pages = append(pages, obj{"_id": id, "name": "p" + n, "sort": i})
		notes = append(notes, obj{"_id": id, "text": "n" + n, "entryId": id, "pageId": id, "x": i, "y": i})
		levels = append(levels, obj{"_id": id, "name": "l" + n, "sort": i, "background": obj{"src": "a.webp"}})
		folders = append(folders, obj{"_id": id, "name": "f" + n, "type": "JournalEntry", "sorting": "a", "folder": id})
	}
	// The initial level is named by one of the look-alikes, not the first.
	const initial = 1
	journals = append(journals, obj{"_id": holder, "name": holder, "pages": pages})
	scenes = append(scenes, obj{
		"_id": holder, "name": holder, "width": 10, "height": 10, "grid": obj{"type": 1, "size": 5}, "walls": []any{},
		"initialLevel": ids[initial], "notes": notes, "levels": levels,
	})

	check := func(t *testing.T, w *World) {
		t.Helper()
		got := map[string]string{}
		for _, j := range w.Journals {
			got[j.Name] = j.ID + "|" + j.Folder
			if j.Name == holder {
				for _, p := range j.Pages {
					got[p.Name] = p.ID
				}
			}
		}
		for _, a := range w.Actors {
			got[a.Name] = a.ID + "|" + a.Folder
		}
		for _, s := range w.Scenes {
			got[s.Name] = s.ID + "|" + s.Folder + "|" + s.Journal + "|" + s.JournalPage
			if s.Name != holder {
				continue
			}
			for _, n := range s.Notes {
				got[n.Text] = n.ID + "|" + n.EntryID + "|" + n.PageID
			}
			for _, l := range s.Levels {
				got[l.Name] = l.ID
			}
			if len(s.Levels) == 0 || s.Levels[0].ID != ids[initial] {
				t.Errorf("first level = %+v, want the initial level %q", s.Levels, ids[initial])
			}
		}
		for id, f := range w.Folders {
			got[f.Name] = f.ID + "|" + f.Parent
			if id != f.ID {
				t.Errorf("folder keyed %q has id %q", id, f.ID)
			}
		}
		want := map[string]string{holder: holder + "|"}
		for i, id := range ids {
			n := strconv.Itoa(i)
			want["j"+n], want["a"+n], want["f"+n] = id+"|"+id, id+"|"+id, id+"|"+id
			want["s"+n] = id + "|" + id + "|" + id + "|" + id
			want["p"+n], want["l"+n] = id, id
			want["n"+n] = id + "|" + id + "|" + id
		}
		// The holder scene overwrote the holder journal's entry: same name.
		want[holder] = holder + "|||"
		if !reflect.DeepEqual(got, want) {
			for name, w := range want {
				if got[name] != w {
					t.Errorf("%s = %q, want %q", name, got[name], w)
				}
			}
			for name, g := range got {
				if _, ok := want[name]; !ok {
					t.Errorf("unexpected %s = %q", name, g)
				}
			}
		}
		if len(w.Journals) != len(ids)+1 || len(w.Actors) != len(ids) || len(w.Scenes) != len(ids)+1 || len(w.Folders) != len(ids) {
			t.Errorf("%d journals, %d actors, %d scenes, %d folders for %d ids", len(w.Journals), len(w.Actors), len(w.Scenes), len(w.Folders), len(ids))
		}
	}

	t.Run("json", func(t *testing.T) {
		t.Parallel()
		all := append(append(append(append([]any{}, folders...), journals...), actors...), scenes...)
		check(t, readDoc(t, "all.json", all))
	})
	t.Run("adventure", func(t *testing.T) {
		t.Parallel()
		check(t, readDoc(t, "adv.json", obj{"name": "A", "folders": folders, "journal": journals, "actors": actors, "scenes": scenes}))
	})
	t.Run("nedb", func(t *testing.T) {
		t.Parallel()
		check(t, readZip(t,
			entry{"w/data/journal.db", nedbLines(t, journals...)},
			entry{"w/data/actors.db", nedbLines(t, actors...)},
			entry{"w/data/scenes.db", nedbLines(t, scenes...)},
			entry{"w/data/folders.db", nedbLines(t, folders...)},
		))
	})
	for name, compact := range map[string]bool{"leveldb log": false, "leveldb table": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Stored the way a world stores them: embedded documents under
			// keys of their own, the parent listing their ids; and here no
			// document repeats its id in its value, so the key is all there
			// is to go by.
			strip := func(d any) obj {
				out := obj{}
				for k, v := range d.(obj) {
					if k != "_id" {
						out[k] = v
					}
				}
				return out
			}
			dbs := map[string]map[string]any{"journal": {}, "actors": {}, "scenes": {}, "folders": {}}
			listed := make([]any, len(ids))
			for i, id := range ids {
				listed[i] = id
				dbs["journal"]["!journal!"+id] = strip(journals[i])
				dbs["actors"]["!actors!"+id] = strip(actors[i])
				dbs["folders"]["!folders!"+id] = strip(folders[i])
				dbs["scenes"]["!scenes!"+id] = strip(scenes[i])
				dbs["journal"]["!journal.pages!"+holder+"."+id] = strip(pages[i])
				dbs["scenes"]["!scenes.notes!"+holder+"."+id] = strip(notes[i])
				dbs["scenes"]["!scenes.levels!"+holder+"."+id] = strip(levels[i])
			}
			dbs["journal"]["!journal!"+holder] = obj{"name": holder, "pages": listed}
			holderScene := strip(scenes[len(ids)])
			holderScene["notes"], holderScene["levels"] = listed, listed
			dbs["scenes"]["!scenes!"+holder] = holderScene
			var entries []entry
			for dir, docs := range dbs {
				entries = append(entries, levelDB(t, "w/data/"+dir, compact, docs)...)
			}
			check(t, readZip(t, entries...))
		})
	}
}

// An exported file keeps its id in its name, so two files whose names differ
// only in case are two documents.
func TestExportFileNamesAreExact(t *testing.T) {
	t.Parallel()
	doc := func(name string) []byte { return mustJSON(t, obj{"name": name, "pages": []any{}}) }
	files := []entry{
		{"fvtt-JournalEntry-inn-abcdefgh12345678.json", doc("lower")},
		{"fvtt-JournalEntry-inn-ABCDEFGH12345678.json", doc("upper")},
		{"fvtt-JournalEntry-inn-Abcdefgh12345678.json", doc("mixed")},
		// The same path twice is one file.
		{"fvtt-JournalEntry-inn-abcdefgh12345678.json", doc("lower again")},
	}
	want := map[string]string{"lower": "abcdefgh12345678", "upper": "ABCDEFGH12345678", "mixed": "Abcdefgh12345678"}
	loose := make([]File, 0, 3)
	for _, f := range files[:3] {
		loose = append(loose, File{Name: f.name, Data: f.data})
	}
	inZip, err := Read([]File{{Name: "w.zip", Data: zipOf(t, files...)}})
	if err != nil {
		t.Fatal(err)
	}
	asFiles, err := Read(loose)
	if err != nil {
		t.Fatal(err)
	}
	for name, w := range map[string]*World{"zip": inZip, "loose": asFiles} {
		got := map[string]string{}
		for _, j := range w.Journals {
			got[j.Name] = j.ID
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: journals = %v, want %v", name, got, want)
		}
	}
	// Assets stay case-insensitive: Foundry's hosts mostly are.
	w := readZip(t,
		entry{"j.json", mustJSON(t, obj{"_id": "j", "name": "J", "pages": []any{}})},
		entry{"Maps/Inn.PNG", []byte("first")},
		entry{"maps/inn.png", []byte("second")},
	)
	if data, ok := w.Asset("maps/inn.png"); !ok || string(data) != "first" {
		t.Errorf("asset = %q, %v; want the first of the two spellings", data, ok)
	}
}

// An id that cannot be represented exactly counts as absent. JSON lets a
// string hold a lone surrogate, which Go (unlike JavaScript) can only decode
// to U+FFFD, so two ids differing in their surrogates would become one.
func TestInexactIDsCountAsAbsent(t *testing.T) {
	t.Parallel()
	journal := func(rawID, name string, level int) string {
		return `{"_id":` + rawID + `,"name":"` + name + `","ownership":{"default":` + strconv.Itoa(level) + `},"pages":[
			{"_id":"a\ud800","name":"p1","ownership":{"default":0}},
			{"_id":"a\ud801","name":"p2","ownership":{"default":3}},
			{"_id":"a\ufffd","name":"p3","ownership":{"default":3}}]}`
	}
	scene := `{"_id":"s","name":"S","width":10,"height":10,"grid":{"type":1,"size":5},"walls":[],
		"journal":"x\ud800","journalEntryPage":"a\ud800","folder":"x\ud800",
		"levels":[{"_id":"a\ud800","name":"l1","background":{"src":"a.webp"}},{"_id":"a\ud801","name":"l2","background":{"src":"a.webp"}}],
		"notes":[
		{"_id":"n1","text":"to an inexact entry","entryId":"x\ud801","x":1,"y":1},
		{"_id":"n2","text":"to an inexact page","entryId":"plain","pageId":"a\ud801","x":1,"y":1},
		{"_id":"n\ud800","text":"inexact id","entryId":"plain","x":1,"y":1},
		{"_id":"n\ud801","text":"inexact id too","entryId":"plain","x":1,"y":1}]}`
	folder := func(rawID, name string) string {
		return `{"_id":` + rawID + `,"name":"` + name + `","type":"JournalEntry","sorting":"a"}`
	}
	docs := []string{
		journal(`"x\ud800"`, "hidden", 0), journal(`"x\ud801"`, "public", 3), journal(`"x\ufffd"`, "literal", 3),
		journal(`"plain"`, "plain", 3), scene,
		folder(`"x\ud800"`, "f1"), folder(`"x\ud801"`, "f2"), folder(`"ok"`, "f3"),
	}
	check := func(t *testing.T, w *World) {
		t.Helper()
		if len(w.Journals) != 4 {
			t.Fatalf("%d journals, want 4: the three inexact ids must not collapse", len(w.Journals))
		}
		want := map[string]int{"hidden": 0, "public": 3, "literal": 3, "plain": 3}
		ids := map[string]bool{}
		for _, j := range w.Journals {
			if j.Ownership.Default != want[j.Name] {
				t.Errorf("journal %q: default %d, want its own %d", j.Name, j.Ownership.Default, want[j.Name])
			}
			if strings.ContainsRune(j.ID, '\ufffd') || j.ID == "" || ids[j.ID] {
				t.Errorf("journal %q: id %q is inexact, empty or taken", j.Name, j.ID)
			}
			ids[j.ID] = true
			if got := pageNames(j); len(got) != 3 {
				t.Errorf("journal %q: pages %v, want all three", j.Name, got)
			}
			for _, p := range j.Pages {
				if own := map[string]int{"p1": 0, "p2": 3, "p3": 3}[p.Name]; p.Ownership.Default != own || strings.ContainsRune(p.ID, '\ufffd') {
					t.Errorf("journal %q: page %q id %q default %d, want a stand-in id and its own %d", j.Name, p.Name, p.ID, p.Ownership.Default, own)
				}
			}
		}
		s := w.Scenes[0]
		if s.Journal != "" || s.JournalPage != "" || s.Folder != "" {
			t.Errorf("scene references = %q / %q / %q, want none", s.Journal, s.JournalPage, s.Folder)
		}
		if got, want := noteTexts(s), []string{"note-3=inexact id", "note-4=inexact id too"}; !reflect.DeepEqual(got, want) {
			t.Errorf("notes = %v, want %v", got, want)
		}
		if got, want := levelNames(s), []string{"=l1", "=l2"}; !reflect.DeepEqual(got, want) {
			t.Errorf("levels = %v, want %v", got, want)
		}
		if len(w.Folders) != 1 || w.Folders["ok"].Name != "f3" {
			t.Errorf("folders = %+v, want only the one with an exact id", w.Folders)
		}
	}
	t.Run("json", func(t *testing.T) {
		t.Parallel()
		w, err := Read([]File{{Name: "all.json", Data: []byte("[" + strings.Join(docs, ",") + "]")}})
		if err != nil {
			t.Fatal(err)
		}
		check(t, w)
	})
	t.Run("nedb", func(t *testing.T) {
		t.Parallel()
		// A line whose id is inexact cannot be matched with the lines that
		// update or delete it, so it is not read at all.
		oneLine := func(s string) string { return strings.ReplaceAll(s, "\n", " ") }
		db := oneLine(journal(`"x\ud800"`, "deleted in Foundry", 3)) + "\n" +
			`{"_id":"x\ud800","$$deleted":true}` + "\n" +
			oneLine(journal(`"x\ud801"`, "other", 3)) + "\n" +
			oneLine(journal(`"plain"`, "plain", 3)) + "\n"
		w := readZip(t, entry{"w/data/journal.db", []byte(db)})
		if len(w.Journals) != 1 || w.Journals[0].Name != "plain" {
			t.Errorf("journals = %+v, want only the one with an exact id", w.Journals)
		}
	})
	t.Run("leveldb", func(t *testing.T) {
		t.Parallel()
		// Keys are bytes; one that is not UTF-8 names no id a document
		// could be referred to by.
		w := readZip(t, levelDB(t, "w/data/journal", false, map[string]any{
			"!journal!a\xff": obj{"name": "one", "pages": []any{}},
			"!journal!a\xfe": obj{"name": "two", "pages": []any{}},
			"!journal!plain": obj{"name": "plain", "pages": []any{}},
		})...)
		if len(w.Journals) != 3 {
			t.Fatalf("%d journals, want 3", len(w.Journals))
		}
		for _, j := range w.Journals {
			if !strings.HasPrefix(j.ID, "journal-") && j.ID != "plain" {
				t.Errorf("journal %q: id %q, want a synthesized one", j.Name, j.ID)
			}
		}
	})
}

// Merging ownership must not turn many copies of one id into quadratic work:
// each copy costs what it brought, not what the kept document holds. So the
// same copies are read against a kept journal, page and scene that are
// twenty times larger (users listed, pages held, notes placed), and that
// may cost the difference in size, not twenty times the copies.
func TestRepeatedIDsStayLinear(t *testing.T) {
	t.Parallel()
	// As many copies as the larger document has notes, so each is split.
	const n = 40_000
	num := strconv.Itoa
	read := func(size int) time.Duration {
		users := obj{"default": 2}
		for i := range size {
			users["user"+num(i)] = 3
		}
		many := string(mustJSON(t, users))
		var b strings.Builder
		b.WriteString(`[{"_id":"j","name":"J","ownership":` + many + `,"pages":[{"_id":"p","name":"kept","ownership":` + many + `}`)
		for i := range size {
			b.WriteString(`,{"_id":"p` + num(i) + `","ownership":{"default":-1}}`)
		}
		for i := range n {
			// Alternately inheriting and explicit, so every merge has to look.
			b.WriteString(`,{"_id":"p","ownership":{"default":` + num(i%2*4-1) + `,"u":3}}`)
		}
		b.WriteString(`]}`)
		for i := range n {
			b.WriteString(`,{"_id":"j","pages":[{"_id":"p` + num(i%size) + `","ownership":{"default":-1,"u` + num(i) + `":3}}],"ownership":{"default":2,"u` + num(i) + `":3}}`)
		}
		// One scene whose notes repeat their ids with ever different links,
		// one whose notes are split by later copies of the scene.
		b.WriteString(`,{"_id":"within","name":"S","width":10,"height":10,"grid":{"type":1,"size":5},"walls":[],"notes":[{"x":0,"y":0}`)
		for i := range n {
			b.WriteString(`,{"_id":"n` + num(i%2000) + `","entryId":"e` + num(i) + `","x":1,"y":1}`)
		}
		b.WriteString(`]},{"_id":"across","name":"S","width":10,"height":10,"grid":{"type":1,"size":5},"walls":[],"ownership":` + many + `,"notes":[{"x":0,"y":0}`)
		for i := range size {
			b.WriteString(`,{"_id":"n` + num(i) + `","entryId":"e","x":1,"y":1}`)
		}
		b.WriteString(`]}`)
		for i := range n {
			b.WriteString(`,{"_id":"across","grid":{},"walls":[],"ownership":{"default":2},"notes":[{"_id":"n` + num(i%size) + `","entryId":"z"}]}`)
		}
		b.WriteString(`]`)
		lim := defaultLimits()
		lim.decoded, lim.expanded, lim.document = 1<<40, 1<<40, 1<<40
		data := []byte(b.String())
		start := time.Now()
		w, err := readWith([]File{{Name: "all.json", Data: data}}, lim)
		took := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		if len(w.Journals) != 1 || len(w.Journals[0].Pages) != size+1 || len(w.Scenes) != 2 {
			t.Fatalf("world = %d journals, %d scenes", len(w.Journals), len(w.Scenes))
		}
		if got, want := findPage(t, w.Journals[0], "p").Ownership, (Ownership{Known: true, Default: 2}); !reflect.DeepEqual(got, want) {
			t.Errorf("page ownership = %+v, want %+v", got, want)
		}
		if got, want := w.Journals[0].Ownership, (Ownership{Known: true, Default: 2}); !reflect.DeepEqual(got, want) {
			t.Errorf("journal ownership = %+v, want %+v", got, want)
		}
		for _, s := range w.Scenes {
			if got := noteTexts(s); len(got) != 1 {
				t.Errorf("scene %q keeps %d notes, want only the one without an id", s.ID, len(got))
			}
		}
		t.Logf("%d copies against %d users, pages and notes: %v for %d MiB", n, size, took, len(data)>>20)
		return took
	}
	small, large := read(2_000), read(40_000)
	// Measured: 0.1 s and 0.2 s. Were a copy to cost what the kept document
	// holds, the large run would take twenty times the small one, which is
	// tens of seconds. Two times measured on a busy machine do not tell
	// those apart reliably, so the ratio is held only in a full-scale run
	// (see timed); everywhere else the two readings above are the test, and
	// the times are in the log.
	if timed() && large > 5*small+2*time.Second {
		t.Errorf("%d copies: %v against a small document, %v against one twenty times larger", n, small, large)
	}
}

// TestOwnershipLevelsAreWholeNumbers: a level that is not one of Foundry's
// five is not rounded, clamped or guessed. 1.5 used to read as OBSERVER,
// which made a page public, and 2.5 as OWNER.
func TestOwnershipLevelsAreWholeNumbers(t *testing.T) {
	t.Parallel()
	unreadable := map[string]any{
		"one and a half": 1.5, "two and a half": 2.5, "just under two": 1.9999, "just over three": 3.0000001, "a half": 0.5,
		"minus a half": -0.5, "minus one and a half": -1.5, "four": 4, "ninety-nine": 99, "minus two": -2,
		"huge": 1e300, "minus huge": -1e300, "a string": "3", "a word": "OWNER", "true": true, "null": nil,
		"an array": []any{3}, "an object": obj{"level": 3},
	}
	for name, level := range unreadable {
		w := readDoc(t, "j.json", obj{
			"_id": "j", "name": "J", "ownership": obj{"default": level, "holder": level, "gm": 3},
			"pages": []any{obj{"_id": "p", "name": "P", "ownership": obj{"default": level, "holder": level}}},
		})
		want := Ownership{Known: true, Default: OwnershipNone, Users: map[string]int{"holder": OwnershipNone, "gm": OwnershipOwner}}
		if got := w.Journals[0].Ownership; !reflect.DeepEqual(got, want) {
			t.Errorf("journal level %s: ownership = %+v, want %+v", name, got, want)
		}
		want = Ownership{Known: true, Default: OwnershipNone, Users: map[string]int{"holder": OwnershipNone}}
		if got := w.Journals[0].Pages[0].Ownership; !reflect.DeepEqual(got, want) {
			t.Errorf("page level %s: ownership = %+v, want %+v", name, got, want)
		}
	}
	// The five levels are read as they are, as is a whole number spelled as
	// a float.
	for _, level := range []int{OwnershipInherit, OwnershipNone, OwnershipLimited, OwnershipObserver, OwnershipOwner} {
		w := readDoc(t, "a.json", obj{
			"_id": "a", "name": "A", "type": "character", "prototypeToken": obj{},
			"permission": obj{"default": level, "holder": float64(level)},
		})
		want := Ownership{Known: true, Default: level, Users: map[string]int{"holder": level}}
		if got := w.Actors[0].Ownership; !reflect.DeepEqual(got, want) {
			t.Errorf("level %d: ownership = %+v, want %+v", level, got, want)
		}
	}
}

// TestOwnershipThatIsNotAnObject: a document whose "ownership" is there but
// is no object has an ownership this package cannot read. The "permission"
// an old world left beside it is then not consulted: it is the legacy name,
// read only when "ownership" is absent, and reading it here made a journal
// public on the word of a key Foundry no longer goes by.
func TestOwnershipThatIsNotAnObject(t *testing.T) {
	t.Parallel()
	public := obj{"default": OwnershipObserver, "holder": OwnershipOwner}
	const j = "jjjjjjjjjjjjjjjj"
	documents := func(set func(doc obj) obj) (journal, page, actor, scene obj) {
		page = set(obj{"_id": "p", "name": "P", "type": "text", "text": obj{"content": "<p>x</p>"}})
		journal = set(obj{"_id": j, "name": "J", "pages": []any{page}})
		actor = set(obj{"_id": "a", "name": "A", "type": "npc", "prototypeToken": obj{"name": "A"}})
		scene = set(obj{"_id": "s", "name": "S", "width": 100, "height": 100, "grid": obj{"type": 1, "size": 50}, "walls": []any{}})
		return
	}
	sources := func(set func(doc obj) obj) map[string][]File {
		journal, page, actor, scene := documents(set)
		stored := set(obj{"_id": j, "name": "J", "pages": []any{"p"}})
		return map[string][]File{
			"json":  {{Name: "docs.json", Data: mustJSON(t, []any{journal, actor, scene})}},
			"files": {{Name: "j.json", Data: mustJSON(t, journal)}, {Name: "a.json", Data: mustJSON(t, actor)}, {Name: "s.json", Data: mustJSON(t, scene)}},
			"nedb": {{Name: "w.zip", Data: zipOf(t,
				entry{"w/data/journal.db", nedbLines(t, journal)},
				entry{"w/data/actors.db", nedbLines(t, actor)},
				entry{"w/data/scenes.db", nedbLines(t, scene)},
			)}},
			"leveldb": {{Name: "w.zip", Data: zipOf(t, append(
				levelDB(t, "w/data/journal", false, map[string]any{"!journal!" + j: stored, "!journal.pages!" + j + ".p": page}),
				entry{"a.json", mustJSON(t, actor)}, entry{"s.json", mustJSON(t, scene)},
			)...)}},
		}
	}
	check := func(what string, files []File, want, wantPage Ownership) {
		t.Helper()
		w, err := Read(files)
		if err != nil {
			t.Errorf("%s: %v", what, err)
			return
		}
		if len(w.Journals) != 1 || len(w.Journals[0].Pages) != 1 || len(w.Actors) != 1 || len(w.Scenes) != 1 {
			t.Errorf("%s: %d journals, %d actors, %d scenes, want one of each and one page", what, len(w.Journals), len(w.Actors), len(w.Scenes))
			return
		}
		for doc, got := range map[string]Ownership{
			"journal": w.Journals[0].Ownership, "actor": w.Actors[0].Ownership, "scene": w.Scenes[0].Ownership,
		} {
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s: %s ownership = %+v, want %+v", what, doc, got, want)
			}
		}
		if got := w.Journals[0].Pages[0].Ownership; !reflect.DeepEqual(got, wantPage) {
			t.Errorf("%s: page ownership = %+v, want %+v", what, got, wantPage)
		}
	}
	for name, value := range map[string]any{
		"null": nil, "a string": "x", "an empty string": "", "a number": 2, "zero": 0, "a fraction": 2.5,
		"true": true, "false": false, "an array": []any{2}, "an empty array": []any{},
		"an array of an ownership": []any{obj{"default": 2}},
	} {
		for source, files := range sources(func(doc obj) obj {
			doc["ownership"], doc["permission"] = value, public
			return doc
		}) {
			// Unknown, which every consumer reads as private; never what
			// "permission" says. For a page unknown would mean "as the
			// journal", which may be public: there, only null (and no
			// ownership at all) inherits, and anything else that is not an
			// object names nobody.
			wantPage := Ownership{Known: true, Default: OwnershipNone}
			if value == nil {
				wantPage = Ownership{}
			}
			check("ownership "+name+" beside a public permission, "+source, files, Ownership{}, wantPage)
		}
		// The same without "permission" beside it.
		for source, files := range sources(func(doc obj) obj {
			doc["ownership"] = value
			return doc
		}) {
			wantPage := Ownership{Known: true, Default: OwnershipNone}
			if value == nil {
				wantPage = Ownership{}
			}
			check("ownership "+name+", "+source, files, Ownership{}, wantPage)
		}
	}
	// An empty ownership is one that names nobody: read, and private.
	for source, files := range sources(func(doc obj) obj {
		doc["ownership"], doc["permission"] = obj{}, public
		return doc
	}) {
		check("empty ownership beside a public permission, "+source, files, Ownership{Known: true}, Ownership{Known: true})
	}
	// "permission" is still what a world from before v10 is read by.
	for source, files := range sources(func(doc obj) obj {
		doc["permission"] = public
		return doc
	}) {
		read := Ownership{Known: true, Default: OwnershipObserver, Users: map[string]int{"holder": OwnershipOwner}}
		check("permission alone, "+source, files, read, read)
	}
	// And "ownership" wins over it where both can be read.
	for source, files := range sources(func(doc obj) obj {
		doc["ownership"], doc["permission"] = obj{"default": OwnershipNone}, public
		return doc
	}) {
		check("ownership beside permission, "+source, files, Ownership{Known: true}, Ownership{Known: true})
	}
}

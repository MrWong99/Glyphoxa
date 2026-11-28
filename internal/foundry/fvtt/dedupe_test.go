package fvtt

import (
	"bytes"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Foundry keys an embedded collection by _id, so one parent never
// legitimately holds an id twice. The tests below pin that such an id
// contributes once, the first listing winning, whatever the source.

func pageNames(j Journal) []string {
	out := []string{}
	for _, p := range j.Pages {
		out = append(out, p.ID+"="+p.Name)
	}
	return out
}

func noteTexts(s Scene) []string {
	out := []string{}
	for _, n := range s.Notes {
		out = append(out, n.ID+"="+n.Text)
	}
	return out
}

func levelNames(s Scene) []string {
	out := []string{}
	for _, l := range s.Levels {
		out = append(out, l.ID+"="+l.Name)
	}
	return out
}

func TestLevelDBRepeatedEmbeddedIDs(t *testing.T) {
	t.Parallel()
	const j, s = "jjjjjjjjjjjjjjjj", "ssssssssssssssss"
	page := func(id, name string) obj {
		return obj{"_id": id, "name": name, "type": "text", "text": obj{"content": "<p>" + name + "</p>"}}
	}
	journal := map[string]any{
		"!journal!" + j: obj{"_id": j, "name": "J", "pages": []any{
			"p1", "p2", "p1", "p1",
			// An inline document repeating the id of a stored one.
			obj{"_id": "p2", "name": "inline P2"},
			"p3", "p2", "noid", "noid",
		}},
		"!journal.pages!" + j + ".p1": page("p1", "P1"),
		"!journal.pages!" + j + ".p2": page("p2", "P2"),
		"!journal.pages!" + j + ".p3": page("p3", "P3"),
		// Stored without an _id of its own: the key carries it.
		"!journal.pages!" + j + ".noid": obj{"name": "NoID", "type": "text"},
	}
	scenes := map[string]any{
		"!scenes!" + s: obj{
			"_id": s, "name": "S", "width": 100, "height": 100, "grid": obj{"type": 1, "size": 50},
			"notes":  []any{"n1", "n1", "n2", "n1", "n2"},
			"levels": []any{"l1", "l2", "l1", "l2", "l2"},
		},
		"!scenes.notes!" + s + ".n1":  obj{"_id": "n1", "text": "N1", "x": 1, "y": 1},
		"!scenes.notes!" + s + ".n2":  obj{"_id": "n2", "text": "N2", "x": 2, "y": 2},
		"!scenes.levels!" + s + ".l1": obj{"_id": "l1", "name": "L1", "sort": 1, "background": obj{"src": "a.webp"}},
		"!scenes.levels!" + s + ".l2": obj{"_id": "l2", "name": "L2", "sort": 2, "background": obj{"src": "a.webp"}},
	}
	for name, compact := range map[string]bool{"log": false, "table": true} {
		entries := append(levelDB(t, "w/data/journal", compact, journal), levelDB(t, "w/data/scenes", compact, scenes)...)
		w := readZip(t, entries...)
		if len(w.Journals) != 1 || len(w.Scenes) != 1 {
			t.Fatalf("%s: %d journals, %d scenes", name, len(w.Journals), len(w.Scenes))
		}
		if got, want := pageNames(w.Journals[0]), []string{"p1=P1", "p2=P2", "p3=P3", "noid=NoID"}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: pages = %v, want %v", name, got, want)
		}
		if got, want := noteTexts(w.Scenes[0]), []string{"n1=N1", "n2=N2"}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: notes = %v, want %v", name, got, want)
		}
		if got, want := levelNames(w.Scenes[0]), []string{"l1=L1", "l2=L2"}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: levels = %v, want %v", name, got, want)
		}
	}
}

// One page listed tens of thousands of times used to become as many Pages
// sharing one text, for 256 budget units each: a two-kilobyte upload that
// the converter then turned into half a gigabyte. The listings are paid for
// as the array they are and yield one Page.
func TestLevelDBOnePageListedManyTimes(t *testing.T) {
	t.Parallel()
	listings := 80_000
	if testing.Short() {
		listings = 8_000
	}
	refs := make([]any, listings)
	for i := range refs {
		refs[i] = "p"
	}
	const j = "j000000000000001"
	docs := map[string]any{
		"!journal!" + j:              obj{"_id": j, "name": "J", "ownership": obj{"default": 2}, "pages": refs},
		"!journal.pages!" + j + ".p": obj{"_id": "p", "name": "P", "type": "text", "text": obj{"content": "<p>" + strings.Repeat("x", 2048) + "</p>", "format": 1}},
	}
	for name, compact := range map[string]bool{"log": false, "table": true} {
		data := zipOf(t, levelDB(t, "world/data/journal", compact, docs)...)
		start := time.Now()
		w, err := Read([]File{{Name: "w.zip", Data: data}})
		if err != nil {
			t.Fatalf("%s: Read: %v", name, err)
		}
		if n := len(w.Journals[0].Pages); n != 1 {
			t.Errorf("%s: %d pages from one page listed %d times, want 1", name, n, listings)
		}
		t.Logf("%s: %d listings read in %v", name, listings, time.Since(start))
	}

	// The same against a budget that 2000 copies would not have fitted.
	lim := smallLimits() // decoded 256 KiB
	lim.document, lim.expanded, lim.database = 256<<10, 4<<20, 1<<20
	docs["!journal!"+j] = obj{"_id": j, "name": "J", "pages": refs[:2000]}
	data := zipOf(t, levelDB(t, "w/data/journal", true, docs)...)
	w, err := readWith([]File{{Name: "w.zip", Data: data}}, lim)
	if err != nil || len(w.Journals[0].Pages) != 1 {
		t.Errorf("one page listed 2000 times against 256 KiB: err = %v, want one page", err)
	}
}

// repeatedInline is one journal and one scene whose inline embedded arrays
// repeat ids.
func repeatedInline() (journal, scene obj) {
	journal = obj{
		"_id": "jjjjjjjjjjjjjjjj", "name": "J",
		"pages": []any{
			obj{"_id": "a", "name": "A first", "sort": 20},
			obj{"_id": "b", "name": "B", "sort": 10},
			obj{"_id": "a", "name": "A second", "sort": 5, "text": obj{"content": "<p>other</p>"}},
			obj{"name": "anonymous one", "sort": 30},
			obj{"name": "anonymous two", "sort": 40},
			// A real id that looks like the stand-in an anonymous page would get.
			obj{"_id": "page-4", "name": "named like a stand-in", "sort": 50},
			obj{"_id": "b", "name": "B again", "sort": 60},
		},
	}
	scene = obj{
		"_id": "ssssssssssssssss", "name": "S", "width": 100, "height": 100, "grid": obj{"type": 1, "size": 50},
		"notes": []any{
			obj{"_id": "n", "text": "first", "x": 1, "y": 1},
			obj{"_id": "n", "text": "second", "x": 2, "y": 2},
			// Unplaceable, so it does not take the id from the one after it.
			obj{"_id": "m", "text": "no position"},
			obj{"_id": "m", "text": "placed", "x": 3, "y": 3},
			obj{"text": "anonymous", "x": 4, "y": 4},
			obj{"text": "anonymous too", "x": 5, "y": 5},
		},
		"levels": []any{
			obj{"_id": "l", "name": "first", "sort": 2, "background": obj{"src": "a.webp"}},
			obj{"_id": "l", "name": "second", "sort": 1, "background": obj{"src": "b.webp"}},
			obj{"_id": "k", "name": "other", "sort": 3, "background": obj{"src": "c.webp"}},
		},
		"walls": []any{},
	}
	return journal, scene
}

func TestInlineRepeatedEmbeddedIDs(t *testing.T) {
	t.Parallel()
	journal, scene := repeatedInline()
	// The page that really is "page-4" keeps its id; the anonymous page listed
	// fourth makes way for it.
	wantPages := []string{"b=B", "a=A first", "page-4-2=anonymous one", "page-5=anonymous two", "page-4=named like a stand-in"}
	wantNotes := []string{"n=first", "m=placed", "note-5=anonymous", "note-6=anonymous too"}
	wantLevels := []string{"l=first", "k=other"}

	nedb := func(doc obj) []byte { return append(mustJSON(t, doc), '\n') }
	sources := map[string][]File{
		"json":  {{Name: "j.json", Data: mustJSON(t, journal)}, {Name: "s.json", Data: mustJSON(t, scene)}},
		"array": {{Name: "docs.json", Data: mustJSON(t, []any{journal, scene})}},
		"adventure": {{Name: "adv.json", Data: mustJSON(t, obj{
			"name": "Adv", "actors": []any{}, "folders": []any{},
			"journal": []any{journal}, "scenes": []any{scene},
		})}},
		"nedb": {{Name: "w.zip", Data: zipOf(t,
			entry{"w/data/journal.db", nedb(journal)},
			entry{"w/data/scenes.db", nedb(scene)},
		)}},
		"yaml": {{Name: "j.yml", Data: []byte(`
_id: jjjjjjjjjjjjjjjj
name: J
_key: '!journal!jjjjjjjjjjjjjjjj'
pages:
  - {_id: a, name: A first, sort: 20}
  - {_id: b, name: B, sort: 10}
  - {_id: a, name: A second, sort: 5}
  - {name: anonymous one, sort: 30}
  - {name: anonymous two, sort: 40}
  - {_id: page-4, name: named like a stand-in, sort: 50}
  - {_id: b, name: B, sort: 10}
  - {_id: b, name: B, sort: 10}
`)}, {Name: "s.yml", Data: []byte(`
_id: ssssssssssssssss
name: S
_key: '!scenes!ssssssssssssssss'
width: 100
height: 100
grid: {type: 1, size: 50}
notes:
  - {_id: n, text: first, x: 1, y: 1}
  - {_id: n, text: second, x: 2, y: 2}
  - {_id: m, text: no position}
  - {_id: m, text: placed, x: 3, y: 3}
  - {text: anonymous, x: 4, y: 4}
  - {text: anonymous too, x: 5, y: 5}
levels:
  - {_id: l, name: first, sort: 2, background: {src: a.webp}}
  - {_id: l, name: second, sort: 1, background: {src: b.webp}}
  - {_id: k, name: other, sort: 3, background: {src: c.webp}}
`)}},
	}
	for name, files := range sources {
		w, err := Read(files)
		if err != nil {
			t.Errorf("%s: Read: %v", name, err)
			continue
		}
		if len(w.Journals) != 1 || len(w.Scenes) != 1 {
			t.Errorf("%s: %d journals, %d scenes", name, len(w.Journals), len(w.Scenes))
			continue
		}
		if got := pageNames(w.Journals[0]); !reflect.DeepEqual(got, wantPages) {
			t.Errorf("%s: pages = %v, want %v", name, got, wantPages)
		}
		if got := noteTexts(w.Scenes[0]); !reflect.DeepEqual(got, wantNotes) {
			t.Errorf("%s: notes = %v, want %v", name, got, wantNotes)
		}
		if got := levelNames(w.Scenes[0]); !reflect.DeepEqual(got, wantLevels) {
			t.Errorf("%s: levels = %v, want %v", name, got, wantLevels)
		}
	}
}

// Levels are the one embedded collection whose ids the model hands on
// verbatim, so a level without an id stays as it is: nothing tells two of
// them apart or together.
func TestLevelsWithoutIDsAreAllKept(t *testing.T) {
	t.Parallel()
	_, scene := repeatedInline()
	scene["levels"] = []any{
		obj{"name": "one", "sort": 1, "background": obj{"src": "a.webp"}},
		obj{"name": "two", "sort": 2, "background": obj{"src": "b.webp"}},
	}
	s := readDoc(t, "s.json", scene).Scenes[0]
	if got, want := levelNames(s), []string{"=one", "=two"}; !reflect.DeepEqual(got, want) {
		t.Errorf("levels = %v, want %v", got, want)
	}
}

// A one-line field (a name, a label, a type, an id that points elsewhere) is
// what other documents refer to: every entry in a folder carries the folder's
// name on, every link the name of its target. Megabytes in such a field are
// never a name, and what refers to it would multiply them, so the reader cuts
// it.
func TestOneLineFieldsAreCut(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("ä", maxLineBytes) // twice the cap in bytes
	body := "<p>" + strings.Repeat("text ", maxLineBytes) + "</p>"
	w, err := Read([]File{
		{Name: "f.json", Data: mustJSON(t, obj{"_id": "ffffffffffffffff", "name": long, "type": "JournalEntry", "sorting": "a"})},
		{Name: "j.json", Data: mustJSON(t, obj{
			"_id": "jjjjjjjjjjjjjjjj", "name": long, "folder": "ffffffffffffffff",
			"pages": []any{obj{"_id": "p", "name": long, "type": "text", "text": obj{"content": body, "markdown": body, "format": 2}}},
		})},
		{Name: "a.json", Data: mustJSON(t, obj{
			"_id": "aaaaaaaaaaaaaaaa", "name": long, "type": "npc", "prototypeToken": obj{"name": long},
			"system": obj{"details": obj{"biography": obj{"value": body}}},
		})},
		{Name: "s.json", Data: mustJSON(t, obj{
			"_id": "ssssssssssssssss", "name": long, "width": 10, "height": 10, "grid": obj{"type": 1, "size": 5},
			"notes":  []any{obj{"_id": "n", "text": long, "x": 1, "y": 1}},
			"levels": []any{obj{"_id": "l", "name": long, "background": obj{"src": "a.webp"}}},
		})},
		{Name: "old.json", Data: mustJSON(t, obj{"_id": "oooooooooooooooo", "name": "Old", "content": body})},
	})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	a, s := w.Actors[0], w.Scenes[0]
	var j, old Journal
	for _, e := range w.Journals {
		if e.Name == "Old" {
			old = e
		} else {
			j = e
		}
	}
	for what, got := range map[string]string{
		"folder name":  w.Folders["ffffffffffffffff"].Name,
		"journal name": j.Name, "page name": j.Pages[0].Name,
		"actor name": a.Name, "token name": a.TokenName,
		"scene name": s.Name, "note text": s.Notes[0].Text, "level name": s.Levels[0].Name,
	} {
		if len(got) > maxLineBytes || len(got) < maxLineBytes-4 {
			t.Errorf("%s is %d bytes, want it cut to just under %d", what, len(got), maxLineBytes)
		}
		if !strings.HasPrefix(long, got) || strings.ToValidUTF8(got, "") != got {
			t.Errorf("%s is not a prefix of the original cut at a rune boundary", what)
		}
	}
	// Text is not a one-line field and stays whole.
	bio, _ := a.System["details"].(map[string]any)["biography"].(map[string]any)["value"].(string)
	for what, got := range map[string]string{
		"page HTML": j.Pages[0].HTML, "page Markdown": j.Pages[0].Markdown,
		"biography": bio, "pre-v10 content": old.Pages[0].HTML,
	} {
		if got != body {
			t.Errorf("%s was changed (%d bytes, want %d)", what, len(got), len(body))
		}
	}
	// A short name is the string that was decoded, not a copy.
	if short := cutLine("Tavern"); short != "Tavern" {
		t.Errorf("cutLine(short) = %q", short)
	}
}

// TestRepeatedListingsFullScale is the recheck's attack at its own size, run
// through the reader alone: FVTT_FULL_SCALE=1.
func TestRepeatedListingsFullScale(t *testing.T) {
	if !fullScale() {
		t.Skip("set FVTT_FULL_SCALE=1")
	}
	refs := make([]any, 80_000)
	for i := range refs {
		refs[i] = "p"
	}
	const j = "j000000000000001"
	for _, size := range []int{2 << 10, 500 << 10} {
		docs := map[string]any{
			"!journal!" + j:              obj{"_id": j, "name": "J", "pages": refs},
			"!journal.pages!" + j + ".p": obj{"_id": "p", "name": "P", "type": "text", "text": obj{"content": "<p>" + strings.Repeat("a<br>", size/5) + "</p>"}},
		}
		data := zipOf(t, levelDB(t, "world/data/journal", true, docs)...)
		var w *World
		peak := peakHeap(t, func() {
			var err error
			if w, err = Read([]File{{Name: "w.zip", Data: data}}); err != nil {
				t.Fatalf("Read: %v", err)
			}
		})
		text := 0
		for _, p := range w.Journals[0].Pages {
			text += len(p.HTML)
		}
		fmt.Fprintf(os.Stderr, "page of %d KiB listed 80000 times: %d pages, %d KiB of text, peak heap %d MiB\n",
			size>>10, len(w.Journals[0].Pages), text>>10, peak>>20)
		if len(w.Journals[0].Pages) != 1 || !bytes.Contains([]byte(w.Journals[0].Pages[0].HTML), []byte("a<br>")) {
			t.Errorf("want the one page")
		}
	}
}

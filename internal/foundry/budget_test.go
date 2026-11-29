package foundry_test

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
	"github.com/MrWong99/Glyphoxa/internal/foundry/htmlmd"
)

// TestPinToAHiddenPage: a Note that links one page of a journal is shown to
// the players Foundry would show that page to. When the page is hidden inside
// a journal they may read, the Note — its label and where it sits — is the
// GM's alone, and so is the Pin. With everything imported as known, a hidden
// page is public text and its Pin is public with it.
func TestPinToAHiddenPage(t *testing.T) {
	t.Parallel()
	world := func() *fvtt.World {
		j := textJournal("j1", "Phandalin", "<p>A town.</p>")
		j.Pages = append(j.Pages,
			fvtt.Page{ID: "hid", Name: "Cellar", Type: "text", HTML: "<p>Below.</p>", Ownership: nobody},
			fvtt.Page{ID: "lim", Name: "Rumour", Type: "text", HTML: "<p>Heard.</p>",
				Ownership: fvtt.Ownership{Known: true, Default: fvtt.OwnershipLimited}},
			// A hidden page without text is no part of the entry, but a Note
			// on it is still hidden with it.
			fvtt.Page{ID: "img", Name: "Sketch", Type: "image", Src: "sketch.png", Ownership: nobody},
			fvtt.Page{ID: "inh", Name: "Square", Type: "text", HTML: "<p>Open.</p>",
				Ownership: fvtt.Ownership{Known: true, Default: fvtt.OwnershipInherit}},
		)
		secret := textJournal("j2", "Hideout", "<p>Theirs.</p>")
		secret.Ownership = nobody
		secret.Pages[0].Ownership = nobody
		w := &fvtt.World{Journals: []fvtt.Journal{j, secret}}
		notes := []struct{ entry, page, label string }{
			{"j1", "", "The town"},
			{"j1", "hid", "GM cellar door"},
			{"j1", "lim", "GM rumour spot"},
			{"j1", "img", "GM sketch spot"},
			{"j1", "inh", "The square"},
			{"j1", "gone", "A page that is not there"},
			{"j2", "p", "GM hideout"},
		}
		// One scene each: a Map shows an entry once.
		for i, n := range notes {
			w.Scenes = append(w.Scenes, sceneOf(fmt.Sprintf("s%d", i),
				fvtt.Note{ID: "n", EntryID: n.entry, PageID: n.page, Text: n.label, X: 2000, Y: 2000}))
		}
		return w
	}
	for _, tc := range []struct {
		vis     foundry.Visibility
		private map[string]bool // by label
	}{
		{foundry.VisibilityFoundry, map[string]bool{
			"GM cellar door": true, "GM rumour spot": true, "GM sketch spot": true,
			// Its entry is GM-private, and so is every Pin to it.
			"GM hideout": true,
			// The page may be one the import could not read: the GM's.
			"A page that is not there": true,
		}},
		{foundry.VisibilityOpen, map[string]bool{}},
	} {
		b, _ := mustConvert(t, world(), foundry.Options{Visibility: tc.vis})
		if len(b.Campaign.Maps) != 7 {
			t.Fatalf("%s: %d maps, want 7", tc.vis, len(b.Campaign.Maps))
		}
		for _, m := range b.Campaign.Maps {
			if len(m.Pins) != 1 {
				t.Fatalf("%s: map %s has %d pins, want 1", tc.vis, m.ID, len(m.Pins))
			}
			pin := m.Pins[0]
			if pin.GMPrivate != tc.private[pin.LabelOverride] {
				t.Errorf("%s: pin %q: gm_private = %v, want %v", tc.vis, pin.LabelOverride, pin.GMPrivate, tc.private[pin.LabelOverride])
			}
		}
		if hideout := findNode(t, b, "j:j2"); hideout.GMPrivate != (tc.vis == foundry.VisibilityFoundry) {
			t.Errorf("%s: hideout gm_private = %v", tc.vis, hideout.GMPrivate)
		}
	}
}

// TestPinToAHiddenPageWins: two Notes of one scene name the same entry and a
// Map shows an entry once. If either is the GM's alone, the one Pin is.
func TestPinToAHiddenPageWins(t *testing.T) {
	t.Parallel()
	j := textJournal("j1", "Phandalin", "<p>A town.</p>")
	j.Pages = append(j.Pages, fvtt.Page{ID: "hid", Name: "Cellar", Type: "text", HTML: "<p>Below.</p>", Ownership: nobody})
	for name, notes := range map[string][]fvtt.Note{
		"hidden first": {
			{ID: "a", EntryID: "j1", PageID: "hid", Text: "GM cellar", X: 2000, Y: 2000},
			{ID: "b", EntryID: "j1", Text: "Town", X: 3000, Y: 2000},
		},
		"hidden second": {
			{ID: "a", EntryID: "j1", Text: "Town", X: 3000, Y: 2000},
			{ID: "b", EntryID: "j1", PageID: "hid", Text: "GM cellar", X: 2000, Y: 2000},
		},
	} {
		w := &fvtt.World{Journals: []fvtt.Journal{j}, Scenes: []fvtt.Scene{sceneOf("s", notes...)}}
		b, _ := mustConvert(t, w, foundry.Options{})
		for _, pin := range findMap(t, b, "s:s").Pins {
			if pin.LabelOverride == "GM cellar" && !pin.GMPrivate {
				t.Errorf("%s: the label of a Note on a hidden page is on a public Pin: %+v", name, pin)
			}
		}
	}
}

func aspectValue(n bundle.Node, key string) string {
	a, _ := aspect(n, key)
	return a.Value
}

// longName is a name as long as an entry's may be, in four-byte characters:
// 800 bytes, which a thirty-byte unlabelled link stands for.
var longName = strings.Repeat("\U00020000", 200)

// linkWorld is journals whose one page is unlabelled links to an actor with
// the longest name there is: text that comes out some twenty-five times the
// size it went in. Everything is as public as own says.
func linkWorld(journals, links int, own fvtt.Ownership) *fvtt.World {
	w := &fvtt.World{Actors: []fvtt.Actor{{
		ID: "aaaaaaaaaaaaaaaa", Name: longName, Type: "npc", Ownership: own,
		System: map[string]any{"details": map[string]any{"biography": map[string]any{"value": "<p>bio</p>"}}},
	}}}
	for i := range journals {
		j := textJournal(fmt.Sprintf("j%015d", i), fmt.Sprintf("Journal %d", i),
			fmt.Sprintf("<p>%d</p><p>", i)+strings.Repeat("@UUID[Actor.aaaaaaaaaaaaaaaa] ", links)+"</p>")
		j.Ownership = own
		w.Journals = append(w.Journals, j)
	}
	return w
}

func bundleText(b *bundle.Bundle) int64 {
	n := int64(len(b.Campaign.Name))
	for _, node := range b.Campaign.Nodes {
		n += int64(len(node.Name) + len(node.Body))
		for _, a := range node.Aspects {
			n += int64(len(a.Key) + len(a.Value))
		}
		for _, tag := range node.Tags {
			n += int64(len(tag))
		}
	}
	for _, m := range b.Campaign.Maps {
		n += int64(len(m.Name))
		for _, p := range m.Pins {
			n += int64(len(p.LabelOverride))
		}
	}
	return n
}

// TestTextBudget: the text of one import is bounded whatever its source
// comes to. Two hundred journals of twelve kilobytes each would be a bundle
// of 64 MiB of bodies; the import is refused, with a code the dialog has
// copy for. A world just inside the budget converts, and what comes out is
// inside it too.
func TestTextBudget(t *testing.T) {
	t.Parallel()
	const links = 400 // 320 KB of names per journal, under the body cap
	for _, own := range []fvtt.Ownership{observer, nobody} {
		_, _, err := foundry.Convert(linkWorld(200, links, own), foundry.Options{})
		if code := uploadCode(err); code != "foundry_too_much_text" {
			t.Fatalf("ownership %d: err = %v (code %q), want foundry_too_much_text", own.Default, err, code)
		}
	}
	b, notices := mustConvert(t, linkWorld(40, links, observer), foundry.Options{})
	if got := bundleText(b); got < 12<<20 || got > foundry.MaxTextBytes {
		t.Errorf("bundle text = %d bytes, want 12 MiB to %d", got, foundry.MaxTextBytes)
	}
	if noticeCount(notices, "foundry_text_truncated") != 0 {
		t.Errorf("notices %+v: nothing was cut", notices)
	}
}

// TestHTMLCutIsReported: the HTML converter stops at a number of tags as well
// as at a size, and what it left out counts as cut text like any other.
func TestHTMLCutIsReported(t *testing.T) {
	t.Parallel()
	html := "<p>head</p>" + strings.Repeat("<i>x</i> ", 40_000) + "<p>the tail</p>"
	if len(html) >= foundry.MaxSourceBytes {
		t.Fatalf("fixture is %d bytes; it must be cut for its markup, not its size", len(html))
	}
	w := &fvtt.World{Journals: []fvtt.Journal{textJournal("j1", "Dense", html)}}
	b, notices := mustConvert(t, w, foundry.Options{})
	body := findNode(t, b, "j:j1").Body
	if strings.Contains(body, "the tail") {
		t.Skip("the HTML converter took all 80 000 tags; nothing was cut")
	}
	if noticeCount(notices, "foundry_text_truncated") != 1 {
		t.Errorf("notices %+v; the page lost its end without a word", notices)
	}
}

// retained converts the world build returns and reports how much heap the
// bundle keeps alive once the world is gone, next to the text it carries.
// Not for parallel tests: it reads the heap of the whole process.
func retained(t *testing.T, build func() *fvtt.World) (heap, text int64) {
	t.Helper()
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	before := int64(m.HeapAlloc)
	b, _, err := foundry.Convert(build(), foundry.Options{})
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.ReadMemStats(&m)
	heap, text = int64(m.HeapAlloc)-before, bundleText(b)
	runtime.KeepAlive(b)
	return heap, text
}

// TestBundlePinsNothing: what the bundle keeps of a long text is a copy. A
// slice of the converted text would keep all of it alive — megabytes behind a
// body that was cut to a line — and the bundle lives on through the encoding
// and the import.
//
// Not parallel: it measures the heap.
func TestBundlePinsNothing(t *testing.T) {
	for name, build := range map[string]func() *fvtt.World{
		// Three pages of 300 KB joined; the body keeps 100 000 characters.
		"bodies cut short": func() *fvtt.World {
			w := &fvtt.World{}
			for i := range 16 {
				html := fmt.Sprintf("<p>%d</p><p>", i) + strings.Repeat("plain words ", 25_000) + "</p>"
				j := textJournal(fmt.Sprintf("j%d", i), "J", html)
				j.Pages = append(j.Pages, fvtt.Page{ID: "q", Name: "Q", Type: "text", HTML: html},
					fvtt.Page{ID: "r", Name: "R", Type: "text", HTML: html})
				w.Journals = append(w.Journals, j)
			}
			return w
		},
		// One secret block of 300 KB; the GM notes keep 100 000 characters.
		"notes cut short": func() *fvtt.World {
			w := &fvtt.World{}
			for i := range 16 {
				w.Journals = append(w.Journals, textJournal(fmt.Sprintf("j%d", i), "J",
					fmt.Sprintf(`<p>%d</p><section class="secret"><p>`, i)+strings.Repeat("secret words ", 25_000)+"</p></section>"))
			}
			return w
		},
		// A one-line field that is one word of megabytes: the Aspect keeps
		// its first 2000 characters. So do the name, the tag of the folder
		// and the label of a Pin, each cut out of a long line.
		"lines cut short": func() *fvtt.World {
			w := &fvtt.World{Folders: map[string]fvtt.Folder{}}
			for i := range 4 {
				big := func(what string) string { return fmt.Sprintf("%s%d", what, i) + strings.Repeat("x", 2<<20) }
				id := fmt.Sprintf("a%d", i)
				w.Folders[id] = fvtt.Folder{ID: id, Name: big("folder"), Type: "Actor"}
				w.Actors = append(w.Actors, fvtt.Actor{
					ID: id, Name: big("name"), Type: "npc", Folder: id, Ownership: observer,
					System: map[string]any{"details": map[string]any{
						"biography": map[string]any{"value": "<p>bio</p>"},
						"alignment": big("alignment"), "blurb": big("blurb"),
						"type": map[string]any{"value": big("type")},
					}},
				})
				w.Scenes = append(w.Scenes, fvtt.Scene{
					ID: id, Name: big("scene"), Width: 100, Height: 100, Ownership: observer,
					Notes: []fvtt.Note{{ID: "n", Text: big("label"), X: 50, Y: 50}},
				})
			}
			w.Title, w.System = strings.Repeat("t", 2<<20), strings.Repeat("s", 2<<20)
			return w
		},
	} {
		heap, text := retained(t, build)
		t.Logf("%s: the bundle keeps %d KiB of heap for %d KiB of text", name, heap>>10, text>>10)
		if heap > text+1<<20 {
			t.Errorf("%s: the bundle keeps %d KiB of heap alive for %d KiB of text", name, heap>>10, text>>10)
		}
	}
}

// deepFolders is a chain of the deepest folder nesting the converter follows,
// each folder with a name as long as the reader lets one be; it returns the
// innermost folder's id.
func deepFolders(w *fvtt.World) string {
	w.Folders = map[string]fvtt.Folder{}
	parent := ""
	for i := range 32 {
		id := fmt.Sprintf("f%02d", i)
		w.Folders[id] = fvtt.Folder{ID: id, Name: fmt.Sprintf("%02d ", i) + strings.Repeat("Ortsnamen ", 100), Type: "JournalEntry", Parent: parent}
		parent = id
	}
	return parent
}

// allocated runs fn and returns the bytes it allocated. Not for parallel
// tests: the count is the whole process's.
func allocated(fn func()) int64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	before := m.TotalAlloc
	fn()
	runtime.ReadMemStats(&m)
	return int64(m.TotalAlloc - before)
}

// TestFoldersCostNothingPerEntry: a folder chain is worked out once, not for
// every document in it, and a world with too many entries is refused before
// any entry is built. Thirty-two folders deep with kilobyte names, walking
// the chain cost 25 KB of garbage and two thirds of a millisecond per entry —
// for an upload of a few kilobytes that was then refused.
//
// Not parallel: it counts allocations.
func TestFoldersCostNothingPerEntry(t *testing.T) {
	world := func(journals int) *fvtt.World {
		w := &fvtt.World{}
		inner := deepFolders(w)
		for i := range journals {
			j := textJournal(fmt.Sprintf("j%05d", i), fmt.Sprintf("J%d", i), "<p>x</p>")
			j.Folder = inner
			w.Journals = append(w.Journals, j)
		}
		return w
	}
	t.Run("refused before the entries", func(t *testing.T) {
		w := world(6000)
		var err error
		got := allocated(func() { _, _, err = foundry.Convert(w, foundry.Options{}) })
		if uploadCode(err) != "foundry_too_many_entries" || !strings.Contains(err.Error(), "6000 entries") {
			t.Fatalf("err = %v, want foundry_too_many_entries naming 6000", err)
		}
		t.Logf("allocated %d KiB refusing 6000 entries", got>>10)
		// Converting a text costs some 12 KB however short it is; walking
		// the chain for every entry came to 280 KB each.
		if got > 6000*(40<<10) {
			t.Errorf("allocated %d KiB to refuse 6000 entries; the cap comes before the work per entry", got>>10)
		}
	})
	t.Run("walked once", func(t *testing.T) {
		w := world(2000)
		var b *bundle.Bundle
		var err error
		got := allocated(func() { b, _, err = foundry.Convert(w, foundry.Options{}) })
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("allocated %d KiB for 2000 entries in a deep folder", got>>10)
		if got > 2000*(40<<10) {
			t.Errorf("allocated %d KiB for 2000 small entries; the folder chain is walked once", got>>10)
		}
		tags := b.Campaign.Nodes[1999].Tags
		if len(tags) != 20 || !strings.HasPrefix(tags[0], "00 Ortsnamen") || !strings.HasPrefix(tags[19], "19 Ortsnamen") {
			t.Errorf("tags = %q", tags)
		}
		// Each entry has tags of its own to change.
		b.Campaign.Nodes[0].Tags[0] = "changed"
		if b.Campaign.Nodes[1].Tags[0] == "changed" {
			t.Error("two entries share one tag list")
		}
		if typ := b.Campaign.Nodes[0].Type; typ != "note" {
			t.Errorf("type = %q", typ)
		}
	})
}

// manyPages is one journal whose pages all show the same text: what a reader
// that did not notice a page listed many times would hand on.
func manyPages(pages int, html string) *fvtt.World {
	j := textJournal("j1", "Listed", html)
	for i := 1; i < pages; i++ {
		j.Pages = append(j.Pages, fvtt.Page{ID: fmt.Sprintf("p%d", i), Name: "P", Type: "text", HTML: html})
	}
	return &fvtt.World{Journals: []fvtt.Journal{j}}
}

// TestWorkBudget: the converter bounds its own work. However many texts it is
// handed and however often the same one, the source text it converts stays
// within a budget — every conversion counted, the second one of a text too —
// and a world past it is refused instead of holding the import slot.
func TestWorkBudget(t *testing.T) {
	t.Parallel()
	const pageBytes = 16 << 10
	html := "<p>" + strings.Repeat("x", pageBytes-7) + "</p>"

	t.Run("refused past the budget", func(t *testing.T) {
		t.Parallel()
		// 4 MiB of source against a budget of one: a conversion of plain
		// text is at least one unit for each byte read and each written.
		_, _, work, err := foundry.ConvertBudgeted(manyPages(256, html), foundry.Options{}, foundry.MaxTextBytes, 1<<20)
		if uploadCode(err) != "foundry_too_much_text" {
			t.Fatalf("err = %v, want foundry_too_much_text", err)
		}
		if work.Conversions > 33 {
			t.Errorf("%d conversions of 16 KiB under a budget of 1 MiB", work.Conversions)
		}
	})
	t.Run("every conversion is charged", func(t *testing.T) {
		t.Parallel()
		// Players may not know the actor, so every body is converted twice.
		w := linkWorld(8, 500, observer)
		w.Actors[0].Ownership = nobody
		b, _, work, err := foundry.ConvertBudgeted(w, foundry.Options{}, foundry.MaxTextBytes, foundry.MaxWork)
		if err != nil {
			t.Fatal(err)
		}
		source := int64(0)
		for _, j := range w.Journals {
			source += int64(len(j.Pages[0].HTML))
		}
		if work.Conversions != 17 || work.Units < 2*source {
			t.Errorf("%d conversions charged %d units; want 17 (8 bodies twice, 1 biography) and at least %d",
				work.Conversions, work.Units, 2*source)
		}
		if body := findNode(t, b, "j:j000000000000000").Body; strings.Contains(body, longName) || !strings.Contains(body, "(link)") {
			t.Errorf("body shows the name of a GM-private actor: %.80q", body)
		}
		// The same world a little over what it needs is refused in the
		// second round: the budget is one for the whole import.
		_, _, _, err = foundry.ConvertBudgeted(w, foundry.Options{}, foundry.MaxTextBytes, work.Units-1)
		if uploadCode(err) != "foundry_too_much_text" {
			t.Errorf("err = %v with a budget one unit short, want foundry_too_much_text", err)
		}
	})
	t.Run("every text is charged, however short", func(t *testing.T) {
		t.Parallel()
		// 3000 pages of one letter: three kilobytes of source, and 3000
		// conversions. Charged by the byte they were free.
		_, _, work, err := foundry.ConvertBudgeted(manyPages(3000, "x"), foundry.Options{}, foundry.MaxTextBytes, foundry.MaxWork)
		if err != nil {
			t.Fatal(err)
		}
		if work.Conversions != 3000 || work.Units < 3000*htmlmd.WorkBase {
			t.Errorf("%d conversions charged %d units; want at least %d for each", work.Conversions, work.Units, htmlmd.WorkBase)
		}
	})
	t.Run("work is charged, not length", func(t *testing.T) {
		t.Parallel()
		// The same length of prose and of marker characters: restoring the
		// markers is several passes over the line.
		charged := func(unit string) int64 {
			_, _, work, err := foundry.ConvertBudgeted(manyPages(8, strings.Repeat(unit, 2000/len(unit))), foundry.Options{},
				foundry.MaxTextBytes, foundry.MaxWork)
			if err != nil {
				t.Fatal(err)
			}
			return work.Units
		}
		if prose, markers := charged("word "), charged("~~a~~"); markers < 3*prose {
			t.Errorf("charged %d units for prose and %d for marker characters of the same length", prose, markers)
		}
	})
	t.Run("headings are charged", func(t *testing.T) {
		t.Parallel()
		// A page's name becomes a heading through the HTML converter too.
		charged := func(name string) int64 {
			j := textJournal("j1", "J", "<p>one</p>")
			j.Pages[0].Name = name
			j.Pages = append(j.Pages, fvtt.Page{ID: "q", Name: name, Type: "text", HTML: "<p>two</p>"})
			_, _, work, err := foundry.ConvertBudgeted(&fvtt.World{Journals: []fvtt.Journal{j}}, foundry.Options{},
				foundry.MaxTextBytes, foundry.MaxWork)
			if err != nil {
				t.Fatal(err)
			}
			return work.Units
		}
		// A name is cut to 200 characters: 199 more read and written, twice.
		if short, long := charged("P"), charged(strings.Repeat("P", 800)); long-short < 2*2*199 {
			t.Errorf("charged %d units with one-letter page names and %d with names of 800", short, long)
		}
	})
	t.Run("names and labels count as text", func(t *testing.T) {
		t.Parallel()
		// No body to speak of: the text is in the entries' names, their tags
		// and the Pins' labels, which only the finished bundle shows.
		w := &fvtt.World{Folders: map[string]fvtt.Folder{"f": {ID: "f", Name: strings.Repeat("t", 40), Type: "JournalEntry"}}}
		var notes []fvtt.Note
		for i := range 50 {
			j := textJournal(fmt.Sprintf("j%02d", i), fmt.Sprintf("%02d ", i)+strings.Repeat("n", 190), "<p>x</p>")
			j.Folder = "f"
			w.Journals = append(w.Journals, j)
			notes = append(notes, fvtt.Note{ID: fmt.Sprintf("n%d", i), EntryID: j.ID, Text: strings.Repeat("l", 200), X: 2000, Y: 2000})
		}
		w.Scenes = []fvtt.Scene{sceneOf("s", notes...)}
		b, _, work, err := foundry.ConvertBudgeted(w, foundry.Options{}, foundry.MaxTextBytes, foundry.MaxWork)
		if err != nil {
			t.Fatal(err)
		}
		// 50 names of 193, 50 tags of 40, 50 labels of 200, 50 bodies of 1.
		if want := bundleText(b); work.TextBytes != want || want < 50*(193+40+200+1) {
			t.Errorf("counted %d bytes of text, the bundle carries %d", work.TextBytes, want)
		}
		_, _, _, err = foundry.ConvertBudgeted(w, foundry.Options{}, work.TextBytes-1, foundry.MaxWork)
		if uploadCode(err) != "foundry_too_much_text" {
			t.Errorf("err = %v with a text budget one byte short, want foundry_too_much_text", err)
		}
	})
	t.Run("an oversized source is charged for its length", func(t *testing.T) {
		t.Parallel()
		// 3 MiB of pasted picture and a line of text: little is converted,
		// but shortening the source reads all of it.
		page := `<img src="data:image/png;base64,` + strings.Repeat("A", 3<<20) + `"><p>Text.</p>`
		_, _, work, err := foundry.ConvertBudgeted(manyPages(4, page), foundry.Options{}, foundry.MaxTextBytes, foundry.MaxWork)
		if err != nil {
			t.Fatal(err)
		}
		if work.Units < 4*(3<<20)/16 {
			t.Errorf("charged %d units for reading 12 MiB of source", work.Units)
		}
	})
	t.Run("the text budget stops the survey", func(t *testing.T) {
		t.Parallel()
		_, _, work, err := foundry.ConvertBudgeted(linkWorld(64, 400, nobody), foundry.Options{}, 2<<20, foundry.MaxWork)
		if uploadCode(err) != "foundry_too_much_text" {
			t.Fatalf("err = %v, want foundry_too_much_text", err)
		}
		// 320 KB a journal: the seventh is over 2 MiB.
		if work.Conversions > 10 {
			t.Errorf("%d conversions before a 2 MiB text budget refused 320 KB journals", work.Conversions)
		}
	})
}

// TestWorkBudgetAtDefaults is the reproduction the budget was made for, at
// the real caps: one page handed on many thousand times, half a gigabyte of
// source. Before, every listing but the first was converted again, joined and
// kept. A conversion is charged when it is done, so the budget is overrun by
// one conversion at most.
func TestWorkBudgetAtDefaults(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("converts 270 MiB of text")
	}
	t.Parallel()
	html := "<p>" + strings.Repeat("x", 16<<10-7) + "</p>"
	_, _, work, err := foundry.ConvertBudgeted(manyPages(40_000, html), foundry.Options{}, foundry.MaxTextBytes, foundry.MaxWork)
	if uploadCode(err) != "foundry_too_much_text" {
		t.Fatalf("err = %v, want foundry_too_much_text", err)
	}
	if work.Units > foundry.MaxWork+htmlmd.WorkBase+htmlmd.MaxWorkPerByte*2*16<<10 {
		t.Errorf("did %d units of work under a budget of %d", work.Units, foundry.MaxWork)
	}
	if foundry.MaxWork != 512<<20 {
		t.Errorf("the work budget is %d", foundry.MaxWork)
	}
}

// TestJournalKeepsOnePageWorthOfText: a journal of many long pages costs the
// memory of the text its entry can keep, not of all its pages converted.
//
// Not parallel: it measures the heap.
func TestJournalKeepsOnePageWorthOfText(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("converts 40 MiB of text")
	}
	const pages = 80
	html := "<p>" + strings.Repeat("word ", 100_000) + "</p>" // 500 KB
	w := manyPages(pages, html)
	var (
		b       *bundle.Bundle
		notices []bundle.Notice
		err     error
	)
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	base := m.HeapInuse
	peak := heapPeak(func() { b, notices, err = foundry.Convert(w, foundry.Options{}) })
	if err != nil {
		t.Fatal(err)
	}
	rise := int64(peak) - int64(base)
	t.Logf("%d pages of 500 KB: heap rose by %d KiB", pages, rise>>10)
	// All eighty converted pages at once would be 40 MiB, and as much again
	// joined; what one conversion leaves behind until the next collection is
	// some 25 MiB.
	if rise > 40<<20 {
		t.Errorf("heap rose by %d KiB converting one journal of %d pages", rise>>10, pages)
	}
	if noticeCount(notices, "foundry_text_truncated") != 1 {
		t.Errorf("notices %+v", notices)
	}
	if n := len([]rune(findNode(t, b, "j:j1").Body)); n > 100_000 || n < 90_000 {
		t.Errorf("body is %d characters", n)
	}
}

// TestEntryCapComesBeforeTheEntries: a world with more entries than one import
// takes is refused once the survey has counted them, before any body is
// converted a second time.
func TestEntryCapComesBeforeTheEntries(t *testing.T) {
	t.Parallel()
	w := &fvtt.World{Journals: []fvtt.Journal{textJournal("hidden", "Hidden", "<p>x</p>")}}
	w.Journals[0].Ownership = nobody
	for i := range 60 {
		w.Journals = append(w.Journals, textJournal(fmt.Sprintf("j%02d", i), "J", "<p>See @UUID[JournalEntry.hidden].</p>"))
	}
	_, _, work, err := foundry.ConvertCounting(context.Background(), w, foundry.Options{}, 50, 200, 1<<20)
	if uploadCode(err) != "foundry_too_many_entries" || !strings.Contains(err.Error(), "61 entries") {
		t.Fatalf("err = %v, want foundry_too_many_entries naming 61", err)
	}
	if work.Conversions != 61 {
		t.Errorf("%d conversions for 61 texts of a refused world", work.Conversions)
	}
	// Under the cap every body is converted again: none may name the journal.
	if _, _, work, err = foundry.ConvertCounting(context.Background(), w, foundry.Options{}, 61, 200, 1<<20); err != nil || work.Conversions != 121 {
		t.Errorf("err = %v, %d conversions; want 121 for 61 texts, 60 of them twice", err, work.Conversions)
	}
}

// TestManyNamesInOneBody: a draft remembers only so many of the names its
// body shows. One that shows more is converted again all the same, and the
// name of a GM-private entry among them, however far down, stays out of the
// text players read — and in the secret block next to it.
func TestManyNamesInOneBody(t *testing.T) {
	t.Parallel()
	for _, hidden := range []int{0, 5, 31, 32, 33, 59} {
		w := &fvtt.World{}
		var html strings.Builder
		for i := range 60 {
			j := textJournal(fmt.Sprintf("t%02d", i), fmt.Sprintf("Target%02d", i), "<p>x</p>")
			if i == hidden {
				j.Ownership = nobody
			}
			w.Journals = append(w.Journals, j)
			fmt.Fprintf(&html, "<p>@UUID[JournalEntry.t%02d]</p>", i)
		}
		fmt.Fprintf(&html, `<section class="secret"><p>@UUID[JournalEntry.t%02d]</p></section>`, hidden)
		w.Journals = append(w.Journals, textJournal("src", "Source", html.String()))
		b, _, work, err := foundry.ConvertCounting(context.Background(), w, foundry.Options{}, 2000, 200, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		n := findNode(t, b, "j:src")
		name := fmt.Sprintf("Target%02d", hidden)
		if strings.Contains(n.Body, name) || strings.Count(n.Body, "(link)") != 1 || strings.Count(n.Body, "Target") != 59 {
			t.Errorf("hidden %d: body %q", hidden, n.Body)
		}
		if aspectValue(n, "GM notes") != name {
			t.Errorf("hidden %d: GM notes %q, want the name", hidden, aspectValue(n, "GM notes"))
		}
		if work.Conversions != 62 {
			t.Errorf("hidden %d: %d conversions, want 62: 61 texts and one body again", hidden, work.Conversions)
		}
	}
}

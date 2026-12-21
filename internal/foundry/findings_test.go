package foundry_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

var (
	observer = fvtt.Ownership{Known: true, Default: fvtt.OwnershipObserver}
	limited  = fvtt.Ownership{Known: true, Default: fvtt.OwnershipLimited}
	nobody   = fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone}
)

// bigPNG is a PNG header followed by zeros: large once inflated, tiny zipped.
func bigPNG(size int) []byte {
	return append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, size-8)...)
}

func imageCount(b *bundle.Bundle) int {
	n := 0
	for _, m := range b.Campaign.Maps {
		if m.ImageBase64 != "" {
			n++
		}
	}
	return n
}

// TestSharedImageIsInflatedOnce: hundreds of scenes that show the same file
// cost one lookup, not one each. Before, every scene inflated the file to see
// whether it was a picture and every kept one inflated it again, so a 33 KB
// upload held the import slot for seconds per hundred scenes.
//
// Not parallel: it reads the process's allocation counter.
func TestSharedImageIsInflatedOnce(t *testing.T) {
	const size, scenes = 4 << 20, 300
	docs := make([]obj, 0, scenes)
	for i := range scenes {
		docs = append(docs, scene(fmt.Sprintf("s%03d", i), fmt.Sprintf("Scene %03d", i), "maps/a.png", fvtt.OwnershipObserver))
	}
	w := readWorld(t, append(docFiles(t, docs...), file{"maps/a.png", bigPNG(size)})...)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	b, notices, work, err := foundry.ConvertCounting(context.Background(), w, foundry.Options{}, foundry.MaxNodes, foundry.MaxMaps, foundry.MaxImageBytes)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if work.ImageLookups != 1 {
		t.Errorf("asked the upload %d times for one file", work.ImageLookups)
	}
	// One inflation and one encoding are some 10 MiB; one inflation per scene
	// would be 1.2 GiB.
	if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 128 {
		t.Errorf("allocated %d MiB for %d scenes sharing a %d MiB image", got, scenes, size>>20)
	}
	if len(b.Campaign.Maps) != foundry.MaxMaps {
		t.Fatalf("%d maps, want %d", len(b.Campaign.Maps), foundry.MaxMaps)
	}
	// Each Map that shows the image is charged for it: 32 MiB holds eight.
	const fit = 8
	if got := imageCount(b); got != fit {
		t.Errorf("%d maps carry the image, want %d", got, fit)
	}
	if got := noticeCount(notices, "foundry_images_over_budget"); got != foundry.MaxMaps-fit {
		t.Errorf("over budget = %d, want %d", got, foundry.MaxMaps-fit)
	}
	if got := noticeCount(notices, "foundry_scenes_skipped"); got != scenes-foundry.MaxMaps {
		t.Errorf("scenes skipped = %d, want %d", got, scenes-foundry.MaxMaps)
	}
}

// TestSharedImageThroughConvert is the same world through the public entry
// point, bounded by allocation alone.
//
// Not parallel: it reads the process's allocation counter.
func TestSharedImageThroughConvert(t *testing.T) {
	const size, scenes = 4 << 20, 300
	docs := make([]obj, 0, scenes)
	for i := range scenes {
		docs = append(docs, scene(fmt.Sprintf("s%03d", i), "S", "maps/a.png", fvtt.OwnershipObserver))
	}
	w := readWorld(t, append(docFiles(t, docs...), file{"maps/a.png", bigPNG(size)})...)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	b, _, err := foundry.Convert(w, foundry.Options{})
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 128 {
		t.Errorf("allocated %d MiB for %d scenes sharing a %d MiB image", got, scenes, size>>20)
	}
	if len(b.Campaign.Maps) != foundry.MaxMaps {
		t.Errorf("%d maps", len(b.Campaign.Maps))
	}
}

// TestMapCapComesBeforeImages: once the Maps are all taken, no further scene
// has its picture looked at.
func TestMapCapComesBeforeImages(t *testing.T) {
	t.Parallel()
	docs := []obj{
		scene("p1", "Pinned 1", "maps/p1.png", fvtt.OwnershipObserver, note("n", "", "Here", 2000, 2000)),
		scene("p2", "Pinned 2", "", fvtt.OwnershipObserver, note("n", "", "Here", 2000, 2000)),
	}
	files := []file{{"maps/p1.png", pngBytes}}
	for i := range 50 {
		src := fmt.Sprintf("maps/plain%02d.png", i)
		// In front of the pinned scenes in the world's order: the rank
		// decides, not the position.
		docs = append([]obj{scene(fmt.Sprintf("a%02d", i), "Plain", src, fvtt.OwnershipObserver)}, docs...)
		files = append(files, file{src, pngBytes})
	}
	w := readWorld(t, append(docFiles(t, docs...), files...)...)

	b, notices, work, err := foundry.ConvertCounting(context.Background(), w, foundry.Options{}, 2000, 2, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	checkBundle(t, b, notices)
	if work.ImageLookups != 1 {
		t.Errorf("%d lookups; want 1, the one kept scene that names a picture", work.ImageLookups)
	}
	if len(b.Campaign.Maps) != 2 || noticeCount(notices, "foundry_scenes_skipped") != 50 {
		t.Errorf("%d maps, %d scenes skipped; want 2 and 50", len(b.Campaign.Maps), noticeCount(notices, "foundry_scenes_skipped"))
	}

	// With room left, scenes without Pins are looked at until it is filled.
	b, _, work, err = foundry.ConvertCounting(context.Background(), w, foundry.Options{}, 2000, 5, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if work.ImageLookups != 4 || len(b.Campaign.Maps) != 5 {
		t.Errorf("%d lookups, %d maps; want 4 and 5", work.ImageLookups, len(b.Campaign.Maps))
	}
}

// TestImageLookupsAreCapped: scenes that each name a different missing file
// cannot make the converter ask without end.
func TestImageLookupsAreCapped(t *testing.T) {
	t.Parallel()
	w := &fvtt.World{Journals: []fvtt.Journal{textJournal("j", "J", "<p>x</p>")}}
	for i := range foundry.MaxImageLookups + 500 {
		s := sceneOf(fmt.Sprintf("s%05d", i))
		s.Levels = []fvtt.Level{{Src: fmt.Sprintf("maps/%d.png", i)}}
		w.Scenes = append(w.Scenes, s)
	}
	b, notices, work, err := foundry.ConvertCounting(context.Background(), w, foundry.Options{}, 2000, 200, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if work.ImageLookups != foundry.MaxImageLookups {
		t.Errorf("%d lookups, want the cap of %d", work.ImageLookups, foundry.MaxImageLookups)
	}
	if len(b.Campaign.Maps) != 0 || noticeCount(notices, "foundry_scenes_skipped") != len(w.Scenes) {
		t.Errorf("%d maps, %d skipped", len(b.Campaign.Maps), noticeCount(notices, "foundry_scenes_skipped"))
	}
}

// TestSameImageTwice: two Maps showing one file both get it, from one lookup,
// and each is charged to the budget.
func TestSameImageTwice(t *testing.T) {
	t.Parallel()
	img := bigPNG(100)
	w := readWorld(t, append(docFiles(t,
		scene("a", "A", "maps/a.png", fvtt.OwnershipObserver),
		scene("b", "B", "maps/a.png", fvtt.OwnershipObserver),
		scene("c", "C", "maps/a.png", fvtt.OwnershipObserver),
	), file{"maps/a.png", img})...)
	b, notices, work, err := foundry.ConvertCounting(context.Background(), w, foundry.Options{}, 2000, 200, 250)
	if err != nil {
		t.Fatal(err)
	}
	checkBundle(t, b, notices)
	if work.ImageLookups != 1 {
		t.Errorf("%d lookups", work.ImageLookups)
	}
	if findMap(t, b, "s:a").ImageBase64 == "" || findMap(t, b, "s:b").ImageBase64 == "" || findMap(t, b, "s:c").ImageBase64 != "" {
		t.Errorf("want the image on a and b, and c over budget")
	}
	if noticeCount(notices, "foundry_images_over_budget") != 1 {
		t.Errorf("notices = %+v", notices)
	}
}

func TestConvertStopsWhenTheRequestIsGone(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, work, err := foundry.ConvertCounting(ctx, richWorld(t), foundry.Options{}, 2000, 200, 1<<20)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if work.ImageLookups != 0 || work.Conversions != 0 {
		t.Errorf("did %+v after the request was gone", work)
	}
}

// TestTextsAreConvertedOnce: finding out which documents have text does not
// double the work. Every text is converted once; only the player-visible text
// of an entry that names a document players may not know of is converted a
// second time, and no text a third.
func TestTextsAreConvertedOnce(t *testing.T) {
	t.Parallel()
	w := &fvtt.World{}
	for i := range 20 {
		w.Journals = append(w.Journals, textJournal(fmt.Sprintf("j%02d", i), fmt.Sprintf("J%02d", i),
			`<p>Text `+fmt.Sprint(i)+` with @UUID[JournalEntry.j00]{a label} and @UUID[JournalEntry.nowhere].</p>`))
	}
	convert := func(want int, why string) *bundle.Bundle {
		t.Helper()
		b, _, work, err := foundry.ConvertCounting(context.Background(), w, foundry.Options{}, 2000, 200, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		if work.Conversions != want {
			t.Errorf("%d conversions, want %d: %s", work.Conversions, want, why)
		}
		return b
	}
	convert(20, "no text shows a name")

	// A name players may see is final the first time.
	w.Journals[3].Pages[0].HTML = `<p>See @UUID[JournalEntry.j00].</p><section class="secret">And @UUID[JournalEntry.j01].</section>`
	b := convert(20, "the names shown are all of player-visible entries")
	if n := findNode(t, b, "j:j03"); n.Body != "See J00." || aspectValue(n, "GM notes") != "And J01." {
		t.Errorf("body = %q, aspects %+v", n.Body, n.Aspects)
	}

	// A name they may not see: the body once more, and the secret (which
	// keeps every name) not again.
	w.Journals[0].Ownership = fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone}
	w.Journals[1].Ownership = fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone}
	b = convert(21, "one player-visible text names a GM-private entry")
	if n := findNode(t, b, "j:j03"); n.Body != "See (link)." || aspectValue(n, "GM notes") != "And J01." {
		t.Errorf("body = %q, aspects %+v", n.Body, n.Aspects)
	}

	// A journal of several pages has only its player-visible ones redone,
	// and identical texts are each converted, once.
	w.Journals[3].Pages = append(w.Journals[3].Pages,
		fvtt.Page{ID: "h", Name: "Hidden", Type: "text", HTML: `<p>Of @UUID[JournalEntry.j01].</p>`,
			Ownership: fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone}},
		fvtt.Page{ID: "q", Name: "Plain", Type: "text", HTML: `<p>Plain.</p>`},
		fvtt.Page{ID: "r", Name: "Plain again", Type: "text", HTML: `<p>Plain.</p>`})
	convert(26, "23 texts, and the three player-visible pages of one journal again")
}

// edgeSet lists the edges as "from>to".
func edgeSet(b *bundle.Bundle) []string {
	var out []string
	for _, e := range b.Campaign.Edges {
		out = append(out, e.From+">"+e.To)
	}
	slices.Sort(out)
	return out
}

// TestSecretLinksMakeNoPublicEdges: an Edge has no privacy of its own, so a
// link that only GM-only text holds must not connect an entry players can
// see. The GM's own (private) entries keep every connection.
func TestSecretLinksMakeNoPublicEdges(t *testing.T) {
	t.Parallel()
	const hand, cult, ally = "hhhhhhhhhhhhhhhh", "cccccccccccccccc", "aaaaaaaaaaaaaaaa"
	to := func(id string) string { return `@UUID[JournalEntry.` + id + `]{them}` }
	secret := func(inner string) string { return `<section class="secret"><p>` + inner + `</p></section>` }
	targets := []fvtt.Journal{
		textJournal(hand, "Black Hand", "<p>Thieves.</p>"),
		textJournal(cult, "Cult", "<p>Cultists.</p>"),
		textJournal(ally, "Ally", "<p>Friends.</p>"),
	}
	journalWith := func(own fvtt.Ownership, pages ...fvtt.Page) fvtt.Journal {
		return fvtt.Journal{ID: "mayor", Name: "Mayor", Ownership: own, Pages: pages}
	}
	hiddenPage := fvtt.Page{ID: "p2", Name: "GM", Type: "text", Ownership: nobody, HTML: "<p>Pays " + to(cult) + ".</p>"}
	limitedPage := hiddenPage
	limitedPage.Ownership = limited
	publicPage := fvtt.Page{ID: "p1", Name: "Public", Type: "text", HTML: "<p>Kind man, friend of " + to(ally) + ".</p>" + secret("Secretly leads "+to(hand))}
	mdPage := fvtt.Page{ID: "p1", Name: "Public", Type: "text", Markdown: "Kind man, friend of " + to(ally) + ".\n\n" + secret("Secretly leads "+to(hand))}
	actorWith := func(own fvtt.Ownership, details map[string]any) fvtt.Actor {
		return fvtt.Actor{ID: "mayor", Name: "Mayor", Type: "npc", Ownership: own, System: map[string]any{"details": details}}
	}
	dnd := map[string]any{"biography": map[string]any{
		"public": "<p>Kind man, friend of " + to(ally) + ".</p>" + secret("Leads "+to(hand)),
		"value":  "<p>Pays " + to(cult) + ".</p>",
	}}
	pf2e := map[string]any{
		"publicNotes":  "<p>Kind man, friend of " + to(ally) + ".</p>",
		"privateNotes": "<p>Pays " + to(cult) + " and leads " + to(hand) + ".</p>",
	}
	all := []string{"j:" + ally + ">%s", "j:" + cult + ">%s", "j:" + hand + ">%s"}
	onlyAlly := all[:1]

	for name, tc := range map[string]struct {
		journal *fvtt.Journal
		actor   *fvtt.Actor
		open    bool
		want    []string
		// gm is text that must be in the GM notes and nowhere players read.
		gm []string
	}{
		"secret block":              {journal: new(journalWith(observer, publicPage)), want: onlyAlly, gm: []string{"Secretly leads"}},
		"secret block, open mode":   {journal: new(journalWith(observer, publicPage)), open: true, want: onlyAlly, gm: []string{"Secretly leads"}},
		"secret in a markdown page": {journal: new(journalWith(observer, mdPage)), want: onlyAlly, gm: []string{"Secretly leads"}},
		"hidden page":               {journal: new(journalWith(observer, publicPage, hiddenPage)), want: onlyAlly, gm: []string{"Secretly leads", "Pays"}},
		"limited page":              {journal: new(journalWith(observer, publicPage, limitedPage)), want: onlyAlly, gm: []string{"Secretly leads", "Pays"}},
		// In open mode a hidden page is public text like any other.
		"hidden page, open mode": {journal: new(journalWith(observer, publicPage, hiddenPage)), open: true, want: all[:2], gm: []string{"Secretly leads"}},
		"private journal":        {journal: new(journalWith(nobody, publicPage, hiddenPage)), want: all},
		"dnd5e biography":        {actor: new(actorWith(limited, dnd)), want: onlyAlly, gm: []string{"Leads", "Pays"}},
		"dnd5e, open mode":       {actor: new(actorWith(limited, dnd)), open: true, want: onlyAlly, gm: []string{"Leads", "Pays"}},
		"pf2e private notes":     {actor: new(actorWith(limited, pf2e)), want: onlyAlly, gm: []string{"Pays"}},
		"private actor":          {actor: new(actorWith(nobody, pf2e)), want: all},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := &fvtt.World{Journals: slices.Clone(targets)}
			ref := "j:mayor"
			if tc.journal != nil {
				w.Journals = append(w.Journals, *tc.journal)
			} else {
				w.Actors, ref = []fvtt.Actor{*tc.actor}, "a:mayor"
			}
			opts := foundry.Options{}
			if tc.open {
				opts.Visibility = foundry.VisibilityOpen
			}
			b, _ := mustConvert(t, w, opts)
			var want []string
			for _, f := range tc.want {
				want = append(want, fmt.Sprintf(f, ref))
			}
			if got := edgeSet(b); !slices.Equal(got, want) {
				t.Errorf("edges = %v\n   want %v", got, want)
			}
			n := findNode(t, b, ref)
			var notes strings.Builder
			for _, a := range n.Aspects {
				if !a.GMPrivate {
					t.Errorf("public aspect %+v", a)
				}
				notes.WriteString(a.Value + "\n")
			}
			for _, frag := range tc.gm {
				if strings.Contains(n.Body, frag) || !strings.Contains(notes.String(), frag) {
					t.Errorf("%q must be in the GM notes only; body %q, notes %q", frag, n.Body, notes.String())
				}
			}
		})
	}

	// A link that is in the public text as well counts, wherever the secret
	// copy of it stands.
	for _, html := range []string{
		secret("Leads "+to(hand)) + "<p>Fears " + to(hand) + ".</p>",
		"<p>Fears " + to(hand) + ".</p>" + secret("Leads "+to(hand)),
	} {
		w := &fvtt.World{Journals: append(slices.Clone(targets), textJournal("mayor", "Mayor", html))}
		b, _ := mustConvert(t, w, foundry.Options{})
		if got := edgeSet(b); !slices.Equal(got, []string{"j:" + hand + ">j:mayor"}) {
			t.Errorf("%s: edges = %v", html, got)
		}
	}
}

// TestUnlabelledLinkNames: an unlabelled link shows its target's name in text
// players read only when the target is an imported entry they may see.
func TestUnlabelledLinkNames(t *testing.T) {
	t.Parallel()
	link := func(kind, id string) string { return "@UUID[" + kind + "." + id + "]" }
	body := "<p>" + strings.Join([]string{
		"pub:" + link("JournalEntry", "pub"),
		"vault:" + link("JournalEntry", "vault"),
		"blank:" + link("JournalEntry", "blank"),
		"pinned:" + link("JournalEntry", "pinned"),
		"friend:" + link("Actor", "friend"),
		"spy:" + link("Actor", "spy"),
		"hero:" + link("Actor", "hero"),
		"villain:" + link("Actor", "villain"),
		"statblock:" + link("Actor", "statblock"),
		"cart:" + link("Actor", "cart"),
		"square:" + link("Scene", "square"),
		"ambush:" + link("Scene", "ambush"),
		"nomap:" + link("Scene", "nomap"),
		"labelled:" + "@UUID[JournalEntry.vault]{the old vault}",
		"legacy:" + "@JournalEntry[Vault of Azar]",
		"gone:" + link("JournalEntry", "gone"),
	}, " ") + "</p>"
	secret := `<section class="secret"><p>` + "vault:" + link("JournalEntry", "vault") + " ambush:" + link("Scene", "ambush") + `</p></section>`
	bio := func(html string) map[string]any { return map[string]any{"bio": html} }
	at := fvtt.Note{ID: "n", Text: "Spot", X: 2000, Y: 2000}

	world := func() *fvtt.World {
		vault := textJournal("vault", "Vault of Azar", "<p>Gold.</p>")
		vault.Ownership = nobody
		ambush := sceneOf("ambush", at)
		ambush.Name, ambush.Ownership = "Ambush: bandits betray party", nobody
		square := sceneOf("square", at, fvtt.Note{ID: "n2", EntryID: "pinned", X: 2500, Y: 2000})
		square.Name = "Market Square"
		nomap := sceneOf("nomap") // no pin, no picture: not a Map
		nomap.Name = "Unused Scene"
		return &fvtt.World{
			Journals: []fvtt.Journal{
				textJournal("pub", "Public Notice", "<p>Hear ye.</p>"),
				vault,
				{ID: "blank", Name: "Blank Page", Ownership: observer},
				{ID: "pinned", Name: "Pinned Place", Ownership: observer},
			},
			Actors: []fvtt.Actor{
				{ID: "friend", Name: "Friendly Smith", Type: "npc", Ownership: limited, System: bio("<p>Smith.</p>")},
				{ID: "spy", Name: "Zhentarim Spy", Type: "npc", Ownership: nobody, System: bio("<p>Spy.</p>")},
				{ID: "hero", Name: "Akra", Type: "character", System: bio("<p>Cleric.</p>"),
					Ownership: fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone, Users: map[string]int{"gm": 3, "ann": 3}}},
				{ID: "villain", Name: "Lord Azar", Type: "character", System: bio("<p>On a hero's sheet.</p>"),
					Ownership: fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone, Users: map[string]int{"gm": 3}}},
				{ID: "statblock", Name: "Gray Ooze", Type: "npc", Ownership: limited},
				{ID: "cart", Name: "Supply Cart", Type: "vehicle", Ownership: observer, System: bio("<p>Wheels.</p>")},
			},
			Scenes: []fvtt.Scene{square, ambush, nomap},
		}
	}
	shown := map[string]string{
		"pub": "Public Notice", "pinned": "Pinned Place", "friend": "Friendly Smith", "hero": "Akra", "square": "Market Square",
	}
	withheld := map[string]string{
		"vault": "Vault of Azar", "blank": "Blank Page", "spy": "Zhentarim Spy", "statblock": "Gray Ooze",
		"cart": "Supply Cart", "ambush": "Ambush: bandits betray party", "nomap": "Unused Scene",
		// A character sheet only its maker holds is no player's character.
		"villain": "Lord Azar",
	}
	checkPublic := func(t *testing.T, where, got string) {
		t.Helper()
		for key, name := range shown {
			if !strings.Contains(got, key+":"+name) {
				t.Errorf("%s: %q lacks %s:%s", where, got, key, name)
			}
		}
		for key, name := range withheld {
			if !strings.Contains(got, key+":(link)") {
				t.Errorf("%s: %q does not fall back for %s (%s)", where, got, key, name)
			}
		}
		// What the GM typed stays: a label, a name written out, a dead link.
		for _, frag := range []string{"labelled:the old vault", "legacy:Vault of Azar", "gone:(link)"} {
			if !strings.Contains(got, frag) {
				t.Errorf("%s: %q lacks %q", where, got, frag)
			}
		}
	}

	t.Run("public journal", func(t *testing.T) {
		t.Parallel()
		w := world()
		w.Journals = append(w.Journals, textJournal("town", "Town", body+secret))
		b, _ := mustConvert(t, w, foundry.Options{})
		n := findNode(t, b, "j:town")
		checkPublic(t, "body", n.Body)
		// The secret block is the GM's: it reads as the GM wrote it.
		notes, ok := aspect(n, "GM notes")
		if !ok || notes.Value != "vault:Vault of Azar ambush:Ambush: bandits betray party" {
			t.Errorf("GM notes = %+v", notes)
		}
	})
	t.Run("public actor", func(t *testing.T) {
		t.Parallel()
		w := world()
		w.Actors = append(w.Actors, fvtt.Actor{ID: "town", Name: "Town Crier", Type: "npc", Ownership: limited, System: map[string]any{
			"details": map[string]any{"publicNotes": body, "privateNotes": "<p>spy:" + link("Actor", "spy") + "</p>"},
		}})
		b, _ := mustConvert(t, w, foundry.Options{})
		n := findNode(t, b, "a:town")
		checkPublic(t, "body", n.Body)
		if notes, _ := aspect(n, "GM notes"); notes.Value != "spy:Zhentarim Spy" {
			t.Errorf("GM notes = %+v", notes)
		}
	})
	t.Run("private journal", func(t *testing.T) {
		t.Parallel()
		w := world()
		j := textJournal("town", "Town", body)
		j.Ownership = nobody
		w.Journals = append(w.Journals, j)
		b, _ := mustConvert(t, w, foundry.Options{})
		got := findNode(t, b, "j:town").Body
		for key, name := range withheld {
			if !strings.Contains(got, key+":"+name) {
				t.Errorf("a GM-private body %q lacks %s:%s", got, key, name)
			}
		}
	})
	t.Run("hidden page", func(t *testing.T) {
		t.Parallel()
		w := world()
		j := textJournal("town", "Town", "<p>Welcome.</p>")
		j.Pages = append(j.Pages, fvtt.Page{ID: "gm", Name: "GM", Type: "text", Ownership: nobody, HTML: "<p>vault:" + link("JournalEntry", "vault") + "</p>"})
		w.Journals = append(w.Journals, j)
		b, _ := mustConvert(t, w, foundry.Options{})
		n := findNode(t, b, "j:town")
		if notes, _ := aspect(n, "GM notes"); !strings.Contains(notes.Value, "vault:Vault of Azar") || strings.Contains(n.Body, "Azar") {
			t.Errorf("body %q, GM notes %+v", n.Body, notes)
		}
	})
	t.Run("open mode", func(t *testing.T) {
		t.Parallel()
		w := world()
		w.Journals = append(w.Journals, textJournal("town", "Town", body))
		b, _ := mustConvert(t, w, foundry.Options{Visibility: foundry.VisibilityOpen})
		got := findNode(t, b, "j:town").Body
		// Nothing is private; what is not imported still has no name to show.
		for _, frag := range []string{"vault:Vault of Azar", "spy:Zhentarim Spy", "ambush:Ambush: bandits betray party", "blank:(link)", "statblock:(link)", "cart:(link)", "nomap:(link)"} {
			if !strings.Contains(got, frag) {
				t.Errorf("open mode: %q lacks %q", got, frag)
			}
		}
	})
}

// TestPinPaddingMatchesFoundry pins the padding to Foundry's own arithmetic,
// `Math.ceil((padding * size) * (1 / grid)) * grid`. Written with a division
// it is one grid square short for some sizes, this one among them: 525
// instead of 600, which put the centre of the scene at 0.5357.
func TestPinPaddingMatchesFoundry(t *testing.T) {
	t.Parallel()
	s := fvtt.Scene{
		ID: "s", Name: "S", Width: 2100, Height: 2100, Padding: 0.25, GridType: 1, GridSize: 75, Ownership: observer,
		Notes: []fvtt.Note{
			{ID: "centre", Text: "Centre", X: 1650, Y: 1650},
			{ID: "corner", Text: "Corner", X: 2700, Y: 2700},
		},
	}
	b, notices := mustConvert(t, &fvtt.World{Scenes: []fvtt.Scene{s}}, foundry.Options{})
	want := []bundle.Pin{
		{NodeID: "p:s:centre", X: 0.5, Y: 0.5, ExternalSource: foundry.ExternalSource, ExternalID: "centre"},
		{NodeID: "p:s:corner", X: 1, Y: 1, ExternalSource: foundry.ExternalSource, ExternalID: "corner"},
	}
	if got := findMap(t, b, "s:s").Pins; !slices.Equal(got, want) {
		t.Errorf("pins = %+v\n  want %+v", got, want)
	}
	if len(notices) != 0 {
		t.Errorf("notices = %+v", notices)
	}
}

// TestEmptyJournalOfSkippedScene: a journal without text is imported for the
// Pin or the Map that points at it, and for nothing else.
func TestEmptyJournalOfSkippedScene(t *testing.T) {
	t.Parallel()
	blank := func(id string) fvtt.Journal { return fvtt.Journal{ID: id, Name: "Empty " + id, Ownership: observer} }
	inPadding := fvtt.Note{ID: "n", EntryID: "j1", X: 5, Y: 5}
	onMap := fvtt.Note{ID: "n", EntryID: "j1", X: 2000, Y: 2000}

	t.Run("scene skipped", func(t *testing.T) {
		t.Parallel()
		s := sceneOf("s1", inPadding)
		s.Journal = "j1"
		w := &fvtt.World{Journals: []fvtt.Journal{blank("j1"), textJournal("j2", "Other", "<p>x</p>")}, Scenes: []fvtt.Scene{s}}
		b, notices := mustConvert(t, w, foundry.Options{})
		if got := nodeRefs(b); !slices.Equal(got, []string{"j:j2"}) {
			t.Errorf("nodes = %v; the blank journal of a skipped scene was imported", got)
		}
		want := []bundle.Notice{{Code: "foundry_journals_empty", Count: 1}, {Code: "foundry_scenes_skipped", Count: 1}}
		if !slices.Equal(notices, want) {
			t.Errorf("notices = %+v, want %+v", notices, want)
		}
	})
	t.Run("scene cut by the map cap", func(t *testing.T) {
		t.Parallel()
		first := sceneOf("a", fvtt.Note{ID: "n", Text: "Spot", X: 2000, Y: 2000})
		second := sceneOf("b", onMap)
		second.Journal = "j3"
		w := &fvtt.World{Journals: []fvtt.Journal{blank("j1"), blank("j3")}, Scenes: []fvtt.Scene{first, second}}
		b, notices, err := foundry.ConvertWithLimits(w, foundry.Options{}, 2000, 1, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		checkBundle(t, b, notices)
		if got := nodeRefs(b); !slices.Equal(got, []string{"p:a:n"}) {
			t.Errorf("nodes = %v", got)
		}
		if noticeCount(notices, "foundry_journals_empty") != 2 || noticeCount(notices, "foundry_scenes_skipped") != 1 {
			t.Errorf("notices = %+v", notices)
		}
	})
	t.Run("off-map note of a kept scene", func(t *testing.T) {
		t.Parallel()
		s := sceneOf("s1", inPadding, fvtt.Note{ID: "n2", Text: "Spot", X: 2000, Y: 2000})
		w := &fvtt.World{Journals: []fvtt.Journal{blank("j1")}, Scenes: []fvtt.Scene{s}}
		b, notices := mustConvert(t, w, foundry.Options{})
		if hasNode(b, "j:j1") || noticeCount(notices, "foundry_journals_empty") != 1 {
			t.Errorf("nodes = %v, notices = %+v; a Note that is not placed needs no entry", nodeRefs(b), notices)
		}
	})
	t.Run("kept", func(t *testing.T) {
		t.Parallel()
		// Still imported: pinned, and anchored by a scene kept for its Pin.
		s := sceneOf("s1", onMap)
		s.Journal = "j3"
		w := &fvtt.World{Journals: []fvtt.Journal{blank("j1"), blank("j3")}, Scenes: []fvtt.Scene{s}}
		b, notices := mustConvert(t, w, foundry.Options{})
		if got := nodeRefs(b); !slices.Equal(got, []string{"j:j1", "j:j3"}) {
			t.Errorf("nodes = %v", got)
		}
		if findNode(t, b, "j:j3").Type != "location" || findMap(t, b, "s:s1").AnchorNodeID != "j:j3" || len(notices) != 0 {
			t.Errorf("anchor = %+v, notices = %+v", findNode(t, b, "j:j3"), notices)
		}
	})
}

// TestMarkdownPageSecrets: a Markdown-format page can hold a secret block as
// raw HTML. It is a GM note like any other, never part of the body.
func TestMarkdownPageSecrets(t *testing.T) {
	t.Parallel()
	md := "# The butler\n\nServes **tea**.\n\n" +
		"<section class=\"secret\">\nThe butler did it. @UUID[Actor.bob]{Bob} knows.\n</section>\n\n" +
		"<section class=\"secret revealed\">\nEveryone suspects him.\n</section>\n"
	for _, vis := range []foundry.Visibility{foundry.VisibilityFoundry, foundry.VisibilityOpen} {
		j := fvtt.Journal{ID: "j", Name: "Butler", Ownership: observer, Pages: []fvtt.Page{
			// Foundry keeps the rendered HTML beside the Markdown, and that
			// is what the page is read from.
			{ID: "p", Name: "Butler", Type: "text", Markdown: md, HTML: "<h1>The butler</h1><p>Serves <strong>tea</strong>.</p>" +
				`<section class="secret"><p>The butler did it. @UUID[Actor.bob]{Bob} knows.</p></section>` +
				`<section class="secret revealed"><p>Everyone suspects him.</p></section>`},
		}}
		b, _ := mustConvert(t, &fvtt.World{Journals: []fvtt.Journal{j}}, foundry.Options{Visibility: vis})
		n := findNode(t, b, "j:j")
		if n.GMPrivate {
			t.Fatalf("%s: the entry is private; the test would prove nothing", vis)
		}
		if strings.Contains(n.Body, "did it") || strings.Contains(n.Body, "Bob") || strings.Contains(n.Body, "section") {
			t.Errorf("%s: secret in the body: %q", vis, n.Body)
		}
		if !strings.Contains(n.Body, "Serves **tea**.") || !strings.Contains(n.Body, "Everyone suspects him.") || strings.Contains(n.Body, "stale") {
			t.Errorf("%s: body = %q", vis, n.Body)
		}
		notes, ok := aspect(n, "GM notes")
		if !ok || !notes.GMPrivate || notes.Value != "The butler did it. Bob knows." || len(n.Aspects) != 1 {
			t.Errorf("%s: aspects = %+v", vis, n.Aspects)
		}
	}
}

// TestMarkdownPageWithStoredHTML: a Markdown page that also carries HTML is
// read from the HTML alone. That HTML is what Foundry showed: what players
// saw of the page, and where its secret blocks end, was decided by Foundry's
// Markdown converter, which this package does not run.
//
// The Markdown was the source once, and was held against the HTML as a bag of
// words to catch a secret it let out; the first three cases are secrets made
// of words that are public elsewhere on the page, which passed.
func TestMarkdownPageWithStoredHTML(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		markdown, html string
		// body is text of the page the body must show, secret text it must
		// not and the GM notes must.
		body, secret string
	}{
		"a secret of words that are public elsewhere": {
			"Intro. The killer is the baron.",
			`<p>Intro.</p><section class="secret"><p>The killer is the baron.</p></section><p>The baron hired a killer; this is the end.</p>`,
			"The baron hired a killer", "The killer is the baron.",
		},
		"a name that is public in a roster": {
			"Roster: Ann, Bob, Cid.\n\nTraitor: Bob",
			`<p>Roster: Ann, Bob, Cid. Bob is late. Traitor: unknown.</p><section class="secret"><p>Traitor: Bob</p></section>`,
			"Roster: Ann, Bob, Cid.", "Traitor: Bob",
		},
		"a number split by punctuation": {
			"Rooms 47 and 11.\n\nVault code 47.11",
			`<p>Rooms 47 and 11. Vault code unknown; 11 or 47 guards.</p><section class="secret"><p>Vault code 47.11</p></section>`,
			"Rooms 47 and 11.", "Vault code 47.11",
		},
		"a secret only a table row ends": {
			"Intro.\n\nZZ vault 4711\n\nOutro.",
			`<p>Intro.</p><section class="secret"><p>GM</p><table><tr><td>a</td><td>ZZ vault 4711</td></tr></table></section><p>Outro.</p>`,
			"Outro.", "ZZ vault 4711",
		},
		"more often in the Markdown": {"Intro. Outro. Intro.", `<p>Intro. Outro.</p><section class="secret">Intro. GM</section>`, "Intro. Outro.", "Intro. GM"},
		// Stale or foreign HTML: it is what players were shown.
		"a Markdown secret and unrelated HTML": {"Intro.\n\n<section class=\"secret\">GM</section>", "<p>Something else.</p>", "Something else.", ""},
		"the Markdown is the stricter":         {"Intro.\n\n<section class=\"secret\">Outro.</section>", "<p>Intro.</p><p>Outro.</p>", "Outro.", ""},
		"no secret either way":                 {"Intro *here*.", "<p>shown</p>", "shown", ""},
		// Without HTML the Markdown is all there is.
		"no HTML": {"Intro.\n\n<section class=\"secret\">GM here</section>", "  ", "Intro.", "GM here"},
	} {
		for _, vis := range []foundry.Visibility{foundry.VisibilityFoundry, foundry.VisibilityOpen} {
			j := fvtt.Journal{ID: "j", Name: "J", Ownership: observer, Pages: []fvtt.Page{
				{ID: "p", Name: "P", Type: "text", Markdown: tc.markdown, HTML: tc.html},
				{ID: "q", Name: "Q", Type: "text", HTML: "<p>Second page.</p>"},
			}}
			s := sceneOf("s", fvtt.Note{ID: "n", EntryID: "j", PageID: "p", Text: "The vault", X: 2000, Y: 2000},
				fvtt.Note{ID: "m", EntryID: "j", PageID: "q", Text: "Elsewhere", X: 2100, Y: 2100})
			b, notices, work, err := foundry.ConvertBudgeted(&fvtt.World{Journals: []fvtt.Journal{j}, Scenes: []fvtt.Scene{s}},
				foundry.Options{Visibility: vis}, foundry.MaxTextBytes, foundry.MaxWork)
			if err != nil {
				t.Fatalf("%s (%s): %v", name, vis, err)
			}
			n := findNode(t, b, "j:j")
			if n.GMPrivate || !strings.Contains(n.Body, "Second page.") {
				t.Fatalf("%s (%s): private = %v, body = %q", name, vis, n.GMPrivate, n.Body)
			}
			if !strings.Contains(n.Body, tc.body) {
				t.Errorf("%s (%s): the body lacks %q: %q", name, vis, tc.body, n.Body)
			}
			var notes []string
			for _, a := range n.Aspects {
				if !a.GMPrivate {
					t.Errorf("%s (%s): aspect %q is not private", name, vis, a.Key)
				}
				notes = append(notes, a.Value)
			}
			if tc.secret != "" {
				if strings.Contains(n.Body, tc.secret) {
					t.Errorf("%s (%s): secret in the body: %q", name, vis, n.Body)
				}
				if !strings.Contains(strings.Join(notes, "\n"), tc.secret) {
					t.Errorf("%s (%s): the secret is not in the GM notes: %q", name, vis, notes)
				}
			} else if len(notes) != 0 {
				t.Errorf("%s (%s): GM notes %q", name, vis, notes)
			}
			if strings.Contains(n.Body, "ZZ") || strings.Contains(n.Body, "GM") {
				t.Errorf("%s (%s): secret in the body: %q", name, vis, n.Body)
			}
			// The page is players' to read, and so is a Note that links it.
			for _, pin := range findMap(t, b, "s:s").Pins {
				if pin.GMPrivate {
					t.Errorf("%s (%s): pin %q is gm_private", name, vis, pin.LabelOverride)
				}
			}
			// One reading of each page, not two.
			if work.Conversions != 2 {
				t.Errorf("%s (%s): %d conversions for two pages", name, vis, work.Conversions)
			}
			checkBundle(t, b, notices)
		}
	}
}

// TestPinToPrivateEntryIsPrivate: a Pin that points at a GM-private entry is
// GM-private itself, whatever its Map is. Its label is the GM's wording for
// something players do not know exists, and without the flag only one query's
// look at the entry kept it from them.
func TestPinToPrivateEntryIsPrivate(t *testing.T) {
	t.Parallel()
	world := func() *fvtt.World {
		hidden := textJournal("hidden", "The Vault", "<p>Gold.</p>")
		hidden.Ownership = nobody
		empty := fvtt.Journal{ID: "empty", Name: "Unwritten", Ownership: nobody}
		open := sceneOf("open",
			fvtt.Note{ID: "a", EntryID: "hidden", Text: "Vault door", X: 2000, Y: 2000},
			fvtt.Note{ID: "b", EntryID: "empty", Text: "Unwritten spot", X: 2100, Y: 2000},
			fvtt.Note{ID: "c", EntryID: "pub", Text: "Notice board", X: 2200, Y: 2000},
			fvtt.Note{ID: "d", Text: "A fountain", X: 2300, Y: 2000})
		closed := sceneOf("closed",
			fvtt.Note{ID: "a", EntryID: "pub", Text: "Notice board", X: 2000, Y: 2000},
			fvtt.Note{ID: "d", Text: "A trap", X: 2300, Y: 2000})
		closed.Ownership = nobody
		return &fvtt.World{
			Journals: []fvtt.Journal{textJournal("pub", "Public Notice", "<p>Hear ye.</p>"), hidden, empty},
			Scenes:   []fvtt.Scene{open, closed},
		}
	}
	for vis, private := range map[foundry.Visibility]map[string]bool{
		foundry.VisibilityFoundry: {"open/Vault door": true, "open/Unwritten spot": true, "closed/A trap": true},
		// Nothing is private in open mode, so no Pin has a private entry.
		foundry.VisibilityOpen: {},
	} {
		b, notices := mustConvert(t, world(), foundry.Options{Visibility: vis})
		seen := 0
		for _, m := range b.Campaign.Maps {
			for _, pin := range m.Pins {
				seen++
				n := findNode(t, b, pin.NodeID)
				label := pin.LabelOverride
				if label == "" {
					label = n.Name
				}
				key := strings.TrimPrefix(m.ID, "s:") + "/" + label
				if pin.GMPrivate != private[key] {
					t.Errorf("%s: pin %s: gm_private = %v, want %v", vis, key, pin.GMPrivate, private[key])
				}
				if n.GMPrivate && !pin.GMPrivate {
					t.Errorf("%s: pin %s points at a private entry and is not private", vis, key)
				}
			}
		}
		if seen != 6 {
			t.Errorf("%s: %d pins, want 6", vis, seen)
		}
		checkBundle(t, b, notices)
	}
}

// TestPrivacyBoundaries pins the ownership thresholds a mutation could move
// without any other test noticing.
func TestPrivacyBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("levels of a private scene are private", func(t *testing.T) {
		t.Parallel()
		for own, want := range map[int]bool{fvtt.OwnershipNone: true, fvtt.OwnershipLimited: true, fvtt.OwnershipObserver: false} {
			s := levelScene("keep", "maps/ground.webp", "maps/upper.webp", "maps/roof.webp")
			s["ownership"] = obj{"default": own}
			files := append(docFiles(t, s),
				file{"maps/ground.webp", webpBytes}, file{"maps/upper.webp", webpBytes}, file{"maps/roof.webp", webpBytes})
			b, _ := mustConvert(t, readWorld(t, files...), foundry.Options{})
			if len(b.Campaign.Maps) != 3 {
				t.Fatalf("ownership %d: %d maps, want the scene and two levels", own, len(b.Campaign.Maps))
			}
			for _, m := range b.Campaign.Maps {
				if m.GMPrivate != want {
					t.Errorf("ownership %d: map %q private = %v, want %v", own, m.ID, m.GMPrivate, want)
				}
			}
			// In open mode nothing is private, levels included.
			b, _ = mustConvert(t, readWorld(t, files...), foundry.Options{Visibility: foundry.VisibilityOpen})
			for _, m := range b.Campaign.Maps {
				if m.GMPrivate {
					t.Errorf("open mode: map %q is private", m.ID)
				}
			}
		}
	})

	t.Run("a scene players see only limited is private", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			own  fvtt.Ownership
			want bool
		}{
			{fvtt.Ownership{}, true}, {nobody, true}, {limited, true}, {observer, false},
			{fvtt.Ownership{Known: true, Default: fvtt.OwnershipOwner}, false},
		} {
			// A Pin keeps the scene, and its free-text entry follows the Map.
			s := sceneOf("s", fvtt.Note{ID: "n", Text: "Hideout", X: 2000, Y: 2000})
			s.Ownership = tc.own
			b, _ := mustConvert(t, &fvtt.World{Scenes: []fvtt.Scene{s}}, foundry.Options{})
			if m := findMap(t, b, "s:s"); m.GMPrivate != tc.want || findNode(t, b, "p:s:n").GMPrivate != tc.want {
				t.Errorf("%+v: map private = %v, entry private = %v, want %v", tc.own, m.GMPrivate, findNode(t, b, "p:s:n").GMPrivate, tc.want)
			}
		}
	})

	t.Run("a page players see only limited is a GM note", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			own    fvtt.Ownership
			hidden bool
		}{
			{nobody, true}, {limited, true}, {observer, false},
			{fvtt.Ownership{Known: true, Default: fvtt.OwnershipInherit}, false}, {fvtt.Ownership{}, false},
		} {
			j := textJournal("j", "J", "<p>Common knowledge.</p>")
			j.Pages = append(j.Pages, fvtt.Page{ID: "p2", Name: "Behind the scenes", Type: "text", HTML: "<p>The mayor is a coward.</p>", Ownership: tc.own})
			b, _ := mustConvert(t, &fvtt.World{Journals: []fvtt.Journal{j}}, foundry.Options{})
			n := findNode(t, b, "j:j")
			notes, _ := aspect(n, "GM notes")
			inBody, inNotes := strings.Contains(n.Body, "coward"), strings.Contains(notes.Value, "coward")
			if n.GMPrivate || inBody == tc.hidden || inNotes != tc.hidden || !strings.Contains(n.Body, "Common knowledge.") {
				t.Errorf("%+v: body %q, GM notes %q", tc.own, n.Body, notes.Value)
			}
		}
	})
}

// TestSceneWithoutPictureOrPin: a scene that is no Map is counted as skipped,
// once, whatever its picture turned out to be.
func TestSceneWithoutPictureOrPin(t *testing.T) {
	t.Parallel()
	w := readWorld(t, append(docFiles(t,
		journal(idMill, "Mill", fvtt.OwnershipObserver, page("p", "Mill", "<p>x</p>")),
		scene("video", "Video", "maps/v.png", fvtt.OwnershipObserver),
		scene("gone", "Gone", "maps/gone.png", fvtt.OwnershipObserver),
		scene("none", "None", "", fvtt.OwnershipObserver),
	), file{"maps/v.png", webmBytes})...)
	b, notices := mustConvert(t, w, foundry.Options{})
	// A scene that is no Map says so once, and not again as a missing or an
	// unsupported image.
	if len(b.Campaign.Maps) != 0 || !slices.Equal(notices, []bundle.Notice{{Code: "foundry_scenes_skipped", Count: 3}}) {
		t.Errorf("maps = %d, notices = %+v", len(b.Campaign.Maps), notices)
	}
	if !bytes.Contains(checkBundle(t, b, notices), []byte(`"j:`+idMill+`"`)) {
		t.Error("the journal is gone")
	}
}

// TestLongTexts: a text too long to convert whole. Before, a 15 MiB page of
// dense markup cost two gigabytes of parse tree.
func TestLongTexts(t *testing.T) {
	blob := strings.Repeat("iVBORw0KGgoAAAANSUhEUgAA", (2<<20)/24)
	para := "<p>The quick brown fox jumps over the lazy dog.</p>"
	long := strings.Repeat(para, (3<<20)/len(para))

	t.Run("a pasted picture costs no text", func(t *testing.T) {
		t.Parallel()
		j := textJournal("j", "J", `<p><img src="data:image/png;base64,`+blob+`" alt="Map"></p><p>The text after it.</p>`)
		b, notices := mustConvert(t, &fvtt.World{Journals: []fvtt.Journal{j}}, foundry.Options{})
		if n := findNode(t, b, "j:j"); n.Body != "Map\n\nThe text after it." || len(notices) != 0 {
			t.Errorf("body = %q, notices = %+v", n.Body, notices)
		}
	})
	t.Run("a long text is cut and says so", func(t *testing.T) {
		t.Parallel()
		// 3 MiB of secret text behind a short public page: under the body
		// cap, so only the source limit can be what cuts it.
		j := textJournal("j", "J", `<p>Public.</p><section class="secret">`+long+`</section><p>Never reached.</p>`)
		a := fvtt.Actor{ID: "a", Name: "A", Type: "npc", Ownership: limited, System: map[string]any{"bio": "<p>Short.</p>"}}
		b, notices := mustConvert(t, &fvtt.World{Journals: []fvtt.Journal{j}, Actors: []fvtt.Actor{a}}, foundry.Options{})
		n := findNode(t, b, "j:j")
		if n.Body != "Public." {
			t.Errorf("body = %q; what follows a cut inside a secret block must not come out as public text", n.Body)
		}
		if len(n.Aspects) == 0 || !n.Aspects[0].GMPrivate || !strings.HasPrefix(n.Aspects[0].Value, "The quick brown fox") {
			t.Errorf("aspects = %d", len(n.Aspects))
		}
		// One document was cut, the actor was not.
		if got := noticeCount(notices, "foundry_text_truncated"); got != 1 {
			t.Errorf("text truncated = %d, want 1", got)
		}
	})
	t.Run("a markdown page likewise", func(t *testing.T) {
		t.Parallel()
		j := fvtt.Journal{ID: "j", Name: "J", Ownership: observer, Pages: []fvtt.Page{{
			ID: "p", Name: "P", Type: "text",
			Markdown: "Public.\n\n<section class=\"secret\">\n" + strings.Repeat("The quick brown fox.\n\n", (3<<20)/22) + "</section>\n\nNever reached.",
		}}}
		b, notices := mustConvert(t, &fvtt.World{Journals: []fvtt.Journal{j}}, foundry.Options{})
		if n := findNode(t, b, "j:j"); n.Body != "Public." || noticeCount(notices, "foundry_text_truncated") != 1 {
			t.Errorf("body = %q, notices = %+v", n.Body, notices)
		}
	})
}

// TestDenseMarkupIsBounded: the memory a page costs to convert does not grow
// with the page.
//
// Not parallel: it reads the process's allocation counter.
func TestDenseMarkupIsBounded(t *testing.T) {
	j := textJournal("j", "J", strings.Repeat("a<br>", (12<<20)/5))
	w := &fvtt.World{Journals: []fvtt.Journal{j}}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	b, notices, err := foundry.Convert(w, foundry.Options{})
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	// Half a megabyte of this markup allocates some 100 MiB on its way
	// through the converter; all twelve would be 2.5 GiB.
	if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 400 {
		t.Errorf("allocated %d MiB converting a 12 MiB page", got)
	}
	if n := findNode(t, b, "j:j"); !strings.HasPrefix(n.Body, "a\na\na") || noticeCount(notices, "foundry_text_truncated") != 1 {
		t.Errorf("body starts %.20q, notices = %+v", n.Body, notices)
	}
}

// TestLegacyDBUnverifiedNotice: NeDB collection files read without a
// world.json manifest emit foundry_legacy_db_unverified; with a core 10
// manifest they do not; with a core 11 manifest they stay refused.
func TestLegacyDBUnverifiedNotice(t *testing.T) {
	t.Parallel()
	marshal := func(v any) []byte {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	jLine := append(marshal(journal(idMill, "Mill", fvtt.OwnershipObserver, page("p", "Mill", "<p>x</p>"))), '\n')
	sLine := append(marshal(scene("s1", "Room", "", fvtt.OwnershipObserver)), '\n')

	t.Run("loose without manifest", func(t *testing.T) {
		t.Parallel()
		w, err := fvtt.Read([]fvtt.File{{Name: "journal.db", Data: jLine}})
		if err != nil {
			t.Fatal(err)
		}
		_, notices := mustConvert(t, w, foundry.Options{})
		if got := noticeCount(notices, "foundry_legacy_db_unverified"); got != 1 {
			t.Errorf("notices = %+v, want foundry_legacy_db_unverified=1", notices)
		}
	})

	t.Run("zipped without manifest counts both files", func(t *testing.T) {
		t.Parallel()
		w := readWorld(t, file{"w/data/journal.db", jLine}, file{"w/data/scenes.db", sLine})
		_, notices := mustConvert(t, w, foundry.Options{})
		if got := noticeCount(notices, "foundry_legacy_db_unverified"); got != 2 {
			t.Errorf("notices = %+v, want foundry_legacy_db_unverified=2", notices)
		}
	})

	t.Run("zipped with core 10 manifest", func(t *testing.T) {
		t.Parallel()
		manifest := marshal(map[string]any{"title": "Old", "coreVersion": "10.312"})
		w := readWorld(t, file{"w/data/journal.db", jLine}, file{"w/world.json", manifest})
		_, notices := mustConvert(t, w, foundry.Options{})
		if got := noticeCount(notices, "foundry_legacy_db_unverified"); got != 0 {
			t.Errorf("notices = %+v, want foundry_legacy_db_unverified=0", notices)
		}
	})
}

// TestAllowanceExhaustedSceneNotices: Scenes skipped because the asset scan
// allowance or a zip's compressed-byte read allowance ran out report
// foundry_images_over_budget in addition to foundry_scenes_skipped, and the
// count stays exact when both causes occur alongside a genuinely missing map.
func TestAllowanceExhaustedSceneNotices(t *testing.T) {
	t.Parallel()
	marshal := func(v any) []byte {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	// Build a zip whose central directory fits under the 2 MiB directory limit
	// and whose entries exhaust the 256 MiB scan allowance after ~165 distinct
	// non-exact lookups of "map.png".
	var scanFiles []file
	const bucket = 3000
	pad := strings.Repeat("d", 520)
	for i := range bucket {
		scanFiles = append(scanFiles, file{fmt.Sprintf("dir/%04d/%s/map.png", i, pad), pngBytes})
	}
	var docs []any
	// 180 scenes with distinct non-exact paths ending in /map.png. Each scans
	// all 3,000 entries (~1.6 MiB each -> ~288 MiB total > 256 MiB cap).
	const scanScenes = 180
	for i := range scanScenes {
		docs = append(docs, scene(fmt.Sprintf("scan%03d", i), fmt.Sprintf("Scan %d", i), fmt.Sprintf("miss%03d/map.png", i), fvtt.OwnershipObserver))
	}
	// One genuinely missing scene (no entry named nope.png exists).
	docs = append(docs, scene("missing", "Missing", "nope.png", fvtt.OwnershipObserver))
	scanFiles = append(scanFiles, file{"w/scenes.json", marshal(docs)})
	scanZip := zipOf(t, scanFiles...)

	// Second zip: two tiny PNGs wrapped in empty stored deflate blocks so
	// alternating lookups exhaust the zip read allowance (4x size + 1 MiB).
	emptyPad := func(n int, content []byte) []byte {
		const empty = "\x00\x00\x00\xff\xff"
		var b bytes.Buffer
		b.WriteString(strings.Repeat(empty, n/len(empty)))
		b.WriteByte(1)
		b.WriteByte(byte(len(content)))
		b.WriteByte(byte(len(content) >> 8))
		b.WriteByte(byte(^len(content)))
		b.WriteByte(byte(^len(content) >> 8))
		b.Write(content)
		return b.Bytes()
	}
	var rawBuf bytes.Buffer
	zw := zip.NewWriter(&rawBuf)
	addRaw := func(name string, stream, content []byte) {
		w, err := zw.CreateRaw(&zip.FileHeader{
			Name: name, Method: zip.Deflate, CRC32: crc32.ChecksumIEEE(content),
			CompressedSize64: uint64(len(stream)), UncompressedSize64: uint64(len(content)),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(stream); err != nil {
			t.Fatal(err)
		}
	}
	var zipDocs []any
	const zipScenes = 20
	for i := range zipScenes {
		// Distinct query strings bypass c.images cache while hitting the exact
		// same two compressed assets, exhausting the zip's read meter.
		src := fmt.Sprintf("z/%c.png?v=%d", 'a'+i%2, i)
		zipDocs = append(zipDocs, scene(fmt.Sprintf("zip%02d", i), fmt.Sprintf("Zip %d", i), src, fvtt.OwnershipObserver))
	}
	zipJSON := marshal(zipDocs)
	addRaw("z/scenes.json", emptyPad(0, zipJSON), zipJSON)
	addRaw("z/a.png", emptyPad(1<<20, pngBytes), pngBytes)
	addRaw("z/b.png", emptyPad(1<<20, pngBytes), pngBytes)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	w, err := fvtt.Read([]fvtt.File{
		{Name: "scan.zip", Data: scanZip},
		{Name: "meter.zip", Data: rawBuf.Bytes()},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, notices := mustConvert(t, w, foundry.Options{})
	over := noticeCount(notices, "foundry_images_over_budget")
	skipped := noticeCount(notices, "foundry_scenes_skipped")
	zipSkipped := zipScenes - len(b.Campaign.Maps)
	if zipSkipped == 0 {
		t.Fatalf("expected zip read allowance exhaustion to skip some scenes (maps=%d, notices=%+v)", len(b.Campaign.Maps), notices)
	}
	wantSkipped := scanScenes + 1 + zipSkipped
	if skipped != wantSkipped {
		t.Errorf("scenes_skipped = %d, want %d (maps=%d, notices=%+v)", skipped, wantSkipped, len(b.Campaign.Maps), notices)
	}
	// Every skipped zip scene hit zip-read exhaustion; at least one scan scene
	// hit scan exhaustion; the one genuinely missing scene must NOT count.
	if over <= zipSkipped {
		t.Errorf("images_over_budget = %d, want > %d (zipSkipped=%d, skipped=%d, notices=%+v)", over, zipSkipped, zipSkipped, skipped, notices)
	}
	if over > skipped-1 {
		t.Errorf("images_over_budget (%d) > scenes_skipped - 1 (%d): missing scene was miscounted", over, skipped-1)
	}
}

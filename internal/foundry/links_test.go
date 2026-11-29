package foundry_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

// linkedWorld is hubs journals of pages pages, every page linking each of
// spokes one-page journals — by id, and once more by name — and stray links
// to ids no document has.
func linkedWorld(hubs, pages, spokes, stray int) *fvtt.World {
	var sb strings.Builder
	for i := range spokes {
		fmt.Fprintf(&sb, "@UUID[JournalEntry.s%d] @JournalEntry[Spoke %d] ", i, i)
	}
	for i := range stray {
		fmt.Fprintf(&sb, "@UUID[JournalEntry.x%d] @UUID[.%x] @UUID[Item.s%d] @UUID[Compendium.a.b.JournalEntry.s%d] ", i, i, i, i)
	}
	html := "<p>" + sb.String() + "</p>"
	w := &fvtt.World{}
	for i := range spokes {
		w.Journals = append(w.Journals, textJournal(fmt.Sprintf("s%d", i), fmt.Sprintf("Spoke %d", i), "<p>x</p>"))
	}
	for h := range hubs {
		j := fvtt.Journal{ID: fmt.Sprintf("hub%d", h), Name: fmt.Sprintf("Hub %d", h), Ownership: observer}
		for p := range pages {
			j.Pages = append(j.Pages, fvtt.Page{ID: fmt.Sprintf("p%d", p), Name: "P", Type: "text", HTML: html})
		}
		w.Journals = append(w.Journals, j)
	}
	return w
}

func edgesTo(b *bundle.Bundle, ref string) int {
	n := 0
	for _, e := range b.Campaign.Edges {
		if e.To == ref {
			n++
		}
	}
	return n
}

// TestLinksKeptOncePerEntry: what an entry keeps of its links is one number
// for each document it links, however many pages repeat the link and however
// many links point at nothing. Every page's links used to be appended whole:
// two journals of 270 pages came to 2.2 million links and 438 MiB.
func TestLinksKeptOncePerEntry(t *testing.T) {
	t.Parallel()
	const hubs, pages, spokes = 2, 40, 50
	b, notices, work, err := foundry.ConvertLinked(linkedWorld(hubs, pages, spokes, 500), foundry.Options{},
		foundry.MaxEntryLinks, foundry.MaxEdges)
	if err != nil {
		t.Fatal(err)
	}
	// A spoke by id and by name are two targets until the entries are known.
	if want := hubs * spokes * 2; work.Links != want {
		t.Errorf("the drafts kept %d links, want %d: one per target and entry", work.Links, want)
	}
	if got, want := len(b.Campaign.Edges), hubs*spokes; got != want {
		t.Errorf("%d edges, want %d", got, want)
	}
	if n := noticeCount(notices, "foundry_links_dropped"); n != 0 {
		t.Errorf("%d links reported dropped", n)
	}
	checkBundle(t, b, notices)
}

// TestLinkCaps: an entry keeps the first links up to its cap and an import the
// first Edges up to its own; what is left out is counted, never a refusal.
func TestLinkCaps(t *testing.T) {
	t.Parallel()
	t.Run("per entry", func(t *testing.T) {
		t.Parallel()
		// By id and by name: 60 targets a hub, of which it keeps 25.
		b, notices, work, err := foundry.ConvertLinked(linkedWorld(2, 3, 30, 0), foundry.Options{}, 25, foundry.MaxEdges)
		if err != nil {
			t.Fatal(err)
		}
		if work.Links != 2*25 {
			t.Errorf("the drafts kept %d links under a cap of 25 an entry", work.Links)
		}
		// 25 targets are thirteen spokes: twelve by id and name, one by id.
		for _, hub := range []string{"j:hub0", "j:hub1"} {
			if n := edgesTo(b, hub); n != 13 {
				t.Errorf("%s has %d edges, want 13", hub, n)
			}
		}
		if n := noticeCount(notices, "foundry_links_dropped"); n != 2*35 {
			t.Errorf("%d links reported dropped, want 70", n)
		}
		checkBundle(t, b, notices)
	})
	t.Run("per import", func(t *testing.T) {
		t.Parallel()
		b, notices, _, err := foundry.ConvertLinked(linkedWorld(3, 2, 30, 0), foundry.Options{}, foundry.MaxEntryLinks, 40)
		if err != nil {
			t.Fatal(err)
		}
		if len(b.Campaign.Edges) != 40 || edgesTo(b, "j:hub0") != 30 || edgesTo(b, "j:hub1") != 10 {
			t.Errorf("%d edges (%d, %d, %d to the hubs), want the first 40 in the order of the entries",
				len(b.Campaign.Edges), edgesTo(b, "j:hub0"), edgesTo(b, "j:hub1"), edgesTo(b, "j:hub2"))
		}
		if n := noticeCount(notices, "foundry_links_dropped"); n != 50 {
			t.Errorf("%d links reported dropped, want 50", n)
		}
		checkBundle(t, b, notices)
	})
	t.Run("defaults", func(t *testing.T) {
		t.Parallel()
		if foundry.MaxEntryLinks != 1000 || foundry.MaxEdges != 20_000 {
			t.Errorf("caps are %d links an entry and %d edges", foundry.MaxEntryLinks, foundry.MaxEdges)
		}
	})
}

// TestActorLinksKeptOnce: an actor's links are kept the same way.
func TestActorLinksKeptOnce(t *testing.T) {
	t.Parallel()
	var sb strings.Builder
	w := &fvtt.World{}
	for i := range 20 {
		fmt.Fprintf(&sb, "@UUID[Actor.b%d] @UUID[Actor.nobody%d] ", i, i)
		w.Actors = append(w.Actors, fvtt.Actor{ID: fmt.Sprintf("b%d", i), Name: "B", Type: "npc", Ownership: observer, System: map[string]any{"bio": "<p>x</p>"}})
	}
	links := strings.Repeat(sb.String(), 30)
	w.Actors = append(w.Actors, fvtt.Actor{ID: "hub", Name: "Hub", Type: "npc", Ownership: nobody, System: map[string]any{
		"details": map[string]any{"biography": map[string]any{"value": "<p>" + links + "</p>"}, "privateNotes": "<p>" + links + "</p>"},
	}})
	b, _, work, err := foundry.ConvertLinked(w, foundry.Options{}, foundry.MaxEntryLinks, foundry.MaxEdges)
	if err != nil {
		t.Fatal(err)
	}
	if work.Links != 20 || edgesTo(b, "a:hub") != 20 {
		t.Errorf("kept %d links, %d edges; want 20 of each", work.Links, edgesTo(b, "a:hub"))
	}
}

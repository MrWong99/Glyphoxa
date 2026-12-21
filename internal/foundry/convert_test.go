package foundry_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

func mustConvert(t testing.TB, w *fvtt.World, opts foundry.Options) (*bundle.Bundle, []bundle.Notice) {
	t.Helper()
	b, notices, err := foundry.Convert(w, opts)
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	checkBundle(t, b, notices)
	return b, notices
}

func uploadCode(err error) string {
	var up *bundle.UploadError
	if errors.As(err, &up) {
		return up.Code
	}
	return ""
}

func aspect(n bundle.Node, key string) (bundle.Aspect, bool) {
	for _, a := range n.Aspects {
		if a.Key == key {
			return a, true
		}
	}
	return bundle.Aspect{}, false
}

// TestConvertRichWorld is the acceptance test: one world that exercises every
// mapping rule, converted, checked against every importer rejection and
// compared rule by rule.
func TestConvertRichWorld(t *testing.T) {
	t.Parallel()
	b, notices := mustConvert(t, richWorld(t), foundry.Options{FallbackName: "upload"})
	camp := b.Campaign

	if camp.Name != "Lost Mine" || camp.System != "dnd5e" || camp.Language != "en" {
		t.Errorf("campaign = %q / %q / %q", camp.Name, camp.System, camp.Language)
	}
	if camp.Agents != nil || camp.Characters != nil {
		t.Errorf("agents = %v, characters = %v; want none", camp.Agents, camp.Characters)
	}

	wantRefs := []string{
		"j:" + idMill, "j:" + idPhandalin, "j:" + idSildar, "j:" + idHarbour, // journals by name
		"a:" + idAkra, "a:" + idBarkeep, "a:" + idGundren, // actors by name
		"p:" + idTown + ":nDocks0000000001",
	}
	if got := nodeRefs(b); !slices.Equal(got, wantRefs) {
		t.Errorf("nodes = %v\n     want %v", got, wantRefs)
	}

	t.Run("journal", func(t *testing.T) {
		n := findNode(t, b, "j:"+idPhandalin)
		if n.Type != "location" || n.GMPrivate {
			t.Errorf("type = %q private = %v; want a public location", n.Type, n.GMPrivate)
		}
		if want := []string{"Sword Coast", "Towns & Villages"}; !slices.Equal(n.Tags, want) {
			t.Errorf("tags = %q, want %q", n.Tags, want)
		}
		// One page is public, so there is no page heading. Sildar's entry is
		// GM-private, so the unlabelled link does not give its name away (the
		// labelled one says what the GM wrote); the legacy link shows the name
		// it was written with.
		want := "## The town\n\nA **frontier** town. See Sildar, (link) and Gundren Rockseeker."
		if n.Body != want {
			t.Errorf("body = %q\n  want %q", n.Body, want)
		}
		if strings.Contains(n.Body, "cellar") || strings.Contains(n.Body, "coward") {
			t.Errorf("GM-only text leaked into the body: %q", n.Body)
		}
		if len(n.Aspects) != 2 {
			t.Fatalf("aspects = %+v, want the secret block and the hidden page", n.Aspects)
		}
		if a := n.Aspects[0]; a.Key != "GM notes" || !a.GMPrivate || a.Value != "A hidden cellar under the inn, known to Akra." {
			t.Errorf("first aspect = %+v", a)
		}
		if a := n.Aspects[1]; a.Key != "GM notes 2" || !a.GMPrivate || a.Value != "## Behind the scenes\n\nThe townmaster is a coward." {
			t.Errorf("second aspect = %+v", a)
		}
	})

	t.Run("private journal", func(t *testing.T) {
		n := findNode(t, b, "j:"+idSildar)
		if n.Type != "npc" || !n.GMPrivate {
			t.Errorf("type = %q private = %v; want a private npc (folder NSCs, ownership none)", n.Type, n.GMPrivate)
		}
	})

	t.Run("textless journals", func(t *testing.T) {
		if hasNode(b, "j:"+idEmpty) {
			t.Error("a journal with no text and no pin was imported")
		}
		if n := findNode(t, b, "j:"+idMill); n.Body != "" || n.Type != "note" {
			t.Errorf("pinned empty journal = %+v", n)
		}
		// The scene's own journal is the place the scene shows.
		if n := findNode(t, b, "j:"+idHarbour); n.Type != "location" || n.Body != "Ships from Phandalin Town dock here." {
			t.Errorf("scene journal = %+v", n)
		}
	})

	t.Run("actors", func(t *testing.T) {
		g := findNode(t, b, "a:"+idGundren)
		if g.Type != "npc" || g.GMPrivate || g.Body != "A dwarf prospector headed for Phandalin." {
			t.Errorf("gundren = %+v", g)
		}
		wantAspects := []bundle.Aspect{
			{Key: "Alignment", Value: "Neutral Good"},
			{Key: "Creature type", Value: "humanoid"},
			{Key: "GM notes", Value: "He found Wave Echo Cave.", GMPrivate: true},
		}
		if !slices.Equal(g.Aspects, wantAspects) {
			t.Errorf("gundren aspects = %+v", g.Aspects)
		}
		if a := findNode(t, b, "a:"+idAkra); a.Type != "character" || a.GMPrivate || a.Body != "A dragonborn cleric." {
			t.Errorf("akra = %+v", a)
		}
		k := findNode(t, b, "a:"+idBarkeep)
		if !k.GMPrivate || k.Body != "Pours a fair pint." {
			t.Errorf("barkeep = %+v", k)
		}
		if a, ok := aspect(k, "Summary"); !ok || a.GMPrivate || a.Value != "Innkeeper of the Stonehill" {
			t.Errorf("barkeep summary = %+v", a)
		}
		if a, ok := aspect(k, "GM notes"); !ok || !a.GMPrivate || a.Value != "Spies for the Redbrands." {
			t.Errorf("barkeep GM notes = %+v", a)
		}
		if hasNode(b, "a:"+idWagon) || hasNode(b, "a:"+idOoze) {
			t.Error("a vehicle or an actor without biography was imported")
		}
	})

	t.Run("edges", func(t *testing.T) {
		want := []bundle.Edge{
			// Phandalin's text: Sildar (twice, once), Gundren by name. Akra is
			// named only in the secret block, and Phandalin is public: no edge.
			{From: "j:" + idSildar, To: "j:" + idPhandalin, Type: "mentioned_in"},
			{From: "a:" + idGundren, To: "j:" + idPhandalin, Type: "mentioned_in"},
			// Sildar's text names Phandalin, legacy by name.
			{From: "j:" + idPhandalin, To: "j:" + idSildar, Type: "mentioned_in"},
			// Gundren's public biography.
			{From: "j:" + idPhandalin, To: "a:" + idGundren, Type: "mentioned_in"},
		}
		if !slices.Equal(camp.Edges, want) {
			t.Errorf("edges = %+v\n   want %+v", camp.Edges, want)
		}
	})

	t.Run("maps", func(t *testing.T) {
		var refs []string
		for _, m := range camp.Maps {
			refs = append(refs, m.ID)
		}
		if want := []string{"s:" + idCave, "s:" + idTown, "s:" + idTower}; !slices.Equal(refs, want) {
			t.Fatalf("maps = %v, want %v", refs, want)
		}
		town := findMap(t, b, "s:"+idTown)
		if town.Name != "Phandalin Town" || town.WidthPx != 4000 || town.HeightPx != 3000 || town.GMPrivate {
			t.Errorf("town = %+v", town)
		}
		if town.AnchorNodeID != "j:"+idHarbour {
			t.Errorf("anchor = %q", town.AnchorNodeID)
		}
		if town.ContentType != "image/png" || town.ImageBase64 != base64.StdEncoding.EncodeToString(pngBytes) {
			t.Errorf("town image: %q, %d base64 bytes", town.ContentType, len(town.ImageBase64))
		}
		if town.ExternalSource != foundry.ExternalSource || town.ExternalID != idTown {
			t.Errorf("town external = (%q, %q), want (%q, %q)", town.ExternalSource, town.ExternalID, foundry.ExternalSource, idTown)
		}
		wantPins := []bundle.Pin{
			{NodeID: "j:" + idPhandalin, X: 0.2875, Y: (1300.0 - 800) / 3000, LabelOverride: "Town square", ExternalSource: foundry.ExternalSource, ExternalID: "nMill00000000001"},
			{NodeID: "p:" + idTown + ":nDocks0000000001", X: 0.5, Y: 0.5, ExternalSource: foundry.ExternalSource, ExternalID: "nDocks0000000001"},
			{NodeID: "j:" + idMill, X: 1, Y: 1, ExternalSource: foundry.ExternalSource, ExternalID: "nMillPin00000001"},
		}
		if !slices.Equal(town.Pins, wantPins) {
			t.Errorf("pins = %+v\n  want %+v", town.Pins, wantPins)
		}
		if docks := findNode(t, b, "p:"+idTown+":nDocks0000000001"); docks.Type != "location" || docks.Name != "Docks" || docks.GMPrivate || docks.Body != "" {
			t.Errorf("free-text note entry = %+v", docks)
		}

		cave := findMap(t, b, "s:"+idCave)
		if !cave.GMPrivate || cave.ImageBase64 != "" || cave.ContentType != "" {
			t.Errorf("cave = %+v; want a private map without image", cave)
		}
		// Sildar's entry is GM-private, and so is the Pin to it.
		if want := []bundle.Pin{{NodeID: "j:" + idSildar, GMPrivate: true, ExternalSource: foundry.ExternalSource, ExternalID: "nCave00000000001"}}; !slices.Equal(cave.Pins, want) {
			t.Errorf("cave pins = %+v", cave.Pins)
		}
		if tower := findMap(t, b, "s:"+idTower); tower.ContentType != "image/jpeg" || len(tower.Pins) != 0 {
			t.Errorf("tower = %q with %d pins", tower.ContentType, len(tower.Pins))
		}
	})

	t.Run("notices", func(t *testing.T) {
		want := []bundle.Notice{
			{Code: "foundry_pages_skipped", Count: 1},  // Phandalin's image page
			{Code: "foundry_journals_empty", Count: 1}, // Blank page
			{Code: "foundry_actors_skipped", Count: 1}, // the wagon
			{Code: "foundry_actors_no_bio", Count: 1},  // the ooze
			{Code: "foundry_scenes_skipped", Count: 2}, // no background; a video and no pins
			{Code: "foundry_images_missing", Count: 1}, // the cave's
			{Code: "foundry_pins_dropped", Count: 3},   // off the map, a second pin, a dangling note
			{Code: "foundry_module_content", Count: 2}, // Phandalin and Gundren
			{Code: "foundry_files_ignored", Count: 1},  // w/notes.json
		}
		if !slices.Equal(notices, want) {
			t.Errorf("notices = %+v\n    want %+v", notices, want)
		}
	})
}

func TestConvertVisibilityOpen(t *testing.T) {
	t.Parallel()
	b, _ := mustConvert(t, richWorld(t), foundry.Options{Visibility: foundry.VisibilityOpen})
	for _, n := range b.Campaign.Nodes {
		if n.GMPrivate {
			t.Errorf("node %q is private in open mode", n.ID)
		}
	}
	for _, m := range b.Campaign.Maps {
		if m.GMPrivate {
			t.Errorf("map %q is private in open mode", m.ID)
		}
	}
	// Secrets stay secret; a page that was only hidden by ownership does not.
	n := findNode(t, b, "j:"+idPhandalin)
	if !strings.Contains(n.Body, "## Overview\n\n") || !strings.Contains(n.Body, "## Behind the scenes\n\nThe townmaster is a coward.") {
		t.Errorf("body = %q; want both pages under their headings", n.Body)
	}
	if strings.Contains(n.Body, "cellar") {
		t.Errorf("secret block leaked into the body: %q", n.Body)
	}
	if len(n.Aspects) != 1 || !n.Aspects[0].GMPrivate || !strings.Contains(n.Aspects[0].Value, "cellar") {
		t.Errorf("aspects = %+v", n.Aspects)
	}
	if g := findNode(t, b, "a:"+idGundren); len(g.Aspects) != 3 || !g.Aspects[2].GMPrivate {
		t.Errorf("gundren aspects = %+v; the GM-only biography must stay private", g.Aspects)
	}
}

func TestConvertIsDeterministic(t *testing.T) {
	t.Parallel()
	var first []byte
	for i := range 3 {
		b, notices := mustConvert(t, richWorld(t), foundry.Options{})
		got := checkBundle(t, b, notices)
		if i == 0 {
			first = got
		} else if !bytes.Equal(first, got) {
			t.Fatalf("run %d produced a different bundle", i)
		}
	}
}

func TestConvertRefusals(t *testing.T) {
	t.Parallel()
	t.Run("nil world", func(t *testing.T) {
		t.Parallel()
		if _, _, err := foundry.Convert(nil, foundry.Options{}); uploadCode(err) != "foundry_empty" {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("bad visibility", func(t *testing.T) {
		t.Parallel()
		_, _, err := foundry.Convert(&fvtt.World{}, foundry.Options{Visibility: "everyone"})
		if uploadCode(err) != "foundry_bad_option" {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("nothing to import", func(t *testing.T) {
		t.Parallel()
		w := &fvtt.World{Actors: []fvtt.Actor{{ID: "a", Name: "Cart", Type: "vehicle"}, {ID: "b", Name: "Rat", Type: "npc"}}}
		if _, _, err := foundry.Convert(w, foundry.Options{}); uploadCode(err) != "foundry_empty" {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("too many entries", func(t *testing.T) {
		t.Parallel()
		w := &fvtt.World{}
		for i := range foundry.MaxNodes + 1 {
			w.Journals = append(w.Journals, textJournal(fmt.Sprintf("j%05d", i), "Entry", "<p>text</p>"))
		}
		_, _, err := foundry.Convert(w, foundry.Options{})
		if uploadCode(err) != "foundry_too_many_entries" {
			t.Fatalf("err = %v", err)
		}
		if msg := err.Error(); !strings.Contains(msg, "2001") || !strings.Contains(msg, "2000") {
			t.Errorf("message %q does not name the count and the limit", msg)
		}
		w.Journals = w.Journals[:foundry.MaxNodes]
		mustConvert(t, w, foundry.Options{})
	})
}

func TestDefaultLimits(t *testing.T) {
	t.Parallel()
	if foundry.MaxNodes != 2000 || foundry.MaxMaps != 200 || foundry.MaxImageBytes != 32<<20 || foundry.MaxImageLookups != 4000 {
		t.Errorf("limits = %d nodes, %d maps, %d image bytes, %d lookups",
			foundry.MaxNodes, foundry.MaxMaps, foundry.MaxImageBytes, foundry.MaxImageLookups)
	}
	// The mount in cmd/glyphoxa/main.go is built from these two. The field
	// name is a wire contract with web/src/lib/download.ts, which appends its
	// files as "export"; the cap is what the memory test in this package is
	// measured against, and what the web dialog refuses above.
	if foundry.UploadField != "export" {
		t.Errorf("UploadField = %q; the web client sends \"export\"", foundry.UploadField)
	}
	if foundry.MaxUploadBytes != 64<<20 {
		t.Errorf("MaxUploadBytes = %d, want 64 MiB", foundry.MaxUploadBytes)
	}
}

func textJournal(id, name, html string) fvtt.Journal {
	return fvtt.Journal{
		ID: id, Name: name,
		Ownership: fvtt.Ownership{Known: true, Default: fvtt.OwnershipObserver},
		Pages:     []fvtt.Page{{ID: "p", Name: name, Type: "text", HTML: html}},
	}
}

func TestCampaignName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ title, fallback, want string }{
		{"  The \x00Sunless\tCitadel\n ", "upload", "The Sunless Citadel"},
		{"", " my world ", "my world"},
		{"\x01\x02", "", "Foundry import"},
		{strings.Repeat("é", 300), "", strings.Repeat("é", 128)},
	} {
		w := &fvtt.World{Title: tc.title, Journals: []fvtt.Journal{textJournal("j", "J", "<p>x</p>")}}
		b, _ := mustConvert(t, w, foundry.Options{FallbackName: tc.fallback})
		if b.Campaign.Name != tc.want {
			t.Errorf("title %q fallback %q: name = %q, want %q", tc.title, tc.fallback, b.Campaign.Name, tc.want)
		}
	}
}

// TestConvertOutputPassesImportCaps pins the converter to the import's Field
// Caps: whatever it clamps, the import must accept, so a long world title,
// system or upload name never turns into a refused import.
func TestConvertOutputPassesImportCaps(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 300)
	for name, tc := range map[string]struct{ title, system, fallback string }{
		"title":    {title: long, system: "dnd5e"},
		"system":   {title: "World", system: long},
		"fallback": {fallback: long},
	} {
		w := &fvtt.World{
			Title: tc.title, System: tc.system,
			Journals: []fvtt.Journal{textJournal("j", long, "<p>x</p>")},
			Scenes:   []fvtt.Scene{sceneOf("s", fvtt.Note{ID: "n", Text: long, X: 10, Y: 10})},
		}
		b, _ := mustConvert(t, w, foundry.Options{FallbackName: tc.fallback})
		if err := bundle.ValidateCaps(b); err != nil {
			t.Errorf("%s: converted bundle refused by the import: %v", name, err)
		}
	}
}

func TestJournalPages(t *testing.T) {
	t.Parallel()
	j := fvtt.Journal{
		ID: "j", Name: "Rules",
		Ownership: fvtt.Ownership{Known: true, Default: fvtt.OwnershipObserver},
		Pages: []fvtt.Page{
			{ID: "1", Name: "First * page", Type: "text", HTML: "<p>one</p>"},
			{ID: "2", Name: "Handout", Type: "pdf", Src: "x.pdf"},
			// A Markdown page is read from its Markdown only when it carries
			// no HTML; see TestMarkdownPageWithStoredHTML.
			{ID: "3", Name: "Second", Type: "text", HTML: " \n", Markdown: "two with @UUID[JournalEntry.other]{a link}"},
			{ID: "9", Name: "Third", Type: "text", HTML: "<p>shown</p>", Markdown: "not shown"},
			{ID: "4", Name: "Blank", Type: "text", HTML: "  "},
			{ID: "5", Name: "Spell", Type: "spell"},
			{ID: "6", Name: "Class", Type: "class", HTML: "<p>three</p>"},
			{ID: "7", Name: "Only markup", Type: "text", HTML: "<p> </p><div></div>"},
			{ID: "8", Name: "Clip", Type: "video", HTML: "<p>caption</p>"},
		},
	}
	b, notices := mustConvert(t, &fvtt.World{Journals: []fvtt.Journal{j}}, foundry.Options{})
	n := findNode(t, b, "j:j")
	want := "## First ∗ page\n\none\n\n## Second\n\ntwo with a link\n\n## Third\n\nshown\n\n## Class\n\nthree"
	if n.Body != want && n.Body != strings.Replace(want, "∗", "*", 1) {
		t.Errorf("body = %q\n  want %q", n.Body, want)
	}
	if got := noticeCount(notices, "foundry_pages_skipped"); got != 3 {
		t.Errorf("pages skipped = %d, want 3 (pdf, textless system page, video)", got)
	}
}

func TestFolderTypesAndTags(t *testing.T) {
	t.Parallel()
	folders := map[string]fvtt.Folder{
		"world":  {ID: "world", Name: "The World"},
		"people": {ID: "people", Name: "Important People", Parent: "world"},
		"misc":   {ID: "misc", Name: "Miscellany", Parent: "people"},
		"loopA":  {ID: "loopA", Name: "Quests", Parent: "loopB"},
		"loopB":  {ID: "loopB", Name: "Loop B", Parent: "loopA"},
		"long":   {ID: "long", Name: strings.Repeat("x", 50) + " faction"},
		"dupe":   {ID: "dupe", Name: "the WORLD", Parent: "world"},
		"blank":  {ID: "blank", Name: " \x00 ", Parent: "world"},
	}
	byName := map[string]string{
		"NPCs": "npc", "Die NSCs": "npc", "Figuren": "npc", "Personen (wichtig)": "npc",
		"PCs": "character", "The Party": "character", "Helden": "character", "Spielercharaktere": "character",
		"Cities": "location", "Städte": "location", "Dungeons/Level 1": "location", "ORTE": "location",
		"Factions": "faction", "Gilden": "faction", "Thieves' Guild": "faction",
		"Loot": "item", "Magic Items": "item", "Gegenstände": "item",
		"Side Quests": "plot_thread", "Abenteuer": "plot_thread", "Plot-Hooks": "plot_thread",
		// Whole words only: none of these contains a keyword as a word.
		"Scenery": "note", "Displaced": "note", "History": "note", "Itemized": "note", "Epcot": "note", "": "note",
	}
	for name := range byName {
		id := "f:" + name
		folders[id] = fvtt.Folder{ID: id, Name: name}
	}
	w := &fvtt.World{Folders: folders}
	add := func(id, folder string) {
		j := textJournal(id, id, "<p>x</p>")
		j.Folder = folder
		w.Journals = append(w.Journals, j)
	}
	for id := range folders {
		add(id, id)
	}
	add("nofolder", "")
	add("dangling", "no-such-folder")
	b, _ := mustConvert(t, w, foundry.Options{})

	for name, want := range byName {
		if got := findNode(t, b, "j:f:"+name).Type; got != want {
			t.Errorf("folder %q: type = %q, want %q", name, got, want)
		}
	}
	for id, want := range map[string]struct {
		typ  string
		tags []string
	}{
		"world":    {"location", []string{"The World"}},
		"people":   {"npc", []string{"The World", "Important People"}},
		"misc":     {"npc", []string{"The World", "Important People", "Miscellany"}}, // nearest match wins
		"loopA":    {"plot_thread", []string{"Loop B", "Quests"}},
		"long":     {"faction", []string{strings.Repeat("x", 40)}},
		"dupe":     {"location", []string{"The World"}},
		"blank":    {"location", []string{"The World"}},
		"nofolder": {"note", nil},
		"dangling": {"note", nil},
	} {
		n := findNode(t, b, "j:"+id)
		if n.Type != want.typ || !slices.Equal(n.Tags, want.tags) {
			t.Errorf("%s: type %q tags %q, want %q %q", id, n.Type, n.Tags, want.typ, want.tags)
		}
	}
}

func TestTagCap(t *testing.T) {
	t.Parallel()
	w := &fvtt.World{Folders: map[string]fvtt.Folder{}}
	for i := range 40 {
		id := fmt.Sprintf("f%02d", i)
		f := fvtt.Folder{ID: id, Name: "Folder " + id}
		if i > 0 {
			f.Parent = fmt.Sprintf("f%02d", i-1)
		}
		w.Folders[id] = f
	}
	j := textJournal("j", "Deep", "<p>x</p>")
	j.Folder = "f39"
	w.Journals = []fvtt.Journal{j}
	b, _ := mustConvert(t, w, foundry.Options{})
	if got := len(findNode(t, b, "j:j").Tags); got != 20 {
		t.Errorf("%d tags, want the cap of 20", got)
	}
}

func TestActorTypes(t *testing.T) {
	t.Parallel()
	bio := map[string]any{"details": map[string]any{"biography": "<p>Someone.</p>"}}
	for typ, want := range map[string]string{
		"character": "character", "PC": "character", "Player": "character", "hero": "character", "playerCharacter": "character",
		"npc": "npc", "NPC": "npc", "npc2": "npc", "creature": "npc", "monster": "npc", "familiar": "npc", "": "npc",
		"vehicle": "", "group": "", "party": "", "loot": "", "hazard": "", "encounter": "", "container": "", "base": "", "Vehicle": "",
	} {
		w := &fvtt.World{
			Journals: []fvtt.Journal{textJournal("j", "J", "<p>x</p>")},
			Actors:   []fvtt.Actor{{ID: "a", Name: "A", Type: typ, System: bio}},
		}
		b, notices := mustConvert(t, w, foundry.Options{})
		if want == "" {
			if hasNode(b, "a:a") || noticeCount(notices, "foundry_actors_skipped") != 1 {
				t.Errorf("type %q: imported, or not counted as skipped", typ)
			}
			continue
		}
		if got := findNode(t, b, "a:a").Type; got != want {
			t.Errorf("type %q: node type %q, want %q", typ, got, want)
		}
	}
}

func TestActorVisibility(t *testing.T) {
	t.Parallel()
	bio := map[string]any{"bio": "<p>Someone.</p>"}
	for _, tc := range []struct {
		typ   string
		own   fvtt.Ownership
		open  bool
		wantP bool
	}{
		{"npc", fvtt.Ownership{}, false, true},
		{"npc", fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone}, false, true},
		{"npc", fvtt.Ownership{Known: true, Default: fvtt.OwnershipInherit}, false, true},
		{"npc", fvtt.Ownership{Known: true, Default: fvtt.OwnershipLimited}, false, false},
		{"npc", fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone, Users: map[string]int{"u": 3}}, false, true},
		{"npc", fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone, Users: map[string]int{"gm": 3, "ann": 3}}, false, true},
		{"npc", fvtt.Ownership{}, true, false},

		// A player character is the players' own: public by the rule for
		// any actor, or when two users hold it — the GM who made it and
		// the player it was made for.
		{"character", fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone, Users: map[string]int{"gm": 3, "ann": 3}}, false, false},
		{"character", fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone, Users: map[string]int{"gm": 3, "ann": 2}}, false, false},
		{"character", fvtt.Ownership{Known: true, Default: fvtt.OwnershipObserver}, false, false},
		{"character", fvtt.Ownership{Known: true, Default: fvtt.OwnershipLimited}, false, false},
		// A default that shows the sheet to every player, with one player
		// held explicitly below it, hides the character from that player:
		// two holders do not make it public then. Below a default that
		// already hides it, an explicit 0 changes nothing.
		{"character", fvtt.Ownership{Known: true, Default: fvtt.OwnershipObserver, Users: map[string]int{"gm": 3, "ann": 3, "bob": 0}}, false, true},
		{"character", fvtt.Ownership{Known: true, Default: fvtt.OwnershipLimited, Users: map[string]int{"gm": 3, "ann": 3, "bob": 0}}, false, true},
		{"character", fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone, Users: map[string]int{"gm": 3, "ann": 3, "bob": 0}}, false, false},
		// A villain built on a character sheet has its maker and no one
		// else: systems with one actor type keep every NPC that way.
		{"character", fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone, Users: map[string]int{"gm": 3}}, false, true},
		{"character", fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone}, false, true},
		{"character", fvtt.Ownership{Known: true, Default: fvtt.OwnershipInherit, Users: map[string]int{"gm": 3}}, false, true},
		// A second user who may only see the token does not count.
		{"character", fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone, Users: map[string]int{"gm": 3, "ann": 1, "bob": 0}}, false, true},
		{"PC", fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone, Users: map[string]int{"gm": 3}}, false, true},
		// An export without ownership (Foundry's "Export Data" strips it)
		// says nothing about who holds the sheet: a player character is
		// the GM's then, like every other document in that state. It was
		// public once, and with it the villain on a character sheet.
		{"character", fvtt.Ownership{}, false, true},
		{"PC", fvtt.Ownership{}, false, true},
		{"character", fvtt.Ownership{Users: map[string]int{"gm": 3, "ann": 3}}, false, true},
		{"character", fvtt.Ownership{}, true, false},
		// Open mode imports every entry as known.
		{"character", fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone, Users: map[string]int{"gm": 3}}, true, false},
	} {
		w := &fvtt.World{Actors: []fvtt.Actor{{ID: "a", Name: "A", Type: tc.typ, System: bio, Ownership: tc.own}}}
		opts := foundry.Options{}
		if tc.open {
			opts.Visibility = foundry.VisibilityOpen
		}
		b, _ := mustConvert(t, w, opts)
		if got := findNode(t, b, "a:a").GMPrivate; got != tc.wantP {
			t.Errorf("%+v: private = %v", tc, got)
		}
	}
}

func TestJournalVisibility(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		own   fvtt.Ownership
		wantP bool
	}{
		{fvtt.Ownership{}, true},
		{fvtt.Ownership{Known: true, Default: fvtt.OwnershipLimited}, true},
		{fvtt.Ownership{Known: true, Default: fvtt.OwnershipObserver}, false},
		{fvtt.Ownership{Known: true, Default: fvtt.OwnershipOwner}, false},
		{fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone, Users: map[string]int{"gm": 3}}, true},
	} {
		j := textJournal("j", "J", "<p>x</p>")
		j.Ownership = tc.own
		// In a private journal a restricted page changes nothing: it stays in
		// the body, the entry is private as a whole.
		j.Pages[0].Ownership = fvtt.Ownership{Known: true, Default: fvtt.OwnershipNone}
		b, _ := mustConvert(t, &fvtt.World{Journals: []fvtt.Journal{j}}, foundry.Options{})
		n := findNode(t, b, "j:j")
		if n.GMPrivate != tc.wantP {
			t.Errorf("%+v: private = %v", tc.own, n.GMPrivate)
		}
		if tc.wantP != (n.Body != "") {
			t.Errorf("%+v: body = %q, aspects = %+v", tc.own, n.Body, n.Aspects)
		}
	}
	// A page that inherits is as visible as its journal.
	j := textJournal("j", "J", "<p>x</p>")
	j.Pages[0].Ownership = fvtt.Ownership{Known: true, Default: fvtt.OwnershipInherit}
	b, _ := mustConvert(t, &fvtt.World{Journals: []fvtt.Journal{j}}, foundry.Options{})
	if n := findNode(t, b, "j:j"); n.Body != "x" || len(n.Aspects) != 0 {
		t.Errorf("inheriting page: body %q aspects %+v", n.Body, n.Aspects)
	}
}

func TestBiographyProbing(t *testing.T) {
	t.Parallel()
	type m = map[string]any
	for name, tc := range map[string]struct {
		system m
		body   string
		notes  []string
	}{
		"dnd5e value only":      {m{"details": m{"biography": m{"value": "<p>full</p>", "public": ""}}}, "full", nil},
		"dnd5e public and full": {m{"details": m{"biography": m{"value": "<p>full</p>", "public": "<p>pub</p>"}}}, "pub", []string{"full"}},
		"dnd5e blank public":    {m{"details": m{"biography": m{"value": "<p>full</p>", "public": "<p>&nbsp;</p>"}}}, "full", nil},
		"dnd5e public only":     {m{"details": m{"biography": m{"public": "<p>pub</p>"}}}, "pub", nil},
		"secret in value":       {m{"details": m{"biography": m{"value": `<p>a</p><section class="secret"><p>s</p></section>`}}}, "a", []string{"s"}},
		"secrets on both sides": {m{"details": m{"biography": m{
			"public": `<p>pub</p><section class="secret">ps</section>`,
			"value":  `<p>full</p><section class="secret">vs</section>`,
		}}}, "pub", []string{"ps", "full", "vs"}},
		"biography string":     {m{"details": m{"biography": "<p>plain</p>"}}, "plain", nil},
		"pf2e backstory":       {m{"details": m{"biography": m{"backstory": "<p>back</p>", "appearance": "tall"}}}, "back", nil},
		"pf2e notes":           {m{"details": m{"publicNotes": "<p>pub</p>", "privateNotes": "<p>priv</p>"}}, "pub", []string{"priv"}},
		"pf2e private only":    {m{"details": m{"privateNotes": "<p>priv</p>"}}, "", []string{"priv"}},
		"system.biography":     {m{"biography": m{"value": "<p>b</p>"}, "description": "<p>d</p>"}, "b", nil},
		"biography string 2":   {m{"biography": "<p>b</p>"}, "b", nil},
		"description.value":    {m{"description": m{"value": "<p>d</p>"}, "notes": "n"}, "d", nil},
		"description string":   {m{"description": "<p>d</p>"}, "d", nil},
		"details.description":  {m{"details": m{"description": "<p>dd</p>"}, "notes": "n"}, "dd", nil},
		"details.notes.value":  {m{"details": m{"notes": m{"value": "<p>dn</p>"}}, "notes": "n"}, "dn", nil},
		"system.notes":         {m{"notes": "<p>n</p>", "bio": "b"}, "n", nil},
		"system.bio":           {m{"bio": "<p>b</p>"}, "b", nil},
		"order: details first": {m{"details": m{"biography": m{"value": "<p>first</p>"}, "publicNotes": "second"}, "bio": "last"}, "first", nil},
		"wrong types":          {m{"details": m{"biography": 7, "publicNotes": []any{"x"}, "privateNotes": m{}}, "biography": true, "bio": "<p>ok</p>"}, "ok", nil},
		"details not object":   {m{"details": "nope", "notes": "<p>ok</p>"}, "ok", nil},
	} {
		w := &fvtt.World{Actors: []fvtt.Actor{{ID: "a", Name: "A", Type: "npc", System: tc.system}}}
		b, _ := mustConvert(t, w, foundry.Options{})
		n := findNode(t, b, "a:a")
		var notes []string
		for _, a := range n.Aspects {
			if !a.GMPrivate || !strings.HasPrefix(a.Key, "GM notes") {
				t.Errorf("%s: unexpected aspect %+v", name, a)
			}
			notes = append(notes, a.Value)
		}
		if n.Body != tc.body || !slices.Equal(notes, tc.notes) {
			t.Errorf("%s: body %q notes %q, want %q %q", name, n.Body, notes, tc.body, tc.notes)
		}
	}

	for name, system := range map[string]m{
		"nil": nil, "empty": {}, "blank": {"details": m{"biography": m{"value": " ", "public": "<p></p>"}}},
		"last resort is not walked": {"lore": m{"backstory": strings.Repeat("A long tale. ", 20)}},
	} {
		w := &fvtt.World{
			Journals: []fvtt.Journal{textJournal("j", "J", "<p>x</p>")},
			Actors:   []fvtt.Actor{{ID: "a", Name: "A", Type: "npc", System: system}},
		}
		b, notices := mustConvert(t, w, foundry.Options{})
		if hasNode(b, "a:a") || noticeCount(notices, "foundry_actors_no_bio") != 1 {
			t.Errorf("%s: imported, or not counted", name)
		}
	}
}

func TestActorDetails(t *testing.T) {
	t.Parallel()
	type m = map[string]any
	w := &fvtt.World{Actors: []fvtt.Actor{
		{ID: "a", Name: " ", TokenName: "The Stranger", Type: "npc", System: m{
			"bio": "<p>x</p>",
			"details": m{
				"alignment": " Lawful\n Evil ", "type": m{"value": "fiend"},
				"blurb": strings.Repeat("b", 3000),
			},
		}},
		{ID: "b", Name: "", Type: "npc", System: m{
			"bio":     "<p>x</p>",
			"details": m{"alignment": m{"value": "LE"}, "type": "fiend", "blurb": ""},
		}},
	}}
	b, _ := mustConvert(t, w, foundry.Options{})
	a := findNode(t, b, "a:a")
	if a.Name != "The Stranger" {
		t.Errorf("name = %q, want the token name", a.Name)
	}
	if len(a.Aspects) != 3 || a.Aspects[0] != (bundle.Aspect{Key: "Alignment", Value: "Lawful Evil"}) ||
		a.Aspects[1] != (bundle.Aspect{Key: "Creature type", Value: "fiend"}) ||
		a.Aspects[2].Key != "Summary" || utf8.RuneCountInString(a.Aspects[2].Value) != 2000 {
		t.Errorf("aspects = %+v", a.Aspects)
	}
	if n := findNode(t, b, "a:b"); n.Name != "Untitled" || len(n.Aspects) != 0 {
		t.Errorf("second actor = %+v; non-string details are not aspects", n)
	}
}

func TestLinks(t *testing.T) {
	t.Parallel()
	const (
		a  = "aaaaaaaaaaaaaaaa"
		bb = "bbbbbbbbbbbbbbbb"
		cc = "cccccccccccccccc"
		x  = "xxxxxxxxxxxxxxxx"
	)
	w := &fvtt.World{
		Journals: []fvtt.Journal{
			textJournal(a, "Alpha", strings.Join([]string{
				`<p>@UUID[JournalEntry.` + a + `]{myself}`, // self link
				`@UUID[.pagepagepagepage]{a page of mine}`, // relative link
				`@UUID[JournalEntry.` + bb + `.JournalEntryPage.p1#heading]{Beta's page}`,
				`@JournalEntry[` + bb + `]{Beta again}`, // duplicate
				`@JournalEntry[  gamma ]`,               // legacy by name, any case
				`@Actor[` + x + `]`,                     // an actor
				`@UUID[Compendium.pkg.pack.JournalEntry.` + cc + `]{compendium}`,
				`@UUID[Item.` + cc + `]{an item}`,   // another kind
				`@UUID[JournalEntry.missing]{gone}`, // not in the export
				`@UUID[JournalEntry.empty]`,         // skipped as empty
				`<a class="content-link" data-uuid="Actor.skipped">cart</a></p>`,
			}, " ")),
			textJournal(bb, "Beta", `<section class="secret"><p>@UUID[JournalEntry.`+a+`]</p></section>`),
			textJournal(cc, "Gamma", "<p>Nothing.</p>"),
			{ID: "empty", Name: "Empty One"},
		},
		Actors: []fvtt.Actor{
			{
				ID: x, Name: "Xan", Type: "npc", Ownership: fvtt.Ownership{Known: true, Default: fvtt.OwnershipLimited},
				System: map[string]any{"bio": "<p>Friend of @JournalEntry[ALPHA].</p>"},
			},
			{ID: "skipped", Name: "Cart", Type: "vehicle"},
		},
	}
	b, _ := mustConvert(t, w, foundry.Options{})
	want := []bundle.Edge{
		{From: "j:" + bb, To: "j:" + a, Type: "mentioned_in"},
		{From: "j:" + cc, To: "j:" + a, Type: "mentioned_in"},
		{From: "a:" + x, To: "j:" + a, Type: "mentioned_in"},
		// Beta names Alpha only inside a secret block: no edge from that.
		{From: "j:" + a, To: "a:" + x, Type: "mentioned_in"},
	}
	if !slices.Equal(b.Campaign.Edges, want) {
		t.Errorf("edges = %+v\n   want %+v", b.Campaign.Edges, want)
	}
	body := findNode(t, b, "j:"+a).Body
	for _, frag := range []string{"gamma", "Xan", "cart", "gone"} {
		if !strings.Contains(body, frag) {
			t.Errorf("body %q lacks %q", body, frag)
		}
	}
	// A journal that is not imported has no entry whose name could be shown.
	if strings.Contains(body, "Empty One") {
		t.Errorf("body %q names a journal that was not imported", body)
	}
	if strings.Contains(body, "@") || strings.Contains(body, "UUID") {
		t.Errorf("enricher syntax left in the body: %q", body)
	}
	if secret, ok := aspect(findNode(t, b, "j:"+bb), "GM notes"); !ok || secret.Value != "Alpha" {
		t.Errorf("secret = %+v; an unlabelled link shows its target's name", secret)
	}
}

func sceneOf(id string, notes ...fvtt.Note) fvtt.Scene {
	return fvtt.Scene{
		ID: id, Name: "Scene " + id, Width: 4000, Height: 3000, Padding: 0.25, GridType: 1, GridSize: 100,
		Ownership: fvtt.Ownership{Known: true, Default: fvtt.OwnershipObserver},
		Notes:     notes,
	}
}

func TestPinPlacement(t *testing.T) {
	t.Parallel()
	free := func(x, y float64) []fvtt.Note { return []fvtt.Note{{ID: "n", Text: "Here", X: x, Y: y}} }
	for name, tc := range map[string]struct {
		edit   func(*fvtt.Scene)
		x, y   float64 // note position on the canvas
		u, v   float64
		gone   bool
		approx bool
	}{
		"worked example":      {nil, 2150, 1300, 0.2875, 500.0 / 3000, false, false},
		"top left corner":     {nil, 1000, 800, 0, 0, false, false},
		"bottom right corner": {nil, 5000, 3800, 1, 1, false, false},
		"in the padding":      {nil, 999, 800, 0, 0, true, false},
		"past the far edge":   {nil, 5000, 3801, 0, 0, true, false},
		// The padding is whole grid squares: ceil(0.25*3000/100) = 8 of them, so
		// the rectangle starts at (1000, 800), not (1000, 750). With a grid
		// of 70 it is ceil(1000/70) = 15 and ceil(750/70) = 11 squares.
		"grid of 70":             {func(s *fvtt.Scene) { s.GridSize = 70 }, 1050 + 400, 770 + 300, 0.1, 0.1, false, false},
		"no grid size means 100": {func(s *fvtt.Scene) { s.GridSize = 0 }, 1400, 1100, 0.1, 0.1, false, false},
		"no padding":             {func(s *fvtt.Scene) { s.Padding = 0 }, 400, 300, 0.1, 0.1, false, false},
		"offset":                 {func(s *fvtt.Scene) { s.OffsetX, s.OffsetY = 100, -50 }, 900 + 400, 850 + 300, 0.1, 0.1, false, false},
		"gridless":               {func(s *fvtt.Scene) { s.GridType = 0 }, 1400, 1100, 0.1, 0.1, false, false},
		"hex grid":               {func(s *fvtt.Scene) { s.GridType = 2 }, 1400, 1100, 0.1, 0.1, false, true},
		"hex grid 5":             {func(s *fvtt.Scene) { s.GridType = 5 }, 1400, 1100, 0.1, 0.1, false, true},
		"transformed":            {func(s *fvtt.Scene) { s.Transformed = true }, 1400, 1100, 0.1, 0.1, false, true},
		"NaN position":           {nil, math.NaN(), 1050, 0, 0, true, false},
		"infinite":               {nil, math.Inf(1), 1050, 0, 0, true, false},
		"NaN padding":            {func(s *fvtt.Scene) { s.Padding = math.NaN() }, 1400, 1050, 0, 0, true, false},
	} {
		s := sceneOf("s", free(tc.x, tc.y)...)
		if tc.edit != nil {
			tc.edit(&s)
		}
		w := &fvtt.World{Journals: []fvtt.Journal{textJournal("j", "J", "<p>x</p>")}, Scenes: []fvtt.Scene{s}}
		b, notices := mustConvert(t, w, foundry.Options{})
		if tc.gone {
			if len(b.Campaign.Maps) != 0 || noticeCount(notices, "foundry_scenes_skipped") != 1 {
				t.Errorf("%s: want the scene skipped with its only pin off the map; maps = %+v", name, b.Campaign.Maps)
			}
			continue
		}
		if len(b.Campaign.Maps) != 1 || len(b.Campaign.Maps[0].Pins) != 1 {
			t.Errorf("%s: maps = %+v", name, b.Campaign.Maps)
			continue
		}
		p := b.Campaign.Maps[0].Pins[0]
		if math.Abs(p.X-tc.u) > 1e-9 || math.Abs(p.Y-tc.v) > 1e-9 {
			t.Errorf("%s: pin at (%v, %v), want (%v, %v)", name, p.X, p.Y, tc.u, tc.v)
		}
		if got := noticeCount(notices, "foundry_pins_approximate") == 1; got != tc.approx {
			t.Errorf("%s: approximate notice = %v", name, got)
		}
	}
}

func TestPinTargets(t *testing.T) {
	t.Parallel()
	at := func(id, entry, label string) fvtt.Note {
		return fvtt.Note{ID: id, EntryID: entry, Text: label, X: 2000, Y: 2000}
	}
	private := sceneOf("priv", at("n1", "", "Hideout"))
	private.Ownership = fvtt.Ownership{}
	w := &fvtt.World{
		Journals: []fvtt.Journal{textJournal("inn", "The Inn", "<p>x</p>"), {ID: "bare", Name: "Bare"}},
		Scenes: []fvtt.Scene{
			sceneOf("s",
				at("n1", "inn", "The Inn"),      // same as the entry's name: no override
				at("n2", "inn", "Other"),        // second pin on one entry
				at("n3", "", "  Old\x00 Well "), // free text
				at("n4", "", "Old Well"),        // the same text again
				at("n5", "", " "),               // says nothing
				at("n6", "gone", "Ruin"),        // its entry is not in the export: the label stands in
				at("n7", "gone", ""),            // nothing to go by
				at("n8", "bare", "Storeroom"),   // textless journal, kept for the pin
				at("n9", "", strings.Repeat("L", 300)),
			),
			private,
			{ID: "flat", Name: "Flat", Width: 0, Height: 3000, Notes: []fvtt.Note{at("n1", "", "Nowhere")}},
		},
	}
	b, notices := mustConvert(t, w, foundry.Options{})
	m := findMap(t, b, "s:s")
	want := []bundle.Pin{
		{NodeID: "j:inn", X: 0.25, Y: 1200.0 / 3000, ExternalSource: foundry.ExternalSource, ExternalID: "n1"},
		{NodeID: "p:s:n3", X: 0.25, Y: 1200.0 / 3000, ExternalSource: foundry.ExternalSource, ExternalID: "n3"},
		// Its journal is not in the export, and may be one players could not
		// see: the label is the GM's.
		{NodeID: "p:s:n6", X: 0.25, Y: 1200.0 / 3000, GMPrivate: true, ExternalSource: foundry.ExternalSource, ExternalID: "n6"},
		// The journal carries no ownership: its entry is private, and the Pin.
		{NodeID: "j:bare", X: 0.25, Y: 1200.0 / 3000, LabelOverride: "Storeroom", GMPrivate: true, ExternalSource: foundry.ExternalSource, ExternalID: "n8"},
		{NodeID: "p:s:n9", X: 0.25, Y: 1200.0 / 3000, ExternalSource: foundry.ExternalSource, ExternalID: "n9"},
	}
	if !slices.Equal(m.Pins, want) {
		t.Errorf("pins = %+v\n  want %+v", m.Pins, want)
	}
	if n := findNode(t, b, "p:s:n3"); n.Name != "Old Well" || n.Type != "location" || n.GMPrivate {
		t.Errorf("well = %+v", n)
	}
	if n := findNode(t, b, "p:s:n6"); n.Name != "Ruin" || n.Type != "location" || !n.GMPrivate {
		t.Errorf("ruin = %+v", n)
	}
	if n := findNode(t, b, "p:s:n9"); n.Name != strings.Repeat("L", 200) {
		t.Errorf("long label name has %d runes", utf8.RuneCountInString(n.Name))
	}
	if n := findNode(t, b, "p:priv:n1"); !n.GMPrivate || !findMap(t, b, "s:priv").GMPrivate {
		t.Errorf("a private scene's free-text entry must be private: %+v", n)
	}
	if got := noticeCount(notices, "foundry_pins_dropped"); got != 4 {
		t.Errorf("pins dropped = %d, want 4", got)
	}
	if got := noticeCount(notices, "foundry_scenes_skipped"); got != 1 {
		t.Errorf("scenes skipped = %d, want 1 (zero width)", got)
	}
	if hasNode(b, "p:flat:n1") {
		t.Error("a skipped scene left an entry behind")
	}
}

// levelScene is a v14 scene with three levels: ground first.
func levelScene(id string, srcs ...string) obj {
	s := scene(id, "Keep "+id, "", fvtt.OwnershipObserver)
	levels := make([]obj, 0, len(srcs))
	for i, src := range srcs {
		levels = append(levels, obj{
			"_id": fmt.Sprintf("level%d", i), "name": []string{"Ground", "Upper floor", ""}[i%3],
			"background": obj{"src": src}, "sort": (i + 1) * 100,
		})
	}
	s["levels"] = levels
	s["initialLevel"] = "level0"
	return s
}

func TestImagesAndLevels(t *testing.T) {
	t.Parallel()
	gif := append([]byte("GIF89a"), make([]byte, 40)...)
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)
	files := docFiles(t,
		journal(idMill, "Mill", fvtt.OwnershipObserver, page("p", "Mill", "<p>x</p>")),
		levelScene("keep", "maps/ground.webp", "maps/upper.gif", "maps/roof.svg"),
		// The name lies; the bytes decide.
		scene("liar", "Liar", "maps/really-a-video.png", fvtt.OwnershipObserver, note("n", idMill, "", 2000, 2000)),
		scene("svg", "Vector", "maps/roof.svg", fvtt.OwnershipObserver, note("n", "", "Gate", 2000, 2000)),
		scene("remote", "Remote", "https://example.com/map.png", fvtt.OwnershipObserver, note("n", "", "Gate", 2000, 2000)),
		scene("jpegnamedpng", "Mislabelled", "maps/photo.png", fvtt.OwnershipNone),
	)
	files = append(files,
		file{"maps/ground.webp", webpBytes}, file{"maps/upper.gif", gif}, file{"maps/roof.svg", svg},
		file{"maps/really-a-video.png", webmBytes}, file{"maps/photo.png", jpegBytes},
	)
	b, notices := mustConvert(t, readWorld(t, files...), foundry.Options{})

	keep := findMap(t, b, "s:keep")
	if keep.ContentType != "image/webp" || keep.ParentMapID != "" {
		t.Errorf("keep = %q parent %q", keep.ContentType, keep.ParentMapID)
	}
	upper := findMap(t, b, "s:keep:level1")
	if upper.Name != "Keep keep — Upper floor" || upper.ParentMapID != "s:keep" || upper.ContentType != "image/gif" ||
		upper.WidthPx != 4000 || upper.HeightPx != 3000 || len(upper.Pins) != 0 {
		t.Errorf("upper level = %+v", upper)
	}
	for _, m := range b.Campaign.Maps {
		if m.ID == "s:keep:level2" {
			t.Error("a level with an SVG background became a map")
		}
	}
	if m := findMap(t, b, "s:liar"); m.ImageBase64 != "" || len(m.Pins) != 1 {
		t.Errorf("liar = %+v; want pins and no image", m)
	}
	if m := findMap(t, b, "s:svg"); m.ImageBase64 != "" {
		t.Errorf("an SVG was carried as a map image")
	}
	if m := findMap(t, b, "s:remote"); m.ImageBase64 != "" {
		t.Errorf("a remote image was carried")
	}
	if m := findMap(t, b, "s:jpegnamedpng"); m.ContentType != "image/jpeg" || !m.GMPrivate {
		t.Errorf("mislabelled = %q private %v", m.ContentType, m.GMPrivate)
	}
	if got := noticeCount(notices, "foundry_images_unsupported"); got != 3 {
		t.Errorf("unsupported = %d, want 3 (roof level, liar, svg)", got)
	}
	if got := noticeCount(notices, "foundry_images_missing"); got != 1 {
		t.Errorf("missing = %d, want 1 (remote)", got)
	}
}

func TestImageBudgetAndMapCap(t *testing.T) {
	t.Parallel()
	img := func(fill byte) []byte { return append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{fill}, 92)...) } // 100 bytes
	files := docFiles(t,
		scene("a", "A plain", "maps/a.png", fvtt.OwnershipObserver),
		scene("b", "B plain", "maps/b.png", fvtt.OwnershipObserver),
		scene("c", "C pinned", "maps/c.png", fvtt.OwnershipObserver, note("n", "", "X", 2000, 2000)),
		levelScene("d", "maps/d0.png", "maps/d1.png"),
	)
	for _, name := range []string{"a", "b", "c", "d0", "d1"} {
		files = append(files, file{"maps/" + name + ".png", img(name[0])})
	}
	w := readWorld(t, files...)

	t.Run("image budget", func(t *testing.T) {
		t.Parallel()
		// Room for two and a half images: the pinned scene first, then A.
		b, notices, err := foundry.ConvertWithLimits(w, foundry.Options{}, 2000, 200, 250)
		if err != nil {
			t.Fatal(err)
		}
		checkBundle(t, b, notices)
		got := map[string]bool{}
		for _, m := range b.Campaign.Maps {
			got[m.ID] = m.ImageBase64 != ""
		}
		want := map[string]bool{"s:a": true, "s:b": false, "s:c": true, "s:d": false}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("maps with image = %v, want %v", got, want)
		}
		if n := noticeCount(notices, "foundry_images_over_budget"); n != 3 {
			t.Errorf("over budget = %d, want 3 (b, d and d's second level)", n)
		}
	})
	t.Run("map cap", func(t *testing.T) {
		t.Parallel()
		b, notices, err := foundry.ConvertWithLimits(w, foundry.Options{}, 2000, 3, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		checkBundle(t, b, notices)
		var refs []string
		for _, m := range b.Campaign.Maps {
			refs = append(refs, m.ID)
		}
		// The pinned scene keeps its place; then the world's order; no room
		// is left for D or its second level.
		if want := []string{"s:a", "s:b", "s:c"}; !slices.Equal(refs, want) {
			t.Errorf("maps = %v, want %v", refs, want)
		}
		if n := noticeCount(notices, "foundry_scenes_skipped"); n != 1 {
			t.Errorf("scenes skipped = %d, want 1", n)
		}
	})
	t.Run("levels count toward the cap", func(t *testing.T) {
		t.Parallel()
		b, _, err := foundry.ConvertWithLimits(w, foundry.Options{}, 2000, 4, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		if len(b.Campaign.Maps) != 4 || b.Campaign.Maps[3].ID != "s:d" {
			t.Errorf("%d maps, last %q; want four with the scene itself last", len(b.Campaign.Maps), b.Campaign.Maps[len(b.Campaign.Maps)-1].ID)
		}
	})
}

func TestMapCapDefault(t *testing.T) {
	t.Parallel()
	w := &fvtt.World{}
	for i := range 230 {
		s := sceneOf(fmt.Sprintf("s%03d", i))
		s.Name = fmt.Sprintf("Scene %03d", i)
		if i >= 220 {
			s.Notes = []fvtt.Note{{ID: "n", Text: "Spot", X: 2000, Y: 2000}}
		} else {
			// No picture and no pin: not a map in the first place.
			continue
		}
		w.Scenes = append(w.Scenes, s)
	}
	for i := range 220 {
		s := sceneOf(fmt.Sprintf("t%03d", i))
		s.Notes = []fvtt.Note{{ID: "n", Text: "Spot", X: 2000, Y: 2000}}
		w.Scenes = append(w.Scenes, s)
	}
	b, notices := mustConvert(t, w, foundry.Options{})
	if len(b.Campaign.Maps) != 200 || len(b.Campaign.Nodes) != 200 {
		t.Errorf("%d maps, %d nodes; want 200 each", len(b.Campaign.Maps), len(b.Campaign.Nodes))
	}
	if n := noticeCount(notices, "foundry_scenes_skipped"); n != 30 {
		t.Errorf("scenes skipped = %d, want 30", n)
	}
}

func TestHardening(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("Paragraph of text. ", 20) // 380 runes
	var body strings.Builder
	for range 300 {
		body.WriteString("<p>" + long + "</p>")
	}
	var secrets strings.Builder
	for i := range 70 {
		fmt.Fprintf(&secrets, `<section class="secret"><p>secret %d</p></section>`, i)
	}
	w := &fvtt.World{
		System: "dnd\x005e\r\n",
		Journals: []fvtt.Journal{
			textJournal("ctl", "Bad\x00 \x07name\r\nhere\u0085\u009f", "<p>nul\x00byte and\x1b escape\x7f</p>"),
			textJournal("noname", " \t\x00", "<p>x</p>"),
			textJournal("longname", strings.Repeat("ñ", 500), "<p>x</p>"),
			textJournal("longbody", "Long", body.String()),
			textJournal("secrets", "Secrets", "<p>public</p>"+secrets.String()),
			textJournal("bigsecret", "Big secret", `<section class="secret"><p>`+strings.Repeat("word ", 1000)+`</p><p>tail</p></section>`),
			textJournal("flood", "Flood", `<section class="secret">`+strings.Repeat("<p>"+strings.Repeat("x", 1990)+"</p>", 60)+`</section>`),
			textJournal("invalid", "Inv\xffalid", "<p>bad \xc3\x28 utf8</p>"),
			// Ids that are equal once cleaned must still get distinct refs.
			textJournal("same", "One", "<p>x</p>"),
			textJournal("same\x00", "Two", "<p>x</p>"),
			textJournal(" same ", "Three", "<p>x</p>"),
			textJournal("", "No id", "<p>x</p>"),
			textJournal("dup", "First wins", "<p>first</p>"),
			textJournal("dup", "Second loses", "<p>second</p>"),
		},
	}
	b, notices := mustConvert(t, w, foundry.Options{})

	if b.Campaign.System != "dnd5e" {
		t.Errorf("system = %q", b.Campaign.System)
	}
	if n := findNode(t, b, "j:ctl"); n.Name != "Bad name here" || n.Body != "nulbyte and escape" {
		t.Errorf("control characters: name %q body %q", n.Name, n.Body)
	}
	if n := findNode(t, b, "j:noname"); n.Name != "Untitled" {
		t.Errorf("empty name = %q", n.Name)
	}
	if n := findNode(t, b, "j:longname"); n.Name != strings.Repeat("ñ", 200) {
		t.Errorf("long name has %d runes", utf8.RuneCountInString(n.Name))
	}
	if n := findNode(t, b, "j:longbody"); utf8.RuneCountInString(n.Body) > 100_000 || utf8.RuneCountInString(n.Body) < 99_000 ||
		!strings.HasSuffix(n.Body, "Paragraph of text.") {
		t.Errorf("long body: %d runes, ends %q", utf8.RuneCountInString(n.Body), n.Body[len(n.Body)-30:])
	}
	// Seventy small secrets do not fit one Aspect each; packed, all survive.
	n := findNode(t, b, "j:secrets")
	if n.Body != "public" || len(n.Aspects) != 1 || !strings.Contains(n.Aspects[0].Value, "secret 0") || !strings.Contains(n.Aspects[0].Value, "secret 69") {
		t.Errorf("secrets: body %q, %d aspects", n.Body, len(n.Aspects))
	}
	// One oversized paragraph is split by length, nothing lost.
	n = findNode(t, b, "j:bigsecret")
	var joined []string
	for i, a := range n.Aspects {
		if want := []string{"GM notes", "GM notes 2", "GM notes 3", "GM notes 4"}[i]; a.Key != want || !a.GMPrivate {
			t.Errorf("aspect %d = %q private %v", i, a.Key, a.GMPrivate)
		}
		joined = append(joined, a.Value)
	}
	if got := strings.Count(strings.Join(joined, " "), "word"); got != 1000 || !strings.HasSuffix(joined[len(joined)-1], "tail") {
		t.Errorf("big secret kept %d of 1000 words in %d aspects", got, len(n.Aspects))
	}
	if n := findNode(t, b, "j:flood"); len(n.Aspects) != 50 {
		t.Errorf("flood: %d aspects, want the cap of 50", len(n.Aspects))
	}
	if got := noticeCount(notices, "foundry_text_truncated"); got != 2 {
		t.Errorf("truncated = %d, want 2 (long body, flood)", got)
	}
	if n := findNode(t, b, "j:invalid"); !utf8.ValidString(n.Name) || !utf8.ValidString(n.Body) {
		t.Errorf("invalid UTF-8 survived: %q %q", n.Name, n.Body)
	}
	names := map[string]string{}
	for _, n := range b.Campaign.Nodes {
		names[n.Name] = n.ID
	}
	for _, name := range []string{"One", "Two", "Three", "No id", "First wins"} {
		if names[name] == "" {
			t.Errorf("entry %q is missing", name)
		}
	}
	if names["Second loses"] != "" {
		t.Error("a duplicate id was imported twice")
	}
}

func TestGMNotesPackingKeepsBlocksApart(t *testing.T) {
	t.Parallel()
	html := `<section class="secret"><p>one</p><p>still one</p></section><p>public</p><section class="secret"><p>two</p></section>`
	b, _ := mustConvert(t, &fvtt.World{Journals: []fvtt.Journal{textJournal("j", "J", html)}}, foundry.Options{})
	n := findNode(t, b, "j:j")
	want := []bundle.Aspect{
		{Key: "GM notes", Value: "one\n\nstill one", GMPrivate: true},
		{Key: "GM notes 2", Value: "two", GMPrivate: true},
	}
	if !slices.Equal(n.Aspects, want) || n.Body != "public" {
		t.Errorf("body %q aspects %+v", n.Body, n.Aspects)
	}
}

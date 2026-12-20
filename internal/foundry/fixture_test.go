package foundry_test

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

// obj is a JSON object literal.
type obj = map[string]any

// Foundry ids are 16 alphanumerics; a legacy @Type[...] link is read as an id
// only when it has that shape.
const (
	idPhandalin = "jPhandalin000001"
	idSildar    = "jSildar000000001"
	idEmpty     = "jEmpty0000000001"
	idMill      = "jMill00000000001"
	idHarbour   = "jHarbour00000001"
	idGundren   = "aGundren00000001"
	idAkra      = "aAkra00000000001"
	idWagon     = "aWagon0000000001"
	idOoze      = "aOoze00000000001"
	idBarkeep   = "aBarkeep00000001"
	idTown      = "sTown00000000001"
	idVoid      = "sVoid00000000001"
	idFilm      = "sFilm00000000001"
	idCave      = "sCave00000000001"
	idTower     = "sTower0000000001"
)

var (
	pngBytes  = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{7}, 64)...)
	jpegBytes = append([]byte("\xff\xd8\xff\xe0"), bytes.Repeat([]byte{9}, 64)...)
	webpBytes = append([]byte("RIFF\x40\x00\x00\x00WEBPVP8 "), bytes.Repeat([]byte{3}, 64)...)
	webmBytes = append([]byte("\x1a\x45\xdf\xa3"), bytes.Repeat([]byte{1}, 64)...)
)

// file is one entry of a test archive.
type file struct {
	name string
	data []byte
}

func zipOf(t testing.TB, files ...file) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.Create(f.name)
		if err != nil {
			t.Fatalf("zip create %q: %v", f.name, err)
		}
		if _, err := w.Write(f.data); err != nil {
			t.Fatalf("zip write %q: %v", f.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

// docFiles marshals documents into archive entries, one JSON file each.
func docFiles(t testing.TB, docs ...obj) []file {
	t.Helper()
	files := make([]file, 0, len(docs))
	for i, d := range docs {
		data, err := json.Marshal(d)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		files = append(files, file{name: "docs/doc" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".json", data: data})
	}
	return files
}

// readWorld reads documents and assets the way an upload arrives: as one zip.
func readWorld(t testing.TB, files ...file) *fvtt.World {
	t.Helper()
	w, err := fvtt.Read([]fvtt.File{{Name: "world.zip", Data: zipOf(t, files...)}})
	if err != nil {
		t.Fatalf("fvtt.Read: %v", err)
	}
	return w
}

func folder(id, name, parent string) obj {
	d := obj{"_id": id, "_key": "!folders!" + id, "name": name, "type": "JournalEntry", "sorting": "a"}
	if parent != "" {
		d["folder"] = parent
	}
	return d
}

func page(id, name, html string) obj {
	return obj{"_id": id, "name": name, "type": "text", "text": obj{"content": html, "format": 1}}
}

func journal(id, name string, defaultOwnership int, pages ...obj) obj {
	if pages == nil {
		pages = []obj{}
	}
	return obj{
		"_id": id, "_key": "!journal!" + id, "name": name, "pages": pages,
		"ownership": obj{"default": defaultOwnership},
	}
}

func actor(id, name, typ string, defaultOwnership int, system obj) obj {
	return obj{
		"_id": id, "_key": "!actors!" + id, "name": name, "type": typ, "system": system,
		"items": []any{}, "prototypeToken": obj{"name": name},
		"ownership": obj{"default": defaultOwnership},
	}
}

// owned gives a document owners by user id, beside its default level.
func owned(doc obj, users ...string) obj {
	ownership, _ := doc["ownership"].(obj)
	for _, user := range users {
		ownership[user] = fvtt.OwnershipOwner
	}
	return doc
}

func note(id, entry, label string, x, y float64) obj {
	d := obj{"_id": id, "x": x, "y": y, "text": label}
	if entry != "" {
		d["entryId"] = entry
	}
	return d
}

// scene is a v13 scene: 4000x3000, padding 0.25 and a 100 px square grid, so
// the scene rectangle starts at canvas (1000, 800): the padding is rounded up
// to whole grid squares.
func scene(id, name, src string, defaultOwnership int, notes ...obj) obj {
	d := obj{
		"_id": id, "_key": "!scenes!" + id, "name": name,
		"width": 4000, "height": 3000, "padding": 0.25,
		"grid":      obj{"type": 1, "size": 100},
		"notes":     notes,
		"ownership": obj{"default": defaultOwnership},
	}
	if notes == nil {
		d["notes"] = []obj{}
	}
	if src != "" {
		d["background"] = obj{"src": src}
	}
	return d
}

// richWorld is the acceptance fixture: every mapping rule appears in it once.
func richWorld(t testing.TB) *fvtt.World {
	t.Helper()

	phandalin := journal(idPhandalin, "Phandalin", fvtt.OwnershipObserver,
		page("pOverview0000001", "Overview",
			`<h2>The town</h2><p>A <strong>frontier</strong> town. See @UUID[JournalEntry.`+idSildar+`]{Sildar}, `+
				`@UUID[JournalEntry.`+idSildar+`] and @Actor[Gundren Rockseeker].</p>`+
				`<section class="secret"><p>A hidden cellar under the inn, known to @UUID[Actor.`+idAkra+`].</p></section>`),
		func() obj {
			p := page("pGmOnly000000001", "Behind the scenes", `<p>The townmaster is a coward.</p>`)
			p["ownership"] = obj{"default": fvtt.OwnershipNone}
			return p
		}(),
		obj{"_id": "pPicture00000001", "name": "Map", "type": "image", "src": "worlds/w/maps/town.png"},
	)
	phandalin["folder"] = "fTowns0000000001"
	phandalin["_stats"] = obj{"compendiumSource": "Compendium.lmop.journals.JournalEntry." + idPhandalin}

	sildar := journal(idSildar, "Sildar", fvtt.OwnershipNone,
		page("pSildar000000001", "Sildar", `<p>Knight of the Lords' Alliance, last seen in @JournalEntry[Phandalin].</p>`))
	sildar["folder"] = "fNpcs00000000001"

	gundren := actor(idGundren, "Gundren Rockseeker", "npc", fvtt.OwnershipLimited, obj{"details": obj{
		"biography": obj{
			"public": `<p>A dwarf prospector headed for @UUID[JournalEntry.` + idPhandalin + `].</p>`,
			"value":  `<p>He found Wave Echo Cave.</p>`,
		},
		"alignment": "Neutral Good",
		"type":      obj{"value": "humanoid"},
	}})
	gundren["_stats"] = obj{"compendiumSource": "Compendium.lmop.actors.Actor." + idGundren}

	docs := docFiles(t,
		folder("fCoast0000000001", "Sword Coast", ""),
		folder("fTowns0000000001", "Towns & Villages", "fCoast0000000001"),
		folder("fNpcs00000000001", "NSCs", "fCoast0000000001"),
		phandalin,
		sildar,
		journal(idEmpty, "Blank page", fvtt.OwnershipObserver),
		journal(idMill, "Old Mill", fvtt.OwnershipObserver),
		journal(idHarbour, "The Harbour", fvtt.OwnershipObserver,
			page("pHarbour00000001", "Harbour", `<p>Ships from @Scene[`+idTown+`] dock here.</p>`)),
		gundren,
		// A player's character: the GM who made it and the player hold it.
		owned(actor(idAkra, "Akra", "character", fvtt.OwnershipNone, obj{"details": obj{
			"biography": obj{"value": `<p>A dragonborn cleric.</p>`, "public": ""},
		}}), "gmUser0000000001", "player0000000001"),
		actor(idWagon, "Supply Wagon", "vehicle", fvtt.OwnershipNone, obj{"details": obj{
			"biography": obj{"value": `<p>Four wheels.</p>`},
		}}),
		actor(idOoze, "Gray Ooze", "npc", fvtt.OwnershipNone, obj{"details": obj{
			"biography": obj{"value": "", "public": ""}, "alignment": "Unaligned",
		}}),
		actor(idBarkeep, "Barkeep", "npc", fvtt.OwnershipNone, obj{"details": obj{
			"publicNotes":  `<p>Pours a fair pint.</p>`,
			"privateNotes": `<p>Spies for the Redbrands.</p>`,
			"blurb":        "Innkeeper of the Stonehill",
		}}),
		func() obj {
			s := scene(idTown, "Phandalin Town", "worlds/w/maps/town.png", fvtt.OwnershipObserver,
				note("nMill00000000001", idPhandalin, "Town square", 2150, 1300),
				note("nDocks0000000001", "", "Docks", 3000, 2300),
				note("nFar000000000001", "", "Beyond the edge", 100, 100),
				note("nTwice00000000001", idPhandalin, "Again", 2500, 1500),
				note("nMillPin00000001", idMill, "", 5000, 3800),
				note("nNothing00000001", "jMissing00000001", "", 2000, 2000),
			)
			s["journal"] = idHarbour
			return s
		}(),
		scene(idVoid, "Empty Scene", "", fvtt.OwnershipObserver),
		scene(idFilm, "Animated Scene", "worlds/w/maps/loop.webm", fvtt.OwnershipObserver),
		scene(idCave, "Cave", "worlds/w/maps/not-uploaded.webp", fvtt.OwnershipNone,
			note("nCave00000000001", idSildar, "", 1000, 800)),
		scene(idTower, "Tower", "worlds/w/maps/tower.jpg", fvtt.OwnershipObserver),
	)
	docs = append(docs,
		file{name: "world.json", data: []byte(`{"id":"w","title":"Lost Mine","system":"dnd5e","coreVersion":"13.351"}`)},
		file{name: "w/maps/town.png", data: pngBytes},
		file{name: "w/maps/loop.webm", data: webmBytes},
		file{name: "w/maps/tower.jpg", data: jpegBytes},
		file{name: "w/notes.json", data: []byte(`{"hello":"world"}`)},
	)
	return readWorld(t, docs...)
}

func findNode(t testing.TB, b *bundle.Bundle, ref string) bundle.Node {
	t.Helper()
	for _, n := range b.Campaign.Nodes {
		if n.ID == ref {
			return n
		}
	}
	t.Fatalf("no node %q in bundle; have %v", ref, nodeRefs(b))
	return bundle.Node{}
}

func hasNode(b *bundle.Bundle, ref string) bool {
	return slices.Contains(nodeRefs(b), ref)
}

func nodeRefs(b *bundle.Bundle) []string {
	refs := make([]string, len(b.Campaign.Nodes))
	for i, n := range b.Campaign.Nodes {
		refs[i] = n.ID
	}
	return refs
}

func findMap(t testing.TB, b *bundle.Bundle, ref string) bundle.Map {
	t.Helper()
	for _, m := range b.Campaign.Maps {
		if m.ID == ref {
			return m
		}
	}
	t.Fatalf("no map %q in bundle", ref)
	return bundle.Map{}
}

func noticeCount(notices []bundle.Notice, code string) int {
	for _, n := range notices {
		if n.Code == code {
			return n.Count
		}
	}
	return 0
}

var (
	nodeTypes   = []string{"character", "npc", "location", "faction", "item", "plot_thread", "note"}
	imageTypes  = []string{"image/png", "image/jpeg", "image/webp", "image/gif"}
	noticeCodes = []string{
		"foundry_pages_skipped", "foundry_journals_empty", "foundry_actors_skipped", "foundry_actors_no_bio",
		"foundry_scenes_skipped", "foundry_images_missing", "foundry_images_unsupported",
		"foundry_images_over_budget", "foundry_pins_dropped", "foundry_pins_approximate",
		"foundry_text_truncated", "foundry_module_content", "foundry_files_ignored", "foundry_links_dropped",
		"foundry_ownership_missing", "foundry_yaml_skipped", "foundry_documents_dropped", "foundry_notes_private",
		"foundry_legacy_db_unverified",
	}
)

// checkBundle asserts everything the bundle importer or the database would
// refuse (bundle-format briefing §6) and every cap the converter promises, so
// a bundle that passes imports. It returns the encoded bundle.
func checkBundle(t testing.TB, b *bundle.Bundle, notices []bundle.Notice) []byte {
	t.Helper()
	if b.FormatVersion != bundle.FormatVersion {
		t.Errorf("format version = %d", b.FormatVersion)
	}
	if !b.ExportedAt.IsZero() {
		t.Errorf("ExportedAt = %v, want zero", b.ExportedAt)
	}
	camp := b.Campaign
	checkLine(t, "campaign name", camp.Name, 200)
	if camp.Language != "en" {
		t.Errorf("language = %q", camp.Language)
	}
	if len(camp.Agents) != 0 || len(camp.Characters) != 0 || len(camp.Boards) != 0 || camp.History != nil {
		t.Errorf("bundle carries agents, characters, boards or history")
	}
	if len(camp.Nodes) > 2000 {
		t.Errorf("%d nodes", len(camp.Nodes))
	}
	if len(camp.Maps) > 200 {
		t.Errorf("%d maps", len(camp.Maps))
	}
	if text := bundleText(b); text > foundry.MaxTextBytes {
		t.Errorf("the bundle carries %d bytes of text, over %d", text, foundry.MaxTextBytes)
	}

	nodes := map[string]bundle.Node{}
	for _, n := range camp.Nodes {
		if _, dup := nodes[n.ID]; dup || n.ID == "" {
			t.Errorf("duplicate or empty node ref %q", n.ID)
		}
		nodes[n.ID] = n
		if !slices.Contains(nodeTypes, n.Type) {
			t.Errorf("node %q: type %q", n.ID, n.Type)
		}
		checkLine(t, "node name", n.Name, 200)
		checkText(t, "node body", n.Body)
		if got := utf8.RuneCountInString(n.Body); got > 100_000 {
			t.Errorf("node %q: body of %d runes", n.ID, got)
		}
		if n.AgentID != "" {
			t.Errorf("node %q links an agent", n.ID)
		}
		if len(n.Aspects) > 50 {
			t.Errorf("node %q: %d aspects", n.ID, len(n.Aspects))
		}
		for _, a := range n.Aspects {
			checkLine(t, "aspect key", a.Key, 60)
			checkText(t, "aspect value", a.Value)
			if got := utf8.RuneCountInString(a.Value); got == 0 || got > 2000 || strings.TrimSpace(a.Value) != a.Value {
				t.Errorf("node %q aspect %q: value of %d runes, or untrimmed", n.ID, a.Key, got)
			}
		}
		if len(n.Tags) > 20 {
			t.Errorf("node %q: %d tags", n.ID, len(n.Tags))
		}
		seen := map[string]bool{}
		for _, tag := range n.Tags {
			checkLine(t, "tag", tag, 40)
			if seen[strings.ToLower(tag)] {
				t.Errorf("node %q: duplicate tag %q", n.ID, tag)
			}
			seen[strings.ToLower(tag)] = true
		}
	}

	type edgeKey struct{ from, to, typ string }
	edges := map[edgeKey]bool{}
	for _, e := range camp.Edges {
		if _, ok := nodes[e.From]; !ok {
			t.Errorf("edge from unknown node %q", e.From)
		}
		if _, ok := nodes[e.To]; !ok {
			t.Errorf("edge to unknown node %q", e.To)
		}
		if e.From == e.To {
			t.Errorf("self edge on %q", e.From)
		}
		if e.Type != "mentioned_in" || e.Note != "" || e.Disposition != 0 {
			t.Errorf("edge %+v: unexpected type or texture", e)
		}
		k := edgeKey{e.From, e.To, e.Type}
		if edges[k] {
			t.Errorf("duplicate edge %+v", e)
		}
		edges[k] = true
	}

	maps := map[string]bundle.Map{}
	for _, m := range camp.Maps {
		if _, dup := maps[m.ID]; dup || m.ID == "" {
			t.Errorf("duplicate or empty map ref %q", m.ID)
		}
		maps[m.ID] = m
	}
	var imageBytes int
	for _, m := range camp.Maps {
		checkLine(t, "map name", m.Name, 200)
		if m.WidthPx <= 0 || m.HeightPx <= 0 {
			t.Errorf("map %q: %dx%d", m.ID, m.WidthPx, m.HeightPx)
		}
		if m.AnchorNodeID != "" {
			if _, ok := nodes[m.AnchorNodeID]; !ok {
				t.Errorf("map %q: unknown anchor %q", m.ID, m.AnchorNodeID)
			}
		}
		if m.ParentMapID != "" {
			if _, ok := maps[m.ParentMapID]; !ok || m.ParentMapID == m.ID {
				t.Errorf("map %q: bad parent %q", m.ID, m.ParentMapID)
			}
			if len(m.Pins) != 0 || m.ImageBase64 == "" {
				t.Errorf("child map %q has pins or no image", m.ID)
			}
			// A level is part of its scene; a public level of a private
			// scene would show players a floor of a place they may not see.
			if m.GMPrivate != maps[m.ParentMapID].GMPrivate {
				t.Errorf("child map %q: private = %v, its parent's = %v", m.ID, m.GMPrivate, maps[m.ParentMapID].GMPrivate)
			}
		}
		if (m.ImageBase64 == "") != (m.ContentType == "") {
			t.Errorf("map %q: image and content type disagree", m.ID)
		}
		if m.ImageBase64 != "" {
			raw, err := base64.StdEncoding.DecodeString(m.ImageBase64)
			if err != nil {
				t.Errorf("map %q: image is not padded standard base64: %v", m.ID, err)
			}
			imageBytes += len(raw)
			if !slices.Contains(imageTypes, m.ContentType) {
				t.Errorf("map %q: content type %q", m.ID, m.ContentType)
			}
		}
		pinned := map[string]bool{}
		for _, p := range m.Pins {
			if _, ok := nodes[p.NodeID]; !ok {
				t.Errorf("map %q: pin on unknown node %q", m.ID, p.NodeID)
			}
			if pinned[p.NodeID] {
				t.Errorf("map %q: two pins on node %q", m.ID, p.NodeID)
			}
			pinned[p.NodeID] = true
			if !(p.X >= 0 && p.X <= 1 && p.Y >= 0 && p.Y <= 1) {
				t.Errorf("map %q: pin at (%v, %v)", m.ID, p.X, p.Y)
			}
			if p.LabelOverride != "" {
				checkLine(t, "pin label", p.LabelOverride, 200)
			}
		}
	}
	if imageBytes > 32<<20 {
		t.Errorf("%d image bytes", imageBytes)
	}

	last := -1
	for _, n := range notices {
		at := slices.Index(noticeCodes, n.Code)
		if at <= last {
			t.Errorf("notice %q is unknown, repeated or out of order", n.Code)
		}
		last = at
		if n.Count <= 0 {
			t.Errorf("notice %q has count %d", n.Code, n.Count)
		}
	}

	// The wire round trip: what the importer decodes is what was converted.
	var buf bytes.Buffer
	if err := bundle.Encode(&buf, b); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	encoded := buf.Bytes()
	back, err := bundle.Decode(bytes.NewReader(encoded))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	want, _ := json.Marshal(b)
	got, _ := json.Marshal(back)
	if !bytes.Equal(want, got) {
		t.Errorf("bundle does not survive Encode/Decode")
	}
	return want
}

// checkLine asserts a one-line field: non-empty, trimmed, within its cap, no
// control characters at all.
func checkLine(t testing.TB, what, s string, maxRunes int) {
	t.Helper()
	if s == "" || strings.TrimSpace(s) != s {
		t.Errorf("%s %q is empty or untrimmed", what, s)
	}
	if n := utf8.RuneCountInString(s); n > maxRunes {
		t.Errorf("%s has %d runes, cap %d", what, n, maxRunes)
	}
	if strings.ContainsFunc(s, unicode.IsControl) {
		t.Errorf("%s %q holds a control character", what, s)
	}
}

// checkText asserts a multi-line field: valid UTF-8 and no control
// character but the newline and the tab (Postgres refuses NUL outright).
func checkText(t testing.TB, what, s string) {
	t.Helper()
	if !utf8.ValidString(s) {
		t.Errorf("%s is not valid UTF-8", what)
	}
	if strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) {
		t.Errorf("%s holds a control character: %q", what, s)
	}
}

package foundry_test

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

// yamlJournal is a journal as `fvtt package unpack --yaml` writes one.
const yamlJournal = "_id: yyyyyyyyyyyyyyyy\n_key: '!journal!yyyyyyyyyyyyyyyy'\nname: From YAML\nownership:\n  default: 0\n" +
	"pages:\n  - _id: pppppppppppppppp\n    name: P\n    type: text\n    text:\n      format: 1\n      content: <p>YAMLONLY the vault code</p>\n"

// TestYAMLSkippedNotice: YAML is not read, and the GM is told how many files
// that was, in either mode and in a count of its own: a YAML file is not one
// of the files "that were not recognised", because the GM can do something
// about it (unpack without --yaml).
func TestYAMLSkippedNotice(t *testing.T) {
	t.Parallel()
	mill := journal(idMill, "Mill", fvtt.OwnershipObserver, page("p", "Mill", "<p>Grinds flour.</p>"))
	archive := zipOf(t,
		file{name: "packs/lore/mill.json", data: jsonOf(t, mill)},
		file{name: "packs/lore/vault.yml", data: []byte(yamlJournal)},
		file{name: "packs/lore/Other.YAML", data: []byte(yamlJournal)},
		file{name: "packs/lore/as-json.yaml", data: jsonOf(t, journal("jjjjjjjjjjjjjjjj", "JSON in YAML", fvtt.OwnershipObserver, page("p", "P", "<p>YAMLONLY too</p>")))},
		file{name: "__MACOSX/packs/lore/._vault.yml", data: []byte("junk")},
		file{name: "packs/lore/notes.json", data: []byte(`{"hello":"world"}`)},
	)
	for name, tc := range map[string]struct {
		uploads       []bundle.Upload
		yaml, ignored int
	}{
		"in a zip":   {[]bundle.Upload{{Filename: "pack.zip", Data: archive}}, 3, 1},
		"loose":      {[]bundle.Upload{{Filename: "mill.json", Data: jsonOf(t, mill)}, {Filename: "vault.yml", Data: []byte(yamlJournal)}, {Filename: "VAULT2.YAML", Data: []byte(yamlJournal)}}, 2, 0},
		"both":       {[]bundle.Upload{{Filename: "pack.zip", Data: archive}, {Filename: "vault.yaml", Data: []byte(yamlJournal)}}, 4, 1},
		"none":       {[]bundle.Upload{{Filename: "mill.json", Data: jsonOf(t, mill)}}, 0, 0},
		"no YAML":    {[]bundle.Upload{{Filename: "mill.json", Data: jsonOf(t, mill)}, {Filename: "notes.json", Data: []byte(`{"hello":"world"}`)}}, 0, 1},
		"text files": {[]bundle.Upload{{Filename: "mill.json", Data: jsonOf(t, mill)}, {Filename: "vault.txt", Data: []byte(yamlJournal)}, {Filename: "vault", Data: []byte(yamlJournal)}}, 0, 0},
	} {
		for _, vis := range []string{"foundry", "open"} {
			b, notices, err := foundry.ConvertUpload(context.Background(), tc.uploads, map[string]string{"visibility": vis})
			if err != nil {
				t.Fatalf("%s (%s): %v", name, vis, err)
			}
			encoded := string(checkBundle(t, b, notices))
			if got := noticeCount(notices, "foundry_yaml_skipped"); got != tc.yaml {
				t.Errorf("%s (%s): foundry_yaml_skipped = %d, want %d (notices %+v)", name, vis, got, tc.yaml, notices)
			}
			if got := noticeCount(notices, "foundry_files_ignored"); got != tc.ignored {
				t.Errorf("%s (%s): foundry_files_ignored = %d, want %d: a YAML file has a count of its own", name, vis, got, tc.ignored)
			}
			if len(b.Campaign.Nodes) != 1 || strings.Contains(encoded, "YAMLONLY") {
				t.Errorf("%s (%s): %d entries; YAML was read", name, vis, len(b.Campaign.Nodes))
			}
		}
	}

	// The same from a World, as Convert is handed one.
	w := &fvtt.World{Journals: []fvtt.Journal{textJournal("j", "J", "<p>x</p>")}, IgnoredFiles: 5, YAMLFiles: 3}
	_, notices := mustConvert(t, w, foundry.Options{})
	if yaml, ignored := noticeCount(notices, "foundry_yaml_skipped"), noticeCount(notices, "foundry_files_ignored"); yaml != 3 || ignored != 2 {
		t.Errorf("from a World: %d YAML files skipped and %d ignored, want 3 and 2", yaml, ignored)
	}
}

// TestOnlyYAMLRefused: an upload in which no document was found and that
// holds files named as YAML is refused with a code of its own, so that the
// GM is told what to do about it and not that "nothing was found". Without
// such a file the refusal is the plain one, as ever.
func TestOnlyYAMLRefused(t *testing.T) {
	t.Parallel()
	yml := []byte(yamlJournal)
	prefixed := append([]byte("PK\x03\x04 not really the start"), zipOf(t, file{name: "a/vault.yml", data: yml})...)
	var commented bytes.Buffer
	zw := zip.NewWriter(&commented)
	if w, err := zw.Create("vault.yml"); err != nil {
		t.Fatal(err)
	} else if _, err := w.Write(yml); err != nil {
		t.Fatal(err)
	}
	if err := zw.SetComment(strings.Repeat("c", 60_000)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		uploads []bundle.Upload
		want    string
	}{
		"one loose file":           {[]bundle.Upload{{Filename: "vault.yml", Data: yml}}, "foundry_only_yaml"},
		"loose, upper case":        {[]bundle.Upload{{Filename: `C:\packs\VAULT.YAML`, Data: yml}}, "foundry_only_yaml"},
		"a zip of YAML":            {[]bundle.Upload{{Filename: "pack.zip", Data: zipOf(t, file{name: "packs/lore/vault.yml", data: yml}, file{name: "packs/lore/b.yaml", data: yml})}}, "foundry_only_yaml"},
		"a zip of YAML and a map":  {[]bundle.Upload{{Filename: "pack.zip", Data: zipOf(t, file{name: "vault.yml", data: yml}, file{name: "maps/a.png", data: []byte("\x89PNG\r\n\x1a\n")})}}, "foundry_only_yaml"},
		"YAML beside other JSON":   {[]bundle.Upload{{Filename: "vault.yml", Data: yml}, {Filename: "notes.json", Data: []byte(`{"hello":"world"}`)}}, "foundry_only_yaml"},
		"a zip with a comment":     {[]bundle.Upload{{Filename: "pack.zip", Data: commented.Bytes()}}, "foundry_only_yaml"},
		"a zip behind other bytes": {[]bundle.Upload{{Filename: "pack.zip", Data: prefixed}}, "foundry_only_yaml"},
		"JSON under a YAML name":   {[]bundle.Upload{{Filename: "mill.yml", Data: jsonOf(t, journal(idMill, "Mill", 2, page("p", "Mill", "<p>x</p>")))}}, "foundry_only_yaml"},

		"no YAML":                 {[]bundle.Upload{{Filename: "notes.json", Data: []byte(`{"hello":"world"}`)}}, "foundry_empty"},
		"YAML under another name": {[]bundle.Upload{{Filename: "vault.txt", Data: yml}}, "foundry_empty"},
		"a zip without YAML":      {[]bundle.Upload{{Filename: "pack.zip", Data: zipOf(t, file{name: "notes.json", data: []byte(`{"hello":"world"}`)}, file{name: "yml", data: yml}, file{name: "a.yml/b.txt", data: yml})}}, "foundry_empty"},
		"only what macOS adds":    {[]bundle.Upload{{Filename: "pack.zip", Data: zipOf(t, file{name: "__MACOSX/._vault.yml", data: yml}, file{name: "a/._b.yaml", data: yml})}}, "foundry_empty"},
		"a zip named as YAML":     {[]bundle.Upload{{Filename: "pack.yml", Data: zipOf(t, file{name: "notes.json", data: []byte(`{"hello":"world"}`)})}}, "foundry_empty"},
		"an empty zip":            {[]bundle.Upload{{Filename: "pack.zip", Data: zipOf(t)}}, "foundry_empty"},
		"half a zip":              {[]bundle.Upload{{Filename: "pack.zip", Data: commented.Bytes()[:commented.Len()/2]}}, "foundry_empty"},
	} {
		for _, vis := range []string{"foundry", "open"} {
			b, notices, err := foundry.ConvertUpload(context.Background(), tc.uploads, map[string]string{"visibility": vis})
			if uploadCode(err) != tc.want || b != nil || notices != nil {
				t.Errorf("%s (%s): err = %v (bundle %v), want a refusal with the code %s", name, vis, err, b != nil, tc.want)
				continue
			}
			if tc.want == "foundry_only_yaml" && (!strings.Contains(err.Error(), "--yaml") || !strings.Contains(err.Error(), "YAML")) {
				t.Errorf("%s (%s): the refusal does not say what to do: %v", name, vis, err)
			}
		}
	}

	// With a document in the upload it is an import, and the notice says it.
	uploads := []bundle.Upload{{Filename: "vault.yml", Data: yml}, {Filename: "mill.json", Data: jsonOf(t, journal(idMill, "Mill", 2, page("p", "Mill", "<p>x</p>")))}}
	if _, notices, err := foundry.ConvertUpload(context.Background(), uploads, nil); err != nil || noticeCount(notices, "foundry_yaml_skipped") != 1 {
		t.Errorf("a document beside the YAML: err = %v, notices %+v", err, notices)
	}
}

// TestNoteToMissingJournalIsPrivate: a Note that names a journal the world
// does not hold. Foundry shows it to everybody when the journal was deleted
// and to whoever may see the journal when there is one — and there may be
// one, where the import did not look or could not read. So while Foundry's
// visibility is kept such a Note's label is the GM's, its Pin and the
// Location made for it, whatever the reader counted as left out: the count
// was the condition once, and a line over the size cap, a damaged zip beside
// the world and a backup under another name are in no count. Imported open
// it is what it always was, and so is every other Note in either mode.
func TestNoteToMissingJournalIsPrivate(t *testing.T) {
	t.Parallel()
	world := func(ignored, yaml, dropped int) *fvtt.World {
		return &fvtt.World{
			IgnoredFiles: ignored, YAMLFiles: yaml, DroppedDocuments: dropped,
			Journals: []fvtt.Journal{textJournal("jknown", "Known", "<p>x</p>")},
			Scenes: []fvtt.Scene{sceneOf("s1",
				fvtt.Note{ID: "n1", EntryID: "jgone", Text: "The vault", X: 2000, Y: 2000},
				fvtt.Note{ID: "n2", Text: "Free text", X: 2100, Y: 2100},
				fvtt.Note{ID: "n3", EntryID: "jknown", Text: "Label", X: 2200, Y: 2200},
				fvtt.Note{ID: "n4", EntryID: "jgone", X: 2300, Y: 2300})},
		}
	}
	for name, tc := range map[string]struct {
		ignored, yaml, dropped int
		vis                    foundry.Visibility
		private                bool
	}{
		"every file read":           {0, 0, 0, foundry.VisibilityFoundry, true},
		"a file ignored":            {1, 0, 0, foundry.VisibilityFoundry, true},
		"a YAML file skipped":       {1, 1, 0, foundry.VisibilityFoundry, true},
		"YAML counted on its own":   {0, 2, 0, foundry.VisibilityFoundry, true},
		"a document dropped":        {1, 0, 1, foundry.VisibilityFoundry, true},
		"open, every file read":     {0, 0, 0, foundry.VisibilityOpen, false},
		"open, a file ignored":      {1, 0, 0, foundry.VisibilityOpen, false},
		"open, a YAML file skipped": {3, 3, 0, foundry.VisibilityOpen, false},
		"open, a document dropped":  {2, 0, 2, foundry.VisibilityOpen, false},
	} {
		b, notices := mustConvert(t, world(tc.ignored, tc.yaml, tc.dropped), foundry.Options{Visibility: tc.vis})
		m := findMap(t, b, "s:s1")
		if m.GMPrivate || len(m.Pins) != 3 || noticeCount(notices, "foundry_pins_dropped") != 1 {
			t.Fatalf("%s: map private = %v with %d pins (notices %+v)", name, m.GMPrivate, len(m.Pins), notices)
		}
		for _, pin := range m.Pins {
			n := findNode(t, b, pin.NodeID)
			want := tc.private && n.Name == "The vault"
			if pin.GMPrivate != want || n.GMPrivate != want {
				t.Errorf("%s: the Pin to %q: pin private = %v, entry private = %v, want %v", name, n.Name, pin.GMPrivate, n.GMPrivate, want)
			}
		}
		if vault := findNode(t, b, "p:s1:n1"); vault.Name != "The vault" || vault.Type != "location" {
			t.Errorf("%s: the Note's entry = %+v", name, vault)
		}
	}
}

// TestNoteToJournalInYAML is the same through the whole import, as the fifth
// review found it: a public scene with a Note to a journal that players may
// not see, the journal in a YAML file. The label was a public Location with a
// public Pin, because the journal "did not exist".
func TestNoteToJournalInYAML(t *testing.T) {
	t.Parallel()
	const label = "GMF_note_label"
	sc := scene("ssssssssssssssss", "Keep", "", fvtt.OwnershipObserver,
		note("n1", "yyyyyyyyyyyyyyyy", label, 2000, 2000), note("n2", "", "Gate", 2100, 2100))
	files := func(journalAs string, data []byte) []bundle.Upload {
		return []bundle.Upload{{Filename: "world.zip", Data: zipOf(t,
			file{name: "docs/scene.json", data: jsonOf(t, sc)}, file{name: "docs/" + journalAs, data: data})}}
	}
	asJSON := jsonOf(t, journal("yyyyyyyyyyyyyyyy", "From YAML", fvtt.OwnershipNone, page("p", "P", "<p>the vault code</p>")))
	for name, tc := range map[string]struct {
		uploads []bundle.Upload
		vis     string
		// entry is the entry the Pin points at; private what it and the Pin are.
		entry   string
		private bool
	}{
		"the journal in YAML":           {files("vault.yml", []byte(yamlJournal)), "foundry", "p:ssssssssssssssss:n1", true},
		"the journal in a file ignored": {files("vault.json", []byte(`{"_key": "!journal!yyyyyyyyyyyyyyyy", oops`)), "foundry", "p:ssssssssssssssss:n1", true},
		"the journal read":              {files("vault.json", asJSON), "foundry", "j:yyyyyyyyyyyyyyyy", true},
		// Nothing was left unread, as far as anybody can tell: private all the
		// same. The journal may be in a folder that was not uploaded.
		"no journal and no file unread": {files("other.png", []byte("\x89PNG\r\n\x1a\n")), "foundry", "p:ssssssssssssssss:n1", true},
		"the journal in YAML, open":     {files("vault.yml", []byte(yamlJournal)), "open", "p:ssssssssssssssss:n1", false},
		"no journal and no file, open":  {files("other.png", []byte("\x89PNG\r\n\x1a\n")), "open", "p:ssssssssssssssss:n1", false},
	} {
		b, notices, err := foundry.ConvertUpload(context.Background(), tc.uploads, map[string]string{"visibility": tc.vis})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		checkBundle(t, b, notices)
		m := findMap(t, b, "s:ssssssssssssssss")
		if m.GMPrivate || len(m.Pins) != 2 {
			t.Fatalf("%s: map private = %v with %d pins", name, m.GMPrivate, len(m.Pins))
		}
		i := slices.IndexFunc(m.Pins, func(p bundle.Pin) bool { return p.NodeID == tc.entry })
		if i < 0 {
			t.Fatalf("%s: no Pin to %s: %+v", name, tc.entry, m.Pins)
		}
		if n := findNode(t, b, tc.entry); m.Pins[i].GMPrivate != tc.private || n.GMPrivate != tc.private {
			t.Errorf("%s: pin private = %v, entry private = %v, want %v", name, m.Pins[i].GMPrivate, n.GMPrivate, tc.private)
		}
		// The label is in a private place or nowhere, when it is to be.
		for _, n := range b.Campaign.Nodes {
			if tc.private && !n.GMPrivate && strings.Contains(fmt.Sprint(n.Name, n.Body, n.Tags), label) {
				t.Errorf("%s: the label is in the public entry %s", name, n.ID)
			}
		}
		for _, pin := range m.Pins {
			if tc.private && !pin.GMPrivate && pin.LabelOverride == label {
				t.Errorf("%s: the label is on a public Pin", name)
			}
		}
		// The other Note is nobody's secret in any of them.
		if gate := findNode(t, b, "p:ssssssssssssssss:n2"); gate.GMPrivate {
			t.Errorf("%s: the free-text Note is private", name)
		}
	}
}

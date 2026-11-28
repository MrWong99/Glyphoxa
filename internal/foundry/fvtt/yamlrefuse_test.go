package fvtt

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf16"
)

// What the reader refuses of YAML rather than trying to price it: directives
// and aliases, neither of which Foundry's tools write. The fourth review
// made 3 GiB of heap out of a 722-byte upload with one %TAG directive, and
// 21 minutes of CPU out of 741 bytes with aliases to aliases.

const yamlJournal = "name: Y\n_id: y\npages: []\n"

// readYAML reads text as the upload's only file, j.yml.
func readYAML(text string) (*World, error) {
	return Read([]File{{Name: "j.yml", Data: []byte(text)}})
}

func utf16Text(s string, order binary.AppendByteOrder) string {
	out := []byte{}
	for _, u := range utf16.Encode([]rune("\ufeff" + s)) {
		out = order.AppendUint16(out, u)
	}
	return string(out)
}

// TestYAMLDirectivesAreRefused: a YAML text with a directive anywhere in it
// is ignored before yaml.v3 sees it, however the directive is dressed.
func TestYAMLDirectivesAreRefused(t *testing.T) {
	t.Parallel()
	const tag = "%TAG !a! tag:example.com,2000:\n"
	refused := map[string]string{
		"a tag directive":             tag + "---\n" + yamlJournal,
		"a version directive":         "%YAML 1.1\n---\n" + yamlJournal,
		"both":                        "%YAML 1.1\n" + tag + "---\n" + yamlJournal,
		"a directive of no known use": "%FOO bar\n---\n" + yamlJournal,
		"after a byte order mark":     "\ufeff" + tag + "---\n" + yamlJournal,
		"after two byte order marks":  "\ufeff\ufeff" + tag + "---\n" + yamlJournal,
		"after a comment":             "# c\n" + tag + "---\n" + yamlJournal,
		"after blank lines":           "\n\n \n" + tag + "---\n" + yamlJournal,
		"with CRLF line ends":         strings.ReplaceAll("# c\n"+tag+"---\n"+yamlJournal, "\n", "\r\n"),
		"with CR line ends":           strings.ReplaceAll("# c\n"+tag+"---\n"+yamlJournal, "\n", "\r"),
		"after a next-line character": "# c\u0085" + tag + "---\n" + yamlJournal,
		"after a line separator":      "# c\u2028" + tag + "---\n" + yamlJournal,
		"after a paragraph separator": "# c\u2029" + tag + "---\n" + yamlJournal,
		"after a mark inside":         "# c\n\ufeff" + tag + "---\n" + yamlJournal,
		"before a second document":    yamlJournal + "...\n" + tag + "---\nname: Z\npages: []\n",
		"after an explicit start":     "---\n" + yamlJournal + "...\n" + tag + "---\nname: Z\npages: []\n",
		"between two starts":          "---\n" + yamlJournal + "---\n" + tag + "---\n",
		// yaml.v3 reads UTF-16 as well, and there no byte is where a test
		// on bytes looks for it: nothing but UTF-8 is YAML here.
		"in UTF-16, little-endian": utf16Text(tag+"---\n"+yamlJournal, binary.LittleEndian),
		"in UTF-16, big-endian":    utf16Text(tag+"---\n"+yamlJournal, binary.BigEndian),
		"UTF-16 without directive": utf16Text(yamlJournal, binary.LittleEndian),
	}
	for name, text := range refused {
		if w, err := readYAML(text); !errors.Is(err, ErrNoDocuments) {
			t.Errorf("%s: err = %v (world %v), want the file ignored", name, err, w != nil)
		}
	}
	// A percent sign that is no directive costs a document nothing.
	kept := map[string]string{
		"in a block scalar": "name: Y\n_id: y\npages:\n  - name: P\n    text:\n      content: |-\n        %d of them\n        100%\n",
		"in a name":         "name: 100% Y\n_id: y\npages: []\nfolder: '%TAG'\n",
		"in a quoted text":  "name: Y\n_id: y\npages: []\nzz: \"a\n  %TAG !a! b\"\n",
		"after a mark":      "\ufeff" + yamlJournal,
	}
	for name, text := range kept {
		if w, err := readYAML(text); err != nil || len(w.Journals) != 1 || w.Journals[0].ID != "y" {
			t.Errorf("%s: err = %v, want the journal read", name, err)
		}
	}
	if w, _ := readYAML(kept["in a block scalar"]); w != nil && len(w.Journals) == 1 {
		if got := w.Journals[0].Pages[0].HTML; got != "%d of them\n100%" {
			t.Errorf("block scalar with percent lines = %q", got)
		}
	}
}

// tagPrefixBomb is the review's document, scaled: one %TAG directive whose
// prefix yaml.v3 copies onto every node tagged with its handle.
func tagPrefixBomb(prefix, size int) []byte {
	head := "%TAG !a! !" + strings.Repeat("x", prefix) + "\n---\nname: x\npages: []\nzz:\n"
	return []byte(head + strings.Repeat("- !a!b\n", (size-len(head))/7))
}

// TestYAMLTagPrefixIsNotMultiplied: 256 KiB with a 4000-byte prefix made
// 180 MiB, and with a 131,000-byte one 3 GiB. Now it costs a scan.
func TestYAMLTagPrefixIsNotMultiplied(t *testing.T) {
	for _, prefix := range []int{4000, 131_000} {
		doc := tagPrefixBomb(prefix, int(defaultLimits().yaml)-4)
		var err error
		got := allocated(func() { _, err = Read([]File{{Name: "j.yml", Data: doc}}) })
		if !errors.Is(err, ErrNoDocuments) {
			t.Errorf("prefix %d: err = %v, want the file ignored", prefix, err)
		}
		t.Logf("prefix %d: %d bytes of YAML allocated %.2f MiB", prefix, len(doc), float64(got)/mib)
		if got > 2*mib {
			t.Errorf("prefix %d: the Read allocated %.1f MiB, want the document never parsed", prefix, float64(got)/mib)
		}
	}
}

// aliasFan is the review's first alias document: a mapping of keys nothing
// reads, named three times by a page, the page n times by a list, the list
// by m journals. Every path to the mapping was a walk over all of it.
func aliasFan(keys, n, m int) string {
	return "name: x\nzz: &b\n" + strings.Repeat(" a:\n", keys) + "yy: &g {text: *b, image: *b, title: *b}\npp: &p\n" + strings.Repeat("- *g\n", n) +
		"jj: &j {name: j, pages: *p}\njournal:\n" + strings.Repeat("- *j\n", m) + "actors: []\nscenes: []\n"
}

// TestYAMLAliasesAreRefused: a document with an alias anywhere in it is
// ignored as a whole; nothing follows one.
func TestYAMLAliasesAreRefused(t *testing.T) {
	t.Parallel()
	refused := map[string]string{
		"in a member the model reads": "name: Y\n_id: &i y\npages: []\nfolder: *i\n",
		"in a member nothing reads":   "name: Y\n_id: y\npages: []\nzz: &z [1]\nyy: *z\n",
		"as a key":                    "name: &n Y\n_id: y\npages: []\n*n : 1\n",
		"in a merge":                  "zz: &b {name: Y}\n_id: y\npages: []\n<<: *b\n",
		"between pages":               "name: Y\n_id: y\npages:\n  - {_id: a, text: &t {content: x}}\n  - {_id: b, text: *t}\n",
		"deep inside a flow sequence": "name: Y\n_id: y\npages: []\nzz: &z a\nyy: [[[[[[{a: [*z]}]]]]]]\n",
		"to an empty anchor":          "name: Y\n_id: y\npages: []\nzz: &z\nyy: *z\n",
		"in system data":              "name: A\ntype: npc\nprototypeToken: {name: A}\nzz: &z {a: 1}\nsystem: {details: *z}\n",
		"the review's fan":            aliasFan(2000, 30, 30),
	}
	for name, text := range refused {
		if w, err := readYAML(text); !errors.Is(err, ErrNoDocuments) {
			t.Errorf("%s: err = %v (world %v), want the file ignored", name, err, w != nil)
		}
	}
	// An anchor nothing refers to is harmless, and an asterisk in a text is
	// no alias.
	w, err := readYAML("name: &n Y\n_id: &i y\npages: &p []\nfolder: 'f*'\nzz: a * b\n")
	if err != nil || len(w.Journals) != 1 || w.Journals[0].Name != "Y" || w.Journals[0].Folder != "f*" {
		t.Errorf("anchors without aliases: err = %v, world = %+v", err, w)
	}
	// A merge key is a key like any other: what stands under it is not
	// merged into the document.
	w, err = readYAML("name: Y\n_id: y\npages: []\n<<: {name: Z, folder: f}\n")
	if err != nil || len(w.Journals) != 1 || w.Journals[0].Name != "Y" || w.Journals[0].Folder != "" {
		t.Errorf("inline merge: err = %v, world = %+v", err, w)
	}
	// One file's alias is not the upload's: the documents beside it stay.
	w, err = Read([]File{
		{Name: "a.yml", Data: []byte(refused["in a member nothing reads"])},
		{Name: "b.yml", Data: []byte("name: B\n_id: b\npages: []\n")},
	})
	if err != nil || len(w.Journals) != 1 || w.Journals[0].ID != "b" || w.IgnoredFiles != 1 {
		t.Errorf("an aliased file beside a plain one: err = %v, world = %+v", err, w)
	}
}

// TestYAMLDocumentIsInterruptible: one YAML document used to be one
// uninterruptible step, parse and walk. Now the context is consulted while
// yaml.v3 reads the text and while the tree is walked, and wherever the
// reader is when the context ends, the next thing it does is return.
func TestYAMLDocumentIsInterruptible(t *testing.T) {
	t.Parallel()
	size := int(defaultLimits().yaml)
	fill := func(head, unit string) []byte {
		return []byte(head + strings.Repeat(unit, (size-len(head))/len(unit)))
	}
	docs := map[string][]byte{
		// Dear to parse, nothing to walk.
		"prose": fill("name: Y\npages: []\nzz: ", "lorem ipsum dolor sit amet "),
		// Every element is decoded.
		"kept scalars": fill("name: Y\npages:\n", "- 12e03\n"),
		// Every member is looked at and stepped over.
		"members nothing reads": fill("name: Y\npages: []\n", "aaaaaaaaaa: b\n"),
		"nested members":        fill("name: Y\npages:\n- text:\n", "    a: b\n"),
		"system data":           fill("name: A\ntype: npc\nprototypeToken: {name: A}\nsystem:\n  details:\n", "    - a\n"),
	}
	for name, doc := range docs {
		files := []File{{Name: "j.yml", Data: doc}}
		whole := &gapContext{Context: context.Background()}
		if _, err := ReadContext(whole, files); err != nil {
			t.Errorf("%s: err = %v", name, err)
			continue
		}
		// pollEvery bytes of work between two looks: the parse alone is
		// four of them.
		if whole.asked < 6 {
			t.Errorf("%s: the context was consulted %d times over a %d KiB document, want it consulted inside the parse", name, whole.asked, len(doc)>>10)
			continue
		}
		for n := 0; n < whole.asked; n += max(1, whole.asked/16) {
			ctx := &countdownContext{Context: context.Background(), left: n}
			w, err := ReadContext(ctx, files)
			if !errors.Is(err, context.Canceled) || w != nil {
				t.Fatalf("%s: ended at the %d. look: err = %v (world %v), want context.Canceled and no world", name, n+1, err, w != nil)
			}
			if ctx.after > 1 {
				t.Fatalf("%s: ended at the %d. look: the reader looked %d more times before returning", name, n+1, ctx.after)
			}
		}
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
	// YAML has more spellings of a number; the rule is the same.
	for spelled, want := range map[string]int{
		"1.5": 0, "2.5": 0, ".inf": 0, "-.inf": 0, ".nan": 0, "4": 0, "1e1": 0, "'2'": 0, "~": 0, "2.5e0": 0,
		"2": 2, "2.0": 2, "0x2": 2, "3": 3, "-1": -1, "0b11": 3, "0.2e1": 2,
	} {
		w, err := readYAML(fmt.Sprintf("name: Y\n_id: y\nownership: {default: %s, holder: %s}\npages:\n  - {_id: p, ownership: {default: %s}}\n", spelled, spelled, spelled))
		if err != nil || len(w.Journals) != 1 {
			t.Errorf("YAML level %s: err = %v", spelled, err)
			continue
		}
		j := w.Journals[0]
		if j.Ownership.Default != want || j.Ownership.Users["holder"] != want || j.Pages[0].Ownership.Default != want || !j.Pages[0].Ownership.Known {
			t.Errorf("YAML level %s: journal %+v, page %+v, want level %d", spelled, j.Ownership, j.Pages[0].Ownership, want)
		}
	}
}

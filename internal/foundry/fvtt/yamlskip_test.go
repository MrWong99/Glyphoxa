package fvtt

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// YAML is not read (see isYAMLName). The tests here pin both halves of that:
// a file with a YAML name is never a document, whatever it holds, and
// passing it over costs nothing, whatever it holds.

// yamlNames are the spellings of a YAML name; case does not matter.
var yamlNames = []string{"%s.yml", "%s.yaml", "%s.YML", "%s.Yaml", "%s.yAmL"}

const yamlJournal = "name: Y\n_id: yyyyyyyyyyyyyyyy\npages:\n  - name: P\n    text:\n      content: <p>from YAML</p>\n"

// TestYAMLContentIsNotRead: a document in a YAML file is not imported, loose
// or archived, under packs/ or not, and neither is JSON under a YAML name.
// The file is an ignored one, and it is no asset either.
func TestYAMLContentIsNotRead(t *testing.T) {
	t.Parallel()
	base := File{Name: "base.json", Data: mustJSON(t, journalWithID("base", "Base"))}
	contents := map[string][]byte{
		"a YAML journal":         []byte(yamlJournal),
		"a JSON journal":         mustJSON(t, journalWithID("yyyyyyyyyyyyyyyy", "Y")),
		"a YAML actor":           []byte("name: Akra\ntype: character\nprototypeToken: {name: Akra}\n_id: aaaaaaaaaaaaaaaa\n"),
		"an unpacked compendium": []byte("name: Mill\n_id: mill\npages: []\n_key: '!journal!mill'\n"),
	}
	for what, data := range contents {
		for _, pattern := range yamlNames {
			name := fmt.Sprintf(pattern, "doc")
			uploads := map[string][]File{
				"loose":       {{Name: name, Data: data}},
				"in a folder": {{Name: "export/sub/" + name, Data: data}},
				"zipped":      {{Name: "w.zip", Data: zipOf(t, entry{name, data})}},
				"under packs": {{Name: "w.zip", Data: zipOf(t, entry{"w/packs/lore/_source/" + name, data})}},
				"in a world":  {{Name: "w.zip", Data: zipOf(t, entry{"w/world.json", []byte(`{"title":"W"}`)}, entry{"w/data/" + name, data})}},
			}
			for where, files := range uploads {
				if w, err := Read(files); !errors.Is(err, ErrNoDocuments) {
					t.Errorf("%s as %s, %s: err = %v (world %v), want ErrNoDocuments", what, name, where, err, w != nil)
				}
				w, err := Read(append([]File{base}, files...))
				if err != nil {
					t.Errorf("%s as %s, %s, beside a JSON journal: %v", what, name, where, err)
					continue
				}
				if len(w.Journals) != 1 || w.Journals[0].ID != "base" || len(w.Actors) != 0 {
					t.Errorf("%s as %s, %s: %d journals, %d actors, want only the JSON journal", what, name, where, len(w.Journals), len(w.Actors))
				}
				if w.IgnoredFiles != 1 {
					t.Errorf("%s as %s, %s: %d ignored files, want 1", what, name, where, w.IgnoredFiles)
				}
				for _, src := range []string{name, "export/sub/" + name, "w/packs/lore/_source/" + name, "w/data/" + name} {
					if _, ok := w.Asset(src); ok {
						t.Errorf("%s as %s, %s: served as the asset %q", what, name, where, src)
					}
				}
			}
		}
	}
}

// TestYAMLFilesAreCounted: every file passed over for its YAML name is
// counted, apart from the other ignored files, so that a caller can say what
// to do about it.
func TestYAMLFilesAreCounted(t *testing.T) {
	t.Parallel()
	journal := mustJSON(t, journalWithID("j", "J"))
	w, err := Read([]File{
		{Name: "j.json", Data: journal},
		{Name: "one.yml", Data: []byte(yamlJournal)},
		{Name: "TWO.YAML", Data: nil},
		{Name: "broken.json", Data: []byte("{")},
		{Name: "notes.txt", Data: []byte(yamlJournal)},
		{Name: "yml", Data: []byte(yamlJournal)},
		{Name: "a.yml.bak", Data: []byte(yamlJournal)},
		{Name: "w.zip", Data: zipOf(t,
			entry{"w/packs/lore/_source/three.yml", []byte(yamlJournal)},
			entry{"w/packs/lore/_source/four.Yaml", []byte(yamlJournal)},
			entry{"w/table.json", mustJSON(t, obj{"results": []any{}})},
			// Not a file of the export: macOS's bookkeeping.
			entry{"__MACOSX/w/._three.yml", []byte("\x00\x05\x16\x07")},
			// Counted wherever it lies, in a database directory too.
			entry{"w/data/journal/CURRENT", []byte("MANIFEST-000001\n")},
			entry{"w/data/journal/stray.yml", []byte(yamlJournal)},
			// A directory is no file, whatever it is called.
			entry{"w/dir.yml/", nil},
			entry{"w/dir.yml/five.yml", nil},
		)},
		{Name: "second.zip", Data: zipOf(t, entry{"six.yaml", []byte(yamlJournal)})},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Journals) != 1 {
		t.Errorf("%d journals, want the one JSON journal", len(w.Journals))
	}
	if w.YAMLFiles != 7 {
		t.Errorf("YAMLFiles = %d, want 7 (one, TWO, three, four, stray, five, six)", w.YAMLFiles)
	}
	// The seven, broken.json, table.json and the database that did not open.
	if w.IgnoredFiles != 10 {
		t.Errorf("IgnoredFiles = %d, want 10: every YAML file is an ignored file too", w.IgnoredFiles)
	}
	// An upload without YAML has none.
	if w := readDoc(t, "j.json", journalWithID("j", "J")); w.YAMLFiles != 0 || w.IgnoredFiles != 0 {
		t.Errorf("a lone JSON journal: YAMLFiles = %d, IgnoredFiles = %d", w.YAMLFiles, w.IgnoredFiles)
	}
}

// TestTextIsNotSniffedAsYAML: text that is not JSON is no document under any
// name. A note or an extensionless file beside an export used to be tried
// as YAML; it is an asset like any other file now.
func TestTextIsNotSniffedAsYAML(t *testing.T) {
	t.Parallel()
	base := File{Name: "base.json", Data: mustJSON(t, journalWithID("base", "Base"))}
	for _, name := range []string{"notes.txt", "notes.md", "README", "notes", "map.svg", "page.html", "data.csv"} {
		for what, data := range map[string]string{"a YAML journal": yamlJournal, "a flow mapping": "{name: Y, pages: []}\n"} {
			for where, file := range map[string]File{
				"loose":  {Name: name, Data: []byte(data)},
				"zipped": {Name: "w.zip", Data: zipOf(t, entry{"w/" + name, []byte(data)})},
			} {
				if _, err := Read([]File{file}); !errors.Is(err, ErrNoDocuments) {
					t.Errorf("%s as %s, %s: err = %v, want ErrNoDocuments", what, name, where, err)
				}
				w, err := Read([]File{base, file})
				if err != nil {
					t.Errorf("%s as %s, %s: %v", what, name, where, err)
					continue
				}
				// "{name: Y…" opens like JSON: a loose file of it is counted as
				// a document that did not parse. That is all the sniffing left.
				ignored := 0
				if where == "loose" && strings.HasPrefix(data, "{") {
					ignored = 1
				}
				if len(w.Journals) != 1 || w.YAMLFiles != 0 || w.IgnoredFiles != ignored {
					t.Errorf("%s as %s, %s: %d journals, %d YAML files, %d ignored, want 1, 0 and %d", what, name, where, len(w.Journals), w.YAMLFiles, w.IgnoredFiles, ignored)
				}
				if _, ok := w.Asset("w/" + name); ok != (ignored == 0) {
					t.Errorf("%s as %s, %s: asset found = %v, want %v", what, name, where, ok, ignored == 0)
				}
			}
		}
	}
}

// flowRun is n flow openers with a space before every thousandth, the text
// that made yaml.v3 move its whole token queue for every byte.
func flowRun(n int) string {
	var b strings.Builder
	for i := range n {
		if i%1000 == 0 {
			b.WriteByte(' ')
		}
		b.WriteByte('{')
	}
	return b.String()
}

// yamlAttacks are the YAML texts that, one review after the other, cost the
// reader gigabytes or tens of seconds while it still parsed YAML, each with
// the number of copies its reproduction put into one archive. They are kept
// to show what they cost now.
func yamlAttacks() map[string]struct {
	doc    string
	copies int
} {
	closedRuns := func() string {
		s, left := "zz: [", (120000-16)/3
		for left > 50 {
			n := min(9900, left)
			s += flowRun(n) + strings.Repeat("}", n) + ","
			left -= n + 1
		}
		return s + "]\n"
	}
	laughs := "a: &a [x,x,x,x,x,x,x,x,x]\n"
	for prev, name := 'a', 'b'; name <= 'i'; prev, name = name, name+1 {
		laughs += fmt.Sprintf("%c: &%c [%s*%c]\n", name, name, strings.Repeat(fmt.Sprintf("*%c,", prev), 8), prev)
	}
	const size = 256 << 10
	prefix := "%TAG !a! !" + strings.Repeat("x", 100<<10) + "\n---\nname: x\npages: []\nzz: ["
	return map[string]struct {
		doc    string
		copies int
	}{
		// Round 3: a comment costs yaml.v3 nine hundred bytes.
		"comments": {strings.Repeat(" #\n a: #\n  b #\n #\n\n\n\n\n", size/21), 16},
		// Round 3: nodes by the hundred thousand.
		"node filler": {"name: x\npages: []\nz: [" + strings.Repeat("a,", 1<<20) + "]\n", 2},
		// Round 4: a tag prefix of a hundred kilobytes copied onto every node.
		"tag prefix": {prefix + strings.Repeat("!a!b 1,", (size-len(prefix))/7) + "]\n", 16},
		// Round 4: aliases, to a mapping of many keys and to one long scalar.
		"alias fan":    {"name: x\nzz: &b\n" + strings.Repeat(" a:\n", 30000) + "pages: [" + strings.Repeat("*b,", 10000) + "]\n", 1},
		"alias scalar": {"name: x\nzz: &s 0." + strings.Repeat("0", 200<<10) + "\npages: [" + strings.Repeat("*s,", 15000) + "]\n", 1},
		"alias bomb":   {laughs, 16},
		// Round 5: runs of flow openers, never closed and closed.
		"flow run, unclosed": {"zz: " + flowRun(9998), 418},
		"flow run, closed":   {closedRuns(), 52},
		// And nesting as deep as yaml.v3 goes.
		"deep": {"name: x\npages: []\nzz: " + strings.Repeat("[", 9000) + strings.Repeat("]", 9000) + "\n", 16},
		// A document Foundry's CLI could have written.
		"a real journal": {yamlJournal, 418},
	}
}

// TestYAMLAttackShapesCostNothing: whatever a YAML file holds, passing it
// over inflates nothing and allocates no more than its place in the
// archive's index. Allocation is what is asserted, not time: no byte of the
// file is looked at, so there is nothing for time to be spent on.
//
// Not parallel: it counts the process's allocations.
func TestYAMLAttackShapesCostNothing(t *testing.T) {
	base := mustJSON(t, journalWithID("base", "Base"))
	for name, attack := range yamlAttacks() {
		var entries []entry
		loose := []File{{Name: "base.json", Data: base}}
		for i := range attack.copies {
			yml := fmt.Sprintf(yamlNames[i%len(yamlNames)], fmt.Sprintf("y/y%04d", i))
			entries = append(entries, entry{yml, []byte(attack.doc)})
			loose = append(loose, File{Name: yml, Data: []byte(attack.doc)})
		}
		zipped := []File{{Name: "w.zip", Data: zipOf(t, append(entries, entry{"d/base.json", base})...)}}

		for where, upload := range map[string]struct {
			files []File
			// perFile is what one skipped file may allocate: an archive entry
			// has a record in archive/zip's index and one in the reader's
			// (measured: 600 bytes together); a loose file has nothing.
			perFile uint64
		}{
			"zipped": {zipped, 2 << 10},
			"loose":  {loose, 64},
		} {
			r := newReader(defaultLimits())
			var (
				w   *World
				err error
			)
			spent := allocated(func() {
				if err = r.readAll(upload.files); err == nil {
					w, err = r.finish()
				}
			})
			if err != nil {
				t.Errorf("%s, %s: %v", name, where, err)
				continue
			}
			if len(w.Journals) != 1 || w.YAMLFiles != attack.copies || w.IgnoredFiles != attack.copies {
				t.Errorf("%s, %s: %d journals, %d YAML files, %d ignored, want 1, %d and %d", name, where, len(w.Journals), w.YAMLFiles, w.IgnoredFiles, attack.copies, attack.copies)
			}
			if where == "zipped" && r.inflated != int64(len(base)) {
				t.Errorf("%s, %s: %d bytes inflated, want only the JSON journal's %d", name, where, r.inflated, len(base))
			}
			if used := MaxExpandedBytes - r.left; used != int64(len(base)) {
				t.Errorf("%s, %s: %d bytes of the expansion budget used, want only the JSON journal's %d", name, where, used, len(base))
			}
			// The reader itself and the JSON journal, which in an archive
			// has to be inflated: 8 KiB, and 60 KiB more for a decompressor
			// whenever archive/zip's pool of them has just been emptied by a
			// collection.
			limit := 128<<10 + upload.perFile*uint64(attack.copies)
			t.Logf("%-20s %-6s %4d files of %7d bytes: %7d bytes allocated (bound %d)", name, where, attack.copies, len(attack.doc), spent, limit)
			if spent > limit {
				t.Errorf("%s, %s: %d bytes allocated over %d YAML files of %d bytes, want at most %d: a skipped file costs nothing", name, where, spent, attack.copies, len(attack.doc), limit)
			}
		}
	}
}

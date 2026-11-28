package fvtt

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The tests in this file hold the YAML path to its share of the import's
// contract: no document may cost more than 32 MiB of allocation to parse,
// and all the YAML of one upload together no more than about two seconds.
// yaml.v3 allocates up to 330 bytes per byte of input and takes up to 300 ns
// for it, so both are bounded by how much YAML is parsed at all, not by
// guessing what a given text will cost.

// commentUnit is the review's reproduction: lines that are nearly all
// comments, which the node estimate did not count and yaml.v3 pays 200 bytes
// per byte for.
const commentUnit = " #\n a: #\n  b #\n #\n\n\n\n\n"

func commentDoc(size int) []byte {
	head := "name: x\npages: []\nzz:\n"
	return []byte(head + strings.Repeat(commentUnit, (size-len(head))/len(commentUnit)))
}

// timed reports whether this run can hold a test to a time measured on a
// developer's machine: not under the race detector, and not on a shared CI
// runner, which is several times slower and busy. There the times are only
// logged.
func timed() bool { return !raceEnabled && os.Getenv("CI") == "" }

// allocated runs fn and returns the bytes it allocated, garbage included.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// deflated builds a zip whose entries are compressed, which helpers_test's
// zipOf also does; this one takes generated names.
func deflated(t testing.TB, n int, name func(i int) string, data []byte, more ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name string, data []byte) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	for i := range n {
		add(name(i), data)
	}
	for _, e := range more {
		add(e.name, e.data)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestYAMLCommentDocumentIsBounded: one document of comments, at the size the
// reader used to admit (2 MiB, 437 MiB allocated) and at sizes around the
// cap it has now. Whatever the reader does with it, it may not spend more
// than a document's share on it.
func TestYAMLCommentDocumentIsBounded(t *testing.T) {
	journal := File{Name: "j.json", Data: mustJSON(t, journalWithID("j", "J"))}
	for _, size := range []int{2*mib - 200, mib, 256<<10 - 200, 128 << 10, 64 << 10} {
		doc := commentDoc(size)
		var (
			w   *World
			err error
		)
		got := allocated(func() { w, err = Read([]File{{Name: "y.yml", Data: doc}, journal}) })
		if err != nil || len(w.Journals) < 1 {
			t.Fatalf("%d bytes of comments: err = %v", size, err)
		}
		t.Logf("%d bytes of comments: %.1f MiB allocated, %d journals read", size, float64(got)/mib, len(w.Journals))
		if got > 32*mib {
			t.Errorf("%d bytes of comments: %.1f MiB allocated, want at most 32 MiB", size, float64(got)/mib)
		}
	}
}

// TestYAMLCommentUploadIsBounded is the upload the review broke the contract
// with: an archive of comment documents, each as large as the reader used to
// admit. It took 15 s and half a gigabyte.
func TestYAMLCommentUploadIsBounded(t *testing.T) {
	docs := 12
	if fullScale() {
		docs = 120
	}
	data := deflated(t, docs, func(i int) string { return fmt.Sprintf("y/y%03d.yml", i) }, commentDoc(2*mib-200),
		entry{"j.json", mustJSON(t, journalWithID("j", "J"))})
	var err error
	start := time.Now()
	peak := peakHeap(t, func() { _, err = Read([]File{{Name: "w.zip", Data: data}}) })
	took := time.Since(start)
	if err != nil && !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
	t.Logf("%d comment documents: err = %v, %v", docs, err, took)
	checkPeak(t, "comment documents", peak, 48)
	if limit := 2 * time.Second; took > limit && timed() {
		t.Errorf("%d comment documents took %v, want under %v", docs, took, limit)
	}
}

// TestYAMLUploadTotalIsRefusedEarly: documents that each pass on their own
// but together hold more YAML than one upload may. The refusal has to come
// from the sizes the archive declares, before the first one is parsed.
func TestYAMLUploadTotalIsRefusedEarly(t *testing.T) {
	// Text-heavy, so that neither cap on one document objects.
	doc := []byte("name: Y\npages:\n  - name: P\n    text:\n      content: >-\n        " +
		strings.Repeat("lorem ipsum dolor sit amet ", 200<<10/27) + "\n")
	data := deflated(t, 120, func(i int) string { return fmt.Sprintf("y/y%03d.yml", i) }, doc)
	var err error
	start := time.Now()
	got := allocated(func() { _, err = Read([]File{{Name: "w.zip", Data: data}}) })
	took := time.Since(start)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("120 documents of 200 KiB of YAML: err = %v, want ErrTooLarge", err)
	}
	t.Logf("refused after %v and %.1f MiB allocated", took, float64(got)/mib)
	if got > 4*mib {
		t.Errorf("the refusal allocated %.1f MiB, want it made before anything is parsed", float64(got)/mib)
	}
}

// yamlUnit is one adversarial text: a head, then a unit repeated to the size
// wanted.
type yamlUnit struct{ head, unit string }

// yamlWorstCases is the corpus the YAML caps were set against: every
// construct of the language that makes yaml.v3 work, repeated. The first
// ones are the most expensive found, by hand and by a random search over
// the tokens of the language (FVTT_FULL_SCALE repeats that search).
var yamlWorstCases = []yamlUnit{
	// Comments, in every place one can stand.
	{"zz: ", "#\n? "},
	{"", "\n- #"},
	{"zz: ", "#\n- "},
	{"zz: ", "#\na: "},
	{"name: x\n", " #\n?:"},
	{"zz:\n", "? #>\n"},
	{"zz:\n", commentUnit},
	{"", "a: b #\n"},
	{"", "a:\tb\t#\n"},
	{"", "a: b #\n\n\n\n"},
	{"", "a:\n#\n  b\n"},
	{"", "a:\n b:\n  c:\n   d: #\n#\n\n"},
	{"zz: [\n", " a, #\n"},
	{"zz: {\n", " a: b, #\n"},
	{"zz: {", "~a,#\n"},
	{"zz: [\n", "#\n"},
	{"", "#\n"},
	{"zz:\n", " #\n"},
	{"", "# " + strings.Repeat("c", 200) + "\n"},
	{"", "- a #\n"},
	{"", "#\n- a\n"},
	{"", "- a\n#\n\n"},
	// Nodes: mappings, sequences, complex keys, flow collections.
	{"", "?\n"},
	{"zz:\n", "\n? ?"},
	{"", "a:\n"},
	{"", "a: b\n"},
	{"", "a: b\r\n"},
	{"", ": \n"},
	{"", "? a\n: b\n"},
	{"", "? - a\n: - b\n"},
	{"", "- a\n"},
	{"", "-\n"},
	{"", "- - - - a\n"},
	{"", "- a: b\n  c: d\n"},
	{"zz:\n", "- a: b\n"},
	{"zz: [", "a,"},
	{"zz: [", "[],"},
	{"zz: [", "{},"},
	{"zz: [", ","},
	{"zz: {", "a: b,"},
	{"zz: {", "-,"},
	{"zz: {", "~,"},
	{"zz: [", "\t a,{1"},
	// Nesting, closed and left open.
	{"", "z: " + strings.Repeat("[", 9000) + strings.Repeat("]", 9000) + "\n"},
	{"", "z: " + strings.Repeat("[", 1000) + strings.Repeat("]", 1000) + "\n"},
	{"", "z: " + strings.Repeat("{a: ", 9000) + strings.Repeat("}", 9000) + "\n"},
	{"zz: ", "["},
	{"zz: ", "{a: "},
	{"", "- "},
	{"", "-: ["},
	// Tags, anchors, aliases, merges.
	{"", " !!str a: !!str b    \n"},
	{"", "- !a b\n"},
	{"", "- !<" + strings.Repeat("t", 100) + "> b\n"},
	{"", " &aaaaaa a: &bbbbb b\n"},
	{"", "- &a b\n"},
	{"", "&a a: &a\n"},
	{"x: &a b\nzz:\n", "- *a\n"},
	{"x: &a b\nzz: [", "*a,"},
	{"x: &a {b: c}\nzz:\n", "- <<: *a\n"},
	// Scalars: plain, quoted, block.
	{"zz: ", "a b\n  "},
	{"zz: ", "word "},
	{"zz: ", "b"},
	{"zz: ", "\U00020000"},
	{"zz: ", "\u00a0 "},
	{"zz: ", "::"},
	{"zz: ", "--"},
	{"zz: \"", "\\n"},
	{"zz: \"", "\\U0001F600"},
	{"zz: \"", "a\n  "},
	{"zz: '", "''"},
	{"zz: |\n", "  a\n"},
	{"zz: |\n  a\n", "\n"},
	{"zz: >\n", "  a\n"},
	{"", "a: |\n  b\n"},
	{"a: b\n", "\n"},
	{"a: b\n", " \n"},
	// What the reader decodes: numbers, which cost a decoder each, and the
	// scalars that are long to resolve. (The fifth review's search.)
	{"name: x\npages:\n", "- 1e5\n"},
	{"name: x\npages:\n", "- 1.\n"},
	{"name: x\nactors:\n", "- +.5\n"},
	{"name: x\npages:\n", "- {_id: a}\n"},
	{"name: x\nownership:\n", " a: 1\n"},
	{"name: x\nsystem:\n details:\n", "  - a\n"},
	{"name: x\npages:\n", "- 0." + strings.Repeat("0", 250_000) + "1\n"},
	{"name: x\npages:\n", "- " + strings.Repeat("9", 250_000) + "\n"},
	{"name: x\npages:\n", "- 0x" + strings.Repeat("f", 20_000) + "\n"},
	{"name: x\npages:\n", "- " + strings.Repeat("1_", 10_000) + "\n"},
	{"name: x\npages:\n", "- 2001-01-01T10:10:10." + strings.Repeat("1", 20_000) + "Z\n"},
	{"name: x\npages:\n", "- !!binary " + strings.Repeat("AAAA", 60_000) + "\n"},
	{"name: x\npages:\n", "- !!float " + strings.Repeat("9", 20_000) + "\n"},
	{"name: x\npages:\n", "- !<" + strings.Repeat("t", 20_000) + "> b\n"},
	{"name: x\npages:\n", "- &" + strings.Repeat("a", 1000) + " b\n"},
	{"name: x\nownership:\n", "- " + strings.Repeat("? ", 9000) + "a\n"},
	{"name: x\nnotes:\n", "- " + strings.Repeat("[", 9000) + strings.Repeat("]", 9000) + "\n"},
	// Streams of documents and directives.
	{"", "---\na\n"},
	{"", "---\n"},
	{"", "a\n...\n"},
	{"", "%YAML 1.1\n---\na\n...\n"},
}

// build repeats the unit to size bytes.
func (u yamlUnit) build(size int) []byte {
	return []byte(u.head + strings.Repeat(u.unit, max(1, (size-len(u.head))/len(u.unit))))
}

// admitted returns the largest text of u that both caps on one document let
// through: the size cap, or as many units as the estimate allows.
func (u yamlUnit) admitted(lim limits) []byte {
	doc := u.build(int(lim.yaml))
	if est := yamlNodeEstimate(doc); est > lim.yamlNodes {
		// The estimate is linear in the units; a little under the limit, to
		// allow for the head.
		doc = u.build(int(int64(len(doc)) * int64(lim.yamlNodes-64) / int64(est)))
	}
	if int64(len(doc)) > lim.yaml {
		doc = doc[:lim.yaml]
	}
	return doc
}

// yamlCost parses doc the way the reader does, under limits that let
// anything through, and returns what that allocated and how long it took:
// the cost of yaml.v3 on the text, unlimited. The time is the smaller of
// the clock's and the process's CPU time. Either alone misleads: the clock
// on a busy machine, the CPU time when the collector's idle workers fill
// every core for the length of a collection.
func yamlCost(doc []byte) (alloc uint64, took time.Duration) {
	lim := defaultLimits()
	lim.yaml, lim.yamlNodes, lim.yamlTotal, lim.decoded = 1<<40, 1<<40, 1<<40, 1<<40
	r := newReader(lim)
	cpu, start := cpuTime(), time.Now()
	alloc = allocated(func() { _, _, _ = r.decodeYAML(doc, rootShape, &r.yamlLeft) })
	return alloc, min(time.Since(start), cpuTime()-cpu)
}

// TestYAMLWorstCases is the measurement the YAML caps rest on. For every
// text of the corpus, the largest version of it that the caps on one
// document admit must cost no more than 32 MiB of allocation, and the caps
// together with the caps on the upload must keep the time yaml.v3 can be
// made to take under two seconds.
func TestYAMLWorstCases(t *testing.T) {
	lim := defaultLimits()
	cases := yamlWorstCases
	if raceEnabled && !fullScale() {
		cases = cases[:8] // the race detector makes each one a second
	}
	if fullScale() {
		cases = append(cases[:len(cases):len(cases)], randomYAMLUnits(3000)...)
	}
	var (
		worstAlloc  uint64
		worstNS     float64
		worstByCap  float64
		allocAt, at yamlUnit
	)
	for _, u := range cases {
		doc := u.admitted(lim)
		if int64(len(doc)) > lim.yaml || yamlNodeEstimate(doc) > lim.yamlNodes {
			t.Fatalf("fixture %q is not admitted", u.unit)
		}
		alloc, took := yamlCost(doc)
		if alloc > worstAlloc {
			worstAlloc, allocAt = alloc, u
		}
		if alloc > 32*mib {
			t.Errorf("head %q unit %q: %d bytes admitted allocate %.1f MiB, want at most 32 MiB", u.head, u.unit, len(doc), float64(alloc)/mib)
		}
		// Too small a text measures the parser's start, not its pace.
		if len(doc) >= 16<<10 && took.Nanoseconds() > int64(worstNS*float64(len(doc))) {
			// A new worst is measured some more and the best taken: a
			// collection or a busy machine is not the parser's pace.
			for range 4 {
				_, again := yamlCost(doc)
				took = min(took, again)
			}
			if ns := float64(took.Nanoseconds()) / float64(len(doc)); ns > worstNS {
				worstNS, at = ns, u
			}
		}
		// What the size cap alone would let this text cost: the bound that
		// holds whatever the estimate misses.
		if full := u.build(int(lim.yaml)); len(full) > len(doc) && !raceEnabled {
			alloc, _ := yamlCost(full[:min(len(full), int(lim.yaml))])
			worstByCap = max(worstByCap, float64(alloc)/mib)
		}
	}
	total := time.Duration(worstNS * float64(lim.yamlTotal+lim.yamlSniffed))
	t.Logf("%d texts: worst admitted document allocates %.1f MiB (head %q unit %q)", len(cases), float64(worstAlloc)/mib, allocAt.head, allocAt.unit)
	t.Logf("worst pace %.0f ns per byte (head %q unit %q): %d MiB of YAML take %v", worstNS, at.head, at.unit, (lim.yamlTotal+lim.yamlSniffed)>>20, total)
	t.Logf("by the size cap alone, a document costs at most %.1f MiB", worstByCap)
	if total > 2*time.Second && timed() {
		t.Errorf("an upload's YAML can take %v, want at most 2s", total)
	}
	if worstByCap > 96 {
		t.Errorf("a document the estimate misjudged could cost %.1f MiB, want under 96", worstByCap)
	}
}

// randomYAMLUnits makes n units out of the tokens of the language, the same
// ones on every run.
func randomYAMLUnits(n int) []yamlUnit {
	tokens := []string{"a", "a", ":", ": ", " ", " ", "\n", "\n", "#", " #", "-", "- ", "?", "? ", "[", "]", "{", "}", ",",
		"&a ", "*a", "!t ", "!!str ", "|\n", ">\n", "'", "\"", "\t", "\r\n", "\n  ", "\n ", "<<", "~", "1", "...", "---\n", "%"}
	heads := []string{"", "zz:\n", "zz: [", "zz: {", "zz: ", "name: x\n"}
	seed := uint64(88172645463325252)
	next := func(n int) int {
		seed ^= seed << 13
		seed ^= seed >> 7
		seed ^= seed << 17
		return int(seed % uint64(n))
	}
	units := make([]yamlUnit, n)
	for i := range units {
		var sb strings.Builder
		for range 1 + next(8) {
			sb.WriteString(tokens[next(len(tokens))])
		}
		units[i] = yamlUnit{heads[next(len(heads))], sb.String()}
	}
	return units
}

// TestYAMLBudgets pins the arithmetic of the caps on an upload's YAML: what
// counts, what does not, and that too much is refused before anything is
// inflated or parsed.
func TestYAMLBudgets(t *testing.T) {
	t.Parallel()
	lim := smallLimits() // yaml 8 KiB, yamlTotal 32 KiB, yamlSniffed 16 KiB
	lim.expanded, lim.decoded = 1<<20, 1<<20
	doc := func(id string, size int) []byte {
		head := "_id: " + id + "\nname: Y\npages:\n  - name: P\n    text:\n      content: >-\n        "
		return []byte(head + strings.Repeat("lorem ipsum dolor sit amet ", (size-len(head))/27) + "\n")
	}
	docs := func(n, size int, pattern string) []entry {
		entries := make([]entry, n)
		for i := range entries {
			entries[i] = entry{fmt.Sprintf(pattern, i), doc(fmt.Sprintf("y%d", i), size)}
		}
		return entries
	}
	loose := func(entries []entry) []File {
		files := make([]File, len(entries))
		for i, e := range entries {
			files[i] = File{Name: e.name, Data: e.data}
		}
		return files
	}
	archive := func(entries ...entry) File { return File{Name: "w.zip", Data: zipOf(t, entries...)} }
	journal := File{Name: "j.json", Data: mustJSON(t, journalWithID("j", "J"))}

	cases := []struct {
		name     string
		files    []File
		wantErr  error
		journals int
		// inflated is the most that may have come out of a decompressor.
		inflated int64
		ignored  int
	}{
		{"an archive within the total", []File{archive(docs(4, 7<<10, "y/%d.yml")...)}, nil, 4, 28 << 10, 0},
		{"an archive over the total", []File{journal, archive(docs(5, 7<<10, "y/%d.yaml")...)}, ErrTooLarge, 1, 0, 0},
		// A document over its own cap is not parsed, so it does not count.
		{"documents over their own cap", []File{archive(append(docs(4, 7<<10, "y/%d.yml"), docs(3, 9<<10, "big/%d.yml")...)...)}, nil, 4, 28 << 10, 3},
		// The total is the Read's, not an archive's or a file's.
		{"two archives over the total", []File{archive(docs(3, 7<<10, "y/%d.yml")...), archive(docs(3, 7<<10, "z/%d.yml")...)}, ErrTooLarge, 3, 21 << 10, 0},
		{"loose files within the total", loose(docs(4, 7<<10, "%d.yml")), nil, 4, 0, 0},
		{"loose files over the total", append([]File{journal}, loose(docs(5, 7<<10, "%d.yml"))...), ErrTooLarge, 0, 0, 0},
		{"loose files and an archive over the total", append(loose(docs(2, 7<<10, "%d.yaml")), archive(docs(3, 7<<10, "y/%d.yml")...)), ErrTooLarge, 2, 0, 0},
		// Text that only might be YAML is parsed while its own budget lasts
		// (two of 7 KiB in 16), is an asset after that, and takes nothing
		// from the documents that say they are YAML.
		{"sniffed text beside an export", append(loose(docs(5, 7<<10, "note%d.txt")), archive(docs(4, 7<<10, "y/%d.yml")...)), nil, 4, 28 << 10, 0},
		{"sniffed text alone", loose(docs(5, 7<<10, "note%d.txt")), nil, 2, 0, 0},
	}
	for _, c := range cases {
		r := newReader(lim)
		err := r.readAll(c.files)
		if !errors.Is(err, c.wantErr) || (c.wantErr == nil && err != nil) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.wantErr)
		}
		if got := len(r.world.Journals); got != c.journals {
			t.Errorf("%s: %d journals read, want %d", c.name, got, c.journals)
		}
		if r.inflated > c.inflated {
			t.Errorf("%s: inflated %d bytes, want at most %d", c.name, r.inflated, c.inflated)
		}
		if r.world.IgnoredFiles != c.ignored {
			t.Errorf("%s: %d files ignored, want %d", c.name, r.world.IgnoredFiles, c.ignored)
		}
	}
}

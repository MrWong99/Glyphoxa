package fvtt

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// TestInflationIsBounded pins that a bomb is refused before it is inflated,
// not after: the error alone cannot tell the two apart, the count of bytes
// that came out of the decompressor can.
func TestInflationIsBounded(t *testing.T) {
	t.Parallel()
	lim := smallLimits() // expanded 64 KiB, document 16 KiB
	zeros := make([]byte, 8<<20)
	journal := mustJSON(t, journalWithID("j", "J"))
	pad := func(n int) []byte { return append(bytes.Clone(journal), bytes.Repeat([]byte(" "), n-len(journal))...) }

	cases := []struct {
		name    string
		entries []entry
		wantErr error
		// most is the most that may be inflated.
		most int64
	}{
		// A stream (NeDB) is cut off when the budget runs out, one chunk late
		// at most.
		{"nedb stream over the budget", []entry{{"w/data/journal.db", zeros}}, ErrTooLarge, lim.expanded + streamChunk},
		// A whole-entry read charges the declared size first: over the
		// budget, nothing is inflated at all.
		{"document over the remaining budget", []entry{
			{"a.json", pad(15 << 10)}, {"b.json", pad(15 << 10)}, {"c.json", pad(15 << 10)}, {"d.json", pad(15 << 10)},
			{"e.json", pad(15 << 10)},
		}, ErrTooLarge, 60 << 10},
		// Over the per-document cap the entry is skipped unread.
		{"document over the document cap", []entry{{"big.json", zeros}, {"j.json", journal}}, nil, int64(len(journal))},
		{"yaml over the yaml cap", []entry{{"big.yml", zeros[:9<<10]}, {"j.json", journal}}, nil, int64(len(journal))},
		{"manifest over the document cap", []entry{{"w/world.json", zeros}, {"j.json", journal}}, nil, int64(len(journal))},
		// Database files are refused on their declared sizes.
		{"database log", []entry{{"w/data/journal/CURRENT", []byte("MANIFEST-000001\n")}, {"w/data/journal/000002.log", zeros}}, ErrTooLarge, 0},
		{"database table", []entry{{"w/data/journal/CURRENT", []byte("MANIFEST-000001\n")}, {"w/data/journal/000005.ldb", zeros}}, ErrTooLarge, 0},
	}
	for _, c := range cases {
		r := newReader(lim)
		err := r.readAll([]File{{Name: "w.zip", Data: zipOf(t, c.entries...)}})
		if !errors.Is(err, c.wantErr) || (c.wantErr == nil && err != nil) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.wantErr)
		}
		if r.inflated > c.most {
			t.Errorf("%s: inflated %d bytes, want at most %d", c.name, r.inflated, c.most)
		}
	}
}

// TestNeDBStreaming pins the semantics the two-pass reader has to keep: the
// last line for an _id wins, a tombstone retracts, an id deleted and written
// again is one document, and lines that are not documents are passed over.
func TestNeDBStreaming(t *testing.T) {
	t.Parallel()
	lim := smallLimits() // document 16 KiB
	lines := []string{
		`{"$$indexCreated":{"fieldName":"name"}}`,
		`{"_id":"a","name":"A1","content":"first"}`,
		`{"_id":"b","name":"B1","content":"x"}`,
		``,
		`   `,
		`not json at all`,
		`[1,2,3]`,
		`{"name":"no id","content":"x"}`,
		`{"_id":"a","name":"A2","content":"second"}`,
		`{"_id":"b","$$deleted":true}`,
		`{"_id":"c","name":"C1","content":"x"}`,
		`{"_id":"c","$$deleted":true}`,
		`{"_id":"c","name":"C2","content":"back"}`,
		`{"_id":"d","name":"D","content":"` + strings.Repeat("x", 17<<10) + `"}`,
		`{"_id":"e","name":"E1","content":"kept"}`,
		// An invalid later line does not shadow the valid earlier one.
		`{"_id":"e","name":"E2","content":`,
		`{"$$indexRemoved":"name"}`,
		// A crash can leave the last line cut short and without a newline.
		`{"_id":"a","name":"A3","cont`,
	}
	data := []byte(strings.Join(lines, "\r\n"))
	check := func(t *testing.T, w *World, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, j := range w.Journals {
			got[j.ID] = j.Name + ":" + j.Pages[0].HTML
		}
		want := map[string]string{"a": "A2:second", "c": "C2:back", "e": "E1:kept"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("journals = %v, want %v", got, want)
		}
		if w.IgnoredFiles != 0 {
			t.Errorf("ignored = %d", w.IgnoredFiles)
		}
	}
	t.Run("loose", func(t *testing.T) {
		t.Parallel()
		w, err := readWith([]File{{Name: "journal.db", Data: data}}, lim)
		check(t, w, err)
	})
	t.Run("zipped", func(t *testing.T) {
		t.Parallel()
		w, err := readWith([]File{{Name: "w.zip", Data: zipOf(t, entry{"w/data/journal.db", data})}}, lim)
		check(t, w, err)
	})
	t.Run("empty and junk files", func(t *testing.T) {
		t.Parallel()
		w, err := readWith([]File{{Name: "w.zip", Data: zipOf(t,
			entry{"w/data/journal.db", []byte(`{"_id":"a","name":"A","content":"x"}`)},
			entry{"w/data/actors.db", []byte(" \n\n")},
			entry{"w/data/scenes.db", []byte("junk\n")},
		)}}, lim)
		if err != nil || len(w.Journals) != 1 {
			t.Fatalf("err = %v", err)
		}
		if w.IgnoredFiles != 1 {
			t.Errorf("ignored = %d, want 1: the junk file, not the empty one", w.IgnoredFiles)
		}
	})
	t.Run("a loose file is charged", func(t *testing.T) {
		t.Parallel()
		big := bytes.Repeat([]byte(`{"_id":"a","name":"A","content":"x"}`+"\n"), 2000) // 74 KiB against 64 KiB
		if _, err := readWith([]File{{Name: "journal.db", Data: big}}, lim); !errors.Is(err, ErrTooLarge) {
			t.Errorf("err = %v, want ErrTooLarge", err)
		}
	})
	t.Run("ids are charged", func(t *testing.T) {
		t.Parallel()
		lim := smallLimits()
		lim.expanded, lim.decoded = 64<<20, 64<<10
		var db strings.Builder
		for i := range 4000 {
			fmt.Fprintf(&db, `{"_id":"id%d","$$deleted":true}`+"\n", i)
		}
		if _, err := readWith([]File{{Name: "journal.db", Data: []byte(db.String())}}, lim); !errors.Is(err, ErrTooLarge) {
			t.Errorf("err = %v, want ErrTooLarge once the ids alone outgrow the decoded budget", err)
		}
	})
}

// TestUnpackedCompendiumUnderPacks: `fvtt package unpack` writes to
// packs/<name>/_source, and a GM who zips that hands over documents like any
// others. The pack databases beside them stay closed.
func TestUnpackedCompendiumUnderPacks(t *testing.T) {
	t.Parallel()
	yml := []byte("name: Mill\n_id: mill\npages: []\n_key: '!journal!mill'\n")
	for _, name := range []string{"lore/_source/mill.yml", "packs/lore/_source/mill.yml", "mymodule/packs/lore/_source/mill.yml"} {
		w, err := Read([]File{{Name: "w.zip", Data: zipOf(t, entry{name, yml})}})
		if err != nil || len(w.Journals) != 1 || w.Journals[0].ID != "mill" {
			t.Errorf("%s: err = %v, want the journal read", name, err)
		}
	}
	entries := []entry{
		{"w/packs/lore/_source/inn.json", mustJSON(t, journalWithID("inn", "Inn"))},
		{"w/packs/journal.db", []byte(`{"_id":"nedbPack","name":"N","content":"x"}` + "\n")},
		{"w/packs/world.json", mustJSON(t, obj{"title": "Not the world"})},
	}
	entries = append(entries, levelDB(t, "w/packs/journal", true, map[string]any{
		"!journal!levelPack": obj{"_id": "levelPack", "name": "L", "pages": []any{}},
	})...)
	w := readZip(t, entries...)
	if len(w.Journals) != 1 || w.Journals[0].ID != "inn" {
		t.Errorf("journals = %+v, want only the unpacked document", w.Journals)
	}
	if w.Title != "" || w.IgnoredFiles != 0 {
		t.Errorf("title = %q ignored = %d, want the pack's manifest and databases passed over silently", w.Title, w.IgnoredFiles)
	}
}

func assetStoreOf(t testing.TB, w *World) *assetStore {
	t.Helper()
	s, ok := w.assets.(*assetStore)
	if !ok {
		t.Fatalf("World.assets is %T", w.assets)
	}
	return s
}

// TestAssetInflationIsBounded: the bytes of an asset are not kept, so what
// bounds the work is that each lookup inflates at most once, the same asset
// twice in a row not at all, and all of them together no more than the
// allowance.
func TestAssetInflationIsBounded(t *testing.T) {
	t.Parallel()
	lim := defaultLimits()
	lim.asset, lim.assetWork = 2<<20, 10<<20
	image := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 1<<20)...)
	w, err := readWith([]File{{Name: "w.zip", Data: zipOf(t,
		entry{"j.json", mustJSON(t, journalWithID("j", "J"))},
		entry{"w/a.png", image}, entry{"w/b.png", image},
		entry{"w/huge.png", make([]byte, 3<<20)},
		entry{"w/empty.png", nil},
	)}}, lim)
	if err != nil {
		t.Fatal(err)
	}
	s := assetStoreOf(t, w)
	for range 200 {
		if data, ok := w.Asset("worlds/w/a.png?v=1"); !ok || !bytes.Equal(data, image) {
			t.Fatalf("a.png not served")
		}
	}
	if s.inflations != 1 {
		t.Errorf("200 lookups of one asset inflated it %d times, want once", s.inflations)
	}
	// An asset over the limit is refused on its declared size, every time.
	for range 200 {
		if _, ok := w.Asset("w/huge.png"); ok {
			t.Fatalf("an asset over the limit was served")
		}
	}
	if s.inflations != 1 {
		t.Errorf("an oversized asset was inflated (%d inflations)", s.inflations)
	}
	// The refusal did not evict what was cached.
	if _, ok := w.Asset("w/a.png"); !ok || s.inflations != 1 {
		t.Errorf("a.png was inflated again after an unrelated refusal")
	}
	if data, ok := w.Asset("w/empty.png"); !ok || len(data) != 0 {
		t.Errorf("an empty asset = %v, %v", data, ok)
	}
	// Alternating defeats the one-entry cache; the allowance ends it. 10 MiB
	// pays for nine inflations of 1 MiB + 8 bytes.
	served := 0
	for i := range 1000 {
		if _, ok := w.Asset([]string{"w/b.png", "w/a.png"}[i%2]); ok {
			served++
		}
	}
	// (The tenth counted is the empty asset above, which cost nothing.)
	if s.inflations != 10 {
		t.Errorf("%d inflations against an allowance of 10 MiB, want 9 of the images", s.inflations-1)
	}
	// The last one inflated stays cached and keeps being served.
	if served < 8 || served > 8+500 {
		t.Errorf("served %d of 1000 alternating lookups", served)
	}
}

// TestAssetMatchingIsBounded: a src that matches nothing exactly scans every
// entry sharing its file name, and both the srcs and the entries are the
// uploader's to choose.
func TestAssetMatchingIsBounded(t *testing.T) {
	t.Parallel()
	lim := defaultLimits()
	entries := []entry{{"j.json", mustJSON(t, journalWithID("j", "J"))}}
	for i := range lim.entries - 2 {
		entries = append(entries, entry{fmt.Sprintf("dir%d/a.png", i), nil})
	}
	w, err := readWith([]File{{Name: "w.zip", Data: zipOf(t, entries...)}}, lim)
	if err != nil {
		t.Fatal(err)
	}
	s := assetStoreOf(t, w)
	start := time.Now()
	for i := range 200_000 {
		if _, ok := w.Asset(fmt.Sprintf("nowhere%d/a.png", i)); ok {
			t.Fatalf("an ambiguous file name matched")
		}
	}
	if s.scan != 0 {
		t.Errorf("200000 lookups over %d same-named entries left %d of the scan allowance", lim.entries, s.scan)
	}
	// 256 MiB of path bytes compared is well under a second; unbounded, this
	// loop is four billion comparisons.
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("lookups took %v", took)
	}
	if len(s.resolved) > maxResolvedSrcs {
		t.Errorf("%d srcs remembered, want at most %d", len(s.resolved), maxResolvedSrcs)
	}
	// An exact path needs no scan and still resolves.
	if _, ok := w.Asset("dir7/a.png"); !ok {
		t.Errorf("an exact path stopped resolving once the scan allowance ran out")
	}
}

// keepAll is a shape that keeps everything, so that the pruning decoder can
// be compared against encoding/json.
var keepAll = func() *shape {
	s := &shape{scalar: true}
	s.each, s.elem = s, s
	return s
}()

func jsonDepth(data []byte) int {
	depth, deepest := 0, 0
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '"':
			if i = scanString(data, i); i < 0 {
				return deepest
			}
			i--
		case '{', '[':
			depth++
			deepest = max(deepest, depth)
		case '}', ']':
			depth--
		}
	}
	return deepest
}

// FuzzPruneJSON holds the hand-written walker to encoding/json: asked to
// keep everything, it must produce the same value; asked to keep a
// document, it must not panic and must not exceed its budget.
func FuzzPruneJSON(f *testing.F) {
	for _, seed := range []string{
		`{"a":1,"b":[true,false,null,"x\"y\\",{"c":-1.5e3}],"\u0061\"":"é\ud83d\ude00","":{}}`,
		`[]`, `{}`, `"s"`, `1`, ` [ 1 , { "a" : [ ] } ] `, `{"a":"\\"}`, `{"a":"\\\""}`, `{"a":1,"a":2}`,
		`{"x":1e999}`, "1e000 ", "\ufeff {} \n", `{"pages":[{"text":{"content":"<p>x</p>","format":2,"markdown":"# x"}}],"name":"J"}`,
		string(mustJSON(f, journalV13())), string(mustJSON(f, sceneV14())), string(mustJSON(f, adventure())),
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		data = trimJSON(data)
		if !json.Valid(data) {
			return
		}
		p := pruner{left: 1 << 20, subtree: 100}
		p.json(data, rootShape, 0)
		if p.left < 0 {
			t.Fatalf("budget overdrawn: %d", p.left)
		}
		var want any
		if err := json.Unmarshal(data, &want); err != nil || jsonDepth(data) >= maxTreeDepth {
			return // a number out of range, which the walker treats as absent
		}
		all := pruner{left: 1 << 40}
		got := all.json(data, keepAll, 0)
		if !reflect.DeepEqual(got, want) && fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("pruner kept-all = %#v\nencoding/json = %#v\ninput %q", got, want, data)
		}
	})
}

func countYAMLNodes(n *yaml.Node, seen map[*yaml.Node]bool) int {
	if n == nil || seen[n] {
		return 0
	}
	seen[n] = true
	total := 1
	for _, c := range n.Content {
		total += countYAMLNodes(c, seen)
	}
	return total
}

// FuzzYAMLNodeEstimate holds the estimate to its one promise: it is never
// below the number of nodes the text really parses into. The cap on YAML
// documents rests on that.
func FuzzYAMLNodeEstimate(f *testing.F) {
	for _, seed := range []string{
		"a: b\n", "- a\n- b\n", "[a, b, [c, {d: e}]]", "{a, b}", "? a\n: b\n", "a: &x [1, 2]\nb: *x\n",
		"- - - - a\n", "a:\n  b:\n    - c\n", "--- a\n--- b\n", "a: |\n  text\n  more\n", "!!map {a: !!str b}",
		"[,,,]", "- ? - a\n  : - b\n", "a: 'x: y, z'\n", "{a: , b: }", "- \n- \n- \n", "- -\n- -\n",
		"? \n? \n? \n", "a:\nb:\nc:\n", "{? a, ? b}", "[? a, ? b]",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<16 {
			return
		}
		var doc yaml.Node
		func() {
			defer func() { _ = recover() }()
			if err := yaml.Unmarshal(data, &doc); err != nil {
				doc = yaml.Node{}
			}
		}()
		if got, est := countYAMLNodes(&doc, map[*yaml.Node]bool{}), yamlNodeEstimate(data); got > est {
			t.Fatalf("%d nodes parsed from a text estimated at %d: %q", got, est, data)
		}
	})
}

// TestLevelDBJoin pins the forward-only join of embedded documents: children
// come back in the order their parent lists them, whatever order they are
// stored in; orphans between two parents are passed over; and a child listed
// many times is paid for each time.
func TestLevelDBJoin(t *testing.T) {
	t.Parallel()
	page := func(id string) obj {
		return obj{"_id": id, "name": id, "type": "text", "text": obj{"content": "<p>" + id + "</p>"}}
	}
	docs := map[string]any{
		"!journal!aaaaaaaaaaaaaaaa":                        obj{"_id": "aaaaaaaaaaaaaaaa", "name": "A", "pages": []any{"p3", "p1", "missing", "p2"}},
		"!journal.pages!aaaaaaaaaaaaaaaa.p1":               page("p1"),
		"!journal.pages!aaaaaaaaaaaaaaaa.p2":               page("p2"),
		"!journal.pages!aaaaaaaaaaaaaaaa.p3":               page("p3"),
		"!journal.pages!aaaaaaaaaaaaaaaa.unlisted":         page("unlisted"),
		"!journal.pages!bbbbbbbbbbbbbbbb.orphan":           page("orphan"),
		"!journal!cccccccccccccccc":                        obj{"_id": "cccccccccccccccc", "name": "C", "pages": []any{"p1", obj{"_id": "inline", "name": "inline"}}},
		"!journal.pages!cccccccccccccccc.p1":               page("c-p1"),
		"!journal!dddddddddddddddd":                        obj{"_id": "dddddddddddddddd", "name": "D", "pages": []any{}},
		"!journal.pages!zzzzzzzzzzzzzzzz.orphan":           page("late orphan"),
		"!journal.pages!aaaaaaaaaaaaaaaa.not json":         "a string, not a document",
		"!journal.pages.sub!aaaaaaaaaaaaaaaa.p1.something": page("deeper collection"),
	}
	for name, compact := range map[string]bool{"log": false, "table": true} {
		w := readZip(t, levelDB(t, "w/data/journal", compact, docs)...)
		got := map[string][]string{}
		for _, j := range w.Journals {
			got[j.Name] = []string{}
			for _, p := range j.Pages {
				got[j.Name] = append(got[j.Name], p.Name)
			}
		}
		want := map[string][]string{"A": {"p3", "p1", "p2"}, "C": {"c-p1", "inline"}, "D": {}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: pages = %v, want %v", name, got, want)
		}
	}

	refs := make([]any, 2000)
	for i := range refs {
		refs[i] = "p1"
	}
	repeated := map[string]any{
		"!journal!aaaaaaaaaaaaaaaa":          obj{"_id": "aaaaaaaaaaaaaaaa", "name": "A", "pages": refs},
		"!journal.pages!aaaaaaaaaaaaaaaa.p1": page("p1"),
	}
	lim := smallLimits() // decoded 256 KiB
	lim.document, lim.expanded, lim.database = 256<<10, 4<<20, 1<<20
	data := zipOf(t, levelDB(t, "w/data/journal", true, repeated)...)
	if _, err := readWith([]File{{Name: "w.zip", Data: data}}, lim); !errors.Is(err, ErrTooLarge) {
		t.Errorf("one page listed 2000 times against 256 KiB: err = %v, want ErrTooLarge", err)
	}
	lim.decoded = 4 << 20
	w, err := readWith([]File{{Name: "w.zip", Data: data}}, lim)
	if err != nil || len(w.Journals[0].Pages) != 2000 {
		t.Errorf("with room for them: err = %v", err)
	}
}

package foundry

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

func TestBoundSource(t *testing.T) {
	t.Parallel()
	blob := strings.Repeat("iVBORw0KGgoAAAANSUhEUgAA+/=", 200_000/26+1) // base64, ~200 KB
	para := "<p>The quick brown fox jumps over the lazy dog.</p>"       // spaces break every run

	t.Run("short text is untouched", func(t *testing.T) {
		t.Parallel()
		src := `<img src="data:image/png;base64,` + blob + `"><p>x</p>`
		if got, cut := boundSource(src); got != src || cut {
			t.Errorf("a %d byte source was changed (cut=%v)", len(src), cut)
		}
	})
	t.Run("pasted pictures go, the text stays", func(t *testing.T) {
		t.Parallel()
		img := `<img src="data:image/png;base64,` + blob + `">`
		src := strings.Repeat(img, 5) + "<p>After the pictures.</p>" // ~1 MiB
		got, cut := boundSource(src)
		if cut || len(got) > 1024 {
			t.Fatalf("cut=%v, %d bytes left of %d", cut, len(got), len(src))
		}
		want := strings.Repeat(`<img src="data:image/png;base64,iVBORw0K…">`, 5) + "<p>After the pictures.</p>"
		if got != want {
			t.Errorf("got %q", got)
		}
	})
	t.Run("long text is cut at the limit", func(t *testing.T) {
		t.Parallel()
		src := strings.Repeat(para, 3*maxSourceBytes/len(para))
		got, cut := boundSource(src)
		if !cut || len(got) > maxSourceBytes || len(got) < maxSourceBytes-len(para) {
			t.Fatalf("cut=%v, %d bytes", cut, len(got))
		}
		if !strings.HasPrefix(src, got) || strings.LastIndexByte(got, '<') > strings.LastIndexByte(got, '>') {
			t.Errorf("the cut is not a prefix ending outside a tag: …%q", got[len(got)-40:])
		}
	})
	t.Run("the cut keeps runes whole", func(t *testing.T) {
		t.Parallel()
		for pad := range 4 {
			src := strings.Repeat("x ", pad) + strings.Repeat("é ü ", maxSourceBytes)
			got, cut := boundSource(src)
			if !cut || !utf8.ValidString(got) || len(got) > maxSourceBytes {
				t.Errorf("pad %d: cut=%v valid=%v len=%d", pad, cut, utf8.ValidString(got), len(got))
			}
		}
	})
	t.Run("a class is never cut", func(t *testing.T) {
		t.Parallel()
		// Were the run deleted outright, the class would read "secret
		// revealed" and the block would turn public; it is left alone.
		run := strings.Repeat("A", blobRun)
		start := `<section class="secret re` + run + `vealed">`
		src := start + `<p>hidden</p></section>` + strings.Repeat(para, maxSourceBytes/len(para))
		got, _ := boundSource(src)
		if !strings.HasPrefix(got, start) {
			t.Errorf("got %q", got[:80])
		}
	})
	t.Run("runs just under the length stay", func(t *testing.T) {
		t.Parallel()
		word := strings.Repeat("a", blobRun-1)
		src := strings.Repeat(word+" ", maxSourceBytes/blobRun+2)
		if got, _ := boundSource(src); !strings.HasPrefix(src, got) {
			t.Error("a run shorter than blobRun was shortened")
		}
	})
}

// TestBoundSourceKeepsTags: shortening embedded data changes no tag. `/` and
// `=` are base64 characters and tag syntax both, so a run of junk between a
// tag's name and its class once took the class with it, and the secret block
// came out public.
func TestBoundSourceKeepsTags(t *testing.T) {
	t.Parallel()
	junk := strings.Repeat("A", 600)
	pad := strings.Repeat("word ", maxSourceBytes/5+1000)
	for name, start := range map[string]string{
		"junk before a quoted class":   `<section/` + junk + `/class="secret">`,
		"junk before an unquoted one":  `<section/` + junk + `/class=secret>`,
		"junk after an attribute name": `<section data-x/` + junk + `/class="secret">`,
		"junk in the tag name":         `<section` + junk + ` class="secret">`,
		"junk in an attribute name":    `<section ` + junk + `="1" class="secret">`,
		"junk in the class":            `<section class="secret ` + junk + `">`,
	} {
		for _, markdown := range []bool{false, true} {
			src := `<p>a</p>` + start + `<p>GMS</p></section>` + pad
			got, _ := boundSource(src)
			if !strings.Contains(got, start) {
				t.Errorf("%s: the tag was changed: %q", name, got[:min(len(got), 120)])
			}
			c := newConverter(&fvtt.World{}, false)
			c.ctx, c.lim = context.Background(), defaultLimits()
			whole := c.run(richKey{src: `<p>a</p>` + start + `<p>GMS</p></section>`, markdown: markdown}, nil)
			cut := c.run(richKey{src: src, markdown: markdown}, nil)
			if strings.Contains(whole.markdown, "GMS") {
				continue // not a secret to begin with (the junk made another element of it)
			}
			if strings.Contains(cut.markdown, "GMS") {
				t.Errorf("%s (markdown=%v): the secret is public once the page is long: %q", name, markdown, cut.markdown[:40])
			}
		}
	}
}

// TestCutParagraphs: a body is cut where a paragraph ends, unless that would
// throw most of it away; and what is kept is a copy.
func TestCutParagraphs(t *testing.T) {
	t.Parallel()
	words := strings.Repeat("word ", 40) // 200 runes
	for name, tc := range map[string]struct {
		text string
		want string
		cut  bool
	}{
		"short":                  {"one\n\ntwo", "one\n\ntwo", false},
		"at the limit":           {strings.Repeat("é", 100), strings.Repeat("é", 100), false},
		"last paragraph dropped": {strings.Repeat("a", 60) + "\n\n" + strings.Repeat("b", 60), strings.Repeat("a", 60), true},
		// The boundary is in the first half: the paragraph's beginning is
		// worth more than a clean end.
		"a line, then a long paragraph": {"1\n\n" + words, "1\n\n" + strings.TrimSpace(words[:95]), true},
		"one long paragraph":            {words, strings.TrimSpace(words[:100]), true},
		"no boundary at all":            {strings.Repeat("ü", 300), strings.Repeat("ü", 100), true},
	} {
		got, cut := cutParagraphs(tc.text, 100)
		if got != tc.want || cut != tc.cut {
			t.Errorf("%s: got %q (cut=%v), want %q (cut=%v)", name, got, cut, tc.want, tc.cut)
		}
		if n := utf8.RuneCountInString(got); n > 100 {
			t.Errorf("%s: %d runes", name, n)
		}
	}
}

// TestSplitParagraphsCopiesOnce: packing paragraphs into pieces costs the
// text once, however short the paragraphs. Each used to be appended to the
// piece so far, a new string every time: for one-letter paragraphs that was
// three hundred bytes copied for every byte of text, the slowest thing the
// converter did to a page of GM notes.
//
// Not parallel: it reads what the process allocated.
func TestSplitParagraphsCopiesOnce(t *testing.T) {
	text := strings.Repeat("a\n\n", 20_000)
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	before := m.TotalAlloc
	pieces := splitParagraphs(text, 2000)
	runtime.ReadMemStats(&m)
	if got := m.TotalAlloc - before; got > 8*uint64(len(text)) {
		t.Errorf("allocated %d bytes to pack %d bytes of paragraphs", got, len(text))
	}
	// 667 paragraphs of one letter and 666 stops between them are 1999.
	if len(pieces) != 30 || pieces[0] != strings.TrimSpace(strings.Repeat("a\n\n", 667)) {
		t.Errorf("%d pieces, the first of %d bytes", len(pieces), len(pieces[0]))
	}
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"", nil},
		{" \n\n \n\n", nil},
		{"one", []string{"one"}},
		{"one\n\ntwo", []string{"one\n\ntwo"}},
		{"12345\n\n123\n\n1", []string{"12345", "123\n\n1"}},
		{"12\n\n1234567890123\n\n12", []string{"12", "12345678", "90123", "12"}},
		{"ääää\n\nää", []string{"ääää\n\nää"}},
		{"ääää\n\nää\n\nä", []string{"ääää\n\nää", "ä"}},
	} {
		if got := splitParagraphs(tc.text, 8); !slices.Equal(got, tc.want) {
			t.Errorf("splitParagraphs(%q, 8) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

// TestGCPacer: the pacer asks for a collection once gcPace bytes were
// allocated without one, and not before.
//
// Not parallel: another test's allocations would start a collection of the
// runtime's own in the middle.
func TestGCPacer(t *testing.T) {
	p := newGCPacer()
	p.tick()
	if p.forced != 0 {
		t.Fatalf("forced a collection after allocating nothing")
	}
	// As if gcPace bytes had been allocated since the last look.
	p.allocs -= gcPace
	p.tick()
	if p.forced != 1 {
		t.Fatalf("forced = %d after %d MiB without a collection, want 1", p.forced, gcPace>>20)
	}
	// The collection it asked for resets the count.
	p.tick()
	if p.forced != 1 {
		t.Errorf("forced = %d; the pacer asked again right after a collection", p.forced)
	}
	// A collection of the runtime's own counts as well.
	p.allocs -= gcPace
	p.cycles--
	p.tick()
	if p.forced != 1 {
		t.Errorf("forced = %d; the runtime had just collected", p.forced)
	}
}

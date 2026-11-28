package foundry

import (
	"strings"
	"testing"
	"unicode/utf8"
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
	t.Run("a shortened run joins nothing", func(t *testing.T) {
		t.Parallel()
		// Were the run deleted outright, the class would read "secret
		// revealed" and the block would turn public.
		run := strings.Repeat("A", blobRun)
		src := `<section class="secret re` + run + `vealed"><p>hidden</p></section>` + strings.Repeat(para, maxSourceBytes/len(para))
		got, _ := boundSource(src)
		if strings.Contains(got, "revealed") || !strings.Contains(got, `class="secret reAAAAAA…"`) {
			t.Errorf("got %q", got[:80])
		}
	})
	t.Run("runs just under the length stay", func(t *testing.T) {
		t.Parallel()
		word := strings.Repeat("a", blobRun-1)
		src := strings.Repeat(word+" ", maxSourceBytes/blobRun+2)
		if got := shortenBlobs(src); got != src {
			t.Error("a run shorter than blobRun was shortened")
		}
	})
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

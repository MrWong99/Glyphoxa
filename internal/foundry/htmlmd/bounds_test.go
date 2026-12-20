package htmlmd

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

func outputBytes(r Result) int {
	n := len(r.Markdown)
	for _, s := range r.Secrets {
		n += len(s)
	}
	return n
}

// TestOutputBounded: what one conversion returns has a fixed limit, whatever
// the source expands to. An unlabelled link is thirty bytes that are replaced
// by the name of its target, a link's address is written once for every line
// of its label, and neither may turn half a megabyte of source into dozens of
// megabytes of Markdown.
func TestOutputBounded(t *testing.T) {
	t.Parallel()
	longURL := "http://e.com/" + strings.Repeat("a", 4000)
	for name, src := range map[string]string{
		"unlabelled links":          fill("@UUID[Actor.aaaaaaaaaaaaaaaa] ", costSize),
		"unlabelled links, lines":   fill("@UUID[Actor.aaaaaaaaaaaaaaaa]<br>", costSize),
		"legacy links by name":      fill("@Actor[x] ", costSize),
		"content links":             fill(`<a data-uuid="Actor.aaaaaaaaaaaaaaaa"></a> `, costSize),
		"secret links":              `<section class="secret">` + fill("@UUID[Actor.aaaaaaaaaaaaaaaa] ", costSize),
		"link address per line":     `<a href="` + longURL + `">` + fill("x<br>", costSize/2),
		"link address per cell":     `<table><tr><td><a href="` + longURL + `">` + fill("x<td>", costSize/2),
		"link address per item":     `<a href="` + longURL + `"><ul>` + fill("<li>x", costSize/2),
		"link address per element":  fill(`<a href="`+longURL+`">x</a><br>`, costSize),
		"nested ordered lists":      `<ol start=99999999><li><ol start=99999999><li><ol start=99999999><li>` + fill("a<br>", costSize/2),
		"nested quotes":             `<blockquote><blockquote><blockquote><blockquote>` + fill("a<br>", costSize/2),
		"markup characters":         fill("*", costSize),
		"markup characters, guards": fill("*a", costSize),
	} {
		for _, path := range []string{"html", "markdown"} {
			r := convert(path, src)
			if n := outputBytes(r); n > MaxOutputBytes {
				t.Errorf("%s, %s: %d bytes of output from %d of source, limit %d", name, path, n, len(src), MaxOutputBytes)
			}
			if len(r.Markdown) > MaxOutputBytes/2 {
				t.Errorf("%s, %s: Markdown is %d bytes, over its half of the limit", name, path, len(r.Markdown))
			}
			if outputBytes(r) > len(src) && !r.Truncated && outputBytes(r) >= MaxOutputBytes/2 {
				t.Errorf("%s, %s: output at the limit, not reported as truncated", name, path)
			}
			checkOutput(t, name, Result{Secrets: r.Secrets})
		}
	}
}

func TestOutputLimitOption(t *testing.T) {
	t.Parallel()
	src := "<p>" + fill("word ", 10_000) + `</p><section class="secret">` + fill("hush ", 10_000) + "</section><p>@UUID[Actor.aaaaaaaaaaaaaaaa]{after}</p>"
	for _, path := range []string{"html", "markdown"} {
		whole := convert(path, src)
		if whole.Truncated || len(whole.Markdown) < 9_000 || len(whole.Secrets) != 1 {
			t.Errorf("%s: default limit: Truncated %v, %d bytes, %d secrets", path, whole.Truncated, len(whole.Markdown), len(whole.Secrets))
		}
		opts := Options{MaxOutput: 2000}
		var r Result
		if path == "html" {
			r = FromHTML(src, opts)
		} else {
			r = FromMarkdown(src, opts)
		}
		if !r.Truncated {
			t.Errorf("%s: not reported as truncated", path)
		}
		// Public text and secrets each have half: a long body leaves the GM
		// notes their room.
		if len(r.Markdown) > 1000 || len(r.Markdown) < 900 || !strings.HasPrefix(r.Markdown, "word word") {
			t.Errorf("%s: Markdown is %d bytes: %.40q", path, len(r.Markdown), r.Markdown)
		}
		if len(r.Secrets) != 1 || len(r.Secrets[0]) > 1000 || len(r.Secrets[0]) < 900 || !strings.HasPrefix(r.Secrets[0], "hush hush") {
			t.Errorf("%s: Secrets = %d: %.60q", path, len(r.Secrets), r.Secrets)
		}
		if strings.Contains(r.Markdown, "hush") {
			t.Errorf("%s: secret text in Markdown", path)
		}
		checkOutput(t, path, r)
	}
}

// TestLinksBounded: a text cannot make a conversion record links without end.
func TestLinksBounded(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	for i := range 3 * maxLinks {
		fmt.Fprintf(&b, "@UUID[Actor.%016d]{x} ", i)
	}
	for _, path := range []string{"html", "markdown"} {
		r := convert(path, b.String())
		if len(r.Links) != maxLinks || len(r.PublicLinks) != maxLinks || !r.Truncated {
			t.Errorf("%s: %d links, %d public, Truncated %v", path, len(r.Links), len(r.PublicLinks), r.Truncated)
		}
		if got := strings.Count(r.Markdown, "x"); got != 3*maxLinks {
			t.Errorf("%s: %d labels in the text, want %d", path, got, 3*maxLinks)
		}
	}
}

// retained reports how much heap the value made by fn keeps reachable.
func retained(fn func() any) (kept any, bytes int64) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&before)
	kept = fn()
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	return kept, int64(after.HeapAlloc) - int64(before.HeapAlloc)
}

// TestResultPinsNothing: a result holds its own text and no more. A link's id
// is a few bytes of the source, a truncated body the start of a longer string;
// kept as substrings, either would hold megabytes for as long as the imported
// entry lives. Not parallel: it measures the process heap.
func TestResultPinsNothing(t *testing.T) {
	// HeapAlloc deltas between GC cycles can fluctuate by more than 16 KiB
	// under -race on a busy host (#776); 64 KiB matches the slack already used
	// for the truncated cases while staying 8× below the 512 KiB source size.
	const pinSlack = 64 << 10
	big := strings.Repeat("lorem ipsum ", costSize/12)
	for name, tc := range map[string]struct {
		src  string
		keep func(Result) any
		max  int64
	}{
		"links":            {big + "@UUID[JournalEntry.aaaaaaaaaaaaaaaa.JournalEntryPage.bbbbbbbbbbbbbbbb]{x} @Actor[Bob] @Compendium[a.b.Some Name]", func(r Result) any { return [][]Link{r.Links, r.PublicLinks} }, pinSlack},
		"truncated body":   {fill("@UUID[Actor.aaaaaaaaaaaaaaaa] ", costSize), func(r Result) any { return r.Markdown }, MaxOutputBytes/2 + pinSlack},
		"truncated secret": {`<section class="secret">` + fill("@UUID[Actor.aaaaaaaaaaaaaaaa] ", costSize), func(r Result) any { return r.Secrets }, MaxOutputBytes/2 + pinSlack},
		"short body":       {"<p>short</p><pre>" + strings.Repeat(" ", costSize) + "</pre>", func(r Result) any { return r.Markdown }, pinSlack},
		"short secret":     {`<section class="secret">short<pre>` + strings.Repeat(" \n", costSize/2) + "</pre>", func(r Result) any { return r.Secrets }, pinSlack},
	} {
		for _, path := range []string{"html", "markdown"} {
			kept, bytes := retained(func() any { return tc.keep(convert(path, tc.src)) })
			if bytes > tc.max {
				t.Errorf("%s, %s: the result keeps %d KiB reachable, want at most %d", name, path, bytes>>10, tc.max>>10)
			}
			runtime.KeepAlive(kept)
		}
	}
}

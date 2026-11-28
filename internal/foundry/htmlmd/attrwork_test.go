package htmlmd

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// attrUnits are tags made of attributes: an attribute costs the tokenizer and
// the parser several times what its bytes cost as text, and nothing counted
// it, so a text of them took thirty nanoseconds for each unit of Result.Work
// where the figure promises sixteen.
var attrUnits = []string{
	"<p " + strings.Repeat("a ", 100) + ">",
	"<p a=1 b=2 c=3 d=4 e=5 f=6 g=7 h=8>",
	"<p a b c d e f g h>x</p>",
	"<i a/b/c/d/e/f/g/h>",
	`<img src=x alt=y a="" b="" c="">`,
	`<section class="secret" a b c d e f g h>x</section>`,
	"<div>" + strings.Repeat("<b a=1 b=2 c=3 d=4>", maxOpen+2), // read by token
}

// attrsIn counts the attributes of unit as the tokenizer reads them.
func attrsIn(unit string) int {
	n := 0
	for _, tag := range strings.SplitAfter(unit, ">") {
		if i := strings.IndexAny(tag, " /"); i > 0 && strings.HasPrefix(tag, "<") && tag[1] != '/' {
			n += len(strings.FieldsFunc(strings.TrimSuffix(tag[i:], ">"), func(r rune) bool { return r == ' ' || r == '/' }))
		}
	}
	return n
}

// TestWorkCountsAttributes: every attribute of every tag adds WorkPerAttr to
// Result.Work, on the tree path, on the token path and in a Markdown page,
// and the bound on the work per byte still holds.
func TestWorkCountsAttributes(t *testing.T) {
	t.Parallel()
	if got := attrsIn(attrUnits[0]) + attrsIn(attrUnits[1]) + attrsIn(attrUnits[4]); got != 100+8+5 {
		t.Fatalf("the test counts %d attributes in three units, want 113", got)
	}
	for _, unit := range attrUnits {
		for _, n := range []int{1, 40, 1000} {
			src := strings.Repeat(unit, n)
			attrs := n * attrsIn(unit)
			if md := FromMarkdown(src, Options{}); md.Work < WorkBase+len(src)+WorkPerAttr*attrs {
				t.Errorf("%.40q x%d as Markdown: work %d, want at least %d for its %d attributes", unit, n, md.Work, WorkBase+len(src)+WorkPerAttr*attrs, attrs)
			}
			r := FromHTML(src, Options{})
			if floor := WorkBase + len(src) + WorkPerTag*strings.Count(src, "<") + WorkPerAttr*attrs; r.Work < floor {
				t.Errorf("%.40q x%d: work %d, want at least %d for its %d attributes", unit, n, r.Work, floor, attrs)
			}
			out := len(r.Markdown)
			for _, s := range r.Secrets {
				out += len(s)
			}
			if limit := WorkBase + MaxWorkPerByte*(len(src)+out); r.Work > limit {
				t.Errorf("%.40q x%d: work %d, limit %d", unit, n, r.Work, limit)
			}
		}
	}
}

// TestCountAttrs: the count is the tokenizer's for tags as they are written,
// however they are written, and it reads a tag whose name the tokenizer
// returns longer than it stands there (found by FuzzWork: the name of
// "<A\x00\x00 0>" comes back seven bytes long).
func TestCountAttrs(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]int{
		"<a>": 0, "<a >": 0, "<a/>": 0, "</a>": 0, "</a b>": 1, "<a b>": 1, "<a b/>": 1, "<a b c>": 2, "<a b b b>": 3,
		"<a b=c>": 1, `<a b="c d" e>`: 2, `<a b='c>d' e=f g>`: 3, "<a b = c d>": 2, "<a/b/c>": 2, "<a\nb\tc\fd\re>": 4,
		`<a b="c`: 1, "<a b=": 1, "<a =b c>": 2, `<a b="c"d="e">`: 2, "<A\x00\x00 0>": 1, "<a\x00b c=1 d>": 2, "<a": 0, "": 0,
	} {
		if got := countAttrs([]byte(raw)); got != want {
			t.Errorf("countAttrs(%q) = %d, want %d", raw, got, want)
		}
		// Nothing a tag can be made of breaks the conversions that count.
		for _, src := range []string{raw, raw + "x", "<p>" + raw + raw} {
			FromHTML(src, Options{})
			FromMarkdown(src, Options{})
		}
	}
}

// nsPerUnit is the bound on what one unit of Result.Work takes: sixteen
// nanoseconds is the most measured on a developer machine once attributes
// are counted, and the tight bound, which runs under HTMLMD_FULL_SCALE, is
// half as much again. Before, a text of attributes took thirty. By default
// the bound is looseMargin times that: see scale_test.go.
func nsPerUnit() float64 { return timeBound(24) }

// TestTimePerWorkUnit: a unit of Result.Work takes no more than nsPerUnit in
// any text, so a budget of work is a budget of time. This is the calibration
// of Result.Work against the clock: HTMLMD_FULL_SCALE runs every unit of the
// third recheck in three places at five sizes, in both formats, against the
// tight bound, and HTMLMD_COST_TABLE prints every measurement. By default the
// attribute units run against the loose bound, which only a text that takes
// fifty times its counted work fails.
func TestTimePerWorkUnit(t *testing.T) {
	if raceDetector {
		t.Skip("timings under the race detector say nothing about the code")
	}
	limit := nsPerUnit()
	table := os.Getenv("HTMLMD_COST_TABLE") != ""
	units, sizes, heads := attrUnits, []int{4 << 10, 64 << 10}, []string{""}
	if fullScale() {
		units = append(append(append([]string{}, attrUnits...), recheckUnits...), rawTextUnits...)
		sizes, heads = []int{256, 1 << 10, 4 << 10, 32 << 10, 512 << 10}, []string{"", "<p>x ", `<section class="secret">`}
	}
	// Names as the recheck resolved links to: long, and made of markers.
	names := []string{"*_~`[]", strings.Repeat("\U00020000", 200)}
	worst, worstName, worstByte, worstByteName := 0.0, "", 0.0, ""
	for _, unit := range units {
		for _, head := range heads {
			for _, size := range sizes {
				src := head + strings.Repeat(unit, max(1, size/len(unit)))
				for ni, name := range names {
					if ni > 0 && (!fullScale() || !strings.Contains(unit, "@") && !strings.Contains(unit, "content-link")) {
						continue
					}
					opts := Options{MaxOutput: 1600000, Resolve: func(Link) string { return name }}
					for _, path := range []string{"html", "markdown"} {
						conv := func() Result {
							if path == "markdown" {
								return FromMarkdown(src, opts)
							}
							return FromHTML(src, opts)
						}
						work := conv().Work
						reps := max(1, (64<<10)/len(src))
						measure := func(rounds int) float64 {
							d := quickest(rounds, func() {
								for range reps {
									conv()
								}
							})
							return float64(d.Nanoseconds()) / float64(reps)
						}
						ns := measure(2)
						if ns/float64(work) > limit*0.75 {
							// Again before believing it: one slow measurement is noise.
							ns = min(ns, measure(6))
						}
						label := path + " " + strconv.Quote(head) + " " + strconv.Itoa(len(src)) + " " + strconv.QuoteToASCII(cutString(unit, 60))
						if table {
							t.Logf("%6.2f ns/unit %7.1f ns/byte %6.2f units/byte  %s", ns/float64(work), ns/float64(len(src)), float64(work)/float64(len(src)), label)
						}
						if per := ns / float64(work); per > limit {
							t.Errorf("%s: %.1f ns for each of %d units of work, limit %.0f", label, per, work, limit)
						} else if per > worst {
							worst, worstName = per, label
						}
						if per := ns / float64(len(src)); per > worstByte && len(src) >= 1<<10 {
							worstByte, worstByteName = per, label
						}
					}
				}
			}
		}
	}
	t.Logf("a unit of work took at most %.1f ns, limit %.0f (%s)", worst, limit, worstName)
	t.Logf("slowest: %.0f ns/byte (%s)", worstByte, worstByteName)
}

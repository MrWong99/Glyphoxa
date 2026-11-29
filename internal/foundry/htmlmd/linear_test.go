package htmlmd

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// soupUnits are lines of literal markup characters: what the neutralizer has
// to decide character by character. One short text of them once cost a fixed
// two million steps however small it was, so an upload of thousands of such
// texts held the import for minutes.
var soupUnits = []string{
	"~~a~~", "~~a~~ ", "*a*", "*a* ", "_a_ ", "`a` ", "**a**", "__a__ ", "[a](http://x.y) ", "[a]", "*a _b `c ~~d [e](http://x ",
	"*a* _b_ **c** ~~d~~ `e` [f](g) # ", "~~a~~ *b* _c_ `d` [e] ", "Spieler*innen und Bürger*innen ", "a*b + c*d = e_f ~ g ",
	"<b>a*</b>*b ", "<i>a_</i>_b* ", "<s>~</s>~~a~~ ", "<code>`</code>`a` ", "<a href=\"http://x.y\">]</a>[a] ", "<b>*</b>*", "<i>*</i>",
	"*", "_", "`", "~", "[", "]", "~~", "**", "* ", "_ ", "é*", "*é", "`` a ` ", "` `` ``` ```` ",
}

// perByteSizes are the text sizes the per-byte bounds are checked at: a
// quadratic pass with a cap shows in the middle ones, one without at the top.
var perByteSizes = []int{512, 2 << 10, 16 << 10, 512 << 10}

// shapes are the places a unit is put in: the neutralizer runs over
// paragraphs, headings, cells and list items, in public text and in secrets.
var shapes = []struct {
	name       string
	head, tail string
}{
	{"plain", "", ""},
	{"secret", `<section class="secret">`, `</section>`},
	{"heading", "<h1>", "</h1>"},
	{"cell", "<table><tr><td>", "</td></tr></table>"},
	{"item", "<ul><li>", "</li></ul>"},
}

// perByteTexts calls fn with every text the per-byte tests run: a unit at a
// size in a shape. HTMLMD_FULL_SCALE runs every unit at every size in every
// shape. Without it the marker soup runs in three shapes up to sixteen
// kilobytes and a few units of it at full size, and the units of the earlier
// defects in the plain shape. Under the race detector, where this code is
// some twenty times slower, a handful of soup units runs at the small sizes:
// the sizes where a capped quadratic pass shows.
func perByteTexts(fn func(name, unit, src string)) {
	full := fullScale()
	units := append(append([]string{}, soupUnits...), costUnits...)
	for u, unit := range units {
		soup := u < len(soupUnits)
		for s, shape := range shapes {
			for _, size := range perByteSizes {
				switch {
				case full:
				case raceDetector:
					if u >= 8 || s > 2 || size > 2<<10 {
						continue
					}
				case soup:
					if s > 2 || (size > 16<<10 && (u >= 6 || s > 0)) {
						continue
					}
				default:
					if u >= len(soupUnits)+reportedUnits || s > 0 || size > 16<<10 {
						continue
					}
				}
				src := shape.head + fill(unit, size) + shape.tail
				fn(shape.name+" "+strconv.Itoa(size)+" "+strconv.Quote(unit), unit, src)
			}
		}
	}
}

// TestWorkPerByte: the work of a conversion, counted in Result.Work, is
// bounded by the bytes it read and wrote, for every unit at every size, in
// both formats. The count is exact and the same on every machine, which makes
// this the test that cannot flake: a pass that costs more than a fixed number
// of scans per line shows here whatever the load.
func TestWorkPerByte(t *testing.T) {
	t.Parallel()
	worst, worstName := 0.0, ""
	perByteTexts(func(name, _, src string) {
		for _, path := range []string{"html", "markdown"} {
			r := convert(path, src)
			out := len(r.Markdown)
			for _, s := range r.Secrets {
				out += len(s)
			}
			if r.Work < WorkBase+len(src) {
				t.Errorf("%s %s: work %d is less than the %d bytes read", path, name, r.Work, len(src))
			}
			if again := convert(path, src).Work; again != r.Work {
				t.Errorf("%s %s: work %d, then %d for the same text", path, name, r.Work, again)
			}
			per := float64(r.Work-WorkBase) / float64(len(src)+out)
			if per > MaxWorkPerByte {
				t.Errorf("%s %s: work %d for %d bytes in and %d out: %.1f per byte, limit %d", path, name, r.Work, len(src), out, per, MaxWorkPerByte)
			}
			if per > worst {
				worst, worstName = per, path+" "+name
			}
		}
	})
	t.Logf("most work per byte: %.1f (%s)", worst, worstName)
}

// nsPerByte is the bound TestTimePerByte holds every text to. The slowest
// measured on a developer machine is under three hundred for a text of half a
// kilobyte and under a hundred for a large one; a pass that is quadratic up
// to a cap cost three thousand. The tight bound runs under
// HTMLMD_FULL_SCALE; by default it is looseMargin times that, which a capped
// quadratic pass stays under: TestCostProportional is what catches that one
// at any load.
func nsPerByte() float64 { return timeBound(600) }

// timePerByte converts src often enough to measure and returns the
// nanoseconds per source byte of the quickest of rounds.
func timePerByte(path, src string, rounds int) float64 {
	reps := max(1, (32<<10)/len(src))
	d := quickest(rounds, func() {
		for range reps {
			convert(path, src)
		}
	})
	return float64(d.Nanoseconds()) / float64(reps*len(src))
}

// TestTimePerByte: a conversion takes time in proportion to its text at every
// size, small texts included. The import converts thousands of texts under
// one process-wide slot, so a fixed allowance of work per text is a way to
// hold that slot for minutes with an upload of a hundred kilobytes.
func TestTimePerByte(t *testing.T) {
	if raceDetector {
		t.Skip("timings under the race detector say nothing about the code")
	}
	limit := nsPerByte()
	table := os.Getenv("HTMLMD_COST_TABLE") != ""
	worst, worstName := 0.0, ""
	// What one unit of Result.Work took, at its cheapest and its dearest.
	low, high, lowName, highName := 1e9, 0.0, "", ""
	perByteTexts(func(name, _, src string) {
		for _, path := range []string{"html", "markdown"} {
			ns := timePerByte(path, src, 1)
			if ns > limit/4 || table {
				// Again before believing it: one slow measurement is noise.
				ns = min(ns, timePerByte(path, src, 3))
			}
			if ns > limit {
				t.Errorf("%s %s: %.0f ns/byte, limit %.0f", path, name, ns, limit)
			}
			work := float64(convert(path, src).Work)
			if ns*float64(len(src))/work > limit/40 {
				// The same for the time of a unit of work: it is one
				// measurement of a text that may be far below the limit
				// per byte.
				ns = min(ns, timePerByte(path, src, 3))
			}
			unit := ns * float64(len(src)) / work
			if table {
				t.Logf("%-8s %-60s %7.1f ns/byte %6.2f ns/unit", path, name, ns, unit)
			}
			if ns > worst {
				worst, worstName = ns, path+" "+name
			}
			if unit < low {
				low, lowName = unit, path+" "+name
			}
			if unit > high {
				high, highName = unit, path+" "+name
			}
		}
	})
	t.Logf("slowest: %.0f ns/byte, limit %.0f (%s)", worst, limit, worstName)
	t.Logf("a unit of work took from %.2f ns (%s) to %.2f ns (%s), limit %.0f", low, lowName, high, highName, limit/20)
	// The work figure is there to budget time with, so it has to follow it:
	// a text that takes long for little counted work is work not counted.
	if maxUnit := limit / 20; high > maxUnit {
		t.Errorf("a unit of work took %.1f ns in %s, want at most %.0f", high, highName, maxUnit)
	}
}

// TestSoupDoubles: twice the marker soup takes about twice the time, from a
// few hundred bytes up. The earlier restore pass was quadratic up to an
// allowance: a factor of four per doubling below two kilobytes. A ratio of
// two times has no margin a loaded machine keeps, so this runs under
// HTMLMD_FULL_SCALE alone; TestCostProportional holds the same for the
// counted work at any load.
func TestSoupDoubles(t *testing.T) {
	if !tightTiming() {
		t.Skip("a ratio of timings; set HTMLMD_FULL_SCALE on an idle machine")
	}
	units, sizes := soupUnits, []int{256, 1 << 10, 4 << 10, 64 << 10}
	for _, unit := range units {
		for _, path := range []string{"html", "markdown"} {
			for _, size := range sizes {
				a, b := fill(unit, size), fill(unit, 2*size)
				reps := max(1, (16<<10)/size)
				run := func(src string, rounds int) time.Duration {
					return quickest(rounds, func() {
						for range reps {
							convert(path, src)
						}
					})
				}
				small, large := run(a, 3), run(b, 3)
				if large > small*3+time.Millisecond {
					small, large = run(a, 9), run(b, 9)
				}
				if large > small*3+time.Millisecond {
					t.Errorf("%s %q: %v for %d bytes, %v for %d (%d conversions each)", path, unit, small, size, large, 2*size, reps)
				}
			}
		}
	}
}

// TestRestoreQuality: what bounding the restore pass must not cost. Ordinary
// lines keep their characters, and a long line of prose with markers that need
// a guard keeps ASCII asterisks rather than lookalikes.
func TestRestoreQuality(t *testing.T) {
	t.Parallel()
	long := FromHTML("<p>"+strings.Repeat("Spieler*innen und Bürger*innen treffen sich. ", 200)+"</p>", Options{}).Markdown
	if strings.ContainsAny(long, "∗ˍˋ∼［］") {
		t.Errorf("a long line of gender stars got lookalikes: %.80q", long)
	}
	if n := strings.Count(long, "*"); n != 400 {
		t.Errorf("a long line of gender stars has %d asterisks, want 400", n)
	}
	// One literal asterisk inside real emphasis has to become a lookalike; the
	// sixty-three outside it must not follow it.
	one := FromHTML("<p><em>a * b</em>"+strings.Repeat(" 2 * 3", 63)+"</p>", Options{}).Markdown
	if n := strings.Count(one, "∗"); n < 1 || n > 4 {
		t.Errorf("one asterisk in the way made %d lookalikes: %.80q", n, one)
	}
	for in, want := range map[string]string{
		"<p>2 * 3 = 6, a_b, [sic], ~5 gp, it`s</p>":   "2 * 3 = 6, a_b, [sic], ~5 gp, it`s",
		"<p><em>magic* item</em> and plain* text</p>": "*magic∗ item* and plain* text",
		"<p>Longsword* 1d8, Dagger** 1d4</p>":         "Longsword* 1d8, Dagger** 1d4",
	} {
		if got := FromHTML(in, Options{}).Markdown; got != want {
			t.Errorf("FromHTML(%q) = %q, want %q", in, got, want)
		}
	}
}

// FuzzWork looks for a text whose conversion does more work than its bytes
// account for: the bound TestWorkPerByte holds for the units someone thought
// of. The count is exact, so a finding is a finding on any machine.
func FuzzWork(f *testing.F) {
	for _, unit := range soupUnits {
		f.Add(unit, uint8(40))
	}
	for _, unit := range costUnits {
		f.Add(unit, uint8(40))
	}
	f.Fuzz(func(t *testing.T, unit string, n uint8) {
		if unit == "" || len(unit) > 256 {
			return
		}
		src := strings.Repeat(unit, 1+int(n))
		for _, path := range []string{"html", "markdown"} {
			r := convert(path, src)
			out := len(r.Markdown)
			for _, s := range r.Secrets {
				out += len(s)
			}
			if limit := WorkBase + MaxWorkPerByte*(len(src)+out); r.Work > limit {
				t.Errorf("%s %q x%d: work %d for %d bytes in and %d out, limit %d", path, unit, 1+int(n), r.Work, len(src), out, limit)
			}
		}
	})
}

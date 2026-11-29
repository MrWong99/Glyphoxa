package htmlmd

import (
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// costUnits are the repeated units an upload can fill a text with to make one
// conversion expensive: each stresses a different part of the pipeline (the
// parse tree, the inline buffer, the neutralizer, the enrichers, the Markdown
// path's buffer). A text is one unit repeated up to the size under test.
var costUnits = []string{
	// The units of the reported defects, which always run.
	"a<br>", "`a` ", "_a_ ", "*a* ", "~~a~~ ", "*a* _b_ **c** ~~d~~ `e` [f](g) # ",
	"[[]]", "[[a]]", "[[/r 1]]", "[[a]]{b}", "@UUID[Actor.aaaaaaaaaaaaaaaa] ", "@Actor[x] ", "a<p>", "<li>*", "<b>",
	// The rest runs under HTMLMD_FULL_SCALE.
	"<p>", "<br>", "- ", "> ", "# ", "*a _b `c ~~d [e](http://x ", "*<a>", "<i>*</i>", "<b>*</b>*",
	"[[", "]]", "[[/r 1d20 ", "@UUID[x ", "@UUID[", "@Check[", "&Reference[", "@A[@A[@A[@A[@A[@A[@A[@A[]",
	"@UUID[Actor.aaaaaaaaaaaaaaaa]{b} ", "@Embed[Actor.aaaaaaaaaaaaaaaa] ", "@A[x]{",
	"@Check[type:x|dc:1] ", "@Damage[1d6[fire]] ", "[[/check dex 15]] ", "[[lookup @name]] ", "@Localize[A.aB] ",
	"*a*\n", "a*b\n\n", "<td>*", "<tr><td>a|", "<ul><li>", "<ol start=99999999><li>a<br>", "<section class=\"secret\">a</section>", "<section>",
	"<img alt=\"*\">", "&amp;", "&#42;", "<!---->", "a\n", "\n", " ", "*", "_", "`", "~", "[", "]", "|", "\\", "<", "{", "}",
	"<a href=\"http://x\">*</a> ", "<h1>*</h1>", "<pre>a</pre>", "<blockquote>a", "<table>", "<svg>", "x ", "é*",
	"<i>", "<code>", "<s>", "<b>x", "</b>", "<a href=\"http://x\">", "<ul>", "<li>", "<ol><li>", "<h1>", "<pre>", "<pre><br>", "<hr>",
	"<b>x </b>", "<td>", "<table><tr><td>a</table>", "<blockquote>", "</p>", "a</p>", "<a>", "` `` ``` ```` ", "`` a ` ", "<x-y>", "<a@b>",
	"<section class=\"secret\">", "</section>", "<svg><title>", "<textarea>", "<script>", "]: ", "](", "![", "~~~", "    ", "\t",
}

// reportedUnits is how many of costUnits always run.
const reportedUnits = 15

// costTexts are expensive texts that are not one unit repeated. They always
// run.
func costTexts() map[string]string {
	longURL := "http://e.com/" + strings.Repeat("a", 4000)
	var ticks strings.Builder
	for n := 1000; n > 0; n-- {
		ticks.WriteString(strings.Repeat("`", n))
		ticks.WriteString(" a ")
	}
	half := costSize / 2
	return map[string]string{
		"link address on every line":   `<a href="` + longURL + `">` + fill("x<br>", half),
		"link address in every cell":   `<table><tr><td><a href="` + longURL + `">` + fill("x<td>", half),
		"nested ordered lists":         `<ol start=99999999><li><ol start=99999999><li><ol start=99999999><li>` + fill("a<br>", half),
		"nested quotes":                `<blockquote><blockquote><blockquote><blockquote>` + fill("a<br>", half),
		"blanks before many end tags":  fill("<b>", half/2) + "x" + strings.Repeat(" ", half/2) + fill("</b>", half/2),
		"backtick runs of all lengths": ticks.String(),
		"one long backtick run":        strings.Repeat("`", half) + "a",
		"long backtick runs":           fill(strings.Repeat("`", 4000)+"a", half),
		"one wide table row":           "<table><tr>" + fill("<td>a", half) + "<tr><td>b</table>",
		"deep divs":                    fill("<div>", 2000) + fill("*a* <br>", half),
		"deeper divs":                  fill("<div>", 3200) + fill("*a* <br>", half),
		"deep quotes":                  fill("<blockquote>", 2400) + fill("a<br>", half),
		"deep lists":                   fill("<ul><li>", 1600) + fill("a<br>", half),
		"deep emphasis":                fill("<b><i>", 1200) + fill("*a* ", half),
		"words in emphasis":            "<b><i><s>" + fill("a ", costSize),
		"a secret of links":            `<section class="secret">` + fill("@UUID[Actor.aaaaaaaaaaaaaaaa] ", costSize),
		"many secrets":                 fill(`<section class=secret>@Actor[x]</section>`, costSize),
		"distinct links":               distinctLinks(costSize),
		"preformatted blank lines":     "<pre>" + fill("\n", costSize),
		"preformatted breaks":          "<pre>" + fill("<br>", costSize),
	}
}

func distinctLinks(size int) string {
	var b strings.Builder
	for i := 0; b.Len() < size; i++ {
		b.WriteString("@Actor[")
		b.WriteString(strconv.Itoa(i))
		b.WriteString("] ")
	}
	return b.String()
}

// longName is what a resolver may return for an unlabelled link: the importer
// caps a document name at 200 characters, which is up to 800 bytes.
var longName = strings.Repeat("\U00020000", 200)

func longResolve(Link) string { return longName }

// measure runs fn once and reports how long it took, how many bytes it
// allocated in total, and the highest heap in use that a sampler saw while it
// ran, over the heap in use before it. The collector is set to run after every
// tenth of growth meanwhile, so that figure is at most a tenth above the
// largest set of objects fn kept reachable at one time.
func measure(fn func()) (elapsed time.Duration, total, peak uint64) {
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	runtime.GC()
	var before, m runtime.MemStats
	runtime.ReadMemStats(&before)
	var stop atomic.Bool
	done := make(chan uint64)
	go func() {
		var hi uint64
		var s runtime.MemStats
		for !stop.Load() {
			runtime.ReadMemStats(&s)
			hi = max(hi, s.HeapAlloc)
			time.Sleep(50 * time.Microsecond)
		}
		done <- hi
	}()
	start := time.Now()
	fn()
	elapsed = time.Since(start)
	runtime.ReadMemStats(&m)
	stop.Store(true)
	hi := max(<-done, m.HeapAlloc)
	if hi > before.HeapAlloc {
		peak = hi - before.HeapAlloc
	}
	return elapsed, m.TotalAlloc - before.TotalAlloc, peak
}

// costLimit and costLimitRace are what TestConversionCost gives one text of
// costSize by default and under the race detector. Under thirty-two busy
// loops on as many cores the slowest text took COSTLOADED, and COSTRACELOADED under the
// race detector as well.
const (
	costLimit     = 8 * time.Second
	costLimitRace = 2 * time.Minute
)

// costSize is the source size the cost tests run at: what the importer hands
// to one conversion at most.
const costSize = 512 << 10

func fill(unit string, size int) string { return strings.Repeat(unit, size/len(unit)) }

const mib = 1 << 20

// quickest returns the shortest of n runs of fn: the one least disturbed by
// whatever else the machine was doing.
func quickest(n int, fn func()) time.Duration {
	best := time.Duration(1<<63 - 1)
	for range n {
		start := time.Now()
		fn()
		best = min(best, time.Since(start))
	}
	return best
}

func convert(path, src string) Result {
	if path == "markdown" {
		return FromMarkdown(src, Options{Resolve: longResolve})
	}
	return FromHTML(src, Options{Resolve: longResolve})
}

// TestConversionCost holds one conversion of any text to a budget: at most
// 64 MiB allocated and 24 MiB reachable at a time for half a megabyte of
// source, an output within its limit, and a bound on the time that is there
// to catch a quadratic pass, which takes minutes: COSTLIMIT (the
// units run at 13 MB/s and more on a developer machine, forty milliseconds a
// text). The units of the reported defects always run; HTMLMD_FULL_SCALE runs
// all of costUnits and holds each text to one second, and HTMLMD_COST_TABLE
// prints every measurement.
//
// Under the race detector, where this code is some twenty times slower and
// has nothing concurrent to detect, only a handful of the worst texts run, so
// that the budget is still checked where CI runs its tests; the bound on the
// time is RACELIMIT there.
//
// The test is not parallel: it measures the process heap.
func TestConversionCost(t *testing.T) {
	units := costUnits
	if !fullScale() {
		units = units[:reportedUnits]
	}
	type text struct{ name, src string }
	var texts []text
	for _, unit := range units {
		texts = append(texts, text{strconv.Quote(unit), fill(unit, costSize)})
	}
	for name, src := range costTexts() {
		texts = append(texts, text{name, src})
	}
	limit := costLimit
	if tightTiming() {
		limit = time.Second
	}
	if raceDetector {
		limit = costLimitRace
		texts = texts[:0]
		for _, unit := range []string{"a<br>", "~~a~~ ", "@Actor[x] ", "[[]]", "<b>"} {
			texts = append(texts, text{strconv.Quote(unit), fill(unit, costSize)})
		}
		for _, name := range []string{"link address on every line", "nested ordered lists"} {
			texts = append(texts, text{name, costTexts()[name]})
		}
	}
	table := os.Getenv("HTMLMD_COST_TABLE") != ""
	type row struct {
		name    string
		elapsed time.Duration
		total   uint64
		peak    uint64
	}
	var slowest, most, highest row
	for _, text := range texts {
		unit, src := text.name, text.src
		for _, path := range []string{"html", "markdown"} {
			var r Result
			elapsed, total, peak := measure(func() { r = convert(path, src) })
			if !raceDetector {
				// Timed apart: measuring makes the collector run all the time.
				runs := 1
				if table {
					runs = 5
				}
				elapsed = quickest(runs, func() { convert(path, src) })
			}
			out := len(r.Markdown)
			for _, s := range r.Secrets {
				out += len(s)
			}
			if table {
				t.Logf("%-8s %-36s %6.1f ms %6.1f MB/s  total %5.1f MiB  peak %5.1f MiB  out %7d", path, unit,
					float64(elapsed.Microseconds())/1000, float64(len(src))/1e6/elapsed.Seconds(), float64(total)/mib, float64(peak)/mib, out)
			}
			name := path + " " + unit
			if total > 64*mib {
				t.Errorf("%q allocated %.1f MiB, want at most 64", name, float64(total)/mib)
			}
			if peak > 24*mib {
				t.Errorf("%q held %.1f MiB at its peak, want at most 24", name, float64(peak)/mib)
			}
			if elapsed > limit {
				t.Errorf("%q took %v", name, elapsed)
			}
			if out > MaxOutputBytes {
				t.Errorf("%q wrote %d bytes, limit %d", name, out, MaxOutputBytes)
			}
			if elapsed > slowest.elapsed {
				slowest = row{name, elapsed, total, peak}
			}
			if total > most.total {
				most = row{name, elapsed, total, peak}
			}
			if peak > highest.peak {
				highest = row{name, elapsed, total, peak}
			}
		}
	}
	t.Logf("%d texts of %d bytes: slowest %q %v, limit %v (%.1f MB/s); most allocated %q %.1f MiB; highest peak %q %.1f MiB", len(texts), costSize,
		slowest.name, slowest.elapsed, limit, costSize/1e6/slowest.elapsed.Seconds(), most.name, float64(most.total)/mib, highest.name, float64(highest.peak)/mib)
}

// proportional reports whether converting a text of unit repeated to twice a
// size takes no more than about twice as long, and returns both times. Each
// is the quickest of several runs; the allowance on top of the factor is for
// the noise of timings this short.
func proportional(path, unit string, size int) (small, large time.Duration, ok bool) {
	a, b := fill(unit, size), fill(unit, 2*size)
	small = quickest(5, func() { convert(path, a) })
	large = quickest(5, func() { convert(path, b) })
	return small, large, large <= small*5/2+5*time.Millisecond
}

// TestTimeProportional: the time of a conversion grows with the text and no
// faster. A pass that is quadratic in something the text controls shows as a
// factor of four here, and takes minutes at the size an upload can reach: the
// inline-roll scan that looked for the end of the line from every `[[`, the
// Markdown path's buffer that was copied at every block boundary. A ratio of
// two times has no margin a loaded machine keeps, so this runs under
// HTMLMD_FULL_SCALE alone; TestCostProportional holds the same for the
// counted work and the allocations at any load.
func TestTimeProportional(t *testing.T) {
	if !tightTiming() {
		t.Skip("a ratio of timings; set HTMLMD_FULL_SCALE on an idle machine")
	}
	for _, unit := range costUnits {
		for _, path := range []string{"html", "markdown"} {
			small, large, ok := proportional(path, unit, 128<<10)
			if !ok {
				t.Errorf("%s %q: %v for 128 KiB, %v for 256 KiB", path, unit, small, large)
			}
			if os.Getenv("HTMLMD_COST_TABLE") != "" {
				t.Logf("%-8s %-36q %6.2f ms -> %6.2f ms  x%.2f", path, unit, float64(small.Microseconds())/1000, float64(large.Microseconds())/1000, float64(large)/float64(small))
			}
		}
	}
}

// FuzzConversionTime looks for a unit of text that makes a conversion cost
// more than its text accounts for: the properties TestCostProportional holds
// without a clock for the units someone thought of, and, under
// HTMLMD_FULL_SCALE, the ones TestConversionCost and TestTimeProportional
// hold with one. Fuzz with the switch set on a machine that does nothing
// else, or the timings find the machine.
func FuzzConversionTime(f *testing.F) {
	for _, unit := range costUnits[:reportedUnits] {
		f.Add(unit)
	}
	f.Fuzz(func(t *testing.T, unit string) {
		if unit == "" || len(unit) > 256 {
			return
		}
		sizes := []int{1 << 10, 4 << 10, 16 << 10, 64 << 10}
		if raceDetector {
			sizes = sizes[:2]
		}
		for _, path := range []string{"html", "markdown"} {
			problems, _, _, _ := proportionalCost(path, unit, sizes)
			for _, p := range problems {
				t.Error(p)
			}
			if !tightTiming() {
				continue
			}
			small, large, ok := proportional(path, unit, 64<<10)
			if !ok {
				t.Errorf("%s %q: %v for 64 KiB, %v for 128 KiB", path, unit, small, large)
			}
			// Twenty megabytes a second is the pace; a tenth of it is slow.
			if large > 64*time.Millisecond {
				t.Errorf("%s %q: 128 KiB took %v", path, unit, large)
			}
		}
	})
}

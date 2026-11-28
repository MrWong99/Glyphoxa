package htmlmd

// What this package's tests measure, and which switches change that.
//
// A conversion has to cost in proportion to its text, and Result.Work has to
// say what it cost. The tests hold both in two ways.
//
// Without a clock, always: Result.Work, the bytes allocated and the number of
// allocations are the same on every machine at every load, so
// TestWorkPerByte, TestCostProportional, FuzzWork and FuzzConversionTime
// compare them exactly, for every unit of the corpus. They catch a pass whose
// counted work or whose allocations grow faster than the text. They cannot
// catch a pass that computes without counting and without allocating.
//
// With a clock, in two grades. By default a time is only held to its tight
// bound times looseMargin, or to a fixed bound as far from what was measured
// under load (see each test): the tests then fail on a blow-up and on nothing
// a busy machine does. Ratios of two times are not asserted at all by default,
// since a ratio has no margin that survives one descheduled measurement.
//
// HTMLMD_FULL_SCALE=1 turns on the tight bounds, the ratio tests
// (TestTimeProportional, TestSoupDoubles, the timing half of
// FuzzConversionTime) and the whole corpus at every size where a test runs a
// part of it by default. TestTimePerWorkUnit is then the calibration that
// ties a unit of Result.Work to nanoseconds. Run it on a machine that is doing
// nothing else; it takes minutes. Under the race detector the switch widens
// the corpus but never tightens a time, and the tests that only measure time
// are skipped: that code runs some twenty times slower there.
//
// HTMLMD_COST_TABLE=1 prints every measurement of the cost tests (go test -v).
//
// HTMLMD_SECRET_CASES names files of cases for TestSecretDifferential.

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"testing"
)

func fullScale() bool { return os.Getenv("HTMLMD_FULL_SCALE") != "" }

// tightTiming reports whether times are held to their tight bounds and ratios
// of times are asserted.
func tightTiming() bool { return fullScale() && !raceDetector }

// looseMargin is what a tight time bound is multiplied by when tightTiming is
// off. The tight bounds are about twice what an idle developer machine
// measures, and thirty-two busy loops on as many cores made the measurements
// two to four times slower, so this leaves a factor of more than twenty at
// that load.
const looseMargin = 50

// timeBound returns the bound to hold a time to, given its tight bound.
func timeBound(tight float64) float64 {
	if tightTiming() {
		return tight
	}
	return tight * looseMargin
}

// footprint is the cost of one conversion in figures no clock is part of.
type footprint struct {
	work           int
	bytes, mallocs uint64
}

// footprintOf converts src and returns what that cost. The allocations are
// the lesser of two runs: the first conversion of a process also pays for
// what the runtime and the parser set up once.
func footprintOf(path, src string) footprint {
	var f footprint
	for i := range 2 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		r := convert(path, src)
		runtime.ReadMemStats(&after)
		bytes, mallocs := after.TotalAlloc-before.TotalAlloc, after.Mallocs-before.Mallocs
		if i == 0 || bytes < f.bytes {
			f.bytes = bytes
		}
		if i == 0 || mallocs < f.mallocs {
			f.mallocs = mallocs
		}
		f.work = r.Work
	}
	return f
}

const (
	// maxGrowth bounds how much faster than its text the cost of a
	// conversion may grow from one size to the next. Across the corpus the
	// work grows 1.02 times as fast at most (1.53 for one unit below a
	// kilobyte, where a fixed cost of the parser's is still in sight), the
	// bytes allocated 1.25 times, the allocations 1.02 times. A pass that is
	// quadratic in the text grows as fast as the step between two sizes:
	// four times.
	maxGrowth = 2
	// maxBytesPerWork and maxMallocsPerWork bound what a conversion
	// allocates for each unit of Result.Work, so that allocating is counted
	// work. The most measured across the corpus is 21.7 bytes and 0.23
	// allocations, both for texts of 256 bytes.
	maxBytesPerWork   = 48
	maxMallocsPerWork = 0.5
)

// proportionalCost converts unit repeated to each of sizes, which rise, and
// describes every way the cost grew faster than the text or outgrew the work
// counted for it. The last return values are the highest growth and the
// highest allocation per unit of work it saw.
func proportionalCost(path, unit string, sizes []int) (problems []string, growth, bytesPerWork, mallocsPerWork float64) {
	var prev footprint
	prevLen := 0
	for i, size := range sizes {
		src := fill(unit, max(size, len(unit)))
		f := footprintOf(path, src)
		name := path + " " + strconv.Itoa(len(src)) + " " + strconv.QuoteToASCII(cutString(unit, 60))
		bw, mw := float64(f.bytes)/float64(f.work), float64(f.mallocs)/float64(f.work)
		bytesPerWork, mallocsPerWork = max(bytesPerWork, bw), max(mallocsPerWork, mw)
		if bw > maxBytesPerWork {
			problems = append(problems, fmt.Sprintf("%s: %d bytes allocated for %d units of work: %.1f each, limit %d", name, f.bytes, f.work, bw, maxBytesPerWork))
		}
		if mw > maxMallocsPerWork {
			problems = append(problems, fmt.Sprintf("%s: %d allocations for %d units of work: %.2f each, limit %.2f", name, f.mallocs, f.work, mw, maxMallocsPerWork))
		}
		if i > 0 && len(src) > prevLen {
			step := float64(len(src)) / float64(prevLen)
			for _, c := range []struct {
				what      string
				was, now_ float64
			}{
				{"units of work", float64(prev.work - WorkBase), float64(f.work - WorkBase)},
				{"bytes allocated", float64(prev.bytes), float64(f.bytes)},
				{"allocations", float64(prev.mallocs), float64(f.mallocs)},
			} {
				if c.was <= 0 {
					continue
				}
				g := c.now_ / c.was / step
				growth = max(growth, g)
				if g > maxGrowth {
					problems = append(problems, fmt.Sprintf("%s: %.0f %s for %d bytes, %.0f for %d: %.2f times as fast as the text, limit %d",
						name, c.was, c.what, prevLen, c.now_, len(src), g, maxGrowth))
				}
			}
		}
		prev, prevLen = f, len(src)
	}
	return problems, growth, bytesPerWork, mallocsPerWork
}

// corpus is every unit any test of this package repeats into a text, once.
func corpus() []string {
	seen := map[string]bool{}
	var units []string
	for _, list := range [][]string{costUnits, soupUnits, attrUnits, recheckUnits, rawTextUnits} {
		for _, unit := range list {
			if !seen[unit] {
				seen[unit] = true
				units = append(units, unit)
			}
		}
	}
	return units
}

// TestCostProportional: the cost of a conversion grows with its text and no
// faster, for every unit of the corpus in both formats from a few hundred
// bytes up, and what it allocates is covered by the work it counts. This is
// what TestTimeProportional and TestSoupDoubles say with a clock, said with
// figures that do not move with the load: the Markdown path's buffer that was
// copied at every block boundary is bytes allocated four times as fast as the
// text, a pass that re-scans a line for every marker in it is counted work
// that does the same. HTMLMD_FULL_SCALE adds the size an import hands to one
// conversion at most; under the race detector the sizes stop at four
// kilobytes.
//
// The test is not parallel: it reads the allocation counters of the process.
func TestCostProportional(t *testing.T) {
	sizes := []int{256, 1 << 10, 4 << 10, 16 << 10, 64 << 10}
	switch {
	case fullScale() && !raceDetector:
		sizes = append(sizes, 256<<10, costSize)
	case raceDetector:
		sizes = sizes[:3]
	}
	units := corpus()
	var growth, bytesPerWork, mallocsPerWork float64
	for _, unit := range units {
		for _, path := range []string{"html", "markdown"} {
			problems, g, bw, mw := proportionalCost(path, unit, sizes)
			for _, p := range problems {
				t.Error(p)
			}
			growth, bytesPerWork, mallocsPerWork = max(growth, g), max(bytesPerWork, bw), max(mallocsPerWork, mw)
		}
	}
	t.Logf("%d units at %d sizes: cost grew at most %.2f times as fast as the text; at most %.1f bytes and %.3f allocations for a unit of work",
		len(units), len(sizes), growth, bytesPerWork, mallocsPerWork)
}

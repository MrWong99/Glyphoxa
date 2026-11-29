package htmlmd

import (
	"bytes"
	"math/bits"
	"strings"
	"unicode/utf8"
)

// The web renderer (web/src/components/ui/Markdown.tsx) has no backslash
// escapes, so a `*`, `_`, backtick, `~`, `[` or `]` that is plain text in the
// Foundry HTML cannot be protected the usual way. Most of them need no
// protection ("2 * 3", snake_case, "[sic]"), and swapping every one for a
// lookalike would deface ordinary prose. So the converter decides per line,
// against a port of the renderer's own inline grammar: text characters travel
// through the inline pipeline as private-use sentinels, and when a line is
// finished each sentinel becomes the real character unless that would change
// what the renderer formats. Where it would, an emphasis marker first gets an
// invisible guard behind it that keeps it from opening (see guard), so prose
// such as "Spieler*innen und Bürger*innen" keeps its asterisks; only where no
// guard helps the character becomes a visually equivalent one the grammar
// ignores.

// Sentinels for literal text characters. The input is stripped of these six
// runes first (see inlineBuf.text), so a sentinel in the pipeline always means
// "this character came from text, not from markup the converter wrote".
const (
	phStar rune = 0xE000 + iota
	phUnder
	phTick
	phTilde
	phOpen
	phClose
	phEnd
)

// phReal and phSafe are indexed by sentinel-phStar: the character the text
// held, and the lookalike that replaces it where the real one would format.
// Every lookalike is outside ASCII, so it is neither markup nor a \b word
// character to the renderer.
var (
	phReal = [...]rune{'*', '_', '`', '~', '[', ']'}
	phSafe = [...]rune{'∗', 'ˍ', 'ˋ', '∼', '［', '］'}
)

func isSentinel(r rune) bool { return r >= phStar && r < phEnd }

// toSentinel maps a text character to its sentinel, or returns it unchanged.
func toSentinel(r rune) rune {
	switch r {
	case '*':
		return phStar
	case '_':
		return phUnder
	case '`':
		return phTick
	case '~':
		return phTilde
	case '[':
		return phOpen
	case ']':
		return phClose
	}
	return r
}

// rendererMaxDepth mirrors maxDepth in Markdown.tsx: inline nesting past it
// stays literal text.
const rendererMaxDepth = 4

// jsSpace reports what JavaScript's \s matches. The renderer's regexes decide
// with it whether a marker can open, so the port has to agree exactly.
func jsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// jsWord reports what JavaScript's \w matches without the u flag: ASCII only.
func jsWord(r rune) bool {
	return r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

// span is one construct the renderer's INLINE regex would format: its kind,
// its rune range in the top-level line, and the range of its content. The
// content range matters as much as the outer one: a literal backtick next to
// a code span's own would widen the delimiter and swallow itself without
// moving the span.
type span struct {
	kind                 byte
	start, end           int32
	innerStart, innerEnd int32
}

// scan is one run of the port of the INLINE regex over a line. It either
// records the spans it finds or compares them, as they come, with the spans of
// a reference line, and stops at the first that differs.
type scan struct {
	// out, when set, receives the spans.
	out *[]span
	// ref is what the spans are compared with otherwise; next is how many of
	// them were matched so far, and r maps positions onto the reference's.
	ref  []span
	next int
	r    *resolver
	// stop: a span differed from the reference.
	stop bool
	// runs holds the backtick runs of every string being scanned, innermost
	// last; see tickRuns.
	runs []tickRun
}

// tickRun is one run of backticks in a string under scan: where it starts, how
// long it is, and the length of the longest run from it to the end of the
// string.
type tickRun struct{ start, n, most int32 }

// tickRuns appends the backtick runs of rs to sc.runs and returns them. A code
// span opened by t backticks closes at the first later run of t or more, and
// the regex tries every run as an opener at each of its lengths in turn (a run
// of seven as seven, then from its second backtick as six, and so on). Looking
// through the text for each of those costs the length of the line per try.
// With the runs listed and the longest still to come known for each, a try
// that cannot close costs nothing, and one that can reads only the runs it
// then skips.
func (sc *scan) tickRuns(rs []rune) []tickRun {
	mark := len(sc.runs)
	for i := 0; i < len(rs); i++ {
		if rs[i] != '`' {
			continue
		}
		j := i + 1
		for j < len(rs) && rs[j] == '`' {
			j++
		}
		sc.runs = push(sc.runs, tickRun{start: int32(i), n: int32(j - i)})
		i = j
	}
	runs := sc.runs[mark:]
	most := int32(0)
	for k := len(runs) - 1; k >= 0; k-- {
		most = max(most, runs[k].n)
		runs[k].most = most
	}
	return runs
}

func (sc *scan) emit(kind byte, start, end, innerStart, innerEnd int) {
	if sc.out != nil {
		*sc.out = push(*sc.out, span{kind, int32(start), int32(end), int32(innerStart), int32(innerEnd)})
		return
	}
	got := span{kind, sc.r.canon(start), sc.r.canon(end), sc.r.canon(innerStart), sc.r.canon(innerEnd)}
	if sc.next >= len(sc.ref) || sc.ref[sc.next] != got {
		sc.stop = true
		return
	}
	sc.next++
}

// inlineSpans ports the INLINE regex and renderInline's recursion: it returns
// every construct the renderer would format in one line, nested ones included,
// in match order. The alternatives are tried leftmost-first in the regex's
// order; all of them are lazy up to a fixed closer, which is what lets a hand
// scanner reproduce the backtracking engine exactly.
func inlineSpans(rs []rune) []span {
	var out []span
	sc := scan{out: &out}
	sc.inline(rs, 0, 0)
	return out
}

// inline scans one string at one recursion depth. base is its offset in the
// top-level line.
func (sc *scan) inline(rs []rune, base, depth int) {
	if depth > rendererMaxDepth {
		return
	}
	mark := len(sc.runs)
	sc.scanString(rs, base, depth)
	sc.runs = sc.runs[:mark]
}

// scanString is the body of inline. The no* variables memoize a failed closer
// search ("no closer at or after this index"), which keeps the scan linear on
// input that is all openers.
func (sc *scan) scanString(rs []rune, base, depth int) {
	n := len(rs)
	noBold, noBoldU, noStrike, noEm, noEmU, noClose := n+1, n+1, n+1, n+1, n+1, n+1
	closeFrom, closeAt := -1, -1 // cache: the first ] at or after closeFrom is at closeAt
	badClose := -1               // a ] whose href failed: every [ sharing it fails too
	// ticks are the backtick runs of rs, listed when the first one is met;
	// tick is the one the scan is in or behind.
	var ticks []tickRun
	tick := 0
	at := func(i int, r rune) bool { return i < n && rs[i] == r }
	// opens: the character after an opening marker must exist and be neither
	// whitespace nor the marker itself ([^\s*] and friends).
	opens := func(i int, marker rune) bool { return i < n && rs[i] != marker && !jsSpace(rs[i]) }
	boundary := func(i int) bool { // \b between rs[i-1] and rs[i]
		left := i > 0 && jsWord(rs[i-1])
		right := i < n && jsWord(rs[i])
		return left != right
	}
	// found records a construct and scans its content, which the renderer
	// formats on its own. It reports whether the scan goes on.
	found := func(kind byte, start, end, innerStart, innerEnd int) bool {
		sc.emit(kind, base+start, base+end, base+innerStart, base+innerEnd)
		if kind != 'c' && !sc.stop {
			sc.inline(rs[innerStart:innerEnd], base+innerStart, depth+1)
		}
		return !sc.stop
	}
	for i := 0; i < n; {
		switch rs[i] {
		case '`':
			// (`+)([^`][\s\S]*?)\1 — only the whole run can open: a shorter
			// prefix would leave a backtick where the code must start.
			if ticks == nil {
				ticks = sc.tickRuns(rs)
			}
			for int(ticks[tick].start+ticks[tick].n) <= i {
				tick++
			}
			// What is left of the run from here: counting it out at each of
			// its backticks would be quadratic in its length.
			t := int(ticks[tick].start+ticks[tick].n) - i
			if i+t >= n {
				i += t
				continue
			}
			if tick+1 < len(ticks) && int(ticks[tick+1].most) >= t {
				next := tick + 1
				for int(ticks[next].n) < t {
					next++
				}
				closer := int(ticks[next].start)
				if !found('c', i, closer+t, i+t, closer) {
					return
				}
				i = closer + t
				continue
			}
		case '*':
			if at(i+1, '*') && opens(i+2, '*') && i+3 < noBold {
				if j := indexPair(rs, i+3, '*'); j >= 0 {
					if !found('b', i, j+2, i+2, j) {
						return
					}
					i = j + 2
					continue
				}
				noBold = i + 3
			}
			if opens(i+1, '*') && i+2 < noEm {
				if j := indexRune(rs, i+2, '*'); j >= 0 {
					if !found('e', i, j+1, i+1, j) {
						return
					}
					i = j + 1
					continue
				}
				noEm = i + 2
			}
		case '_':
			if boundary(i) && at(i+1, '_') && opens(i+2, '_') && i+3 < noBoldU {
				j := i + 3
				for ; j+1 < n; j++ {
					if rs[j] == '_' && rs[j+1] == '_' && boundary(j+2) {
						break
					}
				}
				if j+1 < n {
					if !found('B', i, j+2, i+2, j) {
						return
					}
					i = j + 2
					continue
				}
				noBoldU = i + 3
			}
			if boundary(i) && opens(i+1, '_') && i+2 < noEmU {
				j := i + 2
				for ; j < n; j++ {
					if rs[j] == '_' && boundary(j+1) {
						break
					}
				}
				if j < n {
					if !found('E', i, j+1, i+1, j) {
						return
					}
					i = j + 1
					continue
				}
				noEmU = i + 2
			}
		case '~':
			if at(i+1, '~') && opens(i+2, '~') && i+3 < noStrike {
				if j := indexPair(rs, i+3, '~'); j >= 0 {
					if !found('s', i, j+2, i+2, j) {
						return
					}
					i = j + 2
					continue
				}
				noStrike = i + 3
			}
		case '[':
			// \[([^\]\n]+)\]\((https?://…)\) — the label runs to the first ].
			if i+1 >= noClose {
				break
			}
			if i+1 < closeFrom || i+1 > closeAt {
				closeFrom, closeAt = i+1, indexRune(rs, i+1, ']')
			}
			if closeAt < 0 {
				noClose = i + 1
				break
			}
			if closeAt == i+1 || closeAt == badClose {
				break
			}
			if end := hrefEnd(rs, closeAt+1); end >= 0 {
				if !found('l', i, end, i+1, closeAt) {
					return
				}
				i = end
				continue
			}
			badClose = closeAt
		}
		i++
	}
}

// indexRune returns the first index >= from holding r, or -1.
func indexRune(rs []rune, from int, r rune) int {
	for j := from; j < len(rs); j++ {
		if rs[j] == r {
			return j
		}
	}
	return -1
}

// indexPair returns the first index >= from where r stands twice in a row.
func indexPair(rs []rune, from int, r rune) int {
	for j := from; j+1 < len(rs); j++ {
		if rs[j] == r && rs[j+1] == r {
			return j
		}
	}
	return -1
}

// hrefEnd matches `\((https?://(?:[^\s()]|\([^\s()]*\))+)\)` at i and returns
// the index after the closing parenthesis, or -1. The repetition is greedy,
// and backing off never helps (a unit never starts with the `)` that has to
// follow), so one forward pass decides.
func hrefEnd(rs []rune, i int) int {
	n := len(rs)
	if i >= n || rs[i] != '(' {
		return -1
	}
	i++
	for _, scheme := range []string{"https://", "http://"} {
		if hasPrefixRunes(rs[i:], scheme) {
			j := i + len(scheme)
			units := 0
			for j < n {
				if rs[j] == '(' {
					k := j + 1
					for k < n && rs[k] != '(' && rs[k] != ')' && !jsSpace(rs[k]) {
						k++
					}
					if k >= n || rs[k] != ')' {
						break
					}
					j = k + 1
				} else if rs[j] == ')' || jsSpace(rs[j]) {
					break
				} else {
					j++
				}
				units++
			}
			if units > 0 && j < n && rs[j] == ')' {
				return j + 1
			}
			return -1
		}
	}
	return -1
}

func hasPrefixRunes(rs []rune, prefix string) bool {
	if len(rs) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if rs[i] != rune(prefix[i]) {
			return false
		}
	}
	return true
}

// guard is put behind a literal `*`, `_` or `~` that would otherwise open
// emphasis. Every opener of the renderer's grammar demands a character after
// the marker that is not whitespace (`\*[^\s*]`, `\b_[^\s_]`, `~~[^\s~]`), and
// U+FEFF is whitespace to JavaScript's \s while having no width: the marker
// stays the character the author typed and can no longer open anything. That
// is what keeps "Spieler*innen und Bürger*innen" in ASCII asterisks instead of
// lookalikes. The input never holds this rune itself: inlineBuf.text collapses
// it as whitespace.
const guard rune = 0xFEFF

// Restore states of one sentinel, in the order they are preferred, and two
// marks the passes of resolve leave on it.
const (
	asSafe  uint8 = iota // the lookalike
	asReal               // the character itself
	asGuard              // the character with the guard behind it
	asMask  uint8 = 3

	markPending uint8 = 4 // its class could not be restored as a whole
	markGuarded uint8 = 8 // it was restored with a guard
)

// lineTrials is how many trial scans one line gets to restore literal markup
// characters that could not be restored a class at a time. Every scan is one
// pass over the line, so with the passes every line gets (the reference, all
// at once, each class plain and guarded) a line costs at most a fixed number
// of passes over its own length, whatever it holds: the cost of a text is
// proportional to its size, and there is no allowance a short text of nothing
// but markers could spend in full. What the trials do not reach keeps its
// lookalikes.
const lineTrials = 10

// resolver turns the sentinels of finished lines into output characters. It
// belongs to one conversion and keeps its buffers between lines: restoring
// tries a line many times over, and a megabyte line must not cost a fresh
// megabyte each time.
type resolver struct {
	// line is where a caller renders the line to resolve.
	line []byte
	// src is the line as runes, state what each sentinel in it is written as,
	// and out the line written under those states.
	src   []rune
	state []uint8
	out   []rune
	// guards has a bit for every position of out that holds a guard, and rank
	// the number of guards before each word of it. Without its guards a line
	// under any states has a rune for every rune of src, which is how spans
	// found in out are compared with the reference's.
	guards   []uint64
	rank     []int32
	anyGuard bool
	// ref are the spans of the reference: the line with every sentinel as its
	// lookalike, where only the converter's own markers format.
	ref []span
	// runs is the scanner's list of backtick runs, kept between scans.
	runs []tickRun
	// idx lists the sentinels a restore pass works on, and steps counts the
	// characters all scans of the conversion went over: see Result.Work.
	idx   []int32
	steps int
	// lines is the slice inlineBuf.lines returns, reused from call to call.
	lines []string
}

// canon maps a position in out to the position it has without the guards.
func (r *resolver) canon(p int) int32 {
	if !r.anyGuard {
		return int32(p)
	}
	w := p >> 6
	return int32(p) - r.rank[w] - int32(bits.OnesCount64(r.guards[w]&(1<<(p&63)-1)))
}

// guardable reports whether the sentinel at i can take a guard: it is of a
// class whose opener the guard defeats, and something that is not whitespace
// follows it (only then could it open at all, and only then the guard is not
// left dangling at the end of a line, where trimming would eat it).
func (r *resolver) guardable(i int) bool {
	switch r.src[i] {
	case phStar, phUnder, phTilde:
		return i+1 < len(r.src) && !jsSpace(r.src[i+1])
	}
	return false
}

// build writes the line under the current states into out.
func (r *resolver) build() {
	out := r.out[:0]
	r.anyGuard = false
	for i, c := range r.src {
		if !isSentinel(c) {
			out = append(out, c)
			continue
		}
		st := r.state[i] & asMask
		if st == asSafe {
			out = append(out, phSafe[c-phStar])
			continue
		}
		out = append(out, phReal[c-phStar])
		if st == asGuard && r.guardable(i) {
			if !r.anyGuard {
				r.anyGuard = true
				clear(r.guards)
			}
			r.guards[len(out)>>6] |= 1 << (len(out) & 63)
			out = append(out, guard)
		}
	}
	r.out = out
	if r.anyGuard {
		sum := int32(0)
		for w, g := range r.guards {
			r.rank[w] = sum
			sum += int32(bits.OnesCount64(g))
		}
	}
}

// same reports whether the renderer formats the line under the current states
// exactly as it formats the reference.
func (r *resolver) same() bool {
	r.steps += len(r.src)
	r.build()
	sc := scan{ref: r.ref, r: r, runs: r.runs}
	sc.inline(r.out, 0, 0)
	r.runs = sc.runs[:0]
	return !sc.stop && sc.next == len(r.ref)
}

// setClass sets the state of every sentinel of one class, and its marks.
func (r *resolver) setClass(class rune, st uint8) {
	for i, c := range r.src {
		if c == class {
			r.state[i] = st
		}
	}
}

// setAll sets the state of every sentinel.
func (r *resolver) setAll(st uint8) {
	for i, c := range r.src {
		if isSentinel(c) {
			r.state[i] = st
		}
	}
}

// grow returns s with room for n elements, its length zero.
func grow[T any](s []T, n int) []T {
	if cap(s) >= n {
		return s[:0]
	}
	return make([]T, 0, max(n, 2*cap(s)))
}

// resolveLine resolves one line outside a conversion.
func resolveLine(s string) string {
	var r resolver
	return r.resolve([]byte(s))
}

// resolve turns the sentinels of one finished inline line into output
// characters. The reference is the line with every sentinel as its lookalike:
// there only the converter's own markers format. A sentinel may become the
// real character exactly when the renderer's formatting stays identical to
// that reference. All at once is tried first (ordinary prose passes), then
// character class by class — plain, then with a guard behind each marker —
// then group by group within lineTrials (see refine). Guards that turn out not
// to be needed are taken back the same way; whatever could not be restored at
// all keeps its lookalike, which is left for the cases where the character
// really would pair up with markup: a literal `*` inside the converter's own
// emphasis, a backtick or a bracket (no guard exists for those).
//
// Every step is one pass over the line and their number is fixed, so the cost
// of a line is proportional to its length.
func (r *resolver) resolve(line []byte) string {
	if !hasSentinel(line) {
		return string(line)
	}
	n := utf8.RuneCount(line)
	r.src = grow(r.src, n)
	var present [phEnd - phStar]bool
	// guards is how many guards the line can take at most: one behind every
	// sentinel of a class that has them.
	guards := 0
	for len(line) > 0 {
		c, size := utf8.DecodeRune(line)
		line = line[size:]
		r.src = append(r.src, c)
		if isSentinel(c) {
			present[c-phStar] = true
			if c == phStar || c == phUnder || c == phTilde {
				guards++
			}
		}
	}
	r.state = grow(r.state, n)[:n]
	clear(r.state)
	r.out = grow(r.out, n+guards)
	words := (n+guards)>>6 + 2
	r.guards, r.rank = grow(r.guards, words)[:words], grow(r.rank, words)[:words]
	r.steps += 2 * n
	r.build()
	r.ref = r.ref[:0]
	sc := scan{out: &r.ref, runs: r.runs}
	sc.inline(r.out, 0, 0)
	r.runs = sc.runs[:0]

	r.setAll(asReal)
	if r.same() {
		return string(r.out)
	}
	r.setAll(asSafe)

	pending, guarded := false, false
	// built: out is the line under the current states.
	built := false
	for class := phStar; class < phEnd; class++ {
		if !present[class-phStar] {
			continue
		}
		r.setClass(class, asReal)
		if built = r.same(); built {
			continue
		}
		if class == phStar || class == phUnder || class == phTilde {
			r.setClass(class, asGuard|markGuarded)
			if built = r.same(); built {
				guarded = true
				continue
			}
		}
		r.setClass(class, asSafe|markPending)
		pending = true
	}
	trials := lineTrials
	if pending {
		ok, any := r.refine(markPending, &trials)
		built = ok
		guarded = guarded || any
	}
	if guarded && trials > 0 {
		built, _ = r.refine(markGuarded, &trials)
	}
	if !built {
		r.steps += n
		r.build()
	}
	return string(r.out)
}

// refine restores the sentinels carrying mark as far as the trials reach:
// pending ones (markPending) to the real character or, one alone, to the
// character with a guard; guarded ones (markGuarded) to the character without
// its guard. It works on groups: a whole stretch of them is tried at once, and
// only a stretch that fails is split in two. A line with one character that
// has to stay as it is gets all the others back but a handful around it,
// whatever its length, and a line where nothing can be restored costs the
// trials and no more.
//
// It reports whether out holds the line under the states it leaves, and
// whether it wrote a guard.
func (r *resolver) refine(mark uint8, trials *int) (built, guarded bool) {
	idx := r.idx[:0]
	for i := range r.src {
		if r.state[i]&mark == 0 || (mark == markGuarded && (r.state[i]&asMask != asGuard || !r.guardable(i))) {
			continue
		}
		idx = push(idx, int32(i))
	}
	r.idx = idx
	if len(idx) == 0 {
		return false, false
	}
	back := asSafe | markPending
	if mark == markGuarded {
		back = asGuard | markGuarded
	}
	set := func(lo, hi int, st uint8) {
		for _, i := range idx[lo:hi] {
			r.state[i] = st
		}
	}
	// The stretches wait in a queue, so the two halves of a failed stretch
	// are both tried before either is split further: the half that holds
	// nothing in the way is restored in one trial, and the trials close in on
	// what has to stay. Each trial adds at most two stretches.
	type stretch struct{ lo, hi int }
	var queue [2*lineTrials + 2]stretch
	head, tail := 0, 0
	split := func(s stretch) {
		mid := (s.lo + s.hi) / 2
		queue[tail], queue[tail+1] = stretch{s.lo, mid}, stretch{mid, s.hi}
		tail += 2
	}
	// All of them at once is what the class passes tried.
	if len(idx) > 1 {
		split(stretch{0, len(idx)})
	} else {
		queue[0], tail = stretch{0, 1}, 1
	}
	for head < tail && *trials > 0 {
		s := queue[head]
		head++
		*trials--
		set(s.lo, s.hi, asReal)
		if built = r.same(); built {
			continue
		}
		set(s.lo, s.hi, back)
		if s.hi-s.lo > 1 {
			split(s)
			continue
		}
		if i := int(idx[s.lo]); mark == markPending && *trials > 0 && r.guardable(i) {
			*trials--
			r.state[i] = asGuard | markGuarded
			if built = r.same(); built {
				guarded = true
				continue
			}
			r.state[i] = back
		}
	}
	return built, guarded
}

// hasSentinel reports whether b holds one of the sentinel runes, which are
// the three bytes EE 80 80 to EE 80 85.
func hasSentinel(b []byte) bool {
	for {
		i := bytes.IndexByte(b, 0xEE)
		if i < 0 || i+2 >= len(b) {
			return false
		}
		if b[i+1] == 0x80 && b[i+2] >= 0x80 && b[i+2] < 0x80+byte(phEnd-phStar) {
			return true
		}
		b = b[i+1:]
	}
}

// zeroWidth is put in front of a text line that would otherwise open a block.
// Every block pattern of the renderer is anchored on optional spaces and the
// marker; U+200B is not whitespace to JavaScript, so it breaks the anchor
// without showing.
const zeroWidth = "\u200b"

// guardLine protects one line of paragraph text from being read as block
// syntax: a heading, quote, list item, fence, rule or table delimiter row. The
// converter never writes block syntax into paragraph text itself, so whatever
// looks like it there came from the source text.
func guardLine(line string) string {
	if startsBlock(line) {
		return zeroWidth + line
	}
	return line
}

// guardBytes is the guard as it stands in a line.
const guardBytes = "\ufeff"

// startsBlock ports the renderer's line-start patterns (FENCE_OPEN, HEADING,
// HR, QUOTE, LIST and the table delimiter row) for a line that is already
// trimmed and holds no whitespace but ASCII spaces and guards. The TASK
// pattern applies to list items only and is ported by taskStart. It errs on
// the side of guarding: any numbered marker counts, as inside a list item,
// and any line made only of rule and delimiter characters does.
func startsBlock(line string) bool {
	// A guard is whitespace to the renderer's block patterns as well: "*" with
	// one behind it is a bullet marker like "* ". All patterns but the last
	// are decided by the first few characters of the line.
	head := line
	if len(head) > 64 {
		head = head[:64]
	}
	if strings.Contains(head, guardBytes) {
		head = strings.ReplaceAll(head, guardBytes, " ")
	}
	return blockHead(head) || ruleLine(line)
}

func blockHead(line string) bool {
	if line == "" {
		return false
	}
	if line[0] == '>' || strings.HasPrefix(line, "```") {
		return true
	}
	if n := len(line) - len(strings.TrimLeft(line, "#")); n >= 1 && n <= 6 && n < len(line) && line[n] == ' ' {
		return true
	}
	if (line[0] == '-' || line[0] == '*' || line[0] == '+') && len(line) > 1 && line[1] == ' ' {
		return true
	}
	d := len(line) - len(strings.TrimLeft(line, "0123456789"))
	return d >= 1 && d <= 9 && d+1 < len(line) && (line[d] == '.' || line[d] == ')') && line[d+1] == ' '
}

// ruleLine reports a rule ("---", "* * *"), a lone dash that a list marker in
// front would turn into one ("- - -"), or a delimiter row ("--|--") under a
// line with a pipe: a line of nothing but those characters, spaces and guards.
func ruleLine(line string) bool {
	marks := false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '-', '*', '_':
			marks = true
		case '|', ':', ' ':
		default:
			if !strings.HasPrefix(line[i:], guardBytes) {
				return false
			}
			i += len(guardBytes) - 1
		}
	}
	return marks
}

// defuseScript breaks every "<script", in any case, with a zero-width space
// after the bracket. The renderer shows raw HTML as inert
// text, so this is belt and braces: no output of this package ever carries the
// tag, even as text the source had escaped.
func defuseScript(s string) string {
	const tag = "<script"
	if len(s) < len(tag) {
		return s
	}
	var b strings.Builder
	last := 0
	for i := 0; i+len(tag) <= len(s); i++ {
		if s[i] == '<' && strings.EqualFold(s[i:i+len(tag)], tag) {
			b.WriteString(s[last : i+1])
			b.WriteString(zeroWidth)
			last = i + 1
		}
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

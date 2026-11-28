package htmlmd

import (
	"slices"
	"strings"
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

// restoreBudget bounds the work of the one-by-one restore pass: at most
// restoreBudget/len(line) trial scans, so a multi-megabyte line of marker soup
// costs a handful of linear scans instead of one per character.
const restoreBudget = 2_000_000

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
	start, end           int
	innerStart, innerEnd int
}

// inlineSpans ports the INLINE regex and renderInline's recursion: it returns
// every construct the renderer would format in one line, nested ones included,
// in match order. The alternatives are tried leftmost-first in the regex's
// order; all of them are lazy up to a fixed closer, which is what lets a hand
// scanner reproduce the backtracking engine exactly.
func inlineSpans(rs []rune) []span {
	var out []span
	scanInline(rs, 0, 0, &out)
	return out
}

// scanInline scans one string at one recursion depth. base is its offset in
// the top-level line. The no* variables memoize a failed closer search ("no
// closer at or after this index"), which keeps the scan linear on input that
// is all openers.
func scanInline(rs []rune, base, depth int, out *[]span) {
	if depth > rendererMaxDepth {
		return
	}
	n := len(rs)
	noBold, noBoldU, noStrike, noEm, noEmU, noClose := n+1, n+1, n+1, n+1, n+1, n+1
	closeFrom, closeAt := -1, -1 // cache: the first ] at or after closeFrom is at closeAt
	badClose := -1               // a ] whose href failed: every [ sharing it fails too
	var noTicks map[int]int
	at := func(i int, r rune) bool { return i < n && rs[i] == r }
	// opens: the character after an opening marker must exist and be neither
	// whitespace nor the marker itself ([^\s*] and friends).
	opens := func(i int, marker rune) bool { return i < n && rs[i] != marker && !jsSpace(rs[i]) }
	boundary := func(i int) bool { // \b between rs[i-1] and rs[i]
		left := i > 0 && jsWord(rs[i-1])
		right := i < n && jsWord(rs[i])
		return left != right
	}
	emit := func(kind byte, start, end, innerStart, innerEnd int) {
		*out = append(*out, span{kind, base + start, base + end, base + innerStart, base + innerEnd})
		if kind != 'c' {
			scanInline(rs[innerStart:innerEnd], base+innerStart, depth+1, out)
		}
	}
	for i := 0; i < n; {
		switch rs[i] {
		case '`':
			// (`+)([^`][\s\S]*?)\1 — only the whole run can open: a shorter
			// prefix would leave a backtick where the code must start.
			t := 1
			for at(i+t, '`') {
				t++
			}
			if i+t >= n {
				i += t
				continue
			}
			if from := i + t + 1; from < noTicks[t] || noTicks[t] == 0 {
				found := -1
				run := 0
				for j := from; j < n; j++ {
					if rs[j] != '`' {
						run = 0
						continue
					}
					if run++; run == t {
						found = j - t + 1
						break
					}
				}
				if found >= 0 {
					emit('c', i, found+t, i+t, found)
					i = found + t
					continue
				}
				if noTicks == nil {
					noTicks = map[int]int{}
				}
				noTicks[t] = from
			}
		case '*':
			if at(i+1, '*') && opens(i+2, '*') && i+3 < noBold {
				if j := indexPair(rs, i+3, '*'); j >= 0 {
					emit('b', i, j+2, i+2, j)
					i = j + 2
					continue
				}
				noBold = i + 3
			}
			if opens(i+1, '*') && i+2 < noEm {
				if j := indexRune(rs, i+2, '*'); j >= 0 {
					emit('e', i, j+1, i+1, j)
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
					emit('B', i, j+2, i+2, j)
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
					emit('E', i, j+1, i+1, j)
					i = j + 1
					continue
				}
				noEmU = i + 2
			}
		case '~':
			if at(i+1, '~') && opens(i+2, '~') && i+3 < noStrike {
				if j := indexPair(rs, i+3, '~'); j >= 0 {
					emit('s', i, j+2, i+2, j)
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
				emit('l', i, end, i+1, closeAt)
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

// Restore states of one sentinel, in the order they are preferred.
const (
	asSafe  uint8 = iota // the lookalike
	asReal               // the character itself
	asGuard              // the character with the guard behind it
)

// lineState is one candidate rendering of a line: per sentinel, what it is
// written as.
type lineState struct {
	src   []rune
	state []uint8
	ref   []span
}

// guardable reports whether the sentinel at i can take a guard: it is of a
// class whose opener the guard defeats, and something that is not whitespace
// follows it (only then could it open at all, and only then the guard is not
// left dangling at the end of a line, where trimming would eat it).
func (l *lineState) guardable(i int) bool {
	switch l.src[i] {
	case phStar, phUnder, phTilde:
		return i+1 < len(l.src) && !jsSpace(l.src[i+1])
	}
	return false
}

// build writes the line under the current states. bounds maps every position
// between two runes of the output to the position in src it corresponds to (a
// guard shares the far side of its marker), so spans found in the output can
// be compared with spans of the reference.
func (l *lineState) build() (out []rune, bounds []int) {
	out = make([]rune, 0, len(l.src)+8)
	bounds = make([]int, 1, len(l.src)+9)
	for i, r := range l.src {
		if !isSentinel(r) {
			out = append(out, r)
			bounds = append(bounds, i+1)
			continue
		}
		if l.state[i] == asSafe {
			out = append(out, phSafe[r-phStar])
			bounds = append(bounds, i+1)
			continue
		}
		out = append(out, phReal[r-phStar])
		bounds = append(bounds, i+1)
		if l.state[i] == asGuard && l.guardable(i) {
			out = append(out, guard)
			bounds = append(bounds, i+1)
		}
	}
	return out, bounds
}

// same reports whether the renderer formats the line under the current states
// exactly as it formats the reference.
func (l *lineState) same() bool {
	out, bounds := l.build()
	spans := inlineSpans(out)
	if len(spans) != len(l.ref) {
		return false
	}
	for i, s := range spans {
		if (span{s.kind, bounds[s.start], bounds[s.end], bounds[s.innerStart], bounds[s.innerEnd]}) != l.ref[i] {
			return false
		}
	}
	return true
}

func (l *lineState) setAll(idx []int, st uint8) {
	for _, i := range idx {
		l.state[i] = st
	}
}

// resolveLine turns the sentinels of one finished inline line into output
// characters. The reference is the line with every sentinel as its lookalike:
// there only the converter's own markers format. A sentinel may become the
// real character exactly when the renderer's formatting stays identical to
// that reference. All at once is tried first (ordinary prose passes), then
// character class by class — plain, then with a guard behind each marker —
// then one by one within a work budget. Guards that turn out not to be needed
// are taken back; whatever could not be restored at all keeps its lookalike,
// which is left for the cases where the character really would pair up with
// markup: a literal `*` inside the converter's own emphasis, a backtick or a
// bracket (no guard exists for those).
func resolveLine(s string) string {
	if !strings.ContainsFunc(s, isSentinel) {
		return s
	}
	l := &lineState{src: []rune(s)}
	l.state = make([]uint8, len(l.src))
	var idx []int
	for i, r := range l.src {
		if isSentinel(r) {
			idx = append(idx, i)
		}
	}
	out, _ := l.build()
	l.ref = inlineSpans(out)
	finish := func() string {
		out, _ := l.build()
		return string(out)
	}

	l.setAll(idx, asReal)
	if l.same() {
		return finish()
	}
	l.setAll(idx, asSafe)

	var pending, guarded []int
	for class := phStar; class < phEnd; class++ {
		var mine []int
		for _, i := range idx {
			if l.src[i] == class {
				mine = append(mine, i)
			}
		}
		if len(mine) == 0 {
			continue
		}
		l.setAll(mine, asReal)
		if l.same() {
			continue
		}
		if class == phStar || class == phUnder || class == phTilde {
			l.setAll(mine, asGuard)
			if l.same() {
				guarded = append(guarded, mine...)
				continue
			}
		}
		l.setAll(mine, asSafe)
		pending = append(pending, mine...)
	}
	slices.Sort(pending)
	trials := restoreBudget / len(l.src)
	try := func(i int, st uint8) bool {
		if trials <= 0 {
			return false
		}
		trials--
		prev := l.state[i]
		l.state[i] = st
		if l.same() {
			return true
		}
		l.state[i] = prev
		return false
	}
	for _, i := range pending {
		if try(i, asReal) {
			continue
		}
		if l.guardable(i) && try(i, asGuard) {
			guarded = append(guarded, i)
		}
	}
	slices.Sort(guarded)
	for _, i := range guarded {
		if l.guardable(i) {
			try(i, asReal)
		}
	}
	return finish()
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
	// A guard is whitespace to the renderer's block patterns as well: "*" with
	// one behind it is a bullet marker like "* ".
	if startsBlock(strings.ReplaceAll(line, string(guard), " ")) {
		return zeroWidth + line
	}
	return line
}

// startsBlock ports the renderer's line-start patterns (FENCE_OPEN, HEADING,
// HR, QUOTE, LIST and the table delimiter row) for a line that is already
// trimmed and holds only ASCII spaces as whitespace (guardLine turns guards
// into spaces first). The TASK pattern applies to list items only and is
// ported by taskStart. It errs on the side of
// guarding: any numbered marker counts, as inside a list item, and any line
// made only of rule and delimiter characters does.
func startsBlock(line string) bool {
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
	if d := len(line) - len(strings.TrimLeft(line, "0123456789")); d >= 1 && d <= 9 && d+1 < len(line) && (line[d] == '.' || line[d] == ')') && line[d+1] == ' ' {
		return true
	}
	// A rule ("---", "* * *"), a lone dash that a list marker in front would
	// turn into one ("- - -"), or a delimiter row ("--|--") under a line with
	// a pipe.
	return strings.Trim(line, "-*_|: ") == "" && strings.ContainsAny(line, "-*_")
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

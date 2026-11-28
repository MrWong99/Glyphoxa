package htmlmd

import (
	"slices"
	"strings"
	"testing"
)

// TestInlineSpans pins the port of the renderer's INLINE regex
// (web/src/components/ui/Markdown.tsx) on the cases where a hand scanner and a
// backtracking regex could disagree. The port as a whole was checked against
// the real component: 60 000 random documents of markup-character soup were
// converted, rendered with react-dom/server, and compared element by element
// with what the source HTML formatted — which is not something the default
// suite can repeat, so these cases keep the port from drifting.
func TestInlineSpans(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want string // kind@start-end, in match order
	}{
		{"plain", ""},
		{"*a*", "e@0-3"},
		{"* a*", ""},
		{"*a *", "e@0-4"},
		{"**a**", "b@0-5"},
		{"***a***", "b@1-6"},
		{"**a***", "b@0-5"},
		{"*a**b**", "e@0-3 e@3-6"},
		{"*a***b**", "e@0-3 b@3-8"},
		{"**a *b* c**", "b@0-11 e@4-7"},
		{"**_a_**", "b@0-7 E@2-5"},
		{"snake_case_name", ""},
		{"_a_", "E@0-3"},
		{"x_a_", ""},
		{"_a_x _b_", "E@0-8"},
		{"__a__", "B@0-5"},
		{"a__b__", ""},
		{"~~a~~", "s@0-5"},
		{"~~ a~~", ""},
		{"`a`", "c@0-3"},
		{"``a`b``", "c@0-7"},
		{"``a`", "c@1-4"},
		{"`a``", "c@0-3"},
		{"```a", ""},
		{"`*a*`", "c@0-5"},
		{"*a `b*c`", "e@0-6"},
		{"[a](https://e.com)", "l@0-18"},
		{"[a](http://e.com/x_(y)_z)", "l@0-25"},
		{"[a](https://e.com/(()", ""},
		{"[a](ftp://e.com)", ""},
		{"[a](https://)", ""},
		{"[a](https://e .com)", ""},
		{"[](https://e.com)", ""},
		{"[[a](https://e.com)", "l@0-19"},
		{"[a]b](https://e.com)", ""},
		{"[*a*](https://e.com)", "l@0-20 e@1-4"},
		{"*[a](https://e.com/*)*", "e@0-20"},
		{"*[a](https://e.com/)*", "e@0-21 l@1-20"},
		{"a *b*", "e@2-5"},
		{"* b*", ""},
		{"é_a_", "E@1-4"},
	}
	for _, tc := range tests {
		var parts []string
		for _, s := range inlineSpans([]rune(tc.in)) {
			parts = append(parts, string(s.kind)+"@"+itoa(int(s.start))+"-"+itoa(int(s.end)))
		}
		if got := strings.Join(parts, " "); got != tc.want {
			t.Errorf("inlineSpans(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// TestInlineSpansDepth: the renderer stops recursing past its maxDepth, and
// the port stops with it.
func TestInlineSpansDepth(t *testing.T) {
	t.Parallel()
	in := "**a *b ~~c _d [e `f` e](https://x.y) d_ c~~ b* a**"
	got := inlineSpans([]rune(in))
	if len(got) != rendererMaxDepth+1 {
		t.Errorf("got %d nested spans, want %d: %+v", len(got), rendererMaxDepth+1, got)
	}
}

func TestResolveLine(t *testing.T) {
	t.Parallel()
	ph := func(s string) string {
		return strings.Map(toSentinel, s)
	}
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"no sentinels", "**a**", "**a**"},
		{"harmless ones all come back", ph("a_b * c [d] ~ `"), "a_b * c [d] ~ `"},
		{"an opener is guarded", ph("*a*"), "*" + feff + "a*"},
		{"gender stars keep the asterisk", ph("Bürger*innen, Spieler*innen"), "Bürger*" + feff + "innen, Spieler*innen"},
		{"a literal star inside real emphasis has no guard to take", "*a " + ph("*") + " b*", "*a ∗ b*"},
		{"one class needs help, the others come back", ph("*a* x_y [z]"), "*" + feff + "a* x_y [z]"},
		{"literal next to a real marker", "*" + ph("*") + "a*", "*∗a*"},
		// The delimiter of a code span must not grow by the literal backticks
		// beside it: the span would stay put and eat them.
		{"backticks hugging a code span", "`" + ph("```") + "x" + ph("```") + "`", "`ˋˋˋxˋˋˋ`"},
		{"bracket inside a link label", "[a" + ph("]") + "b](https://e.com)", "[a］b](https://e.com)"},
	}
	for _, tc := range tests {
		if got := resolveLine(tc.in); got != tc.want {
			t.Errorf("%s: resolveLine = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestResolveLineKeepsFormatting is the property resolveLine exists for, over
// generated lines: whatever it restores, the renderer formats the line exactly
// as it formats the fully neutralized one.
func TestResolveLineKeepsFormatting(t *testing.T) {
	t.Parallel()
	alphabet := []rune("ab *_`~[]()" + string([]rune{phStar, phStar, phUnder, phUnder, phTick, phTilde, phTilde, phOpen, phClose}))
	seed := uint64(1)
	next := func(n int) int {
		seed = seed*6364136223846793005 + 1442695040888963407
		return int((seed >> 33) % uint64(n))
	}
	for i := 0; i < 20000; i++ {
		line := make([]rune, 1+next(24))
		for j := range line {
			line[j] = alphabet[next(len(alphabet))]
		}
		if next(4) == 0 {
			line = append(line, []rune("](https://e.com)")...)
		}
		in := string(line)
		neutral := strings.Map(func(r rune) rune {
			if isSentinel(r) {
				return phSafe[r-phStar]
			}
			return r
		}, in)
		got := resolveLine(in)
		if strings.ContainsFunc(got, isSentinel) {
			t.Fatalf("resolveLine(%q) = %q leaks a sentinel", in, got)
		}
		// A guard has no width: positions are compared with the guards
		// counted out, and apart from them the line must be the neutral one
		// character for character (lookalike or the real thing).
		runes := []rune(got)
		before := make([]int32, len(runes)+1)
		for j, r := range runes {
			before[j+1] = before[j]
			if r == guard {
				before[j+1]++
			}
		}
		spans := inlineSpans(runes)
		for j, s := range spans {
			spans[j] = span{s.kind, s.start - before[s.start], s.end - before[s.end], s.innerStart - before[s.innerStart], s.innerEnd - before[s.innerEnd]}
		}
		if !slices.Equal(spans, inlineSpans([]rune(neutral))) {
			t.Fatalf("resolveLine(%q) = %q formats differently from %q", in, got, neutral)
		}
		if a, b := len([]rune(strings.ReplaceAll(got, feff, ""))), len([]rune(neutral)); a != b {
			t.Fatalf("resolveLine(%q) = %q: %d runes without guards, want %d", in, got, a, b)
		}
	}
}

func TestStartsBlock(t *testing.T) {
	t.Parallel()
	yes := []string{"# a", "###### a", "> a", ">a", "- a", "* a", "+ a", "1. a", "123456789) a", "```", "```go", "---", "- - -", "***", "_ _ _", "-", "*", "--|--", "| --- | :-: |", ":-"}
	no := []string{"", "a", "#a", "####### a", "-a", "1.a", "1 . a", "1234567890. a", "``", "a - b", "|", "| a |", "+", "1.", "2024. A year"[:5]}
	for _, s := range yes {
		if !startsBlock(s) {
			t.Errorf("startsBlock(%q) = false, want true", s)
		}
	}
	for _, s := range no {
		if startsBlock(s) {
			t.Errorf("startsBlock(%q) = true, want false", s)
		}
	}
}

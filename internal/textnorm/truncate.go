package textnorm

// TruncateRunes returns s truncated to at most max runes on a rune boundary
// (never splitting a multibyte UTF-8 codepoint), with no ellipsis appended.
// If max <= 0 or s already has at most max runes, s is returned unchanged.
func TruncateRunes(s string, max int) string {
	if max <= 0 {
		return s
	}
	count := 0
	for i := range s {
		if count == max {
			return s[:i]
		}
		count++
	}
	return s
}

// TruncateRunesEllipsis returns s truncated to at most max runes, appending a
// trailing horizontal ellipsis ("…") when s was cut (so a cut result has max+1
// runes). If max <= 0 or s already has at most max runes, s is returned
// unchanged.
func TruncateRunesEllipsis(s string, max int) string {
	cut := TruncateRunes(s, max)
	if len(cut) == len(s) {
		return s
	}
	return cut + "…"
}

// FitRunes truncates s so the returned string has at most max runes INCLUDING
// the trailing horizontal ellipsis ("…") appended when s is cut. Unlike
// [TruncateRunesEllipsis] (whose cut output is max+1 runes), FitRunes enforces
// a strict total rune ceiling: max <= 0 returns "", max == 1 returns the first
// rune without an ellipsis, and max >= 2 returns the first max-1 runes plus "…".
func FitRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	cutAt := -1
	count := 0
	for i := range s {
		if count == max-1 {
			cutAt = i
		}
		if count == max {
			if max == 1 {
				return s[:i]
			}
			return s[:cutAt] + "…"
		}
		count++
	}
	return s
}

// EstimateTokens returns the ceil(runes/4) per-direction token-count estimate
// (ADR-0045: the ~4-characters-per-token heuristic used when a provider reports
// no usage). Non-positive rune counts return 0.
func EstimateTokens(runes int) int {
	if runes <= 0 {
		return 0
	}
	return (runes + 3) / 4
}

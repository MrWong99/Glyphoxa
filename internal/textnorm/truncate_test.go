package textnorm_test

import (
	"testing"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/internal/textnorm"
)

func TestTruncateRunes(t *testing.T) {
	cases := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"empty zero", "", 0, ""},
		{"empty positive", "", 5, ""},
		{"negative max returns unchanged", "hello", -1, "hello"},
		{"zero max returns unchanged", "hello", 0, "hello"},
		{"shorter than max", "hello", 10, "hello"},
		{"exact length", "hello", 5, "hello"},
		{"ascii cut", "hello world", 5, "hello"},
		{"single rune cut", "ab", 1, "a"},
		{"single rune exact", "a", 1, "a"},
		{"preserves trailing space", "hello world", 6, "hello "},
		{"multibyte german exact", "äöü", 3, "äöü"},
		{"multibyte german cut", "äöüstraße", 4, "äöüs"},
		{"multibyte cjk cut", "日本語テスト", 3, "日本語"},
		{"four-byte emoji cut", "🎲🐉⚔🛡", 2, "🎲🐉"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := textnorm.TruncateRunes(tc.in, tc.max)
			if got != tc.want {
				t.Errorf("TruncateRunes(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("TruncateRunes(%q, %d) produced invalid UTF-8: %q", tc.in, tc.max, got)
			}
		})
	}
}

func TestTruncateRunesEllipsis(t *testing.T) {
	cases := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"empty zero", "", 0, ""},
		{"empty positive", "", 5, ""},
		{"negative max returns unchanged", "hello", -3, "hello"},
		{"zero max returns unchanged", "hello", 0, "hello"},
		{"shorter than max", "hello", 10, "hello"},
		{"exact length no ellipsis", "hello", 5, "hello"},
		{"ascii cut adds ellipsis", "hello world", 5, "hello…"},
		{"single rune cut", "ab", 1, "a…"},
		{"single rune exact", "a", 1, "a"},
		{"preserves space before ellipsis", "hello world", 6, "hello …"},
		{"multibyte german exact", "äöü", 3, "äöü"},
		{"multibyte german cut", "äöüstraße", 3, "äöü…"},
		{"four-byte emoji cut", "🎲🐉⚔", 2, "🎲🐉…"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := textnorm.TruncateRunesEllipsis(tc.in, tc.max)
			if got != tc.want {
				t.Errorf("TruncateRunesEllipsis(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("TruncateRunesEllipsis(%q, %d) produced invalid UTF-8: %q", tc.in, tc.max, got)
			}
		})
	}
}

func TestFitRunes(t *testing.T) {
	cases := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"empty zero", "", 0, ""},
		{"empty positive", "", 5, ""},
		{"negative max returns empty", "hello", -1, ""},
		{"zero max returns empty", "hello", 0, ""},
		{"max 1 exact", "a", 1, "a"},
		{"max 1 cut has no ellipsis", "ab", 1, "a"},
		{"max 1 multibyte cut", "äö", 1, "ä"},
		{"max 2 exact", "ab", 2, "ab"},
		{"max 2 cut fits ellipsis in budget", "abc", 2, "a…"},
		{"max 2 multibyte cut", "äöü", 2, "ä…"},
		{"exact length no ellipsis", "hello", 5, "hello"},
		{"ascii cut fits in max runes", "hello world", 5, "hell…"},
		{"multibyte german cut", "äöüstraße", 4, "äöü…"},
		{"four-byte emoji cut", "🎲🐉⚔🛡", 3, "🎲🐉…"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := textnorm.FitRunes(tc.in, tc.max)
			if got != tc.want {
				t.Errorf("FitRunes(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("FitRunes(%q, %d) produced invalid UTF-8: %q", tc.in, tc.max, got)
			}
			if tc.max >= 0 && utf8.RuneCountInString(got) > tc.max {
				t.Errorf("FitRunes(%q, %d) has %d runes, exceeds max %d", tc.in, tc.max, utf8.RuneCountInString(got), tc.max)
			}
		})
	}
}

func TestEstimateTokens(t *testing.T) {
	cases := []struct {
		name  string
		runes int
		want  int
	}{
		{"negative", -5, 0},
		{"zero", 0, 0},
		{"one", 1, 1},
		{"three", 3, 1},
		{"four", 4, 1},
		{"five", 5, 2},
		{"eight", 8, 2},
		{"nine", 9, 3},
		{"large", 1001, 251},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := textnorm.EstimateTokens(tc.runes); got != tc.want {
				t.Errorf("EstimateTokens(%d) = %d, want %d", tc.runes, got, tc.want)
			}
		})
	}
}

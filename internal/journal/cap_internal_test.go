package journal

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCapFromStart(t *testing.T) {
	cases := []struct {
		name, in string
		limit    int
		want     string
	}{
		{"under the limit", "a\nb\n", 10, "a\nb\n"},
		{"exactly the limit", "aa\nbb\n", 6, "aa\nbb\n"},
		{"over: cut forward to a line start", "first\nsecond\nthird\n", 10, "third\n"},
		{"cut lands on a line start", "aa\nbb\ncc\n", 6, "cc\n"},
		{"cut lands just after a newline keeps the partial-free tail", "aa\nbb\ncc\n", 7, "bb\ncc\n"},
		{"one line longer than the limit keeps its tail", strings.Repeat("x", 20) + "\n", 5, "xxxx\n"},
	}
	for _, c := range cases {
		if got := capFromStart(c.in, c.limit); got != c.want {
			t.Errorf("%s: capFromStart(%q, %d) = %q, want %q", c.name, c.in, c.limit, got, c.want)
		}
	}

	// A single over-long line of multi-byte text is cut on a rune boundary.
	got := capFromStart(strings.Repeat("ä", 50), 11)
	if !utf8.ValidString(got) || len(got) > 11 || got == "" {
		t.Errorf("multi-byte tail = %q (%d bytes), want valid UTF-8 within 11 bytes", got, len(got))
	}
}

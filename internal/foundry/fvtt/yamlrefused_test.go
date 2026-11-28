package fvtt

import (
	"encoding/binary"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// directiveMarker is the prefix a %TAG directive of the search below
// declares. yaml.v3 puts it into a node's tag only when it took the line
// for a directive, which makes the parser itself the judge of what one is.
const directiveMarker = "tag:zz-marker,1:"

// honoursDirective reports whether yaml.v3 parses text into a document a
// directive of the text had a hand in.
func honoursDirective(text []byte) (honoured bool) {
	defer func() { _ = recover() }()
	var doc yaml.Node
	if yaml.Unmarshal(text, &doc) != nil {
		return false
	}
	stack := []*yaml.Node{&doc}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if strings.Contains(n.Tag, directiveMarker) {
			return true
		}
		stack = append(stack, n.Content...)
	}
	return false
}

// TestYAMLRefusalCannotBeDodged searches for a text in which yaml.v3 finds a
// directive and yamlRefused does not: every arrangement of the things that
// start a line, hide one or end a document around a %TAG line and the tags
// that use it. There must be none, and the search must not be an idle one.
func TestYAMLRefusalCannotBeDodged(t *testing.T) {
	t.Parallel()
	directive := "%TAG !a! " + directiveMarker
	tokens := []string{
		directive + "\n", directive + "\n", directive, directive + "\r", directive + "\r\n", directive + " # c\n", " " + directive + "\n", "\t" + directive + "\n",
		"%YAML 1.1\n", "%YAML 1.2\n", "%FOO\n",
		"---\n", "---\n", "--- ", "---", "...\n", "...", "--- !a!b c\n", "- !a!b c\n", "!a!b x\n", "k: !a!b v\n", "!a!b", " !a!b ",
		"\ufeff", "\ufeff", "\r", "\n", "\n", "\r\n", "\u0085", "\u2028", "\u2029", " ", "\t", "\x00",
		"a: b\n", "- a\n", "# c\n", "#", "|\n", ">\n", "\"", "'", "a", ":", "[", "]", "{", "}", ",", "\\", "!", "%", "\xff", "\xc2", "\xe2\x80",
	}
	seed := uint64(88172645463325252)
	next := func(n int) int {
		seed ^= seed << 13
		seed ^= seed >> 7
		seed ^= seed << 17
		return int(seed % uint64(n))
	}
	texts := 200_000
	if raceEnabled {
		texts = 20_000
	}
	honoured := 0
	check := func(text []byte) {
		if !honoursDirective(text) {
			return
		}
		honoured++
		if !yamlRefused(text) {
			t.Fatalf("yaml.v3 honours a directive in %q, which is not refused", text)
		}
		// Read drops one byte order mark before it asks.
		if stripped, ok := strings.CutPrefix(string(text), string(utf8BOM)); ok && honoursDirective([]byte(stripped)) && !yamlRefused([]byte(stripped)) {
			t.Fatalf("yaml.v3 honours a directive in %q, which is not refused", stripped)
		}
	}
	some := func(sb *strings.Builder, most int) {
		for range next(most + 1) {
			sb.WriteString(tokens[next(len(tokens))])
		}
	}
	for i := range texts {
		var sb strings.Builder
		if i%2 == 0 {
			// Anything at all.
			some(&sb, 9)
		} else {
			// A directive, a document that uses it, and anything around
			// and between them.
			some(&sb, 3)
			sb.WriteString(tokens[next(8)])
			some(&sb, 2)
			sb.WriteString([]string{"---\n", "--- ", "---\r\n"}[next(3)])
			sb.WriteString([]string{"- !a!b c\n", "!a!b x\n", "k: !a!b v\n"}[next(3)])
			some(&sb, 2)
		}
		check([]byte(sb.String()))
	}
	// The other encodings yaml.v3 reads, in which the bytes of a directive
	// are not next to each other.
	for _, order := range []binary.AppendByteOrder{binary.LittleEndian, binary.BigEndian} {
		for _, text := range []string{directive + "\n---\n- !a!b c\n", "# c\r\n" + directive + "\n--- !a!b c\n"} {
			before := honoured
			check([]byte(utf16Text(text, order)))
			if honoured == before {
				t.Errorf("yaml.v3 no longer reads %q in UTF-16: the fixture proves nothing", text)
			}
		}
	}
	t.Logf("%d texts, a directive honoured in %d of them", texts, honoured)
	if honoured < texts/50 {
		t.Errorf("only %d of %d texts made yaml.v3 honour a directive: the search is idle", honoured, texts)
	}
}

// TestYAMLRefusedLines pins what counts as the start of a line.
func TestYAMLRefusedLines(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		"":                       false,
		"a: b\n":                 false,
		"a: 100%\n":              false,
		"a:\n  %b\n":             false,
		"a: |\n %TAG\n":          false,
		"a\t%b\n":                false,
		"\ufeff a\n":             false,
		"a\ufeff%\n":             false, // a mark inside a line starts none
		"\xc2%":                  true,  // not UTF-8
		"\xff\xfe%\x00":          true,
		"%":                      true,
		"%TAG !a! b\n":           true,
		"a: b\n%":                true,
		"a: b\r%":                true,
		"a: b\r\n%":              true,
		"a: b\u0085%":            true,
		"a: b\u2028%":            true,
		"a: b\u2029%":            true,
		"\ufeff%":                true,
		"\ufeff\ufeff\ufeff%":    true,
		"a\n\ufeff\ufeff%":       true,
		"a: |\n  b\n%not text\n": true, // refused though yaml.v3 would call it a parse error or text
		"...\n%YAML 1.1\n---\n":  true,
	} {
		if got := yamlRefused([]byte(text)); got != want {
			t.Errorf("yamlRefused(%q) = %v, want %v", text, got, want)
		}
	}
}

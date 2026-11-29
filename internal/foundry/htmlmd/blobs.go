package htmlmd

import (
	"strings"

	"golang.org/x/net/html"
)

// MinBlobRun is the shortest run ShortenBlobs takes for embedded data: longer
// than any word of markup, so no name a parser acts on is ever a run.
const MinBlobRun = 64

// ShortenBlobs returns src, HTML or a Markdown page with HTML in it, with its
// embedded data cut short: every unbroken run of at least minRun base64
// characters (letters, digits, `+`, `/`, `=`) is replaced by its first keep
// characters and an ellipsis. A picture pasted into an editor is megabytes of
// such a run in one attribute, and none of it is text. minRun is raised to
// MinBlobRun if it is less.
//
// Only two places are touched, so that what is markup before is the same
// markup after: text between tags, and the inside of a quoted value of an
// attribute that holds an address, a style or data of the page's own (src,
// href, srcset, poster, background, style, data-*) — none of which a parser
// reads to decide what the markup means. A run anywhere else stays as it is:
// in a tag's name, in an attribute's name, in a value without quotes, across
// the `/` and `=` that are tag syntax and base64 characters both, in any other
// attribute (class, encoding, type), in comments, and in elements whose
// content is raw text (script, style, textarea, title and their like), which
// another parser may read as markup. No tag is added or removed, and no tag
// name, attribute name or class is changed, so text is secret in the result
// exactly where it was secret in src.
//
// The work is one pass over src; src itself is returned when nothing in it is
// that long.
func ShortenBlobs(src string, minRun, keep int) string {
	return shortenBlobs(src, max(minRun, MinBlobRun), keep)
}

func shortenBlobs(src string, minRun, keep int) string {
	keep = max(0, min(keep, minRun))
	if len(src) < minRun || !hasRun(src, minRun) {
		return src
	}
	var b strings.Builder
	last := 0 // of src, what is not yet written
	// cut shortens the runs of src[from:to], which holds no tag syntax.
	cut := func(from, to int) {
		for i := from; i < to; {
			if !isBase64(src[i]) {
				i++
				continue
			}
			j := i + 1
			for j < to && isBase64(src[j]) {
				j++
			}
			if j-i >= minRun {
				b.WriteString(src[last : i+keep])
				b.WriteString("…")
				last = j
			}
			i = j
		}
	}
	z := html.NewTokenizer(strings.NewReader(src))
	pos := 0
	rawText := ""
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		at := pos
		pos += len(z.Raw())
		switch tt {
		case html.TextToken:
			if rawText == "" {
				cut(at, pos)
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			quotedValues(src[at:pos], func(from, to int) { cut(at+from, at+to) })
			// Also behind a self-closing tag: the slash means nothing on an
			// HTML element, and the tokenizer is reading raw text already.
			if name, _ := z.TagName(); rawText == "" && rawTextElement[string(name)] {
				rawText = string(name)
			}
		case html.EndTagToken:
			if name, _ := z.TagName(); string(name) == rawText {
				rawText = ""
			}
		}
	}
	if last == 0 {
		return src
	}
	b.WriteString(src[last:])
	return b.String()
}

// rawTextElement lists the elements whose content the tokenizer hands out as
// one text, tags in it and all.
var rawTextElement = map[string]bool{
	"script": true, "style": true, "textarea": true, "title": true, "xmp": true, "iframe": true,
	"noembed": true, "noframes": true, "noscript": true, "plaintext": true,
}

func isBase64(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '+' || b == '/' || b == '='
}

// hasRun reports whether s holds n base64 characters in a row.
func hasRun(s string, n int) bool {
	run := 0
	for i := 0; i < len(s); i++ {
		if !isBase64(s[i]) {
			run = 0
		} else if run++; run >= n {
			return true
		}
	}
	return false
}

// dataAttr reports an attribute whose value ShortenBlobs may cut.
func dataAttr(name string) bool {
	if len(name) > 5 && strings.EqualFold(name[:5], "data-") {
		return true
	}
	for _, a := range [...]string{"src", "href", "srcset", "poster", "background", "style", "xlink:href"} {
		if strings.EqualFold(name, a) {
			return true
		}
	}
	return false
}

// quotedValues calls fn with the range of every quoted value of a dataAttr
// attribute in a start tag as written, quotes left out. It follows the HTML tokenizer's
// states: a quote opens a value only behind the `=` of an attribute, and the
// value runs to the same quote again.
func quotedValues(tag string, fn func(from, to int)) {
	space := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r' }
	i := 1 // behind the <
	for i < len(tag) && !space(tag[i]) && tag[i] != '/' && tag[i] != '>' {
		i++
	}
	for i < len(tag) {
		// Before an attribute name.
		for i < len(tag) && (space(tag[i]) || tag[i] == '/') {
			i++
		}
		if i >= len(tag) || tag[i] == '>' {
			return
		}
		// The name: a `=` in its first place belongs to it.
		name := i
		i++
		for i < len(tag) && !space(tag[i]) && tag[i] != '/' && tag[i] != '>' && tag[i] != '=' {
			i++
		}
		data := dataAttr(tag[name:i])
		for i < len(tag) && space(tag[i]) {
			i++
		}
		if i >= len(tag) || tag[i] != '=' {
			continue
		}
		i++
		for i < len(tag) && space(tag[i]) {
			i++
		}
		if i >= len(tag) {
			return
		}
		if q := tag[i]; q == '"' || q == '\'' {
			end := strings.IndexByte(tag[i+1:], q)
			if end < 0 {
				return
			}
			if data {
				fn(i+1, i+1+end)
			}
			i += end + 2
			continue
		}
		// A value without quotes ends at a space or the end of the tag.
		for i < len(tag) && !space(tag[i]) && tag[i] != '>' {
			i++
		}
	}
}

package htmlmd

import (
	"strings"
)

// style is the set of inline formats in force for a piece of text.
type style uint8

const (
	styleBold style = 1 << iota
	styleItalic
	styleStrike
	styleCode
)

// inlineCtx is what an inline element hands down to its children.
type inlineCtx struct {
	style style
	// href is the absolute http(s) target of the enclosing link, or "".
	href string
}

type itemKind uint8

const (
	itemText itemKind = iota
	itemSpace
	itemBreak
)

// item is one piece of an inline run: text under one style and link, a
// collapsed space between two pieces of text, or a line break.
type item struct {
	kind  itemKind
	text  string
	style style
	href  string
}

// inlineBuf collects inline content as flat styled pieces rather than nested
// markup. Flat is what makes the output predictable for a renderer without
// escapes: every run gets exactly one well-formed marker pair, whitespace can
// be moved outside the markers (the grammar refuses `** bold**`), and a link is
// always the outermost construct of its label.
type inlineBuf struct {
	items []item
	// pendingSpace: whitespace was seen since the last text. It becomes a
	// space item only if more text follows on the same line, which is the
	// whole of whitespace collapsing and trimming.
	pendingSpace bool
	// lineHasText: the current line already holds text.
	lineHasText bool
	// texts counts text items ever added; callers compare it before and after
	// rendering an element to learn whether it produced anything.
	texts int
}

// htmlSpace reports whitespace the inline flow collapses. Browsers collapse
// ASCII whitespace only; no-break and other Unicode spaces are folded in too,
// because Foundry's editors pad with &nbsp; and the renderer's line patterns
// (JavaScript \s) would otherwise see whitespace this package did not.
func htmlSpace(r rune) bool { return jsSpace(r) }

// text appends source text: whitespace collapsed, markup characters replaced
// by their sentinels, control characters and stray sentinel runes dropped.
func (b *inlineBuf) text(s string, ctx inlineCtx) {
	var word strings.Builder
	flush := func() {
		if word.Len() == 0 {
			return
		}
		if b.pendingSpace && b.lineHasText {
			b.items = append(b.items, item{kind: itemSpace})
		}
		b.pendingSpace = false
		b.lineHasText = true
		b.texts++
		b.items = append(b.items, item{kind: itemText, text: word.String(), style: ctx.style, href: ctx.href})
		word.Reset()
	}
	for _, r := range s {
		switch {
		case htmlSpace(r):
			flush()
			b.pendingSpace = true
		case r < 0x20 || r == 0x7f || isSentinel(r):
			// dropped
		default:
			word.WriteRune(toSentinel(r))
		}
	}
	flush()
}

// hardBreak ends the line (<br>).
func (b *inlineBuf) hardBreak() {
	b.items = append(b.items, item{kind: itemBreak})
	b.pendingSpace = false
	b.lineHasText = false
}

// softBreak ends the line only if it holds text: the boundary of a block
// element met where only inline content can be written.
func (b *inlineBuf) softBreak() {
	if b.lineHasText {
		b.hardBreak()
	}
}

// space separates two pieces of text that had no whitespace between them in
// the source (table cells flattened into a line).
func (b *inlineBuf) space() { b.pendingSpace = true }

// empty reports whether nothing but breaks and spaces was collected.
func (b *inlineBuf) empty() bool { return b.texts == 0 }

// rawLines renders the collected content, one string per line, sentinels
// still in place. Lines without text come back empty so the caller can tell a
// deliberate blank line (<br><br>) from none.
func (b *inlineBuf) rawLines() []string {
	var out []string
	start := 0
	for i := 0; i <= len(b.items); i++ {
		if i < len(b.items) && b.items[i].kind != itemBreak {
			continue
		}
		out = append(out, renderItems(b.items[start:i]))
		start = i + 1
	}
	return out
}

// lines renders the content for a place where each line is rendered on its
// own (a paragraph, a list item): one finished string per line.
func (b *inlineBuf) lines() []string {
	out := b.rawLines()
	for i, l := range out {
		out[i] = resolveLine(l)
	}
	return out
}

// joined renders the content as a single line, breaks turned into spaces: the
// form headings and table cells need. The sentinels are resolved over the
// joined line, because that is the string the renderer will format as one.
func (b *inlineBuf) joined() string {
	var parts []string
	for _, l := range b.rawLines() {
		if l != "" {
			parts = append(parts, l)
		}
	}
	return resolveLine(strings.Join(parts, " "))
}

// renderItems writes one line. Items group first by link, then by style;
// a space joins the group around it when both neighbours belong to it and
// otherwise stays outside the markers.
func renderItems(items []item) string {
	for len(items) > 0 && items[len(items)-1].kind == itemSpace {
		items = items[:len(items)-1]
	}
	var b strings.Builder
	for i := 0; i < len(items); {
		if items[i].kind == itemSpace {
			b.WriteByte(' ')
			i++
			continue
		}
		href := items[i].href
		j := groupEnd(items, i, func(it item) bool { return it.href == href })
		if href == "" {
			renderRuns(&b, items[i:j])
		} else {
			b.WriteByte('[')
			renderRuns(&b, items[i:j])
			b.WriteString("](")
			b.WriteString(href)
			b.WriteByte(')')
		}
		i = j
	}
	return b.String()
}

// groupEnd returns the end of the group starting at the text item i: the
// longest stretch of text items satisfying same, with single spaces between.
func groupEnd(items []item, i int, same func(item) bool) int {
	j := i + 1
	for j < len(items) {
		k := j
		if items[k].kind == itemSpace {
			k++
		}
		if k >= len(items) || items[k].kind != itemText || !same(items[k]) {
			break
		}
		j = k + 1
	}
	return j
}

// renderRuns writes items that share one link as style runs.
func renderRuns(b *strings.Builder, items []item) {
	for i := 0; i < len(items); {
		if items[i].kind == itemSpace {
			b.WriteByte(' ')
			i++
			continue
		}
		st := items[i].style
		j := groupEnd(items, i, func(it item) bool { return it.style == st })
		var text strings.Builder
		for _, it := range items[i:j] {
			if it.kind == itemSpace {
				text.WriteByte(' ')
			} else {
				text.WriteString(it.text)
			}
		}
		b.WriteString(wrap(text.String(), st))
		i = j
	}
}

// wrap puts one run inside its markers. Bold-italic uses the underscore form
// for the inner pair: the renderer cannot parse `***x***` (its bold must not
// start with an asterisk), while `**_x_**` always parses, because the inner
// pair meets the string ends when the bold's content is rendered on its own.
func wrap(text string, st style) string {
	if st&styleCode != 0 {
		text = "`" + text + "`"
	}
	if st&styleItalic != 0 {
		if st&styleBold != 0 {
			text = "_" + text + "_"
		} else {
			text = "*" + text + "*"
		}
	}
	if st&styleBold != 0 {
		text = "**" + text + "**"
	}
	if st&styleStrike != 0 {
		text = "~~" + text + "~~"
	}
	return text
}

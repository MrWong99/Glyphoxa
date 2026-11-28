package htmlmd

import (
	"slices"
	"unicode/utf8"
)

// push appends v to s. A full slice is doubled: append on its own grows a
// large one by a quarter at a time, which copies it five times over on the way
// to its final size.
func push[T any](s []T, v T) []T {
	if len(s) == cap(s) {
		s = slices.Grow(s, max(len(s), 4))
	}
	return append(s, v)
}

// reserve returns s with room for n more elements, doubling it at least.
func reserve[T any](s []T, n int) []T {
	if cap(s)-len(s) < n {
		s = slices.Grow(s, max(n, len(s)))
	}
	return s
}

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
	style style
	// start is where the item's text begins in inlineBuf.buf; it ends where
	// the next item's begins.
	start int32
	// link is the number of the item's link in inlineBuf.hrefs, counted from
	// one, or zero for text outside a link. Adjacent items of one link have
	// the same number.
	link int32
}

// inlineBuf collects inline content as flat styled pieces rather than nested
// markup. Flat is what makes the output predictable for a renderer without
// escapes: every run gets exactly one well-formed marker pair, whitespace can
// be moved outside the markers (the grammar refuses `** bold**`), and a link is
// always the outermost construct of its label.
//
// The text of all pieces lies in one buffer, and a piece grows for as long as
// style and link stay the same, so a megabyte of plain words is one item and
// one megabyte, not an item per word.
type inlineBuf struct {
	buf   []byte
	items []item
	// hrefs are the link targets of the items, each once per stretch of
	// items it applies to.
	hrefs []string
	// pendingSpace: whitespace was seen since the last text. It becomes a
	// space only if more text follows on the same line, which is the whole of
	// whitespace collapsing and trimming.
	pendingSpace bool
	// lineHasText: the current line already holds text.
	lineHasText bool
	// texts counts words ever added; callers compare it before and after
	// rendering an element to learn whether it produced anything.
	texts int
}

func (b *inlineBuf) reset() {
	*b = inlineBuf{buf: b.buf[:0], items: b.items[:0], hrefs: b.hrefs[:0]}
}

// htmlSpace reports whitespace the inline flow collapses. Browsers collapse
// ASCII whitespace only; no-break and other Unicode spaces are folded in too,
// because Foundry's editors pad with &nbsp; and the renderer's line patterns
// (JavaScript \s) would otherwise see whitespace this package did not.
func htmlSpace(r rune) bool { return jsSpace(r) }

// text appends source text: whitespace collapsed, markup characters replaced
// by their sentinels, control characters and stray sentinel runes dropped.
func (b *inlineBuf) text(s string, ctx inlineCtx) {
	// Room for the text as it is; only markup characters, which become
	// sentinels of three bytes, make it longer.
	b.buf = reserve(b.buf, len(s))
	inWord := false
	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			i++
			switch {
			case c == ' ' || (c >= '\t' && c <= '\r'):
				inWord = false
				b.pendingSpace = true
			case c < 0x20 || c == 0x7f:
				// dropped
			default:
				if !inWord {
					b.word(ctx)
					inWord = true
				}
				if r := toSentinel(rune(c)); r != rune(c) {
					b.buf = utf8.AppendRune(b.buf, r)
				} else {
					b.buf = append(b.buf, c)
				}
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		switch {
		case htmlSpace(r):
			inWord = false
			b.pendingSpace = true
		case isSentinel(r):
			// dropped
		default:
			if !inWord {
				b.word(ctx)
				inWord = true
			}
			b.buf = utf8.AppendRune(b.buf, r)
		}
	}
}

// word starts a word: in the piece before it when that has the same style and
// link (a space between the two then lies inside the piece, and so inside its
// markers), otherwise in a piece of its own, with the space outside.
func (b *inlineBuf) word(ctx inlineCtx) {
	space := b.pendingSpace && b.lineHasText
	at := int32(len(b.buf))
	link := int32(0)
	if ctx.href != "" {
		if n := len(b.hrefs); n == 0 || b.hrefs[n-1] != ctx.href {
			b.hrefs = append(b.hrefs, ctx.href)
		}
		link = int32(len(b.hrefs))
	}
	if n := len(b.items); n > 0 && b.items[n-1].kind == itemText && b.items[n-1].style == ctx.style && b.items[n-1].link == link {
		if space {
			b.buf = append(b.buf, ' ')
		}
	} else {
		if space {
			b.items = push(b.items, item{kind: itemSpace, start: at})
		}
		b.items = push(b.items, item{kind: itemText, style: ctx.style, link: link, start: at})
	}
	b.pendingSpace = false
	b.lineHasText = true
	b.texts++
}

// hardBreak ends the line (<br>).
func (b *inlineBuf) hardBreak() {
	b.items = push(b.items, item{kind: itemBreak, start: int32(len(b.buf))})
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

// textOf returns the text of item i.
func (b *inlineBuf) textOf(i int) []byte {
	end := len(b.buf)
	if i+1 < len(b.items) {
		end = int(b.items[i+1].start)
	}
	return b.buf[b.items[i].start:end]
}

// eachLine calls fn with the item range of every line, breaks left out.
func (b *inlineBuf) eachLine(fn func(from, to int)) {
	start := 0
	for i := 0; i <= len(b.items); i++ {
		if i < len(b.items) && b.items[i].kind != itemBreak {
			continue
		}
		fn(start, i)
		start = i + 1
	}
}

// lines renders the content for a place where each line is rendered on its
// own (a paragraph, a list item): one finished string per line. Lines without
// text come back empty so the caller can tell a deliberate blank line
// (<br><br>) from none. The slice is the resolver's and good until the next
// call.
func (b *inlineBuf) lines(r *resolver) []string {
	out := r.lines[:0]
	b.eachLine(func(from, to int) {
		r.line = b.renderLine(r.line[:0], from, to)
		out = push(out, r.resolve(r.line))
	})
	r.lines = out
	return out
}

// joined renders the content as a single line, breaks turned into spaces: the
// form headings and table cells need. The sentinels are resolved over the
// joined line, because that is the string the renderer will format as one.
func (b *inlineBuf) joined(r *resolver) string {
	r.line = r.line[:0]
	b.eachLine(func(from, to int) {
		mark := len(r.line)
		if mark > 0 {
			r.line = append(r.line, ' ')
		}
		before := len(r.line)
		if r.line = b.renderLine(r.line, from, to); len(r.line) == before {
			r.line = r.line[:mark]
		}
	})
	return r.resolve(r.line)
}

// renderLine appends one line, the items [from, to), to dst, sentinels still
// in place. Items group by link; within a link every piece is wrapped in the
// markers of its style. A space between two pieces stays outside the markers.
func (b *inlineBuf) renderLine(dst []byte, from, to int) []byte {
	for to > from && b.items[to-1].kind == itemSpace {
		to--
	}
	for i := from; i < to; {
		if b.items[i].kind == itemSpace {
			dst = append(dst, ' ')
			i++
			continue
		}
		// The link's label: the longest stretch of text items sharing it,
		// with single spaces between.
		link := b.items[i].link
		j := i + 1
		for j < to {
			k := j
			if b.items[k].kind == itemSpace {
				k++
			}
			if k >= to || b.items[k].kind != itemText || b.items[k].link != link {
				break
			}
			j = k + 1
		}
		if link > 0 {
			dst = append(dst, '[')
		}
		for ; i < j; i++ {
			if b.items[i].kind == itemSpace {
				dst = append(dst, ' ')
			} else {
				dst = appendWrapped(dst, b.textOf(i), b.items[i].style)
			}
		}
		if link > 0 {
			dst = append(dst, "]("...)
			dst = append(dst, b.hrefs[link-1]...)
			dst = append(dst, ')')
		}
	}
	return dst
}

// appendWrapped puts one run inside its markers. Bold-italic uses the
// underscore form for the inner pair: the renderer cannot parse `***x***` (its
// bold must not start with an asterisk), while `**_x_**` always parses,
// because the inner pair meets the string ends when the bold's content is
// rendered on its own.
func appendWrapped(dst, text []byte, st style) []byte {
	italic := byte('*')
	if st&styleBold != 0 {
		italic = '_'
	}
	if st&styleStrike != 0 {
		dst = append(dst, "~~"...)
	}
	if st&styleBold != 0 {
		dst = append(dst, "**"...)
	}
	if st&styleItalic != 0 {
		dst = append(dst, italic)
	}
	if st&styleCode != 0 {
		dst = append(dst, '`')
	}
	dst = append(dst, text...)
	if st&styleCode != 0 {
		dst = append(dst, '`')
	}
	if st&styleItalic != 0 {
		dst = append(dst, italic)
	}
	if st&styleBold != 0 {
		dst = append(dst, "**"...)
	}
	if st&styleStrike != 0 {
		dst = append(dst, "~~"...)
	}
	return dst
}

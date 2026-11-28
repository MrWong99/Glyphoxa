// Package htmlmd converts Foundry VTT rich text (journal page and biography
// HTML, with Foundry's enricher syntax) into the Markdown dialect Glyphoxa's
// web renderer understands (web/src/components/ui/Markdown.tsx).
//
// That dialect is a small fixed subset with no backslash escapes, no raw HTML
// and no images, so this is not a general HTML-to-Markdown converter: it only
// ever writes constructs the renderer formats, and it keeps characters that
// were plain text in the source from turning into markup (see neutral.go).
// The input is an upload and is treated as hostile: nesting is capped, work is
// linear in the input, and nothing in here panics on malformed markup.
package htmlmd

import (
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Link is one document reference found in the text: an @UUID[...] enricher, a
// legacy @JournalEntry[...]-style link, or an already-enriched
// <a class="content-link" data-uuid="...">.
type Link struct {
	// Kind is the Foundry document type the link targets: "JournalEntry",
	// "Actor", "Scene", "Item", "RollTable", "Macro", "Cards", "PlaylistSound".
	Kind string
	// ID is the 16-character document id, or — for a legacy link written by
	// name — empty with Name set.
	ID string
	// Name is the target's name when a legacy link addressed it by name.
	Name string
	// PageID is the JournalEntryPage id when the link addresses one page.
	PageID string
	// Compendium reports a link into a compendium pack, which never resolves to
	// an imported document.
	Compendium bool
}

// Options tunes a conversion.
type Options struct {
	// Resolve returns the display name of a link's target, used when the link
	// carries no {label}. Nil, or an empty return, falls back to the link's own
	// Name or a neutral placeholder.
	Resolve func(Link) string
}

// Result is a converted text.
type Result struct {
	// Markdown is the player-visible text, with unrevealed secret blocks removed.
	Markdown string
	// Secrets holds the Markdown of each unrevealed
	// <section class="secret"> block, in document order.
	Secrets []string
	// Links lists every document link found, in order, including those inside
	// secret blocks, deduplicated.
	Links []Link
}

const (
	// maxDepth caps how deep the element tree is walked recursively. Below it
	// the remaining subtree is flattened to its text by a loop, so nesting in
	// the input can never grow the stack past this.
	maxDepth = 200
	// maxNest is how many levels of lists and blockquotes are written as
	// nested Markdown. The renderer stops parsing block structure at the same
	// depth; deeper lists join the innermost level and deeper quotes lose
	// their marker.
	maxNest = 4
)

// FromHTML converts Foundry HTML.
func FromHTML(src string, opts Options) Result {
	c := &conv{opts: opts}
	var markdown string
	// The body context makes the parser accept a fragment and a whole document
	// alike. It refuses input nested deeper than 512 open elements; such input
	// still yields its text through the tokenizer.
	nodes, err := html.ParseFragment(strings.NewReader(src), &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body})
	if err != nil {
		markdown = c.fromTokens(src)
	} else {
		f := &flow{}
		for _, n := range nodes {
			c.blockNode(n, f, 0, 0)
		}
		c.flush(f)
		markdown = finish(joinBlocks(f.out))
	}
	return Result{Markdown: markdown, Secrets: c.secrets, Links: c.links}
}

// FromMarkdown converts a Markdown-format journal page (text.format 2): the
// Markdown is kept, and only Foundry's enrichers are rewritten.
func FromMarkdown(src string, opts Options) Result {
	c := &conv{opts: opts}
	src = strings.ReplaceAll(src, "\r\n", "\n")
	out := strings.TrimLeft(strings.TrimRightFunc(c.enrich(src), unicode.IsSpace), "\n")
	return Result{Markdown: defuseScript(out), Links: c.links}
}

// conv is the state of one conversion.
type conv struct {
	opts    Options
	links   []Link
	seen    map[Link]struct{}
	secrets []string
	// inSecret: the walk is inside an unrevealed secret block, whose text is
	// collected apart. A secret nested in it stays part of it.
	inSecret bool
}

type blockKind uint8

const (
	blockPara blockKind = iota
	blockList
	blockRule
	blockOther
)

// block is one finished Markdown block: one or more lines, no blank line at
// either end.
type block struct {
	kind blockKind
	text string
}

// flow is the block-level output of one container: finished blocks, and the
// inline content of the paragraph being collected.
type flow struct {
	out []block
	il  inlineBuf
}

// elements whose content is never text for a reader. Several of them hold raw
// markup as their text node (script, style, noscript, iframe), which is why
// they are dropped rather than walked.
var dropped = map[string]bool{
	"script": true, "style": true, "template": true, "head": true, "title": true, "noscript": true,
	"iframe": true, "noframes": true, "noembed": true, "object": true, "embed": true, "svg": true,
	"math": true, "audio": true, "video": true, "canvas": true,
}

// blockLevel elements end the paragraph before and after them. Those without a
// case of their own in blockNode are plain containers.
var blockLevel = map[string]bool{
	"address": true, "article": true, "aside": true, "blockquote": true, "body": true, "caption": true,
	"center": true, "dd": true, "details": true, "dialog": true, "div": true, "dl": true, "dt": true,
	"fieldset": true, "figcaption": true, "figure": true, "footer": true, "form": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "header": true, "hgroup": true,
	"hr": true, "html": true, "li": true, "main": true, "menu": true, "nav": true, "ol": true, "p": true,
	"pre": true, "section": true, "summary": true, "table": true, "tbody": true, "tfoot": true,
	"thead": true, "tr": true, "ul": true,
}

func skipped(n *html.Node) bool { return dropped[n.Data] || n.Namespace != "" }

func attr(n *html.Node, key string) string { return attrOf(n.Attr, key) }

func attrOf(attrs []html.Attribute, key string) string {
	for _, a := range attrs {
		if a.Namespace == "" && a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hasClass(classes, name string) bool {
	for f := range strings.FieldsSeq(classes) {
		if strings.EqualFold(f, name) {
			return true
		}
	}
	return false
}

// secretClass reports an unrevealed secret block by tag name and class
// attribute. Foundry marks GM-only passages as <section class="secret"> and
// adds "revealed" once the GM shows one to the players.
func secretClass(tag, classes string) bool {
	return tag == "section" && hasClass(classes, "secret") && !hasClass(classes, "revealed")
}

func (c *conv) isSecret(n *html.Node) bool {
	return !c.inSecret && secretClass(n.Data, attr(n, "class"))
}

// flush closes the paragraph being collected. A blank line in it (two <br> in
// a row) splits it in two.
func (c *conv) flush(f *flow) {
	f.out = append(f.out, paragraphs(&f.il)...)
	f.il = inlineBuf{}
}

func paragraphs(il *inlineBuf) []block {
	if il.empty() {
		return nil
	}
	var out []block
	var para []string
	for _, line := range il.lines() {
		if line != "" {
			para = append(para, guardLine(line))
			continue
		}
		if len(para) > 0 {
			out = append(out, block{blockPara, strings.Join(para, "\n")})
			para = nil
		}
	}
	if len(para) > 0 {
		out = append(out, block{blockPara, strings.Join(para, "\n")})
	}
	return out
}

func joinBlocks(blocks []block) string {
	parts := make([]string, len(blocks))
	for i, b := range blocks {
		parts[i] = b.text
	}
	return strings.Join(parts, "\n\n")
}

// finish is the last pass over a whole document: at most one blank line in a
// row (a fenced block may hold more), no surrounding whitespace, no script
// tag.
func finish(s string) string {
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	return defuseScript(strings.TrimSpace(s))
}

// blocksOf renders the children of n as blocks of their own.
func (c *conv) blocksOf(n *html.Node, depth, nest int) []block {
	f := &flow{}
	c.blockChildren(n, f, depth, nest)
	c.flush(f)
	return f.out
}

func (c *conv) blockChildren(n *html.Node, f *flow, depth, nest int) {
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		c.blockNode(ch, f, depth+1, nest)
	}
}

// blockNode renders one node where block structure can be written. depth is
// the node's depth in the tree; nest counts the enclosing lists and quotes.
func (c *conv) blockNode(n *html.Node, f *flow, depth, nest int) {
	switch n.Type {
	case html.TextNode:
		f.il.text(c.enrich(n.Data), inlineCtx{})
		return
	case html.ElementNode:
	default:
		return // comments, doctypes
	}
	if skipped(n) {
		return
	}
	if c.isSecret(n) {
		c.extractSecret(n, depth)
		return
	}
	if depth >= maxDepth {
		c.flatten(n, &f.il, inlineCtx{})
		return
	}
	switch n.Data {
	case "h1", "h2", "h3", "h4", "h5", "h6":
		c.flush(f)
		if text := c.inlineOnly(n, depth).joined(); text != "" {
			// The renderer sheds a closing run of #; a heading that really
			// ends in one ("C #") keeps it behind a zero-width space.
			if strings.HasSuffix(text, "#") {
				text += zeroWidth
			}
			f.out = append(f.out, block{blockOther, strings.Repeat("#", int(n.Data[1]-'0')) + " " + text})
		}
	case "br":
		f.il.hardBreak()
	case "hr":
		c.flush(f)
		f.out = append(f.out, block{blockRule, "---"})
	case "pre":
		c.flush(f)
		if s := c.fence(n); s != "" {
			f.out = append(f.out, block{blockOther, s})
		}
	case "blockquote":
		c.flush(f)
		if nest >= maxNest {
			c.blockChildren(n, f, depth, nest)
			c.flush(f)
			break
		}
		if inner := joinBlocks(c.blocksOf(n, depth, nest+1)); inner != "" {
			lines := strings.Split(inner, "\n")
			for i, l := range lines {
				if l == "" {
					lines[i] = ">"
				} else {
					lines[i] = "> " + l
				}
			}
			f.out = append(f.out, block{blockOther, strings.Join(lines, "\n")})
		}
	case "ul", "ol":
		c.flush(f)
		if s := c.list(n, depth, nest); s != "" {
			f.out = append(f.out, block{blockList, s})
		}
	case "table":
		c.flush(f)
		f.out = append(f.out, c.table(n, depth)...)
	default:
		switch {
		case blockLevel[n.Data]:
			c.flush(f)
			c.blockChildren(n, f, depth, nest)
			c.flush(f)
		case inlineElement[n.Data]:
			c.inlineNode(n, &f.il, inlineCtx{}, depth)
		default:
			// An element this package does not know renders its children
			// where it stands: inline content joins the paragraph around it,
			// blocks inside it stay blocks.
			c.blockChildren(n, f, depth, nest)
		}
	}
}

// inlineElement lists the elements blockNode hands to inlineNode: the ones
// that format or replace their content.
var inlineElement = map[string]bool{
	"a": true, "b": true, "strong": true, "i": true, "em": true, "s": true, "del": true, "strike": true,
	"code": true, "kbd": true, "samp": true, "tt": true, "img": true, "td": true, "th": true,
}

// inlineOnly renders the children of n where only inline content can be
// written (a heading, a table cell, an innermost list item).
func (c *conv) inlineOnly(n *html.Node, depth int) *inlineBuf {
	il := &inlineBuf{}
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		c.inlineNode(ch, il, inlineCtx{}, depth+1)
	}
	return il
}

// inlineNode renders one node as inline content. Block elements met here
// (a paragraph inside a table cell) only break the line.
func (c *conv) inlineNode(n *html.Node, il *inlineBuf, ctx inlineCtx, depth int) {
	switch n.Type {
	case html.TextNode:
		il.text(c.textOf(n.Data, ctx), ctx)
		return
	case html.ElementNode:
	default:
		return
	}
	if skipped(n) {
		return
	}
	if c.isSecret(n) {
		c.extractSecret(n, depth)
		return
	}
	if depth >= maxDepth {
		c.flatten(n, il, ctx)
		return
	}
	children := func(ctx inlineCtx) {
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			c.inlineNode(ch, il, ctx, depth+1)
		}
	}
	switch n.Data {
	case "br":
		il.hardBreak()
	case "b", "strong":
		ctx.style |= styleBold
		children(ctx)
	case "i", "em":
		ctx.style |= styleItalic
		children(ctx)
	case "s", "del", "strike":
		ctx.style |= styleStrike
		children(ctx)
	case "code", "kbd", "samp", "tt":
		ctx.style |= styleCode
		children(ctx)
	case "pre":
		il.softBreak()
		ctx.style |= styleCode
		children(ctx)
		il.softBreak()
	case "img":
		// Images are not part of the dialect (and a remote one would be a
		// fetch to a host the source chose); a description survives as text.
		il.text(attr(n, "alt"), ctx)
	case "a":
		if l, ok := contentLink(n); ok {
			c.addLink(l)
			before := il.texts
			children(ctx)
			if il.texts == before {
				il.text(c.linkText(l, ""), ctx)
			}
			break
		}
		// Only an absolute http(s) target is a link to the renderer, and
		// nothing else should be one: a relative href pointed into the
		// Foundry server. Everything else keeps its label as text.
		if href := absoluteHref(attr(n, "href")); href != "" {
			ctx.href = href
			before := il.texts
			children(ctx)
			if il.texts == before {
				il.text(href, ctx)
			}
			break
		}
		children(ctx)
	case "td", "th":
		il.space()
		children(ctx)
		il.space()
	default:
		if blockLevel[n.Data] {
			il.softBreak()
			children(ctx)
			il.softBreak()
		} else {
			children(ctx)
		}
	}
}

// textOf applies the enrichers to a text node, except inside code, where the
// brackets are the point.
func (c *conv) textOf(s string, ctx inlineCtx) string {
	if ctx.style&styleCode != 0 {
		return s
	}
	return c.enrich(s)
}

// flatten writes the text of a whole subtree as inline content without
// recursing: the fallback below maxDepth. Formatting is lost there, line
// structure and secrecy are not.
func (c *conv) flatten(root *html.Node, il *inlineBuf, ctx inlineCtx) {
	n := root
	for {
		descend := false
		switch n.Type {
		case html.TextNode:
			il.text(c.textOf(n.Data, ctx), ctx)
		case html.ElementNode:
			switch {
			case skipped(n):
			case c.isSecret(n):
				c.flattenSecret(n)
			case n.Data == "br":
				il.hardBreak()
			case n.Data == "img":
				il.text(attr(n, "alt"), ctx)
			default:
				flattenEdge(n.Data, il)
				descend = true
			}
		}
		if descend && n.FirstChild != nil {
			n = n.FirstChild
			continue
		}
		for {
			if n.Type == html.ElementNode {
				flattenEdge(n.Data, il)
			}
			if n == root {
				return
			}
			if n.NextSibling != nil {
				n = n.NextSibling
				break
			}
			n = n.Parent
		}
	}
}

// flattenEdge separates the text on either side of an element boundary the
// way the element would have: a line break for a block, a space for a cell.
func flattenEdge(tag string, il *inlineBuf) {
	switch {
	case blockLevel[tag]:
		il.softBreak()
	case tag == "td" || tag == "th":
		il.space()
	}
}

// extractSecret renders an unrevealed secret block as a document of its own.
func (c *conv) extractSecret(n *html.Node, depth int) {
	c.inSecret = true
	blocks := c.blocksOf(n, depth, 0)
	c.inSecret = false
	c.addSecret(joinBlocks(blocks))
}

// flattenSecret is extractSecret below maxDepth.
func (c *conv) flattenSecret(n *html.Node) {
	c.inSecret = true
	var il inlineBuf
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		c.flatten(ch, &il, inlineCtx{})
	}
	c.inSecret = false
	c.addSecret(joinBlocks(paragraphs(&il)))
}

func (c *conv) addSecret(markdown string) {
	if s := finish(markdown); s != "" {
		c.secrets = append(c.secrets, s)
	}
}

// contentLink reads a link Foundry already enriched to
// <a class="content-link" data-uuid="…">, as pasted or exported HTML has it.
func contentLink(n *html.Node) (Link, bool) {
	if target := linkTarget(attr(n, "data-uuid")); target != "" {
		return parseUUID(target), true
	}
	if !hasClass(attr(n, "class"), "content-link") {
		return Link{}, false
	}
	l := Link{Kind: attr(n, "data-type"), ID: attr(n, "data-id"), Compendium: attr(n, "data-pack") != ""}
	return l, l.Kind != "" || l.ID != ""
}

// absoluteHref returns href in the exact form the renderer's link pattern
// accepts — lower-case http(s) scheme, no whitespace, no parentheses — or ""
// when it is not an absolute http(s) URL.
func absoluteHref(href string) string {
	href = strings.TrimFunc(href, jsSpace)
	for _, scheme := range []string{"https://", "http://"} {
		if len(href) <= len(scheme) || !strings.EqualFold(href[:len(scheme)], scheme) {
			continue
		}
		var b strings.Builder
		b.WriteString(scheme)
		for _, r := range href[len(scheme):] {
			// Besides what the pattern forbids: angle brackets and the
			// backslash, so a URL can neither spell a tag nor read as an
			// escape in a table cell.
			if r < 0x21 || r == 0x7f || jsSpace(r) || strings.ContainsRune(`()<>\`, r) {
				for _, by := range []byte(string(r)) {
					b.WriteByte('%')
					b.WriteString(strings.ToUpper(strconv.FormatUint(uint64(by)+0x100, 16)[1:]))
				}
				continue
			}
			b.WriteRune(r)
		}
		return b.String()
	}
	return ""
}

// list renders a <ul> or <ol>. Items sit one per line; an item's further
// blocks are indented under its text by the width of its marker, which is the
// column the renderer measures continuation lines against.
func (c *conv) list(n *html.Node, depth, nest int) string {
	ordered := n.Data == "ol"
	number := 1
	if v, err := strconv.Atoi(strings.TrimSpace(attr(n, "start"))); err == nil && v >= 0 && v < 100_000_000 {
		number = v
	}
	var items []string
	add := func(body string) {
		marker := "- "
		if ordered {
			marker = strconv.Itoa(number) + ". "
			number++
		}
		lines := strings.Split(body, "\n")
		indent := strings.Repeat(" ", len(marker))
		for i, l := range lines {
			switch {
			case i == 0:
				lines[i] = marker + l
			case l != "":
				lines[i] = indent + l
			}
		}
		items = append(items, strings.Join(lines, "\n"))
	}
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if nest+1 >= maxNest {
			for _, body := range c.flatItems(ch, depth+1) {
				add(body)
			}
			continue
		}
		f := &flow{}
		c.blockNode(ch, f, depth+1, nest+1)
		c.flush(f)
		if body := itemBody(f.out, ordered); body != "" {
			add(body)
		}
	}
	return strings.Join(items, "\n")
}

// itemBody joins the blocks of one list item. A sub-list directly under the
// item's text needs no blank line (and a blank would make the list loose). A
// rule cannot open a bullet item: "- ---" is itself a rule to the renderer.
func itemBody(blocks []block, ordered bool) string {
	if !ordered {
		for len(blocks) > 0 && blocks[0].kind == blockRule {
			blocks = blocks[1:]
		}
	}
	var b strings.Builder
	for i, blk := range blocks {
		switch {
		case i == 0:
		case blk.kind == blockList && blocks[i-1].kind == blockPara:
			b.WriteByte('\n')
		default:
			b.WriteString("\n\n")
		}
		b.WriteString(blk.text)
	}
	return b.String()
}

// flatItems renders a list child at the innermost level the renderer still
// structures: the item's own content as lines of text, and the items of any
// list nested in it as further items of the same list.
func (c *conv) flatItems(n *html.Node, depth int) []string {
	var out []string
	il := &inlineBuf{}
	done := func() {
		var lines []string
		for _, l := range il.lines() {
			if l != "" {
				lines = append(lines, guardLine(l))
			}
		}
		if len(lines) > 0 {
			out = append(out, strings.Join(lines, "\n"))
		}
		il = &inlineBuf{}
	}
	isList := func(n *html.Node) bool {
		return n.Type == html.ElementNode && (n.Data == "ul" || n.Data == "ol") && depth < maxDepth
	}
	nested := func(list *html.Node) {
		done()
		for item := list.FirstChild; item != nil; item = item.NextSibling {
			out = append(out, c.flatItems(item, depth+2)...)
		}
	}
	switch {
	case isList(n):
		nested(n)
	case n.Type == html.ElementNode && n.Data == "li" && depth < maxDepth:
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			if isList(ch) {
				nested(ch)
			} else {
				c.inlineNode(ch, il, inlineCtx{}, depth+1)
			}
		}
	default:
		c.inlineNode(n, il, inlineCtx{}, depth)
	}
	done()
	return out
}

// table renders a <table> as a GFM pipe table. The dialect needs a header
// row, so the first row is it whether or not the source marked one. Cells are
// inline content on one line with `|` written `\|` — the one escape the
// renderer honors.
func (c *conv) table(n *html.Node, depth int) []block {
	var out []block
	var rows [][]string
	width := 0
	row := func(tr *html.Node, depth int) {
		var cells []string
		for cell := tr.FirstChild; cell != nil; cell = cell.NextSibling {
			if cell.Type != html.ElementNode || (cell.Data != "td" && cell.Data != "th") {
				continue
			}
			cells = append(cells, strings.ReplaceAll(c.inlineOnly(cell, depth+1).joined(), "|", `\|`))
		}
		if len(cells) > 0 {
			rows = append(rows, cells)
			width = max(width, len(cells))
		}
	}
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type != html.ElementNode {
			continue
		}
		switch ch.Data {
		case "caption":
			out = append(out, paragraphs(c.inlineOnly(ch, depth+1))...)
		case "tr":
			row(ch, depth+1)
		case "thead", "tbody", "tfoot":
			for tr := ch.FirstChild; tr != nil; tr = tr.NextSibling {
				if tr.Type == html.ElementNode && tr.Data == "tr" {
					row(tr, depth+2)
				}
			}
		}
	}
	if len(rows) == 0 {
		return out
	}
	// Only the header has to be as wide as the widest row: the renderer pads
	// short body rows itself and cuts anything past the header.
	for len(rows[0]) < width {
		rows[0] = append(rows[0], "")
	}
	lines := make([]string, 0, len(rows)+1)
	for i, cells := range rows {
		lines = append(lines, "| "+strings.Join(cells, " | ")+" |")
		if i == 0 {
			lines = append(lines, "|"+strings.Repeat(" --- |", width))
		}
	}
	return append(out, block{blockOther, strings.Join(lines, "\n")})
}

// fence renders a <pre> as a fenced code block, whitespace kept.
func (c *conv) fence(n *html.Node) string {
	lines := strings.Split(c.rawText(n), "\n")
	for i, l := range lines {
		l = strings.TrimRightFunc(l, unicode.IsSpace)
		// A line of the code that is itself a fence would end the block
		// early.
		if strings.HasPrefix(strings.TrimLeft(l, " "), "```") {
			l = zeroWidth + l
		}
		lines[i] = l
	}
	for len(lines) > 0 && lines[0] == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return ""
	}
	return "```\n" + strings.Join(lines, "\n") + "\n```"
}

// rawText collects the text under n as written (no collapsing, no enrichers),
// by loop rather than recursion.
func (c *conv) rawText(root *html.Node) string {
	var b strings.Builder
	n := root
	for {
		descend := false
		switch n.Type {
		case html.TextNode:
			for _, r := range n.Data {
				switch {
				case r == '\r':
				case r < 0x20 && r != '\n' && r != '\t', r == 0x7f:
				default:
					b.WriteRune(r)
				}
			}
		case html.ElementNode:
			switch {
			case skipped(n):
			case c.isSecret(n):
				c.flattenSecret(n)
			case n.Data == "br":
				b.WriteByte('\n')
			default:
				descend = true
			}
		}
		if descend && n.FirstChild != nil {
			n = n.FirstChild
			continue
		}
		for {
			if n == root {
				return b.String()
			}
			if n.NextSibling != nil {
				n = n.NextSibling
				break
			}
			n = n.Parent
		}
	}
}

// fromTokens is the fallback for input the parser refuses (nesting past its
// limit): the text of the document, read straight off the tokenizer, as
// paragraphs without formatting. Secret blocks are still kept apart, by
// counting <section> tags.
func (c *conv) fromTokens(src string) string {
	z := html.NewTokenizer(strings.NewReader(src))
	main := &inlineBuf{}
	il := main
	secretDepth := 0
	skipTag, skipDepth := "", 0
	endSecret := func() {
		c.addSecret(joinBlocks(paragraphs(il)))
		il, secretDepth = main, 0
	}
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt == html.TextToken {
			if skipTag == "" {
				il.text(c.enrich(string(z.Text())), inlineCtx{})
			}
			continue
		}
		if tt != html.StartTagToken && tt != html.EndTagToken && tt != html.SelfClosingTagToken {
			continue
		}
		tok := z.Token()
		tag := tok.Data
		if skipTag != "" {
			if tag == skipTag {
				switch tt {
				case html.StartTagToken:
					skipDepth++
				case html.EndTagToken:
					if skipDepth--; skipDepth == 0 {
						skipTag = ""
					}
				}
			}
			continue
		}
		if dropped[tag] {
			// <embed> is void: it has no end tag to wait for.
			if tt == html.StartTagToken && tag != "embed" {
				skipTag, skipDepth = tag, 1
			}
			continue
		}
		switch {
		case tag == "br":
			il.hardBreak()
		case tag == "img":
			il.text(attrOf(tok.Attr, "alt"), inlineCtx{})
		case tag == "section" && tt == html.StartTagToken:
			if secretDepth > 0 {
				secretDepth++
			} else if secretClass(tag, attrOf(tok.Attr, "class")) {
				main.softBreak()
				il, secretDepth = &inlineBuf{}, 1
			} else {
				il.softBreak()
			}
		case tag == "section" && tt == html.EndTagToken && secretDepth > 0:
			if secretDepth--; secretDepth == 0 {
				endSecret()
			}
		case tag == "a" && tt == html.StartTagToken:
			if target := linkTarget(attrOf(tok.Attr, "data-uuid")); target != "" {
				c.addLink(parseUUID(target))
			}
		default:
			flattenEdge(tag, il)
		}
	}
	if secretDepth > 0 {
		endSecret()
	}
	return finish(joinBlocks(paragraphs(main)))
}

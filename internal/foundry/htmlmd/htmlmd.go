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
	"unicode/utf8"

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
	// MaxOutput caps the bytes of Result.Markdown and Result.Secrets together;
	// each gets half. Zero means MaxOutputBytes.
	MaxOutput int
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
	// PublicLinks is the part of Links that occurs in Markdown, the
	// player-visible text, in order. A link found only inside unrevealed secret
	// blocks is not in it: that the two documents are connected is as secret
	// as the block.
	PublicLinks []Link
	// Truncated reports that the conversion stopped short of the whole text:
	// the output reached its limit (Options.MaxOutput), or the source held
	// more markup or more links than one conversion takes, and what came
	// after is not in Markdown, Secrets or Links. What is there is complete up
	// to the cut, and a secret block open at the cut is secret to its end.
	Truncated bool
	// Work is how much the conversion did, in units that cost about the same
	// each (a few nanoseconds; at most seventeen where it was measured, see
	// TestTimePerWorkUnit): WorkBase for the conversion itself, one for every byte of
	// source read, WorkPerTag for every tag and every enricher in it,
	// WorkPerAttr for every attribute of a tag, and
	// more for a tag inside many open elements, one for every byte of output
	// made, and one for every character a pass over a finished line looked
	// at. It depends on the source and the options
	// alone, never on the machine or its load, so a caller can hold many
	// conversions to a budget of real work rather than of source bytes. It is
	// at most WorkBase plus MaxWorkPerByte for each byte of source and of
	// output (as written, before it is cut to its limit), and the output is
	// bounded by Options.MaxOutput whatever the source.
	Work int
}

const (
	// WorkBase is the part of Result.Work every conversion has, however
	// short its text.
	WorkBase = 512
	// WorkPerTag is what a tag adds to Result.Work beyond its bytes, and what
	// an enricher adds (anything that may be one: an `@`, an `&`, a `[[`): a
	// tag costs a parser about as much as thirty characters of text, and so
	// does reading an enricher.
	WorkPerTag = 32
	// WorkPerAttr is what an attribute of a tag adds beyond its bytes: the
	// tokenizer and the parser make two strings and a record of each, which
	// costs them as much as a dozen characters of text and more.
	WorkPerAttr = 16
	// MaxWorkPerByte bounds Result.Work: no text makes a conversion do more
	// work than this for each byte of its source and each byte it writes
	// (links are what makes a text write more than it holds: a name or an
	// address many times its length).
	MaxWorkPerByte = 64
)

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

	// MaxOutputBytes is the default limit on the output of one conversion,
	// Markdown and Secrets together. It is a fixed number because the size of
	// the output is not a function of the size of the source: an unlabelled
	// link is thirty bytes that are replaced by its target's name, which may
	// be hundreds.
	MaxOutputBytes = 1 << 20
	// maxTags is how much markup FromHTML parses: the source is cut before
	// the tag past this many. The parse tree costs memory per tag, not per
	// byte — a megabyte of `a<p>` is half a million nodes of over a hundred
	// bytes each, and a table costs the parser several times the work of a
	// paragraph. A page a person wrote stays far below the limit: with this
	// many tags in it, a text that still fits an entry has three characters
	// to the tag.
	maxTags = 32 << 10
	// maxLinks is how many distinct links one conversion records.
	maxLinks = 4096
)

// FromHTML converts Foundry HTML.
func FromHTML(src string, opts Options) Result {
	c := newConv(opts)
	c.work = WorkBase + len(src)
	if cut := tagLimit(src, maxTags); cut < len(src) {
		// Text is only ever lost behind a cut, and a secret block the cut
		// leaves open is secret to its end for the parser and the tokenizer
		// alike.
		src, c.truncated = src[:cut], true
	}
	c.work += WorkPerTag * strings.Count(src, "<")
	var markdown string
	sv := surveyHTML(src)
	c.work += WorkPerAttr * sv.attrs
	if sv.deep {
		markdown = c.fromTokens(src, false)
	} else {
		c.work += workPerLevel * sv.walk
		markdown = c.surveyed(src, sv)
	}
	return c.result(markdown)
}

// surveyed converts src through the parser as far as the survey lets the
// tree be trusted, and reads the rest as secret.
func (c *conv) surveyed(src string, sv survey) string {
	end := len(src)
	if sv.hasCut {
		end = sv.cut
	}
	markdown, done := c.tree(src[:end], sv.secrets, sv.selects, sv.hasCut, 0)
	if done < len(src) {
		c.fromTokens(src[done:], true)
	}
	return markdown
}

// treeHTML converts src through the parser, with the start tags of secrets
// at the offsets given checked as in tree, and what the tree is not trusted
// with read as secret.
func (c *conv) treeHTML(src string, secrets []int, attempt int) string {
	markdown, done := c.tree(src, secrets, nil, false, attempt)
	if done < len(src) {
		c.fromTokens(src[done:], true)
	}
	return markdown
}

// tree converts src through the parser and returns the Markdown of as much
// of it as the tree can be trusted with, and how much that is. secrets and
// selects are the offsets of the start tags of unrevealed secret blocks and
// of <select> elements as the tokenizer alone reads them (see surveyHTML),
// and beyond says that src is the front of a longer text with a secret in
// what follows. The parser has to have made an element of every secret's
// start tag: where it dropped one, another parser may not have, and nothing
// says where that one would end the block. And a select must not stand where
// a secret may be open. So from the first tag that fails this (see inspect)
// the text is secret as a whole, which is the caller's to read, and only
// what stands before it is converted as a tree.
func (c *conv) tree(src string, secrets, selects []int, beyond bool, attempt int) (string, int) {
	marks := mergeMarks(secrets, selects)
	parsed, name := src, ""
	if len(marks) > 0 {
		name = markName()
		parsed = markTags(src, marks, name)
	}
	// The body context makes the parser accept a fragment and a whole document
	// alike. It refuses input nested deeper than 512 open elements; such input
	// still yields its text through the tokenizer.
	nodes, err := html.ParseFragment(strings.NewReader(parsed), &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body})
	if err != nil {
		return c.fromTokens(src, false), len(src)
	}
	if cut := c.inspect(nodes, name, marks, beyond); cut >= 0 {
		if attempt >= 2 {
			// Cutting the text changes nothing about the tags before the
			// cut, so this is not expected to happen; if it does, the
			// first secret's start is the one cut that leaves no secret
			// to check.
			if cut = 0; len(secrets) > 0 {
				cut = secrets[0]
			}
		}
		if cut == 0 {
			return "", 0
		}
		c.work += cut
		before := func(offs []int) []int {
			n := 0
			for n < len(offs) && offs[n] < cut {
				n++
			}
			return offs[:n]
		}
		return c.tree(src[:cut], before(secrets), before(selects), true, attempt+1)
	}
	f := &flow{}
	for _, n := range nodes {
		c.blockNode(n, f, 0, 0)
	}
	c.flush(f)
	return finish(joinBlocks(f.out)), len(src)
}

// tagLimit returns the index of the tag after the first limit ones in src, or
// len(src) when it has no more than that. Anything that opens with `<` counts:
// each makes the parser build a node, and the text before it another.
func tagLimit(src string, limit int) int {
	at := 0
	for range limit + 1 {
		i := strings.IndexByte(src[at:], '<')
		if i < 0 {
			return len(src)
		}
		at += i + 1
	}
	return at - 1
}

// FromMarkdown converts a Markdown-format journal page (text.format 2). The
// Markdown is kept and Foundry's enrichers are rewritten. Raw HTML in the page
// is converted or dropped (the renderer would show it as literal text), and an
// unrevealed <section class="secret"> goes to Result.Secrets exactly as in
// FromHTML; one whose end cannot be told for certain takes the rest of the
// page with it.
func FromMarkdown(src string, opts Options) Result {
	c := newConv(opts)
	c.work = WorkBase + len(src) + WorkPerTag*strings.Count(src, "<")
	// Line ends as Foundry's Markdown converter normalizes them: where a line
	// starts decides what is code to it.
	if strings.Contains(src, "\r") {
		src = strings.ReplaceAll(strings.ReplaceAll(src, "\r\n", "\n"), "\r", "\n")
	}
	return c.result(c.fromMarkdown(src))
}

// conv is the state of one conversion.
type conv struct {
	opts  Options
	links []Link
	// seen holds the marks of every link in links.
	seen map[Link]uint8
	// public are the links recorded while inSecret was false. A path that
	// collects secret text must set inSecret for as long as it does, or the
	// links in that text count as public.
	public  []Link
	secrets []string
	// inSecret: the walk is inside an unrevealed secret block, whose text is
	// collected apart. A secret nested in it stays part of it.
	inSecret bool
	// room is how many bytes of text the conversion still takes, for the
	// public text and for the secrets. Text is counted where it enters the
	// output buffers, so nothing downstream ever holds more than the limit
	// plus the markup written around it; result cuts to the exact limit.
	room [2]int
	// limit is what room started as.
	limit int
	// truncated: something was left out; see Result.Truncated.
	truncated bool
	// work counts the source bytes read and the output bytes made; see
	// Result.Work.
	work     int
	res      resolver
	brackets bracketMatch
	// tagRaw holds the tag being read on the Markdown path, as written, and
	// enriched the text being read there once its enrichers are rewritten.
	tagRaw, enriched []byte
}

func newConv(opts Options) *conv {
	limit := opts.MaxOutput
	if limit <= 0 {
		limit = MaxOutputBytes
	}
	limit /= 2
	return &conv{opts: opts, room: [2]int{limit, limit}, limit: limit}
}

// side returns the room of the text being written: public or secret.
func (c *conv) side() *int {
	if c.inSecret {
		return &c.room[1]
	}
	return &c.room[0]
}

// full reports that the text being written takes no more.
func (c *conv) full() bool { return *c.side() <= 0 }

// take charges s to the room of the text being written and returns as much of
// it as still fits.
func (c *conv) take(s string) string {
	room := c.side()
	if len(s) > *room {
		c.truncated = true
		s = cutString(s, max(*room, 0))
	}
	*room -= len(s)
	c.work += len(s)
	return s
}

// cutString returns at most n bytes of s, ending on a rune boundary.
func cutString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// put appends text to an inline buffer, within the room there is. Text inside
// a link pays for the link's address too: the address is written once for
// every line of the label, so a long one in front of many short lines would
// otherwise be megabytes that nothing counted.
func (c *conv) put(il *inlineBuf, s string, ctx inlineCtx) {
	if ctx.href != "" && s != "" {
		room := c.side()
		if *room < len(ctx.href) {
			c.truncated = true
			*room = 0
			return
		}
		*room -= len(ctx.href)
	}
	if s = c.take(s); s != "" {
		il.text(s, ctx)
	}
}

// text appends the text of a text node: with its enrichers rewritten, except
// inside code, where the brackets are the point.
func (c *conv) text(il *inlineBuf, s string, ctx inlineCtx) {
	if ctx.style&styleCode != 0 || !hasEnricher(s) {
		c.put(il, s, ctx)
		return
	}
	c.enrich(s, func(part string) bool {
		c.put(il, part, ctx)
		return !c.full()
	})
}

// result finishes a conversion: the output cut to its limit, and every string
// in it a string of its own rather than a piece of something larger.
func (c *conv) result(markdown string) Result {
	r := Result{Links: c.links, PublicLinks: c.public}
	r.Markdown = c.fit(markdown, c.limit)
	room := c.limit
	for _, s := range c.secrets {
		if room <= 0 {
			c.truncated = true
			break
		}
		if s = c.fit(s, room); s != "" {
			r.Secrets = append(r.Secrets, s)
		}
		room -= len(s)
	}
	r.Truncated = c.truncated
	r.Work = c.work + c.res.steps
	return r
}

// fit cuts s to n bytes, at the end of a line where one is near, and returns
// it without the memory of what was cut off.
func (c *conv) fit(s string, n int) string {
	if len(s) <= n {
		return s
	}
	c.truncated = true
	s = cutString(s, n)
	if nl := strings.LastIndexByte(s, '\n'); nl >= len(s)/2 {
		s = s[:nl]
	}
	return strings.Clone(strings.TrimRightFunc(s, unicode.IsSpace))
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

func (f *flow) add(blocks ...block) {
	f.out = append(reserve(f.out, len(blocks)), blocks...)
}

// elements whose content is never text for a reader. Several of them hold raw
// markup as their text node (script, style, noscript, iframe, textarea, xmp,
// plaintext), which is why they are dropped rather than walked: what looks
// like a secret block in there is text to this parser, and may be a real one
// to another. <select> is dropped for the same reason from the other side —
// parsers differ in which tags inside it they keep.
var dropped = map[string]bool{
	"script": true, "style": true, "template": true, "head": true, "title": true, "noscript": true,
	"iframe": true, "noframes": true, "noembed": true, "object": true, "embed": true, "svg": true,
	"math": true, "audio": true, "video": true, "canvas": true,
	"select": true, "textarea": true, "xmp": true, "plaintext": true,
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

// opensSkip reports whether a tag token of a dropped element starts content to
// skip, on the paths that read tokens rather than a tree. <embed> is void. A
// self-closing tag closes itself only in foreign content (<svg/>); on an HTML
// element the slash means nothing, and the tokenizer is already reading the
// content of a <script/> as raw text.
func opensSkip(tt html.TokenType, tag string) bool {
	switch tt {
	case html.StartTagToken:
		return tag != "embed"
	case html.SelfClosingTagToken:
		return tag != "embed" && tag != "svg" && tag != "math"
	}
	return false
}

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
//
// The two classes are matched from opposite sides, because a wrong guess costs
// differently. "secret" is taken in any case and between any whitespace: a
// block mistaken for a secret is text withheld. "revealed" has to be the exact
// class a browser would match, lower case and between the five characters
// HTML splits classes at: a block mistaken for revealed is a secret shown.
func secretClass(tag, classes string) bool {
	return tag == "section" && hasClass(classes, "secret") && !hasExactClass(classes, "revealed")
}

// hasExactClass reports whether a class attribute holds name the way a
// browser's class matching decides it.
func hasExactClass(classes, name string) bool {
	for classes != "" {
		tok := classes
		if i := strings.IndexAny(classes, " \t\n\f\r"); i >= 0 {
			tok, classes = classes[:i], classes[i+1:]
		} else {
			classes = ""
		}
		if tok == name {
			return true
		}
	}
	return false
}

func (c *conv) isSecret(n *html.Node) bool {
	return !c.inSecret && secretClass(n.Data, attr(n, "class"))
}

// flush closes the paragraph being collected. A blank line in it (two <br> in
// a row) splits it in two.
func (c *conv) flush(f *flow) {
	f.out = c.paragraphs(f.out, &f.il)
	f.il.reset()
}

// paragraphs appends the paragraphs collected in il to out.
func (c *conv) paragraphs(out []block, il *inlineBuf) []block {
	if il.empty() {
		return out
	}
	lines := il.lines(&c.res)
	// The lines of a paragraph are collected in the slice they came in.
	para := lines[:0]
	for _, line := range lines {
		if line != "" {
			para = append(para, guardLine(line))
			continue
		}
		if len(para) > 0 {
			out = push(out, block{blockPara, strings.Join(para, "\n")})
			para = para[:0]
		}
	}
	if len(para) > 0 {
		out = push(out, block{blockPara, strings.Join(para, "\n")})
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
		c.text(&f.il, n.Data, inlineCtx{})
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
		if text := c.inlineOnly(n, depth).joined(&c.res); text != "" {
			// The renderer sheds a closing run of #; a heading that really
			// ends in one ("C #") keeps it behind a zero-width space.
			if strings.HasSuffix(text, "#") {
				text += zeroWidth
			}
			f.add(block{blockOther, strings.Repeat("#", int(n.Data[1]-'0')) + " " + text})
		}
	case "br":
		f.il.hardBreak()
	case "hr":
		c.flush(f)
		f.add(block{blockRule, "---"})
	case "pre":
		c.flush(f)
		if s := c.fence(n); s != "" {
			f.add(block{blockOther, s})
		}
	case "blockquote":
		c.flush(f)
		if nest >= maxNest {
			c.blockChildren(n, f, depth, nest)
			c.flush(f)
			break
		}
		if inner := joinBlocks(c.blocksOf(n, depth, nest+1)); inner != "" {
			f.add(block{blockOther, prefixLines(inner, "> ", "> ", ">")})
		}
	case "ul", "ol":
		c.flush(f)
		if s := c.list(n, depth, nest); s != "" {
			f.add(block{blockList, s})
		}
	case "table":
		c.flush(f)
		f.add(c.table(n, depth, nest)...)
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
		c.text(il, n.Data, ctx)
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
		c.put(il, attr(n, "alt"), ctx)
	case "a":
		if l, ok := contentLinkAttrs(n.Attr); ok {
			c.addLink(l)
			before := il.texts
			children(ctx)
			if il.texts == before {
				c.put(il, c.linkText(l, ""), ctx)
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
				c.put(il, href, ctx)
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

// flatten writes the text of a whole subtree as inline content without
// recursing: the fallback below maxDepth. Formatting is lost there, line
// structure and secrecy are not.
func (c *conv) flatten(root *html.Node, il *inlineBuf, ctx inlineCtx) {
	n := root
	for {
		descend := false
		switch n.Type {
		case html.TextNode:
			c.text(il, n.Data, ctx)
		case html.ElementNode:
			switch {
			case skipped(n):
			case c.isSecret(n):
				c.flattenSecret(n)
			case n.Data == "br":
				il.hardBreak()
			case n.Data == "img":
				c.put(il, attr(n, "alt"), ctx)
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
	c.addSecret(joinBlocks(c.paragraphs(nil, &il)))
}

func (c *conv) addSecret(markdown string) {
	if s := finish(markdown); s != "" {
		c.secrets = push(c.secrets, s)
	}
}

// contentLinkAttrs reads a link Foundry already enriched to
// <a class="content-link" data-uuid="…">, as pasted or exported HTML has it.
func contentLinkAttrs(attrs []html.Attribute) (Link, bool) {
	if target := linkTarget(attrOf(attrs, "data-uuid")); target != "" {
		return parseUUID(target), true
	}
	if !hasClass(attrOf(attrs, "class"), "content-link") {
		return Link{}, false
	}
	l := Link{Kind: attrOf(attrs, "data-type"), ID: attrOf(attrs, "data-id"), Compendium: attrOf(attrs, "data-pack") != ""}
	return l, l.Kind != "" || l.ID != ""
}

// absoluteHref returns href in the exact form the renderer's link pattern
// accepts — lower-case http(s) scheme, no whitespace, no parentheses — or ""
// when it is not an absolute http(s) URL.
func absoluteHref(href string) string {
	href = strings.TrimFunc(href, jsSpace)
	for _, scheme := range [...]string{"https://", "http://"} {
		if len(href) <= len(scheme) || !strings.EqualFold(href[:len(scheme)], scheme) {
			continue
		}
		// Most addresses are in that form already and are returned as they
		// are.
		plain := href[:len(scheme)] == scheme
		for i := len(scheme); plain && i < len(href); i++ {
			plain = href[i] < utf8.RuneSelf && !hrefEscaped(rune(href[i]))
		}
		if plain {
			return href
		}
		var b strings.Builder
		b.Grow(len(href) + 8)
		b.WriteString(scheme)
		for _, r := range href[len(scheme):] {
			if !hrefEscaped(r) {
				b.WriteRune(r)
				continue
			}
			var buf [utf8.UTFMax]byte
			for _, by := range buf[:utf8.EncodeRune(buf[:], r)] {
				const hex = "0123456789ABCDEF"
				b.WriteByte('%')
				b.WriteByte(hex[by>>4])
				b.WriteByte(hex[by&15])
			}
		}
		return b.String()
	}
	return ""
}

// hrefEscaped reports a character absoluteHref percent-encodes. Besides what
// the renderer's pattern forbids: angle brackets and the backslash, so a URL
// can neither spell a tag nor read as an escape in a table cell.
func hrefEscaped(r rune) bool {
	return r < 0x21 || r == 0x7f || jsSpace(r) || r == '(' || r == ')' || r == '<' || r == '>' || r == '\\'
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
		// "[ ] " and "[x] " open a task item to the renderer, which would
		// swallow the brackets of text that merely starts that way.
		if taskStart(body) {
			body = zeroWidth + body
		}
		if !strings.Contains(body, "\n") {
			items = push(items, marker+body)
			return
		}
		items = push(items, prefixLines(body, marker, strings.Repeat(" ", len(marker)), ""))
	}
	// One flow serves every item: an item's blocks are joined into its text
	// before the next one is read.
	f := &flow{}
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if nest+1 >= maxNest {
			for _, body := range c.flatItems(ch, depth+1) {
				add(body)
			}
			continue
		}
		f.out = f.out[:0]
		c.blockNode(ch, f, depth+1, nest+1)
		c.flush(f)
		if body := itemBody(f.out, ordered); body != "" {
			add(body)
		}
	}
	return strings.Join(items, "\n")
}

// prefixLines puts first in front of the first line of text, rest in front of
// every further line that holds something, and blank in front of those that
// do not. It writes the result in one piece: a line at a time, a megabyte of
// short lines is a hundred thousand small strings that all live until they
// are joined.
func prefixLines(text, first, rest, blank string) string {
	var b strings.Builder
	b.Grow(len(text) + len(first) + strings.Count(text, "\n")*max(len(rest), len(blank)))
	b.WriteString(first)
	for {
		l, more, found := strings.Cut(text, "\n")
		b.WriteString(l)
		if !found {
			return b.String()
		}
		b.WriteByte('\n')
		if text = more; text == "" || text[0] == '\n' {
			b.WriteString(blank)
		} else {
			b.WriteString(rest)
		}
	}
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
		for _, l := range il.lines(&c.res) {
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
// renderer honors. A table used for page layout (see layoutTable) is not a
// table to a reader: its cells are written one after the other as the blocks
// they hold.
func (c *conv) table(n *html.Node, depth, nest int) []block {
	type cellRow struct {
		cells []*html.Node
		depth int
	}
	var out []block
	var rows []cellRow
	row := func(tr *html.Node, depth int) {
		r := cellRow{depth: depth + 1}
		for cell := tr.FirstChild; cell != nil; cell = cell.NextSibling {
			if cell.Type == html.ElementNode && (cell.Data == "td" || cell.Data == "th") {
				r.cells = push(r.cells, cell)
			}
		}
		if len(r.cells) > 0 {
			rows = push(rows, r)
		}
	}
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type != html.ElementNode {
			continue
		}
		switch ch.Data {
		case "caption":
			out = c.paragraphs(out, c.inlineOnly(ch, depth+1))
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
	if layoutTable(n) {
		for _, r := range rows {
			for _, cell := range r.cells {
				out = append(out, c.blocksOf(cell, r.depth, nest)...)
			}
		}
		return out
	}
	width := 0
	lines := make([]string, 0, len(rows)+1)
	texts := make([][]string, 0, len(rows))
	for _, r := range rows {
		cells := make([]string, len(r.cells))
		for i, cell := range r.cells {
			cells[i] = strings.ReplaceAll(c.inlineOnly(cell, r.depth).joined(&c.res), "|", `\|`)
		}
		texts = append(texts, cells)
		width = max(width, len(cells))
	}
	if len(texts) == 0 {
		return out
	}
	// Only the header has to be as wide as the widest row: the renderer pads
	// short body rows itself and cuts anything past the header.
	for len(texts[0]) < width {
		texts[0] = append(texts[0], "")
	}
	for i, cells := range texts {
		lines = append(lines, "| "+strings.Join(cells, " | ")+" |")
		if i == 0 {
			lines = append(lines, "|"+strings.Repeat(" --- |", width))
		}
	}
	return append(out, block{blockOther, strings.Join(lines, "\n")})
}

// layoutTable reports a table that arranges a page rather than tabulating
// data: a cell holds block structure a pipe-table cell cannot (a heading, a
// list, a code block, a quote, a rule, another table), or the table is a
// single row with several paragraphs in a cell — the two-column layout older
// journals are full of. The walk is a loop that stops at the first such
// element, so tables nested in tables are each scanned only up to the next
// one.
func layoutTable(table *html.Node) bool {
	rows, paras, multi := 0, 0, false
	n := table
	for {
		if n.FirstChild != nil && (n == table || !skipped(n)) {
			n = n.FirstChild
		} else {
			for n != table && n.NextSibling == nil {
				n = n.Parent
			}
			if n == table {
				break
			}
			n = n.NextSibling
		}
		if n.Type != html.ElementNode {
			continue
		}
		switch n.Data {
		case "h1", "h2", "h3", "h4", "h5", "h6", "ul", "ol", "dl", "pre", "blockquote", "hr", "table":
			return true
		case "tr":
			rows++
		case "td", "th":
			paras = 0
		case "p":
			if paras++; paras > 1 {
				multi = true
			}
		}
	}
	return rows == 1 && multi
}

// fence renders a <pre> as a fenced code block, whitespace kept, without the
// empty lines at its start and end.
func (c *conv) fence(n *html.Node) string {
	text := c.take(c.rawText(n))
	var b strings.Builder
	blank := 0 // empty lines since the last line written
	for more := true; more; {
		var l string
		l, text, more = strings.Cut(text, "\n")
		if l = strings.TrimRightFunc(l, unicode.IsSpace); l == "" {
			blank++
			continue
		}
		if b.Len() == 0 {
			b.WriteString("```")
			blank = 0
		}
		for range blank + 1 {
			b.WriteByte('\n')
		}
		blank = 0
		// A line of the code that is itself a fence would end the block
		// early.
		if strings.HasPrefix(strings.TrimLeft(l, " "), "```") {
			b.WriteString(zeroWidth)
		}
		b.WriteString(l)
	}
	if b.Len() == 0 {
		return ""
	}
	b.WriteString("\n```")
	return b.String()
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
// paragraphs without formatting. A tokenizer cannot tell which </section> a
// parser would pair with a secret's start tag (one inside a table cell is
// ignored, for a start), so this path does not try: from the first unrevealed
// secret start tag on, everything is secret. With allSecret the text is secret
// from its first byte.
func (c *conv) fromTokens(src string, allSecret bool) string {
	z := html.NewTokenizer(strings.NewReader(src))
	main := &inlineBuf{}
	il := main
	secret := false
	skipTag, skipDepth := "", 0
	enterSecret := func() {
		if !secret {
			secret, il = true, &inlineBuf{}
			c.inSecret = true
		}
	}
	defer func() { c.inSecret = false }()
	if allSecret {
		enterSecret()
	}
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt == html.TextToken {
			if skipTag == "" {
				c.text(il, string(z.Text()), inlineCtx{})
			} else if rawSecretStart(z.Raw()) {
				// Text of a skipped element that another parser could read
				// as markup.
				enterSecret()
			}
			continue
		}
		if tt != html.StartTagToken && tt != html.EndTagToken && tt != html.SelfClosingTagToken {
			continue
		}
		tok := z.Token()
		tag := tok.Data
		// Also inside a skipped element: a parser may have left it already.
		if tt != html.EndTagToken && secretClass(tag, attrOf(tok.Attr, "class")) {
			enterSecret()
		}
		if skipTag != "" {
			if tag == skipTag {
				if opensSkip(tt, tag) {
					skipDepth++
				} else if tt == html.EndTagToken {
					if skipDepth--; skipDepth == 0 {
						skipTag = ""
					}
				}
			}
			continue
		}
		if dropped[tag] {
			if opensSkip(tt, tag) {
				skipTag, skipDepth = tag, 1
			}
			continue
		}
		switch {
		case tag == "br":
			il.hardBreak()
		case tag == "img":
			c.put(il, attrOf(tok.Attr, "alt"), inlineCtx{})
		case tag == "a" && tt == html.StartTagToken:
			if target := linkTarget(attrOf(tok.Attr, "data-uuid")); target != "" {
				c.addLink(parseUUID(target))
			}
		default:
			flattenEdge(tag, il)
		}
	}
	if secret {
		c.addSecret(joinBlocks(c.paragraphs(nil, il)))
	}
	return finish(joinBlocks(c.paragraphs(nil, main)))
}

// taskStart ports the renderer's TASK pattern (`^\[([ xX])\]\s+(.*)$`), which
// it applies to the first line of every list item.
func taskStart(line string) bool {
	return len(line) > 3 && line[0] == '[' && (line[1] == ' ' || line[1] == 'x' || line[1] == 'X') && line[2] == ']' && line[3] == ' '
}

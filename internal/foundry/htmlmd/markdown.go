package htmlmd

import (
	"bytes"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/net/html"
)

// A Markdown-format journal page (text.format 2) is Markdown with raw HTML
// mixed in: Foundry renders it through a Markdown converter that passes HTML
// along, and raw HTML is the only way such a page can hold a secret block.
// Glyphoxa's renderer shows raw HTML as literal text, so this path walks the
// page with the HTML tokenizer, hands the text between tags through as the
// Markdown it is, and turns the tags into the nearest Markdown or drops them.
//
// Secrecy outranks fidelity here, and two things stand between this path and
// knowing what a player's browser shows. The tokenizer sees tags, not a tree,
// so it cannot know which </section> a browser would pair with a secret's
// start tag. And the browser never parses the page itself but what Foundry's
// Markdown converter (showdown) made of it, which turns a tag inside code into
// text, one inside a link's title into an attribute value, and a line it takes
// for a link definition into nothing.
//
// So the path does not try to follow either. A secret starts wherever a start
// tag for one can be read, in the page as written or with its character
// references decoded, even inside text or an attribute this tokenizer does not
// read as markup. And once open, a secret closes only where its end is beyond
// doubt, which is decided by what may stand inside it rather than by what is
// known to go wrong: plain text, and tags that are written plainly (plainTag:
// one line, nothing in them Markdown could act on) of elements that cannot
// keep a </section> from closing it (simpleTag). Anything else between its
// start and its end — a tag with any other character in it, code, a comment,
// a table row, a link, an image or a link definition, wherever in the secret
// it stands and whatever comes after — and the rest of the page goes with it
// into Result.Secrets rather than into the Markdown. A blank line does not
// clear that: what such a construct did to the tags around it, it did.

// mdOut is one output document of the Markdown path: the public text, or one
// secret block.
type mdOut struct {
	// c is the conversion, which says how much text the document still takes.
	c   *conv
	buf []byte
	// level is the break the buffer ends in: 0 inside a line, 1 at a line
	// start, 2 at a paragraph start. Whitespace the source has there would
	// only stack blank lines, so text() drops it.
	level int
	// pending is a block marker ("## ", "- ") waiting for the first text of
	// its block; a block that stays empty never writes it.
	pending string
	// deferred are opening emphasis markers waiting for the first text, so
	// that the marker sits against the text (`<b> x</b>` is ` **x**`; the
	// renderer refuses `** x**`) and an empty element writes nothing.
	deferred string
	// open counts the emphasis markers written and not yet closed, so a stray
	// end tag writes no marker of its own.
	open map[string]int
	// writes counts write calls; a link compares it to learn whether its
	// label came out empty.
	writes int
	// lists is the stack of open lists: -1 for a bullet list, otherwise the
	// next number of an ordered one.
	lists []int
	inPre bool

	linkHref string
	link     *Link
	linkMark int
}

func (c *conv) newMdOut() *mdOut { return &mdOut{c: c, level: 2} }

func (o *mdOut) write(s string) {
	if s = o.c.take(s); s == "" {
		return
	}
	o.buf = reserve(o.buf, len(o.pending)+len(o.deferred)+len(s))
	o.buf = append(o.buf, o.pending...)
	o.buf = append(o.buf, o.deferred...)
	o.buf = append(o.buf, s...)
	o.pending, o.deferred = "", ""
	o.level = 0
	o.writes++
}

func mdBlank(b byte) bool { return b == ' ' || b == '\t' || b == '\n' }

// text appends source text as it stands.
func (o *mdOut) text(s string) {
	if o.inPre {
		o.write(s)
		return
	}
	i := 0
	for i < len(s) && mdBlank(s[i]) {
		i++
	}
	if o.level > 0 {
		if i == len(s) {
			return
		}
		// Indentation on the text's own line is Markdown's business; the
		// blank lines before it are not.
		nl := strings.LastIndexByte(s[:i], '\n')
		if o.pending != "" {
			nl = i - 1
		}
		s = s[nl+1:]
		i -= nl + 1
	}
	if o.deferred != "" && !o.c.full() {
		// Leading whitespace goes in front of the waiting markers.
		o.buf = append(o.buf, o.pending...)
		o.buf = append(o.buf, o.c.take(s[:i])...)
		o.pending = ""
		s = s[i:]
	}
	o.write(s)
}

// trimRight drops the trailing bytes that are in cut.
func (o *mdOut) trimRight(cut string) {
	n := len(o.buf)
	for n > 0 && strings.IndexByte(cut, o.buf[n-1]) >= 0 {
		n--
	}
	o.buf = o.buf[:n]
}

// brk ends the paragraph.
func (o *mdOut) brk() {
	if o.pending != "" || o.level == 2 {
		return
	}
	o.trimRight(" \t\n")
	if len(o.buf) > 0 {
		o.buf = append(o.buf, "\n\n"...)
	}
	o.level = 2
}

// line ends the line, if it holds anything.
func (o *mdOut) line() {
	if o.level > 0 {
		return
	}
	o.trimRight(" \t")
	if n := len(o.buf); n > 0 && o.buf[n-1] != '\n' {
		o.buf = append(o.buf, '\n')
	}
	o.level = 1
}

// br ends the line unconditionally (<br>).
func (o *mdOut) br() {
	if o.inPre {
		o.buf = append(o.buf, '\n')
		return
	}
	o.trimRight(" \t")
	if len(o.buf) > 0 {
		o.buf = append(o.buf, '\n')
	}
	o.level = max(o.level, 1)
}

func (o *mdOut) openMarker(m string) {
	if o.inPre {
		return
	}
	if o.open == nil {
		o.open = map[string]int{}
	}
	// An element inside one of its own kind adds nothing to the text, and
	// its marker would break the pair around it (`**a**b**c**`); it is only
	// counted, so that its end tag is not taken for the outer one's.
	if o.open[m]++; o.open[m] > 1 {
		return
	}
	o.deferred += m
}

func (o *mdOut) closeMarker(m string) {
	if o.inPre || o.open[m] == 0 {
		return
	}
	if o.open[m]--; o.open[m] > 0 {
		return
	}
	if strings.HasSuffix(o.deferred, m) {
		o.deferred = o.deferred[:len(o.deferred)-len(m)]
		return
	}
	// The closer goes against the text too; the space it skips follows it.
	end := len(o.buf)
	for end > 0 && (o.buf[end-1] == ' ' || o.buf[end-1] == '\t') {
		end--
	}
	tail := " "
	if len(o.buf)-end <= 16 {
		// A longer run of blanks is not moved behind every marker in turn;
		// it reads as one space anyway.
		tail = string(o.buf[end:])
	}
	o.buf = o.buf[:end]
	o.write(m + tail)
}

func (o *mdOut) closeLink(c *conv) {
	if o.link != nil {
		if o.writes == o.linkMark {
			o.text(c.linkText(*o.link, ""))
		}
		o.link = nil
	}
	if o.linkHref != "" {
		if o.writes == o.linkMark {
			o.write(o.linkHref)
		}
		o.write("](" + o.linkHref + ")")
		o.linkHref = ""
	}
}

// done closes what the page left open and returns the document.
func (o *mdOut) done(c *conv) string {
	o.closeLink(c)
	if o.inPre {
		o.endPre()
	}
	// The string is made of what is kept, not cut out of the whole buffer.
	return defuseScript(string(bytes.TrimLeft(bytes.TrimRightFunc(o.buf, unicode.IsSpace), "\n")))
}

func (o *mdOut) endPre() {
	o.inPre = false
	if n := len(o.buf); n > 0 && o.buf[n-1] != '\n' {
		o.buf = append(o.buf, '\n')
	}
	o.write("```")
	o.brk()
}

// autolink writes what stood in angle brackets and was no tag: a URL as a
// link, an address as itself. Anything with spaces or quotes in it was meant
// as a tag and is dropped like one.
func (o *mdOut) autolink(raw string, start bool) {
	if !start || len(raw) < 3 {
		return
	}
	inner := raw[1 : len(raw)-1]
	if strings.ContainsAny(inner, " \t\n\"'<>") {
		return
	}
	if href := absoluteHref(inner); href != "" {
		o.write("[" + href + "](" + href + ")")
		return
	}
	o.text(inner)
}

var mdMarkers = map[string]string{
	"b": "**", "strong": "**", "i": "*", "em": "*", "s": "~~", "del": "~~", "strike": "~~",
	"code": "`", "kbd": "`", "samp": "`", "tt": "`",
}

// tag writes what one HTML tag means in Markdown.
func (o *mdOut) tag(c *conv, name string, attrs []html.Attribute, start bool) {
	if m, ok := mdMarkers[name]; ok {
		if start {
			o.openMarker(m)
		} else {
			o.closeMarker(m)
		}
		return
	}
	switch name {
	case "br":
		o.br()
	case "hr":
		o.brk()
		o.write("---")
		o.brk()
	case "img":
		if start {
			o.text(attrOf(attrs, "alt"))
		}
	case "h1", "h2", "h3", "h4", "h5", "h6":
		o.pending = ""
		o.brk()
		if start {
			o.pending = strings.Repeat("#", int(name[1]-'0')) + " "
		}
	case "ul", "ol":
		if start {
			if len(o.lists) == 0 {
				o.brk()
			} else {
				o.line()
			}
			if name == "ul" {
				o.lists = append(o.lists, -1)
			} else {
				o.lists = append(o.lists, 1)
			}
			return
		}
		o.pending = ""
		if len(o.lists) > 0 {
			o.lists = o.lists[:len(o.lists)-1]
		}
		if len(o.lists) == 0 {
			o.brk()
		} else {
			o.line()
		}
	case "li":
		o.pending = ""
		if !start {
			return
		}
		o.line()
		marker := "- "
		if n := len(o.lists); n > 0 && o.lists[n-1] > 0 {
			marker = strconv.Itoa(o.lists[n-1]) + ". "
			o.lists[n-1]++
		}
		// The renderer structures four levels of list; deeper ones join the
		// innermost.
		indent := strings.Repeat("  ", min(max(len(o.lists)-1, 0), maxNest-1))
		o.pending = indent + marker
	case "pre":
		if start && !o.inPre {
			o.brk()
			o.write("```\n")
			o.inPre = true
		} else if !start && o.inPre {
			o.endPre()
		}
	case "a":
		o.closeLink(c)
		if !start {
			return
		}
		if l, ok := contentLinkAttrs(attrs); ok {
			c.addLink(l)
			o.link, o.linkMark = &l, o.writes
		} else if href := absoluteHref(attrOf(attrs, "href")); href != "" {
			o.write("[")
			o.linkHref, o.linkMark = href, o.writes
		}
	case "tr":
		o.line()
	case "td", "th":
		if start && o.level == 0 {
			o.write(" ")
		}
	default:
		if blockLevel[name] {
			o.brk()
		}
	}
}

// secretScan is the state of secret-block detection over a token stream.
type secretScan struct {
	// open: inside an unrevealed secret block.
	open bool
	// depth counts the <section> elements open inside it, itself included.
	depth int
	// terminal: the block's end can no longer be told; it runs to the end of
	// the page.
	terminal bool
}

// simpleTag lists the elements that may stand between a secret's start and
// its end without putting the end in doubt. None of them is one an HTML parser
// refuses to close a section across (table, td, th, caption, marquee, applet,
// object, template, html and foreign content are), none switches the
// tokenizer to raw text, and none is code to the Markdown converter. With
// only these open, a </section> closes the innermost open section, for the
// parser as for the count kept here.
var simpleTag = map[string]bool{
	"a": true, "abbr": true, "address": true, "article": true, "aside": true, "b": true, "big": true,
	"blockquote": true, "br": true, "center": true, "cite": true, "dd": true, "del": true, "dfn": true,
	"div": true, "dl": true, "dt": true, "em": true, "figcaption": true, "figure": true, "font": true,
	"footer": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "header": true,
	"hr": true, "i": true, "img": true, "ins": true, "li": true, "main": true, "mark": true, "nav": true,
	"ol": true, "p": true, "q": true, "s": true, "small": true, "span": true, "strike": true, "strong": true,
	"sub": true, "sup": true, "u": true, "ul": true, "wbr": true,
}

// mdLine follows the page as the Markdown converter reads it, far enough to
// tell where it could have taken an end tag for something else.
//
// Besides code, that is its link syntax, in every form of which some part
// swallows a tag: the target and the title of `[text](target "title")` become
// attribute values, as does the label of an image; so does the id of
// `[text][id]`; and a line that is a link definition (`[id]: target "title"`)
// is removed from the page. All of them need a bracket first, so a paragraph
// is followed bracket by bracket, and a blank line, which no such syntax
// crosses, starts afresh.
type mdLine struct {
	// depth counts the brackets open in the paragraph: a tag in there may be
	// an image's label or a reference's id.
	depth int
	// tail: a bracket closed in front of `(` or `:`, or an image started. A
	// target or a title may run from there to anywhere in the paragraph.
	// linked is the same, and stays set over the end of the paragraph until
	// the caller clears it.
	tail, linked bool
	// after: the last thing read was a closing bracket, give or take spaces
	// and one line break; newline says that break was read.
	after, newline bool
	// bang: the last byte was `!`.
	bang bool
	// start: the line holds nothing so far but what may stand in front of a
	// link definition (indentation, quote and list markers). defined: it
	// opened with a bracket after that, and so may be a definition, whose id
	// runs up to the last `]:` on the line, over other brackets.
	start, defined bool
	// indent: the line holds a tab or four spaces in a row, which is how an
	// indented code block starts, also behind a quote or list marker.
	indent bool
	spaces int
	// blank: the line so far is empty or blank, and started in a text token.
	blank bool
}

// doubt reports whether a tag at this point may be something else to the
// Markdown converter than the tag it is.
func (m *mdLine) doubt() bool { return m.depth > 0 || m.tail || m.defined || m.indent }

// feed reads the raw text of one token. It reports whether the token holds
// what opens code spans and fences: a backtick, or three tildes in a row.
func (m *mdLine) feed(raw []byte, text bool) (code bool) {
	if !text {
		m.blank = false
	}
	tildes := 0
	for _, b := range raw {
		if b == '~' {
			if tildes++; tildes >= 3 {
				code = true
			}
		} else {
			tildes = 0
		}
		if m.after {
			switch b {
			case '(', ':':
				m.tail, m.linked = true, true
				m.after = false
			case ' ', '\t':
			case '\n':
				m.after = !m.newline
				m.newline = true
			default:
				m.after = false
			}
		}
		bang := m.bang
		m.bang = b == '!'
		switch b {
		case ' ':
			if m.spaces++; m.spaces >= 4 {
				m.indent = true
			}
			continue
		case '\t':
			m.indent = true
			continue
		case '\n':
			if m.blank {
				m.depth, m.tail, m.after = 0, false, false
			}
			m.indent, m.spaces, m.blank = false, 0, text
			m.start, m.defined = true, false
			continue
		case '`':
			code = true
		case '[':
			m.depth++
			m.tail = m.tail || bang
			m.linked = m.linked || bang
			m.defined = m.defined || m.start
		case ']':
			if m.depth > 0 {
				m.depth--
			}
			m.after, m.newline = true, false
		}
		m.spaces, m.blank = 0, false
		if !strings.ContainsRune(">-*+.)0123456789", rune(b)) {
			m.start = false
		}
	}
	return code
}

// doubtful reports whether a token inside an open secret leaves it open to
// doubt where the secret ends: a tag that is not written plainly, a table row
// (a cell keeps an end tag from closing anything outside it), or the syntax of
// a link, an image or a link definition anywhere up to here in the paragraph.
// Code, comments, and elements off the list of simple ones are found by
// fromMarkdown itself.
func doubtful(tt html.TokenType, raw []byte, line *mdLine) bool {
	if line.linked {
		return true
	}
	if tt == html.TextToken {
		return bytes.IndexByte(raw, '|') >= 0
	}
	return !plainTag(raw)
}

// validTag reports a name an HTML element can have. What the tokenizer reads as
// a tag but fails this is prose in angle brackets: `<https://…>`, `<a@b.c>`.
func validTag(name string) bool {
	if name == "" || !isLetter(name[0]) {
		return false
	}
	for i := 1; i < len(name); i++ {
		if b := name[i]; !isLetter(b) && (b < '0' || b > '9') && b != '-' {
			return false
		}
	}
	return true
}

// indexFold returns the index of word, which is lower-case ASCII, in b,
// whatever the case of the ASCII letters there.
func indexFold(b []byte, word string) int {
	for i := 0; i+len(word) <= len(b); i++ {
		j := 0
		for j < len(word) {
			c := b[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != word[j] {
				break
			}
			j++
		}
		if j == len(word) {
			return i
		}
	}
	return -1
}

// secretWord reports whether b spells "secret", as written or once its
// character references are decoded (`&#115;ecret`).
func secretWord(b []byte) bool {
	if indexFold(b, "secret") >= 0 {
		return true
	}
	return bytes.IndexByte(b, '&') >= 0 && indexFold([]byte(html.UnescapeString(string(b))), "secret") >= 0
}

// rawSecretStart reports whether text that is not parsed as markup here (the
// content of a skipped or raw-text element, a comment, the inside of a tag)
// spells the start tag of a secret section. It is deliberately crude and errs
// towards yes: another parser may read that text as markup, and it would
// decode the character references of the attributes it finds.
func rawSecretStart(text []byte) bool {
	i := indexFold(text, "<section")
	return i >= 0 && secretWord(text[i+len("<section"):])
}

// unslash returns raw without its backslashes. The Markdown converter removes
// one in front of punctuation, so `class\="secret"` may reach the browser as
// the attribute it does not look like.
func unslash(raw []byte) []byte {
	if bytes.IndexByte(raw, '\\') < 0 {
		return raw
	}
	return bytes.ReplaceAll(raw, []byte{'\\'}, nil)
}

// plainTag reports a tag written on one line with nothing in it that Markdown
// could act on: letters, digits, spaces, and the punctuation of attributes.
// Only such a tag reaches the browser as it stands in the page for certain.
func plainTag(raw []byte) bool {
	if len(raw) < 3 || raw[0] != '<' || raw[len(raw)-1] != '>' {
		return false
	}
	for _, b := range raw[1 : len(raw)-1] {
		if !isLetter(b) && (b < '0' || b > '9') && !strings.ContainsRune(` ="'-/`, rune(b)) {
			return false
		}
	}
	return true
}

// plainEndTag reports `</section>` as it has to be written to count as the
// end of a secret: on one line, nothing but spaces before the bracket.
func plainEndTag(raw []byte) bool {
	const open = "</section"
	if len(raw) <= len(open) || !strings.EqualFold(string(raw[:len(open)]), open) || raw[len(raw)-1] != '>' {
		return false
	}
	return len(bytes.Trim(raw[len(open):len(raw)-1], " ")) == 0
}

// markdownSecretStart reports whether a start tag of a Markdown page opens an
// unrevealed secret. Beyond what the attributes say as this tokenizer reads
// them: a tag that is not plain may reach the browser with other attributes
// than these (a link in it breaks a quoted value open, a line taken for a
// link definition vanishes, a backslash is removed), and then the mere word
// decides, revealed or not.
func markdownSecretStart(name string, attrs []html.Attribute, raw []byte) bool {
	if name != "section" {
		return false
	}
	return secretClass(name, attrOf(attrs, "class")) || (!plainTag(raw) && secretWord(unslash(raw)))
}

// decodeEntities decodes the well-formed character references (`&amp;`,
// `&#160;`) of a Markdown page, as the browser showing the page would. An
// ampersand that starts none stays as written.
func decodeEntities(s string) string {
	if !strings.Contains(s, "&") {
		return s
	}
	var b strings.Builder
	for {
		i := strings.IndexByte(s, '&')
		if i < 0 {
			break
		}
		b.WriteString(s[:i])
		s = s[i:]
		j := 1
		for j < len(s) && j < 34 && (isLetter(s[j]) || (s[j] >= '0' && s[j] <= '9') || s[j] == '#') {
			j++
		}
		if j > 1 && j < len(s) && s[j] == ';' {
			b.WriteString(html.UnescapeString(s[:j+1]))
			s = s[j+1:]
		} else {
			b.WriteByte('&')
			s = s[1:]
		}
	}
	b.WriteString(s)
	return b.String()
}

// fromMarkdown converts a Markdown page; see the comment at the top of this
// file. It returns the public Markdown and records secrets and links on c.
func (c *conv) fromMarkdown(src string) string {
	z := html.NewTokenizer(strings.NewReader(src))
	pub := c.newMdOut()
	cur := pub
	var sec secretScan
	line := mdLine{start: true}
	skipTag, skipDepth := "", 0

	// openSecret starts a secret at a start tag. One that is not written
	// plainly, or that stands where a link or a definition may have taken it
	// in, has no end that can be told.
	openSecret := func(raw []byte, before *mdLine) {
		pub.brk()
		cur = c.newMdOut()
		sec = secretScan{open: true, depth: 1}
		sec.terminal = raw == nil || !plainTag(raw) || before.doubt()
		line.linked = false
		c.inSecret = true
	}
	closeSecret := func() {
		if s := cur.done(c); s != "" {
			c.secrets = push(c.secrets, s)
		}
		cur, sec = pub, secretScan{}
		c.inSecret = false
	}
	// lose gives up on telling where the secret ends.
	lose := func() {
		if !sec.open {
			openSecret(nil, nil)
		}
		sec.terminal = true
	}

	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		raw := z.Raw()
		// What the Markdown converter has seen of the line and the paragraph
		// before this token decides whether an end tag here is one.
		before := line
		if line.feed(raw, tt == html.TextToken) && sec.open {
			sec.terminal = true
		}
		if sec.open && !sec.terminal && doubtful(tt, raw, &line) {
			sec.terminal = true
		}
		if tt == html.TextToken {
			if skipTag != "" {
				if rawSecretStart(unslash(raw)) {
					lose()
				}
				continue
			}
			text := decodeEntities(string(raw))
			if !cur.inPre && hasEnricher(text) {
				// In one piece: where a text starts decides what of its
				// leading whitespace is kept.
				room := *c.side()
				c.enriched = c.enriched[:0]
				c.enrich(text, func(part string) bool {
					c.enriched = append(reserve(c.enriched, len(part)), part...)
					return len(c.enriched) <= room
				})
				text = string(c.enriched)
			}
			cur.text(text)
			continue
		}
		if tt != html.StartTagToken && tt != html.EndTagToken && tt != html.SelfClosingTagToken {
			// Comments and doctypes: not text, and not on the list of what a
			// secret may hold and still end.
			if rawSecretStart(unslash(raw)) {
				lose()
			} else if sec.open {
				sec.terminal = true
			}
			continue
		}
		// Reading the token rewrites the tokenizer's buffer in place (names
		// lower-cased, attribute values decoded), so the tag as written is
		// copied first.
		c.tagRaw = append(c.tagRaw[:0], raw...)
		raw = c.tagRaw
		tok := z.Token()
		name := tok.Data
		start := tt != html.EndTagToken
		if len(tok.Attr) > 0 {
			c.work += WorkPerAttr * countAttrs(raw)
		}
		secretStart := start && markdownSecretStart(name, tok.Attr, raw)
		// A start tag written inside this one: in an attribute value, which a
		// link in front of it may have ended early.
		if rawSecretStart(unslash(raw[1:])) {
			lose()
		}

		if skipTag != "" {
			// A parser may have left the skipped element long before its end
			// tag, so a secret that starts in here is taken at its word, and
			// nothing after it is trusted to end it.
			if secretStart {
				lose()
			}
			if name == skipTag {
				if opensSkip(tt, name) {
					skipDepth++
				} else if tt == html.EndTagToken {
					if skipDepth--; skipDepth == 0 {
						skipTag = ""
					}
				}
			}
			continue
		}
		if !validTag(name) {
			if sec.open {
				sec.terminal = true
			}
			cur.autolink(string(raw), start)
			continue
		}
		if dropped[name] {
			// Inside a secret, an element whose content is skipped makes the
			// tag count unreliable: a parser can ignore the end tag the skip
			// waits for, or close the element early.
			if sec.open {
				sec.terminal = true
			}
			if opensSkip(tt, name) {
				skipTag, skipDepth = name, 1
			}
			continue
		}
		if name == "section" {
			switch {
			case start && sec.open:
				sec.depth++
			case secretStart:
				openSecret(raw, &before)
				continue
			case sec.open && !sec.terminal:
				// The end of a section inside the secret, or of the secret:
				// only if this is an end tag for the browser too.
				if before.doubt() || !plainEndTag(raw) {
					sec.terminal = true
				} else if sec.depth--; sec.depth == 0 {
					closeSecret()
					continue
				}
			}
			cur.brk()
			continue
		}
		if sec.open && !simpleTag[name] {
			sec.terminal = true
		}
		cur.tag(c, name, tok.Attr, start)
	}
	if sec.open {
		closeSecret()
	}
	return pub.done(c)
}

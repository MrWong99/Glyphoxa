package htmlmd

import (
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
// Secrecy outranks fidelity here. The tokenizer sees tags, not a tree, so it
// cannot know for certain which </section> a browser would pair with a secret's
// start tag. Wherever that is in doubt the secret is not closed, and the rest
// of the page goes with it into Result.Secrets rather than into the Markdown.

// mdOut is one output document of the Markdown path: the public text, or one
// secret block.
type mdOut struct {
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

func newMdOut() *mdOut { return &mdOut{level: 2} }

func (o *mdOut) write(s string) {
	if s == "" {
		return
	}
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
	if o.deferred != "" {
		// Leading whitespace goes in front of the waiting markers.
		o.buf = append(o.buf, o.pending...)
		o.buf = append(o.buf, s[:i]...)
		o.pending = ""
		s = s[i:]
	}
	o.write(s)
}

func (o *mdOut) trimRight(cut string) {
	o.buf = []byte(strings.TrimRight(string(o.buf), cut))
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
	o.deferred += m
	if o.open == nil {
		o.open = map[string]int{}
	}
	o.open[m]++
}

func (o *mdOut) closeMarker(m string) {
	if o.inPre || o.open[m] == 0 {
		return
	}
	o.open[m]--
	if strings.HasSuffix(o.deferred, m) {
		o.deferred = o.deferred[:len(o.deferred)-len(m)]
		return
	}
	// The closer goes against the text too; the space it skips follows it.
	end := len(o.buf)
	for end > 0 && (o.buf[end-1] == ' ' || o.buf[end-1] == '\t') {
		end--
	}
	tail := string(o.buf[end:])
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
	s := strings.TrimLeft(strings.TrimRightFunc(string(o.buf), unicode.IsSpace), "\n")
	return defuseScript(s)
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
	// cells counts the open table, cell and caption elements. A parser
	// ignores a </section> while one of them is open inside the section, so
	// the scan does too.
	cells map[string]int
	// terminal: the block's end can no longer be told; it runs to the end of
	// the page.
	terminal bool
}

// sectionScope lists the elements across which an HTML parser will not close
// a <section>.
var sectionScope = map[string]bool{"table": true, "td": true, "th": true, "caption": true}

func (s *secretScan) blocked() bool {
	for _, n := range s.cells {
		if n > 0 {
			return true
		}
	}
	return false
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

// rawSecretStart reports whether text that is not parsed as markup (the
// content of a skipped or raw-text element) spells the start tag of a secret
// section. It is deliberately crude and errs towards yes: another parser may
// read that text as markup.
func rawSecretStart(text []byte) bool {
	s := strings.ToLower(string(text))
	for {
		i := strings.Index(s, "<section")
		if i < 0 {
			return false
		}
		s = s[i+len("<section"):]
		tag := s
		if j := strings.IndexByte(s, '<'); j >= 0 {
			tag = s[:j]
		}
		if strings.Contains(tag, "secret") {
			return true
		}
	}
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
	pub := newMdOut()
	cur := pub
	var sec secretScan
	skipTag, skipDepth := "", 0

	openSecret := func() {
		pub.brk()
		cur = newMdOut()
		sec = secretScan{open: true, depth: 1}
		c.inSecret = true
	}
	closeSecret := func() {
		if s := cur.done(c); s != "" {
			c.secrets = append(c.secrets, s)
		}
		cur, sec = pub, secretScan{}
		c.inSecret = false
	}
	// lose gives up on telling where the secret ends.
	lose := func() {
		if !sec.open {
			openSecret()
		}
		sec.terminal = true
	}

	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt == html.TextToken {
			if skipTag != "" {
				if rawSecretStart(z.Raw()) {
					lose()
				}
				continue
			}
			text := decodeEntities(string(z.Raw()))
			if !cur.inPre {
				text = c.enrich(text)
			}
			cur.text(text)
			continue
		}
		if tt != html.StartTagToken && tt != html.EndTagToken && tt != html.SelfClosingTagToken {
			continue // comments, doctypes
		}
		raw := string(z.Raw())
		tok := z.Token()
		name := tok.Data
		start := tt != html.EndTagToken
		secretStart := start && secretClass(name, attrOf(tok.Attr, "class"))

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
			cur.autolink(raw, start)
			continue
		}
		if dropped[name] {
			// Inside a secret, an element whose content is skipped makes the
			// tag count unreliable: a parser can ignore the end tag the skip
			// waits for, or close the element early. Script and style content
			// is opaque to every parser alike.
			if sec.open && start && name != "embed" && name != "script" && name != "style" {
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
				openSecret()
				continue
			case !start && sec.open && !sec.terminal && !sec.blocked():
				if sec.depth--; sec.depth == 0 {
					closeSecret()
					continue
				}
			}
			cur.brk()
			continue
		}
		if sec.open && sectionScope[name] {
			if sec.cells == nil {
				sec.cells = map[string]int{}
			}
			if start {
				sec.cells[name]++
			} else if sec.cells[name] > 0 {
				sec.cells[name]--
			}
		}
		cur.tag(c, name, tok.Attr, start)
	}
	if sec.open {
		closeSecret()
	}
	return pub.done(c)
}

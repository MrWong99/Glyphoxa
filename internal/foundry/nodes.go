package foundry

import (
	"html"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
	"github.com/MrWong99/Glyphoxa/internal/foundry/htmlmd"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
)

// text is one converted rich text, cleaned for storage.
type text struct {
	markdown string
	secrets  []string
	// links are all the document links in the text; public are those in
	// markdown, the part players read.
	links  []htmlmd.Link
	public []htmlmd.Link
	// cut: the source was too long to convert whole; see boundSource.
	cut bool
}

func (t text) empty() bool { return t.markdown == "" && len(t.secrets) == 0 }

// blank reports a text that came to nothing anybody could read: no visible
// character for players or for the GM, no link, and nothing cut off that
// might have been either.
func (t text) blank() bool {
	if t.cut || len(t.links) > 0 || !invisible(t.markdown) {
		return false
	}
	for _, s := range t.secrets {
		if !invisible(s) {
			return false
		}
	}
	return true
}

// invisible reports a string with nothing in it that shows: whitespace (the
// no-break space too), control characters and format characters — the
// zero-width space, the byte order mark, the soft hyphen.
func invisible(s string) bool {
	for _, r := range s {
		if !unicode.IsSpace(r) && !unicode.IsControl(r) && !unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

// whole is the text with nothing held back: what a GM-only field contributes
// to the GM notes.
func (t text) whole() []string {
	if t.markdown == "" {
		return t.secrets
	}
	return append([]string{t.markdown}, t.secrets...)
}

func cleanResult(r htmlmd.Result) text {
	t := text{markdown: strings.TrimSpace(clean(r.Markdown)), links: r.Links, public: r.PublicLinks}
	for _, s := range r.Secrets {
		if s = strings.TrimSpace(clean(s)); s != "" {
			t.secrets = append(t.secrets, s)
		}
	}
	return t
}

// richKey identifies a source text and how it is written.
type richKey struct {
	src      string
	markdown bool
}

const (
	// maxBodyBytes and maxNoteBytes are what an entry's body and its GM notes
	// can come to in bytes; text past them is cut whatever it says.
	maxBodyBytes = maxBodyRunes * utf8.UTFMax
	maxNoteBytes = kgvocab.MaxAspectsPerNode * kgvocab.MaxAspectValueRunes * utf8.UTFMax
	// maxTextOutput is what one conversion may write: a body's worth of
	// player-visible text and a body's worth of secrets. A thirty-byte link
	// shows a name of up to 800 bytes, so the source limit alone would let
	// one text come out at thirteen megabytes.
	maxTextOutput = 2 * max(maxBodyBytes, maxNoteBytes)
)

// run converts one source text, asking resolve for the name an unlabelled
// link shows. Every conversion goes through here and is charged to the work
// budget for the work it really was (see maxWork): what the HTML converter
// reports, which has a fixed part for the call itself, plus a sixteenth of
// the source's own length for the pass that shortens an oversized one. The
// charge is known only afterwards, so the conversion that spends the last of
// the budget still runs; none is started once it is spent, or once the
// conversion was stopped.
func (c *converter) run(key richKey, resolve func(htmlmd.Link) string) text {
	if c.stopped() {
		return text{}
	}
	c.stats.conversions++
	opts := htmlmd.Options{Resolve: resolve, MaxOutput: maxTextOutput}
	src, cut := boundSource(key.src)
	var r htmlmd.Result
	if key.markdown {
		r = htmlmd.FromMarkdown(src, opts)
	} else {
		r = htmlmd.FromHTML(src, opts)
	}
	c.charge(int64(r.Work) + int64(len(key.src)>>4))
	t := cleanResult(r)
	t.cut = cut || r.Truncated
	c.sourceCut = c.sourceCut || t.cut
	c.pace.tick() // the parse tree is garbage now
	return t
}

// charge counts work against the work budget; once the budget is spent the
// conversion is refused, and stopped says so to every loop.
func (c *converter) charge(work int64) {
	c.work += work
	if c.work > c.lim.work {
		c.fail(tooMuchText())
	}
}

const (
	// maxSourceBytes is how much of one rich text is converted. Converting
	// HTML costs memory in proportion to its markup, not its size, and one
	// page may be sixteen megabytes long. An entry keeps 100 000 characters of
	// body and as many of GM notes at most, so a source past half a megabyte
	// is text that would be cut anyway.
	maxSourceBytes = 512 << 10
	// blobRun is the length from which an unbroken run of base64 characters
	// is taken for embedded data, not text: a picture pasted into the editor
	// is megabytes of it in one attribute.
	blobRun  = 512
	blobKept = 8
)

// boundSource makes a rich text short enough to convert, and reports whether
// it had to cut text off.
//
// A source over the limit first loses its embedded data: each long base64 run
// shrinks to its first characters and an ellipsis. That is not a cut — the
// converter drops pictures anyway — and without it a page with one pasted
// picture at the top would lose all its text. What is still too long is cut at
// the limit.
//
// Neither step turns GM-only text public. Runs are shortened by
// [htmlmd.ShortenBlobs], which reads the tags and touches only the text
// between them and the quoted values of the attributes that hold addresses or
// data: no tag name, no attribute name and no class is ever part of a run, so
// every tag means after it what it meant before. (A plain scan for base64
// characters did not hold that: `/` and `=` are tag syntax too, and a run of
// junk between a tag's name and its class took the class with it.) And
// whatever follows a cut is gone, while a secret block the cut leaves open is
// secret to its end for the converter.
func boundSource(src string) (string, bool) {
	if len(src) <= maxSourceBytes {
		return src, false
	}
	src = htmlmd.ShortenBlobs(src, blobRun, blobKept)
	if len(src) <= maxSourceBytes {
		return src, false
	}
	src = strings.ToValidUTF8(cutBytes(src, maxSourceBytes), "")
	// Not in the middle of a tag: half a tag is no tag, but its attribute
	// text is not prose either.
	if open := strings.LastIndexByte(src, '<'); open >= 0 && open > strings.LastIndexByte(src, '>') {
		src = src[:open]
	}
	return src, true
}

// cutBytes returns at most n bytes of s, ending on a rune boundary.
func cutBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// The three resolvers: which name an unlabelled link shows depends on who
// reads the text it stands in.
//
// GM-only text — the body of a GM-private entry, a hidden page, a GM-only
// field, a secret block wherever it stands — shows every name (nameOf).
// Text players read shows a name only for a target in shown, and a neutral
// placeholder otherwise (shownName). shown is not known while the survey
// runs, so there such a text shows every name and its draft remembers which
// (naming); see draft.

// nameOf is the name an unlabelled link shows to the GM: its target's,
// whatever that document's visibility and whether or not it is imported.
func (c *converter) nameOf(l htmlmd.Link) string {
	if key := linkKey(l); key != "" {
		return c.names[key]
	}
	return ""
}

// shownName is the name an unlabelled link shows in text players read.
func (c *converter) shownName(l htmlmd.Link) string {
	if key := linkKey(l); key != "" && c.shown[key] {
		return c.names[key]
	}
	return ""
}

// naming is the survey's resolver for the player-visible text of d.
func (c *converter) naming(d *draft) func(htmlmd.Link) string {
	return func(l htmlmd.Link) string {
		name := c.nameOf(l)
		if name != "" {
			d.ask(linkKey(l))
		}
		return name
	}
}

// resolver picks the resolver for a text of d: gmOnly says the text is
// GM-only, final that shown is known (the second conversion of a body).
func (c *converter) resolver(d *draft, gmOnly, final bool) func(htmlmd.Link) string {
	switch {
	case gmOnly:
		return c.nameOf
	case final:
		return c.shownName
	default:
		return c.naming(d)
	}
}

// plainMarkdown renders a plain string (a page name) as Markdown text that
// the renderer shows verbatim, on one line, and reports the work it was.
func plainMarkdown(s string) (string, int) {
	s = cleanLine(s, maxNameRunes)
	if s == "" {
		return "", 0
	}
	r := htmlmd.FromHTML(html.EscapeString(s), htmlmd.Options{})
	return strings.Join(strings.Fields(clean(r.Markdown)), " "), r.Work
}

// heading is plainMarkdown for a page name, charged like any conversion.
func (c *converter) heading(name string) string {
	if c.stopped() {
		return ""
	}
	md, work := plainMarkdown(name)
	c.charge(int64(work))
	return md
}

// survey is the first pass over the journals and actors: it converts their
// texts, each once, into drafts. A draft says whether its document has text
// of its own, and so will be imported, and whether it is GM-private; and it
// is the entry's text already, unless its body has to be converted again (see
// draft). The drafts' text counts against the import's text budget here, so a
// world with too much of it is refused before the rest is converted.
func (c *converter) survey() {
	for i := range c.w.Journals {
		j := &c.w.Journals[i]
		if _, dup := c.journals[j.ID]; dup {
			continue
		}
		if c.stopped() {
			return
		}
		d := c.newDraft(c.journalPrivate(j))
		for k := range j.Pages {
			// If two pages share an id, either being hidden hides the Note.
			p := &j.Pages[k]
			ref := pageRef{j.ID, p.ID}
			c.hiddenPages[ref] = c.hiddenPages[ref] || c.pageHidden(p, d.private)
		}
		c.sourceCut = false
		jt := c.journalText(j, d, false)
		d.hasText = jt.body != "" || len(jt.notes) > 0
		d.body, d.cutBody = cutParagraphs(jt.body, maxBodyRunes)
		var cutNotes bool
		d.notes, cutNotes = gmNotes(jt.notes, kgvocab.MaxAspectsPerNode)
		d.cutBody = d.cutBody || jt.cutBody
		d.cut = cutNotes || jt.cutNotes || c.sourceCut
		d.skipped = jt.skipped
		c.journals[j.ID] = d
		c.drafts(d)
	}
	for i := range c.w.Actors {
		a := &c.w.Actors[i]
		if _, dup := c.actors[a.ID]; dup {
			continue
		}
		if c.stopped() {
			return
		}
		typ := typeOfActor(a.Type)
		if typ == "" {
			c.actors[a.ID] = &draft{}
			continue
		}
		d := c.newDraft(c.actorPrivate(a, typ))
		c.sourceCut = false
		body, notes := c.biography(a.System, d)
		d.hasText = body != "" || len(notes) > 0
		if d.hasText {
			d.notes = smallAspects(a.System)
		}
		d.body, d.cutBody = cutParagraphs(body, maxBodyRunes)
		gm, cutNotes := gmNotes(notes, kgvocab.MaxAspectsPerNode-len(d.notes))
		d.notes = append(d.notes, gm...)
		d.cut = cutNotes || c.sourceCut
		c.actors[a.ID] = d
		c.drafts(d)
	}
}

// newDraft starts the draft of the next document.
func (c *converter) newDraft(private bool) *draft {
	c.draftSeq++
	return &draft{private: private, seq: c.draftSeq}
}

// drafts counts a finished draft's text against the text budget.
func (c *converter) drafts(d *draft) {
	c.drafted += int64(len(d.body))
	for _, a := range d.notes {
		c.drafted += int64(len(a.Key) + len(a.Value))
	}
	if c.drafted > c.lim.textBytes {
		c.fail(tooMuchText())
	}
	c.pace.tick()
}

// The three rules by which Foundry's ownership becomes the GM-private flag.
// They are functions of the document alone, so the survey, the entries and the
// Maps cannot disagree about them.

func (c *converter) journalPrivate(j *fvtt.Journal) bool {
	return c.private(j.Ownership, fvtt.OwnershipObserver)
}

// actorPrivate: an actor is the players' to know about once Foundry lets all
// of them see more than its token. A player character is that, too, when two
// users hold its sheet (at observer or above): the GM who made it and the
// player it was made for. One user alone is its maker — a villain built on a
// character sheet, or any NPC in a system that has only the one actor type —
// and the default level decides, as for every other actor. A user's level
// above the default counts for nothing else: a GM's own entry cannot be told
// from a player's. A user's level below what makes the actor the players'
// does count, for every actor: it makes the actor GM-private (see private).
// A player character two users hold is the one exception, and only when the
// default already hides it: a user held below a default that shows it keeps
// it private however many users hold it.
//
// An export that carries no ownership at all (Foundry's own "Export Data"
// strips it) says nothing about who holds the sheet, so nobody is known to:
// the actor is GM-private, a player character like any other, and like a
// journal in that state. It was public once, "as it always was", and that
// made the villain on a character sheet public whenever actors arrived as
// single exports. The GM is told how many documents came in that way (the
// notice "foundry_ownership_missing") and can import them open instead.
func (c *converter) actorPrivate(a *fvtt.Actor, typ string) bool {
	if !c.private(a.Ownership, fvtt.OwnershipLimited) {
		return false
	}
	if typ != kgvocab.NodeTypeCharacter || !a.Ownership.Known {
		return true
	}
	// A default that shows the sheet to every player, with one user held
	// explicitly below it, is Foundry hiding the character from that one
	// player. Two holders do not outweigh that: Glyphoxa has no flag for
	// "everybody but one", so the character is the GM's.
	if a.Ownership.Default >= fvtt.OwnershipLimited { // private above: so some user is below it
		return true
	}
	holders := 0
	for _, level := range a.Ownership.Users {
		if level >= fvtt.OwnershipObserver {
			holders++
		}
	}
	return holders < 2
}

func (c *converter) scenePrivate(s *fvtt.Scene) bool {
	return c.private(s.Ownership, fvtt.OwnershipObserver)
}

// pageHidden reports a page players may not read inside a journal they may:
// it is kept from the body exactly like a secret block.
func (c *converter) pageHidden(p *fvtt.Page, journalPrivate bool) bool {
	if c.open || journalPrivate || !p.Ownership.Known {
		return false
	}
	// A user the page lists below observer is a player it is hidden from,
	// whatever its default: see private.
	return (p.Ownership.Default != fvtt.OwnershipInherit && p.Ownership.Default < fvtt.OwnershipObserver) ||
		userBelow(p.Ownership, fvtt.OwnershipObserver)
}

// pageSource picks the text of a page that is converted.
//
// A Markdown page stores its Markdown and, beside it, the HTML Foundry's
// Markdown converter made of it, and that HTML is what Foundry shows: what
// players saw of the page, and where each of its secret blocks ends, is
// decided there, by a converter this package does not run. So a page that
// carries HTML is converted from the HTML alone, whatever its format: that
// reading is exact (it is the one checked against a browser's parser), and a
// page whose two texts say different things comes in as players saw it.
//
// Reading the Markdown and holding it against the HTML was tried and is gone:
// to tell that the Markdown reading shows nothing the HTML hides, the two had
// to be compared as words, and a secret made of words that are public
// elsewhere on the page ("The killer is the baron." beside "The baron hired a
// killer") passed. Only a Markdown page without any HTML is read as Markdown,
// by this package's own rules for where a secret block ends — or one whose
// HTML holds no text at all, which pageText finds out.
//
// "Without any HTML" is HTML that is not there, is empty, or is nothing but
// the white space of a source file (see noMarkup). Anything else that shows
// nothing — a no-break space, a zero-width one — is HTML that was stored, and
// goes to pageText as that.
func pageSource(p *fvtt.Page) (key richKey, ok bool) {
	hasMarkdown := strings.TrimSpace(p.Markdown) != ""
	switch {
	case strings.TrimSpace(p.HTML) != "", hasMarkdown && !noMarkup(p.HTML):
		return richKey{src: p.HTML}, true
	case hasMarkdown:
		return richKey{src: p.Markdown, markdown: true}, true
	default:
		return richKey{}, false
	}
}

// noMarkup reports stored HTML that is none: empty, or only the white space
// HTML itself calls white space (space, tab, line feed, form feed, carriage
// return). A page in that state never had its Markdown rendered.
func noMarkup(src string) bool {
	return strings.Trim(src, " \t\n\f\r") == ""
}

// pageText converts a page's text: the source pageSource picked, or the
// Markdown after all when the page's HTML turns out to hold no text. gmOnly
// and final are what the resolver is picked by (see resolver). unshown
// reports that the text is the Markdown of a page Foundry showed blank, read
// for the GM alone: the caller treats it like a hidden page's.
//
// HTML that is not blank can still show nothing: a no-break space, an empty
// paragraph, a comment, a zero-width space. Read from that alone, the page's
// Markdown was dropped whole and without a word, the GM's notes with it. Such
// a page is read from its Markdown instead, at the cost of the one conversion
// that found the HTML empty.
//
// Secrecy outranks that, twice over.
//
// First, the Markdown is read only when the HTML has no text in it at all,
// hidden or shown, and two tests have to agree that it has none. The
// converter's reading must be blank: nothing visible in the body or in a
// secret, no link, nothing cut. That alone would not do, because the
// converter drops text it has no place for — what a script, a template or a
// select holds, an input's value — and a secret block of nothing else comes
// out as empty as no block. So the source itself must be bare as well (see
// bareMarkup), which is the stricter test of the two: nothing it passes has
// been seen to convert to text. HTML that fails either is what Foundry
// showed, as before, and its Markdown stays unread.
//
// Second, who the Markdown is then read for. Foundry shows a page's stored
// HTML, so of a page whose HTML is there and shows nothing the players saw a
// blank page, and its Markdown — a draft the editor never rendered, or text
// somebody emptied the page of — is nothing any of them read. With Foundry's
// visibility kept all of it is GM-only text, as a hidden page's is: the whole
// reading, not just its secret blocks. (It was the body once, and that
// published text Foundry's own view showed nobody.) With the open option the
// rule of that option holds: the secret blocks stay with the GM and the rest
// is known, like every other text. A page with no stored HTML at all (see
// noMarkup) never comes here; its Markdown is the page.
//
// Which pages were read from their Markdown is remembered: a body that is
// converted a second time (see draft) goes straight to it, or, when the
// Markdown is the GM's alone, has nothing to convert.
func (c *converter) pageText(p *fvtt.Page, key richKey, d *draft, gmOnly, final bool) (t text, unshown bool) {
	resolve := c.resolver(d, gmOnly, final)
	switch {
	case key.markdown || strings.TrimSpace(p.Markdown) == "" || !bareMarkup(p.HTML):
		return c.run(key, resolve), false
	case !c.unrendered[p]:
		if t := c.run(key, resolve); !t.blank() {
			return t, false
		}
		c.unrendered[p] = true
	}
	markdown := richKey{src: p.Markdown, markdown: true}
	switch {
	case c.open || gmOnly:
		// Open, or GM-only text already: the entry is private as a whole.
		return c.run(markdown, resolve), false
	case final:
		return text{}, true // only the body is wanted, and none of this is in it
	default:
		return c.run(markdown, c.nameOf), true
	}
}

// bareTags are the elements bareMarkup lets pass: the ones an editor leaves
// behind around nothing. None of them changes how what follows is read.
var bareTags = map[string]bool{
	"p": true, "br": true, "div": true, "span": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"b": true, "i": true, "u": true, "s": true, "em": true, "strong": true,
	"ul": true, "ol": true, "li": true, "blockquote": true, "section": true, "article": true,
}

// bareMarkup reports HTML that cannot hold text, by a reading far cruder and
// far stricter than a parser's: everything in it is a comment, one of the
// bareTags without a single attribute, or characters that do not show. It is
// no judge of what HTML means, only of whether there is anything in it that
// could mean something, and where it is unsure it says no.
//
// It takes `<` to the first `>` for a tag. A parser never ends a tag or a
// comment before that, and a parser begins one wherever this does (a letter,
// a slash or `!--` follows, and no element that would change that is let
// through), so whatever a parser — any parser — reads as text lies in what
// this reads as text, and there is nothing visible there. No attribute is let
// through because an attribute can hold text (a title, a value). A source
// longer than one conversion reads is not looked at: its reading is cut, and
// a cut reading is not blank.
func bareMarkup(src string) bool {
	if len(src) > maxSourceBytes {
		return false
	}
	for src != "" {
		i := strings.IndexByte(src, '<')
		if i < 0 {
			i = len(src)
		}
		if chars := src[:i]; !invisible(chars) && (strings.IndexByte(chars, '&') < 0 || !invisible(html.UnescapeString(chars))) {
			return false
		}
		if i == len(src) {
			return true
		}
		end := strings.IndexByte(src[i:], '>')
		if end < 0 || !bareTag(src[i+1:i+end]) {
			return false
		}
		src = src[i+end+1:]
	}
	return true
}

// bareTag reports whether tag, the inside of `<…>`, is a comment or the start
// or end tag of one of the bareTags with no attribute.
func bareTag(tag string) bool {
	if strings.HasPrefix(tag, "!--") {
		// A comment, cut short at its first `>` wherever it really ends:
		// the rest of it is then held to the rules for text and tags.
		return true
	}
	name := strings.TrimPrefix(tag, "/")
	name = strings.TrimSuffix(strings.TrimRight(name, " \t\n\f\r"), "/")
	name = strings.TrimRight(name, " \t\n\f\r")
	return len(name) <= len("blockquote") && bareTags[strings.ToLower(name)]
}

// mediaPage reports a page type that never carries text of its own.
func mediaPage(pageType string) bool {
	switch strings.ToLower(pageType) {
	case "image", "pdf", "video":
		return true
	default:
		return false
	}
}

// section is one page's contribution to an entry: the page's name and its
// text.
type section struct {
	name     string
	markdown string
}

// joinSections joins pages into one text, each under its name as a heading
// when headings is set. The headings are made here and not per page: most
// journals are one page and show none.
func (c *converter) joinSections(secs []section, headings bool) string {
	if len(secs) == 1 && !headings {
		return secs[0].markdown
	}
	var b strings.Builder
	for i, s := range secs {
		if i > 0 {
			b.WriteString(paragraphStop)
		}
		if headings {
			if heading := c.heading(s.name); heading != "" {
				b.WriteString("## ")
				b.WriteString(heading)
				b.WriteString(paragraphStop)
			}
		}
		b.WriteString(s.markdown)
	}
	return b.String()
}

// journalText is what a journal's pages come to.
type journalText struct {
	body string
	// notes are the GM-only texts: secret blocks and hidden pages, in the
	// order of the pages they came from.
	notes []string
	// skipped counts the pages that carry no text: pictures, PDFs.
	skipped int
	// cutBody and cutNotes: text was left out because the entry could not
	// have kept it.
	cutBody, cutNotes bool
}

// journalText converts a journal's pages. final is false for the survey,
// which converts every page; true when only the body is wanted again, with
// the names players may see (see draft) — then the hidden pages, the secrets
// and the links, none of which depend on that, are left alone. The links that
// may become Edges go to the draft as they are found (see keep).
//
// It holds on to no more text than the entry can keep: a body's worth of
// player-visible text and as much of GM notes. Further pages are still
// converted, for their links, but their text is dropped at once, so a journal
// of a thousand long pages costs the memory of one.
func (c *converter) journalText(j *fvtt.Journal, d *draft, final bool) journalText {
	type piece struct {
		sec     section
		hasText bool
		secrets []string
		hidden  bool
	}
	var (
		pieces               []piece
		out                  journalText
		nonEmpty, public     int
		bodyBytes, noteBytes int
	)
	for k := range j.Pages {
		if c.stopped() {
			break
		}
		p := &j.Pages[k]
		key, hasText := pageSource(p)
		if mediaPage(p.Type) || !hasText {
			// An empty text page is nothing the GM would miss; a picture,
			// a PDF or a system page with no text is.
			if mediaPage(p.Type) || !strings.EqualFold(p.Type, "text") {
				out.skipped++
			}
			continue
		}
		hidden := c.pageHidden(p, d.private)
		gmOnly := d.private || hidden
		if final && gmOnly {
			continue
		}
		t, unshown := c.pageText(p, key, d, gmOnly, final)
		// The Markdown of a page Foundry showed blank goes where a hidden
		// page's text goes: to the GM notes, links and all.
		hidden = hidden || unshown
		switch {
		case final:
		case d.private:
			c.keep(d, t.links)
		case !hidden:
			c.keep(d, t.public)
		}
		if t.empty() {
			continue
		}
		nonEmpty++
		pc := piece{hidden: hidden}
		if t.markdown != "" {
			room, most, cut := &bodyBytes, maxBodyBytes, &out.cutBody
			if hidden {
				room, most, cut = &noteBytes, maxNoteBytes, &out.cutNotes
			} else {
				public++
			}
			if *room <= most {
				pc.sec, pc.hasText = section{name: p.Name, markdown: t.markdown}, true
				// The name counts too: it may become a heading, which is
				// text of the entry and a conversion of its own, and a
				// journal of twenty thousand one-letter pages would get
				// twenty thousand of them.
				*room += len(t.markdown) + min(len(p.Name), maxNameRunes*utf8.UTFMax)
			} else {
				*cut = true
			}
		}
		for _, secret := range t.secrets {
			if final {
				break
			}
			if noteBytes > maxNoteBytes {
				out.cutNotes = true
				break
			}
			pc.secrets = append(pc.secrets, secret)
			noteBytes += len(secret)
		}
		if pc.hasText || len(pc.secrets) > 0 {
			pieces = append(pieces, pc)
		}
	}
	// Headings tell pages apart: the body gets them when it holds more
	// than one page, a hidden page when the journal has more than that
	// one. GM notes keep the order of the pages they came from.
	var body []section
	for _, pc := range pieces {
		switch {
		case !pc.hasText:
		case pc.hidden:
			out.notes = append(out.notes, c.joinSections([]section{pc.sec}, nonEmpty > 1))
		default:
			body = append(body, pc.sec)
		}
		out.notes = append(out.notes, pc.secrets...)
	}
	out.body = c.joinSections(body, public > 1)
	return out
}

func (c *converter) convertJournals() {
	seen := map[string]struct{}{}
	for i := range c.w.Journals {
		j := &c.w.Journals[i]
		if _, dup := seen[j.ID]; dup {
			continue
		}
		seen[j.ID] = struct{}{}
		d := c.journals[j.ID]
		if c.stopped() || d == nil {
			return
		}
		if !d.hasText && !c.needed[j.ID] {
			c.n.journalsEmpty++
			continue
		}
		c.n.pagesSkipped += d.skipped
		body, cutBody := d.body, d.cutBody
		if c.redo(d) {
			// The draft's body shows a name players may not see; it goes no
			// further than this.
			jt := c.journalText(j, d, true)
			body, cutBody = cutParagraphs(jt.body, maxBodyRunes)
			cutBody = cutBody || jt.cutBody
		}

		folder := c.folder(j.Folder)
		if c.stopped() {
			return // the folders were the last of the work budget
		}
		typ := folder.typ
		if typ == kgvocab.NodeTypeNote && c.anchors[j.ID] {
			typ = kgvocab.NodeTypeLocation
		}
		if cutBody || d.cut {
			c.n.textTruncated++
		}
		if j.CompendiumSource != "" {
			c.n.moduleContent++
		}
		extSrc, extID := externalRef(j.ID)
		n := &doc{
			node: bundle.Node{
				ID:             c.ref("j:", j.ID),
				Type:           typ,
				Name:           cleanName(j.Name),
				Body:           body,
				GMPrivate:      d.private,
				Aspects:        d.notes,
				Tags:           folder.tagList(),
				ExternalSource: extSrc,
				ExternalID:     extID,
			},
			links: d.links,
		}
		c.add(n)
		c.unowned(j.Ownership)
		c.journalRef[j.ID] = n.node.ID
		if name := foldName(j.Name); name != "" {
			if _, taken := c.journalByName[name]; !taken {
				c.journalByName[name] = n.node.ID
			}
		}
	}
}

func (c *converter) convertActors() {
	seen := map[string]struct{}{}
	for i := range c.w.Actors {
		a := &c.w.Actors[i]
		if _, dup := seen[a.ID]; dup {
			continue
		}
		seen[a.ID] = struct{}{}
		d := c.actors[a.ID]
		if c.stopped() || d == nil {
			return
		}
		typ := typeOfActor(a.Type)
		if typ == "" {
			c.n.actorsSkipped++
			continue
		}
		if !d.hasText {
			// A world's bestiary is hundreds of stat blocks with no prose;
			// importing each as an empty entry would bury the real ones.
			c.n.actorsNoBio++
			continue
		}
		body, cutBody := d.body, d.cutBody
		if c.redo(d) {
			// As for a journal: the draft's body stays here.
			body, cutBody = cutParagraphs(c.run(richKey{src: d.bodySrc}, c.shownName).markdown, maxBodyRunes)
		}
		if cutBody || d.cut {
			c.n.textTruncated++
		}
		if a.CompendiumSource != "" {
			c.n.moduleContent++
		}
		name := a.Name
		if cleanLine(name, maxNameRunes) == "" {
			name = a.TokenName
		}
		folder := c.folder(a.Folder)
		if c.stopped() {
			return
		}
		extSrc, extID := externalRef(a.ID)
		n := &doc{
			node: bundle.Node{
				ID:             c.ref("a:", a.ID),
				Type:           typ,
				Name:           cleanName(name),
				Body:           body,
				GMPrivate:      d.private,
				Aspects:        d.notes,
				Tags:           folder.tagList(),
				ExternalSource: extSrc,
				ExternalID:     extID,
			},
			links: d.links,
		}
		c.add(n)
		c.unowned(a.Ownership)
		c.actorRef[a.ID] = n.node.ID
		if folded := foldName(a.Name); folded != "" {
			if _, taken := c.actorByName[folded]; !taken {
				c.actorByName[folded] = n.node.ID
			}
		}
	}
}

// object reads a nested object out of generically decoded system data; a
// missing key or a value of another type is an empty object.
func object(m map[string]any, key string) map[string]any {
	o, _ := m[key].(map[string]any)
	return o
}

// biography finds an actor's prose in its system data, for the actor's draft.
// Systems disagree on where it lives, so the known places are probed in a
// fixed order and the first with text wins. body is what players may read;
// notes are GM-only. The draft is given the links that may become Edges (see
// doc; those of a GM-only field count only for a GM-private actor) and the
// source of the body, in case that has to be converted again.
func (c *converter) biography(system map[string]any, d *draft) (body string, notes []string) {
	// read converts a field; gmOnly says its text goes to the GM notes.
	read := func(v any, gmOnly bool) (text, string, bool) {
		s, _ := v.(string)
		if strings.TrimSpace(s) == "" {
			return text{}, "", false // skips the parser
		}
		t := c.run(richKey{src: s}, c.resolver(d, d.private || gmOnly, false))
		return t, s, !t.empty()
	}
	found := false
	take := func(t text, src string) {
		body, found = t.markdown, true
		d.bodySrc = src
		notes = append(notes, t.secrets...)
		if d.private {
			c.keep(d, t.links)
		} else {
			c.keep(d, t.public)
		}
	}
	takeGMOnly := func(t text) {
		notes = append(notes, t.whole()...)
		if d.private {
			c.keep(d, t.links)
		}
	}
	details := object(system, "details")

	if bio, ok := details["biography"].(map[string]any); ok {
		if public, src, hasPublic := read(bio["public"], false); hasPublic {
			// dnd5e keeps a player-facing biography beside the full one; when
			// it wrote one, the full text is what it held back.
			take(public, src)
			if value, _, ok := read(bio["value"], true); ok {
				takeGMOnly(value)
			}
		} else if value, src, ok := read(bio["value"], false); ok {
			take(value, src)
		} else if t, src, ok := read(bio["backstory"], false); ok {
			take(t, src)
		}
	} else if t, src, ok := read(details["biography"], false); ok {
		take(t, src)
	}
	if !found {
		for _, v := range []any{
			details["publicNotes"],
			object(system, "biography")["value"], system["biography"],
			object(system, "description")["value"], system["description"],
			details["description"], object(details, "notes")["value"], system["notes"], system["bio"],
		} {
			if t, src, ok := read(v, false); ok {
				take(t, src)
				break
			}
		}
	}
	// pf2e's GM-only notes, wherever the public text came from.
	if t, _, ok := read(details["privateNotes"], true); ok {
		takeGMOnly(t)
	}
	return body, notes
}

// smallAspects lifts the short facts most systems keep beside the biography.
func smallAspects(system map[string]any) []bundle.Aspect {
	details := object(system, "details")
	var out []bundle.Aspect
	for _, f := range []struct {
		key   string
		value any
	}{
		{"Alignment", details["alignment"]},
		{"Creature type", object(details, "type")["value"]},
		{"Summary", details["blurb"]},
	} {
		s, _ := f.value.(string)
		if v := cleanLine(s, kgvocab.MaxAspectValueRunes); v != "" {
			out = append(out, bundle.Aspect{Key: f.key, Value: v})
		}
	}
	return out
}

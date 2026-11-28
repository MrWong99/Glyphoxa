package foundry

import (
	"html"
	"slices"
	"strings"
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
// budget, by the bytes the HTML converter is given plus a sixteenth of the
// source's own length for the pass that shortens an oversized one. Once the
// budget is spent the conversion is refused and nothing more is converted.
func (c *converter) run(key richKey, resolve func(htmlmd.Link) string) text {
	if c.stopped() || !c.charge(min(len(key.src), maxSourceBytes)+len(key.src)>>4) {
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
	t := cleanResult(r)
	t.cut = cut || r.Truncated
	c.sourceCut = c.sourceCut || t.cut
	c.pace.tick() // the parse tree is garbage now
	return t
}

// charge counts n bytes of source text against the work budget and reports
// whether the budget still holds; when it does not, the conversion is refused.
func (c *converter) charge(n int) bool {
	c.work += int64(n)
	if c.work > c.lim.workBytes {
		c.fail(tooMuchText())
		return false
	}
	return true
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
// Neither step can turn GM-only text public. A shortened run keeps a remnant
// that is no word of markup, so the pieces around it cannot join into a tag or
// a class name that was not there; and whatever follows a cut is gone, while a
// secret block the cut leaves open is secret to its end for the converter.
func boundSource(src string) (string, bool) {
	if len(src) <= maxSourceBytes {
		return src, false
	}
	src = shortenBlobs(src)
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

func isBase64(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '+' || b == '/' || b == '='
}

// shortenBlobs replaces every run of blobRun or more base64 characters by its
// first blobKept and an ellipsis.
func shortenBlobs(s string) string {
	var b strings.Builder
	start := 0 // of what is not yet written
	for i := 0; i < len(s); {
		if !isBase64(s[i]) {
			i++
			continue
		}
		j := i + 1
		for j < len(s) && isBase64(s[j]) {
			j++
		}
		if j-i >= blobRun {
			b.WriteString(s[start : i+blobKept])
			b.WriteString("…")
			start = j
		}
		i = j
	}
	if start == 0 {
		return s
	}
	b.WriteString(s[start:])
	return b.String()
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
// the renderer shows verbatim, on one line.
func plainMarkdown(s string) string {
	s = cleanLine(s, maxNameRunes)
	if s == "" {
		return ""
	}
	md := htmlmd.FromHTML(html.EscapeString(s), htmlmd.Options{}).Markdown
	return strings.Join(strings.Fields(clean(md)), " ")
}

// heading is plainMarkdown for a page name, charged like any conversion.
func (c *converter) heading(name string) string {
	if !c.charge(len(name)) {
		return ""
	}
	return plainMarkdown(name)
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
		d := &draft{private: c.journalPrivate(j)}
		for k := range j.Pages {
			// If two pages share an id, either being hidden hides the Note.
			if p := &j.Pages[k]; c.pageHidden(p, d.private) {
				c.hiddenPages[pageRef{j.ID, p.ID}] = true
			}
		}
		c.sourceCut = false
		jt := c.journalText(j, d, false)
		d.hasText = jt.body != "" || len(jt.notes) > 0
		d.body, d.cutBody = cutParagraphs(jt.body, maxBodyRunes)
		var cutNotes bool
		d.notes, cutNotes = gmNotes(jt.notes, kgvocab.MaxAspectsPerNode)
		d.cutBody = d.cutBody || jt.cutBody
		d.cut = cutNotes || jt.cutNotes || c.sourceCut
		d.links, d.skipped = jt.links, jt.skipped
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
		d := &draft{private: c.actorPrivate(a, typ)}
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

// actorPrivate: a player character is the players' own; anything else is
// theirs to know about once Foundry lets them see more than its token.
func (c *converter) actorPrivate(a *fvtt.Actor, typ string) bool {
	return typ != kgvocab.NodeTypeCharacter && c.private(a.Ownership, fvtt.OwnershipLimited)
}

func (c *converter) scenePrivate(s *fvtt.Scene) bool {
	return c.private(s.Ownership, fvtt.OwnershipObserver)
}

// pageHidden reports a page players may not read inside a journal they may:
// it is kept from the body exactly like a secret block.
func (c *converter) pageHidden(p *fvtt.Page, journalPrivate bool) bool {
	return !c.open && !journalPrivate && p.Ownership.Known &&
		p.Ownership.Default != fvtt.OwnershipInherit && p.Ownership.Default < fvtt.OwnershipObserver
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
	// links are the ones that may become Edges; see doc.
	links []htmlmd.Link
	// skipped counts the pages that carry no text: pictures, PDFs.
	skipped int
	// cutBody and cutNotes: text was left out because the entry could not
	// have kept it.
	cutBody, cutNotes bool
}

// journalText converts a journal's pages. final is false for the survey,
// which converts every page; true when only the body is wanted again, with
// the names players may see (see draft) — then the hidden pages, the secrets
// and the links, none of which depend on that, are left alone.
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
		hasMarkdown := strings.TrimSpace(p.Markdown) != ""
		if mediaPage(p.Type) || (!hasMarkdown && strings.TrimSpace(p.HTML) == "") {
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
		key := richKey{src: p.HTML}
		if hasMarkdown {
			key = richKey{src: p.Markdown, markdown: true}
		}
		t := c.run(key, c.resolver(d, gmOnly, final))
		switch {
		case d.private:
			out.links = append(out.links, t.links...)
		case !hidden:
			out.links = append(out.links, t.public...)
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
				*room += len(t.markdown)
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
		n := &doc{
			node: bundle.Node{
				ID:        c.ref("j:", j.ID),
				Type:      typ,
				Name:      cleanName(j.Name),
				Body:      body,
				GMPrivate: d.private,
				Aspects:   d.notes,
				Tags:      slices.Clone(folder.tags),
			},
			links: d.links,
		}
		c.add(n)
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
		n := &doc{
			node: bundle.Node{
				ID:        c.ref("a:", a.ID),
				Type:      typ,
				Name:      cleanName(name),
				Body:      body,
				GMPrivate: d.private,
				Aspects:   d.notes,
				Tags:      slices.Clone(c.folder(a.Folder).tags),
			},
			links: d.links,
		}
		c.add(n)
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
			d.links = append(d.links, t.links...)
		} else {
			d.links = append(d.links, t.public...)
		}
	}
	takeGMOnly := func(t text) {
		notes = append(notes, t.whole()...)
		if d.private {
			d.links = append(d.links, t.links...)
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

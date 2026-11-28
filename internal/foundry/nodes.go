package foundry

import (
	"html"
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

// richKey identifies a source text: the same text converts the same way.
type richKey struct {
	src      string
	markdown bool
}

// run converts one source text, asking resolve for the name an unlabelled
// link shows.
func (c *converter) run(key richKey, resolve func(htmlmd.Link) string) text {
	c.stats.conversions++
	opts := htmlmd.Options{Resolve: resolve}
	src, cut := boundSource(key.src)
	var t text
	if key.markdown {
		t = cleanResult(htmlmd.FromMarkdown(src, opts))
	} else {
		t = cleanResult(htmlmd.FromHTML(src, opts))
	}
	t.cut = cut
	c.pace.tick() // the parse tree is garbage now
	return t
}

const (
	// maxSourceBytes is how much of one rich text is converted. Converting
	// HTML costs memory in proportion to its markup, not its size: a megabyte
	// of `a<br>` builds over a hundred megabytes of parse tree, and one page
	// may be sixteen megabytes long. An entry keeps 100 000 characters of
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

// nameOf is the name an unlabelled link shows to the GM: its target's,
// whatever that document's visibility and whether or not it is imported.
func (c *converter) nameOf(l htmlmd.Link) string {
	if key := linkKey(l); key != "" {
		return c.names[key]
	}
	return ""
}

// rich converts Foundry rich text (HTML, or a Markdown-format page) for a
// place in the bundle. private says the place is GM-only: the body of a
// GM-private entry, or GM notes. There an unlabelled link shows its target's
// name; in text players read it does so only for a target in shown, and falls
// back to a neutral placeholder otherwise. Secret blocks inside a
// player-visible text are GM notes, so they get the names regardless.
//
// During the survey no names are decided yet. A text that asks for none comes
// out the same either way and is kept for the second pass; whether a text is
// empty never depends on a name, which is all the survey needs to know.
func (c *converter) rich(src string, markdown, private bool) text {
	if strings.TrimSpace(src) == "" {
		return text{} // skips the parser
	}
	key := richKey{src: src, markdown: markdown}
	if t, ok := c.cache[key]; ok {
		if !c.surveying {
			// Used up; an identical text elsewhere is converted again.
			delete(c.cache, key)
		}
		c.sourceCut = c.sourceCut || t.cut
		return t
	}
	t := c.convertRich(key, private)
	c.sourceCut = c.sourceCut || t.cut
	return t
}

func (c *converter) convertRich(key richKey, private bool) text {
	if c.surveying {
		asked := false
		t := c.run(key, func(l htmlmd.Link) string {
			if c.nameOf(l) != "" {
				asked = true
			}
			return ""
		})
		if !asked {
			c.cache[key] = t
		}
		return t
	}
	if private {
		return c.run(key, c.nameOf)
	}
	withheld := false
	t := c.run(key, func(l htmlmd.Link) string {
		name := c.nameOf(l)
		if name != "" && !c.shown[linkKey(l)] {
			withheld = true
			return ""
		}
		return name
	})
	if withheld && len(t.secrets) > 0 {
		t.secrets = c.run(key, c.nameOf).secrets
	}
	return t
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

// survey is the first pass over the journals and actors: it finds out which
// have text of their own, and so will be imported, and which are GM-private.
func (c *converter) survey() {
	c.surveying = true
	defer func() { c.surveying = false }()
	for i := range c.w.Journals {
		j := &c.w.Journals[i]
		if _, dup := c.journals[j.ID]; dup {
			continue
		}
		if c.stopped() {
			return
		}
		private := c.journalPrivate(j)
		jt := c.journalText(j, private)
		c.journals[j.ID] = surveyed{hasText: jt.body != "" || len(jt.notes) > 0, private: private}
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
			c.actors[a.ID] = surveyed{}
			continue
		}
		private := c.actorPrivate(a, typ)
		body, notes, _ := c.biography(a.System, private)
		c.actors[a.ID] = surveyed{hasText: body != "" || len(notes) > 0, private: private}
	}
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

// section is one page's contribution to an entry.
type section struct {
	heading  string
	markdown string
}

func joinSections(secs []section, headings bool) string {
	parts := make([]string, 0, len(secs))
	for _, s := range secs {
		if headings && s.heading != "" {
			parts = append(parts, "## "+s.heading+paragraphStop+s.markdown)
		} else {
			parts = append(parts, s.markdown)
		}
	}
	return strings.Join(parts, paragraphStop)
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
}

func (c *converter) journalText(j *fvtt.Journal, private bool) journalText {
	type converted struct {
		sec     section
		secrets []string
		hidden  bool
	}
	var (
		pages []converted
		out   journalText
	)
	for k := range j.Pages {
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
		hidden := c.pageHidden(p, private)
		var t text
		if hasMarkdown {
			t = c.rich(p.Markdown, true, private || hidden)
		} else {
			t = c.rich(p.HTML, false, private || hidden)
		}
		switch {
		case private:
			out.links = append(out.links, t.links...)
		case !hidden:
			out.links = append(out.links, t.public...)
		}
		if t.empty() {
			continue
		}
		pages = append(pages, converted{
			sec:     section{heading: plainMarkdown(p.Name), markdown: t.markdown},
			secrets: t.secrets,
			hidden:  hidden,
		})
	}
	// Headings tell pages apart: the body gets them when it holds more
	// than one page, a hidden page when the journal has more than that
	// one. GM notes keep the order of the pages they came from.
	var public []section
	for _, pg := range pages {
		switch {
		case pg.sec.markdown == "":
		case pg.hidden:
			out.notes = append(out.notes, joinSections([]section{pg.sec}, len(pages) > 1))
		default:
			public = append(public, pg.sec)
		}
		out.notes = append(out.notes, pg.secrets...)
	}
	out.body = joinSections(public, len(public) > 1)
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
		if c.stopped() {
			return
		}
		if !c.journals[j.ID].hasText && !c.needed[j.ID] {
			c.n.journalsEmpty++
			continue
		}
		private := c.journalPrivate(j)
		c.sourceCut = false
		jt := c.journalText(j, private)
		c.n.pagesSkipped += jt.skipped

		chain := c.folderChain(j.Folder)
		typ := typeOfFolders(chain)
		if typ == kgvocab.NodeTypeNote && c.anchors[j.ID] {
			typ = kgvocab.NodeTypeLocation
		}
		body, cutBody := cutParagraphs(jt.body, maxBodyRunes)
		aspects, cutNotes := gmNotes(jt.notes, kgvocab.MaxAspectsPerNode)
		if cutBody || cutNotes || c.sourceCut {
			c.n.textTruncated++
		}
		if j.CompendiumSource != "" {
			c.n.moduleContent++
		}
		d := &doc{
			node: bundle.Node{
				ID:        c.ref("j:", j.ID),
				Type:      typ,
				Name:      cleanName(j.Name),
				Body:      body,
				GMPrivate: private,
				Aspects:   aspects,
				Tags:      c.folderTags(chain),
			},
			links: jt.links,
		}
		c.add(d)
		c.journalRef[j.ID] = d.node.ID
		if name := foldName(j.Name); name != "" {
			if _, taken := c.journalByName[name]; !taken {
				c.journalByName[name] = d.node.ID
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
		if c.stopped() {
			return
		}
		typ := typeOfActor(a.Type)
		if typ == "" {
			c.n.actorsSkipped++
			continue
		}
		if !c.actors[a.ID].hasText {
			// A world's bestiary is hundreds of stat blocks with no prose;
			// importing each as an empty entry would bury the real ones.
			c.n.actorsNoBio++
			continue
		}
		private := c.actorPrivate(a, typ)
		c.sourceCut = false
		body, notes, links := c.biography(a.System, private)

		aspects := smallAspects(a.System)
		body, cutBody := cutParagraphs(body, maxBodyRunes)
		gm, cutNotes := gmNotes(notes, kgvocab.MaxAspectsPerNode-len(aspects))
		if cutBody || cutNotes || c.sourceCut {
			c.n.textTruncated++
		}
		if a.CompendiumSource != "" {
			c.n.moduleContent++
		}
		name := a.Name
		if cleanLine(name, maxNameRunes) == "" {
			name = a.TokenName
		}
		d := &doc{
			node: bundle.Node{
				ID:        c.ref("a:", a.ID),
				Type:      typ,
				Name:      cleanName(name),
				Body:      body,
				GMPrivate: private,
				Aspects:   append(aspects, gm...),
				Tags:      c.folderTags(c.folderChain(a.Folder)),
			},
			links: links,
		}
		c.add(d)
		c.actorRef[a.ID] = d.node.ID
		if folded := foldName(a.Name); folded != "" {
			if _, taken := c.actorByName[folded]; !taken {
				c.actorByName[folded] = d.node.ID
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

// biography finds an actor's prose in its system data. Systems disagree on
// where it lives, so the known places are probed in a fixed order and the
// first with text wins. body is what players may read; notes are GM-only.
// private says the actor's entry is GM-private as a whole. links are the ones
// that may become Edges (see doc): those of a GM-only field count only then.
func (c *converter) biography(system map[string]any, private bool) (body string, notes []string, links []htmlmd.Link) {
	// read converts a field; gmOnly says its text goes to the GM notes.
	read := func(v any, gmOnly bool) (text, bool) {
		s, _ := v.(string)
		t := c.rich(s, false, private || gmOnly)
		return t, !t.empty()
	}
	found := false
	take := func(t text) {
		body, found = t.markdown, true
		notes = append(notes, t.secrets...)
		if private {
			links = append(links, t.links...)
		} else {
			links = append(links, t.public...)
		}
	}
	takeGMOnly := func(t text) {
		notes = append(notes, t.whole()...)
		if private {
			links = append(links, t.links...)
		}
	}
	details := object(system, "details")

	if bio, ok := details["biography"].(map[string]any); ok {
		if public, hasPublic := read(bio["public"], false); hasPublic {
			// dnd5e keeps a player-facing biography beside the full one; when
			// it wrote one, the full text is what it held back.
			take(public)
			if value, ok := read(bio["value"], true); ok {
				takeGMOnly(value)
			}
		} else if value, ok := read(bio["value"], false); ok {
			take(value)
		} else if t, ok := read(bio["backstory"], false); ok {
			take(t)
		}
	} else if t, ok := read(details["biography"], false); ok {
		take(t)
	}
	if !found {
		for _, v := range []any{
			details["publicNotes"],
			object(system, "biography")["value"], system["biography"],
			object(system, "description")["value"], system["description"],
			details["description"], object(details, "notes")["value"], system["notes"], system["bio"],
		} {
			if t, ok := read(v, false); ok {
				take(t)
				break
			}
		}
	}
	// pf2e's GM-only notes, wherever the public text came from.
	if t, ok := read(details["privateNotes"], true); ok {
		takeGMOnly(t)
	}
	return body, notes, links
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

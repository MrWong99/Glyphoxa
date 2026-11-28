package foundry

import (
	"html"
	"strings"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
	"github.com/MrWong99/Glyphoxa/internal/foundry/htmlmd"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
)

// text is one converted rich text, cleaned for storage.
type text struct {
	markdown string
	secrets  []string
	links    []htmlmd.Link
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
	t := text{markdown: strings.TrimSpace(clean(r.Markdown)), links: r.Links}
	for _, s := range r.Secrets {
		if s = strings.TrimSpace(clean(s)); s != "" {
			t.secrets = append(t.secrets, s)
		}
	}
	return t
}

// fromHTML converts Foundry HTML. Blank input skips the parser.
func (c *converter) fromHTML(src string) text {
	if strings.TrimSpace(src) == "" {
		return text{}
	}
	return cleanResult(htmlmd.FromHTML(src, c.opts))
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

// sceneJournals reports which journals the scenes refer to: needed are those
// a Note or a scene's own journal link points at, which import even without
// text because a Pin or a Map anchor needs its entry; anchors are those a
// scene names as its journal — the entry of the place the scene shows.
func (c *converter) sceneJournals() (needed, anchors map[string]bool) {
	needed, anchors = map[string]bool{}, map[string]bool{}
	for i := range c.w.Scenes {
		s := &c.w.Scenes[i]
		if s.Width <= 0 || s.Height <= 0 {
			continue // never a Map, so nothing of it needs an entry
		}
		if s.Journal != "" {
			needed[s.Journal], anchors[s.Journal] = true, true
		}
		for _, n := range s.Notes {
			if n.EntryID != "" {
				needed[n.EntryID] = true
			}
		}
	}
	return needed, anchors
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

func (c *converter) convertJournals(needed, anchors map[string]bool) {
	seen := map[string]struct{}{}
	for i := range c.w.Journals {
		j := &c.w.Journals[i]
		if _, dup := seen[j.ID]; dup {
			continue
		}
		seen[j.ID] = struct{}{}
		private := c.private(j.Ownership, fvtt.OwnershipObserver)

		// A page players may not read, inside a journal they may, is kept
		// from the body exactly like a secret block.
		type converted struct {
			sec     section
			secrets []string
			hidden  bool
		}
		var (
			pages   []converted
			links   []htmlmd.Link
			skipped int
		)
		for k := range j.Pages {
			p := &j.Pages[k]
			hasText := strings.TrimSpace(p.Markdown) != "" || strings.TrimSpace(p.HTML) != ""
			if mediaPage(p.Type) || !hasText {
				// An empty text page is nothing the GM would miss; a picture,
				// a PDF or a system page with no text is.
				if mediaPage(p.Type) || !strings.EqualFold(p.Type, "text") {
					skipped++
				}
				continue
			}
			var t text
			if strings.TrimSpace(p.Markdown) != "" {
				t = cleanResult(htmlmd.FromMarkdown(p.Markdown, c.opts))
			} else {
				t = c.fromHTML(p.HTML)
			}
			links = append(links, t.links...)
			if t.empty() {
				continue
			}
			pages = append(pages, converted{
				sec:     section{heading: plainMarkdown(p.Name), markdown: t.markdown},
				secrets: t.secrets,
				hidden: !c.open && !private && p.Ownership.Known &&
					p.Ownership.Default != fvtt.OwnershipInherit && p.Ownership.Default < fvtt.OwnershipObserver,
			})
		}
		// Headings tell pages apart: the body gets them when it holds more
		// than one page, a hidden page when the journal has more than that
		// one. GM notes keep the order of the pages they came from.
		var (
			public []section
			notes  []string
		)
		for _, pg := range pages {
			switch {
			case pg.sec.markdown == "":
			case pg.hidden:
				notes = append(notes, joinSections([]section{pg.sec}, len(pages) > 1))
			default:
				public = append(public, pg.sec)
			}
			notes = append(notes, pg.secrets...)
		}
		body := joinSections(public, len(public) > 1)

		if body == "" && len(notes) == 0 && !needed[j.ID] {
			c.n.journalsEmpty++
			continue
		}
		c.n.pagesSkipped += skipped

		chain := c.folderChain(j.Folder)
		typ := typeOfFolders(chain)
		if typ == kgvocab.NodeTypeNote && anchors[j.ID] {
			typ = kgvocab.NodeTypeLocation
		}
		body, cutBody := cutParagraphs(body, maxBodyRunes)
		aspects, cutNotes := gmNotes(notes, kgvocab.MaxAspectsPerNode)
		if cutBody || cutNotes {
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
			links: links,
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
		typ := typeOfActor(a.Type)
		if typ == "" {
			c.n.actorsSkipped++
			continue
		}
		body, notes, links := c.biography(a.System)
		if body == "" && len(notes) == 0 {
			// A world's bestiary is hundreds of stat blocks with no prose;
			// importing each as an empty entry would bury the real ones.
			c.n.actorsNoBio++
			continue
		}

		aspects := smallAspects(a.System)
		body, cutBody := cutParagraphs(body, maxBodyRunes)
		gm, cutNotes := gmNotes(notes, kgvocab.MaxAspectsPerNode-len(aspects))
		if cutBody || cutNotes {
			c.n.textTruncated++
		}
		if a.CompendiumSource != "" {
			c.n.moduleContent++
		}
		// A player character is the players' own; anything else is theirs to
		// know about once Foundry lets them see more than its token.
		private := typ != kgvocab.NodeTypeCharacter && c.private(a.Ownership, fvtt.OwnershipLimited)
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
func (c *converter) biography(system map[string]any) (body string, notes []string, links []htmlmd.Link) {
	read := func(v any) (text, bool) {
		s, _ := v.(string)
		t := c.fromHTML(s)
		return t, !t.empty()
	}
	found := false
	take := func(t text) {
		body, found = t.markdown, true
		notes = append(notes, t.secrets...)
		links = append(links, t.links...)
	}
	details := object(system, "details")

	if bio, ok := details["biography"].(map[string]any); ok {
		public, hasPublic := read(bio["public"])
		value, hasValue := read(bio["value"])
		switch {
		case hasPublic:
			// dnd5e keeps a player-facing biography beside the full one; when
			// it wrote one, the full text is what it held back.
			take(public)
			if hasValue {
				notes = append(notes, value.whole()...)
				links = append(links, value.links...)
			}
		case hasValue:
			take(value)
		default:
			if t, ok := read(bio["backstory"]); ok {
				take(t)
			}
		}
	} else if t, ok := read(details["biography"]); ok {
		take(t)
	}
	if !found {
		for _, v := range []any{
			details["publicNotes"],
			object(system, "biography")["value"], system["biography"],
			object(system, "description")["value"], system["description"],
			details["description"], object(details, "notes")["value"], system["notes"], system["bio"],
		} {
			if t, ok := read(v); ok {
				take(t)
				break
			}
		}
	}
	// pf2e's GM-only notes, wherever the public text came from.
	if t, ok := read(details["privateNotes"]); ok {
		notes = append(notes, t.whole()...)
		links = append(links, t.links...)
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

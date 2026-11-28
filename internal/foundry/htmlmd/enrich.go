package htmlmd

import (
	"strings"
)

// Foundry "enrichers" are bracket syntax in the stored text that the Foundry
// client turns into links, embeds and roll buttons when it displays a page.
// None of it means anything outside Foundry, so each one is replaced by the
// words a reader would have seen: its {label}, the linked document's name, or
// the formula. The syntax follows the patterns in Foundry's TextEditor
// (content links, @Embed, inline rolls) plus the dnd5e and pf2e system
// enrichers; scanning is by hand rather than by regexp so that bracket soup
// stays linear and nested brackets (`@Damage[2d6[fire]]`) are read whole.

const (
	// maxEnricherLen bounds how far a closing bracket or brace is looked for.
	// Real enrichers are far shorter; the bound keeps a megabyte of unclosed
	// `@UUID[` from costing a megabyte per occurrence.
	maxEnricherLen = 512
	// linkPlaceholder stands in for a link with no label, no resolvable target
	// and no name.
	linkPlaceholder = "(link)"
)

// legacyLinkKinds are the document types the pre-v10 `@Type[id or name]` link
// form exists for; Compendium is handled apart.
var legacyLinkKinds = map[string]bool{
	"Actor": true, "Cards": true, "Item": true, "Scene": true, "JournalEntry": true,
	"Macro": true, "RollTable": true, "PlaylistSound": true,
}

// rollCommands are the chat commands of a deferred inline roll whose argument
// is a dice formula. Any other command (`/check`, `/save`, `/damage`, `/award`)
// is a system enricher taking options (see system.go).
var rollCommands = map[string]bool{
	"r": true, "roll": true, "gmr": true, "gmroll": true, "br": true, "broll": true, "blindroll": true,
	"sr": true, "selfroll": true, "pr": true, "publicroll": true,
}

// enrich rewrites every enricher in s and records the links it finds. The
// result is handed to emit piece by piece, in order: text that stays as it is
// comes as the part of s it is, so a megabyte without enrichers is never
// copied. emit reports whether it takes more; once it does not, the rest of s
// is left unread, so a megabyte of enrichers never builds more than fits.
func (c *conv) enrich(s string, emit func(string) bool) {
	last := 0
	// rollDead: no inline roll starting before this index can close (its line
	// holds no "]]" from the last failed search onward).
	rollDead := 0
	// lineEnd is the end of the line the scan is in, looked up once per line.
	lineEnd := -1
	c.brackets.valid = false
	for i := 0; i < len(s); {
		repl, end := "", -1
		switch s[i] {
		case '[':
			if i >= rollDead && i+1 < len(s) && s[i+1] == '[' {
				if lineEnd < i {
					lineEnd = len(s)
					if nl := strings.IndexByte(s[i:], '\n'); nl >= 0 {
						lineEnd = i + nl
					}
				}
				c.work += WorkPerTag
				repl, end = inlineRoll(s, i, lineEnd)
				if end < 0 {
					rollDead = -end
				}
			}
		case '@', '&':
			c.work += WorkPerTag
			repl, end = c.bracketEnricher(s, i)
		}
		if end < 0 {
			i++
			continue
		}
		more := emit(s[last:i]) && emit(repl)
		last, i = end, end
		if !more {
			// Nothing more is written, so nothing more is read: what a
			// reader never sees does not link anywhere either.
			c.truncated = c.truncated || last < len(s)
			return
		}
	}
	emit(s[last:])
}

// hasEnricher reports whether s can hold an enricher at all.
func hasEnricher(s string) bool { return strings.ContainsAny(s, "@&[") }

// inlineRoll reads `[[/cmd formula]]{label}` or `[[formula]]` at i (Foundry's
// pattern: `\[\[(\/[a-zA-Z]+\s)?(.*?)(]{2,3})(?:{([^}]+)})?`). lineEnd is the
// index of the line break after i, or len(s). On a match it returns the
// replacement and the index after it. Otherwise end is negative and -end is
// the index before which no roll can close.
func inlineRoll(s string, i, lineEnd int) (repl string, end int) {
	j := i + 2
	k := strings.Index(s[j:lineEnd], "]]")
	if k < 0 {
		return "", -max(lineEnd, i+1)
	}
	k += j
	command := ""
	if j < k && s[j] == '/' {
		w := j + 1
		for w < k && isLetter(s[w]) {
			w++
		}
		if w > j+1 && w < k && (s[w] == ' ' || s[w] == '\t') {
			command = strings.ToLower(s[j+1 : w])
			j = w + 1
		}
	}
	body := s[j:k]
	end = k + 2
	if end < len(s) && s[end] == ']' {
		// A third bracket belongs to the formula when it closes a damage type
		// or flavor: `[[/r 1d6[fire]]]`.
		end++
		if strings.Count(body, "[") > strings.Count(body, "]") {
			body += "]"
		}
	}
	label, end := braceLabel(s, end)
	switch {
	case label != "":
		return label, end
	case command == "":
		if text, ok := lookupText(body); ok {
			return text, end
		}
		return strings.TrimSpace(body), end
	case rollCommands[command]:
		return strings.TrimSpace(body), end
	default:
		return systemRoll(command, body), end
	}
}

// bracketMatch finds the bracket that closes an enricher's. Looking for it
// from each `@Word[` on its own costs maxEnricherLen steps for every one that
// never closes, which a text of nothing else turns into hundreds of steps per
// byte. Matching all brackets of a stretch of text at once costs two steps per
// byte whatever the text is.
type bracketMatch struct {
	valid bool
	// base is where the matched stretch starts; closer[i] is the index of the
	// bracket closing the one at base+i, or 0 for none.
	base   int
	closer [maxEnricherLen]int32
	// stack holds the brackets open at the point the matching has reached.
	stack [2 * maxEnricherLen]int32
}

// closeOf returns the index of the bracket that closes the one at open, as
// counting brackets from there would find it, or -1 when there is none within
// maxEnricherLen.
func (m *bracketMatch) closeOf(s string, open int) int {
	if !m.valid || open < m.base || open >= m.base+maxEnricherLen {
		m.valid, m.base = true, open
		clear(m.closer[:min(maxEnricherLen, len(s)-open)])
		// Twice the length: a bracket at the end of the stretch may close
		// maxEnricherLen further on.
		depth := 0
		for k := open; k < len(s) && k < open+2*maxEnricherLen; k++ {
			switch s[k] {
			case '[':
				m.stack[depth] = int32(k - open)
				depth++
			case ']':
				if depth > 0 {
					depth--
					if at := m.stack[depth]; at < maxEnricherLen {
						m.closer[at] = int32(k)
					}
				}
			}
		}
	}
	// A closer is never at index 0, where the text has the enricher's `@`.
	if k := int(m.closer[open-m.base]); k > 0 && k < open+maxEnricherLen {
		return k
	}
	return -1
}

// bracketEnricher reads `@Word[...]{label}` or `&Word[...]{label}` at i. It
// returns end < 0 when the text there is not an enricher.
func (c *conv) bracketEnricher(s string, i int) (repl string, end int) {
	w := i + 1
	for w < len(s) && isLetter(s[w]) {
		w++
	}
	if w == i+1 || w >= len(s) || s[w] != '[' {
		return "", -1
	}
	word := s[i+1 : w]
	closeAt := c.brackets.closeOf(s, w)
	if closeAt < 0 {
		return "", -1
	}
	body := s[w+1 : closeAt]
	if strings.TrimSpace(body) == "" {
		return "", -1
	}
	label, end := braceLabel(s, closeAt+1)

	if s[i] == '@' {
		switch {
		case word == "UUID":
			target := linkTarget(body)
			if target == "" {
				return "", -1
			}
			return c.linkText(parseUUID(target), label), end
		case word == "Compendium" || legacyLinkKinds[word]:
			target := linkTarget(body)
			if target == "" {
				return "", -1
			}
			return c.linkText(legacyLink(word, target), label), end
		case strings.EqualFold(word, "Embed"):
			// The config is a UUID followed by display options. An embed shows
			// the target's content in place; without a label there is nothing
			// of it to keep here, but the reference still counts as a link.
			if fields := strings.Fields(body); len(fields) > 0 {
				if target := linkTarget(strings.TrimPrefix(fields[0], "uuid=")); target != "" {
					c.addLink(parseUUID(target))
				}
			}
			return label, end
		}
	}
	if label != "" {
		return label, end
	}
	return systemEnricher(word, body), end
}

// braceLabel reads an optional `{label}` at i and returns it with the index
// after it; without one it returns "" and i.
func braceLabel(s string, i int) (label string, end int) {
	if i >= len(s) || s[i] != '{' {
		return "", i
	}
	limit := min(len(s), i+1+maxEnricherLen)
	k := strings.IndexByte(s[i+1:limit], '}')
	if k <= 0 {
		return "", i
	}
	return s[i+1 : i+1+k], i + 2 + k
}

// linkTarget strips the `#anchor` (a heading slug inside the target page).
func linkTarget(body string) string {
	if h := strings.IndexByte(body, '#'); h >= 0 {
		body = body[:h]
	}
	return strings.TrimSpace(body)
}

// linkText records l and returns the words that replace it.
func (c *conv) linkText(l Link, label string) string {
	c.addLink(l)
	if label != "" {
		return label
	}
	if c.opts.Resolve != nil {
		if name := c.opts.Resolve(l); name != "" {
			return name
		}
	}
	if l.Name != "" {
		return l.Name
	}
	return linkPlaceholder
}

// Marks of a link in conv.seen.
const (
	linkListed uint8 = 1 << iota
	linkPublic
)

func (c *conv) addLink(l Link) {
	marks, known := c.seen[l]
	if !known {
		if len(c.links) >= maxLinks {
			c.truncated = true
			return
		}
		if c.seen == nil {
			c.seen = map[Link]uint8{}
		}
		// The link's fields are pieces of the source text; what is kept must
		// not hold all of that text in memory.
		l = cloneLink(l)
		c.links = append(c.links, l)
		marks = linkListed
	}
	// A link that is in a secret block and in the public text is public,
	// whichever comes first.
	if !c.inSecret && marks&linkPublic == 0 {
		if known {
			l = cloneLink(l)
		}
		c.public = append(c.public, l)
		marks |= linkPublic
	} else if known {
		return
	}
	c.seen[l] = marks
}

func cloneLink(l Link) Link {
	l.Kind = knownKind(l.Kind)
	l.ID, l.Name, l.PageID = strings.Clone(l.ID), strings.Clone(l.Name), strings.Clone(l.PageID)
	return l
}

// knownKind returns kind as a string of its own: the constant for one of
// legacyLinkKinds, a copy for any other.
func knownKind(kind string) string {
	switch kind {
	case "Actor":
		return "Actor"
	case "Cards":
		return "Cards"
	case "Item":
		return "Item"
	case "Scene":
		return "Scene"
	case "JournalEntry":
		return "JournalEntry"
	case "Macro":
		return "Macro"
	case "RollTable":
		return "RollTable"
	case "PlaylistSound":
		return "PlaylistSound"
	}
	return strings.Clone(kind)
}

// parseUUID reads a Foundry document UUID: `Type.id`, with an optional
// embedded `.JournalEntryPage.pageId`; `Compendium.pkg.pack.Type.id` (v11+) or
// `Compendium.pkg.pack.id` (older); or a relative one starting with a dot,
// which addresses a page of the journal the text itself belongs to. A
// compendium UUID may end in the document's name instead of its id (Foundry
// resolves both through the pack index); the name is then the link's Name, so
// the link can be read without the pack.
func parseUUID(target string) Link {
	if strings.HasPrefix(target, ".") {
		l := Link{Kind: "JournalEntryPage"}
		if parts := strings.FieldsFunc(target, func(r rune) bool { return r == '.' }); len(parts) > 0 {
			l.PageID = parts[len(parts)-1]
		}
		return l
	}
	parts := strings.Split(target, ".")
	var l Link
	if parts[0] == "Compendium" {
		l.Compendium = true
		if len(parts) < 4 {
			return l
		}
		parts = parts[3:]
		if len(parts) == 1 || !isDocumentKind(parts[0]) {
			// A name may itself contain dots.
			return idOrName(l, strings.Join(parts, "."))
		}
		if !isDocumentID(parts[1]) && (len(parts) < 4 || parts[2] != "JournalEntryPage") {
			l.Kind = parts[0]
			return idOrName(l, strings.Join(parts[1:], "."))
		}
	} else if len(parts) == 1 {
		l.ID = parts[0]
		return l
	}
	l.Kind, l.ID = parts[0], parts[1]
	if len(parts) >= 4 && parts[2] == "JournalEntryPage" {
		l.PageID = parts[3]
	}
	return l
}

// legacyLink reads the target of `@Type[...]`: a document id when it has the
// shape of one, otherwise the document's exact name (how Foundry itself
// decides).
func legacyLink(kind, target string) Link {
	switch kind {
	case "Compendium":
		// pkg.pack.<id or name>; a name may itself contain dots.
		parts := strings.SplitN(target, ".", 3)
		return idOrName(Link{Compendium: true}, parts[len(parts)-1])
	case "PlaylistSound":
		const sep = "PlaylistSound."
		if i := strings.LastIndex(target, sep); i >= 0 {
			return Link{Kind: kind, ID: target[i+len(sep):]}
		}
	}
	return idOrName(Link{Kind: kind}, target)
}

func idOrName(l Link, target string) Link {
	if isDocumentID(target) {
		l.ID = target
	} else {
		l.Name = target
	}
	return l
}

// isDocumentID reports the shape of a Foundry document id: 16 alphanumerics.
func isDocumentID(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isLetter(s[i]) && (s[i] < '0' || s[i] > '9') {
			return false
		}
	}
	return true
}

func isLetter(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') }

// isDocumentKind reports a document type as it stands in a compendium UUID
// between the pack and the id.
func isDocumentKind(s string) bool {
	switch s {
	case "Adventure", "Playlist", "JournalEntryPage":
		return true
	}
	return legacyLinkKinds[s]
}

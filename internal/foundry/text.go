package foundry

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
)

// Caps the converter enforces itself. The bundle importer writes through the
// storage layer, which checks only some of them (the aspect count, the tag
// bounds); the rest live in the RPC layer the editor goes through, so an
// import that ignored them would create entries the GM could not save again.
const (
	// maxNameRunes bounds a campaign, entry or map name (the RPC layer's cap
	// for maps, and the prompt renderer's for names).
	maxNameRunes = 200
	// maxBodyRunes bounds one entry's body. Storage has no cap; a journal is
	// foreign text of any length, and one entry is embedded as a whole.
	maxBodyRunes = 100_000
	// maxTagRunes and maxTagsPerNode mirror storage.MaxTagRunes and
	// storage.MaxTagsPerNode, which fail the whole import when exceeded.
	maxTagRunes    = 40
	maxTagsPerNode = 20

	untitled      = "Untitled"
	gmNotesKey    = "GM notes"
	paragraphStop = "\n\n"
)

// clean removes what Postgres refuses or what no text field should carry:
// invalid UTF-8, NUL and every other control character (C0, DEL and C1),
// keeping the newline and the tab. A carriage return goes too, so CRLF
// becomes LF.
func clean(s string) string {
	s = strings.ToValidUTF8(s, "�")
	if strings.IndexFunc(s, isStripped) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if isStripped(r) {
			return -1
		}
		return r
	}, s)
}

func isStripped(r rune) bool {
	return unicode.IsControl(r) && r != '\n' && r != '\t'
}

// cleanLine is clean for a one-line field: all whitespace runs collapse to
// one space, and the result is cut to maxRunes.
//
// The line it returns holds on to nothing but itself. Every step before the
// last may hand back a piece of its input instead of a copy (a field that is
// one word comes through all of them as a slice of s), and a line goes into
// the bundle, which outlives the upload: two hundred characters of name would
// keep megabytes of a crafted field alive. So a line shorter than its source
// is copied. One as long as its source is the source, or a piece of a cleaned
// copy at most three times its own size.
func cleanLine(s string, maxRunes int) string {
	line := strings.TrimSpace(cutRunes(strings.Join(strings.Fields(clean(s)), " "), maxRunes))
	if len(line) < len(s) {
		line = strings.Clone(line)
	}
	return line
}

// cleanName is cleanLine for a name that must not be empty.
func cleanName(s string) string {
	if name := cleanLine(s, maxNameRunes); name != "" {
		return name
	}
	return untitled
}

// cutRunes returns the first maxRunes runes of s: a piece of s, not a copy,
// so whoever keeps it copies it (cleanLine, cutParagraphs and gmNotes do).
func cutRunes(s string, maxRunes int) string {
	if len(s) <= maxRunes { // bytes >= runes, so this is already short enough
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i]
		}
		n++
	}
	return s
}

// cutParagraphs shortens text to at most maxRunes runes and reports whether it
// cut anything. It cuts at the last paragraph boundary that fits, or failing
// that at the last word — failing that too, at the length. A boundary counts
// only in the second half of what fits: a text that is a short line and then
// one paragraph of a hundred thousand characters keeps the paragraph's
// beginning, not the line alone.
func cutParagraphs(text string, maxRunes int) (string, bool) {
	// The byte length bounds the rune count from above and from below, which
	// settles it without a pass over a text that is far too long or short.
	if len(text) <= maxRunes || (len(text) <= maxRunes*utf8.UTFMax && utf8.RuneCountInString(text) <= maxRunes) {
		return text, false
	}
	cut := cutRunes(text, maxRunes)
	if i := strings.LastIndex(cut, paragraphStop); i > 0 && i >= len(cut)/2 {
		cut = cut[:i]
	} else if i := strings.LastIndexFunc(cut, unicode.IsSpace); i >= len(cut)/2 {
		cut = cut[:i]
	}
	// Copied: a slice of the text would keep all of it alive for as long as
	// the bundle lives, megabytes for the hundred thousand characters kept.
	return strings.Clone(strings.TrimRightFunc(cut, unicode.IsSpace)), true
}

// splitParagraphs breaks text into pieces of at most maxRunes runes, packing
// whole paragraphs into a piece while they fit. A single paragraph longer than
// a piece is split by length: nothing is dropped. A piece of several
// paragraphs is written once, when it is full, so the work is the text's
// length however short its paragraphs are.
func splitParagraphs(text string, maxRunes int) []string {
	var (
		out      []string
		cur      strings.Builder
		curRunes int
	)
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
		}
		cur.Reset()
		curRunes = 0
	}
	for para := range strings.SplitSeq(text, paragraphStop) {
		para = strings.TrimSpace(para)
		n := utf8.RuneCountInString(para)
		switch {
		case n == 0:
		case n > maxRunes:
			flush()
			for para != "" {
				piece := cutRunes(para, maxRunes)
				para = para[len(piece):]
				if piece = strings.TrimSpace(piece); piece != "" {
					out = append(out, piece)
				}
			}
		case curRunes == 0:
			cur.WriteString(para)
			curRunes = n
		case curRunes+len(paragraphStop)+n <= maxRunes:
			cur.WriteString(paragraphStop)
			cur.WriteString(para)
			curRunes += len(paragraphStop) + n
		default:
			flush()
			cur.WriteString(para)
			curRunes = n
		}
	}
	flush()
	return out
}

// gmNotes turns a document's GM-only texts into private Aspects keyed
// "GM notes", "GM notes 2", ... using at most slots of them, and reports
// whether text had to be left out. Each text normally keeps its own Aspect
// (one secret block, one note); only a document with more of them than there
// is room for has them packed together.
func gmNotes(texts []string, slots int) ([]bundle.Aspect, bool) {
	var chunks []string
	for _, t := range texts {
		chunks = append(chunks, splitParagraphs(t, kgvocab.MaxAspectValueRunes)...)
	}
	if len(chunks) > slots {
		chunks = splitParagraphs(strings.Join(texts, paragraphStop), kgvocab.MaxAspectValueRunes)
	}
	cut := false
	if len(chunks) > slots {
		chunks, cut = chunks[:max(slots, 0)], true
	}
	aspects := make([]bundle.Aspect, 0, len(chunks))
	for i, chunk := range chunks {
		key := gmNotesKey
		if i > 0 {
			key += " " + strconv.Itoa(i+1)
		}
		// Copied, for the reason cutParagraphs copies: a chunk is a slice of
		// its text.
		aspects = append(aspects, bundle.Aspect{Key: key, Value: strings.Clone(chunk), GMPrivate: true})
	}
	return aspects, cut
}

// tagsOf turns folder names (outermost first) into an entry's tags: one line
// each, cut to the tag length, blanks dropped, duplicates folded without
// regard to case, and no more than an entry may carry.
func tagsOf(names []string) []string {
	var tags []string
	seen := map[string]struct{}{}
	for _, name := range names {
		tag := cleanLine(name, maxTagRunes)
		key := strings.ToLower(tag)
		if _, dup := seen[key]; tag == "" || dup {
			continue
		}
		seen[key] = struct{}{}
		tags = append(tags, tag)
		if len(tags) == maxTagsPerNode {
			break
		}
	}
	return tags
}

// typeKeywords maps a folder-name word to the entry type it suggests, in
// English and German. Order matters only within one folder name that carries
// words of several types: the earlier type wins.
var typeKeywords = []struct {
	typ   string
	words []string
}{
	{kgvocab.NodeTypeNPC, []string{"npc", "npcs", "nsc", "nscs", "people", "persons", "personen", "figuren"}},
	{kgvocab.NodeTypeCharacter, []string{"pc", "pcs", "players", "party", "heroes", "sc", "spieler", "spielercharaktere", "helden", "gruppe"}},
	{kgvocab.NodeTypeLocation, []string{
		"location", "locations", "place", "places", "region", "regions", "city", "cities", "town", "towns",
		"village", "villages", "world", "geography", "dungeon", "dungeons",
		"ort", "orte", "städte", "stadt", "regionen", "welt", "schauplätze",
	}},
	{kgvocab.NodeTypeFaction, []string{
		"faction", "factions", "organization", "organizations", "organisation", "organisations",
		"guild", "guilds", "cult", "cults", "fraktion", "fraktionen", "gilde", "gilden", "organisationen",
	}},
	{kgvocab.NodeTypeItem, []string{
		"item", "items", "loot", "treasure", "treasures", "artifact", "artifacts", "equipment",
		"gegenstände", "gegenstand", "schätze", "ausrüstung", "artefakte",
	}},
	{kgvocab.NodeTypePlotThread, []string{
		"quest", "quests", "plot", "plots", "story", "storyline", "storylines", "mission", "missions",
		"hook", "hooks", "handlung", "abenteuer", "aufträge",
	}},
}

// typeOfFolders infers an entry type from a folder chain, nearest folder
// first, by whole-word match on each folder's name. No match is a note.
func typeOfFolders(names []string) string {
	for _, name := range names {
		words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		for _, kw := range typeKeywords {
			for _, word := range words {
				for _, want := range kw.words {
					if word == want {
						return kw.typ
					}
				}
			}
		}
	}
	return kgvocab.NodeTypeNote
}

// skippedActorTypes are actor types that are not a person or creature: a
// vehicle, a party sheet, a loot pile, a hazard.
var skippedActorTypes = map[string]bool{
	"vehicle": true, "group": true, "party": true, "loot": true,
	"hazard": true, "encounter": true, "container": true, "base": true,
}

// typeOfActor maps a system-defined actor type to an entry type; "" means the
// actor is not imported. "npc" is tested before the player-character words
// because it contains one of them ("pc").
func typeOfActor(actorType string) string {
	t := strings.ToLower(strings.TrimSpace(actorType))
	switch {
	case skippedActorTypes[t]:
		return ""
	case strings.Contains(t, "npc"):
		return kgvocab.NodeTypeNPC
	case strings.Contains(t, "character"), strings.Contains(t, "pc"),
		strings.Contains(t, "player"), strings.Contains(t, "hero"):
		return kgvocab.NodeTypeCharacter
	default:
		return kgvocab.NodeTypeNPC
	}
}

// sniffImage returns the content type of a raster image the Map store accepts
// (PNG, JPEG, GIF, WebP), by its magic bytes, or "". The file name is never
// consulted: Foundry scenes also take videos and SVGs under any extension.
func sniffImage(data []byte) string {
	switch {
	case len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png"
	case len(data) >= 3 && string(data[:3]) == "\xff\xd8\xff":
		return "image/jpeg"
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return "image/gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	default:
		return ""
	}
}

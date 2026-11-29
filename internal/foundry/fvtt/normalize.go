package fvtt

import (
	"cmp"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// maxLineBytes bounds every one-line field of the model: names, labels,
// types, ids and the references that hold ids. Foundry's ids are sixteen
// characters and its names a line of text, so nothing real comes near it.
//
// The bound is there because these are the fields other documents point at.
// The decoded budget charges a string once, where it is decoded, but a name
// is used once per reference to it: every entry in a folder is tagged with
// the names of the whole folder chain, every level's map id is built from
// its scene's id. A megabyte in such a field, paid for once, would be worked
// through again for each of thousands of cheap references (measured before
// the bound: a 26 KB upload of twenty folders and a hundred journals took
// 37 s and 2.8 GB to convert). Text — a page's content, a biography — is not
// bounded here: it belongs to one document and is referred to by none.
const maxLineBytes = 1024

// cutLine cuts a one-line field to maxLineBytes, at a rune boundary. What
// was cut off is not kept alive by the result.
func cutLine(s string) string {
	if len(s) <= maxLineBytes {
		return s
	}
	i := maxLineBytes
	for i > maxLineBytes-utf8.UTFMax && !utf8.RuneStart(s[i]) {
		i--
	}
	return strings.Clone(s[:i])
}

// shortID returns an id or a reference to one exactly as it was written, or
// nothing when it cannot be kept that way: half an id would name a different
// document, so one longer than any id is counts as absent, and so does one
// that is not the string its source held. That is an id with U+FFFD or bytes
// that are not UTF-8 in it: JSON may spell a lone surrogate, which a
// JavaScript string holds and a Go string cannot, so every such id decodes to
// the same replacement character, and a LevelDB key is bytes that nothing
// downstream would carry unchanged. Apart from these two refusals an id is
// never altered — not trimmed, not case-folded, not normalized: Foundry
// compares ids as exact strings, and so must whoever resolves a reference.
func shortID(s string) string {
	if len(s) > maxLineBytes || !exactText(s) {
		return ""
	}
	return s
}

// exactText reports a string that is certain to be what its source held:
// valid UTF-8 without a replacement character.
func exactText(s string) bool {
	return !strings.ContainsRune(s, utf8.RuneError)
}

// documentID finds a document's id: _id, else the id in its _key, else the
// id in the UUID an export stamped, else the id an export left in its file
// name. Empty when none of them has one.
func documentID(m map[string]any, k kind, file string) string {
	if id := getStr(m, "_id"); id != "" {
		return id
	}
	if key := getStr(m, "_key"); key != "" {
		if id := key[strings.LastIndexByte(key, '!')+1:]; id != "" && !strings.Contains(id, ".") {
			return id
		}
	}
	if uuid := exportUUID(m); uuid != "" {
		if id := uuid[strings.LastIndexByte(uuid, '.')+1:]; id != "" {
			return id
		}
	}
	return exportFileID(file, k)
}

// exportFileID reads the id out of "fvtt-<Document>-<slug>-<id>.json", the
// name Foundry's Export Data gives a file. Before v13 that name is the only
// place the id survives.
func exportFileID(file string, k kind) string {
	stem := strings.TrimSuffix(path.Base(file), path.Ext(file))
	rest, ok := strings.CutPrefix(stem, "fvtt-"+k.documentName()+"-")
	if !ok {
		return ""
	}
	id := rest[strings.LastIndexByte(rest, '-')+1:]
	if len(id) != 16 {
		return ""
	}
	for _, c := range []byte(id) {
		alnum := c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if !alnum {
			return ""
		}
	}
	return id
}

// identify resolves and reserves the id for a primary document that will be
// stored at index next of its kind's slice. fresh is false for a document
// whose id an earlier one of its kind took; at is then where that one is
// stored, so the caller can make it answer for this copy too, and drop this
// one. A document without an id comes back with none: it gets one when the
// whole upload has been read (see nameAnonymous).
func (r *reader) identify(m map[string]any, k kind, file string, next int) (id string, at int, fresh bool) {
	id = shortID(documentID(m, k, file))
	if id == "" {
		r.anon++
		r.pending = append(r.pending, pendingID{kind: k, at: next, n: r.anon})
		return "", next, true
	}
	if at, taken := r.seen[k][id]; taken {
		return id, at, false
	}
	r.claim(k, id, next)
	return id, next, true
}

// ownership reads a document's ownership map ("permission" before v10).
//
// The legacy key is read only when "ownership" is absent. An "ownership"
// that is there and is not an object (null, a string, a number, an array)
// says that the document has an ownership this package cannot read, and
// what cannot be read is unknown, which every consumer treats as private:
// a "permission" left beside it by an old world is not what Foundry goes
// by, and must not make the document public.
//
// A level is one of Foundry's five whole numbers. Anything else in its place
// — a fraction, a number outside the range, a string — cannot be read, and
// what cannot be read is never read up: that holder has OwnershipNone. (1.5
// used to round to OBSERVER, which made a page public; 99 used to be OWNER.)
func ownership(m map[string]any) Ownership {
	o, present := m["ownership"].(map[string]any)
	if !present {
		if hasKey(m, "ownership") {
			return Ownership{}
		}
		if o, present = m["permission"].(map[string]any); !present {
			return Ownership{}
		}
	}
	own := Ownership{Known: true}
	for user, v := range o {
		level := ownershipLevel(v)
		if user == "default" {
			own.Default = level
			continue
		}
		if own.Users == nil {
			own.Users = map[string]int{}
		}
		own.Users[user] = level
	}
	return own
}

// pageOwnership reads a page's ownership. A page differs from the other
// documents in what unknown means: a page without ownership inherits its
// journal's, so under a journal the players may read, "unknown" is public.
// That is right for a page with no ownership at all and for one whose
// ownership is null, which is how Foundry spells "nothing of its own". It is
// wrong for an ownership that is there and is no object (a string, a number,
// a boolean, an array): Foundry makes an empty map of that, which gives no
// player a level, and so the page is read as one that names nobody.
func pageOwnership(m map[string]any) Ownership {
	if v, present := m["ownership"]; present && v != nil {
		if _, object := v.(map[string]any); !object {
			return Ownership{Known: true, Default: OwnershipNone}
		}
	}
	return ownership(m)
}

// ownershipLevel is the level v spells, or OwnershipNone when it spells
// none.
func ownershipLevel(v any) int {
	f, ok := v.(float64)
	// The comparisons are false for a NaN, and an infinity is out of range.
	if !ok || !(f >= OwnershipInherit && f <= OwnershipOwner) || f != math.Trunc(f) {
		return OwnershipNone
	}
	return int(f)
}

// compendiumSource reports the compendium a document was imported from, the
// marker that its content came with a module rather than from the GM.
func compendiumSource(m map[string]any) string {
	for _, src := range []string{
		getStr(getObj(m, "_stats"), "compendiumSource"),
		getStr(getObj(getObj(m, "flags"), "core"), "sourceId"),
	} {
		if strings.HasPrefix(src, "Compendium.") {
			return cutLine(src)
		}
	}
	return ""
}

func (r *reader) addJournal(m map[string]any, file string) {
	id, at, fresh := r.identify(m, kindJournal, file, len(r.world.Journals))
	if !fresh {
		r.mergeJournal(at, ownership(m), getArr(m, "pages"))
		return
	}
	j := Journal{
		ID:               id,
		Name:             cutLine(getStr(m, "name")),
		Folder:           shortID(getStr(m, "folder")),
		Ownership:        ownership(m),
		CompendiumSource: compendiumSource(m),
	}
	pages := getArr(m, "pages")
	pageIDs := newEmbeddedIDs(pages)
	parent := &parentLevel{own: &j.Ownership}
	for i, e := range pages {
		pm, ok := e.(map[string]any)
		if !ok {
			continue
		}
		id, listed := pageIDs.of(pm, "page", i)
		if kept, repeat := pageIDs[id]; listed && repeat && kept >= 0 {
			// The page listed first is kept, but it answers for this copy
			// too: were this the hidden one, dropping it unseen would
			// publish the page and every pin on it.
			own := &j.Pages[kept].Ownership
			*own = tightestPageOwnership(*own, parent, pageOwnership(pm), parent)
			continue
		}
		if listed {
			pageIDs[id] = len(j.Pages)
		}
		j.Pages = append(j.Pages, page(pm, id))
	}
	if len(j.Pages) == 0 {
		// Before v10 an entry was its own single page: text in content, an
		// optional picture in img. The entry's ownership is the page's.
		inherit := Ownership{Known: true, Default: OwnershipInherit}
		if content := getStr(m, "content"); content != "" {
			j.Pages = append(j.Pages, Page{ID: "content", Name: j.Name, Type: "text", HTML: content, Ownership: inherit})
		}
		if img := getStr(m, "img"); img != "" {
			j.Pages = append(j.Pages, Page{ID: "img", Name: j.Name, Type: "image", Src: img, Ownership: inherit, Sort: 1})
		}
	}
	slices.SortStableFunc(j.Pages, func(a, b Page) int { return cmp.Compare(a.Sort, b.Sort) })
	r.world.Journals = append(r.world.Journals, j)
}

// mergeJournal makes the journal stored at index at answer for another copy
// of itself, which is then dropped: the journal takes the tightest ownership
// of the two, and so does each of its pages that the copy lists too. The
// pages the copy has and the kept journal lacks are not read. (A page kept
// under a stand-in id can be met by a copy's page that really has that id;
// it is then tightened for a page it is not, which errs the safe way.)
func (r *reader) mergeJournal(at int, own Ownership, pages []any) {
	j := &r.world.Journals[at]
	keptParent, copyParent := &parentLevel{own: &j.Ownership}, &parentLevel{own: &own}
	if sameOwnership(j.Ownership, own) {
		copyParent = keptParent
	}
	var index map[string]int
	for _, e := range pages {
		pm, ok := e.(map[string]any)
		if !ok {
			continue
		}
		id := shortID(getStr(pm, "_id"))
		if id == "" {
			continue
		}
		if index == nil {
			index = r.pageIndex(at)
		}
		if k, ok := index[id]; ok {
			kept := &j.Pages[k].Ownership
			*kept = tightestPageOwnership(*kept, keptParent, pageOwnership(pm), copyParent)
		}
	}
	// Last, so that the pages above were measured against the ownership each
	// copy's journal really had.
	j.Ownership = tightestOwnership(j.Ownership, own)
}

// pageIndex maps the page ids of the journal stored at index at to their
// place in its Pages. It is built for a journal the first time a copy of it
// turns up and then kept, so that many copies do not each pay for it.
func (r *reader) pageIndex(at int) map[string]int {
	if index, ok := r.pageAt[at]; ok {
		return index
	}
	pages := r.world.Journals[at].Pages
	index := make(map[string]int, len(pages))
	for i, p := range pages {
		index[p.ID] = i
	}
	if r.pageAt == nil {
		r.pageAt = map[int]map[string]int{}
	}
	r.pageAt[at] = index
	return index
}

// embeddedIDs hands out the ids of one parent's embedded documents of one
// collection (a journal's pages, a scene's notes). It maps every _id the
// collection lists to the place of the document kept under it, -1 while none
// is.
//
// Foundry keys an embedded collection by _id, so one parent never
// legitimately holds an id twice. Where an export does — a hand-edited file,
// a LevelDB parent listing one id many times — the id
// contributes once and the first document listed with it wins, wherever the
// documents come from. (Foundry itself would keep the last one's data in the
// first one's place. First-wins is what this package does for whole documents
// too.) What the later copies say about who may see the document is not
// dropped with them: see ownership.go for pages and addScene for notes.
//
// A document without an _id (or with one that cannot be kept as an id, see
// shortID) cannot be told from any other, so it is kept under a positional
// stand-in. The ids are all collected before the first stand-in is handed
// out, so that a stand-in is never an id a document of the parent really
// has, listed before it or after: a reference to "page-3" reaches the page
// whose _id that is, or nothing.
type embeddedIDs map[string]int

func newEmbeddedIDs(docs []any) embeddedIDs {
	ids := embeddedIDs{}
	for _, e := range docs {
		if m, ok := e.(map[string]any); ok {
			if id := shortID(getStr(m, "_id")); id != "" {
				ids[id] = -1
			}
		}
	}
	return ids
}

// of returns the id for the embedded document m, listed at index. listed
// reports an _id of its own, which is in the map; otherwise the id is a
// stand-in, unique within the parent and not in the map.
func (ids embeddedIDs) of(m map[string]any, label string, index int) (id string, listed bool) {
	if id := shortID(getStr(m, "_id")); id != "" {
		return id, true
	}
	// Stand-ins differ from each other by their index; only a real id can be
	// in the way.
	base := label + "-" + strconv.Itoa(index+1)
	id = base
	for n := 2; ; n++ {
		if _, taken := ids[id]; !taken {
			return id, false
		}
		id = base + "-" + strconv.Itoa(n)
	}
}

func page(m map[string]any, id string) Page {
	p := Page{
		ID:        id,
		Name:      cutLine(getStr(m, "name")),
		Type:      cutLine(cmp.Or(getStr(m, "type"), "text")),
		ShowTitle: true,
		Src:       getStr(m, "src"),
		Caption:   getStr(getObj(m, "image"), "caption"),
		Ownership: pageOwnership(m),
	}
	p.Sort, _ = getNum(m, "sort")
	if show, ok := getObj(m, "title")["show"].(bool); ok {
		p.ShowTitle = show
	}
	text := getObj(m, "text")
	p.HTML = getStr(text, "content")
	// CONST.JOURNAL_ENTRY_PAGE_FORMATS.MARKDOWN: only then is text.markdown
	// the source of truth rather than a stale leftover.
	if format, _ := getNum(text, "format"); format == 2 {
		p.Markdown = getStr(text, "markdown")
	}
	return p
}

func (r *reader) addActor(m map[string]any, file string) {
	id, at, fresh := r.identify(m, kindActor, file, len(r.world.Actors))
	if !fresh {
		kept := &r.world.Actors[at].Ownership
		*kept = tightestOwnership(*kept, ownership(m))
		return
	}
	a := Actor{
		ID:               id,
		Name:             cutLine(getStr(m, "name")),
		Type:             cutLine(getStr(m, "type")),
		Folder:           shortID(getStr(m, "folder")),
		Ownership:        ownership(m),
		CompendiumSource: compendiumSource(m),
	}
	a.TokenName = cutLine(getStr(getObj(m, "prototypeToken"), "name"))
	if a.TokenName == "" {
		a.TokenName = cutLine(getStr(getObj(m, "token"), "name"))
	}
	system := getObj(m, "system")
	if system == nil {
		system = getObj(m, "data")
	}
	if len(system) > 0 {
		a.System = system
	}
	r.world.Actors = append(r.world.Actors, a)
}

func (r *reader) addFolder(m map[string]any) {
	id := shortID(documentID(m, kindFolder, ""))
	if id == "" {
		return
	}
	if _, taken := r.seen[kindFolder][id]; taken {
		return
	}
	r.claim(kindFolder, id, 0)
	r.world.Folders[id] = Folder{
		ID:     id,
		Name:   cutLine(getStr(m, "name")),
		Type:   cutLine(getStr(m, "type")),
		Parent: shortID(cmp.Or(getStr(m, "folder"), getStr(m, "parent"))),
	}
}

func (r *reader) addScene(m map[string]any, file string) {
	id, at, fresh := r.identify(m, kindScene, file, len(r.world.Scenes))
	if !fresh {
		r.mergeScene(at, ownership(m), getArr(m, "notes"))
		return
	}
	s := Scene{
		ID:          id,
		Name:        cutLine(getStr(m, "name")),
		Folder:      shortID(getStr(m, "folder")),
		Ownership:   ownership(m),
		GridType:    1,
		Padding:     0.25,
		Journal:     shortID(getStr(m, "journal")),
		JournalPage: shortID(getStr(m, "journalEntryPage")),
	}
	s.Width, _ = getInt(m, "width")
	s.Height, _ = getInt(m, "height")
	// Foundry's own defaults stand in for an absent padding or grid type: it
	// would apply them on load, and note positions depend on both.
	if p, ok := getNum(m, "padding"); ok {
		s.Padding = min(max(p, 0), 0.5)
	}
	if grid := getObj(m, "grid"); grid != nil {
		if t, ok := getInt(grid, "type"); ok {
			s.GridType = t
		}
		s.GridSize, _ = getInt(grid, "size")
	} else {
		// Before v10 the grid was two top-level fields.
		if t, ok := getInt(m, "gridType"); ok {
			s.GridType = t
		}
		s.GridSize, _ = getInt(m, "grid")
	}
	s.GridSize = max(s.GridSize, 0)

	background := getObj(m, "background")
	var okX, okY bool
	s.OffsetX, okX = getNum(background, "offsetX")
	s.OffsetY, okY = getNum(background, "offsetY")
	if !okX {
		s.OffsetX, _ = getNum(m, "shiftX")
	}
	if !okY {
		s.OffsetY, _ = getNum(m, "shiftY")
	}

	var textures map[string]any
	s.Levels, textures = sceneLevels(m)
	if len(s.Levels) == 0 {
		// v10 to v13 keep one background on the scene; before v10 it is img.
		if src := getStr(background, "src"); src != "" {
			s.Levels, textures = []Level{{Src: src}}, background
		} else if img := getStr(m, "img"); img != "" {
			s.Levels = []Level{{Src: img}}
		}
	}
	s.Transformed = transformed(textures)

	s.Notes = sceneNotes(getArr(m, "notes"))
	r.world.Scenes = append(r.world.Scenes, s)
}

// noteLink is what the reader remembers of a note id within one scene: the
// link its first listing carried, where the note kept under it is (-1 for
// none), and whether a later listing linked something else.
type noteLink struct {
	entry, page string
	at          int
	split       bool
}

// sceneNotes reads a scene's notes. Of several notes with one _id the first
// that can be placed is kept, as for any embedded document — but only as
// long as they all link the same entry and page. A note carries no ownership
// of its own: who sees a pin follows from what it links to. When one id is
// listed with two different links, nothing tells which of them Foundry would
// have shown, and the kept note's label could end up answering to the
// visibility of the wrong target. So such an id yields no note at all.
func sceneNotes(listed []any) []Note {
	var (
		notes []Note
		split int
	)
	ids := newEmbeddedIDs(listed)
	links := map[string]noteLink{}
	for i, e := range listed {
		nm, ok := e.(map[string]any)
		if !ok {
			continue
		}
		entry, entryPage := getStr(nm, "entryId"), getStr(nm, "pageId")
		id, hasID := ids.of(nm, "note", i)
		link, repeat := links[id]
		if hasID {
			switch {
			case !repeat:
				link = noteLink{entry: entry, page: entryPage, at: -1}
			case !link.split && (link.entry != entry || link.page != entryPage):
				link.split = true
				if link.at >= 0 {
					split++
				}
			}
			links[id] = link
			if link.split || link.at >= 0 {
				continue
			}
		}
		x, okX := getNum(nm, "x")
		y, okY := getNum(nm, "y")
		if !okX || !okY {
			// A pin without a position cannot be placed anywhere.
			continue
		}
		if shortID(entry) != entry || shortID(entryPage) != entryPage {
			// A link that cannot be kept as an id cannot be kept at all, and
			// without it the note would pass for a free-text one, its label
			// no longer answering to the visibility of what it pointed at.
			continue
		}
		if hasID {
			link.at = len(notes)
			links[id] = link
		}
		notes = append(notes, Note{
			ID:      id,
			EntryID: entry,
			PageID:  entryPage,
			Text:    cutLine(getStr(nm, "text")),
			X:       x,
			Y:       y,
		})
	}
	if split == 0 {
		return notes
	}
	return slices.DeleteFunc(notes, func(n Note) bool {
		link, ok := links[n.ID]
		return ok && link.split
	})
}

// mergeScene makes the scene stored at index at answer for another copy of
// itself, which is then dropped: the scene takes the tightest ownership of
// the two, and a note the copy links elsewhere than the kept scene does is
// taken out of the kept scene, for the reason sceneNotes gives.
func (r *reader) mergeScene(at int, own Ownership, notes []any) {
	s := &r.world.Scenes[at]
	s.Ownership = tightestOwnership(s.Ownership, own)
	var index map[string]int
	for _, e := range notes {
		nm, ok := e.(map[string]any)
		if !ok {
			continue
		}
		id := shortID(getStr(nm, "_id"))
		if id == "" {
			continue
		}
		if index == nil {
			index = r.noteIndex(at)
		}
		k, ok := index[id]
		if !ok || (s.Notes[k].EntryID == getStr(nm, "entryId") && s.Notes[k].PageID == getStr(nm, "pageId")) {
			continue
		}
		if r.splitNotes == nil {
			r.splitNotes = map[int]map[int]struct{}{}
		}
		if r.splitNotes[at] == nil {
			r.splitNotes[at] = map[int]struct{}{}
		}
		r.splitNotes[at][k] = struct{}{}
	}
}

// noteIndex is to a scene's notes what pageIndex is to a journal's pages.
func (r *reader) noteIndex(at int) map[string]int {
	if index, ok := r.noteAt[at]; ok {
		return index
	}
	notes := r.world.Scenes[at].Notes
	index := make(map[string]int, len(notes))
	for i, n := range notes {
		index[n.ID] = i
	}
	if r.noteAt == nil {
		r.noteAt = map[int]map[string]int{}
	}
	r.noteAt[at] = index
	return index
}

// dropSplitNotes takes out the notes mergeScene marked. It runs once, when
// everything is read: taking them out one at a time would move the rest of
// the slice for every copy of the scene.
func (r *reader) dropSplitNotes() {
	for at, split := range r.splitNotes {
		s := &r.world.Scenes[at]
		kept := s.Notes[:0]
		for i, n := range s.Notes {
			if _, gone := split[i]; !gone {
				kept = append(kept, n)
			}
		}
		clear(s.Notes[len(kept):])
		s.Notes = kept
	}
	r.splitNotes, r.noteAt = nil, nil
}

// nameAnonymous gives the documents that came without an id their
// synthesized one ("journal-3": the kind and the document's number among
// the anonymous ones of the upload). It runs when everything is read, so
// that the id is not one a document read later really has — that document
// would have been taken for a second copy of this one and dropped. The ids
// are deterministic for a given upload.
func (r *reader) nameAnonymous() {
	for _, p := range r.pending {
		base := p.kind.String() + "-" + strconv.Itoa(p.n)
		id := base
		for n := 2; ; n++ {
			if _, taken := r.seen[p.kind][id]; !taken {
				break
			}
			id = base + "-" + strconv.Itoa(n)
		}
		r.claim(p.kind, id, p.at)
		switch p.kind {
		case kindJournal:
			r.world.Journals[p.at].ID = id
		case kindActor:
			r.world.Actors[p.at].ID = id
		case kindScene:
			r.world.Scenes[p.at].ID = id
		}
	}
	r.pending = nil
}

// sceneLevels reads a v14 scene's levels: the initial level (initialLevel,
// else the lowest sort) first, then the rest by sort, keeping only those
// with a background image. It also returns the texture transform of the level
// that ends up first, the one note positions are mapped onto. A level id
// listed twice contributes once, the first listing winning (see
// [embeddedIDs]); a level without an id is kept as it is, since the model
// hands level ids on verbatim.
func sceneLevels(m map[string]any) ([]Level, map[string]any) {
	type candidate struct {
		level    Level
		sort     float64
		textures map[string]any
	}
	var all []candidate
	seen := map[string]struct{}{}
	for _, e := range getArr(m, "levels") {
		lm, ok := e.(map[string]any)
		if !ok {
			continue
		}
		id := shortID(getStr(lm, "_id"))
		if _, dup := seen[id]; dup && id != "" {
			continue
		}
		seen[id] = struct{}{}
		c := candidate{
			level: Level{
				ID:   id,
				Name: cutLine(getStr(lm, "name")),
				Src:  getStr(getObj(lm, "background"), "src"),
			},
			textures: getObj(lm, "textures"),
		}
		c.sort, _ = getNum(lm, "sort")
		all = append(all, c)
	}
	if len(all) == 0 {
		return nil, nil
	}
	slices.SortStableFunc(all, func(a, b candidate) int { return cmp.Compare(a.sort, b.sort) })
	if initial := getStr(m, "initialLevel"); initial != "" {
		if i := slices.IndexFunc(all, func(c candidate) bool { return c.level.ID == initial }); i > 0 {
			first := all[i]
			all = slices.Insert(slices.Delete(all, i, i+1), 0, first)
		}
	}
	var (
		levels   []Level
		textures map[string]any
	)
	for _, c := range all {
		if c.level.Src == "" {
			continue
		}
		if len(levels) == 0 {
			textures = c.textures
		}
		levels = append(levels, c.level)
	}
	return levels, textures
}

// transformed reports a texture that does not simply fill the scene
// rectangle. Absent fields are Foundry's defaults, which do.
func transformed(t map[string]any) bool {
	if sx, ok := getNum(t, "scaleX"); ok && sx != 1 {
		return true
	}
	if sy, ok := getNum(t, "scaleY"); ok && sy != 1 {
		return true
	}
	if rot, ok := getNum(t, "rotation"); ok && rot != 0 {
		return true
	}
	fit := getStr(t, "fit")
	return fit != "" && fit != "fill"
}

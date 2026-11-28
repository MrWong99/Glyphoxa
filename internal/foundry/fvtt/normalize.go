package fvtt

import (
	"cmp"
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

// shortID returns an id or a reference to one, or nothing when it is longer
// than any id is: half an id would name a different document, so an
// oversized one counts as absent.
func shortID(s string) string {
	if len(s) > maxLineBytes {
		return ""
	}
	return s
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

// identify resolves and reserves the id for a primary document. ok is false
// for a duplicate, which the caller drops.
func (r *reader) identify(m map[string]any, k kind, file string) (string, bool) {
	id := shortID(documentID(m, k, file))
	if id == "" {
		id = r.synthID(k)
	}
	return id, r.claim(k, id)
}

// ownership reads a document's ownership map ("permission" before v10).
// Levels outside Foundry's range are clamped rather than trusted.
func ownership(m map[string]any) Ownership {
	o := getObj(m, "ownership")
	if o == nil {
		o = getObj(m, "permission")
	}
	if o == nil {
		return Ownership{}
	}
	own := Ownership{Known: true}
	for user := range o {
		level, ok := getInt(o, user)
		if !ok {
			continue
		}
		level = min(max(level, OwnershipInherit), OwnershipOwner)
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
	id, ok := r.identify(m, kindJournal, file)
	if !ok {
		return
	}
	j := Journal{
		ID:               id,
		Name:             cutLine(getStr(m, "name")),
		Folder:           shortID(getStr(m, "folder")),
		Ownership:        ownership(m),
		CompendiumSource: compendiumSource(m),
	}
	pageIDs := embeddedIDs{}
	for i, e := range getArr(m, "pages") {
		pm, ok := e.(map[string]any)
		if !ok {
			continue
		}
		if id, ok := pageIDs.take(pm, "page", i); ok {
			j.Pages = append(j.Pages, page(pm, id))
		}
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

// embeddedIDs hands out the ids of one parent's embedded documents of one
// collection (a journal's pages, a scene's notes) and remembers them. The
// value is true for an id a document carried, false for a stand-in.
//
// Foundry keys an embedded collection by _id, so one parent never
// legitimately holds an id twice. Where an export does — a hand-edited file,
// a YAML alias, a LevelDB parent listing one id many times — the id
// contributes once and the first document listed with it wins, wherever the
// documents come from. (Foundry itself would keep the last one's data in the
// first one's place. First-wins is what this package does for whole documents
// too, and it means a repeat is dropped without being looked at.)
type embeddedIDs map[string]bool

// take returns the id for the embedded document m, listed at index, and
// reports whether m is to be kept: false when its _id repeats one an earlier
// document of the parent carried. A document without an _id (or with one too
// long to be an id) cannot be told from any other, so it is kept under a
// positional stand-in, as is one whose _id happens to look like a stand-in
// handed out before it: consumers key on these ids within their parent.
func (ids embeddedIDs) take(m map[string]any, label string, index int) (string, bool) {
	id := shortID(getStr(m, "_id"))
	real, taken := ids[id]
	if id != "" && taken && real {
		return "", false
	}
	if id != "" && !taken {
		ids[id] = true
		return id, true
	}
	id = label + "-" + strconv.Itoa(index+1)
	for n := 2; ; n++ {
		if _, taken := ids[id]; !taken {
			break
		}
		id = label + "-" + strconv.Itoa(index+1) + "-" + strconv.Itoa(n)
	}
	ids[id] = false
	return id, true
}

func page(m map[string]any, id string) Page {
	p := Page{
		ID:        id,
		Name:      cutLine(getStr(m, "name")),
		Type:      cutLine(cmp.Or(getStr(m, "type"), "text")),
		ShowTitle: true,
		Src:       getStr(m, "src"),
		Caption:   getStr(getObj(m, "image"), "caption"),
		Ownership: ownership(m),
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
	id, ok := r.identify(m, kindActor, file)
	if !ok {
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
	if id == "" || !r.claim(kindFolder, id) {
		return
	}
	r.world.Folders[id] = Folder{
		ID:     id,
		Name:   cutLine(getStr(m, "name")),
		Type:   cutLine(getStr(m, "type")),
		Parent: shortID(cmp.Or(getStr(m, "folder"), getStr(m, "parent"))),
	}
}

func (r *reader) addScene(m map[string]any, file string) {
	id, ok := r.identify(m, kindScene, file)
	if !ok {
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

	noteIDs := embeddedIDs{}
	for i, e := range getArr(m, "notes") {
		nm, ok := e.(map[string]any)
		if !ok {
			continue
		}
		x, okX := getNum(nm, "x")
		y, okY := getNum(nm, "y")
		if !okX || !okY {
			// A pin without a position cannot be placed anywhere.
			continue
		}
		entry, entryPage := getStr(nm, "entryId"), getStr(nm, "pageId")
		if shortID(entry) != entry || shortID(entryPage) != entryPage {
			// A link too long to be an id cannot be kept, and without it the
			// note would pass for a free-text one, its label no longer
			// answering to the visibility of what it pointed at.
			continue
		}
		id, ok := noteIDs.take(nm, "note", i)
		if !ok {
			continue
		}
		s.Notes = append(s.Notes, Note{
			ID:      id,
			EntryID: entry,
			PageID:  entryPage,
			Text:    cutLine(getStr(nm, "text")),
			X:       x,
			Y:       y,
		})
	}
	r.world.Scenes = append(r.world.Scenes, s)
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

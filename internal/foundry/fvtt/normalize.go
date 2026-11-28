package fvtt

import (
	"cmp"
	"path"
	"slices"
	"strconv"
	"strings"
)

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
	id := documentID(m, k, file)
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
			return src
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
		Name:             getStr(m, "name"),
		Folder:           getStr(m, "folder"),
		Ownership:        ownership(m),
		CompendiumSource: compendiumSource(m),
	}
	pageIDs := map[string]struct{}{}
	for i, e := range getArr(m, "pages") {
		pm, ok := e.(map[string]any)
		if !ok {
			continue
		}
		j.Pages = append(j.Pages, page(pm, embeddedID(pm, "page", i, pageIDs)))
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

// embeddedID returns an embedded document's _id, or a positional stand-in
// when it has none or repeats an earlier one: consumers key on these ids
// within their parent.
func embeddedID(m map[string]any, label string, index int, taken map[string]struct{}) string {
	id := getStr(m, "_id")
	if _, dup := taken[id]; id == "" || dup {
		id = label + "-" + strconv.Itoa(index+1)
		for n := 2; ; n++ {
			if _, dup := taken[id]; !dup {
				break
			}
			id = label + "-" + strconv.Itoa(index+1) + "-" + strconv.Itoa(n)
		}
	}
	taken[id] = struct{}{}
	return id
}

func page(m map[string]any, id string) Page {
	p := Page{
		ID:        id,
		Name:      getStr(m, "name"),
		Type:      cmp.Or(getStr(m, "type"), "text"),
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

func (r *reader) addActor(m map[string]any, file string) error {
	id, ok := r.identify(m, kindActor, file)
	if !ok {
		return nil
	}
	a := Actor{
		ID:               id,
		Name:             getStr(m, "name"),
		Type:             getStr(m, "type"),
		Folder:           getStr(m, "folder"),
		Ownership:        ownership(m),
		CompendiumSource: compendiumSource(m),
	}
	a.TokenName = getStr(getObj(m, "prototypeToken"), "name")
	if a.TokenName == "" {
		a.TokenName = getStr(getObj(m, "token"), "name")
	}
	system := getObj(m, "system")
	if system == nil {
		system = getObj(m, "data")
	}
	if system != nil {
		if _, ok := r.chargeSystem(system, 0); !ok {
			return ErrTooLarge
		}
		a.System = system
	}
	r.world.Actors = append(r.world.Actors, a)
	return nil
}

func (r *reader) addFolder(m map[string]any) {
	id := documentID(m, kindFolder, "")
	if id == "" || !r.claim(kindFolder, id) {
		return
	}
	r.world.Folders[id] = Folder{
		ID:     id,
		Name:   getStr(m, "name"),
		Type:   getStr(m, "type"),
		Parent: cmp.Or(getStr(m, "folder"), getStr(m, "parent")),
	}
}

func (r *reader) addScene(m map[string]any, file string) {
	id, ok := r.identify(m, kindScene, file)
	if !ok {
		return
	}
	s := Scene{
		ID:          id,
		Name:        getStr(m, "name"),
		Folder:      getStr(m, "folder"),
		Ownership:   ownership(m),
		GridType:    1,
		Padding:     0.25,
		Journal:     getStr(m, "journal"),
		JournalPage: getStr(m, "journalEntryPage"),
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

	noteIDs := map[string]struct{}{}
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
		s.Notes = append(s.Notes, Note{
			ID:      embeddedID(nm, "note", i, noteIDs),
			EntryID: getStr(nm, "entryId"),
			PageID:  getStr(nm, "pageId"),
			Text:    getStr(nm, "text"),
			X:       x,
			Y:       y,
		})
	}
	r.world.Scenes = append(r.world.Scenes, s)
}

// sceneLevels reads a v14 scene's levels: the initial level (initialLevel,
// else the lowest sort) first, then the rest by sort, keeping only those
// with a background image. It also returns the texture transform of the level
// that ends up first, the one note positions are mapped onto.
func sceneLevels(m map[string]any) ([]Level, map[string]any) {
	type candidate struct {
		level    Level
		sort     float64
		textures map[string]any
	}
	var all []candidate
	for _, e := range getArr(m, "levels") {
		lm, ok := e.(map[string]any)
		if !ok {
			continue
		}
		c := candidate{
			level: Level{
				ID:   getStr(lm, "_id"),
				Name: getStr(lm, "name"),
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

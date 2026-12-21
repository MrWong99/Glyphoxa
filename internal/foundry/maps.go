package foundry

import (
	"encoding/base64"
	"math"
	"strconv"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
)

// maxImageBytes is how many raw image bytes one import carries. Base64 adds a
// third, and the bundle is held in memory next to the upload and what the
// reader unpacked from it (see [MaxUploadBytes]), so the images of a large
// world cannot all come along; scenes with Pins go first. An image two Maps
// share counts once for each: the importer stores it once for each.
const maxImageBytes int64 = 32 << 20

// defaultGridSize is Foundry's, used when a scene carries none.
const defaultGridSize = 100

// placement is one Note that lands on its scene's Map.
type placement struct {
	// entry is the Foundry id of the journal the Pin points at; empty for a
	// free-text Note, whose entry (named label) is made only when the Map is.
	entry  string
	noteID string
	label  string
	x, y   float64
	// private: the Note is the GM's alone although its entry is not: it
	// links a hidden page (see hiddenPages), or a journal that is not in the
	// world, with Foundry's visibility kept (see place). (A Note whose entry
	// is private is the GM's too; see pins.)
	private bool
	// orphan: private for the one reason that the journal, or the page, the
	// Note names is not in the import. Counted for the GM (codeNotesPrivate).
	orphan bool
}

// sceneMap is one scene on its way to becoming a Map.
type sceneMap struct {
	scene   *fvtt.Scene
	private bool
	places  []placement
	dropped int
	// kept is true once the scene has its place under the Map cap.
	kept bool

	contentType string
	image       string
	// levels are the further levels that became Maps of their own; their refs
	// are minted with the scene's.
	levels []levelMap
}

// levelMap is one further level of a scene with a picture of its own.
type levelMap struct {
	level       *fvtt.Level
	index       int
	contentType string
	image       string
}

// planScenes decides which scenes become Maps, with which Pins and pictures,
// and from that which journals a Map needs. It creates no entry and mints no
// ref: the entries come after it, the Maps (emitMaps) after those.
//
// The Map cap is applied before any picture is asked for. A scene with Pins is
// a Map with or without one, so the scenes with Pins take their places first
// and for nothing; a scene without is a Map only for its picture, and is
// looked at only while there is a place left. However many scenes an upload
// holds, the pictures asked for stay within the cap (and each is asked for
// once, see image).
func (c *converter) planScenes() []*sceneMap {
	var scenes []*sceneMap
	seen := map[string]struct{}{}
	for i := range c.w.Scenes {
		s := &c.w.Scenes[i]
		if _, dup := seen[s.ID]; dup {
			continue
		}
		seen[s.ID] = struct{}{}
		if c.stopped() {
			return nil
		}
		if s.Width <= 0 || s.Height <= 0 {
			c.n.scenesSkipped++
			continue
		}
		sm := &sceneMap{scene: s, private: c.scenePrivate(s)}
		sm.places, sm.dropped = c.place(s)
		scenes = append(scenes, sm)
	}

	// Scenes with Pins come first wherever something runs out: the Map cap
	// and the image budget. Within each group the world's order holds.
	var ranked []*sceneMap
	for _, withPins := range []bool{true, false} {
		for _, sm := range scenes {
			if (len(sm.places) > 0) == withPins {
				ranked = append(ranked, sm)
			}
		}
	}
	total := 0
	budget := c.lim.imageBytes
	for _, sm := range ranked {
		if total == c.lim.maps || c.stopped() {
			c.n.scenesSkipped++
			continue
		}
		var src string
		if len(sm.scene.Levels) > 0 {
			src = sm.scene.Levels[0].Src
		}
		if len(sm.places) == 0 {
			// A scene with neither a Pin nor a picture is an empty rectangle.
			if src == "" {
				c.n.scenesSkipped++
				continue
			}
			r := c.lookup(src, budget)
			if r.contentType == "" {
				if r.exhausted {
					c.n.imagesOverBudget++
				}
				c.n.scenesSkipped++
				continue
			}
		}
		sm.kept = true
		total++
		sm.contentType, sm.image = c.image(src, &budget)
	}
	for _, sm := range ranked {
		if !sm.kept {
			continue
		}
		for k := range sm.scene.Levels {
			if k == 0 {
				continue
			}
			if total == c.lim.maps || c.stopped() {
				break
			}
			level := &sm.scene.Levels[k]
			contentType, image := c.image(level.Src, &budget)
			if image == "" {
				continue // a further level is only worth a Map for its picture
			}
			total++
			sm.levels = append(sm.levels, levelMap{level: level, index: k, contentType: contentType, image: image})
		}
	}

	// Only a Map that is kept needs its journals: an entry without text is
	// imported for the Pin or the anchor that points at it, never for a scene
	// that was skipped.
	for _, sm := range scenes {
		if !sm.kept {
			continue
		}
		if id := sm.scene.Journal; id != "" {
			c.needed[id], c.anchors[id] = true, true
		}
		for _, p := range sm.places {
			if p.entry != "" {
				c.needed[p.entry] = true
			}
		}
	}
	return scenes
}

// ExternalSource is the external_source identifier stamped onto Maps, Pins,
// and Nodes imported from Foundry VTT (#729).
const ExternalSource = "foundry"

// externalRef returns (ExternalSource, cleaned) when id is non-empty after
// control-char stripping and length capping, else ("", "") so the database's
// both-or-neither external-id constraint and bundle caps always hold.
func externalRef(id string) (string, string) {
	cleaned := cleanLine(id, maxNameRunes)
	if cleaned == "" {
		return "", ""
	}
	return ExternalSource, cleaned
}

// emitMaps turns the planned scenes into Maps, their Notes into Pins and
// free-text Notes into Location entries. It runs after the journals, because
// a Pin points at an entry's ref.
func (c *converter) emitMaps(scenes []*sceneMap) []bundle.Map {
	// Refs are minted in the world's order, so the output does not depend on
	// which scenes happened to carry Pins.
	var out []bundle.Map
	for _, sm := range scenes {
		if !sm.kept {
			continue
		}
		if c.stopped() {
			return nil
		}
		s := sm.scene
		extSrc, extID := externalRef(s.ID)
		m := bundle.Map{
			ID:             c.ref("s:", s.ID),
			Name:           cleanName(s.Name),
			WidthPx:        s.Width,
			HeightPx:       s.Height,
			GMPrivate:      sm.private,
			AnchorNodeID:   c.journalRef[s.Journal],
			ContentType:    sm.contentType,
			ImageBase64:    sm.image,
			ExternalSource: extSrc,
			ExternalID:     extID,
			Pins:           c.pins(sm),
		}
		c.unowned(s.Ownership)
		c.n.pinsDropped += sm.dropped
		if !sm.private {
			// On a Map that is the GM's anyway the Pin lost nothing.
			for i := range sm.places {
				if sm.places[i].orphan {
					c.n.notesPrivate++
				}
			}
		}
		if len(m.Pins) > 0 && (s.Transformed || (s.GridType >= 2 && s.GridType <= 5)) {
			// Hex grids pad the canvas by their own rule and a transformed
			// background does not cover the scene rectangle; the Pins are
			// placed by the square rule regardless, close but not exact.
			c.n.pinsApproximate++
		}
		out = append(out, m)
		for _, lv := range sm.levels {
			levelName := cleanLine(lv.level.Name, maxNameRunes)
			if levelName == "" {
				levelName = "Level " + strconv.Itoa(lv.index+1)
			}
			lvlExtSrc, lvlExtID := "", ""
			if s.ID != "" && lv.level.ID != "" {
				lvlExtSrc, lvlExtID = externalRef(s.ID + ":" + lv.level.ID)
			}
			out = append(out, bundle.Map{
				ID:       c.ref("s:", s.ID+":"+lv.level.ID),
				Name:     cleanName(m.Name + " — " + levelName),
				WidthPx:  s.Width,
				HeightPx: s.Height,
				// A level is part of its scene: as private as the scene is.
				GMPrivate:      sm.private,
				ParentMapID:    m.ID,
				ContentType:    lv.contentType,
				ImageBase64:    lv.image,
				ExternalSource: lvlExtSrc,
				ExternalID:     lvlExtID,
			})
		}
	}
	return out
}

// place works out which of a scene's Notes become Pins and where, without
// creating anything yet: one Pin per entry, inside the scene rectangle.
func (c *converter) place(s *fvtt.Scene) (places []placement, dropped int) {
	g := float64(s.GridSize)
	if g <= 0 {
		g = defaultGridSize
	}
	width, height := float64(s.Width), float64(s.Height)
	// Foundry pads the canvas around the scene rectangle by whole grid
	// squares; Note positions count from the canvas corner. The product with
	// the reciprocal is Foundry's own arithmetic and must stay: dividing by g
	// rounds differently for some sizes (a 2100 px scene on a 75 px grid),
	// and then the ceiling lands a whole square off.
	inv := 1 / g
	originX := math.Ceil((s.Padding*width)*inv)*g - s.OffsetX
	originY := math.Ceil((s.Padding*height)*inv)*g - s.OffsetY

	taken := map[string]struct{}{}
	for _, n := range s.Notes {
		x, y := (n.X-originX)/width, (n.Y-originY)/height
		// The comparison form also drops NaN, which no range check would.
		if !(x >= 0 && x <= 1 && y >= 0 && y <= 1) {
			dropped++
			continue
		}
		if x == 0 {
			x = 0 // a negative zero would print as "-0" in the bundle
		}
		if y == 0 {
			y = 0
		}
		p := placement{noteID: n.ID, label: cleanLine(n.Text, maxNameRunes), x: x, y: y}
		key := ""
		// A journal of this world is imported for its Pin even when it has no
		// text, so every one of them is an entry to point at.
		if _, ok := c.journals[n.EntryID]; ok && n.EntryID != "" {
			p.entry, key = n.EntryID, "entry\x00"+n.EntryID
			// Foundry shows a Note to whoever may see what it links, and a
			// Note that names a page links that page.
			if n.PageID != "" {
				// A page the journal does not hold was deleted, and Foundry
				// then shows the Note to whoever may see the journal; or it
				// is a hidden page the import could not read (a LevelDB
				// value that is no JSON). As with a journal that is missing
				// (below) the two cannot be told apart, so with Foundry's
				// visibility kept the Note is the GM's.
				hidden, known := c.hiddenPages[pageRef{n.EntryID, n.PageID}]
				p.orphan = !known && !c.open
				p.private = hidden || p.orphan
			}
		} else if p.label != "" {
			key = "text\x00" + p.label
			// A Note that names a journal the world does not hold. Foundry
			// shows such a Note to everybody when the journal was deleted,
			// and to whoever may see the journal when it exists; and it may
			// exist, where the import did not look or could not read: a YAML
			// file, a database line over the size cap, a backup under
			// another name, a folder that was not uploaded. The converter
			// cannot tell the two apart, and the reader's count of what it
			// left out does not either: it was the condition here once, and
			// a review found a dozen ways past it. So with Foundry's
			// visibility kept the label is always the GM's, the Pin and its
			// Location both. What that costs: a Note to a journal that was
			// truly deleted, which every player saw in Foundry, comes in
			// GM-only, and the GM shares it by hand. Importing "open" keeps
			// it public, like everything else.
			p.private = n.EntryID != "" && !c.open
			p.orphan = p.private
		} else {
			dropped++ // points at nothing that was imported and says nothing
			continue
		}
		if _, dup := taken[key]; dup {
			dropped++ // a Map shows an entry once
			continue
		}
		taken[key] = struct{}{}
		places = append(places, p)
	}
	return places, dropped
}

// pins creates a kept scene's Pins, and the Location entry of each free-text
// Note among them.
//
// A Pin is GM-private when the Note is (see placement) and whenever the entry
// it points at is, on any Map: the Pin's label is the GM's wording for
// something players do not know exists. The store's player view leaves such a
// Pin out by looking at the entry; the flag says it on the Pin itself, so the
// label does not rest on that one query.
func (c *converter) pins(sm *sceneMap) []bundle.Pin {
	var out []bundle.Pin
	for _, p := range sm.places {
		ref := c.journalRef[p.entry]
		d := c.byRef[ref]
		pinSrc, pinID := externalRef(p.noteID)
		pin := bundle.Pin{
			NodeID:         ref,
			X:              p.x,
			Y:              p.y,
			GMPrivate:      p.private,
			ExternalSource: pinSrc,
			ExternalID:     pinID,
		}
		switch {
		case p.entry == "":
			nodeSrc, nodeExtID := "", ""
			if sm.scene.ID != "" && p.noteID != "" {
				nodeSrc, nodeExtID = externalRef(sm.scene.ID + ":" + p.noteID)
			}
			d = &doc{node: bundle.Node{
				ID:             c.ref("p:", sm.scene.ID+":"+p.noteID),
				Type:           kgvocab.NodeTypeLocation,
				Name:           p.label,
				GMPrivate:      sm.private || p.private,
				ExternalSource: nodeSrc,
				ExternalID:     nodeExtID,
			}}
			c.add(d)
			pin.NodeID = d.node.ID
		case d == nil:
			continue // only when the conversion was stopped half way
		case p.label != d.node.Name:
			pin.LabelOverride = p.label
		}
		pin.GMPrivate = pin.GMPrivate || d.node.GMPrivate
		out = append(out, pin)
	}
	return out
}

// imageResult is what the upload said about one image source.
type imageResult struct {
	// contentType is empty for an asset that is no picture a Map can show.
	contentType string
	found       bool
	// exhausted is true when lookup stopped because the asset scan allowance
	// or the archive's compressed-byte read allowance ran out.
	exhausted bool
	size      int64
	// encoded is the base64 text, made the first time the picture fitted the
	// budget and shared by every Map that shows it.
	encoded string
}

// lookup asks the upload for an image source, once: the answer is remembered,
// and the bytes are encoded on the spot when they fit the budget, because
// asking again would inflate them again. Past the lookup cap everything is
// simply not there.
func (c *converter) lookup(src string, budget int64) *imageResult {
	if r, ok := c.images[src]; ok {
		return r
	}
	r := &imageResult{}
	if len(c.images) < c.lim.imageLookups {
		c.images[src] = r
		c.stats.imageLookups++
		data, status := c.w.LookupAsset(src)
		switch status {
		case fvtt.AssetFound:
			r.found, r.size, r.contentType = true, int64(len(data)), sniffImage(data)
			if r.contentType != "" && r.size <= budget {
				r.encoded = base64.StdEncoding.EncodeToString(data)
			}
		case fvtt.AssetAllowanceExhausted:
			r.exhausted = true
		}
		// The reader keeps the asset it inflated last and has just let go
		// of the one before.
		c.pace.tick()
	}
	return r
}

// image resolves a background image against the upload and charges it to the
// import's image budget. It returns the content type and the base64 bytes, or
// two empty strings (and counts why) when the Map goes without.
func (c *converter) image(src string, budget *int64) (contentType, encoded string) {
	if src == "" {
		return "", ""
	}
	r := c.lookup(src, *budget)
	switch {
	case r.exhausted:
		c.n.imagesOverBudget++
		return "", ""
	case !r.found:
		c.n.imagesMissing++
		return "", ""
	case r.contentType == "":
		c.n.imagesUnsupported++
		return "", ""
	case r.encoded == "" || r.size > *budget:
		// Not encoded means it did not fit when it was first asked for, and
		// the budget only shrinks.
		c.n.imagesOverBudget++
		return "", ""
	}
	*budget -= r.size
	return r.contentType, r.encoded
}

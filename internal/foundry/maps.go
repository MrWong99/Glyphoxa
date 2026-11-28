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
// third and the bundle is held in memory next to the unpacked upload, so the
// images of a large world cannot all come along; scenes with Pins go first.
const maxImageBytes int64 = 64 << 20

// defaultGridSize is Foundry's, used when a scene carries none.
const defaultGridSize = 100

// placement is one Note that lands on its scene's Map.
type placement struct {
	// ref is the entry the Pin points at; empty for a free-text Note, whose
	// entry (named label) is made only once the scene is known to be kept.
	ref    string
	noteID string
	label  string
	x, y   float64
}

// sceneMap is one scene on its way to becoming a Map.
type sceneMap struct {
	scene   *fvtt.Scene
	private bool
	places  []placement
	dropped int
	// kept is false once the scene lost its place to the Map cap.
	kept bool

	contentType string
	image       string
	children    []bundle.Map
}

// convertScenes turns scenes into Maps, their Notes into Pins and free-text
// Notes into Location entries. It runs after the journals, because a Pin
// needs to know which entries were imported.
func (c *converter) convertScenes() []bundle.Map {
	var scenes []*sceneMap
	seen := map[string]struct{}{}
	for i := range c.w.Scenes {
		s := &c.w.Scenes[i]
		if _, dup := seen[s.ID]; dup {
			continue
		}
		seen[s.ID] = struct{}{}
		if s.Width <= 0 || s.Height <= 0 {
			c.n.scenesSkipped++
			continue
		}
		sm := &sceneMap{scene: s, private: c.private(s.Ownership, fvtt.OwnershipObserver)}
		sm.places, sm.dropped = c.place(s)
		// A scene with neither a Pin nor a picture is an empty rectangle.
		if len(sm.places) == 0 && !c.hasImage(s) {
			c.n.scenesSkipped++
			continue
		}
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
	for _, sm := range ranked {
		if total == c.lim.maps {
			c.n.scenesSkipped++
			continue
		}
		sm.kept = true
		total++
	}

	budget := c.lim.imageBytes
	for _, sm := range ranked {
		if sm.kept && len(sm.scene.Levels) > 0 {
			sm.contentType, sm.image = c.image(sm.scene.Levels[0].Src, &budget)
		}
	}
	// Refs are minted in the world's order, so the output does not depend on
	// which scenes happened to carry Pins.
	mapRef := map[*sceneMap]string{}
	for _, sm := range scenes {
		if sm.kept {
			mapRef[sm] = c.ref("s:", sm.scene.ID)
		}
	}
	for _, sm := range ranked {
		if !sm.kept {
			continue
		}
		name := cleanName(sm.scene.Name)
		for k, level := range sm.scene.Levels {
			if k == 0 {
				continue
			}
			if total == c.lim.maps {
				break
			}
			contentType, image := c.image(level.Src, &budget)
			if image == "" {
				continue // a further level is only worth a Map for its picture
			}
			levelName := cleanLine(level.Name, maxNameRunes)
			if levelName == "" {
				levelName = "Level " + strconv.Itoa(k+1)
			}
			total++
			sm.children = append(sm.children, bundle.Map{
				ID:          c.ref("s:", sm.scene.ID+":"+level.ID),
				Name:        cleanName(name + " — " + levelName),
				WidthPx:     sm.scene.Width,
				HeightPx:    sm.scene.Height,
				GMPrivate:   sm.private,
				ParentMapID: mapRef[sm],
				ContentType: contentType,
				ImageBase64: image,
			})
		}
	}

	var out []bundle.Map
	for _, sm := range scenes {
		if !sm.kept {
			continue
		}
		s := sm.scene
		m := bundle.Map{
			ID:           mapRef[sm],
			Name:         cleanName(s.Name),
			WidthPx:      s.Width,
			HeightPx:     s.Height,
			GMPrivate:    sm.private,
			AnchorNodeID: c.journalRef[s.Journal],
			ContentType:  sm.contentType,
			ImageBase64:  sm.image,
			Pins:         c.pins(sm),
		}
		c.n.pinsDropped += sm.dropped
		if len(m.Pins) > 0 && (s.Transformed || (s.GridType >= 2 && s.GridType <= 5)) {
			// Hex grids pad the canvas by their own rule and a transformed
			// background does not cover the scene rectangle; the Pins are
			// placed by the square rule regardless, close but not exact.
			c.n.pinsApproximate++
		}
		out = append(out, m)
		out = append(out, sm.children...)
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
	// squares; Note positions count from the canvas corner.
	originX := math.Ceil(s.Padding*width/g)*g - s.OffsetX
	originY := math.Ceil(s.Padding*height/g)*g - s.OffsetY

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
		if ref, ok := c.journalRef[n.EntryID]; ok && n.EntryID != "" {
			p.ref, key = ref, "ref\x00"+ref
		} else if p.label != "" {
			key = "text\x00" + p.label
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
func (c *converter) pins(sm *sceneMap) []bundle.Pin {
	var out []bundle.Pin
	for _, p := range sm.places {
		pin := bundle.Pin{NodeID: p.ref, X: p.x, Y: p.y}
		if p.ref == "" {
			d := &doc{node: bundle.Node{
				ID:        c.ref("p:", sm.scene.ID+":"+p.noteID),
				Type:      kgvocab.NodeTypeLocation,
				Name:      p.label,
				GMPrivate: sm.private,
			}}
			c.add(d)
			pin.NodeID = d.node.ID
		} else if d := c.byRef[p.ref]; d != nil && p.label != d.node.Name {
			pin.LabelOverride = p.label
		}
		out = append(out, pin)
	}
	return out
}

// hasImage reports whether a scene's first level is a picture a Map can show.
func (c *converter) hasImage(s *fvtt.Scene) bool {
	if len(s.Levels) == 0 {
		return false
	}
	data, ok := c.w.Asset(s.Levels[0].Src)
	return ok && sniffImage(data) != ""
}

// image resolves a background image against the upload and charges it to the
// import's image budget. It returns the content type and the base64 bytes, or
// two empty strings (and counts why) when the Map goes without.
func (c *converter) image(src string, budget *int64) (contentType, encoded string) {
	if src == "" {
		return "", ""
	}
	data, ok := c.w.Asset(src)
	if !ok {
		c.n.imagesMissing++
		return "", ""
	}
	contentType = sniffImage(data)
	if contentType == "" {
		c.n.imagesUnsupported++
		return "", ""
	}
	if int64(len(data)) > *budget {
		c.n.imagesOverBudget++
		return "", ""
	}
	*budget -= int64(len(data))
	return contentType, base64.StdEncoding.EncodeToString(data)
}

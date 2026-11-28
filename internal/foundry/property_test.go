package foundry_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

// gen builds random worlds from a seed. It leans on purpose toward what
// breaks an import: colliding and empty ids, dangling references, folder
// loops, control characters, oversized names and texts, notes on and off the
// map, and links to everything including the document itself.
type gen struct {
	r   *rand.Rand
	ids []string // a small pool, so references often hit and ids often collide
}

func newGen(seed uint64) *gen {
	g := &gen{r: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
	for i := range 12 {
		g.ids = append(g.ids, fmt.Sprintf("id%014d", i))
	}
	g.ids = append(g.ids, "", " ", "a:b", "a", "b:c", "x\x00", "x", "~2", "j:x", strings.Repeat("i", 300))
	return g
}

func (g *gen) pick(options ...string) string { return options[g.r.IntN(len(options))] }
func (g *gen) id() string                    { return g.ids[g.r.IntN(len(g.ids))] }
func (g *gen) chance(p float64) bool         { return g.r.Float64() < p }

func (g *gen) name() string {
	switch g.r.IntN(12) {
	case 0:
		return ""
	case 1:
		return " \t\n"
	case 2:
		return "ctl\x00\x01\x1f\x7f\u0085name"
	case 3:
		return strings.Repeat("long ", 100)
	case 4:
		return "bad \xff utf8"
	case 5:
		return "# *markup* _in_ `a` [name](http://x) | ~~s~~"
	case 6:
		return "NPCs und Orte"
	default:
		return g.pick("Phandalin", "Sildar", "The Party", "Quests", "Thieves' Guild", "Loot", "Städte", "Misc", "phandalin")
	}
}

func (g *gen) link() string {
	target := g.id()
	switch g.r.IntN(10) {
	case 0:
		return "@UUID[JournalEntry." + target + "]"
	case 1:
		return "@UUID[Actor." + target + "]{someone}"
	case 2:
		return "@JournalEntry[" + g.name() + "]"
	case 3:
		return "@Actor[" + target + "]"
	case 4:
		return "@UUID[Compendium.a.b.JournalEntry." + target + "]"
	case 5:
		return "@UUID[.pageid]{page}"
	case 6:
		return `<a class="content-link" data-uuid="JournalEntry.` + target + `">x</a>`
	case 7:
		return "@UUID[Scene." + target + "]"
	case 8:
		return "@Embed[JournalEntry." + target + " inline]"
	default:
		return "[[/r 1d20]]{roll} @Check[dex|dc:15]"
	}
}

func (g *gen) html() string {
	var b strings.Builder
	for range g.r.IntN(6) {
		switch g.r.IntN(9) {
		case 0:
			b.WriteString(`<section class="secret"><p>secret ` + g.link() + `</p></section>`)
		case 1:
			b.WriteString(`<section class="secret revealed"><p>revealed</p></section>`)
		case 2:
			b.WriteString("<h1>" + g.name() + "</h1>")
		case 3:
			b.WriteString("<ul><li>a</li><li>" + g.link() + "</li></ul>")
		case 4:
			b.WriteString("<p>" + strings.Repeat("filler text ", g.r.IntN(400)) + "</p>")
		case 5:
			b.WriteString("<p>nul\x00 and \x1b[0m and \xff</p><script>alert(1)</script>")
		case 6:
			b.WriteString(`<section class="secret">` + strings.Repeat("<p>"+strings.Repeat("s", 1500)+"</p>", g.r.IntN(70)) + `</section>`)
		case 7:
			b.WriteString("<table><tr><th>a|b</th></tr><tr><td>" + g.link() + "</td></tr></table>")
		default:
			b.WriteString("<p>See " + g.link() + " and " + g.link() + ".</p>")
		}
	}
	return b.String()
}

func (g *gen) ownership() fvtt.Ownership {
	if g.chance(0.2) {
		return fvtt.Ownership{}
	}
	o := fvtt.Ownership{Known: true, Default: g.r.IntN(7) - 2}
	if g.chance(0.3) {
		o.Users = map[string]int{"u1": 3, "u2": g.r.IntN(4)}
	}
	return o
}

func (g *gen) coord(span float64) float64 {
	switch g.r.IntN(12) {
	case 0:
		return math.NaN()
	case 1:
		return math.Inf(1)
	case 2:
		return -span
	case 3:
		return math.MaxFloat64
	default:
		// Mostly on the map: two notes must often land there together for
		// the one-pin-per-entry rule to be exercised.
		return span * (0.15 + 0.5*g.r.Float64())
	}
}

func (g *gen) world() *fvtt.World {
	w := &fvtt.World{
		Title:        g.name(),
		System:       g.pick("dnd5e", "pf2e", "", "sys\x00tem"),
		IgnoredFiles: g.r.IntN(3),
		Folders:      map[string]fvtt.Folder{},
	}
	for range g.r.IntN(30) {
		id := g.id()
		w.Folders[id] = fvtt.Folder{ID: id, Name: g.name(), Parent: g.id()}
	}
	for range g.r.IntN(14) {
		j := fvtt.Journal{ID: g.id(), Name: g.name(), Folder: g.id(), Ownership: g.ownership()}
		if g.chance(0.2) {
			j.CompendiumSource = "Compendium.x.y.JournalEntry.z"
		}
		for range g.r.IntN(5) {
			p := fvtt.Page{ID: g.id(), Name: g.name(), Type: g.pick("text", "text", "text", "image", "pdf", "video", "spell", ""), Ownership: g.ownership()}
			switch g.r.IntN(4) {
			case 0:
			case 1:
				p.Markdown = "# md\n\n" + g.link() + "\n\n- item\x00\r\n"
			default:
				p.HTML = g.html()
			}
			j.Pages = append(j.Pages, p)
		}
		w.Journals = append(w.Journals, j)
	}
	for range g.r.IntN(14) {
		a := fvtt.Actor{
			ID: g.id(), Name: g.name(), TokenName: g.name(), Folder: g.id(), Ownership: g.ownership(),
			Type: g.pick("npc", "character", "vehicle", "PC", "hero", "loot", "", "creature", "group"),
		}
		details := map[string]any{}
		switch g.r.IntN(7) {
		case 0:
			details["biography"] = map[string]any{"value": g.html(), "public": g.html()}
		case 1:
			details["biography"] = g.html()
		case 2:
			details["publicNotes"], details["privateNotes"] = g.html(), g.html()
		case 3:
			details["biography"] = []any{1, nil, "x"}
			a.System = map[string]any{"bio": g.html()}
		case 4:
			details["biography"] = map[string]any{"backstory": g.html(), "value": 12}
		case 5:
			// no biography at all
		default:
			details["privateNotes"] = g.html()
		}
		if g.chance(0.5) {
			details["alignment"] = g.name()
			details["type"] = map[string]any{"value": g.name()}
			details["blurb"] = strings.Repeat(g.name(), g.r.IntN(60))
		}
		if a.System == nil {
			a.System = map[string]any{}
		}
		if g.chance(0.9) {
			a.System["details"] = details
		} else {
			a.System["details"] = "not an object"
		}
		w.Actors = append(w.Actors, a)
	}
	for range g.r.IntN(10) {
		s := fvtt.Scene{
			ID: g.id(), Name: g.name(), Ownership: g.ownership(),
			Width: g.r.IntN(5000) - 200, Height: g.r.IntN(4000) - 200,
			Padding: g.r.Float64()*0.6 - 0.05, GridType: g.r.IntN(7), GridSize: g.r.IntN(200) - 20,
			OffsetX: g.r.Float64()*200 - 100, OffsetY: g.r.Float64()*200 - 100,
			Transformed: g.chance(0.2), Journal: g.id(), JournalPage: g.id(),
		}
		if g.chance(0.05) {
			s.Width, s.Height = math.MaxInt, math.MaxInt
		}
		if g.chance(0.05) {
			s.Padding = math.NaN()
		}
		for k := range g.r.IntN(3) {
			s.Levels = append(s.Levels, fvtt.Level{ID: g.id(), Name: g.name(), Src: fmt.Sprintf("maps/%d.png", k)})
		}
		for range g.r.IntN(12) {
			n := fvtt.Note{ID: g.id(), X: g.coord(5000), Y: g.coord(4000)}
			if g.chance(0.6) {
				n.EntryID = g.id()
			}
			if g.chance(0.6) {
				n.Text = g.name()
			}
			s.Notes = append(s.Notes, n)
		}
		w.Scenes = append(w.Scenes, s)
	}
	return w
}

// TestConvertProperties runs Convert over seeded random worlds in both
// visibility modes. Each result must be an upload error or a bundle that
// passes every importer rule (checkBundle), and converting twice must give
// the same bytes.
func TestConvertProperties(t *testing.T) {
	t.Parallel()
	const shards, perShard = 8, 20
	var converted atomic.Int64
	t.Run("seeds", func(t *testing.T) {
		for shard := range uint64(shards) {
			t.Run(fmt.Sprint(shard), func(t *testing.T) {
				t.Parallel()
				for seed := shard * perShard; seed < (shard+1)*perShard; seed++ {
					for _, vis := range []foundry.Visibility{foundry.VisibilityFoundry, foundry.VisibilityOpen} {
						if checkSeed(t, seed, vis) {
							converted.Add(1)
						}
					}
				}
			})
		}
	})
	// A generator that only ever produced empty worlds would prove nothing.
	if got := converted.Load(); got < shards*perShard {
		t.Fatalf("only %d of %d conversions produced a bundle", got, 2*shards*perShard)
	}
}

// checkSeed converts one generated world and reports whether it produced a
// bundle (an empty world is refused, which is fine).
func checkSeed(t *testing.T, seed uint64, vis foundry.Visibility) bool {
	t.Helper()
	opts := foundry.Options{Visibility: vis, FallbackName: "fallback"}
	b, notices, err := foundry.Convert(newGen(seed).world(), opts)
	if err != nil {
		if code := uploadCode(err); code != "foundry_empty" {
			t.Fatalf("seed %d %s: unexpected error %v", seed, vis, err)
		}
		return false
	}
	first := checkBundle(t, b, notices)
	if t.Failed() {
		t.Fatalf("seed %d %s: bundle breaks an importer rule", seed, vis)
	}
	for _, n := range b.Campaign.Nodes {
		if vis == foundry.VisibilityOpen && n.GMPrivate {
			t.Fatalf("seed %d: node %q private in open mode", seed, n.ID)
		}
		// The secret marker text never reaches a body, in either mode.
		if strings.Contains(n.Body, "secret ") || strings.Contains(n.Body, "ssssssss") {
			t.Fatalf("seed %d %s: secret text in the body of %q", seed, vis, n.ID)
		}
		for _, a := range n.Aspects {
			if strings.HasPrefix(a.Key, "GM notes") != a.GMPrivate {
				t.Fatalf("seed %d %s: aspect %q of %q has the wrong privacy", seed, vis, a.Key, n.ID)
			}
		}
	}
	b2, notices2, err := foundry.Convert(newGen(seed).world(), opts)
	if err != nil {
		t.Fatalf("seed %d %s: second run failed: %v", seed, vis, err)
	}
	if second, _ := json.Marshal(b2); !bytes.Equal(first, second) || fmt.Sprint(notices) != fmt.Sprint(notices2) {
		t.Fatalf("seed %d %s: conversion is not deterministic", seed, vis)
	}
	return true
}

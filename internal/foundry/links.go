package foundry

import (
	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry/htmlmd"
)

const (
	// maxEntryLinks is how many different documents one entry's text may
	// link and have an Edge to. An index page that lists a whole chapter
	// links a few hundred; a thousand is half of all the entries one import
	// takes.
	maxEntryLinks = 1000
	// maxEdges is how many Edges one import makes: ten for every entry at
	// the entry cap, where a written world has two or three. Each is a row
	// the importer inserts and a line in every graph the web app draws.
	maxEdges = 20_000
)

// A link is kept as the number of its target, four bytes, and only when the
// target is a journal or an actor of this world: nothing else can ever be an
// Edge. What a text links is the upload's to choose — `@UUID[.a]` is ten bytes
// — so the links themselves (seventy bytes and an id each) are never kept:
// twenty megabytes of them were two million, and 400 MiB on the heap.

// linkTarget is one thing a link can point at: a document by its id, or all
// the documents of a kind that share a (folded) name, for a legacy link
// written by name. Which entry that comes to is settled when the Edges are
// made (see edges), once it is known what was imported.
type linkTarget struct {
	kind string
	id   string
	name string
}

// targetKey finds a linkTarget: key is the id, or the folded name.
type targetKey struct {
	kind, key string
}

// indexTargets numbers every journal and actor of the world, by id and by
// name. It is the whole set of targets: its size is the number of documents,
// whatever the texts say.
func (c *converter) indexTargets() {
	c.targetByID, c.targetByName = map[targetKey]int32{}, map[targetKey]int32{}
	add := func(kind, id, name string) {
		if _, dup := c.targetByID[targetKey{kind, id}]; !dup {
			c.targetByID[targetKey{kind, id}] = int32(len(c.targets))
			c.targets = append(c.targets, linkTarget{kind: kind, id: id})
		}
		if name = foldName(name); name != "" {
			if _, dup := c.targetByName[targetKey{kind, name}]; !dup {
				c.targetByName[targetKey{kind, name}] = int32(len(c.targets))
				c.targets = append(c.targets, linkTarget{kind: kind, name: name})
			}
		}
	}
	for i := range c.w.Journals {
		add(kindJournal, c.w.Journals[i].ID, c.w.Journals[i].Name)
	}
	for i := range c.w.Actors {
		add(kindActor, c.w.Actors[i].ID, c.w.Actors[i].Name)
	}
	c.linkSeen = make([]int32, len(c.targets))
}

// targetOf is the number of the target a link points at, if it has one in
// this world.
func (c *converter) targetOf(l htmlmd.Link) (int32, bool) {
	if l.Compendium || (l.Kind != kindJournal && l.Kind != kindActor) {
		return 0, false
	}
	if l.ID != "" {
		h, ok := c.targetByID[targetKey{l.Kind, l.ID}]
		return h, ok
	}
	if name := foldName(l.Name); name != "" {
		h, ok := c.targetByName[targetKey{l.Kind, name}]
		return h, ok
	}
	return 0, false
}

// keep notes the links of one converted text for the draft being surveyed:
// each target once for the draft, however many pages name it, and no more
// than an entry may link. linkSeen holds, for every target, the draft that
// noted it last, so telling a repeat costs nothing and no set is built.
func (c *converter) keep(d *draft, links []htmlmd.Link) {
	for _, l := range links {
		h, ok := c.targetOf(l)
		if !ok || c.linkSeen[h] == d.seq {
			continue
		}
		c.linkSeen[h] = d.seq
		if len(d.links) >= c.lim.entryLinks {
			c.n.linksDropped++
			continue
		}
		d.links = append(d.links, h)
		c.stats.links++
	}
}

// entryOf resolves a target to the ref key of an imported entry, or "".
func (c *converter) entryOf(h int32) string {
	t := c.targets[h]
	byID, byName := c.journalRef, c.journalByName
	if t.kind == kindActor {
		byID, byName = c.actorRef, c.actorByName
	}
	if t.name != "" {
		return byName[t.name]
	}
	return byID[t.id]
}

// edges turns the links in every entry's text into mentioned_in Edges from
// the entry a link points at to the entry whose text holds it. A link to
// something that was not imported is no Edge, and neither is one that only
// GM-only text of a player-visible entry holds (see doc): an Edge has no
// privacy of its own and shows wherever both its ends do. Past the Edge cap
// the first are kept, in the order of the entries, and the rest are counted.
func (c *converter) edges() []bundle.Edge {
	var out []bundle.Edge
	for i, d := range c.docs {
		if c.stopped() {
			return nil
		}
		for _, h := range d.links {
			from := c.byRef[c.entryOf(h)]
			// from.edgeTo tells a second link to the same entry (one by id
			// and one by name, say) without a set of pairs.
			if from == nil || from == d || from.edgeTo == i+1 {
				continue
			}
			from.edgeTo = i + 1
			if len(out) >= c.lim.edges {
				c.n.linksDropped++
				continue
			}
			out = append(out, bundle.Edge{From: from.node.ID, To: d.node.ID, Type: edgeMentionedIn})
		}
	}
	return out
}

const edgeMentionedIn = "mentioned_in"

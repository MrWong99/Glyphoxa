package foundry

import (
	"strings"

	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
	"github.com/MrWong99/Glyphoxa/internal/foundry/htmlmd"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
)

// maxFolderDepth bounds the walk around folders whose parents point at each
// other; see ring. Foundry nests three or four deep, and a chain that ends is
// followed to its end whatever its length.
const maxFolderDepth = 32

// folderInfo is what a folder comes to for the documents in it: the entry
// type its chain of names suggests (the nearest folder with a telling name
// wins) and the chain as tags, outermost first.
//
// The tags are not held as a list. A folder adds at most one tag to its
// parent's, so it holds that one and points at the rest: a hundred thousand
// folders cost a hundred thousand small structs, where a list each was twenty
// strings for every one of them.
type folderInfo struct {
	typ  string
	tags *folderTag
}

// folderTag is one tag of a folder chain and the way to the tags before it.
type folderTag struct {
	tag, folded string
	outer       *folderTag
	// n is how many tags the chain has up to and including this one.
	n int
}

var noFolder = &folderInfo{typ: kgvocab.NodeTypeNote}

// tagList is the chain's tags as a list of the entry's own.
func (f *folderInfo) tagList() []string {
	if f.tags == nil {
		return nil
	}
	tags := make([]string, f.tags.n)
	for t := f.tags; t != nil; t = t.outer {
		tags[t.n-1] = t.tag
	}
	return tags
}

// folderWork is what working out one folder is charged to the work budget
// (see maxWork): its name is cleaned and split into words, each time in a
// pass over all of it. A kilobyte name, the longest the reader hands on,
// took some 7 µs, which this makes about 2 ns a unit, like prose.
func folderWork(name string) int64 {
	return htmlmd.WorkBase/8 + 4*int64(len(name))
}

// within adds one folder, by its name, inside the chain outer: the tag is the
// name on one line, cut to the tag length; a blank one, one the chain has
// already (without regard to case) and one past what an entry may carry add
// nothing.
func (c *converter) within(outer *folderInfo, name string) *folderInfo {
	c.charge(folderWork(name))
	f := &folderInfo{typ: outer.typ, tags: outer.tags}
	if typ, ok := typeOfName(name); ok {
		f.typ = typ
	}
	tag := cleanLine(name, maxTagRunes)
	n := 0
	if outer.tags != nil {
		n = outer.tags.n
	}
	if tag == "" || n == maxTagsPerNode {
		return f
	}
	folded := strings.ToLower(tag)
	for t := outer.tags; t != nil; t = t.outer {
		if t.folded == folded {
			return f
		}
	}
	f.tags = &folderTag{tag: tag, folded: folded, outer: outer.tags, n: n + 1}
	return f
}

// folder works out what a folder comes to, once for every folder of the
// world that a document's chain passes through, however many documents sit
// in it or below it: the first document pays for its whole chain, and the
// next one for the folders the two do not share. So the cost is one step for
// every folder and not one for every folder of every document's chain — two
// thousand leaf folders under thirty shared ones with kilobyte names were
// sixty thousand steps and a second and a half, for an upload under a
// megabyte, and none of it was charged. Every step is charged now (see
// folderWork), and a conversion that is out of budget or was stopped works
// out no more of them: its entries are not built either.
//
// A folder is its parent's chain and itself (see within). Parents that point
// at each other have no outermost folder to start from; see ring.
func (c *converter) folder(id string) *folderInfo {
	// Up, to the first folder that is known or the end of the chain, which
	// is a missing folder or no parent at all.
	var path []string
	outer := noFolder
	for id != "" {
		if f, ok := c.folders[id]; ok {
			if f == nil {
				// Seen on this way up and not worked out yet: the parents
				// from there on point at each other. Each folder of the ring
				// is worked out on its own; what led into the ring hangs on
				// the folder it entered at.
				at := len(path) - 1
				for path[at] != id {
					at--
				}
				for _, member := range path[at:] {
					c.folders[member] = c.ring(member)
				}
				outer, path = c.folders[id], path[:at]
			} else {
				outer = f
			}
			break
		}
		folder, ok := c.w.Folders[id]
		if !ok {
			break
		}
		c.folders[id] = nil
		path = append(path, id)
		id = folder.Parent
	}
	// And down again, each folder inside the one before.
	for i := len(path) - 1; i >= 0; i-- {
		if c.stopped() {
			// Not worked out: forgotten again, so that nothing is left
			// marked as on the way. Nothing asks for them any more.
			for _, rest := range path[:i+1] {
				delete(c.folders, rest)
			}
			return noFolder
		}
		outer = c.within(outer, c.w.Folders[path[i]].Name)
		c.folders[path[i]] = outer
	}
	return outer
}

// ring works out a folder whose parents lead back to it. There is no
// outermost folder in a ring, so each of its folders takes the walk from
// itself as its chain — nearest first, until the walk comes back to it, or
// for maxFolderDepth folders in a ring longer than that — and none depends on
// which document asked first. That is a walk for every folder of a ring and
// not one for the ring: bounded by maxFolderDepth steps each, and charged.
func (c *converter) ring(id string) *folderInfo {
	var chain []fvtt.Folder
	for at := id; len(chain) < maxFolderDepth; {
		folder := c.w.Folders[at]
		chain = append(chain, folder)
		if at = folder.Parent; at == id {
			break
		}
	}
	f := noFolder
	for i := len(chain) - 1; i >= 0 && !c.stopped(); i-- {
		f = c.within(f, chain[i].Name)
	}
	return f
}

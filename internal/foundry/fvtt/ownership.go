package fvtt

import "maps"

// When one id arrives more than once — a page listed twice in its journal, a
// journal that is in the world and also in an export next to it — one
// document is kept and the others are dropped. Which of them Foundry would
// have shown is not something an upload can tell, so the kept document
// answers for all of them: its ownership becomes the most restrictive
// reading of every copy's. The functions here define that reading. They
// never make a document more visible than any one copy had it, for any user.
//
// Two copies with the same ownership keep it as it is. Copies that differ
// are reduced to one level, the lowest any of them gives anyone — its
// default or a user's — which becomes the Default of an ownership with no
// Users. Per-user levels are given up rather than merged: a level that is
// right for every user under every copy is the one thing that cannot err
// towards showing more.
//
// What counts as a copy's lowest level:
//
//   - A document without ownership (Known false) gives OwnershipNone. An
//     export that stripped the ownership says nothing about who may see the
//     document, and nothing is read as nobody. So a public copy and a copy
//     without ownership make {Known, OwnershipNone}; only when no copy
//     carries ownership does the result stay unknown.
//   - OwnershipInherit on a journal, actor or scene, which have nothing to
//     inherit from, gives OwnershipNone.
//   - A page that inherits — OwnershipInherit, or no ownership at all,
//     which is Foundry's default for a page — gives the lowest level of the
//     journal it was listed in; so does a user entry on a page that
//     inherits. Two copies that both inherit wholly stay as they are: the
//     journal's ownership, itself merged over its copies, already governs.
//     A page that inherits next to a copy with levels of its own becomes
//     explicit, at the lower of the two.

// sameOwnership reports two identical ownership maps.
func sameOwnership(a, b Ownership) bool {
	return a.Known == b.Known && a.Default == b.Default && maps.Equal(a.Users, b.Users)
}

// lowest is the lowest level o gives anyone, with inherited standing in
// wherever o defers to a parent or says nothing.
func (o Ownership) lowest(inherited int) int {
	if !o.Known {
		return inherited
	}
	low := o.Default
	if low == OwnershipInherit {
		low = inherited
	}
	for _, level := range o.Users {
		if level == OwnershipInherit {
			level = inherited
		}
		low = min(low, level)
	}
	return low
}

// inheritsWholly reports a page ownership that leaves everything to the
// journal.
func (o Ownership) inheritsWholly() bool {
	return !o.Known || (o.Default == OwnershipInherit && len(o.Users) == 0)
}

// tightestOwnership is the ownership a journal, actor or scene carries for
// two copies of itself.
func tightestOwnership(a, b Ownership) Ownership {
	if sameOwnership(a, b) {
		return a
	}
	return Ownership{Known: true, Default: min(a.lowest(OwnershipNone), b.lowest(OwnershipNone))}
}

// parentLevel is the lowest level of the journal a page copy was listed in,
// worked out when first asked for: most pages never need it, and a journal
// can list a great many users.
type parentLevel struct {
	own   *Ownership
	done  bool
	level int
}

func (p *parentLevel) get() int {
	if !p.done {
		p.level, p.done = p.own.lowest(OwnershipNone), true
	}
	return p.level
}

// tightestPageOwnership is the ownership a page carries for two copies of
// itself, a listed under the journal aParent describes and b under bParent
// (the same pointer when it is one journal, or two with the same ownership).
func tightestPageOwnership(a Ownership, aParent *parentLevel, b Ownership, bParent *parentLevel) Ownership {
	if a.inheritsWholly() && b.inheritsWholly() {
		return a
	}
	if aParent == bParent && sameOwnership(a, b) {
		return a
	}
	return Ownership{Known: true, Default: min(a.lowest(aParent.get()), b.lowest(bParent.get()))}
}

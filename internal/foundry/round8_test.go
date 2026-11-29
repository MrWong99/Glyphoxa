package foundry_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

// levels sets a document's levels for single users, beside its default.
func levels(doc obj, users map[string]int) obj {
	ownership, _ := doc["ownership"].(obj)
	if ownership == nil {
		ownership = obj{}
		doc["ownership"] = ownership
	}
	for user, level := range users {
		ownership[user] = level
	}
	return doc
}

// TestUserBelowThresholdIsPrivate is the seventh review's H1: a document
// whose default level shows it to the players, with one user set below that
// ({"default":2,"<user>":0}), is hidden from that player in Foundry. Glyphoxa
// cannot hide an entry from one player, so with Foundry's visibility kept the
// entry is the GM's. A user who inherits (-1) has the default; a user above
// it changes nothing; importing "open" changes nothing.
func TestUserBelowThresholdIsPrivate(t *testing.T) {
	t.Parallel()
	const (
		idJ, idP, idS, idN, idC = "jOwn000000000001", "pOwn000000000001", "sOwn000000000001", "aNpc000000000001", "aPc0000000000001"
		marker                  = "GMF_one_player_less"
	)
	for name, tc := range map[string]struct {
		users map[string]int
		// private: journal, page, scene and NPC, with Foundry's visibility.
		private bool
		// pc: the player character. Two users who hold its sheet make it
		// the players' — unless a user is held explicitly below a default
		// that shows it to every player (actorPrivate).
		pc bool
	}{
		"no users":                    {nil, false, false},
		"a user above":                {map[string]int{"gm": 3}, false, false},
		"a user who inherits":         {map[string]int{"gm": 3, "ann": -1}, false, false},
		"a user at the default":       {map[string]int{"gm": 3, "ann": 2}, false, false},
		"a user at none":              {map[string]int{"gm": 3, "ann": 0}, true, true},
		"only a user at none":         {map[string]int{"ann": 0}, true, true},
		"two holders, a user at none": {map[string]int{"gm": 3, "bob": 3, "ann": 0}, true, true},
	} {
		// The page sits in a journal of its own that every player may read,
		// so only the page's users decide about it.
		pg := levels(page(idP, "Page", "<p>"+marker+"_page</p>"), tc.users)
		pg["ownership"].(obj)["default"] = fvtt.OwnershipObserver
		files := []file{
			{name: "j.json", data: jsonOf(t, levels(journal(idJ, "Journal", fvtt.OwnershipObserver, page("p1", "P", "<p>"+marker+"_journal</p>")), tc.users))},
			{name: "h.json", data: jsonOf(t, journal(idMill, "Mill", fvtt.OwnershipObserver, page("p0", "Open", "<p>Grinds flour.</p>"), pg))},
			{name: "s.json", data: jsonOf(t, levels(scene(idS, "Scene", "", fvtt.OwnershipObserver, note("n1", "", "Gate", 2000, 2000)), tc.users))},
			{name: "n.json", data: jsonOf(t, levels(actor(idN, "Npc", "npc", fvtt.OwnershipObserver, obj{"details": obj{"biography": obj{"value": "<p>" + marker + "_npc</p>"}}}), tc.users))},
			{name: "c.json", data: jsonOf(t, levels(actor(idC, "Pc", "character", fvtt.OwnershipObserver, obj{"details": obj{"biography": obj{"value": "<p>" + marker + "_pc</p>"}}}), tc.users))},
		}
		uploads := []bundle.Upload{{Filename: "world.zip", Data: zipOf(t, files...)}}
		for _, vis := range []string{"foundry", "open"} {
			b, notices, err := foundry.ConvertUpload(context.Background(), uploads, map[string]string{"visibility": vis})
			if err != nil {
				t.Fatalf("%s (%s): %v", name, vis, err)
			}
			checkBundle(t, b, notices)
			private, pc := tc.private && vis == "foundry", tc.pc && vis == "foundry"
			for ref, want := range map[string]bool{"j:" + idJ: private, "a:" + idN: private, "a:" + idC: pc} {
				if got := findNode(t, b, ref).GMPrivate; got != want {
					t.Errorf("%s (%s): %s private = %v, want %v", name, vis, ref, got, want)
				}
			}
			if got := findMap(t, b, "s:"+idS).GMPrivate; got != private {
				t.Errorf("%s (%s): the Map private = %v, want %v", name, vis, got, private)
			}
			// The page: its journal stays public, its text leaves the body.
			host := findNode(t, b, "j:"+idMill)
			if host.GMPrivate {
				t.Errorf("%s (%s): the page's journal is private", name, vis)
			}
			if got := !strings.Contains(host.Body, marker+"_page"); got != private {
				t.Errorf("%s (%s): the page's text out of the public body = %v, want %v", name, vis, got, private)
			}
			if !private {
				continue
			}
			for _, n := range b.Campaign.Nodes {
				if n.GMPrivate {
					continue
				}
				text := fmt.Sprint(n.Name, n.Body, n.Tags)
				for _, a := range n.Aspects {
					if !a.GMPrivate {
						text += a.Key + a.Value
					}
				}
				for _, kind := range []string{"_journal", "_page", "_npc"} {
					if strings.Contains(text, marker+kind) {
						t.Errorf("%s (%s): %s is public in %s", name, vis, marker+kind, n.ID)
					}
				}
			}
		}
	}
}

// TestNoteToMissingPage is the seventh review's H4, and the count the GM is
// given (H5): a Note that names a page its journal does not hold is the GM's
// with Foundry's visibility kept, like a Note to a journal that is not in the
// import, and both are counted in "foundry_notes_private".
func TestNoteToMissingPage(t *testing.T) {
	t.Parallel()
	const idS, idPriv, idCave = "sPage00000000001", "sPriv00000000001", "jCave00000000001"
	paged := func(id, entry, pageID, label string, x float64) obj {
		n := note(id, entry, label, x, 2000)
		n["pageId"] = pageID
		return n
	}
	notes := func() []obj {
		return []obj{
			paged("n1", idMill, "pHere00000000001", "Here", 2000),
			paged("n2", idCave, "pGone00000000001", "GMF_gone_page", 2100),
			note("n3", "jGone00000000001", "GMF_gone_journal", 2200, 2000),
			note("n4", "", "Gate", 2300, 2000),
		}
	}
	files := []file{
		{name: "m.json", data: jsonOf(t, journal(idMill, "Mill", fvtt.OwnershipObserver, page("pHere00000000001", "P", "<p>Grinds flour.</p>")))},
		{name: "c.json", data: jsonOf(t, journal(idCave, "Cave", fvtt.OwnershipObserver, page("pElse00000000001", "P", "<p>Drips.</p>")))},
		{name: "s.json", data: jsonOf(t, scene(idS, "Keep", "", fvtt.OwnershipObserver, notes()...))},
		// On a Map that is the GM's anyway nothing is counted.
		{name: "t.json", data: jsonOf(t, scene(idPriv, "Vault", "", fvtt.OwnershipNone, notes()...))},
	}
	uploads := []bundle.Upload{{Filename: "world.zip", Data: zipOf(t, files...)}}
	for _, vis := range []string{"foundry", "open"} {
		b, notices, err := foundry.ConvertUpload(context.Background(), uploads, map[string]string{"visibility": vis})
		if err != nil {
			t.Fatalf("%s: %v", vis, err)
		}
		checkBundle(t, b, notices)
		kept := vis == "foundry"
		want := 0
		if kept {
			want = 2
		}
		if got := noticeCount(notices, "foundry_notes_private"); got != want {
			t.Errorf("%s: foundry_notes_private = %d, want %d (notices %+v)", vis, got, want, notices)
		}
		m := findMap(t, b, "s:"+idS)
		if m.GMPrivate || len(m.Pins) != 4 {
			t.Fatalf("%s: map private = %v with %d pins", vis, m.GMPrivate, len(m.Pins))
		}
		for _, pin := range m.Pins {
			wantPin := kept && (pin.NodeID == "j:"+idCave || pin.NodeID == "p:"+idS+":n3")
			if pin.GMPrivate != wantPin {
				t.Errorf("%s: the Pin to %s private = %v, want %v", vis, pin.NodeID, pin.GMPrivate, wantPin)
			}
		}
		// The journal whose page is gone stays the players'; only the Pin is
		// the GM's.
		if findNode(t, b, "j:"+idCave).GMPrivate {
			t.Errorf("%s: the journal of the missing page is private", vis)
		}
	}
}

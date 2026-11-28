//go:build integration

package bundle_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Campaign Bundle v4 (ADR-0066) against a REAL Postgres. The fake proves the
// importer's logic; only this proves it against what actually decides a
// Character's entry — the create rule in storage.CreateCharacter, the UNIQUE
// link, the 'character'-only CHECK and the journal's composite foreign keys.

// pgNodesNamed returns the campaign's Nodes carrying name.
func pgNodesNamed(t *testing.T, st *storage.Store, campaignID uuid.UUID, name string) []storage.KGNode {
	t.Helper()
	nodes, err := st.ListNodes(context.Background(), campaignID)
	if err != nil {
		t.Fatalf("ListNodes: %v", err)
	}
	var out []storage.KGNode
	for _, n := range nodes {
		if n.Name == name {
			out = append(out, n)
		}
	}
	return out
}

// pgCharacterNamed returns the campaign's Character called name.
func pgCharacterNamed(t *testing.T, st *storage.Store, campaignID uuid.UUID, name string) storage.Character {
	t.Helper()
	chars, err := st.ListCharacters(context.Background(), campaignID)
	if err != nil {
		t.Fatalf("ListCharacters: %v", err)
	}
	for _, c := range chars {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no character %q in campaign %s", name, campaignID)
	return storage.Character{}
}

// TestPGRoundTrip_V4StandInSurvivesRealConstraints is design tests 74 and 75
// end to end: Frodo's entry holds a Player Profile, he has a Stand-in voice,
// consent is ON in the source and a Journal Entry exists. After export →
// import the destination has ONE Frodo entry — the one with the Profile — linked
// to the Character, the voice, the Journal Entry with its original time, and
// consent OFF with the reset counted.
func TestPGRoundTrip_V4StandInSurvivesRealConstraints(t *testing.T) {
	ctx := context.Background()
	src, srcCID, _ := seededCampaign(t)

	frodo := pgCharacterNamed(t, src, srcCID, "Frodo")
	if !frodo.NodeID.Valid {
		t.Fatal("seed: Frodo has no Character Node")
	}
	if _, err := src.SetCharacterProfile(ctx, srcCID, frodo.ID, "Carries more than he says.", ""); err != nil {
		t.Fatalf("SetCharacterProfile: %v", err)
	}
	voice := json.RawMessage(seamVoiceJSON(t, "elevenlabs", "frodo-voice"))
	on := true
	if _, err := src.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{
		CampaignID: srcCID, ID: frodo.ID, Voice: &voice, Consent: &on,
	}); err != nil {
		t.Fatalf("SetCharacterStandIn: %v", err)
	}
	started := time.Date(2026, 11, 20, 19, 0, 0, 0, time.UTC)
	ended := started.Add(3 * time.Hour)
	sid, err := src.ImportVoiceSession(ctx, storage.VoiceSession{
		CampaignID: srcCID, StartedAt: started, EndedAt: &ended, Status: storage.VoiceSessionEnded,
	})
	if err != nil {
		t.Fatalf("ImportVoiceSession: %v", err)
	}
	journalAt := ended.Add(5 * time.Minute)
	if inserted, err := src.RecordCharacterJournal(ctx, storage.NewCharacterJournal{
		CampaignID: srcCID, CharacterID: frodo.ID, VoiceSessionID: sid, DiscordUserID: frodo.DiscordUserID,
		WasAt: "Weathertop", Wanted: "to reach Rivendell", LastDid: "put on the Ring", CreatedAt: journalAt,
	}, nil); err != nil || !inserted {
		t.Fatalf("RecordCharacterJournal: inserted=%v err=%v", inserted, err)
	}

	b, err := bundle.Export(ctx, bundle.PGStore{Store: src}, srcCID, bundle.ExportOptions{IncludeHistory: true})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if len(b.Campaign.Characters) != 1 || b.Campaign.Characters[0].NodeID != frodo.NodeID.UUID.String() ||
		!b.Campaign.Characters[0].StandInConsent {
		t.Fatalf("exported character = %+v, want Frodo with his entry ref and consent on", b.Campaign.Characters)
	}

	dst, tid := freshTenant(t)
	res, err := bundle.Import(ctx, bundle.PGStore{Store: dst}, tid, b)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if res.Nodes != len(b.Campaign.Nodes) || res.CharacterNodes != 0 {
		t.Errorf("counts = %d nodes / %d character nodes, want %d / 0", res.Nodes, res.CharacterNodes, len(b.Campaign.Nodes))
	}
	if res.StandInConsentsReset != 1 || res.JournalEntries != 1 || res.DroppedJournalEntries != 0 {
		t.Errorf("counts = %d consents reset / %d journal / %d dropped, want 1/1/0",
			res.StandInConsentsReset, res.JournalEntries, res.DroppedJournalEntries)
	}

	nodes, err := dst.ListNodes(ctx, res.CampaignID)
	if err != nil {
		t.Fatalf("ListNodes: %v", err)
	}
	if len(nodes) != len(b.Campaign.Nodes) {
		t.Errorf("destination holds %d nodes, want the bundle's %d (no extra entry minted)", len(nodes), len(b.Campaign.Nodes))
	}
	entries := pgNodesNamed(t, dst, res.CampaignID, "Frodo")
	if len(entries) != 1 {
		t.Fatalf("entries named Frodo = %d, want exactly 1", len(entries))
	}
	got := pgCharacterNamed(t, dst, res.CampaignID, "Frodo")
	if !got.NodeID.Valid || got.NodeID.UUID != entries[0].ID || entries[0].ID == frodo.NodeID.UUID {
		t.Errorf("Frodo's link = %v, want the freshly minted entry %s", got.NodeID, entries[0].ID)
	}
	if entries[0].Body != "Carries more than he says." {
		t.Errorf("linked entry body = %q, want the Player Profile", entries[0].Body)
	}
	if got.StandInConsent || got.StandInConsentBy != "" || got.StandInConsentAt != nil || got.StandInAllowed() {
		t.Errorf("consent survived the import: %v by %q", got.StandInConsent, got.StandInConsentBy)
	}
	v, err := storage.VoiceFromJSON(got.StandInVoice)
	if err != nil || v.ProviderID != "elevenlabs" || v.VoiceID != "frodo-voice" {
		t.Errorf("stand-in voice = %+v (err %v), want elevenlabs/frodo-voice", v, err)
	}

	journal, err := dst.ListCampaignJournal(ctx, res.CampaignID)
	if err != nil {
		t.Fatalf("ListCampaignJournal: %v", err)
	}
	if len(journal) != 1 {
		t.Fatalf("journal = %+v, want one entry", journal)
	}
	j := journal[0]
	if j.CharacterID != got.ID || j.DiscordUserID != frodo.DiscordUserID || j.WasAt != "Weathertop" ||
		j.Wanted != "to reach Rivendell" || j.LastDid != "put on the Ring" ||
		!j.CreatedAt.Equal(journalAt) || !j.SessionStartedAt.Equal(started) {
		t.Errorf("journal entry = %+v, want Frodo's, created %s, session started %s", j, journalAt, started)
	}
}

// TestPGImport_DemoFixtureGetsCharacterEntries is the first half of design
// test 76: the shipped demo bundle predates v4 and names no entry, so its
// Character gets a fresh, empty, linked one — reported apart from the bundle's
// own node count.
func TestPGImport_DemoFixtureGetsCharacterEntries(t *testing.T) {
	ctx := context.Background()
	f, err := os.Open("../../scripts/testdata/demo.glyphoxa.json")
	if err != nil {
		t.Fatalf("open demo bundle: %v", err)
	}
	defer f.Close()
	b, err := bundle.Decode(f)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if b.FormatVersion >= 4 || len(b.Campaign.Characters) == 0 {
		t.Fatalf("fixture is v%d with %d characters; this test needs a pre-v4 bundle with one",
			b.FormatVersion, len(b.Campaign.Characters))
	}

	st, tid := freshTenant(t)
	res, err := bundle.Import(ctx, bundle.PGStore{Store: st}, tid, b)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if res.Nodes != len(b.Campaign.Nodes) || res.CharacterNodes != len(b.Campaign.Characters) {
		t.Errorf("counts = %d nodes / %d character nodes, want %d / %d",
			res.Nodes, res.CharacterNodes, len(b.Campaign.Nodes), len(b.Campaign.Characters))
	}
	for _, bc := range b.Campaign.Characters {
		c := pgCharacterNamed(t, st, res.CampaignID, bc.Name)
		entries := pgNodesNamed(t, st, res.CampaignID, bc.Name)
		if len(entries) != 1 || !c.NodeID.Valid || c.NodeID.UUID != entries[0].ID {
			t.Fatalf("%s: %d entries, link %v; want one fresh linked entry", bc.Name, len(entries), c.NodeID)
		}
		if e := entries[0]; e.Type != storage.KGNodeCharacter || e.Body != "" || e.GMPrivate {
			t.Errorf("%s's entry = %+v, want an empty public 'character' entry", bc.Name, e)
		}
	}
}

// TestPGImport_PreV4SameNamedEntryWithTextStaysTheOnlyOne is the second half of
// design test 76: the bundle already carries a "Kira" entry with the GM's
// prose. The import must not mint a second "Kira" beside it (two entries of a
// name block by-name proposal approval, ADR-0052) and must not turn the GM's
// prose into a Player Profile by adopting it. The Character stays unlinked.
func TestPGImport_PreV4SameNamedEntryWithTextStaysTheOnlyOne(t *testing.T) {
	ctx := context.Background()
	st, tid := freshTenant(t)
	b := &bundle.Bundle{
		FormatVersion: 3,
		Campaign: bundle.Campaign{
			Name: "Pre-v4", System: "dnd5e", Language: "en",
			Nodes: []bundle.Node{
				{ID: "n-kira", Type: "character", Name: "Kira", Body: "The GM's own notes on Kira."},
				{ID: "n-bram", Type: "character", Name: "Bram"},
			},
			Characters: []bundle.Character{
				{Name: "Kira", DiscordUserID: "211111111111111111"},
				{Name: " bram ", DiscordUserID: "222222222222222222"},
			},
		},
	}
	res, err := bundle.Import(ctx, bundle.PGStore{Store: st}, tid, b)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if res.Nodes != 2 || res.CharacterNodes != 0 {
		t.Errorf("counts = %d nodes / %d character nodes, want 2 / 0", res.Nodes, res.CharacterNodes)
	}
	nodes, err := st.ListNodes(ctx, res.CampaignID)
	if err != nil {
		t.Fatalf("ListNodes: %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("campaign holds %d nodes, want the bundle's 2", len(nodes))
	}
	kiraEntries := pgNodesNamed(t, st, res.CampaignID, "Kira")
	if len(kiraEntries) != 1 || kiraEntries[0].CharacterID.Valid || kiraEntries[0].Body != "The GM's own notes on Kira." {
		t.Errorf("Kira entries = %+v, want the GM's one, unlinked and unchanged", kiraEntries)
	}
	if kira := pgCharacterNamed(t, st, res.CampaignID, "Kira"); kira.NodeID.Valid {
		t.Errorf("Kira is linked to %s; an entry with text must not be adopted", kira.NodeID.UUID)
	}
	// The empty same-named entry (trimmed, case-insensitive) is adopted.
	bramEntries := pgNodesNamed(t, st, res.CampaignID, "Bram")
	if bram := pgCharacterNamed(t, st, res.CampaignID, " bram "); len(bramEntries) != 1 ||
		!bram.NodeID.Valid || bram.NodeID.UUID != bramEntries[0].ID {
		t.Errorf("Bram: %d entries, link %v; want the empty entry adopted", len(bramEntries), bram.NodeID)
	}
}

// TestPGImport_UnlinkableNodeRefRollsBack is design test 77 against the real
// link rules: a Character naming an entry of another type, or one another
// Character already took, fails the import as the bundle's fault — and the
// whole campaign rolls back with it.
func TestPGImport_UnlinkableNodeRefRollsBack(t *testing.T) {
	ctx := context.Background()
	st, tid := freshTenant(t)
	cases := map[string][]bundle.Character{
		"Wrong Type": {{Name: "Kira", DiscordUserID: "1", NodeID: "n-inn"}},
		"Taken Twice": {
			{Name: "Kira", DiscordUserID: "1", NodeID: "n-kira"},
			{Name: "Bram", DiscordUserID: "2", NodeID: "n-kira"},
		},
		"Unknown Ref": {{Name: "Kira", DiscordUserID: "1", NodeID: "n-ghost"}},
	}
	for name, characters := range cases {
		b := &bundle.Bundle{
			FormatVersion: bundle.FormatVersion,
			Campaign: bundle.Campaign{
				Name: name, System: "dnd5e", Language: "en",
				Nodes: []bundle.Node{
					{ID: "n-kira", Type: "character", Name: "Kira"},
					{ID: "n-inn", Type: "location", Name: "The Gilman House"},
				},
				Characters: characters,
			},
		}
		if _, err := bundle.Import(ctx, bundle.PGStore{Store: st}, tid, b); !errors.Is(err, bundle.ErrInvalidBundle) {
			t.Errorf("%s: err = %v, want ErrInvalidBundle", name, err)
		}
		if _, err := st.FindCampaignByName(ctx, tid, name); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("%s: the failed import left a campaign behind: %v", name, err)
		}
	}
}

// TestPGRoundTrip_V4TwinsShareOneEmptyEntry: two Characters of one name, the
// first linked to the (still empty) entry and the second unlinked — the state
// storage's own create rule produces. The export must import again WHATEVER
// order the two Characters are listed in (the source lists by name, then by a
// random id): the entry stays with the Character that names it. This is the
// real create rule and the real UNIQUE link, which a fake only imitates.
func TestPGRoundTrip_V4TwinsShareOneEmptyEntry(t *testing.T) {
	ctx := context.Background()
	src, srcCID, _ := seededCampaign(t)
	const first, second = "700000000000000001", "700000000000000002"
	for _, snowflake := range []string{first, second} {
		if _, err := src.CreateCharacter(ctx, storage.NewCharacter{CampaignID: srcCID, Name: "Twin", DiscordUserID: snowflake}); err != nil {
			t.Fatalf("CreateCharacter: %v", err)
		}
	}
	b, err := bundle.Export(ctx, bundle.PGStore{Store: src}, srcCID, bundle.ExportOptions{})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	var twins []int
	for i, c := range b.Campaign.Characters {
		if c.Name == "Twin" {
			twins = append(twins, i)
		}
	}
	if len(twins) != 2 {
		t.Fatalf("exported %d Twins, want 2", len(twins))
	}
	refs := 0
	for _, i := range twins {
		if b.Campaign.Characters[i].NodeID != "" {
			refs++
		}
	}
	if refs != 1 {
		t.Fatalf("seed: %d of the twins name an entry, want exactly 1 (one linked, one unlinked)", refs)
	}

	for _, order := range []string{"as exported", "swapped"} {
		t.Run(order, func(t *testing.T) {
			if order == "swapped" {
				cs := b.Campaign.Characters
				cs[twins[0]], cs[twins[1]] = cs[twins[1]], cs[twins[0]]
			}
			dst, tid := freshTenant(t)
			res, err := bundle.Import(ctx, bundle.PGStore{Store: dst}, tid, b)
			if err != nil {
				t.Fatalf("Import of the campaign's own export: %v", err)
			}
			entries := pgNodesNamed(t, dst, res.CampaignID, "Twin")
			if len(entries) != 1 {
				t.Fatalf("entries named Twin = %d, want exactly 1", len(entries))
			}
			chars, err := dst.ListCharacters(ctx, res.CampaignID)
			if err != nil {
				t.Fatalf("ListCharacters: %v", err)
			}
			for _, c := range chars {
				if c.Name != "Twin" {
					continue
				}
				// The source's linked twin is the first-created one.
				if want := c.DiscordUserID == first; c.NodeID.Valid != want {
					t.Errorf("Twin of %s linked = %v, want %v (as in the source)", c.DiscordUserID, c.NodeID.Valid, want)
				}
			}
		})
	}
}

// TestPGRoundTrip_V4JournalStaysWithItsCharacterAfterRebind: Frodo's Journal
// Entry was written while P1 played him. The GM then hands Frodo to P2 and
// gives P1 a new Character, Merry. In the source the entry is Frodo's, hidden
// from P2 by its speaker snapshot, and Merry has none. The round trip must
// keep exactly that — not hand Frodo's "where you left off" to Merry.
func TestPGRoundTrip_V4JournalStaysWithItsCharacterAfterRebind(t *testing.T) {
	ctx := context.Background()
	src, srcCID, _ := seededCampaign(t)
	frodo := pgCharacterNamed(t, src, srcCID, "Frodo")
	p1 := frodo.DiscordUserID
	const p2 = "700000000000000009"

	started := time.Date(2026, 11, 20, 19, 0, 0, 0, time.UTC)
	ended := started.Add(3 * time.Hour)
	sid, err := src.ImportVoiceSession(ctx, storage.VoiceSession{
		CampaignID: srcCID, StartedAt: started, EndedAt: &ended, Status: storage.VoiceSessionEnded,
	})
	if err != nil {
		t.Fatalf("ImportVoiceSession: %v", err)
	}
	if inserted, err := src.RecordCharacterJournal(ctx, storage.NewCharacterJournal{
		CampaignID: srcCID, CharacterID: frodo.ID, VoiceSessionID: sid, DiscordUserID: p1,
		WasAt: "Weathertop", CreatedAt: ended.Add(5 * time.Minute),
	}, nil); err != nil || !inserted {
		t.Fatalf("RecordCharacterJournal: inserted=%v err=%v", inserted, err)
	}
	if _, err := src.UpdateCharacter(ctx, storage.CharacterUpdate{
		ID: frodo.ID, CampaignID: srcCID, Name: frodo.Name, Aliases: frodo.Aliases, DiscordUserID: p2,
	}); err != nil {
		t.Fatalf("UpdateCharacter (rebind): %v", err)
	}
	if _, err := src.CreateCharacter(ctx, storage.NewCharacter{CampaignID: srcCID, Name: "Merry", DiscordUserID: p1}); err != nil {
		t.Fatalf("CreateCharacter(Merry): %v", err)
	}

	b, err := bundle.Export(ctx, bundle.PGStore{Store: src}, srcCID, bundle.ExportOptions{IncludeHistory: true})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	dst, tid := freshTenant(t)
	res, err := bundle.Import(ctx, bundle.PGStore{Store: dst}, tid, b)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if res.JournalEntries != 1 || res.DroppedJournalEntries != 0 {
		t.Errorf("journal counts = %d imported / %d dropped, want 1/0", res.JournalEntries, res.DroppedJournalEntries)
	}
	journal := func(st *storage.Store, campaignID uuid.UUID, name, speaker string) []storage.CharacterJournalEntry {
		t.Helper()
		c := pgCharacterNamed(t, st, campaignID, name)
		entries, err := st.ListCharacterJournal(ctx, campaignID, c.ID, speaker, 10)
		if err != nil {
			t.Fatalf("ListCharacterJournal(%s): %v", name, err)
		}
		return entries
	}
	// Per Character, the destination reads exactly as the source does: the GM's
	// all-snapshots read (""), and each current player's own read.
	for _, q := range []struct{ name, speaker string }{
		{"Frodo", ""}, {"Frodo", p2}, {"Merry", ""}, {"Merry", p1},
	} {
		want, got := journal(src, srcCID, q.name, q.speaker), journal(dst, res.CampaignID, q.name, q.speaker)
		if len(got) != len(want) {
			t.Errorf("%s's journal as %q: %d entries in the destination, %d in the source", q.name, q.speaker, len(got), len(want))
			continue
		}
		for i := range want {
			if got[i].WasAt != want[i].WasAt || got[i].DiscordUserID != want[i].DiscordUserID {
				t.Errorf("%s's journal as %q [%d] = (%q by %s), want (%q by %s)", q.name, q.speaker, i,
					got[i].WasAt, got[i].DiscordUserID, want[i].WasAt, want[i].DiscordUserID)
			}
		}
	}
	if got := journal(dst, res.CampaignID, "Frodo", ""); len(got) != 1 || got[0].DiscordUserID != p1 {
		t.Errorf("Frodo's journal in the destination = %+v, want the one entry with P1's snapshot", got)
	}
}

//go:build integration

package storage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestSetCharacterNode_RefusesAnAgentsEntry: an entry an Agent speaks as is an
// NPC's page and cannot become a Player Character's. The schema keeps agent_id
// to 'npc' Nodes, and the link takes 'character' entries only.
func TestSetCharacterNode_RefusesAnAgentsEntry(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	agent := seedButlerAgent(t, w.st, w.campaign)
	npc, err := w.st.CreateNode(ctx, storage.NewKGNode{CampaignID: w.campaign, Type: storage.KGNodeNPC, Name: "Old Marta"})
	if err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	if _, err := w.pool.Exec(ctx, `UPDATE kg_node SET agent_id = $2 WHERE id = $1`, npc.ID, agent); err != nil {
		t.Fatalf("link agent: %v", err)
	}
	if _, err := w.pool.Exec(ctx, `UPDATE kg_node SET node_type = 'character' WHERE id = $1`, npc.ID); err == nil {
		t.Fatal("an Agent's entry could be turned into a 'character' entry: the link rule no longer covers it")
	}
	kira := w.pc(t, "Kira", "111111111111111111")
	before := kira.NodeID

	if _, err := w.st.SetCharacterNode(ctx, w.campaign, kira.ID, valid(npc.ID)); !errors.Is(err, storage.ErrCharacterNodeUnlinkable) {
		t.Fatalf("linking an Agent's entry: err = %v, want ErrCharacterNodeUnlinkable", err)
	}
	if n := w.mustNode(t, npc.ID); n.CharacterID.Valid {
		t.Error("the refused link was written anyway")
	}
	if got := w.get(t, kira.ID).NodeID; got != before {
		t.Errorf("the Character's own entry moved from %v to %v on a refused link", before, got)
	}
}

// TestUpdateCharacter_RebindDetachesPendingJournalProposals: what the journal
// job proposed from the previous player's speech stays in the GM's queue after a
// rebind, but is no longer the Character's journal proposal — so the next
// player's journal prompt never echoes it. A reviewed proposal keeps its tag,
// and a plain rename detaches nothing.
func TestUpdateCharacter_RebindDetachesPendingJournalProposals(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	butler := seedButlerAgent(t, w.st, w.campaign)
	const first, second = "111111111111111111", "222222222222222222"
	c := w.pc(t, "Aravel", first)
	s1, s2 := w.session(t, w.campaign), w.session(t, w.campaign)
	record := func(session [16]byte, fact string) {
		t.Helper()
		if ok, err := w.st.RecordCharacterJournal(ctx, storage.NewCharacterJournal{
			CampaignID: w.campaign, CharacterID: c.ID, VoiceSessionID: session, DiscordUserID: first, Wanted: fact,
		}, []storage.JournalProposal{{AuthoringAgentID: butler, ProposedWrite: journalPayload(t, fact)}}); err != nil || !ok {
			t.Fatalf("RecordCharacterJournal = (%v, %v)", ok, err)
		}
	}
	record(s1, "Wants the map")
	record(s2, "Fears deep water")

	tagged := func() (pending, reviewed int) {
		t.Helper()
		if err := w.pool.QueryRow(ctx,
			`SELECT count(*) FILTER (WHERE status = 'pending'), count(*) FILTER (WHERE status <> 'pending')
			   FROM knowledge_proposal WHERE journal_character_id = $1`, c.ID).Scan(&pending, &reviewed); err != nil {
			t.Fatalf("count proposals: %v", err)
		}
		return pending, reviewed
	}
	all, err := w.st.ListPendingKnowledgeProposals(ctx, w.campaign)
	if err != nil || len(all) != 2 {
		t.Fatalf("ListPendingKnowledgeProposals = (%d, %v), want 2", len(all), err)
	}
	if err := w.st.RejectKnowledgeProposal(ctx, w.campaign, all[0].ID); err != nil {
		t.Fatalf("RejectKnowledgeProposal: %v", err)
	}

	if _, err := w.st.UpdateCharacter(ctx, storage.CharacterUpdate{
		ID: c.ID, CampaignID: w.campaign, Name: "Aravel the Bold", DiscordUserID: first,
	}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if p, r := tagged(); p != 1 || r != 1 {
		t.Fatalf("after a rename: %d pending / %d reviewed proposals tagged, want 1 / 1", p, r)
	}

	if _, err := w.st.UpdateCharacter(ctx, storage.CharacterUpdate{
		ID: c.ID, CampaignID: w.campaign, Name: "Aravel the Bold", DiscordUserID: second,
	}); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	if p, r := tagged(); p != 0 || r != 1 {
		t.Errorf("after a rebind: %d pending / %d reviewed proposals tagged, want 0 / 1", p, r)
	}
	left, err := w.st.ListPendingKnowledgeProposals(ctx, w.campaign)
	if err != nil || len(left) != 1 {
		t.Fatalf("pending after the rebind = (%d, %v), want the one still in the GM's queue", len(left), err)
	}
	if left[0].JournalCharacterID.Valid {
		t.Error("the previous player's pending proposal still reads as this Character's journal proposal")
	}
}

// TestActiveStandInCharacters_LeavesOutALapsedConsent: a GM-given consent lapses
// when the player gets an account. The row stays until the hosting worker
// withdraws the Stand-in, but no reader is offered it meanwhile.
func TestActiveStandInCharacters_LeavesOutALapsedConsent(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	session := w.session(t, w.campaign)
	yes := true
	const proxiedUser, ownUser = "222222222222222222", "333333333333333333"

	proxied := w.pc(t, "Borin", proxiedUser)
	if _, err := w.st.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{CampaignID: w.campaign, ID: proxied.ID, Consent: &yes}); err != nil {
		t.Fatalf("SetCharacterStandIn: %v", err)
	}
	own := w.pc(t, "Cirra", ownUser)
	w.account(t, ownUser)
	if _, err := w.st.SetOwnStandInConsent(ctx, w.campaign, ownUser, true); err != nil {
		t.Fatalf("SetOwnStandInConsent: %v", err)
	}
	for _, id := range []storage.Character{proxied, own} {
		if ok, err := w.st.ActivateSessionStandIn(ctx, w.campaign, session, id.ID); err != nil || !ok {
			t.Fatalf("ActivateSessionStandIn %s = (%v, %v)", id.Name, ok, err)
		}
	}
	if active, err := w.st.ActiveStandInCharacters(ctx, w.campaign); err != nil || len(active) != 2 {
		t.Fatalf("ActiveStandInCharacters = (%d, %v), want both", len(active), err)
	}

	w.account(t, proxiedUser) // the proxied player signs in: the GM's yes no longer counts

	active, err := w.st.ActiveStandInCharacters(ctx, w.campaign)
	if err != nil || len(active) != 1 || active[0].ID != own.ID {
		t.Errorf("ActiveStandInCharacters after the account appeared = (%v, %v), want only Cirra", active, err)
	}
	// The row is the worker's to remove; it is still there for its reconcile.
	if ids, err := w.st.SessionStandInIDs(ctx, session); err != nil || len(ids) != 2 {
		t.Errorf("SessionStandInIDs = (%v, %v), want both rows untouched", ids, err)
	}
}

// TestCharacter_PlayerIsGuestAndEntryReadable pins the two derived flags of the
// Character projection.
func TestCharacter_PlayerIsGuestAndEntryReadable(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	const player = "111111111111111111"
	gm := w.account(t, "999999999999999999")

	c := w.pc(t, "Kira", player)
	if c.PlayerIsGuest || !c.EntryReadable {
		t.Fatalf("fresh Character: guest=%v readable=%v, want (false, true)", c.PlayerIsGuest, c.EntryReadable)
	}
	w.account(t, player)
	if got := w.get(t, c.ID); !got.PlayerHasAccount || got.PlayerIsGuest {
		t.Errorf("an account that was never added under Sharing: account=%v guest=%v, want (true, false)", got.PlayerHasAccount, got.PlayerIsGuest)
	}
	other := w.otherCampaign(t)
	if _, err := w.st.AddCampaignGuest(ctx, other, player, nil, gm.ID); err != nil {
		t.Fatalf("AddCampaignGuest (other campaign): %v", err)
	}
	if w.get(t, c.ID).PlayerIsGuest {
		t.Error("a guest of ANOTHER Campaign reads as a guest of this one")
	}
	if _, err := w.st.AddCampaignGuest(ctx, w.campaign, player, nil, gm.ID); err != nil {
		t.Fatalf("AddCampaignGuest: %v", err)
	}
	if !w.get(t, c.ID).PlayerIsGuest {
		t.Error("PlayerIsGuest is false for a player added under Sharing")
	}

	if _, err := w.pool.Exec(ctx, `UPDATE kg_node SET gm_private = true WHERE id = $1`, c.NodeID.UUID); err != nil {
		t.Fatalf("make private: %v", err)
	}
	if w.get(t, c.ID).EntryReadable {
		t.Error("EntryReadable is true for a GM-only entry")
	}
	if _, err := w.st.SetCharacterNode(ctx, w.campaign, c.ID, valid(c.NodeID.UUID)); err != nil {
		t.Fatalf("SetCharacterNode: %v", err)
	}
	unlinked := w.get(t, w.rawPC(t, "Nobody", "555555555555555555"))
	if unlinked.NodeID.Valid || unlinked.EntryReadable {
		t.Errorf("unlinked Character: node=%v readable=%v, want neither", unlinked.NodeID.Valid, unlinked.EntryReadable)
	}
}

// TestDeleteJournalEntry_KeepsTheProcessedMarker: deleting an entry hides it
// from every reader but leaves the (Character, session) marker, so a retrying
// journal job neither rewrites the entry nor pays for it again.
func TestDeleteJournalEntry_KeepsTheProcessedMarker(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	const player = "111111111111111111"
	c := w.pc(t, "Aravel", player)
	s1, s2 := w.session(t, w.campaign), w.session(t, w.campaign)
	for _, s := range [][16]byte{s1, s2} {
		if ok, err := w.st.RecordCharacterJournal(ctx, storage.NewCharacterJournal{
			CampaignID: w.campaign, CharacterID: c.ID, VoiceSessionID: s, DiscordUserID: player, Wanted: "Find the map.",
		}, nil); err != nil || !ok {
			t.Fatalf("RecordCharacterJournal = (%v, %v)", ok, err)
		}
	}
	entries, err := w.st.ListCharacterJournal(ctx, w.campaign, c.ID, "", 50)
	if err != nil || len(entries) != 2 {
		t.Fatalf("ListCharacterJournal = (%d, %v), want 2", len(entries), err)
	}

	if err := w.st.DeleteOwnJournalEntry(ctx, w.campaign, player, entries[0].ID); err != nil {
		t.Fatalf("DeleteOwnJournalEntry: %v", err)
	}
	if err := w.st.DeleteCharacterJournalEntry(ctx, w.campaign, entries[1].ID); err != nil {
		t.Fatalf("DeleteCharacterJournalEntry: %v", err)
	}
	if left, err := w.st.ListCharacterJournal(ctx, w.campaign, c.ID, "", 50); err != nil || len(left) != 0 {
		t.Errorf("after the deletes a reader sees (%d, %v), want nothing", len(left), err)
	}
	for _, s := range [][16]byte{s1, s2} {
		if ok, err := w.st.CharacterJournalExists(ctx, w.campaign, c.ID, s); err != nil || !ok {
			t.Errorf("CharacterJournalExists after the delete = (%v, %v), want the marker kept", ok, err)
		}
		if ok, err := w.st.RecordCharacterJournal(ctx, storage.NewCharacterJournal{
			CampaignID: w.campaign, CharacterID: c.ID, VoiceSessionID: s, DiscordUserID: player, Wanted: "Again.",
		}, nil); err != nil || ok {
			t.Errorf("re-recording a deleted entry = (%v, %v), want nothing written", ok, err)
		}
	}
	// To a person the entry is gone, so a second delete finds nothing.
	if err := w.st.DeleteOwnJournalEntry(ctx, w.campaign, player, entries[0].ID); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("second own delete: err = %v, want ErrNotFound", err)
	}
	if err := w.st.DeleteCharacterJournalEntry(ctx, w.campaign, entries[1].ID); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("second GM delete: err = %v, want ErrNotFound", err)
	}
}

// TestRecordCharacterJournal_EntryAndProposalsShareOneTimestamp: the journal job
// tells "filed with one of this player's entries" by comparing a proposal's
// created_at with the entries' (internal/journal known()). That only works
// while both are written in one transaction with now() — pinned here against a
// real Postgres.
func TestRecordCharacterJournal_EntryAndProposalsShareOneTimestamp(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	butler := seedButlerAgent(t, w.st, w.campaign)
	const player = "111111111111111111"
	c := w.pc(t, "Aravel", player)
	if ok, err := w.st.RecordCharacterJournal(ctx, storage.NewCharacterJournal{
		CampaignID: w.campaign, CharacterID: c.ID, VoiceSessionID: w.session(t, w.campaign), DiscordUserID: player, Wanted: "Find the map.",
	}, []storage.JournalProposal{
		{AuthoringAgentID: butler, ProposedWrite: journalPayload(t, "Wants the map")},
		{AuthoringAgentID: butler, ProposedWrite: journalPayload(t, "Fears deep water")},
	}); err != nil || !ok {
		t.Fatalf("RecordCharacterJournal = (%v, %v)", ok, err)
	}
	entries, err := w.st.ListCharacterJournal(ctx, w.campaign, c.ID, player, 50)
	if err != nil || len(entries) != 1 {
		t.Fatalf("ListCharacterJournal = (%d, %v), want 1", len(entries), err)
	}
	pending, err := w.st.ListPendingKnowledgeProposals(ctx, w.campaign)
	if err != nil || len(pending) != 2 {
		t.Fatalf("ListPendingKnowledgeProposals = (%d, %v), want 2", len(pending), err)
	}
	for _, p := range pending {
		if !p.CreatedAt.Equal(entries[0].CreatedAt) {
			t.Errorf("proposal created_at = %v, entry created_at = %v: the journal job can no longer match them", p.CreatedAt, entries[0].CreatedAt)
		}
	}
}

// TestCharacterJournalFiledAt_IncludesBlankEntries: the journal job matches a
// pending proposal to the entry it was filed with by created_at. That entry may
// be all-empty (the model returned facts only) or deleted (blanked), and the
// lists a person reads leave both out — this read must not, or the player's own
// pending facts stop being named to the model. It stays scoped to one player's
// entries of one Character.
func TestCharacterJournalFiledAt_IncludesBlankEntries(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	butler := seedButlerAgent(t, w.st, w.campaign)
	const player, previous = "111111111111111111", "222222222222222222"
	c := w.pc(t, "Aravel", player)
	at := func(day int) time.Time { return time.Date(2026, 7, day, 22, 0, 0, 0, time.UTC) }
	record := func(snowflake, wanted string, createdAt time.Time, facts ...string) {
		t.Helper()
		var proposals []storage.JournalProposal
		for _, f := range facts {
			proposals = append(proposals, storage.JournalProposal{AuthoringAgentID: butler, ProposedWrite: journalPayload(t, f)})
		}
		if ok, err := w.st.RecordCharacterJournal(ctx, storage.NewCharacterJournal{
			CampaignID: w.campaign, CharacterID: c.ID, VoiceSessionID: w.session(t, w.campaign),
			DiscordUserID: snowflake, Wanted: wanted, CreatedAt: createdAt,
		}, proposals); err != nil || !ok {
			t.Fatalf("RecordCharacterJournal = (%v, %v)", ok, err)
		}
	}
	record(previous, "Sell the map.", at(1))
	record(player, "", at(2)) // facts only: the row is blank from the start
	record(player, "Find the map.", at(3))
	// The blank entry filed a proposal with now() — its own created_at.
	record(player, "", time.Time{}, "Fears deep water")

	// The player deletes the entry that had text: it is blanked too.
	readable, err := w.st.ListCharacterJournal(ctx, w.campaign, c.ID, player, 50)
	if err != nil || len(readable) != 1 {
		t.Fatalf("ListCharacterJournal = (%d, %v), want the one entry with text", len(readable), err)
	}
	if err := w.st.DeleteOwnJournalEntry(ctx, w.campaign, player, readable[0].ID); err != nil {
		t.Fatalf("DeleteOwnJournalEntry: %v", err)
	}
	if left, err := w.st.ListCharacterJournal(ctx, w.campaign, c.ID, player, 50); err != nil || len(left) != 0 {
		t.Fatalf("a reader sees (%d, %v) after the delete, want nothing", len(left), err)
	}

	got, err := w.st.CharacterJournalFiledAt(ctx, w.campaign, c.ID, player, 50)
	if err != nil || len(got) != 3 {
		t.Fatalf("CharacterJournalFiledAt = (%v, %v), want the player's 3 entries, blank ones included", got, err)
	}
	// Newest first; the previous player's entry (day 1) is not among them.
	if !got[1].Equal(at(3)) || !got[2].Equal(at(2)) || !got[0].After(at(3)) {
		t.Errorf("CharacterJournalFiledAt = %v, want [now, day 3, day 2]", got)
	}
	pending, err := w.st.ListPendingKnowledgeProposals(ctx, w.campaign)
	if err != nil || len(pending) != 1 {
		t.Fatalf("ListPendingKnowledgeProposals = (%d, %v), want 1", len(pending), err)
	}
	if !pending[0].CreatedAt.Equal(got[0]) {
		t.Errorf("proposal filed at %v, its blank entry at %v: the job could not match them", pending[0].CreatedAt, got[0])
	}

	if old, err := w.st.CharacterJournalFiledAt(ctx, w.campaign, c.ID, previous, 50); err != nil || len(old) != 1 || !old[0].Equal(at(1)) {
		t.Errorf("the previous player's filing times = (%v, %v), want only day 1", old, err)
	}
	if capped, err := w.st.CharacterJournalFiledAt(ctx, w.campaign, c.ID, player, 2); err != nil || len(capped) != 2 || !capped[1].Equal(at(3)) {
		t.Errorf("limit 2 = (%v, %v), want the two newest", capped, err)
	}
	if other, err := w.st.CharacterJournalFiledAt(ctx, w.otherCampaign(t), c.ID, player, 50); err != nil || len(other) != 0 {
		t.Errorf("in another Campaign = (%v, %v), want none", other, err)
	}
	if _, err := w.st.CharacterJournalFiledAt(ctx, w.campaign, c.ID, player, 0); err == nil {
		t.Error("limit 0 was accepted")
	}
}

//go:build integration

package storage_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// The Stand-in's reads, the live read model and the Session Journal (ADR-0066).

// TestPromptKG_PlayerProfileReachesOnlyTheStandIn pins the Profile's one way
// into a prompt: every prompt-facing KG read returns a linked entry with its
// body BLANKED, except the Stand-in's own read — and that one still never
// returns a private Aspect or a GM-private entry.
func TestPromptKG_PlayerProfileReachesOnlyTheStandIn(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	view := w.st.PromptKG()

	c := w.pc(t, "Aravel", "111111111111111111")
	if _, err := w.st.SetCharacterProfile(ctx, w.campaign, c.ID, "Secretly afraid of deep water."); err != nil {
		t.Fatalf("SetCharacterProfile: %v", err)
	}
	if err := w.st.ReplaceNodeAspects(ctx, w.campaign, c.NodeID.UUID, storage.KGNodeAspectWrite{
		Rows: []storage.NewKGNodeAspect{
			{Key: "Class", Value: "Ranger"},
			{Key: "Fate", Value: "Will be betrayed by the duke", GMPrivate: true},
		},
	}); err != nil {
		t.Fatalf("ReplaceNodeAspects: %v", err)
	}
	// An NPC who knows the Character, so the entry is in its neighbourhood.
	bart := mkNode(t, w.st, w.campaign, storage.KGNodeNPC, "Bart")
	agentID := linkAgent(t, w.st, w.campaign, bart.ID, "Bart")
	mkEdge(t, w.st, w.campaign, bart.ID, c.NodeID.UUID, storage.KGEdgeKnows)

	assertBlanked := func(op string, nodes []storage.KGNode, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		var saw bool
		for _, n := range nodes {
			if n.ID != c.NodeID.UUID {
				continue
			}
			saw = true
			if n.Body != "" {
				t.Errorf("%s returned the Player Profile %q through the prompt seam", op, n.Body)
			}
			if !n.CharacterID.Valid || n.CharacterID.UUID != c.ID {
				t.Errorf("%s: CharacterID = %+v, want %v", op, n.CharacterID, c.ID)
			}
			if len(n.Aspects) != 1 || n.Aspects[0].Key != "Class" {
				t.Errorf("%s: aspects = %+v, want the public one only", op, n.Aspects)
			}
		}
		if !saw {
			t.Errorf("%s dropped the Character's entry altogether — its name and public facts stay readable", op)
		}
	}
	facts, err := view.AgentNodeFacts(ctx, agentID)
	assertBlanked("AgentNodeFacts", facts, err)
	hits, err := view.SearchPublicNodes(ctx, w.campaign, "Aravel", 10)
	assertBlanked("SearchPublicNodes", hits, err)

	// The GM-facing reads keep the body (the wiki shows the Profile).
	gm, err := w.st.SearchNodes(ctx, w.campaign, "Aravel", 10)
	if err != nil || len(gm) != 1 || gm[0].Body == "" {
		t.Errorf("GM SearchNodes = (%+v, %v), want the entry WITH its body", gm, err)
	}

	// The Stand-in's own read: body included, public Aspects only.
	own, ok, err := view.CharacterNode(ctx, w.campaign, c.ID)
	if err != nil || !ok {
		t.Fatalf("CharacterNode = (ok=%v, %v), want the entry", ok, err)
	}
	if own.Body != "Secretly afraid of deep water." {
		t.Errorf("CharacterNode body = %q, want the Profile", own.Body)
	}
	for _, a := range own.Aspects {
		if a.GMPrivate || strings.Contains(a.Value, "duke") {
			t.Errorf("CharacterNode leaked the private aspect %q", a.Key)
		}
	}
	if len(own.Aspects) != 1 {
		t.Errorf("CharacterNode aspects = %+v, want the public one", own.Aspects)
	}
	if _, ok, err := view.CharacterNode(ctx, w.otherCampaign(t), c.ID); err != nil || ok {
		t.Errorf("CharacterNode across campaigns = (ok=%v, %v), want none", ok, err)
	}

	// A GM-private entry is not readable even by its own Stand-in.
	if _, err := w.pool.Exec(ctx, `UPDATE kg_node SET gm_private = true WHERE id = $1`, c.NodeID.UUID); err != nil {
		t.Fatalf("make private: %v", err)
	}
	if _, ok, err := view.CharacterNode(ctx, w.campaign, c.ID); err != nil || ok {
		t.Errorf("CharacterNode on a gm_private entry = (ok=%v, %v), want none", ok, err)
	}
}

// TestSearchChunksBySpeaker: the Stand-in's memory is what ITS PLAYER was part
// of — chunks carrying the snowflake — and never a chunk a Stand-in spoke in.
func TestSearchChunksBySpeaker(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	const me, them = "111111111111111111", "222222222222222222"
	session := w.session(t, w.campaign)
	chunk := func(content string, vec []float32, speakers ...string) uuid.UUID {
		t.Helper()
		id, err := w.st.InsertTranscriptChunk(ctx, storage.TranscriptChunk{
			CampaignID: w.campaign, VoiceSessionID: session, Content: content,
			SpeakerDiscordUserIDs: speakers, StartedAt: time.Date(2026, 7, 5, 18, 0, 0, 0, time.UTC),
		})
		if err != nil {
			t.Fatalf("InsertTranscriptChunk: %v", err)
		}
		if err := w.st.SetChunkEmbedding(ctx, id, vec, "test-model"); err != nil {
			t.Fatalf("SetChunkEmbedding: %v", err)
		}
		return id
	}
	mine := chunk("Aravel: I'll take the north road.", vec768(0.9, 0.1), me, them)
	chunk("Borin: Suit yourself.", vec768(1, 0), them)
	// The player is listed as a speaker, but their Stand-in spoke: excluded, so a
	// Stand-in never learns from what a Stand-in said.
	chunk("Borin: Where to?\nAravel"+storage.StandInChunkMark+"North, I think.", vec768(1, 0), me, them)

	got, err := w.st.SearchChunksBySpeaker(ctx, w.campaign, me, vec768(1, 0), 10)
	if err != nil {
		t.Fatalf("SearchChunksBySpeaker: %v", err)
	}
	if len(got) != 1 || got[0].Chunk.ID != mine {
		t.Errorf("SearchChunksBySpeaker = %d chunks, want only the player's own %v", len(got), mine)
	}
	if other, err := w.st.SearchChunksBySpeaker(ctx, w.otherCampaign(t), me, vec768(1, 0), 10); err != nil || len(other) != 0 {
		t.Errorf("SearchChunksBySpeaker in another Campaign = (%d, %v), want none", len(other), err)
	}
	// The world-context mode is untouched by the new filter.
	if all, err := w.st.SearchChunksByCampaign(ctx, w.campaign, vec768(1, 0), 10); err != nil || len(all) != 3 {
		t.Errorf("SearchChunksByCampaign = (%d, %v), want all 3", len(all), err)
	}
}

func journalPayload(t *testing.T, fact string) []byte {
	t.Helper()
	raw, err := json.Marshal(tool.ProposedWrite{
		V: kgvocab.ProposalWriteVersion, Kind: kgvocab.KindFact, Subject: "Aravel", AspectKey: "Goal", Fact: fact,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

// TestCharacterJournal: one entry per (Character, Voice Session) — a retry
// records nothing twice; reads are scoped to whose speech the entry came from;
// a player can delete only their own.
func TestCharacterJournal(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	butler := seedButlerAgent(t, w.st, w.campaign)
	const first, second = "111111111111111111", "222222222222222222"
	c := w.pc(t, "Aravel", first)
	s1, s2, s3 := w.session(t, w.campaign), w.session(t, w.campaign), w.session(t, w.campaign)
	// Make the session order unambiguous.
	for i, id := range []uuid.UUID{s1, s2, s3} {
		if _, err := w.pool.Exec(ctx, `UPDATE voice_sessions SET started_at = $2, status = 'ended' WHERE id = $1`,
			id, time.Date(2026, 7, 1+i, 18, 0, 0, 0, time.UTC)); err != nil {
			t.Fatalf("stamp session: %v", err)
		}
	}
	entry := func(session uuid.UUID, snowflake, wanted string) storage.NewCharacterJournal {
		return storage.NewCharacterJournal{
			CampaignID: w.campaign, CharacterID: c.ID, VoiceSessionID: session, DiscordUserID: snowflake,
			WasAt: "The Rusty Anchor", Wanted: wanted, LastDid: "Paid the tab.",
		}
	}

	if ok, err := w.st.CharacterJournalExists(ctx, w.campaign, c.ID, s1); err != nil || ok {
		t.Fatalf("CharacterJournalExists before = (%v, %v), want false", ok, err)
	}
	ok, err := w.st.RecordCharacterJournal(ctx, entry(s1, first, "Find the map."),
		[]storage.JournalProposal{{AuthoringAgentID: butler, ProposedWrite: journalPayload(t, "Wants the map")}})
	if err != nil || !ok {
		t.Fatalf("RecordCharacterJournal = (%v, %v), want inserted", ok, err)
	}
	if ok, err := w.st.CharacterJournalExists(ctx, w.campaign, c.ID, s1); err != nil || !ok {
		t.Errorf("CharacterJournalExists after = (%v, %v), want true", ok, err)
	}
	// The retry: no second entry, and NO second batch of proposals.
	ok, err = w.st.RecordCharacterJournal(ctx, entry(s1, first, "Something else."),
		[]storage.JournalProposal{{AuthoringAgentID: butler, ProposedWrite: journalPayload(t, "Duplicate")}})
	if err != nil || ok {
		t.Errorf("second RecordCharacterJournal = (%v, %v), want (false, nil)", ok, err)
	}
	pending, err := w.st.ListPendingKnowledgeProposals(ctx, w.campaign)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending proposals = (%d, %v), want exactly the first call's one", len(pending), err)
	}
	// Proposal list: the journal one names its Character, an Agent's own does not.
	if !pending[0].JournalCharacterID.Valid || pending[0].JournalCharacterID.UUID != c.ID || pending[0].JournalCharacterName != "Aravel" {
		t.Errorf("journal proposal = (%+v, %q), want Character %v / Aravel", pending[0].JournalCharacterID, pending[0].JournalCharacterName, c.ID)
	}
	if pending[0].AuthoringAgentID != butler {
		t.Errorf("journal proposal authored by %v, want the Butler %v", pending[0].AuthoringAgentID, butler)
	}
	agentOwn := fileProposal(t, w.st, w.campaign, butler, tool.ProposedWrite{
		V: kgvocab.ProposalWriteVersion, Kind: "node", NodeType: "note", Name: "Rumor", Body: "x",
	})
	got, err := w.st.GetPendingKnowledgeProposal(ctx, w.campaign, agentOwn)
	if err != nil || got.JournalCharacterID.Valid || got.JournalCharacterName != "" {
		t.Errorf("an Agent's own proposal = (%+v, %q, %v), want no journal Character", got.JournalCharacterID, got.JournalCharacterName, err)
	}

	// An all-empty row (the model produced nothing usable) is recorded — so the
	// retry does not spend again — but hidden from the lists.
	if ok, err := w.st.RecordCharacterJournal(ctx, storage.NewCharacterJournal{
		CampaignID: w.campaign, CharacterID: c.ID, VoiceSessionID: s2, DiscordUserID: first,
	}, nil); err != nil || !ok {
		t.Fatalf("RecordCharacterJournal (empty) = (%v, %v)", ok, err)
	}
	// The Character is rebound; the next entry is the NEW player's.
	if ok, err := w.st.RecordCharacterJournal(ctx, entry(s3, second, "Sell the map."), nil); err != nil || !ok {
		t.Fatalf("RecordCharacterJournal (second player) = (%v, %v)", ok, err)
	}

	all, err := w.st.ListCharacterJournal(ctx, w.campaign, c.ID, "", 50)
	if err != nil || len(all) != 2 {
		t.Fatalf("ListCharacterJournal (GM) = (%d, %v), want the 2 non-empty entries", len(all), err)
	}
	if all[0].VoiceSessionID != s3 || all[1].VoiceSessionID != s1 {
		t.Errorf("ListCharacterJournal order = [%v %v], want newest session first", all[0].VoiceSessionID, all[1].VoiceSessionID)
	}
	if all[1].Wanted != "Find the map." || all[1].WasAt != "The Rusty Anchor" || all[1].LastDid != "Paid the tab." ||
		all[1].DiscordUserID != first || all[1].SessionStartedAt.IsZero() || all[1].Empty() {
		t.Errorf("entry = %+v", all[1])
	}
	mine, err := w.st.ListCharacterJournal(ctx, w.campaign, c.ID, second, 50)
	if err != nil || len(mine) != 1 || mine[0].VoiceSessionID != s3 {
		t.Errorf("ListCharacterJournal for the new player = (%+v, %v), want only their own entry", mine, err)
	}
	if capped, err := w.st.ListCharacterJournal(ctx, w.campaign, c.ID, "", 1); err != nil || len(capped) != 1 {
		t.Errorf("ListCharacterJournal limit 1 = (%d, %v)", len(capped), err)
	}
	if other, err := w.st.ListCharacterJournal(ctx, w.otherCampaign(t), c.ID, "", 50); err != nil || len(other) != 0 {
		t.Errorf("ListCharacterJournal in another Campaign = (%d, %v), want none", len(other), err)
	}
	export, err := w.st.ListCampaignJournal(ctx, w.campaign)
	if err != nil || len(export) != 3 {
		t.Errorf("ListCampaignJournal = (%d, %v), want all 3 incl. the empty row", len(export), err)
	}

	// Own delete: the Character now belongs to `second`. They cannot delete the
	// previous player's entry, and the previous player — no longer bound — cannot
	// delete anything.
	if _, err := w.st.UpdateCharacter(ctx, storage.CharacterUpdate{
		ID: c.ID, CampaignID: w.campaign, Name: c.Name, Aliases: c.Aliases, DiscordUserID: second,
	}); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	oldEntry, newEntry := all[1].ID, all[0].ID
	if err := w.st.DeleteOwnJournalEntry(ctx, w.campaign, second, oldEntry); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("deleting the previous player's entry: err = %v, want ErrNotFound", err)
	}
	if err := w.st.DeleteOwnJournalEntry(ctx, w.campaign, first, oldEntry); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("an unbound player deleting their old entry: err = %v, want ErrNotFound", err)
	}
	if err := w.st.DeleteOwnJournalEntry(ctx, w.campaign, second, newEntry); err != nil {
		t.Errorf("deleting one's own entry: %v", err)
	}
	// GM delete: campaign-scoped.
	if err := w.st.DeleteCharacterJournalEntry(ctx, w.otherCampaign(t), oldEntry); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("GM delete across campaigns: err = %v, want ErrNotFound", err)
	}
	if err := w.st.DeleteCharacterJournalEntry(ctx, w.campaign, oldEntry); err != nil {
		t.Errorf("GM delete: %v", err)
	}
	if left, err := w.st.ListCharacterJournal(ctx, w.campaign, c.ID, "", 50); err != nil || len(left) != 0 {
		t.Errorf("after both deletes = (%d, %v), want none", len(left), err)
	}

	// A Character and a session from different Campaigns cannot be paired.
	foreign := w.session(t, w.otherCampaign(t))
	if _, err := w.st.RecordCharacterJournal(ctx, entry(foreign, second, "x"), nil); err == nil {
		t.Error("a journal entry for another Campaign's session was accepted")
	}
}

// TestSessionLinesForJournal: the journal job reads delivered human and Agent
// speech in order — never a Stand-in's lines, never an empty one.
func TestSessionLinesForJournal(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	session := w.session(t, w.campaign)
	at := time.Date(2026, 7, 5, 18, 0, 0, 0, time.UTC)
	for i, l := range []storage.TranscriptLine{
		{LineID: "u:2", Seq: 2, Who: "Bart", Kind: "npc", Text: "Welcome back."},
		{LineID: "u:1", Seq: 1, Who: "Aravel", Kind: "player", Text: "I open the door.", SpeakerDiscordUserID: "111111111111111111"},
		{LineID: "a:3", Seq: 3, Who: "Borin", Kind: "standin", Tag: "Stand-in", Text: "Aye."},
		{LineID: "u:4", Seq: 4, Who: "Aravel", Kind: "player", Text: "", SpeakerDiscordUserID: "111111111111111111"},
	} {
		l.VoiceSessionID, l.CampaignID, l.TS = session, w.campaign, at.Add(time.Duration(i)*time.Second)
		if err := w.st.UpsertTranscriptLine(ctx, l); err != nil {
			t.Fatalf("UpsertTranscriptLine %s: %v", l.LineID, err)
		}
	}
	lines, err := w.st.SessionLinesForJournal(ctx, w.campaign, session)
	if err != nil {
		t.Fatalf("SessionLinesForJournal: %v", err)
	}
	if len(lines) != 2 || lines[0].LineID != "u:1" || lines[1].LineID != "u:2" {
		t.Fatalf("lines = %+v, want u:1 then u:2 (no stand-in line, no empty line)", lines)
	}
	if l := lines[0]; l.Who != "Aravel" || l.Kind != "player" || l.Text != "I open the door." ||
		l.SpeakerDiscordUserID != "111111111111111111" || l.Seq != 1 || l.At.IsZero() {
		t.Errorf("line = %+v", l)
	}
	if lines[1].SpeakerDiscordUserID != "" {
		t.Errorf("an Agent line carries speaker %q, want \"\"", lines[1].SpeakerDiscordUserID)
	}
	if other, err := w.st.SessionLinesForJournal(ctx, w.otherCampaign(t), session); err != nil || len(other) != 0 {
		t.Errorf("SessionLinesForJournal with the wrong Campaign = (%d, %v), want none", len(other), err)
	}

	// The roster's "last spoke" signal is about Agents: a Stand-in line is not one.
	spoke, err := w.st.LastSpokenByAgent(ctx, w.campaign)
	if err != nil {
		t.Fatalf("LastSpokenByAgent: %v", err)
	}
	if len(spoke) != 1 || spoke[0].Who != "Bart" {
		t.Errorf("LastSpokenByAgent = %+v, want only Bart (a stand-in line is ignored)", spoke)
	}
}

// TestSessionStandInReadModel: activation is refused without valid consent, is
// idempotent, cannot pair a Character with another Campaign's session, and the
// rows go with the Character.
func TestSessionStandInReadModel(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	session := w.session(t, w.campaign)
	yes := true

	// Consent off.
	off := w.pc(t, "Aravel", "111111111111111111")
	if ok, err := w.st.ActivateSessionStandIn(ctx, w.campaign, session, off.ID); err != nil || ok {
		t.Errorf("activate without consent = (%v, %v), want (false, nil)", ok, err)
	}
	// by=gm for a player with an account.
	proxied := w.pc(t, "Borin", "222222222222222222")
	w.account(t, proxied.DiscordUserID)
	if _, err := w.st.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{
		CampaignID: w.campaign, ID: proxied.ID, Consent: &yes, ConsentBy: storage.StandInConsentByGM,
	}); err != nil {
		t.Fatalf("SetCharacterStandIn: %v", err)
	}
	if ok, err := w.st.ActivateSessionStandIn(ctx, w.campaign, session, proxied.ID); err != nil || ok {
		t.Errorf("activate on the GM's yes for a player with an account = (%v, %v), want (false, nil)", ok, err)
	}
	if ids, err := w.st.SessionStandInIDs(ctx, session); err != nil || len(ids) != 0 {
		t.Fatalf("read model after two refusals = (%v, %v), want empty", ids, err)
	}

	// Two consenting players; activation is idempotent.
	var ready []uuid.UUID
	for name, snowflake := range map[string]string{"Cirra": "333333333333333333", "Dain": "444444444444444444"} {
		c := w.pc(t, name, snowflake)
		if _, err := w.st.SetOwnStandInConsent(ctx, w.campaign, snowflake, true); err != nil {
			t.Fatalf("SetOwnStandInConsent: %v", err)
		}
		for range 2 {
			if ok, err := w.st.ActivateSessionStandIn(ctx, w.campaign, session, c.ID); err != nil || !ok {
				t.Fatalf("ActivateSessionStandIn %s = (%v, %v), want allowed", name, ok, err)
			}
		}
		ready = append(ready, c.ID)
	}
	ids, err := w.st.SessionStandInIDs(ctx, session)
	if err != nil || len(ids) != 2 {
		t.Fatalf("SessionStandInIDs = (%v, %v), want two", ids, err)
	}
	if ids[0].String() > ids[1].String() {
		t.Errorf("SessionStandInIDs not sorted: %v", ids)
	}
	active, err := w.st.ActiveStandInCharacters(ctx, w.campaign)
	if err != nil || len(active) != 2 {
		t.Fatalf("ActiveStandInCharacters = (%d, %v), want two", len(active), err)
	}
	for _, c := range active {
		if !c.StandInAllowed() || !c.NodeID.Valid {
			t.Errorf("active stand-in %q: allowed=%v node=%v, want the full Character row", c.Name, c.StandInAllowed(), c.NodeID.Valid)
		}
	}

	// Cross-campaign pairs and unknown ids are refused.
	other := w.otherCampaign(t)
	foreignSession := w.session(t, other)
	for why, call := range map[string]func() (bool, error){
		"another Campaign's session": func() (bool, error) {
			return w.st.ActivateSessionStandIn(ctx, w.campaign, foreignSession, ready[0])
		},
		"the session's Campaign, a foreign Character": func() (bool, error) {
			return w.st.ActivateSessionStandIn(ctx, other, foreignSession, ready[0])
		},
		"an unknown Character": func() (bool, error) {
			return w.st.ActivateSessionStandIn(ctx, w.campaign, session, uuid.New())
		},
	} {
		if ok, err := call(); !errors.Is(err, storage.ErrNotFound) || ok {
			t.Errorf("activate with %s = (%v, %v), want ErrNotFound", why, ok, err)
		}
	}
	if ids, err := w.st.SessionStandInIDs(ctx, foreignSession); err != nil || len(ids) != 0 {
		t.Errorf("the foreign session's read model = (%v, %v), want empty", ids, err)
	}

	// Deactivate is an idempotent delete.
	for range 2 {
		if err := w.st.DeactivateSessionStandIn(ctx, session, ready[0]); err != nil {
			t.Fatalf("DeactivateSessionStandIn: %v", err)
		}
	}
	if ids, err := w.st.SessionStandInIDs(ctx, session); err != nil || len(ids) != 1 || ids[0] != ready[1] {
		t.Errorf("after deactivating one = (%v, %v), want only %v", ids, err, ready[1])
	}
	// Deleting the Character cascades.
	if err := w.st.DeleteCharacter(ctx, w.campaign, ready[1]); err != nil {
		t.Fatalf("DeleteCharacter: %v", err)
	}
	if ids, err := w.st.SessionStandInIDs(ctx, session); err != nil || len(ids) != 0 {
		t.Errorf("after deleting the Character = (%v, %v), want empty", ids, err)
	}

	// An ended session: not activatable, and not "active" any more.
	if ok, err := w.st.ActivateSessionStandIn(ctx, w.campaign, session, ready[0]); err != nil || !ok {
		t.Fatalf("re-activate = (%v, %v)", ok, err)
	}
	if _, err := w.st.CloseVoiceSession(ctx, session, storage.VoiceSessionEnded, 0, nil); err != nil {
		t.Fatalf("CloseVoiceSession: %v", err)
	}
	if active, err := w.st.ActiveStandInCharacters(ctx, w.campaign); err != nil || len(active) != 0 {
		t.Errorf("ActiveStandInCharacters for an ended session = (%d, %v), want none", len(active), err)
	}
	if ok, err := w.st.ActivateSessionStandIn(ctx, w.campaign, session, ready[0]); !errors.Is(err, storage.ErrNotFound) || ok {
		t.Errorf("activate in an ended session = (%v, %v), want ErrNotFound", ok, err)
	}
	if err := w.st.ClearSessionStandIns(ctx, session); err != nil {
		t.Fatalf("ClearSessionStandIns: %v", err)
	}
	if ids, err := w.st.SessionStandInIDs(ctx, session); err != nil || len(ids) != 0 {
		t.Errorf("after ClearSessionStandIns = (%v, %v), want empty", ids, err)
	}
}

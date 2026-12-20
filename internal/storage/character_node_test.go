//go:build integration

package storage_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// Player Characters and their wiki entry (ADR-0066): the Character Node link,
// the Player Profile that lives in its body, and Stand-in Consent.

// pcWorld is the fixture: one Campaign and the store.
type pcWorld struct {
	st       *storage.Store
	pool     *pgxpool.Pool
	tenant   uuid.UUID
	campaign uuid.UUID
}

func newPCWorld(t *testing.T) pcWorld {
	t.Helper()
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	return pcWorld{st: storage.New(pool), pool: pool, tenant: tenantID, campaign: campaignID}
}

// pc creates a Character through the real write path and reads it back.
func (w pcWorld) pc(t *testing.T, name, snowflake string, aliases ...string) storage.Character {
	t.Helper()
	ctx := context.Background()
	id, err := w.st.CreateCharacter(ctx, storage.NewCharacter{
		CampaignID: w.campaign, Name: name, Aliases: aliases, DiscordUserID: snowflake,
	})
	if err != nil {
		t.Fatalf("CreateCharacter %q: %v", name, err)
	}
	return w.get(t, id)
}

func (w pcWorld) get(t *testing.T, id uuid.UUID) storage.Character {
	t.Helper()
	c, err := w.st.GetCharacter(context.Background(), w.campaign, id)
	if err != nil {
		t.Fatalf("GetCharacter %s: %v", id, err)
	}
	return c
}

// rawPC inserts a Character row directly, so NO wiki entry is made for it.
func (w pcWorld) rawPC(t *testing.T, name, snowflake string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := w.pool.QueryRow(context.Background(),
		`INSERT INTO character (campaign_id, name, discord_user_id) VALUES ($1, $2, $3) RETURNING id`,
		w.campaign, name, snowflake).Scan(&id); err != nil {
		t.Fatalf("insert character %q: %v", name, err)
	}
	return id
}

// account gives the snowflake a users row ("the player has an account").
func (w pcWorld) account(t *testing.T, snowflake string) storage.User {
	t.Helper()
	u, err := w.st.UpsertUser(context.Background(), storage.UpsertUserParams{DiscordUserID: snowflake, Name: "player-" + snowflake})
	if err != nil {
		t.Fatalf("UpsertUser %s: %v", snowflake, err)
	}
	return u
}

// rested backdates the Character past the own-save interval.
func (w pcWorld) rested(t *testing.T, id uuid.UUID) {
	t.Helper()
	if _, err := w.pool.Exec(context.Background(),
		`UPDATE character SET updated_at = now() - interval '1 hour' WHERE id = $1`, id); err != nil {
		t.Fatalf("backdate character: %v", err)
	}
}

// nodeRow is what the tests read straight off kg_node.
type nodeRow struct {
	Name, Body, Type string
	Private          bool
	CharacterID      uuid.NullUUID
	Embedded         bool
}

// node reads a Node, ok=false when it no longer exists.
func (w pcWorld) node(t *testing.T, id uuid.UUID) (nodeRow, bool) {
	t.Helper()
	var n nodeRow
	err := w.pool.QueryRow(context.Background(),
		`SELECT name, body, node_type::text, gm_private, character_id, embedding_model <> ''
		   FROM kg_node WHERE id = $1`, id).
		Scan(&n.Name, &n.Body, &n.Type, &n.Private, &n.CharacterID, &n.Embedded)
	if errors.Is(err, pgx.ErrNoRows) {
		return nodeRow{}, false
	}
	if err != nil {
		t.Fatalf("read node %s: %v", id, err)
	}
	return n, true
}

func (w pcWorld) mustNode(t *testing.T, id uuid.UUID) nodeRow {
	t.Helper()
	n, ok := w.node(t, id)
	if !ok {
		t.Fatalf("node %s is gone", id)
	}
	return n
}

// embedded marks a Node as embedded, so a test can tell a reset from a no-op.
func (w pcWorld) embedded(t *testing.T, id uuid.UUID) {
	t.Helper()
	if _, err := w.pool.Exec(context.Background(),
		`UPDATE kg_node SET embedding_model = 'test-model' WHERE id = $1`, id); err != nil {
		t.Fatalf("stamp embedding: %v", err)
	}
}

func (w pcWorld) namedNodes(t *testing.T, name string) int {
	t.Helper()
	var n int
	if err := w.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM kg_node WHERE campaign_id = $1 AND lower(btrim(name)) = lower(btrim($2))`,
		w.campaign, name).Scan(&n); err != nil {
		t.Fatalf("count nodes named %q: %v", name, err)
	}
	return n
}

func (w pcWorld) session(t *testing.T, campaignID uuid.UUID) uuid.UUID {
	t.Helper()
	vs, err := w.st.CreateVoiceSession(context.Background(), campaignID)
	if err != nil {
		t.Fatalf("CreateVoiceSession: %v", err)
	}
	return vs.ID
}

func (w pcWorld) otherCampaign(t *testing.T) uuid.UUID {
	t.Helper()
	return insertCampaign(t, w.st, w.tenant, "Other Table")
}

func valid(id uuid.UUID) uuid.NullUUID { return uuid.NullUUID{UUID: id, Valid: true} }

// TestCreateCharacter_MakesOrLinksTheEntry: a new Character gets its wiki entry
// in the same transaction; a given NodeID links exactly that Node instead; and a
// Node that cannot be linked refuses the whole create.
func TestCreateCharacter_MakesOrLinksTheEntry(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()

	c := w.pc(t, "Aravel", "111111111111111111")
	if !c.NodeID.Valid {
		t.Fatal("a new Character has no wiki entry")
	}
	n := w.mustNode(t, c.NodeID.UUID)
	if n.Type != "character" || n.Name != "Aravel" || n.Body != "" || n.Private {
		t.Errorf("entry = %+v, want an empty public 'character' entry named Aravel", n)
	}
	if !n.CharacterID.Valid || n.CharacterID.UUID != c.ID {
		t.Errorf("entry character_id = %+v, want %v", n.CharacterID, c.ID)
	}
	if c.StandInConsent || c.StandInConsentBy != "" || c.StandInConsentAt != nil {
		t.Errorf("a new Character carries consent: %+v", c)
	}

	// A given Node is linked as-is, whatever it is called, and nothing is created.
	given := mkNode(t, w.st, w.campaign, storage.KGNodeCharacter, "The Grey Ranger")
	id, err := w.st.CreateCharacter(ctx, storage.NewCharacter{
		CampaignID: w.campaign, Name: "Borin", DiscordUserID: "222222222222222222", NodeID: valid(given.ID),
	})
	if err != nil {
		t.Fatalf("CreateCharacter with NodeID: %v", err)
	}
	if got := w.get(t, id); !got.NodeID.Valid || got.NodeID.UUID != given.ID {
		t.Errorf("NodeID = %+v, want the given Node %v", got.NodeID, given.ID)
	}
	if n := w.namedNodes(t, "Borin"); n != 0 {
		t.Errorf("%d Nodes named Borin were created beside the given link, want 0", n)
	}

	other := w.otherCampaign(t)
	refused := []struct {
		why    string
		nodeID uuid.UUID
	}{
		{"a non-character Node", mkNode(t, w.st, w.campaign, storage.KGNodeNPC, "Bart").ID},
		{"an already-linked Node", given.ID},
		{"a Node of another Campaign", mkNode(t, w.st, other, storage.KGNodeCharacter, "Elsewhere").ID},
	}
	for i, tc := range refused {
		_, err := w.st.CreateCharacter(ctx, storage.NewCharacter{
			CampaignID: w.campaign, Name: "Refused", DiscordUserID: fmt.Sprintf("33333333333333333%d", i), NodeID: valid(tc.nodeID),
		})
		if !errors.Is(err, storage.ErrCharacterNodeUnlinkable) {
			t.Errorf("CreateCharacter linking %s: err = %v, want ErrCharacterNodeUnlinkable", tc.why, err)
		}
	}
	list, err := w.st.ListCharacters(ctx, w.campaign)
	if err != nil {
		t.Fatalf("ListCharacters: %v", err)
	}
	if len(list) != 2 {
		t.Errorf("%d Characters after three refused creates, want 2 (a refused link leaves no row)", len(list))
	}
}

// TestEnsureCharacterNode covers the three branches — create, adopt, leave
// unlinked — and that a Character created beside a same-named entry does not
// make that name ambiguous for the by-name proposal resolution.
func TestEnsureCharacterNode(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()

	// None of that name: a fresh entry, and the call is idempotent.
	a := w.rawPC(t, "Aravel", "111111111111111111")
	first, err := w.st.EnsureCharacterNode(ctx, w.campaign, a)
	if err != nil || !first.Valid {
		t.Fatalf("EnsureCharacterNode (none) = (%+v, %v), want a new Node", first, err)
	}
	again, err := w.st.EnsureCharacterNode(ctx, w.campaign, a)
	if err != nil || again != first {
		t.Fatalf("EnsureCharacterNode (already linked) = (%+v, %v), want %+v", again, err, first)
	}
	if n := w.namedNodes(t, "Aravel"); n != 1 {
		t.Errorf("%d Nodes named Aravel, want 1", n)
	}

	// Exactly one empty unlinked 'character' entry: adopted.
	empty := mkNode(t, w.st, w.campaign, storage.KGNodeCharacter, "borin")
	b := w.rawPC(t, " Borin", "222222222222222222")
	got, err := w.st.EnsureCharacterNode(ctx, w.campaign, b)
	if err != nil || !got.Valid || got.UUID != empty.ID {
		t.Fatalf("EnsureCharacterNode (adopt) = (%+v, %v), want the empty entry %v", got, err, empty.ID)
	}

	// Anything else: left unlinked, without an error and without a duplicate.
	if _, err := w.st.CreateNode(ctx, storage.NewKGNode{
		CampaignID: w.campaign, Type: storage.KGNodeCharacter, Name: "Cirra", Body: "GM notes.",
	}); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	mkNode(t, w.st, w.campaign, storage.KGNodeLocation, "Dain")
	for name, snowflake := range map[string]string{"Cirra": "333333333333333333", "Dain": "444444444444444444"} {
		id := w.rawPC(t, name, snowflake)
		got, err := w.st.EnsureCharacterNode(ctx, w.campaign, id)
		if err != nil || got.Valid {
			t.Errorf("EnsureCharacterNode (%s, name taken) = (%+v, %v), want unlinked and no error", name, got, err)
		}
		if n := w.namedNodes(t, name); n != 1 {
			t.Errorf("%d Nodes named %s, want 1 (never a blind duplicate)", n, name)
		}
	}

	// A Character in another Campaign is not found here.
	if _, err := w.st.EnsureCharacterNode(ctx, w.otherCampaign(t), a); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("EnsureCharacterNode across campaigns: err = %v, want ErrNotFound", err)
	}

	// The by-name resolution an approval uses still finds exactly ONE "Eryn"
	// after a Character of that name is created beside the GM's entry.
	eryn, err := w.st.CreateNode(ctx, storage.NewKGNode{
		CampaignID: w.campaign, Type: storage.KGNodeCharacter, Name: "Eryn", Body: "A ranger of the north.",
	})
	if err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	if c := w.pc(t, "Eryn", "555555555555555555"); c.NodeID.Valid {
		t.Errorf("Eryn was linked to %v, want unlinked (the entry carries text)", c.NodeID.UUID)
	}
	proposal := fileProposal(t, w.st, w.campaign, seedButlerAgent(t, w.st, w.campaign), tool.ProposedWrite{
		V: kgvocab.ProposalWriteVersion, Kind: kgvocab.KindFact, Subject: "Eryn", AspectKey: "Origin", Fact: "Born in Hillfar",
	})
	if err := w.st.ApproveKnowledgeProposal(ctx, w.campaign, proposal); err != nil {
		t.Fatalf("approving a fact about Eryn: %v (the name must still resolve to one entry)", err)
	}
	aspects, err := w.st.ListNodeAspects(ctx, w.campaign, eryn.ID)
	if err != nil || len(aspects) != 1 {
		t.Errorf("Eryn's entry has %d aspects (err %v), want the approved fact", len(aspects), err)
	}
}

// TestSetCharacterNode is the GM relink: the link moves, a pristine previous
// entry is cleaned up and one with content is kept, and "create entry" refuses
// when the name is taken.
func TestSetCharacterNode(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()

	c := w.pc(t, "Aravel", "111111111111111111")
	auto := c.NodeID.UUID

	// Link another entry: the pristine auto-created one is deleted.
	target := mkNode(t, w.st, w.campaign, storage.KGNodeCharacter, "Aravel of the Vale")
	got, err := w.st.SetCharacterNode(ctx, w.campaign, c.ID, valid(target.ID))
	if err != nil {
		t.Fatalf("SetCharacterNode: %v", err)
	}
	if !got.NodeID.Valid || got.NodeID.UUID != target.ID {
		t.Errorf("NodeID = %+v, want %v", got.NodeID, target.ID)
	}
	if _, ok := w.node(t, auto); ok {
		t.Error("the pristine previous entry was kept, want it deleted")
	}

	// Give the linked entry content, then move the link again: it is kept, unlinked.
	if _, err := w.st.SetCharacterProfile(ctx, w.campaign, c.ID, "Quiet, watchful.", ""); err != nil {
		t.Fatalf("SetCharacterProfile: %v", err)
	}
	second := mkNode(t, w.st, w.campaign, storage.KGNodeCharacter, "Aravel the Second")
	if _, err := w.st.SetCharacterNode(ctx, w.campaign, c.ID, valid(second.ID)); err != nil {
		t.Fatalf("SetCharacterNode (second): %v", err)
	}
	kept, ok := w.node(t, target.ID)
	if !ok {
		t.Fatal("a previous entry with content was deleted")
	}
	if kept.CharacterID.Valid {
		t.Error("the previous entry is still linked")
	}

	// Refusals.
	for name, nodeID := range map[string]uuid.UUID{
		"a non-character Node": mkNode(t, w.st, w.campaign, storage.KGNodeLocation, "Vale").ID,
		"another Character's":  w.pc(t, "Borin", "222222222222222222").NodeID.UUID,
	} {
		if _, err := w.st.SetCharacterNode(ctx, w.campaign, c.ID, valid(nodeID)); !errors.Is(err, storage.ErrCharacterNodeUnlinkable) {
			t.Errorf("linking %s: err = %v, want ErrCharacterNodeUnlinkable", name, err)
		}
	}
	if _, err := w.st.SetCharacterNode(ctx, w.campaign, c.ID, valid(uuid.New())); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("linking a missing Node: err = %v, want ErrNotFound", err)
	}
	if _, err := w.st.SetCharacterNode(ctx, w.campaign, uuid.New(), valid(second.ID)); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("a missing Character: err = %v, want ErrNotFound", err)
	}
	if got := w.get(t, c.ID); !got.NodeID.Valid || got.NodeID.UUID != second.ID {
		t.Errorf("a refused relink moved the link: %+v", got.NodeID)
	}

	// "Create entry" ("" on the wire): refused while the name is taken, made
	// once it is free.
	if _, err := w.st.CreateNode(ctx, storage.NewKGNode{
		CampaignID: w.campaign, Type: storage.KGNodeCharacter, Name: "Cirra", Body: "GM notes.",
	}); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	unlinked := w.pc(t, "Cirra", "333333333333333333")
	if unlinked.NodeID.Valid {
		t.Fatal("Cirra should start unlinked")
	}
	if _, err := w.st.SetCharacterNode(ctx, w.campaign, unlinked.ID, uuid.NullUUID{}); !errors.Is(err, storage.ErrCharacterEntryNameTaken) {
		t.Errorf("create entry with the name taken: err = %v, want ErrCharacterEntryNameTaken", err)
	}
	free := w.rawPC(t, "Dain", "444444444444444444")
	made, err := w.st.SetCharacterNode(ctx, w.campaign, free, uuid.NullUUID{})
	if err != nil || !made.NodeID.Valid {
		t.Errorf("create entry with the name free = (%+v, %v), want a linked entry", made.NodeID, err)
	}
}

// TestUpdateCharacter_RenameAndRebind: the entry's name follows a rename only
// while it still matched and the new name is free; a rebind to another player
// resets consent and takes the Stand-in out of every live session.
func TestUpdateCharacter_RenameAndRebind(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	save := func(c storage.Character, name, snowflake string) storage.Character {
		t.Helper()
		got, err := w.st.UpdateCharacter(ctx, storage.CharacterUpdate{
			ID: c.ID, CampaignID: w.campaign, Name: name, Aliases: c.Aliases, DiscordUserID: snowflake,
		})
		if err != nil {
			t.Fatalf("UpdateCharacter %q: %v", name, err)
		}
		return got
	}

	c := w.pc(t, "Aravel", "111111111111111111", "Ara")
	w.embedded(t, c.NodeID.UUID)
	c = save(c, "Aravel Windrunner", c.DiscordUserID)
	if !c.NodeID.Valid {
		t.Fatal("UpdateCharacter dropped the link")
	}
	if n := w.mustNode(t, c.NodeID.UUID); n.Name != "Aravel Windrunner" || n.Embedded {
		t.Errorf("entry after rename = %+v, want the new name and a reset embedding", n)
	}

	// The new name is taken by another entry: the follow stops, the save succeeds.
	mkNode(t, w.st, w.campaign, storage.KGNodeLocation, "Stormhold")
	c = save(c, "Stormhold", c.DiscordUserID)
	if n := w.mustNode(t, c.NodeID.UUID); n.Name != "Aravel Windrunner" {
		t.Errorf("entry name = %q, want it left alone (the new name is taken)", n.Name)
	}
	// Names have now diverged: a later rename no longer follows either.
	c = save(c, "Aravel the Free", c.DiscordUserID)
	if n := w.mustNode(t, c.NodeID.UUID); n.Name != "Aravel Windrunner" {
		t.Errorf("entry name = %q, want it left alone (names had diverged)", n.Name)
	}

	// Rebind.
	if _, err := w.st.SetOwnStandInConsent(ctx, w.campaign, c.DiscordUserID, true); err != nil {
		t.Fatalf("SetOwnStandInConsent: %v", err)
	}
	session := w.session(t, w.campaign)
	if ok, err := w.st.ActivateSessionStandIn(ctx, w.campaign, session, c.ID); err != nil || !ok {
		t.Fatalf("ActivateSessionStandIn = (%v, %v), want allowed", ok, err)
	}
	// An unrelated save keeps both.
	c = save(c, "Aravel the Free", c.DiscordUserID)
	if !c.StandInConsent || c.StandInConsentBy != storage.StandInConsentByPlayer {
		t.Errorf("a save without a rebind changed consent: %+v", c)
	}
	c = save(c, "Aravel the Free", "999999999999999999")
	if c.StandInConsent || c.StandInConsentBy != "" || c.StandInConsentAt != nil {
		t.Errorf("after a rebind consent = (%v, %q, %v), want it reset", c.StandInConsent, c.StandInConsentBy, c.StandInConsentAt)
	}
	ids, err := w.st.SessionStandInIDs(ctx, session)
	if err != nil || len(ids) != 0 {
		t.Errorf("SessionStandInIDs after a rebind = (%v, %v), want none", ids, err)
	}
}

// TestUpdateOwnCharacter is the player's own save: name, aliases and Profile,
// and nothing else.
func TestUpdateOwnCharacter(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	const me = "111111111111111111"

	c := w.pc(t, "Aravel", me, "Ara")
	if err := w.st.ReplaceNodeAspects(ctx, w.campaign, c.NodeID.UUID, storage.KGNodeAspectWrite{
		Rows: []storage.NewKGNodeAspect{{Key: "Class", Value: "Ranger"}},
	}); err != nil {
		t.Fatalf("ReplaceNodeAspects: %v", err)
	}
	if _, err := w.pool.Exec(ctx, `UPDATE kg_node SET gm_private = true WHERE id = $1`, c.NodeID.UUID); err != nil {
		t.Fatalf("make entry private: %v", err)
	}
	voice := json.RawMessage(`{"voice_id":"v1"}`)
	if _, err := w.st.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{
		CampaignID: w.campaign, ID: c.ID, Voice: &voice,
	}); err != nil {
		t.Fatalf("SetCharacterStandIn: %v", err)
	}
	if _, err := w.st.SetOwnStandInConsent(ctx, w.campaign, me, true); err != nil {
		t.Fatalf("SetOwnStandInConsent: %v", err)
	}
	own := func(name, profile string, aliases ...string) (storage.Character, error) {
		return w.st.UpdateOwnCharacter(ctx, storage.OwnCharacterUpdate{
			CampaignID: w.campaign, DiscordUserID: me, Name: name, Aliases: aliases, Profile: profile,
		})
	}

	// Straight after any save the next one is refused.
	if _, err := own("Aravel", "Too soon."); !errors.Is(err, storage.ErrTooSoon) {
		t.Fatalf("a save right after the last: err = %v, want ErrTooSoon", err)
	}

	w.rested(t, c.ID)
	w.embedded(t, c.NodeID.UUID)
	got, err := own("Aravel Windrunner", "Quiet, watchful, loyal to the Vale.", "Ara", "Windrunner")
	if err != nil {
		t.Fatalf("UpdateOwnCharacter: %v", err)
	}
	if got.Name != "Aravel Windrunner" || len(got.Aliases) != 2 || got.Aliases[1] != "Windrunner" {
		t.Errorf("saved name/aliases = (%q, %v)", got.Name, got.Aliases)
	}
	n := w.mustNode(t, c.NodeID.UUID)
	if n.Body != "Quiet, watchful, loyal to the Vale." || n.Name != "Aravel Windrunner" || n.Embedded {
		t.Errorf("entry = %+v, want the Profile as its body, the new name, and a reset embedding", n)
	}
	// What the own path must NEVER write.
	if got.DiscordUserID != me {
		t.Errorf("discord_user_id = %q, want it untouched", got.DiscordUserID)
	}
	if !got.StandInConsent || got.StandInConsentBy != storage.StandInConsentByPlayer || string(got.StandInVoice) == "{}" {
		t.Errorf("stand-in fields changed: consent=%v by=%q voice=%s", got.StandInConsent, got.StandInConsentBy, got.StandInVoice)
	}
	if !n.Private {
		t.Error("the own save made a GM-private entry public")
	}
	if aspects, err := w.st.ListNodeAspects(ctx, w.campaign, c.NodeID.UUID); err != nil || len(aspects) != 1 || aspects[0].Value != "Ranger" {
		t.Errorf("aspects after the own save = (%+v, %v), want them untouched", aspects, err)
	}
	// And inside the interval the second save is refused again.
	if _, err := own("Aravel Windrunner", "Again."); !errors.Is(err, storage.ErrTooSoon) {
		t.Errorf("second save inside the interval: err = %v, want ErrTooSoon", err)
	}

	// An unchanged Profile does not send the entry back to the embed queue.
	w.rested(t, c.ID)
	w.embedded(t, c.NodeID.UUID)
	if _, err := own("Aravel Windrunner", "Quiet, watchful, loyal to the Vale.", "Ara", "Windrunner"); err != nil {
		t.Fatalf("UpdateOwnCharacter (unchanged): %v", err)
	}
	if n := w.mustNode(t, c.NodeID.UUID); !n.Embedded {
		t.Error("an unchanged Profile reset the embedding")
	}

	// Collisions: a player cannot take a name Address Detection or the wiki
	// already gives to someone else.
	if _, err := w.st.CreateAgent(ctx, storage.NewAgent{
		CampaignID: w.campaign, Role: storage.AgentRoleCharacter, Name: "Bart", Aliases: []string{"the Innkeeper"},
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	w.pc(t, "Borin", "222222222222222222", "Stonefist")
	mkNode(t, w.st, w.campaign, storage.KGNodeLocation, "Stormhold")
	taken := []struct {
		why, name string
		aliases   []string
	}{
		{"an Agent's name", " bart ", nil},
		{"an Agent's alias", "The Innkeeper", nil},
		{"an Agent's name as an alias", "Aravel Windrunner", []string{"BART"}},
		{"another Character's name", "borin", nil},
		{"another Character's alias", "Aravel Windrunner", []string{"stonefist"}},
		{"another entry's name", "Stormhold", nil},
	}
	for _, tc := range taken {
		w.rested(t, c.ID)
		if _, err := own(tc.name, "", tc.aliases...); !errors.Is(err, storage.ErrCharacterNameTaken) {
			t.Errorf("taking %s: err = %v, want ErrCharacterNameTaken", tc.why, err)
		}
	}
	if got := w.get(t, c.ID); got.Name != "Aravel Windrunner" {
		t.Errorf("a refused save changed the name to %q", got.Name)
	}
	if n := w.mustNode(t, c.NodeID.UUID); n.Body != "Quiet, watchful, loyal to the Vale." {
		t.Errorf("a refused save changed the Profile to %q", n.Body)
	}
	// An entry's name is only off-limits as the NAME; as an alias it is fine.
	w.rested(t, c.ID)
	if _, err := own("Aravel Windrunner", "Quiet, watchful, loyal to the Vale.", "Stormhold"); err != nil {
		t.Errorf("an alias equal to a wiki entry's name: err = %v, want it allowed", err)
	}

	// No Character bound to the caller.
	if _, err := w.st.UpdateOwnCharacter(ctx, storage.OwnCharacterUpdate{
		CampaignID: w.campaign, DiscordUserID: "000000000000000000", Name: "Nobody",
	}); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("no bound Character: err = %v, want ErrNotFound", err)
	}

	// An unlinked Character: name and aliases save, a Profile is refused whole.
	if _, err := w.st.CreateNode(ctx, storage.NewKGNode{
		CampaignID: w.campaign, Type: storage.KGNodeCharacter, Name: "Cirra", Body: "GM notes.",
	}); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	const her = "333333333333333333"
	cirra := w.pc(t, "Cirra", her)
	w.rested(t, cirra.ID)
	if _, err := w.st.UpdateOwnCharacter(ctx, storage.OwnCharacterUpdate{
		CampaignID: w.campaign, DiscordUserID: her, Name: "Cirra", Aliases: []string{"Cee"}, Profile: "Sharp-tongued.",
	}); !errors.Is(err, storage.ErrCharacterNoEntry) {
		t.Errorf("a Profile without an entry: err = %v, want ErrCharacterNoEntry", err)
	}
	if got := w.get(t, cirra.ID); len(got.Aliases) != 0 {
		t.Errorf("the refused save still wrote aliases %v", got.Aliases)
	}
	if _, err := w.st.UpdateOwnCharacter(ctx, storage.OwnCharacterUpdate{
		CampaignID: w.campaign, DiscordUserID: her, Name: "Cirra", Aliases: []string{"Cee"},
	}); err != nil {
		t.Errorf("an unlinked Character saving aliases only: err = %v, want it allowed", err)
	}
}

// TestStandInConsentWrites: the player's own switch stamps by=player and a
// withdrawal empties the live read model; the GM's update writes only the
// fields it names.
func TestStandInConsentWrites(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	const me = "111111111111111111"
	c := w.pc(t, "Aravel", me)
	session := w.session(t, w.campaign)

	got, err := w.st.SetOwnStandInConsent(ctx, w.campaign, me, true)
	if err != nil {
		t.Fatalf("SetOwnStandInConsent: %v", err)
	}
	if !got.StandInConsent || got.StandInConsentBy != storage.StandInConsentByPlayer || got.StandInConsentAt == nil {
		t.Errorf("after the player's yes: (%v, %q, %v)", got.StandInConsent, got.StandInConsentBy, got.StandInConsentAt)
	}
	stamped := *got.StandInConsentAt
	if again, err := w.st.SetOwnStandInConsent(ctx, w.campaign, me, true); err != nil || !again.StandInConsentAt.Equal(stamped) {
		t.Errorf("a repeated yes re-stamped consent (%v, err %v), want it untouched", again.StandInConsentAt, err)
	}

	// The GM's update: voice only.
	voice := json.RawMessage(`{"voice_id":"v1"}`)
	got, err = w.st.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{CampaignID: w.campaign, ID: c.ID, Voice: &voice})
	if err != nil {
		t.Fatalf("SetCharacterStandIn (voice): %v", err)
	}
	var stored map[string]string
	if err := json.Unmarshal(got.StandInVoice, &stored); err != nil || stored["voice_id"] != "v1" {
		t.Errorf("stored voice = %s (err %v)", got.StandInVoice, err)
	}
	if !got.StandInConsent || got.StandInConsentBy != storage.StandInConsentByPlayer || !got.StandInConsentAt.Equal(stamped) {
		t.Errorf("a voice-only update touched consent: (%v, %q, %v)", got.StandInConsent, got.StandInConsentBy, got.StandInConsentAt)
	}
	// Consent only, same value: the provenance stays the player's, the voice stays.
	yes := true
	got, err = w.st.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{
		CampaignID: w.campaign, ID: c.ID, Consent: &yes,
	})
	if err != nil {
		t.Fatalf("SetCharacterStandIn (consent, unchanged): %v", err)
	}
	if got.StandInConsentBy != storage.StandInConsentByPlayer || !got.StandInConsentAt.Equal(stamped) {
		t.Errorf("an unchanged consent value rewrote its provenance: (%q, %v)", got.StandInConsentBy, got.StandInConsentAt)
	}
	if err := json.Unmarshal(got.StandInVoice, &stored); err != nil || stored["voice_id"] != "v1" {
		t.Errorf("a consent-only update changed the voice: %s", got.StandInVoice)
	}

	// GM turns it off: the live Stand-in's row goes.
	if ok, err := w.st.ActivateSessionStandIn(ctx, w.campaign, session, c.ID); err != nil || !ok {
		t.Fatalf("ActivateSessionStandIn = (%v, %v)", ok, err)
	}
	no := false
	if got, err = w.st.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{
		CampaignID: w.campaign, ID: c.ID, Consent: &no,
	}); err != nil || got.StandInConsent {
		t.Fatalf("SetCharacterStandIn (off) = (%v, %v)", got.StandInConsent, err)
	}
	if ids, err := w.st.SessionStandInIDs(ctx, session); err != nil || len(ids) != 0 {
		t.Errorf("read model after the GM's no = (%v, %v), want empty", ids, err)
	}
	// GM turns it on (by=gm), then the player says yes themselves: by=player.
	if got, err = w.st.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{
		CampaignID: w.campaign, ID: c.ID, Consent: &yes,
	}); err != nil || got.StandInConsentBy != storage.StandInConsentByGM {
		t.Fatalf("SetCharacterStandIn (on, gm) = (%q, %v)", got.StandInConsentBy, err)
	}
	if got, err = w.st.SetOwnStandInConsent(ctx, w.campaign, me, true); err != nil || got.StandInConsentBy != storage.StandInConsentByPlayer {
		t.Errorf("the player's yes over the GM's = (%q, %v), want by=player", got.StandInConsentBy, err)
	}

	// The player's no empties the read model too.
	if ok, err := w.st.ActivateSessionStandIn(ctx, w.campaign, session, c.ID); err != nil || !ok {
		t.Fatalf("ActivateSessionStandIn = (%v, %v)", ok, err)
	}
	if got, err = w.st.SetOwnStandInConsent(ctx, w.campaign, me, false); err != nil || got.StandInConsent {
		t.Fatalf("SetOwnStandInConsent(false) = (%v, %v)", got.StandInConsent, err)
	}
	if ids, err := w.st.SessionStandInIDs(ctx, session); err != nil || len(ids) != 0 {
		t.Errorf("read model after the player's no = (%v, %v), want empty", ids, err)
	}

	if _, err := w.st.SetOwnStandInConsent(ctx, w.campaign, "000000000000000000", true); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("no bound Character: err = %v, want ErrNotFound", err)
	}
	if _, err := w.st.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{
		CampaignID: w.otherCampaign(t), ID: c.ID, Consent: &yes,
	}); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("a Character of another Campaign: err = %v, want ErrNotFound", err)
	}
}

// TestStandInAllowed is THE consent rule against real rows: the GM's yes counts
// only for a player with no account.
func TestStandInAllowed(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	yes := true
	gmYes := func(c storage.Character) storage.Character {
		t.Helper()
		got, err := w.st.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{
			CampaignID: w.campaign, ID: c.ID, Consent: &yes,
		})
		if err != nil {
			t.Fatalf("SetCharacterStandIn: %v", err)
		}
		return got
	}

	// The GM cannot say yes for a player WITH an account at all.
	withAccount := w.pc(t, "Aravel", "111111111111111111")
	w.account(t, withAccount.DiscordUserID)
	if _, err := w.st.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{
		CampaignID: w.campaign, ID: withAccount.ID, Consent: &yes,
	}); !errors.Is(err, storage.ErrStandInConsentPlayerOwned) {
		t.Errorf("GM's yes for a player WITH an account: err = %v, want ErrStandInConsentPlayerOwned", err)
	}
	if got := w.get(t, withAccount.ID); !got.PlayerHasAccount || got.StandInConsent || got.StandInAllowed() {
		t.Errorf("after the refusal: hasAccount=%v consent=%v allowed=%v, want (true, false, false)",
			got.PlayerHasAccount, got.StandInConsent, got.StandInAllowed())
	}
	if got, err := w.st.SetOwnStandInConsent(ctx, w.campaign, withAccount.DiscordUserID, true); err != nil || !got.StandInAllowed() {
		t.Errorf("by=player: allowed=%v err=%v, want allowed", got.StandInAllowed(), err)
	}

	accountless := w.pc(t, "Borin", "222222222222222222")
	if got := gmYes(accountless); got.PlayerHasAccount || !got.StandInAllowed() {
		t.Errorf("by=gm for a player with NO account: hasAccount=%v allowed=%v, want (false, true)", got.PlayerHasAccount, got.StandInAllowed())
	}
	// The same row stops counting the moment that player gets an account.
	w.account(t, accountless.DiscordUserID)
	if got := w.get(t, accountless.ID); got.StandInAllowed() {
		t.Error("by=gm still allowed after the player got an account")
	}
	if got := w.pc(t, "Cirra", "333333333333333333"); got.StandInAllowed() {
		t.Error("consent off is allowed")
	}
}

// TestRemoveCampaignGuest_WithdrawsStandIn: removing a guest resets THEIR
// consent and takes their Stand-in out of the live session — and nobody else's.
func TestRemoveCampaignGuest_WithdrawsStandIn(t *testing.T) {
	w := newGuestWorld(t)
	ctx := context.Background()
	guest := w.signIn(t, guestDiscordID, "guest", "tok-guest")
	w.signIn(t, otherDiscordID, "other", "tok-other")
	w.addGuest(t, w.alpha, guestDiscordID)
	w.addGuest(t, w.alpha, otherDiscordID)

	pc := func(campaignID uuid.UUID, name, snowflake string) uuid.UUID {
		t.Helper()
		id, err := w.st.CreateCharacter(ctx, storage.NewCharacter{CampaignID: campaignID, Name: name, DiscordUserID: snowflake})
		if err != nil {
			t.Fatalf("CreateCharacter %q: %v", name, err)
		}
		if _, err := w.st.SetOwnStandInConsent(ctx, campaignID, snowflake, true); err != nil {
			t.Fatalf("SetOwnStandInConsent %q: %v", name, err)
		}
		return id
	}
	theirs := pc(w.alpha, "Aravel", guestDiscordID)
	others := pc(w.alpha, "Borin", otherDiscordID)
	elsewhere := pc(w.beta, "Aravel", guestDiscordID)

	alphaSession, err := w.st.CreateVoiceSession(ctx, w.alpha)
	if err != nil {
		t.Fatalf("CreateVoiceSession: %v", err)
	}
	for _, id := range []uuid.UUID{theirs, others} {
		if ok, err := w.st.ActivateSessionStandIn(ctx, w.alpha, alphaSession.ID, id); err != nil || !ok {
			t.Fatalf("ActivateSessionStandIn = (%v, %v)", ok, err)
		}
	}

	// The workspace list tells the shell whether this guest plays a Character.
	spaces, err := w.st.ListGuestWorkspaces(ctx, guest.ID)
	if err != nil || len(spaces) != 1 || !spaces[0].HasCharacter {
		t.Errorf("ListGuestWorkspaces = (%+v, %v), want one workspace with HasCharacter", spaces, err)
	}

	if err := w.st.RemoveCampaignGuest(ctx, w.alpha, guest.ID); err != nil {
		t.Fatalf("RemoveCampaignGuest: %v", err)
	}
	consent := func(campaignID, id uuid.UUID) storage.Character {
		t.Helper()
		c, err := w.st.GetCharacter(ctx, campaignID, id)
		if err != nil {
			t.Fatalf("GetCharacter: %v", err)
		}
		return c
	}
	if c := consent(w.alpha, theirs); c.StandInConsent || c.StandInConsentBy != "" || c.StandInConsentAt != nil {
		t.Errorf("the removed guest's consent = (%v, %q, %v), want it reset", c.StandInConsent, c.StandInConsentBy, c.StandInConsentAt)
	}
	if c := consent(w.alpha, others); !c.StandInConsent {
		t.Error("another player's consent was reset")
	}
	if c := consent(w.beta, elsewhere); !c.StandInConsent {
		t.Error("the removed guest's consent in ANOTHER Campaign was reset")
	}
	ids, err := w.st.SessionStandInIDs(ctx, alphaSession.ID)
	if err != nil || len(ids) != 1 || ids[0] != others {
		t.Errorf("read model after the removal = (%v, %v), want only the other player's %v", ids, err, others)
	}
}

// TestGuestWorkspace_HasCharacter: false until the guest is bound to a
// Character in THAT Campaign.
func TestGuestWorkspace_HasCharacter(t *testing.T) {
	w := newGuestWorld(t)
	ctx := context.Background()
	guest := w.signIn(t, guestDiscordID, "guest", "tok-guest")
	w.addGuest(t, w.alpha, guestDiscordID)
	w.addGuest(t, w.beta, guestDiscordID)
	if _, err := w.st.CreateCharacter(ctx, storage.NewCharacter{CampaignID: w.beta, Name: "Aravel", DiscordUserID: guestDiscordID}); err != nil {
		t.Fatalf("CreateCharacter: %v", err)
	}
	spaces, err := w.st.ListGuestWorkspaces(ctx, guest.ID)
	if err != nil || len(spaces) != 2 {
		t.Fatalf("ListGuestWorkspaces = (%+v, %v), want two workspaces", spaces, err)
	}
	for _, s := range spaces {
		if want := s.CampaignID == w.beta; s.HasCharacter != want {
			t.Errorf("workspace %s HasCharacter = %v, want %v", s.CampaignName, s.HasCharacter, want)
		}
	}
}

// TestDeleteCharacter_ErasesWhatThePlayerWrote: pending journal proposals are
// rejected, a pristine entry goes with the Character, and an entry with other
// content is kept — unlinked, with the Profile blanked.
func TestDeleteCharacter_ErasesWhatThePlayerWrote(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	butler := seedButlerAgent(t, w.st, w.campaign)
	payload := func(fact string) []byte {
		t.Helper()
		raw, err := json.Marshal(tool.ProposedWrite{
			V: kgvocab.ProposalWriteVersion, Kind: kgvocab.KindFact, Subject: "Aravel", AspectKey: "Goal", Fact: fact,
		})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return raw
	}

	// Pristine entry + a journal proposal.
	a := w.pc(t, "Aravel", "111111111111111111")
	session := w.session(t, w.campaign)
	if ok, err := w.st.RecordCharacterJournal(ctx, storage.NewCharacterJournal{
		CampaignID: w.campaign, CharacterID: a.ID, VoiceSessionID: session, DiscordUserID: a.DiscordUserID, Wanted: "The map.",
	}, []storage.JournalProposal{{AuthoringAgentID: butler, ProposedWrite: payload("Wants the map")}}); err != nil || !ok {
		t.Fatalf("RecordCharacterJournal = (%v, %v)", ok, err)
	}
	// An ordinary Agent proposal must survive the delete.
	agentProposal := fileProposal(t, w.st, w.campaign, butler, tool.ProposedWrite{
		V: kgvocab.ProposalWriteVersion, Kind: "node", NodeType: "note", Name: "Rumor", Body: "x",
	})
	if ok, err := w.st.ActivateSessionStandIn(ctx, w.campaign, session, a.ID); err != nil || ok {
		// consent is off: nothing to activate, but the call must not error.
		t.Fatalf("ActivateSessionStandIn without consent = (%v, %v), want (false, nil)", ok, err)
	}

	if err := w.st.DeleteCharacter(ctx, w.campaign, a.ID); err != nil {
		t.Fatalf("DeleteCharacter: %v", err)
	}
	if _, ok := w.node(t, a.NodeID.UUID); ok {
		t.Error("the pristine entry outlived its Character")
	}
	pending := pendingIDs(t, w.st, w.campaign)
	if len(pending) != 1 || !pending[agentProposal] {
		t.Errorf("pending proposals after the delete = %v, want only the Agent's own %v", pending, agentProposal)
	}
	var journal int
	if err := w.pool.QueryRow(ctx, `SELECT count(*) FROM character_journal WHERE character_id = $1`, a.ID).Scan(&journal); err != nil || journal != 0 {
		t.Errorf("journal rows after the delete = %d (err %v), want 0", journal, err)
	}

	// An entry the GM also built on: kept, unlinked, Profile gone.
	b := w.pc(t, "Borin", "222222222222222222")
	if _, err := w.st.SetCharacterProfile(ctx, w.campaign, b.ID, "Gruff. Hates boats.", ""); err != nil {
		t.Fatalf("SetCharacterProfile: %v", err)
	}
	if err := w.st.ReplaceNodeAspects(ctx, w.campaign, b.NodeID.UUID, storage.KGNodeAspectWrite{
		Rows: []storage.NewKGNodeAspect{{Key: "Clan", Value: "Stonefist"}},
	}); err != nil {
		t.Fatalf("ReplaceNodeAspects: %v", err)
	}
	w.embedded(t, b.NodeID.UUID)
	if err := w.st.DeleteCharacter(ctx, w.campaign, b.ID); err != nil {
		t.Fatalf("DeleteCharacter: %v", err)
	}
	kept, ok := w.node(t, b.NodeID.UUID)
	if !ok {
		t.Fatal("an entry with GM content was deleted with its Character")
	}
	if kept.Body != "" || kept.CharacterID.Valid || kept.Embedded {
		t.Errorf("kept entry = %+v, want the Profile blanked, unlinked, and a reset embedding", kept)
	}

	if err := w.st.DeleteCharacter(ctx, w.campaign, b.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("deleting twice: err = %v, want ErrNotFound", err)
	}
}

// TestUpdateNode_NeverWritesALinkedBody is the stale-editor rail: the wiki
// editor's save can never overwrite a Player Profile, for any caller; with
// ProtectLinked (a guest) it cannot rename or hide the entry either.
func TestUpdateNode_NeverWritesALinkedBody(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	c := w.pc(t, "Aravel", "111111111111111111")
	if _, err := w.st.SetCharacterProfile(ctx, w.campaign, c.ID, "The player's own words.", ""); err != nil {
		t.Fatalf("SetCharacterProfile: %v", err)
	}
	linked := c.NodeID.UUID

	// GM save from a stale editor: name and visibility land, the body does not.
	w.embedded(t, linked)
	got, err := w.st.UpdateNode(ctx, storage.KGNodeUpdate{
		ID: linked, CampaignID: w.campaign, Name: "Aravel", Body: "stale editor text", GMPrivate: true,
	})
	if err != nil {
		t.Fatalf("UpdateNode: %v", err)
	}
	if got.Body != "The player's own words." || !got.GMPrivate {
		t.Errorf("after a GM save: body=%q private=%v, want the Profile kept and the visibility saved", got.Body, got.GMPrivate)
	}
	if !got.CharacterID.Valid || got.CharacterID.UUID != c.ID {
		t.Errorf("UpdateNode returned CharacterID %+v, want %v", got.CharacterID, c.ID)
	}
	if n := w.mustNode(t, linked); !n.Embedded {
		t.Error("a save that changed no embedded text reset the embedding")
	}
	got, err = w.st.UpdateNode(ctx, storage.KGNodeUpdate{
		ID: linked, CampaignID: w.campaign, Name: "Aravel the Bold", Body: "", GMPrivate: false,
	})
	if err != nil || got.Name != "Aravel the Bold" || got.Body != "The player's own words." {
		t.Errorf("GM rename = (%q, %q, %v), want the name saved and the Profile kept", got.Name, got.Body, err)
	}
	if n := w.mustNode(t, linked); n.Embedded {
		t.Error("a rename did not reset the embedding")
	}

	// A guest's save: nothing of a linked entry moves.
	got, err = w.st.UpdateNode(ctx, storage.KGNodeUpdate{
		ID: linked, CampaignID: w.campaign, Name: "Hijacked", Body: "x", GMPrivate: true, ProtectLinked: true,
	})
	if err != nil {
		t.Fatalf("UpdateNode (ProtectLinked): %v", err)
	}
	if got.Name != "Aravel the Bold" || got.Body != "The player's own words." || got.GMPrivate {
		t.Errorf("with ProtectLinked: (%q, %q, private=%v), want nothing changed", got.Name, got.Body, got.GMPrivate)
	}

	// An unlinked entry behaves exactly as before, with or without the flag.
	plain := mkNode(t, w.st, w.campaign, storage.KGNodeLocation, "Vale")
	for _, protect := range []bool{false, true} {
		w.embedded(t, plain.ID)
		got, err := w.st.UpdateNode(ctx, storage.KGNodeUpdate{
			ID: plain.ID, CampaignID: w.campaign, Name: "The Vale", Body: "Green.", GMPrivate: true, ProtectLinked: protect,
		})
		if err != nil || got.Name != "The Vale" || got.Body != "Green." || !got.GMPrivate || got.CharacterID.Valid {
			t.Errorf("unlinked entry (ProtectLinked=%v) = (%+v, %v), want a plain full save", protect, got, err)
		}
		if _, err := w.st.UpdateNode(ctx, storage.KGNodeUpdate{ID: plain.ID, CampaignID: w.campaign, Name: "Vale", GMPrivate: false}); err != nil {
			t.Fatalf("reset: %v", err)
		}
	}
	w.embedded(t, plain.ID)
	if _, err := w.st.UpdateNode(ctx, storage.KGNodeUpdate{ID: plain.ID, CampaignID: w.campaign, Name: "Vale", Body: "New text."}); err != nil {
		t.Fatalf("UpdateNode: %v", err)
	}
	if n := w.mustNode(t, plain.ID); n.Embedded {
		t.Error("a body edit on an unlinked entry no longer resets the embedding")
	}

	// NodeCharacterID is what the delete rail asks.
	if id, err := w.st.NodeCharacterID(ctx, w.campaign, linked); err != nil || !id.Valid || id.UUID != c.ID {
		t.Errorf("NodeCharacterID(linked) = (%+v, %v), want %v", id, err, c.ID)
	}
	if id, err := w.st.NodeCharacterID(ctx, w.campaign, plain.ID); err != nil || id.Valid {
		t.Errorf("NodeCharacterID(plain) = (%+v, %v), want none", id, err)
	}
	if _, err := w.st.NodeCharacterID(ctx, w.otherCampaign(t), linked); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("NodeCharacterID across campaigns: err = %v, want ErrNotFound", err)
	}
}

// TestUpdateNodeWithAspects_ProtectLinkedAspects pins the ADR-0066 amendment
// (#746, Option (a)): when ProtectLinked is set on a linked Character Node,
// only the bound player (matching non-empty CallerDiscordUserID) may add, edit,
// or delete Aspects; the GM stays allowed unconditionally, and unlinked Nodes
// stay unaffected.
func TestUpdateNodeWithAspects_ProtectLinkedAspects(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	const (
		ownerSnowflake = "111111111111111111"
		otherSnowflake = "222222222222222222"
	)
	c := w.pc(t, "Aravel", ownerSnowflake)
	linked := c.NodeID.UUID

	// GM adds an Aspect.
	got, err := w.st.UpdateNodeWithAspects(ctx, storage.KGNodeUpdate{
		ID: linked, CampaignID: w.campaign, Name: "Aravel",
	}, storage.KGNodeAspectWrite{
		Rows: []storage.NewKGNodeAspect{{Key: "Role", Value: "Scout"}},
	})
	if err != nil {
		t.Fatalf("GM add aspect: %v", err)
	}
	if len(got.Aspects) != 1 || got.Aspects[0].Value != "Scout" {
		t.Fatalf("after GM add: %+v, want [Role=Scout]", got.Aspects)
	}
	roleID := got.Aspects[0].ID

	// Non-bound guest and empty-caller guest cannot add, edit, or delete Aspects,
	// and the node embedding stays intact.
	for name, caller := range map[string]string{"other": otherSnowflake, "empty": ""} {
		w.embedded(t, linked)
		for op, write := range map[string]storage.KGNodeAspectWrite{
			"add": {
				Rows:  []storage.NewKGNodeAspect{{ID: roleID, Key: "Role", Value: "Scout"}, {Key: "Steer", Value: "Bad"}},
				Known: []uuid.UUID{roleID},
			},
			"edit": {
				Rows:  []storage.NewKGNodeAspect{{ID: roleID, Key: "Role", Value: "Hijacked"}},
				Known: []uuid.UUID{roleID},
			},
			"delete": {
				Known: []uuid.UUID{roleID},
			},
		} {
			res, err := w.st.UpdateNodeWithAspects(ctx, storage.KGNodeUpdate{
				ID: linked, CampaignID: w.campaign, Name: "Renamed", GMPrivate: true,
				ProtectLinked: true, CallerDiscordUserID: caller,
			}, write)
			if err != nil {
				t.Fatalf("%s guest %s: %v", name, op, err)
			}
			if res.Name != "Aravel" || res.GMPrivate || len(res.Aspects) != 1 || res.Aspects[0].Value != "Scout" {
				t.Errorf("%s guest %s: got name=%q private=%v aspects=%+v; want unchanged",
					name, op, res.Name, res.GMPrivate, res.Aspects)
			}
			if !w.mustNode(t, linked).Embedded {
				t.Errorf("%s guest %s invalidated the embedding", name, op)
			}
		}
	}

	// Bound player can add and edit Aspects while name/visibility stay frozen.
	got, err = w.st.UpdateNodeWithAspects(ctx, storage.KGNodeUpdate{
		ID: linked, CampaignID: w.campaign, Name: "Renamed", GMPrivate: true,
		ProtectLinked: true, CallerDiscordUserID: ownerSnowflake,
	}, storage.KGNodeAspectWrite{
		Rows: []storage.NewKGNodeAspect{
			{ID: roleID, Key: "Role", Value: "Pathfinder"},
			{Key: "Oath", Value: "Keep watch"},
		},
		Known: []uuid.UUID{roleID},
	})
	if err != nil {
		t.Fatalf("bound player add+edit: %v", err)
	}
	if got.Name != "Aravel" || got.GMPrivate || len(got.Aspects) != 2 || got.Aspects[0].Value != "Pathfinder" {
		t.Errorf("after bound player add+edit: name=%q private=%v aspects=%+v", got.Name, got.GMPrivate, got.Aspects)
	}

	// Bound player can delete an Aspect.
	oathID := got.Aspects[1].ID
	got, err = w.st.UpdateNodeWithAspects(ctx, storage.KGNodeUpdate{
		ID: linked, CampaignID: w.campaign, Name: "Aravel",
		ProtectLinked: true, CallerDiscordUserID: ownerSnowflake,
	}, storage.KGNodeAspectWrite{
		Rows:  []storage.NewKGNodeAspect{{ID: roleID, Key: "Role", Value: "Pathfinder"}},
		Known: []uuid.UUID{roleID, oathID},
	})
	if err != nil {
		t.Fatalf("bound player delete: %v", err)
	}
	if len(got.Aspects) != 1 || got.Aspects[0].ID != roleID {
		t.Errorf("after bound player delete: %+v, want only Role", got.Aspects)
	}

	// Unlinked node stays editable by any guest.
	plain := mkNode(t, w.st, w.campaign, storage.KGNodeLocation, "Vale")
	got, err = w.st.UpdateNodeWithAspects(ctx, storage.KGNodeUpdate{
		ID: plain.ID, CampaignID: w.campaign, Name: "Vale",
		ProtectLinked: true, CallerDiscordUserID: otherSnowflake,
	}, storage.KGNodeAspectWrite{
		Rows: []storage.NewKGNodeAspect{{Key: "Weather", Value: "Foggy"}},
	})
	if err != nil || len(got.Aspects) != 1 || got.Aspects[0].Value != "Foggy" {
		t.Errorf("unlinked guest aspect write = (%+v, %v), want [Weather=Foggy]", got.Aspects, err)
	}
}

// TestCharacterProfile_GMProxyAndOwnRead: the GM proxy write lands on the linked
// entry, an unlinked Character refuses text but accepts a clear, and the own read
// returns the body even of a GM-private entry.
func TestCharacterProfile_GMProxyAndOwnRead(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	c := w.pc(t, "Aravel", "111111111111111111")
	if _, err := w.st.SetCharacterProfile(ctx, w.campaign, c.ID, "Quiet.", ""); err != nil {
		t.Fatalf("SetCharacterProfile: %v", err)
	}
	if _, err := w.pool.Exec(ctx, `UPDATE kg_node SET gm_private = true WHERE id = $1`, c.NodeID.UUID); err != nil {
		t.Fatalf("make private: %v", err)
	}
	if body, linked, err := w.st.CharacterProfileBody(ctx, w.campaign, c.ID); err != nil || !linked || body != "Quiet." {
		t.Errorf("CharacterProfileBody = (%q, %v, %v), want the Profile of the private entry", body, linked, err)
	}

	if _, err := w.st.CreateNode(ctx, storage.NewKGNode{
		CampaignID: w.campaign, Type: storage.KGNodeCharacter, Name: "Cirra", Body: "GM notes.",
	}); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	unlinked := w.pc(t, "Cirra", "333333333333333333")
	if _, err := w.st.SetCharacterProfile(ctx, w.campaign, unlinked.ID, "Sharp.", ""); !errors.Is(err, storage.ErrCharacterNoEntry) {
		t.Errorf("a Profile without an entry: err = %v, want ErrCharacterNoEntry", err)
	}
	if _, err := w.st.SetCharacterProfile(ctx, w.campaign, unlinked.ID, "", ""); err != nil {
		t.Errorf("clearing the Profile of an unlinked Character: err = %v, want a no-op", err)
	}
	if body, linked, err := w.st.CharacterProfileBody(ctx, w.campaign, unlinked.ID); err != nil || linked || body != "" {
		t.Errorf("CharacterProfileBody (unlinked) = (%q, %v, %v), want (\"\", false, nil)", body, linked, err)
	}
	if _, err := w.st.SetCharacterProfile(ctx, w.campaign, uuid.New(), "x", ""); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("a missing Character: err = %v, want ErrNotFound", err)
	}
}

package rpc_test

import (
	"context"
	"encoding/json"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// grantStores composes the Tool-Grant slice plus the shared active-campaign
// resolver (#445) — one fakeGrantStore serves both fields because it embeds
// *fakeActive, which is all the grant RPCs under test resolve through.
func grantStores(store *fakeGrantStore) rpc.CampaignStores {
	return rpc.CampaignStores{Active: store, Grants: store}
}

// grantClient is campaignClient over the grant composition — the plumbing the
// former crudClient(t, fakeCampaignStore) call sites in this file used.
func grantClient(t *testing.T, store *fakeGrantStore) managementv1connect.CampaignServiceClient {
	t.Helper()
	return campaignClient(t, grantStores(store))
}

// registerAgent seeds a bare Agent row so the grant handlers' existence pre-check
// (issue #215) passes; these tests only need the Agent to exist, not its fields.
// The Agent's zero CampaignID matches the fake's zero active campaign, so the
// ownership check (#342/#356) resolves it as in-campaign.
func registerAgent(store *fakeGrantStore) uuid.UUID {
	id := uuid.New()
	store.agents[id] = storage.Agent{ID: id}
	return id
}

// TestListToolGrants_CatalogWithState is the AC1 bar over the handler: the list
// shows EVERY built-in Tool with the Agent's current grant state. The catalog is
// the built-in Registry (Name-sorted): dice + the two knowledge Tools kg_query
// and transcript_search (#296). An ungranted Agent sees them present-but-off;
// granting flips one on. kg_query advertises scope support (own_node vs
// campaign, ADR-0029) so the grant editor renders its scope UI; dice and
// transcript_search do not.
//
// The fake Agent is role-less, i.e. not the Butler, so the Butler-only
// web_search is not in its catalog (ADR-0071); the Butler's eight-entry list is
// pinned by TestListToolGrants_ButlerSeesWebSearch.
func TestListToolGrants_CatalogWithState(t *testing.T) {
	t.Parallel()
	store := newFakeGrantStore()
	agentID := registerAgent(store)
	client := grantClient(t, store)

	// No grant rows: every built-in is listed but not granted.
	resp, err := client.ListToolGrants(context.Background(),
		connect.NewRequest(&managementv1.ListToolGrantsRequest{AgentId: agentID.String()}))
	if err != nil {
		t.Fatalf("ListToolGrants: %v", err)
	}
	grants := resp.Msg.GetGrants()
	wantNames := []string{
		"dice", "get_campaign", "get_session_state", "glyphoxa_help",
		"kg_query", "list_agents", "list_characters", "list_highlights", "list_scenes",
		"locate_entity", "recap", "remember_knowledge",
		"transcript_search", "web_search", "whats_nearby",
	} // Name-sorted Character NPC catalog (Butler-only tools filtered out)
	if len(grants) != len(wantNames) {
		t.Fatalf("catalog = %+v, want %v", grants, wantNames)
	}
	scopeByName := map[string]bool{}
	for i, g := range grants {
		if g.GetToolName() != wantNames[i] {
			t.Errorf("catalog[%d] = %q, want %q", i, g.GetToolName(), wantNames[i])
		}
		if g.GetGranted() {
			t.Errorf("%s should be ungranted for a fresh Agent", g.GetToolName())
		}
		if g.GetDescription() == "" {
			t.Errorf("%s entry should carry the Tool description as hint text", g.GetToolName())
		}
		scopeByName[g.GetToolName()] = g.GetSupportsScope()
	}
	if !scopeByName["kg_query"] {
		t.Error("kg_query must advertise scope support (ADR-0029 own_node vs campaign)")
	}
	if !scopeByName["remember_knowledge"] {
		t.Error("remember_knowledge must advertise scope support (ADR-0052 own_node vs campaign)")
	}
	if scopeByName["dice"] {
		t.Error("dice must not advertise scope support")
	}
	if scopeByName["transcript_search"] {
		t.Error("transcript_search must not advertise scope support (campaign-scoped for all)")
	}

	// Grant dice, then it lists as granted.
	if _, err := client.UpdateToolGrant(context.Background(),
		connect.NewRequest(&managementv1.UpdateToolGrantRequest{
			AgentId: agentID.String(), ToolName: "dice", Granted: true,
		})); err != nil {
		t.Fatalf("UpdateToolGrant(on): %v", err)
	}
	resp, err = client.ListToolGrants(context.Background(),
		connect.NewRequest(&managementv1.ListToolGrantsRequest{AgentId: agentID.String()}))
	if err != nil {
		t.Fatalf("ListToolGrants (after grant): %v", err)
	}
	var diceGrant *managementv1.ToolGrant
	for _, g := range resp.Msg.GetGrants() {
		if g.GetToolName() == "dice" {
			diceGrant = g
			break
		}
	}
	if diceGrant == nil || !diceGrant.GetGranted() {
		t.Error("dice should list as granted after UpdateToolGrant(on)")
	}
}

// TestToolGrant_GhostAgentNotFound: operating on an agent_id that doesn't exist
// (a stale second tab after the Agent was deleted) is CodeNotFound on BOTH the
// list read and the grant write. The handler pre-checks Agent existence
// (GetAgent) rather than letting the write surface the tool_agent_grant FK
// violation as a 500 (issue #215), mirroring the sibling UpdateAgent/DeleteAgent
// missing-Agent mapping.
func TestToolGrant_GhostAgentNotFound(t *testing.T) {
	t.Parallel()
	client := grantClient(t, newFakeGrantStore()) // empty store → no Agent exists
	ghost := uuid.New().String()

	_, listErr := client.ListToolGrants(context.Background(),
		connect.NewRequest(&managementv1.ListToolGrantsRequest{AgentId: ghost}))
	if got := connect.CodeOf(listErr); got != connect.CodeNotFound {
		t.Errorf("ListToolGrants(ghost) code = %v, want NotFound", got)
	}

	_, updErr := client.UpdateToolGrant(context.Background(),
		connect.NewRequest(&managementv1.UpdateToolGrantRequest{AgentId: ghost, ToolName: "dice", Granted: true}))
	if got := connect.CodeOf(updErr); got != connect.CodeNotFound {
		t.Errorf("UpdateToolGrant(ghost) code = %v, want NotFound", got)
	}
}

// TestUpdateToolGrant_CrossCampaignIsNotFound is #342: an operator whose active
// campaign is A cannot grant/revoke Tools on an Agent that belongs to campaign B —
// the write path requires the Agent to be in the active campaign, so a mismatch is
// CodeNotFound and nothing is written.
func TestUpdateToolGrant_CrossCampaignIsNotFound(t *testing.T) {
	t.Parallel()
	store := newFakeGrantStore()
	activeID := uuid.New()
	store.campaign = storage.Campaign{ID: activeID}
	// The Agent exists, but in ANOTHER campaign.
	foreignAgent := uuid.New()
	store.agents[foreignAgent] = storage.Agent{ID: foreignAgent, CampaignID: uuid.New()}
	client := grantClient(t, store)

	_, err := client.UpdateToolGrant(context.Background(),
		connect.NewRequest(&managementv1.UpdateToolGrantRequest{
			AgentId: foreignAgent.String(), ToolName: "dice", Granted: true,
		}))
	if got := connect.CodeOf(err); got != connect.CodeNotFound {
		t.Errorf("code = %v, want NotFound (cross-campaign agent)", got)
	}
}

// TestUpdateToolGrant_NoActiveCampaignIsNotFound is #342: without an active
// campaign the grant write cannot resolve an owning campaign and is CodeNotFound.
func TestUpdateToolGrant_NoActiveCampaignIsNotFound(t *testing.T) {
	t.Parallel()
	store := newFakeGrantStore()
	store.campErr = storage.ErrNotFound
	agentID := registerAgent(store)
	client := grantClient(t, store)

	_, err := client.UpdateToolGrant(context.Background(),
		connect.NewRequest(&managementv1.UpdateToolGrantRequest{
			AgentId: agentID.String(), ToolName: "dice", Granted: true,
		}))
	if got := connect.CodeOf(err); got != connect.CodeNotFound {
		t.Errorf("code = %v, want NotFound (no active campaign)", got)
	}
}

// TestListToolGrants_CrossCampaignIsNotFound is #356: a READ is scoped too. An
// operator whose active campaign is A cannot read the grant config of an Agent
// that belongs to campaign B by id — the list requires the Agent to be in the
// active campaign, so a mismatch is CodeNotFound, not a leaked catalog.
func TestListToolGrants_CrossCampaignIsNotFound(t *testing.T) {
	t.Parallel()
	store := newFakeGrantStore()
	activeID := uuid.New()
	store.campaign = storage.Campaign{ID: activeID}
	// The Agent exists, but in ANOTHER campaign.
	foreignAgent := uuid.New()
	store.agents[foreignAgent] = storage.Agent{ID: foreignAgent, CampaignID: uuid.New()}
	client := grantClient(t, store)

	_, err := client.ListToolGrants(context.Background(),
		connect.NewRequest(&managementv1.ListToolGrantsRequest{AgentId: foreignAgent.String()}))
	if got := connect.CodeOf(err); got != connect.CodeNotFound {
		t.Errorf("code = %v, want NotFound (cross-campaign agent)", got)
	}
}

// TestListToolGrants_NoActiveCampaignIsNotFound is #356: without an active
// campaign the read cannot resolve an owning campaign and is CodeNotFound.
func TestListToolGrants_NoActiveCampaignIsNotFound(t *testing.T) {
	t.Parallel()
	store := newFakeGrantStore()
	store.campErr = storage.ErrNotFound
	agentID := registerAgent(store)
	client := grantClient(t, store)

	_, err := client.ListToolGrants(context.Background(),
		connect.NewRequest(&managementv1.ListToolGrantsRequest{AgentId: agentID.String()}))
	if got := connect.CodeOf(err); got != connect.CodeNotFound {
		t.Errorf("code = %v, want NotFound (no active campaign)", got)
	}
}

func TestListToolGrants_InvalidAgentID(t *testing.T) {
	t.Parallel()
	client := grantClient(t, newFakeGrantStore())
	_, err := client.ListToolGrants(context.Background(),
		connect.NewRequest(&managementv1.ListToolGrantsRequest{AgentId: "not-a-uuid"}))
	if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", got)
	}
}

// TestUpdateToolGrant_ToggleRoundTrips: grant on persists a row and the response
// reflects granted=true; toggling off removes it and the next list drops it — the
// AC2 persist-and-reload contract at the handler seam.
func TestUpdateToolGrant_ToggleRoundTrips(t *testing.T) {
	t.Parallel()
	store := newFakeGrantStore()
	agentID := registerAgent(store)
	client := grantClient(t, store)

	on, err := client.UpdateToolGrant(context.Background(),
		connect.NewRequest(&managementv1.UpdateToolGrantRequest{
			AgentId: agentID.String(), ToolName: "dice", Granted: true,
		}))
	if err != nil {
		t.Fatalf("UpdateToolGrant(on): %v", err)
	}
	if g := on.Msg.GetGrant(); !g.GetGranted() || g.GetToolName() != "dice" {
		t.Fatalf("on response = %+v, want granted dice", g)
	}
	if _, ok := store.grants[agentID]["dice"]; !ok {
		t.Error("dice grant row not persisted to the store")
	}

	off, err := client.UpdateToolGrant(context.Background(),
		connect.NewRequest(&managementv1.UpdateToolGrantRequest{
			AgentId: agentID.String(), ToolName: "dice", Granted: false,
		}))
	if err != nil {
		t.Fatalf("UpdateToolGrant(off): %v", err)
	}
	if off.Msg.GetGrant().GetGranted() {
		t.Error("off response should report granted=false")
	}
	if _, ok := store.grants[agentID]["dice"]; ok {
		t.Error("dice grant row should be removed after toggle off")
	}
}

// TestUpdateToolGrant_ConfigRoundTrips proves the per-grant scope config
// round-trips through UpdateToolGrant → ListToolGrants even though dice's UI shows
// no scope editor (AC3): the API is scope-capable regardless of the Tool's editor.
func TestUpdateToolGrant_ConfigRoundTrips(t *testing.T) {
	t.Parallel()
	store := newFakeGrantStore()
	agentID := registerAgent(store)
	client := grantClient(t, store)

	scope := `{"scope":"self"}`
	resp, err := client.UpdateToolGrant(context.Background(),
		connect.NewRequest(&managementv1.UpdateToolGrantRequest{
			AgentId: agentID.String(), ToolName: "dice", Granted: true, Config: scope,
		}))
	if err != nil {
		t.Fatalf("UpdateToolGrant(config): %v", err)
	}
	assertScopeSelf(t, resp.Msg.GetGrant().GetConfig())

	list, err := client.ListToolGrants(context.Background(),
		connect.NewRequest(&managementv1.ListToolGrantsRequest{AgentId: agentID.String()}))
	if err != nil {
		t.Fatalf("ListToolGrants: %v", err)
	}
	assertScopeSelf(t, list.Msg.GetGrants()[0].GetConfig())
}

// assertScopeSelf checks a config JSON string carries scope=self (semantic, since
// jsonb/JSON reserialization may reorder or respace).
func assertScopeSelf(t *testing.T, cfg string) {
	t.Helper()
	if cfg == "" {
		t.Fatal("config round-trip lost the scope blob")
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(cfg), &got); err != nil {
		t.Fatalf("config not valid JSON: %v (%q)", err, cfg)
	}
	if got["scope"] != "self" {
		t.Errorf("config = %+v, want scope=self", got)
	}
}

func TestUpdateToolGrant_UnknownToolRejected(t *testing.T) {
	t.Parallel()
	client := grantClient(t, newFakeGrantStore())
	_, err := client.UpdateToolGrant(context.Background(),
		connect.NewRequest(&managementv1.UpdateToolGrantRequest{
			AgentId: uuid.New().String(), ToolName: "not_a_tool", Granted: true,
		}))
	if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
		t.Errorf("code = %v, want InvalidArgument for an unregistered tool", got)
	}
}

func TestUpdateToolGrant_InvalidConfigRejected(t *testing.T) {
	t.Parallel()
	store := newFakeGrantStore()
	agentID := registerAgent(store)
	client := grantClient(t, store)
	_, err := client.UpdateToolGrant(context.Background(),
		connect.NewRequest(&managementv1.UpdateToolGrantRequest{
			AgentId: agentID.String(), ToolName: "dice", Granted: true, Config: "{not json",
		}))
	if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
		t.Errorf("code = %v, want InvalidArgument for malformed config", got)
	}
}

func TestUpdateToolGrant_InvalidAgentID(t *testing.T) {
	t.Parallel()
	client := grantClient(t, newFakeGrantStore())
	_, err := client.UpdateToolGrant(context.Background(),
		connect.NewRequest(&managementv1.UpdateToolGrantRequest{AgentId: "nope", ToolName: "dice", Granted: true}))
	if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", got)
	}
}

// TestUpdateToolGrant_RevokeIsIdempotent: revoking a Tool the Agent never held
// succeeds (the desired end state already holds), so a double-toggle-off never
// errors.
func TestUpdateToolGrant_RevokeIsIdempotent(t *testing.T) {
	t.Parallel()
	store := newFakeGrantStore()
	agentID := registerAgent(store)
	client := grantClient(t, store)
	if _, err := client.UpdateToolGrant(context.Background(),
		connect.NewRequest(&managementv1.UpdateToolGrantRequest{
			AgentId: agentID.String(), ToolName: "dice", Granted: false,
		})); err != nil {
		t.Errorf("revoking an ungranted Tool should succeed, got %v", err)
	}
}

// denyAuth rejects every session — mounts NewAuthInterceptor into a deny-all gate.
type denyAuth struct{}

func (denyAuth) AuthenticateSession(context.Context, string) (storage.User, error) {
	return storage.User{}, storage.ErrNotFound
}

// TestToolGrant_AuthGatesBothLikeSiblings (AC5, auth half): with the auth
// interceptor mounted and no valid session, BOTH grant RPCs — the read and the
// write — are rejected Unauthenticated, exactly like the sibling UpdateAgent
// mutation. The whole management API is gated (ADR-0016); the list read being
// side-effect-free exempts it from CSRF, not from auth.
func TestToolGrant_AuthGatesBothLikeSiblings(t *testing.T) {
	t.Parallel()
	client := campaignClientServe(t, rpc.NewCampaignServerWith(grantStores(newFakeGrantStore())),
		connect.WithInterceptors(auth.NewAuthInterceptor(denyAuth{})),
	)
	ctx := context.Background()

	_, listErr := client.ListToolGrants(ctx, connect.NewRequest(&managementv1.ListToolGrantsRequest{AgentId: uuid.New().String()}))
	_, updateErr := client.UpdateToolGrant(ctx, connect.NewRequest(&managementv1.UpdateToolGrantRequest{AgentId: uuid.New().String(), ToolName: "dice", Granted: true}))
	_, siblingErr := client.UpdateAgent(ctx, connect.NewRequest(&managementv1.UpdateAgentRequest{Id: uuid.New().String()}))

	for name, err := range map[string]error{"ListToolGrants": listErr, "UpdateToolGrant": updateErr, "UpdateAgent(sibling)": siblingErr} {
		if got := connect.CodeOf(err); got != connect.CodeUnauthenticated {
			t.Errorf("%s code = %v, want Unauthenticated (whole API is auth-gated)", name, got)
		}
	}
}

// TestToolGrant_CSRFGuardsMutationNotRead (AC5, CSRF half): with the CSRF
// interceptor mounted and no double-submit token, the state-changing
// UpdateToolGrant is rejected PermissionDenied exactly like the sibling
// UpdateAgent mutation, while the side-effect-free ListToolGrants (NO_SIDE_EFFECTS)
// is exempt and reaches the handler.
func TestToolGrant_CSRFGuardsMutationNotRead(t *testing.T) {
	t.Parallel()
	client := campaignClientServe(t, rpc.NewCampaignServerWith(grantStores(newFakeGrantStore())),
		connect.WithInterceptors(auth.NewCSRFInterceptor()),
	)
	ctx := context.Background()

	// The write is CSRF-guarded — no token → PermissionDenied, like the sibling.
	_, updateErr := client.UpdateToolGrant(ctx, connect.NewRequest(&managementv1.UpdateToolGrantRequest{AgentId: uuid.New().String(), ToolName: "dice", Granted: true}))
	if got := connect.CodeOf(updateErr); got != connect.CodePermissionDenied {
		t.Errorf("UpdateToolGrant code = %v, want PermissionDenied (CSRF-guarded mutation)", got)
	}
	_, siblingErr := client.UpdateAgent(ctx, connect.NewRequest(&managementv1.UpdateAgentRequest{Id: uuid.New().String()}))
	if got := connect.CodeOf(siblingErr); got != connect.CodePermissionDenied {
		t.Errorf("UpdateAgent(sibling) code = %v, want PermissionDenied — parity check", got)
	}

	// The read is exempt — no token still reaches the handler (returns its own
	// result, never PermissionDenied).
	if _, err := client.ListToolGrants(ctx, connect.NewRequest(&managementv1.ListToolGrantsRequest{AgentId: uuid.New().String()})); connect.CodeOf(err) == connect.CodePermissionDenied {
		t.Error("ListToolGrants must be CSRF-exempt (NO_SIDE_EFFECTS read)")
	}
}

// The tests below pin the grant-editor half of the Butler-only rule (ADR-0071):
// web_search is listed for and grantable to the Butler alone.

func registerAgentWithRole(store *fakeGrantStore, role storage.AgentRole) uuid.UUID {
	id := uuid.New()
	store.agents[id] = storage.Agent{ID: id, Role: role}
	return id
}

func listedTools(t *testing.T, client managementv1connect.CampaignServiceClient, agentID uuid.UUID) []*managementv1.ToolGrant {
	t.Helper()
	resp, err := client.ListToolGrants(context.Background(),
		connect.NewRequest(&managementv1.ListToolGrantsRequest{AgentId: agentID.String()}))
	if err != nil {
		t.Fatalf("ListToolGrants: %v", err)
	}
	return resp.Msg.GetGrants()
}

// TestListToolGrants_ButlerSeesWebSearch: the Butler's catalog is the full
// built-in registry, web_search included, with its description as hint text and
// no scope control.
func TestListToolGrants_ButlerSeesWebSearch(t *testing.T) {
	t.Parallel()
	store := newFakeGrantStore()
	butler := registerAgentWithRole(store, storage.AgentRoleButler)
	client := grantClient(t, store)

	grants := listedTools(t, client, butler)
	wantNames := []string{
		"create_character", "create_node", "create_npc",
		"dice",
		"get_campaign", "get_session_state", "glyphoxa_help",
		"kg_query",
		"list_agents", "list_characters", "list_highlights", "list_proposals", "list_scenes", "list_voices",
		"locate_entity",
		"manage_edge",
		"prepare_scene",
		"recap", "remember_knowledge",
		"set_agent_mute", "set_party_marker", "set_recording", "set_standin", "set_tool_grant", "switch_scene",
		"transcript_search",
		"update_agent", "update_campaign", "update_character", "update_node",
		"web_search", "whats_nearby",
	}
	if len(grants) != len(wantNames) {
		t.Fatalf("Butler catalog = %+v, want %v", grants, wantNames)
	}
	var ws *managementv1.ToolGrant
	for i, g := range grants {
		if g.GetToolName() != wantNames[i] {
			t.Errorf("catalog[%d] = %q, want %q", i, g.GetToolName(), wantNames[i])
		}
		if g.GetToolName() == "web_search" {
			ws = g
		}
	}
	if ws == nil || ws.GetGranted() || ws.GetSupportsScope() || ws.GetDescription() == "" {
		t.Errorf("web_search entry = %+v, want ungranted, scope-less, described", ws)
	}

	// The Butler can be granted it, and the grant reads back.
	resp, err := client.UpdateToolGrant(context.Background(), connect.NewRequest(&managementv1.UpdateToolGrantRequest{
		AgentId: butler.String(), ToolName: "web_search", Granted: true,
	}))
	if err != nil {
		t.Fatalf("UpdateToolGrant(on) for the Butler: %v", err)
	}
	if !resp.Msg.GetGrant().GetGranted() || resp.Msg.GetGrant().GetToolName() != "web_search" {
		t.Errorf("grant = %+v, want web_search granted", resp.Msg.GetGrant())
	}
	var foundGranted bool
	for _, g := range listedTools(t, client, butler) {
		if g.GetToolName() == "web_search" && g.GetGranted() {
			foundGranted = true
		}
	}
	if !foundGranted {
		t.Error("web_search should list as granted for the Butler")
	}
}

// TestListToolGrants_CharacterSeesWebSearch: ADR-0071 amendment makes
// web_search opt-in for Character NPCs too — listed as ungranted by default and
// toggleable on/off.
func TestListToolGrants_CharacterSeesWebSearch(t *testing.T) {
	t.Parallel()
	store := newFakeGrantStore()
	character := registerAgentWithRole(store, storage.AgentRoleCharacter)
	client := grantClient(t, store)

	grants := listedTools(t, client, character)
	if len(grants) != 15 {
		t.Fatalf("Character catalog has %d entries, want 15 (8 core + 7 NPC-opt-in read/help)", len(grants))
	}
	var ws *managementv1.ToolGrant
	for _, g := range grants {
		if g.GetToolName() == "web_search" {
			ws = g
		}
	}
	if ws == nil || ws.GetGranted() || ws.GetSupportsScope() {
		t.Fatalf("web_search entry = %+v, want ungranted, scope-less", ws)
	}

	// Granting web_search to a Character NPC succeeds and reads back as granted.
	resp, err := client.UpdateToolGrant(context.Background(), connect.NewRequest(&managementv1.UpdateToolGrantRequest{
		AgentId: character.String(), ToolName: "web_search", Granted: true,
	}))
	if err != nil {
		t.Fatalf("UpdateToolGrant(on) for Character NPC: %v", err)
	}
	if !resp.Msg.GetGrant().GetGranted() || resp.Msg.GetGrant().GetToolName() != "web_search" {
		t.Errorf("grant = %+v, want web_search granted", resp.Msg.GetGrant())
	}
	var wsGranted bool
	for _, g := range listedTools(t, client, character) {
		if g.GetToolName() == "web_search" && g.GetGranted() {
			wsGranted = true
		}
	}
	if !wsGranted {
		t.Error("web_search should list as granted for the Character NPC")
	}

	// Revoking web_search on a Character NPC clears it idempotently.
	for attempt := 1; attempt <= 2; attempt++ {
		resp, err := client.UpdateToolGrant(context.Background(), connect.NewRequest(&managementv1.UpdateToolGrantRequest{
			AgentId: character.String(), ToolName: "web_search", Granted: false,
		}))
		if err != nil {
			t.Fatalf("revoke #%d: %v", attempt, err)
		}
		if g := resp.Msg.GetGrant(); g.GetToolName() != "web_search" || g.GetGranted() {
			t.Errorf("revoke #%d: grant = %+v, want web_search ungranted", attempt, g)
		}
	}
	rows, err := store.ListToolGrants(context.Background(), character)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Errorf("web_search row survived revoke: %+v", rows)
	}
}

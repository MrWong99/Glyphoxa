//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/audit"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestMCP_EndToEnd_StreamableHTTP_Visibility_Scopes_And_Proposals pins Issue #731
// end-to-end against real Postgres (pg17) and real managementMounts:
//  1. /mcp emits Access-Control-Allow-Origin: *, NEVER Access-Control-Allow-Credentials,
//     and rejects browser session cookies (401).
//  2. A player-visibility token with kg:read+recap:read can initialize, list only
//     permitted tools, search public KG nodes (never seeing gm_private nodes,
//     gm_private aspects, or hits matched only by gm_private aspect text), list
//     only public maps, get only public pins (excluding gm_private pins and pins
//     anchored to gm_private nodes), and search transcripts.
//  3. Calling write tools without kg:write / map:write returns insufficient_scope
//     and records an audited permission_denied row under source="mcp".
//  4. A gm-visibility token with all scopes sees gm_private nodes/aspects/maps/pins,
//     submits a Knowledge Proposal via remember_knowledge (ADR-0052 — creates a
//     pending proposal under surface="chat" without mutating kg_node directly),
//     and updates the live Voice Session's Party Marker via set_party_marker.
func TestMCP_EndToEnd_StreamableHTTP_Visibility_Scopes_And_Proposals(t *testing.T) {
	ctx := context.Background()
	store := bootMigratedStore(t)
	log := slog.New(slog.DiscardHandler)

	if _, err := store.SyncPlans(ctx, []storage.PlanSpec{{
		Slug:        "trial",
		DisplayName: "Trial",
		KeySource:   "platform",
		Limits:      json.RawMessage(`{}`),
	}}, false); err != nil {
		t.Fatalf("sync trial plan: %v", err)
	}

	const sessionTok = "e2e-mcp-gm-session"
	prov, err := store.ProvisionSignup(ctx, storage.SignupParams{
		User:       storage.UpsertUserParams{DiscordUserID: "731000000000000001", Name: "MCP GM"},
		TenantName: "MCP Table",
		Session:    storage.NewSession{Token: sessionTok, ExpiresAt: time.Now().Add(time.Hour)},
		PlanSlug:   "trial",
	})
	if err != nil {
		t.Fatalf("ProvisionSignup: %v", err)
	}

	campID, err := store.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: prov.Tenant.ID, Name: "Curse of Strahd", System: "dnd5e", Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if err := store.SetActiveCampaign(ctx, prov.User.DiscordUserID, campID); err != nil {
		t.Fatalf("SetActiveCampaign: %v", err)
	}

	// Seed public + gm_private KG nodes (plus a gm_private aspect on the public node).
	pubNode, err := store.CreateNode(ctx, storage.NewKGNode{
		CampaignID: campID, Type: storage.KGNodeNPC, Name: "Bartender Urwin",
		Body: "Runs the Blue Water Inn in Vallaki.",
	})
	if err != nil {
		t.Fatalf("CreateNode public: %v", err)
	}
	if err := store.ReplaceNodeAspects(ctx, campID, pubNode.ID, storage.KGNodeAspectWrite{
		Rows: []storage.NewKGNodeAspect{
			{Key: "Role", Value: "Innkeeper", GMPrivate: false},
			{Key: "Secret", Value: "Wereraven leader of the Keepers of the Feather", GMPrivate: true},
		},
	}); err != nil {
		t.Fatalf("ReplaceNodeAspects: %v", err)
	}
	secNode, err := store.CreateNode(ctx, storage.NewKGNode{
		CampaignID: campID, Type: storage.KGNodeNPC, Name: "Fiona Wachter Cultist",
		Body: "Secretly worships Strahd in Vallaki.", GMPrivate: true,
	})
	if err != nil {
		t.Fatalf("CreateNode gm_private: %v", err)
	}

	// Seed public + gm_private maps and public + gm_private + secret-node-anchored pins.
	pubMap, err := store.CreateMap(ctx, storage.NewCampaignMap{
		CampaignID: campID, Name: "Vallaki Town", BlobKey: "maps/vallaki.png",
		WidthPx: 1000, HeightPx: 1000, ExternalSource: "foundry", ExternalID: "Scene.vallaki",
	})
	if err != nil {
		t.Fatalf("CreateMap public: %v", err)
	}
	secMap, err := store.CreateMap(ctx, storage.NewCampaignMap{
		CampaignID: campID, Name: "Wachterhaus Basement", BlobKey: "maps/basement.png",
		WidthPx: 800, HeightPx: 800, GMPrivate: true, ExternalSource: "foundry", ExternalID: "Scene.basement",
	})
	if err != nil {
		t.Fatalf("CreateMap gm_private: %v", err)
	}
	if _, err := store.CreatePin(ctx, storage.NewMapPin{
		CampaignID: campID, MapID: pubMap.ID, NodeID: pubNode.ID,
		LabelOverride: "Blue Water Inn", X: 0.3, Y: 0.4, ExternalSource: "foundry", ExternalID: "Note.inn",
	}); err != nil {
		t.Fatalf("CreatePin public: %v", err)
	}
	if _, err := store.CreatePin(ctx, storage.NewMapPin{
		CampaignID: campID, MapID: pubMap.ID, NodeID: secNode.ID,
		LabelOverride: "Cult Meeting", X: 0.7, Y: 0.8,
	}); err != nil {
		t.Fatalf("CreatePin anchored to gm_private node: %v", err)
	}
	rookeryNode, err := store.CreateNode(ctx, storage.NewKGNode{
		CampaignID: campID, Type: storage.KGNodeLocation, Name: "Inn Loft",
		Body: "Upstairs attic.",
	})
	if err != nil {
		t.Fatalf("CreateNode rookery: %v", err)
	}
	if _, err := store.CreatePin(ctx, storage.NewMapPin{
		CampaignID: campID, MapID: pubMap.ID, NodeID: rookeryNode.ID,
		LabelOverride: "Hidden Rookery", GMPrivate: true, X: 0.5, Y: 0.5,
	}); err != nil {
		t.Fatalf("CreatePin gm_private: %v", err)
	}

	// Seed an ended voice session with transcript + a running voice session for Party Marker.
	endedSess, err := store.CreateVoiceSession(ctx, campID)
	if err != nil {
		t.Fatalf("CreateVoiceSession ended: %v", err)
	}
	if err := store.UpsertTranscriptLine(ctx, storage.TranscriptLine{
		VoiceSessionID: endedSess.ID, CampaignID: campID, LineID: "line-1", Who: "Urwin", Kind: "npc",
		Text: "Beware the festival of the blazing sun in Vallaki.", TS: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("UpsertTranscriptLine: %v", err)
	}
	if _, err := store.CloseVoiceSession(ctx, endedSess.ID, storage.VoiceSessionEnded, 1, nil); err != nil {
		t.Fatalf("CloseVoiceSession: %v", err)
	}
	liveSess, err := store.CreateVoiceSession(ctx, campID)
	if err != nil {
		t.Fatalf("CreateVoiceSession live: %v", err)
	}

	t.Setenv("GLYPHOXA_RATE_LIMIT", "off")
	auditRec := audit.NewRecorder(store, log)
	t.Cleanup(auditRec.Shutdown)

	sessions := session.NewIntentControl(store, log, session.IntentControlConfig{})
	mounts := managementMounts(t.Context(), store, nil, nil, nil, log,
		sessions, nil, nil, nil, nil, nil, nil, nil, nil, "", auth.AdmissionOpen,
		auth.PlatformAdmins{}, "trial", auth.SignupPolicy{}, nil,
		newOffSessionMetering(auth.AdmissionOpen, store, log), llmbuild.DeploymentDefault{}, auditRec)

	mux := http.NewServeMux()
	for _, m := range mounts {
		mux.Handle(m.Path, m.Handler)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	gmCookie := &http.Cookie{Name: auth.SessionCookieName, Value: sessionTok}
	const csrfTok = "e2e-mcp-csrf"
	rpcClient := managementv1connect.NewCampaignServiceClient(
		&http.Client{Transport: cookieHeaderTransport{base: http.DefaultTransport, cookie: gmCookie, csrf: csrfTok}},
		srv.URL+"/api",
	)

	// Mint player read-only token and GM full-scope token via real Connect RPC.
	playerTokResp, err := rpcClient.CreateMachineToken(ctx, connect.NewRequest(&managementv1.CreateMachineTokenRequest{
		CampaignId: campID.String(),
		Name:       "Player MCP",
		Visibility: storage.TokenVisibilityPlayer,
		Scopes:     []string{storage.TokenScopeKGRead, storage.TokenScopeRecapRead},
	}))
	if err != nil {
		t.Fatalf("CreateMachineToken player: %v", err)
	}
	playerToken := playerTokResp.Msg.GetRawToken()

	gmTokResp, err := rpcClient.CreateMachineToken(ctx, connect.NewRequest(&managementv1.CreateMachineTokenRequest{
		CampaignId: campID.String(),
		Name:       "GM MCP",
		Visibility: storage.TokenVisibilityGM,
		Scopes:     []string{storage.TokenScopeKGRead, storage.TokenScopeKGWrite, storage.TokenScopeMapWrite, storage.TokenScopeRecapRead},
	}))
	if err != nil {
		t.Fatalf("CreateMachineToken gm: %v", err)
	}
	gmToken := gmTokResp.Msg.GetRawToken()

	// 1. Cookie-only request to /mcp is rejected 401 with ACAO: * and NO ACAC.
	cookieReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	cookieReq.AddCookie(gmCookie)
	cookieResp, err := http.DefaultClient.Do(cookieReq)
	if err != nil {
		t.Fatalf("cookie POST /mcp: %v", err)
	}
	_ = cookieResp.Body.Close()
	if cookieResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cookie-only /mcp status = %d, want 401", cookieResp.StatusCode)
	}
	if cookieResp.Header.Get("Access-Control-Allow-Origin") != "*" || cookieResp.Header.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("unexpected CORS headers: ACAO=%q ACAC=%q",
			cookieResp.Header.Get("Access-Control-Allow-Origin"),
			cookieResp.Header.Get("Access-Control-Allow-Credentials"))
	}

	callMCP := func(token string, body map[string]any) string {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /mcp status = %d, want 200 (body=%s)", resp.StatusCode, b)
		}
		return string(b)
	}

	// 2. Player Streamable HTTP MCP flow: initialize -> kg_query -> list_maps -> get_map_pins -> transcript_search.
	initOut := callMCP(playerToken, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-06-18"},
	})
	if !strings.Contains(initOut, `"glyphoxa"`) {
		t.Fatalf("initialize missing serverInfo: %s", initOut)
	}

	// Search for "Vallaki": player sees Urwin + public Innkeeper aspect, NEVER Fiona Wachter or Wereraven secret!
	kgPlayerOut := callMCP(playerToken, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "kg_query", "arguments": map[string]any{"query": "Vallaki"}},
	})
	if !strings.Contains(kgPlayerOut, "Bartender Urwin") || !strings.Contains(kgPlayerOut, "Innkeeper") {
		t.Fatalf("player kg_query missing public node/aspect: %s", kgPlayerOut)
	}
	if strings.Contains(kgPlayerOut, "Fiona Wachter") || strings.Contains(kgPlayerOut, "Wereraven") {
		t.Fatalf("player kg_query leaked gm_private content: %s", kgPlayerOut)
	}

	// Searching directly for the gm_private aspect keyword ("Wereraven") returns 0 hits for player (fts_public)!
	kgSecretSearch := callMCP(playerToken, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "kg_query", "arguments": map[string]any{"query": "Wereraven"}},
	})
	if strings.Contains(kgSecretSearch, "Bartender Urwin") {
		t.Fatalf("player kg_query matched gm_private aspect text: %s", kgSecretSearch)
	}

	// Player list_maps excludes Wachterhaus Basement; get_map_pins masks secMap and excludes hidden/secret-node pins.
	mapsPlayerOut := callMCP(playerToken, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{"name": "list_maps"},
	})
	if !strings.Contains(mapsPlayerOut, "Vallaki Town") || strings.Contains(mapsPlayerOut, "Wachterhaus Basement") {
		t.Fatalf("player list_maps visibility failure: %s", mapsPlayerOut)
	}

	secMapOut := callMCP(playerToken, map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "tools/call",
		"params": map[string]any{"name": "get_map_pins", "arguments": map[string]any{"map_id": secMap.ID.String()}},
	})
	if !strings.Contains(secMapOut, `"isError":true`) || !strings.Contains(secMapOut, "map not found") {
		t.Fatalf("player get_map_pins on gm_private map did not mask: %s", secMapOut)
	}

	pubPinsOut := callMCP(playerToken, map[string]any{
		"jsonrpc": "2.0", "id": 6, "method": "tools/call",
		"params": map[string]any{"name": "get_map_pins", "arguments": map[string]any{"external_id": "Scene.vallaki"}},
	})
	if !strings.Contains(pubPinsOut, "Blue Water Inn") || strings.Contains(pubPinsOut, "Cult Meeting") || strings.Contains(pubPinsOut, "Hidden Rookery") {
		t.Fatalf("player get_map_pins leaked private/secret-node pins: %s", pubPinsOut)
	}

	// Transcript search finds recorded line.
	trOut := callMCP(playerToken, map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": "transcript_search", "arguments": map[string]any{"query": "blazing sun"}},
	})
	if !strings.Contains(trOut, "festival of the blazing sun") {
		t.Fatalf("transcript_search missed recorded line: %s", trOut)
	}

	// 3. Scope denial for player read-only token on remember_knowledge.
	denyOut := callMCP(playerToken, map[string]any{
		"jsonrpc": "2.0", "id": 8, "method": "tools/call",
		"params": map[string]any{
			"name":      "remember_knowledge",
			"arguments": map[string]any{"kind": "fact", "subject": "Urwin", "fact": "Makes great wine"},
		},
	})
	if !strings.Contains(denyOut, "insufficient_scope") {
		t.Fatalf("expected insufficient_scope denial, got: %s", denyOut)
	}

	// 4. GM token sees gm_private node + aspect, files Knowledge Proposal (ADR-0052), and sets Party Marker.
	kgGMOut := callMCP(gmToken, map[string]any{
		"jsonrpc": "2.0", "id": 9, "method": "tools/call",
		"params": map[string]any{"name": "kg_query", "arguments": map[string]any{"query": "Vallaki"}},
	})
	if !strings.Contains(kgGMOut, "Fiona Wachter") || !strings.Contains(kgGMOut, "Wereraven") {
		t.Fatalf("GM kg_query missing gm_private entries: %s", kgGMOut)
	}

	nodesBefore, err := store.ListNodes(ctx, campID)
	if err != nil {
		t.Fatalf("ListNodes before proposal: %v", err)
	}

	propOut := callMCP(gmToken, map[string]any{
		"jsonrpc": "2.0", "id": 10, "method": "tools/call",
		"params": map[string]any{
			"name":      "remember_knowledge",
			"arguments": map[string]any{"kind": "node", "node_type": "location", "name": "Amber Temple", "body": "Ancient mountain vault."},
		},
	})
	if !strings.Contains(propOut, `"proposed"`) {
		t.Fatalf("remember_knowledge failed: %s", propOut)
	}

	// Confirm canon kg_node was NOT mutated directly, and pending proposal exists with surface="chat".
	nodesAfter, err := store.ListNodes(ctx, campID)
	if err != nil {
		t.Fatalf("ListNodes after proposal: %v", err)
	}
	if len(nodesAfter) != len(nodesBefore) {
		t.Fatalf("remember_knowledge mutated kg_node directly (before=%d after=%d), violating ADR-0052", len(nodesBefore), len(nodesAfter))
	}
	pending, err := store.ListPendingKnowledgeProposals(ctx, campID)
	if err != nil || len(pending) != 1 || pending[0].Surface != storage.ProposalSurfaceChat {
		t.Fatalf("expected 1 pending chat-surface proposal, got (%+v, %v)", pending, err)
	}

	// Set Party Marker via MCP set_party_marker and confirm persisted in Postgres.
	pmOut := callMCP(gmToken, map[string]any{
		"jsonrpc": "2.0", "id": 11, "method": "tools/call",
		"params": map[string]any{
			"name": "set_party_marker",
			"arguments": map[string]any{
				"external_id": "Scene.vallaki", "pin_external_id": "Note.inn", "x": 0.3, "y": 0.4,
			},
		},
	})
	if !strings.Contains(pmOut, pubMap.ID.String()) {
		t.Fatalf("set_party_marker failed: %s", pmOut)
	}
	pm, err := store.GetPartyMarker(ctx, campID, liveSess.ID)
	if err != nil || !pm.MapID.Valid || pm.MapID.UUID != pubMap.ID || !pm.PinID.Valid {
		t.Fatalf("persisted PartyMarker mismatch: (%+v, %v)", pm, err)
	}

	// 5. Audit Trail contains source="mcp" rows (denial + 2 mutations) without leaking secrets or prose.
	auditRec.Shutdown()
	events, err := store.ListAuditEvents(ctx, storage.AuditFilter{TenantID: &prov.Tenant.ID})
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	var mcpEvents []storage.AuditEvent
	for _, ev := range events {
		if ev.Source == storage.AuditSourceMCP {
			mcpEvents = append(mcpEvents, ev)
		}
	}
	if len(mcpEvents) < 3 {
		t.Fatalf("expected >= 3 mcp audit events, got %d", len(mcpEvents))
	}
	audJSON, _ := json.Marshal(mcpEvents)
	if strings.Contains(string(audJSON), gmToken) || strings.Contains(string(audJSON), playerToken) || strings.Contains(string(audJSON), "Ancient mountain vault") {
		t.Fatalf("audit trail leaked token secret or proposal prose: %s", audJSON)
	}
}

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/bridge"
	"github.com/MrWong99/Glyphoxa/internal/glyphoxatools"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/recap"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
)

type recordedAudit struct {
	events []storage.AuditEvent
}

func (r *recordedAudit) Record(_ context.Context, ev storage.AuditEvent) {
	r.events = append(r.events, ev)
}

type fakeRecapEngine struct {
	text string
	err  error
	got  []uuid.UUID
}

func (f *fakeRecapEngine) Recap(_ context.Context, sessionIDs []uuid.UUID) (recap.Result, error) {
	f.got = append([]uuid.UUID(nil), sessionIDs...)
	if f.err != nil {
		return recap.Result{}, f.err
	}
	return recap.Result{Text: f.text, SessionIDs: sessionIDs}, nil
}

type fakeMCPStore struct {
	tokensByHash map[string]storage.MachineToken
	nodes        []storage.KGNode
	transcripts  []storage.TranscriptLine
	sessions     []storage.VoiceSession
	liveSession  map[uuid.UUID]storage.VoiceSession
	maps         map[uuid.UUID]storage.CampaignMap
	pins         map[uuid.UUID]storage.MapPin
	butlers      map[uuid.UUID]storage.Agent

	partyMarker map[uuid.UUID]storage.PartyMarker
	proposals   []struct {
		campaignID uuid.UUID
		agentID    uuid.UUID
		payload    []byte
		surface    storage.ProposalSurface
	}
}

func newFakeMCPStore() *fakeMCPStore {
	return &fakeMCPStore{
		tokensByHash: map[string]storage.MachineToken{},
		liveSession:  map[uuid.UUID]storage.VoiceSession{},
		maps:         map[uuid.UUID]storage.CampaignMap{},
		pins:         map[uuid.UUID]storage.MapPin{},
		butlers:      map[uuid.UUID]storage.Agent{},
		partyMarker:  map[uuid.UUID]storage.PartyMarker{},
	}
}

func (f *fakeMCPStore) AuthenticateMachineToken(_ context.Context, tokenHash string) (storage.MachineToken, error) {
	tok, ok := f.tokensByHash[tokenHash]
	if !ok {
		return storage.MachineToken{}, storage.ErrNotFound
	}
	return tok, nil
}

func (f *fakeMCPStore) SearchNodes(_ context.Context, campaignID uuid.UUID, _ string, limit int) ([]storage.KGNode, error) {
	var out []storage.KGNode
	for _, n := range f.nodes {
		if n.CampaignID == campaignID {
			out = append(out, n)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

func (f *fakeMCPStore) SearchPublicNodes(_ context.Context, campaignID uuid.UUID, _ string, limit int) ([]storage.KGNode, error) {
	var out []storage.KGNode
	for _, n := range f.nodes {
		if n.CampaignID != campaignID || n.GMPrivate {
			continue
		}
		cp := n
		cp.Aspects = nil
		for _, a := range n.Aspects {
			if !a.GMPrivate {
				cp.Aspects = append(cp.Aspects, a)
			}
		}
		out = append(out, cp)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (f *fakeMCPStore) SearchTranscriptLines(_ context.Context, _ uuid.UUID, _ string, limit int) ([]storage.TranscriptLine, error) {
	if len(f.transcripts) > limit {
		return f.transcripts[:limit], nil
	}
	return f.transcripts, nil
}

func (f *fakeMCPStore) ListVoiceSessions(_ context.Context, campaignID uuid.UUID, limit int) ([]storage.VoiceSession, error) {
	var out []storage.VoiceSession
	for _, vs := range f.sessions {
		if vs.CampaignID == campaignID {
			out = append(out, vs)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

func (f *fakeMCPStore) ListMaps(_ context.Context, campaignID uuid.UUID) ([]storage.CampaignMap, error) {
	var out []storage.CampaignMap
	for _, m := range f.maps {
		if m.CampaignID == campaignID {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeMCPStore) ListPlayerMaps(_ context.Context, campaignID uuid.UUID) ([]storage.CampaignMap, error) {
	var out []storage.CampaignMap
	for _, m := range f.maps {
		if m.CampaignID == campaignID && !m.GMPrivate {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeMCPStore) GetMap(_ context.Context, campaignID, id uuid.UUID) (storage.CampaignMap, error) {
	m, ok := f.maps[id]
	if !ok || m.CampaignID != campaignID {
		return storage.CampaignMap{}, storage.ErrNotFound
	}
	return m, nil
}

func (f *fakeMCPStore) ResolveMapByExternalID(_ context.Context, campaignID uuid.UUID, source, externalID string) (storage.CampaignMap, error) {
	for _, m := range f.maps {
		if m.CampaignID == campaignID && m.ExternalSource == source && m.ExternalID == externalID {
			return m, nil
		}
	}
	return storage.CampaignMap{}, storage.ErrNotFound
}

func (f *fakeMCPStore) ListPins(_ context.Context, campaignID, mapID uuid.UUID) ([]storage.MapPin, error) {
	var out []storage.MapPin
	for _, p := range f.pins {
		if p.CampaignID == campaignID && p.MapID == mapID {
			out = append(out, p)
		}
	}
	return out, nil
}

func (f *fakeMCPStore) ListPlayerPins(_ context.Context, campaignID, mapID uuid.UUID) ([]storage.MapPin, error) {
	var out []storage.MapPin
	for _, p := range f.pins {
		if p.CampaignID == campaignID && p.MapID == mapID && !p.Hidden() {
			out = append(out, p)
		}
	}
	return out, nil
}

func (f *fakeMCPStore) GetPin(_ context.Context, campaignID, id uuid.UUID) (storage.MapPin, error) {
	p, ok := f.pins[id]
	if !ok || p.CampaignID != campaignID {
		return storage.MapPin{}, storage.ErrNotFound
	}
	return p, nil
}

func (f *fakeMCPStore) ResolvePinByExternalID(_ context.Context, campaignID, mapID uuid.UUID, source, externalID string) (storage.MapPin, error) {
	for _, p := range f.pins {
		if p.CampaignID == campaignID && p.MapID == mapID && p.ExternalSource == source && p.ExternalID == externalID {
			return p, nil
		}
	}
	return storage.MapPin{}, storage.ErrNotFound
}

func (f *fakeMCPStore) GetRunningVoiceSession(_ context.Context, campaignID uuid.UUID) (storage.VoiceSession, error) {
	vs, ok := f.liveSession[campaignID]
	if !ok {
		return storage.VoiceSession{}, storage.ErrNotFound
	}
	return vs, nil
}

func (f *fakeMCPStore) SetPartyMarker(_ context.Context, _, sessionID uuid.UUID, mapID, pinID uuid.NullUUID, x, y *float64) error {
	f.partyMarker[sessionID] = storage.PartyMarker{MapID: mapID, PinID: pinID, X: x, Y: y}
	return nil
}

func (f *fakeMCPStore) GetButler(_ context.Context, campaignID uuid.UUID) (storage.Agent, error) {
	b, ok := f.butlers[campaignID]
	if !ok {
		return storage.Agent{}, storage.ErrNotFound
	}
	return b, nil
}

func (f *fakeMCPStore) CreateKnowledgeProposal(_ context.Context, campaignID, agentID uuid.UUID, proposedWrite []byte, surface storage.ProposalSurface) error {
	f.proposals = append(f.proposals, struct {
		campaignID uuid.UUID
		agentID    uuid.UUID
		payload    []byte
		surface    storage.ProposalSurface
	}{campaignID: campaignID, agentID: agentID, payload: append([]byte(nil), proposedWrite...), surface: surface})
	return nil
}

func newTestMux(h *Handler) *http.ServeMux {
	mux := http.NewServeMux()
	for pattern, handler := range h.Mounts() {
		mux.Handle(pattern, handler)
	}
	return mux
}

func postMCP(t *testing.T, mux *http.ServeMux, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestMCP_CORS_CookieRejection_AndMethods(t *testing.T) {
	st := newFakeMCPStore()
	mux := newTestMux(&Handler{Store: st})

	// Preflight returns 204, ACAO: *, NEVER ACAC.
	optReq := httptest.NewRequest(http.MethodOptions, "/mcp", nil)
	optReq.Header.Set("Origin", "https://foundry.local:30000")
	optRec := httptest.NewRecorder()
	mux.ServeHTTP(optRec, optReq)
	if optRec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS /mcp status = %d, want 204", optRec.Code)
	}
	if got := optRec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("ACAO = %q, want *", got)
	}
	if got := optRec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("ACAC = %q, MUST be empty", got)
	}

	// GET /mcp returns 405 Method Not Allowed (stateless Streamable HTTP).
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/mcp", nil))
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp status = %d, want 405", getRec.Code)
	}

	// Cookie-only POST /mcp is rejected 401.
	cookieReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	cookieReq.AddCookie(&http.Cookie{Name: "glyphoxa_session", Value: "ignored-browser-session"})
	cookieRec := httptest.NewRecorder()
	mux.ServeHTTP(cookieRec, cookieReq)
	if cookieRec.Code != http.StatusUnauthorized {
		t.Fatalf("cookie-only POST /mcp status = %d, want 401", cookieRec.Code)
	}
}

func TestMCP_Lifecycle_ScopeFiltering_AndVisibility(t *testing.T) {
	st := newFakeMCPStore()
	aud := &recordedAudit{}
	recapEng := &fakeRecapEngine{text: "Last time on Barovia, the party entered the mist."}

	tenantID := uuid.New()
	campaignID := uuid.New()
	butlerID := uuid.New()
	liveSessID := uuid.New()
	endedSessID := uuid.New()
	pubMapID := uuid.New()
	secMapID := uuid.New()
	pubPinID := uuid.New()
	secPinID := uuid.New()
	pubNodeID := uuid.New()
	secNodeID := uuid.New()

	st.butlers[campaignID] = storage.Agent{ID: butlerID, CampaignID: campaignID, Name: "Butler", Role: "butler"}
	st.liveSession[campaignID] = storage.VoiceSession{ID: liveSessID, CampaignID: campaignID, Status: storage.VoiceSessionRunning}
	st.sessions = []storage.VoiceSession{
		{ID: liveSessID, CampaignID: campaignID, Status: storage.VoiceSessionRunning, LineCount: 5},
		{ID: endedSessID, CampaignID: campaignID, Status: storage.VoiceSessionEnded, LineCount: 12},
	}
	st.nodes = []storage.KGNode{
		{
			ID: pubNodeID, CampaignID: campaignID, Type: storage.KGNodeNPC, Name: "Ismark", Body: "Burgomaster's son.",
			Aspects: []storage.KGNodeAspect{
				{Key: "Role", Value: "Ally", GMPrivate: false},
				{Key: "Secret", Value: "Knows Strahd's spy", GMPrivate: true},
			},
		},
		{
			ID: secNodeID, CampaignID: campaignID, Type: storage.KGNodeNPC, Name: "Rahadin", Body: "Dusk elf chamberlain.", GMPrivate: true,
		},
	}
	st.transcripts = []storage.TranscriptLine{
		{VoiceSessionID: endedSessID, Who: "Ismark", Kind: "npc", Text: "Welcome to Barovia.", TS: time.Now().UTC()},
	}
	st.maps[pubMapID] = storage.CampaignMap{ID: pubMapID, CampaignID: campaignID, Name: "Village", ExternalSource: "foundry", ExternalID: "Scene.village"}
	st.maps[secMapID] = storage.CampaignMap{ID: secMapID, CampaignID: campaignID, Name: "Castle Vault", GMPrivate: true, ExternalSource: "foundry", ExternalID: "Scene.vault"}
	st.pins[pubPinID] = storage.MapPin{ID: pubPinID, CampaignID: campaignID, MapID: pubMapID, NodeID: pubNodeID, LabelOverride: "Tavern", X: 0.2, Y: 0.3}
	st.pins[secPinID] = storage.MapPin{ID: secPinID, CampaignID: campaignID, MapID: pubMapID, NodeID: secNodeID, LabelOverride: "Spy Post", GMPrivate: true, X: 0.8, Y: 0.9}

	playerReadTok := "glx_player_read_1111111111111"
	st.tokensByHash[bridge.HashToken(playerReadTok)] = storage.MachineToken{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID,
		Name: "Player Assistant", Visibility: storage.TokenVisibilityPlayer,
		Scopes: []string{storage.TokenScopeKGRead, storage.TokenScopeRecapRead},
	}
	gmAllTok := "glx_gm_all_22222222222222222"
	st.tokensByHash[bridge.HashToken(gmAllTok)] = storage.MachineToken{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID,
		Name: "GM Assistant", Visibility: storage.TokenVisibilityGM,
		Scopes: []string{storage.TokenScopeKGRead, storage.TokenScopeKGWrite, storage.TokenScopeMapWrite, storage.TokenScopeRecapRead},
	}

	mux := newTestMux(&Handler{Store: st, Recap: recapEng, Audit: aud})

	// 1. initialize + notifications/initialized.
	initRec := postMCP(t, mux, playerReadTok, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-06-18"},
	})
	if initRec.Code != http.StatusOK || !strings.Contains(initRec.Body.String(), `"2025-06-18"`) {
		t.Fatalf("initialize failed: code=%d body=%s", initRec.Code, initRec.Body.String())
	}
	notifRec := postMCP(t, mux, playerReadTok, map[string]any{
		"jsonrpc": "2.0", "method": "notifications/initialized",
	})
	if notifRec.Code != http.StatusAccepted {
		t.Fatalf("notifications/initialized status = %d, want 202", notifRec.Code)
	}

	// 2. tools/list for player read-only token excludes write tools.
	listRec := postMCP(t, mux, playerReadTok, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/list",
	})
	if strings.Contains(listRec.Body.String(), "remember_knowledge") || strings.Contains(listRec.Body.String(), "set_party_marker") {
		t.Fatalf("read-only tools/list leaked write tools: %s", listRec.Body.String())
	}

	// 3. Player kg_query excludes gm_private node AND gm_private aspect.
	kgRec := postMCP(t, mux, playerReadTok, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "kg_query", "arguments": map[string]any{"query": "Barovia"}},
	})
	kgBody := kgRec.Body.String()
	if !strings.Contains(kgBody, "Ismark") || strings.Contains(kgBody, "Rahadin") || strings.Contains(kgBody, "Strahd's spy") {
		t.Fatalf("player kg_query visibility leak or missing public node: %s", kgBody)
	}

	// 4. Player list_maps & get_map_pins exclude gm_private map & hidden pin.
	mapsRec := postMCP(t, mux, playerReadTok, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{"name": "list_maps"},
	})
	if !strings.Contains(mapsRec.Body.String(), "Village") || strings.Contains(mapsRec.Body.String(), "Castle Vault") {
		t.Fatalf("player list_maps leaked gm_private map: %s", mapsRec.Body.String())
	}

	secMapPinsRec := postMCP(t, mux, playerReadTok, map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "tools/call",
		"params": map[string]any{"name": "get_map_pins", "arguments": map[string]any{"external_id": "Scene.vault"}},
	})
	if !strings.Contains(secMapPinsRec.Body.String(), `"isError":true`) {
		t.Fatalf("player get_map_pins on gm_private map should error: %s", secMapPinsRec.Body.String())
	}

	pubMapPinsRec := postMCP(t, mux, playerReadTok, map[string]any{
		"jsonrpc": "2.0", "id": 6, "method": "tools/call",
		"params": map[string]any{"name": "get_map_pins", "arguments": map[string]any{"map_id": pubMapID.String()}},
	})
	if !strings.Contains(pubMapPinsRec.Body.String(), "Tavern") || strings.Contains(pubMapPinsRec.Body.String(), "Spy Post") {
		t.Fatalf("player get_map_pins leaked hidden pin: %s", pubMapPinsRec.Body.String())
	}

	// 5. Player transcript_search & recap succeed.
	trRec := postMCP(t, mux, playerReadTok, map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": "transcript_search", "arguments": map[string]any{"query": "Barovia"}},
	})
	if !strings.Contains(trRec.Body.String(), "Welcome to Barovia") {
		t.Fatalf("transcript_search failed: %s", trRec.Body.String())
	}

	recapRec := postMCP(t, mux, playerReadTok, map[string]any{
		"jsonrpc": "2.0", "id": 8, "method": "tools/call",
		"params": map[string]any{"name": "recap", "arguments": map[string]any{"sessions": 1}},
	})
	if !strings.Contains(recapRec.Body.String(), "entered the mist") || len(recapEng.got) != 1 || recapEng.got[0] != endedSessID {
		t.Fatalf("recap failed: body=%s gotSessions=%v", recapRec.Body.String(), recapEng.got)
	}

	// 6. Player read-only token calling remember_knowledge gets scope denial + audit.
	denyRec := postMCP(t, mux, playerReadTok, map[string]any{
		"jsonrpc": "2.0", "id": 9, "method": "tools/call",
		"params": map[string]any{"name": "remember_knowledge", "arguments": map[string]any{"kind": "fact", "subject": "Ismark", "fact": "Hates wolves"}},
	})
	if !strings.Contains(denyRec.Body.String(), "insufficient_scope") {
		t.Fatalf("expected insufficient_scope error, got %s", denyRec.Body.String())
	}

	// 7. GM token sees gm_private node + aspect, files ADR-0052 proposal, and moves Party Marker.
	gmKGRec := postMCP(t, mux, gmAllTok, map[string]any{
		"jsonrpc": "2.0", "id": 10, "method": "tools/call",
		"params": map[string]any{"name": "kg_query", "arguments": map[string]any{"query": "Barovia"}},
	})
	if !strings.Contains(gmKGRec.Body.String(), "Rahadin") || !strings.Contains(gmKGRec.Body.String(), "Strahd's spy") {
		t.Fatalf("GM kg_query missing gm_private entries: %s", gmKGRec.Body.String())
	}

	propRec := postMCP(t, mux, gmAllTok, map[string]any{
		"jsonrpc": "2.0", "id": 11, "method": "tools/call",
		"params": map[string]any{
			"name": "remember_knowledge",
			"arguments": map[string]any{
				"kind": "fact", "subject": "Ismark", "fact": "Owns a silvered blade",
			},
		},
	})
	if !strings.Contains(propRec.Body.String(), `"proposed"`) || len(st.proposals) != 1 || st.proposals[0].surface != storage.ProposalSurfaceChat {
		t.Fatalf("remember_knowledge failed: body=%s proposals=%+v", propRec.Body.String(), st.proposals)
	}

	pmRec := postMCP(t, mux, gmAllTok, map[string]any{
		"jsonrpc": "2.0", "id": 12, "method": "tools/call",
		"params": map[string]any{
			"name": "set_party_marker",
			"arguments": map[string]any{
				"external_id": "Scene.village", "x": 0.4, "y": 0.6,
			},
		},
	})
	if !strings.Contains(pmRec.Body.String(), pubMapID.String()) || st.partyMarker[liveSessID].MapID.UUID != pubMapID {
		t.Fatalf("set_party_marker failed: body=%s pm=%+v", pmRec.Body.String(), st.partyMarker[liveSessID])
	}

	// 8. Audit trail recorded denial + 2 mutations with source="mcp" and no prose/secret leakage.
	if len(aud.events) != 3 {
		t.Fatalf("audit events count = %d, want 3 (denial + 2 mutations)", len(aud.events))
	}
	audJSON, _ := json.Marshal(aud.events)
	if strings.Contains(string(audJSON), "silvered blade") || strings.Contains(string(audJSON), gmAllTok) {
		t.Fatalf("audit trail leaked prose or token secret: %s", audJSON)
	}
	for _, ev := range aud.events {
		if ev.Source != storage.AuditSourceMCP {
			t.Errorf("audit source = %q, want %q", ev.Source, storage.AuditSourceMCP)
		}
	}
}

// TestMCP_RememberKnowledgeNodeTypeEnumMatchesVocabulary pins the declared
// node_type enum to kgvocab so an MCP client is never advertised a type the
// handler rejects.
func TestMCP_RememberKnowledgeNodeTypeEnumMatchesVocabulary(t *testing.T) {
	spec, ok := findToolSpec("remember_knowledge")
	if !ok {
		t.Fatal("remember_knowledge tool not registered")
	}
	var schema struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(spec.def.InputSchema, &schema); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	got := schema.Properties["node_type"].Enum
	want := kgvocab.NodeTypes()
	if len(got) != len(want) {
		t.Fatalf("node_type enum = %v, want %v", got, want)
	}
	for _, nt := range got {
		if !kgvocab.ValidNodeType(nt) {
			t.Errorf("node_type enum advertises %q, which kgvocab rejects", nt)
		}
	}
}

func TestMCP_RateLimiting(t *testing.T) {
	st := newFakeMCPStore()
	tenantID := uuid.New()
	campaignID := uuid.New()
	rawTok := "glx_ratelimit_token_11111111"
	st.tokensByHash[bridge.HashToken(rawTok)] = storage.MachineToken{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID,
		Name: "Burst Client", Visibility: storage.TokenVisibilityPlayer,
		Scopes: []string{storage.TokenScopeKGRead},
	}

	cfg := limits.DefaultConfig()
	cfg.BridgeToken = limits.Rate{PerMinute: 1, Burst: 1}
	lim := limits.New(cfg, nil)
	mux := newTestMux(&Handler{Store: st, Limiter: lim, LimitCfg: cfg})

	r1 := postMCP(t, mux, rawTok, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if r1.Code != http.StatusOK {
		t.Fatalf("first ping status = %d, want 200", r1.Code)
	}
	r2 := postMCP(t, mux, rawTok, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"})
	if r2.Code != http.StatusTooManyRequests || r2.Header().Get("Retry-After") == "" {
		t.Fatalf("second ping status = %d Retry-After = %q, want 429 with Retry-After", r2.Code, r2.Header().Get("Retry-After"))
	}
}

func TestMCP_ExpandedScopes_VisibilityAndDelegation(t *testing.T) {
	st := newFakeMCPStore()
	aud := &recordedAudit{}
	tenantID := uuid.New()
	campaignID := uuid.New()

	playerTok := "glx_player_allscopes_11111"
	st.tokensByHash[bridge.HashToken(playerTok)] = storage.MachineToken{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID,
		Name: "Player All Scopes", Visibility: storage.TokenVisibilityPlayer,
		Scopes: storage.AllTokenScopes,
	}

	gmTok := "glx_gm_expanded_22222222"
	st.tokensByHash[bridge.HashToken(gmTok)] = storage.MachineToken{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID,
		Name: "GM Expanded", Visibility: storage.TokenVisibilityGM,
		Scopes: []string{
			storage.TokenScopeGlyphoxaRead,
			storage.TokenScopeCastWrite,
			storage.TokenScopeCampaignWrite,
			storage.TokenScopeSessionWrite,
		},
	}

	gxt := glyphoxatools.New(glyphoxatools.Deps{})
	mux := newTestMux(&Handler{Store: st, Tools: gxt, Audit: aud})

	// 1. Player token holding ALL 8 scopes still only sees non-GM read tools.
	pListRec := postMCP(t, mux, playerTok, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	var pListResp struct {
		Result struct {
			Tools []ToolDefinition `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(pListRec.Body.Bytes(), &pListResp); err != nil {
		t.Fatalf("decode player tools/list: %v", err)
	}
	pNames := map[string]bool{}
	for _, td := range pListResp.Result.Tools {
		pNames[td.Name] = true
	}
	for _, want := range []string{
		"kg_query", "transcript_search", "recap", "list_maps", "get_map_pins",
		"glyphoxa_help", "list_agents", "list_characters", "list_scenes",
		"get_campaign", "get_session_state", "list_highlights",
	} {
		if !pNames[want] {
			t.Errorf("player tools/list missing read tool %q", want)
		}
	}
	for _, forbidden := range []string{
		"list_proposals", "list_voices", "remember_knowledge", "set_party_marker",
		"create_npc", "update_agent", "delete_agent", "set_tool_grant",
		"create_character", "update_character", "delete_character",
		"update_campaign", "prepare_scene", "delete_scene",
		"create_node", "update_node", "delete_node", "manage_edge",
		"switch_scene", "set_agent_mute", "set_standin", "set_recording",
	} {
		if pNames[forbidden] {
			t.Errorf("player tools/list must hide GM-only tool %q", forbidden)
		}
	}

	// 2. Player direct call to GM-only tools is denied and audited.
	for _, toolName := range []string{"list_proposals", "list_voices", "create_npc", "delete_agent", "switch_scene", "set_party_marker", "set_recording"} {
		before := len(aud.events)
		rec := postMCP(t, mux, playerTok, map[string]any{
			"jsonrpc": "2.0", "id": 2, "method": "tools/call",
			"params": map[string]any{"name": toolName, "arguments": map[string]any{}},
		})
		if !strings.Contains(rec.Body.String(), "permission_denied") || !strings.Contains(rec.Body.String(), `"isError":true`) {
			t.Errorf("player calling %s should be denied, got: %s", toolName, rec.Body.String())
		}
		if len(aud.events) != before+1 || aud.events[len(aud.events)-1].Outcome != "permission_denied" {
			t.Errorf("player calling %s missing permission_denied audit event", toolName)
		}
	}

	// 3. GM token sees all 26 new tools plus set_party_marker (via session:write), and not kg_query.
	gListRec := postMCP(t, mux, gmTok, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/list"})
	var gListResp struct {
		Result struct {
			Tools []ToolDefinition `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(gListRec.Body.Bytes(), &gListResp); err != nil {
		t.Fatalf("decode gm tools/list: %v", err)
	}
	gNames := map[string]bool{}
	for _, td := range gListResp.Result.Tools {
		gNames[td.Name] = true
	}
	if gNames["kg_query"] || gNames["recap"] {
		t.Errorf("GM token without kg:read/recap:read unexpectedly saw kg_query/recap: %v", gNames)
	}
	for _, gs := range glyphoxatools.AllSpecs() {
		if !gNames[gs.Name] {
			t.Errorf("GM tools/list missing %q", gs.Name)
		}
	}

	// 4. GM calling glyphoxa_help delegates to Handler.Tools and returns structured content.
	helpRec := postMCP(t, mux, gmTok, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{"name": "glyphoxa_help", "arguments": map[string]any{}},
	})
	if helpRec.Code != http.StatusOK || strings.Contains(helpRec.Body.String(), `"isError":true`) || !strings.Contains(helpRec.Body.String(), `"structuredContent"`) {
		t.Fatalf("GM glyphoxa_help failed: status=%d body=%s", helpRec.Code, helpRec.Body.String())
	}

	// 5. Daily budget blocks mutating delegated tool calls.
	cfg := limits.DefaultConfig()
	cfg.BridgeDaily = limits.Rate{PerMinute: 1, Burst: 1}
	lim := limits.New(cfg, nil)
	budgetMux := newTestMux(&Handler{Store: st, Tools: gxt, Audit: aud, Limiter: lim, LimitCfg: cfg})
	b1 := postMCP(t, budgetMux, gmTok, map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "tools/call",
		"params": map[string]any{"name": "delete_agent", "arguments": map[string]any{"target": "nope"}},
	})
	if b1.Code != http.StatusOK {
		t.Fatalf("first mutating call status = %d, want 200 (body=%s)", b1.Code, b1.Body.String())
	}
	b2 := postMCP(t, budgetMux, gmTok, map[string]any{
		"jsonrpc": "2.0", "id": 6, "method": "tools/call",
		"params": map[string]any{"name": "delete_agent", "arguments": map[string]any{"target": "nope"}},
	})
	if b2.Code != http.StatusTooManyRequests {
		t.Fatalf("second mutating call status = %d, want 429 daily budget limit (body=%s)", b2.Code, b2.Body.String())
	}

	// 6. Unexpected internal errors from delegated tools are sanitized (never leaked).
	errSvc := glyphoxatools.New(glyphoxatools.Deps{
		Store: failingStore{},
	})
	errMux := newTestMux(&Handler{Store: st, Tools: errSvc, Audit: aud})
	errRec := postMCP(t, errMux, gmTok, map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": "list_agents", "arguments": map[string]any{}},
	})
	if strings.Contains(errRec.Body.String(), "secret-sql-dsn") {
		t.Errorf("unexpected error leaked internal detail: %s", errRec.Body.String())
	}
	if !strings.Contains(errRec.Body.String(), "internal error executing list_agents") {
		t.Errorf("expected sanitized internal error message, got: %s", errRec.Body.String())
	}
}

type failingStore struct {
	glyphoxatools.Store
}

func (failingStore) ListAgents(context.Context, uuid.UUID) ([]storage.Agent, error) {
	return nil, errors.New("secret-sql-dsn")
}

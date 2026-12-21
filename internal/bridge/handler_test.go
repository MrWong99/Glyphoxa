package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type recordedAudit struct {
	events []storage.AuditEvent
}

func (r *recordedAudit) Record(_ context.Context, ev storage.AuditEvent) {
	r.events = append(r.events, ev)
}

type fakeStore struct {
	tokensByHash map[string]storage.MachineToken
	pairCodes    map[string]storage.MachineToken // codeHash -> token returned on redeem
	campaigns    map[uuid.UUID]storage.Campaign
	maps         map[uuid.UUID]storage.CampaignMap
	pins         map[uuid.UUID]storage.MapPin
	nodes        map[uuid.UUID]storage.KGNode
	liveSession  map[uuid.UUID]storage.VoiceSession
	partyMarker  map[uuid.UUID]storage.PartyMarker // keyed by sessionID
	butlers      map[uuid.UUID]storage.Agent

	proposals []struct {
		campaignID uuid.UUID
		agentID    uuid.UUID
		payload    []byte
		surface    storage.ProposalSurface
	}
	aspects       map[uuid.UUID]storage.KGNodeAspectWrite
	updateNodeErr error
	mapExtErr     error
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		tokensByHash: map[string]storage.MachineToken{},
		pairCodes:    map[string]storage.MachineToken{},
		campaigns:    map[uuid.UUID]storage.Campaign{},
		maps:         map[uuid.UUID]storage.CampaignMap{},
		pins:         map[uuid.UUID]storage.MapPin{},
		nodes:        map[uuid.UUID]storage.KGNode{},
		liveSession:  map[uuid.UUID]storage.VoiceSession{},
		partyMarker:  map[uuid.UUID]storage.PartyMarker{},
		butlers:      map[uuid.UUID]storage.Agent{},
		aspects:      map[uuid.UUID]storage.KGNodeAspectWrite{},
	}
}

func (f *fakeStore) AuthenticateMachineToken(_ context.Context, tokenHash string) (storage.MachineToken, error) {
	tok, ok := f.tokensByHash[tokenHash]
	if !ok {
		return storage.MachineToken{}, storage.ErrNotFound
	}
	return tok, nil
}

func (f *fakeStore) RedeemBridgePairingCode(_ context.Context, codeHash, newTokenHash, lastFour string) (storage.MachineToken, error) {
	tok, ok := f.pairCodes[codeHash]
	if !ok {
		return storage.MachineToken{}, storage.ErrNotFound
	}
	delete(f.pairCodes, codeHash)
	tok.ID = uuid.New()
	tok.LastFour = lastFour
	f.tokensByHash[newTokenHash] = tok
	return tok, nil
}

func (f *fakeStore) GetCampaign(_ context.Context, id uuid.UUID) (storage.Campaign, error) {
	c, ok := f.campaigns[id]
	if !ok {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return c, nil
}

func (f *fakeStore) GetMap(_ context.Context, campaignID, id uuid.UUID) (storage.CampaignMap, error) {
	m, ok := f.maps[id]
	if !ok || m.CampaignID != campaignID {
		return storage.CampaignMap{}, storage.ErrNotFound
	}
	return m, nil
}

func (f *fakeStore) ResolveMapByExternalID(_ context.Context, campaignID uuid.UUID, source, externalID string) (storage.CampaignMap, error) {
	if f.mapExtErr != nil {
		return storage.CampaignMap{}, f.mapExtErr
	}
	var matches []storage.CampaignMap
	for _, m := range f.maps {
		if m.CampaignID == campaignID && m.ExternalSource == source && m.ExternalID == externalID {
			matches = append(matches, m)
		}
	}
	switch len(matches) {
	case 0:
		return storage.CampaignMap{}, storage.ErrNotFound
	case 1:
		return matches[0], nil
	default:
		return storage.CampaignMap{}, storage.ErrConflict
	}
}

func (f *fakeStore) GetPin(_ context.Context, campaignID, id uuid.UUID) (storage.MapPin, error) {
	p, ok := f.pins[id]
	if !ok || p.CampaignID != campaignID {
		return storage.MapPin{}, storage.ErrNotFound
	}
	return p, nil
}

func (f *fakeStore) ResolvePinByExternalID(_ context.Context, campaignID, mapID uuid.UUID, source, externalID string) (storage.MapPin, error) {
	var matches []storage.MapPin
	for _, p := range f.pins {
		if p.CampaignID == campaignID && p.MapID == mapID && p.ExternalSource == source && p.ExternalID == externalID {
			matches = append(matches, p)
		}
	}
	switch len(matches) {
	case 0:
		return storage.MapPin{}, storage.ErrNotFound
	case 1:
		return matches[0], nil
	default:
		return storage.MapPin{}, storage.ErrConflict
	}
}

func (f *fakeStore) GetRunningVoiceSession(_ context.Context, campaignID uuid.UUID) (storage.VoiceSession, error) {
	vs, ok := f.liveSession[campaignID]
	if !ok {
		return storage.VoiceSession{}, storage.ErrNotFound
	}
	return vs, nil
}

func (f *fakeStore) SetPartyMarker(_ context.Context, _, sessionID uuid.UUID, mapID, pinID uuid.NullUUID, x, y *float64) error {
	pm := storage.PartyMarker{
		MapID: mapID,
		PinID: pinID,
		X:     x,
		Y:     y,
	}
	if mapID.Valid {
		if m, ok := f.maps[mapID.UUID]; ok {
			pm.MapName = m.Name
			pm.MapGMPrivate = m.GMPrivate
		}
	}
	if pinID.Valid {
		if p, ok := f.pins[pinID.UUID]; ok {
			pm.PinLabel = p.Label()
			pm.PinHidden = p.Hidden()
		}
	}
	f.partyMarker[sessionID] = pm
	return nil
}

func (f *fakeStore) GetPartyMarker(_ context.Context, _ uuid.UUID, sessionID uuid.UUID) (storage.PartyMarker, error) {
	pm, ok := f.partyMarker[sessionID]
	if !ok {
		return storage.PartyMarker{}, storage.ErrNotFound
	}
	return pm, nil
}

func (f *fakeStore) ResolveNodeByExternalID(_ context.Context, campaignID uuid.UUID, source, externalID string) (storage.KGNode, error) {
	var matches []storage.KGNode
	for _, n := range f.nodes {
		if n.CampaignID == campaignID && n.ExternalSource == source && n.ExternalID == externalID {
			matches = append(matches, n)
		}
	}
	switch len(matches) {
	case 0:
		return storage.KGNode{}, storage.ErrNotFound
	case 1:
		return matches[0], nil
	default:
		return storage.KGNode{}, storage.ErrConflict
	}
}

func (f *fakeStore) CreateNode(_ context.Context, n storage.NewKGNode) (storage.KGNode, error) {
	node := storage.KGNode{
		ID:             uuid.New(),
		CampaignID:     n.CampaignID,
		Type:           n.Type,
		Name:           n.Name,
		Body:           n.Body,
		GMPrivate:      n.GMPrivate,
		ExternalSource: n.ExternalSource,
		ExternalID:     n.ExternalID,
	}
	f.nodes[node.ID] = node
	return node, nil
}

func (f *fakeStore) UpdateNode(_ context.Context, u storage.KGNodeUpdate) (storage.KGNode, error) {
	if f.updateNodeErr != nil {
		return storage.KGNode{}, f.updateNodeErr
	}
	node, ok := f.nodes[u.ID]
	if !ok || node.CampaignID != u.CampaignID {
		return storage.KGNode{}, storage.ErrNotFound
	}
	node.Name = u.Name
	node.Body = u.Body
	node.GMPrivate = u.GMPrivate
	f.nodes[u.ID] = node
	return node, nil
}

func (f *fakeStore) ReplaceNodeAspects(_ context.Context, _, nodeID uuid.UUID, w storage.KGNodeAspectWrite) error {
	f.aspects[nodeID] = w
	return nil
}

func (f *fakeStore) GetButler(_ context.Context, campaignID uuid.UUID) (storage.Agent, error) {
	b, ok := f.butlers[campaignID]
	if !ok {
		return storage.Agent{}, storage.ErrNotFound
	}
	return b, nil
}

func (f *fakeStore) CreateKnowledgeProposal(_ context.Context, campaignID, agentID uuid.UUID, proposedWrite []byte, surface storage.ProposalSurface) error {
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

func TestTokenAndPairingHelpers(t *testing.T) {
	raw, hash, lastFour, err := NewMachineToken()
	if err != nil {
		t.Fatalf("NewMachineToken: %v", err)
	}
	if !strings.HasPrefix(raw, TokenPrefix) {
		t.Fatalf("raw token %q missing prefix %q", raw, TokenPrefix)
	}
	if HashToken(raw) != hash {
		t.Fatal("HashToken mismatch")
	}
	if raw[len(raw)-4:] != lastFour {
		t.Fatalf("lastFour = %q, want %q", lastFour, raw[len(raw)-4:])
	}
	got, ok := ExtractBearerToken("Bearer " + raw)
	if !ok || got != raw {
		t.Fatalf("ExtractBearerToken = (%q, %v), want (%q, true)", got, ok, raw)
	}
	if _, ok := ExtractBearerToken("Bearer not-glx-token"); ok {
		t.Fatal("ExtractBearerToken accepted non-glx token")
	}

	code, codeHash, err := NewPairingCode()
	if err != nil {
		t.Fatalf("NewPairingCode: %v", err)
	}
	if len(code) != 14 || code[4] != '-' || code[9] != '-' {
		t.Fatalf("unexpected pairing code format %q", code)
	}
	// Normalization ignores case, whitespace, hyphens.
	if HashPairingCode(strings.ToLower(strings.ReplaceAll(code, "-", " "))) != codeHash {
		t.Fatal("HashPairingCode did not normalize case/spaces/hyphens")
	}
}

func TestBridgeCORSAndCookieRejection(t *testing.T) {
	st := newFakeStore()
	h := &Handler{Store: st}
	mux := newTestMux(h)

	// Preflight returns 204, ACAO: *, and NEVER ACAC.
	req := httptest.NewRequest(http.MethodOptions, "/api/bridge/v1/party-marker", nil)
	req.Header.Set("Origin", "https://foundry.local:30000")
	req.Header.Set("Access-Control-Request-Method", "PUT")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("ACAO = %q, want *", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("ACAC = %q, MUST be empty", got)
	}

	// Request carrying ONLY a browser session cookie must be rejected 401.
	req2 := httptest.NewRequest(http.MethodGet, "/api/bridge/v1/status", nil)
	req2.Header.Set("Origin", "https://foundry.local:30000")
	req2.AddCookie(&http.Cookie{Name: "glyphoxa_session", Value: "valid-cookie-ignored"})
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)

	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("cookie-only status = %d, want 401", rec2.Code)
	}
	if got := rec2.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("ACAC on 401 = %q, MUST be empty", got)
	}
}

func TestBridgePairAndRateLimit(t *testing.T) {
	st := newFakeStore()
	aud := &recordedAudit{}
	tenantID := uuid.New()
	campaignID := uuid.New()
	st.campaigns[campaignID] = storage.Campaign{ID: campaignID, TenantID: tenantID, Name: "Curse of Strahd"}

	code := "ABCD-EFGH-JKLM"
	st.pairCodes[HashPairingCode(code)] = storage.MachineToken{
		TenantID:   tenantID,
		CampaignID: campaignID,
		Name:       "Foundry Table",
		Visibility: storage.TokenVisibilityGM,
		Scopes:     []string{storage.TokenScopeMapWrite},
	}

	cfg := limits.DefaultConfig()
	cfg.Auth = limits.Rate{PerMinute: 1, Burst: 2}
	lim := limits.New(cfg, nil)

	h := &Handler{
		Store:    st,
		Limiter:  lim,
		LimitCfg: cfg,
		Audit:    aud,
	}
	mux := newTestMux(h)

	doPair := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/bridge/v1/pair", strings.NewReader(body))
		req.RemoteAddr = "203.0.113.10:54321"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1st attempt succeeds (normalized lowercase without dashes).
	rec := doPair(`{"code":"abcdefghjklm"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("pair status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var resp pairResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode pair response: %v", err)
	}
	if !strings.HasPrefix(resp.Token, TokenPrefix) {
		t.Fatalf("returned token %q missing glx_ prefix", resp.Token)
	}
	if resp.CampaignID != campaignID.String() {
		t.Errorf("campaign_id = %q, want %q", resp.CampaignID, campaignID)
	}
	if len(aud.events) != 1 || aud.events[0].Source != storage.AuditSourceBridge || aud.events[0].Outcome != storage.AuditOutcomeOK {
		t.Errorf("unexpected audit events: %+v", aud.events)
	}

	// 2nd attempt with same code fails 401 (single-use).
	rec2 := doPair(`{"code":"ABCD-EFGH-JKLM"}`)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("reused code status = %d, want 401", rec2.Code)
	}

	// 3rd attempt from same IP hits auth rate limit (Burst=2).
	rec3 := doPair(`{"code":"ZZZZ-ZZZZ-ZZZZ"}`)
	if rec3.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited pair status = %d, want 429", rec3.Code)
	}
	if rec3.Header().Get("Retry-After") == "" {
		t.Error("expected Retry-After header on 429")
	}
}

func TestBridgePartyMarkerAndVisibility(t *testing.T) {
	st := newFakeStore()
	aud := &recordedAudit{}
	tenantID := uuid.New()
	campaignID := uuid.New()
	sessionID := uuid.New()
	publicMapID := uuid.New()
	secretMapID := uuid.New()
	pinID := uuid.New()

	st.campaigns[campaignID] = storage.Campaign{ID: campaignID, TenantID: tenantID, Name: "Barovia"}
	st.liveSession[campaignID] = storage.VoiceSession{ID: sessionID, CampaignID: campaignID}
	st.maps[publicMapID] = storage.CampaignMap{
		ID: publicMapID, CampaignID: campaignID, Name: "Village",
		ExternalSource: "foundry", ExternalID: "scene-village",
	}
	st.maps[secretMapID] = storage.CampaignMap{
		ID: secretMapID, CampaignID: campaignID, Name: "Strahd Lair", GMPrivate: true,
		ExternalSource: "foundry", ExternalID: "scene-secret",
	}
	st.pins[pinID] = storage.MapPin{
		ID: pinID, CampaignID: campaignID, MapID: publicMapID, LabelOverride: "Tavern",
		ExternalSource: "foundry", ExternalID: "note-tavern",
	}

	gmTokRaw := "glx_gm_token_1111111111111111"
	st.tokensByHash[HashToken(gmTokRaw)] = storage.MachineToken{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID,
		Name: "Foundry GM", Visibility: storage.TokenVisibilityGM,
		Scopes: []string{storage.TokenScopeMapWrite},
	}
	playerTokRaw := "glx_player_token_222222222222"
	st.tokensByHash[HashToken(playerTokRaw)] = storage.MachineToken{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID,
		Name: "Foundry Player", Visibility: storage.TokenVisibilityPlayer,
		Scopes: []string{storage.TokenScopeMapWrite},
	}
	readOnlyRaw := "glx_readonly_token_3333333333"
	st.tokensByHash[HashToken(readOnlyRaw)] = storage.MachineToken{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID,
		Name: "Read Only", Visibility: storage.TokenVisibilityGM,
		Scopes: []string{storage.TokenScopeKGRead},
	}

	mux := newTestMux(&Handler{Store: st, Audit: aud})

	putMarker := func(token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/bridge/v1/party-marker", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Token lacking map:write -> 403 insufficient_scope.
	rec := putMarker(readOnlyRaw, `{"external_id":"scene-village","x":0.4,"y":0.6}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing scope status = %d, want 403", rec.Code)
	}

	// GM token sets party marker via Foundry external_id + normalized x,y.
	rec = putMarker(gmTokRaw, `{"external_id":"scene-village","pin_external_id":"note-tavern","x":0.25,"y":0.75}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("GM put party-marker status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	pm := st.partyMarker[sessionID]
	if !pm.MapID.Valid || pm.MapID.UUID != publicMapID || !pm.PinID.Valid || pm.PinID.UUID != pinID {
		t.Fatalf("unexpected persisted party marker: %+v", pm)
	}
	if pm.X == nil || *pm.X != 0.25 || pm.Y == nil || *pm.Y != 0.75 {
		t.Fatalf("unexpected coords: x=%v y=%v", pm.X, pm.Y)
	}

	// Out-of-bounds coordinates rejected 400.
	rec = putMarker(gmTokRaw, `{"external_id":"scene-village","x":1.5,"y":0.5}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid coords status = %d, want 400", rec.Code)
	}

	// Player-visibility token cannot target a gm_private map (404).
	rec = putMarker(playerTokRaw, `{"external_id":"scene-secret"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("player targeting gm_private map status = %d, want 404", rec.Code)
	}

	// GM places marker on gm_private map; status endpoint returns token identity cleanly.
	rec = putMarker(gmTokRaw, `{"external_id":"scene-secret"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("GM targeting gm_private map status = %d, want 200", rec.Code)
	}
	statusReq := httptest.NewRequest(http.MethodGet, "/api/bridge/v1/status", nil)
	statusReq.Header.Set("Authorization", "Bearer "+playerTokRaw)
	statusRec := httptest.NewRecorder()
	mux.ServeHTTP(statusRec, statusReq)
	if statusRec.Code != http.StatusOK {
		t.Fatalf("player status = %d, want 200", statusRec.Code)
	}
	var stResp statusResponse
	if err := json.Unmarshal(statusRec.Body.Bytes(), &stResp); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if stResp.CampaignName != "Barovia" || stResp.Visibility != storage.TokenVisibilityPlayer {
		t.Errorf("unexpected status response: %+v", stResp)
	}

	// Clear marker succeeds.
	rec = putMarker(gmTokRaw, `{"clear":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear marker status = %d, want 200", rec.Code)
	}
	if st.partyMarker[sessionID].MapID.Valid {
		t.Error("expected cleared party marker map_id to be NULL")
	}

	// No live session -> 409.
	delete(st.liveSession, campaignID)
	rec = putMarker(gmTokRaw, `{"external_id":"scene-village"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("no live session status = %d, want 409", rec.Code)
	}
}

func TestBridgePushDocuments(t *testing.T) {
	st := newFakeStore()
	tenantID := uuid.New()
	campaignID := uuid.New()
	butlerID := uuid.New()
	st.campaigns[campaignID] = storage.Campaign{ID: campaignID, TenantID: tenantID, Name: "Faerun"}
	st.butlers[campaignID] = storage.Agent{ID: butlerID, CampaignID: campaignID, Name: "Butler", Role: "butler"}

	gmTokRaw := "glx_gm_doc_token_111111111111"
	st.tokensByHash[HashToken(gmTokRaw)] = storage.MachineToken{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID,
		Name: "Foundry GM", Visibility: storage.TokenVisibilityGM,
		Scopes: []string{storage.TokenScopeKGWrite},
	}
	playerTokRaw := "glx_player_doc_token_22222222"
	st.tokensByHash[HashToken(playerTokRaw)] = storage.MachineToken{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID,
		Name: "Player Tool", Visibility: storage.TokenVisibilityPlayer,
		Scopes: []string{storage.TokenScopeKGWrite},
	}

	mux := newTestMux(&Handler{Store: st})

	push := func(token string, payload map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/bridge/v1/documents", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Player token cannot use mode=node (ADR-0052).
	rec := push(playerTokRaw, map[string]any{
		"kind": "actor",
		"name": "Baron Vallakovich",
		"body": "Public bio",
		"mode": "node",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("player mode=node status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}

	// 2. Default mode=proposal works for player token (and records surface=chat).
	rec = push(playerTokRaw, map[string]any{
		"kind":      "actor",
		"name":      "Baron Vallakovich",
		"body_html": "<p>Ruler of Vallaki.</p><section class=\"secret\"><p>Secretly terrified.</p></section>",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("proposal push status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	if len(st.proposals) != 1 || st.proposals[0].surface != storage.ProposalSurfaceChat {
		t.Fatalf("unexpected proposals: %+v", st.proposals)
	}

	// 3. GM token mode=node creates node with external_id and stores HTML secret in GM-private aspect.
	rec = push(gmTokRaw, map[string]any{
		"kind":        "journal",
		"external_id": "journal-vallaki",
		"name":        "Vallaki Lore",
		"body_html":   "<p>A walled town.</p><section class=\"secret\"><p>The bones are missing.</p></section>",
		"mode":        "node",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("GM create node status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	var createdResp pushDocumentResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &createdResp); err != nil {
		t.Fatalf("decode create resp: %v", err)
	}
	nodeID, err := uuid.Parse(createdResp.NodeID)
	if err != nil {
		t.Fatalf("invalid node_id %q: %v", createdResp.NodeID, err)
	}
	node := st.nodes[nodeID]
	if node.ExternalSource != "foundry" || node.ExternalID != "journal-vallaki" {
		t.Errorf("node external ref = (%q, %q), want (foundry, journal-vallaki)", node.ExternalSource, node.ExternalID)
	}
	if strings.Contains(node.Body, "bones are missing") {
		t.Errorf("secret leaked into public node body: %q", node.Body)
	}
	asp := st.aspects[nodeID]
	if len(asp.Rows) != 1 || !asp.Rows[0].GMPrivate || !strings.Contains(asp.Rows[0].Value, "bones are missing") {
		t.Errorf("expected GM-private secret aspect, got %+v", asp)
	}

	// 4. Second GM push with same external_id updates the existing node.
	rec = push(gmTokRaw, map[string]any{
		"kind":        "journal",
		"external_id": "journal-vallaki",
		"name":        "Vallaki Lore (Updated)",
		"body":        "Updated public description.",
		"mode":        "node",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("GM update node status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if st.nodes[nodeID].Name != "Vallaki Lore (Updated)" {
		t.Errorf("updated node name = %q", st.nodes[nodeID].Name)
	}

	// 5. Character-linked node preserves its Player Profile body (ADR-0066).
	charNode := st.nodes[nodeID]
	charNode.CharacterID = uuid.NullUUID{UUID: uuid.New(), Valid: true}
	charNode.Body = "Player-owned biography."
	st.nodes[nodeID] = charNode
	rec = push(gmTokRaw, map[string]any{
		"kind":        "journal",
		"external_id": "journal-vallaki",
		"name":        "Vallaki Lore",
		"body":        "Attempt overwrite",
		"mode":        "node",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("player profile push status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if st.nodes[nodeID].Body != "Player-owned biography." {
		t.Errorf("player profile body was overwritten: got %q", st.nodes[nodeID].Body)
	}
}

type staticQuotaStore struct {
	used limits.Usage
}

func (s staticQuotaStore) TenantPlanLimits(context.Context, uuid.UUID) (json.RawMessage, bool, error) {
	return json.RawMessage(`{"max_text_bytes": 100}`), true, nil
}

func (s staticQuotaStore) TenantResourceUsage(context.Context, uuid.UUID, bool) (limits.Usage, error) {
	return s.used, nil
}

func TestBridgePushProposal_MasksGMPrivateNodeForPlayerToken(t *testing.T) {
	st := newFakeStore()
	tenantID := uuid.New()
	campaignID := uuid.New()
	butlerID := uuid.New()
	secretNodeID := uuid.New()

	st.campaigns[campaignID] = storage.Campaign{ID: campaignID, TenantID: tenantID, Name: "Secrets"}
	st.butlers[campaignID] = storage.Agent{ID: butlerID, CampaignID: campaignID, Name: "Butler", Role: "butler"}
	st.nodes[secretNodeID] = storage.KGNode{
		ID:             secretNodeID,
		CampaignID:     campaignID,
		Type:           storage.KGNodeNPC,
		Name:           "Hidden Cult Leader",
		GMPrivate:      true,
		ExternalSource: "foundry",
		ExternalID:     "Actor.secret01",
	}

	playerTok := "glx_player_mask_token_1111111"
	st.tokensByHash[HashToken(playerTok)] = storage.MachineToken{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID,
		Name: "Player Client", Visibility: storage.TokenVisibilityPlayer,
		Scopes: []string{storage.TokenScopeKGWrite},
	}

	mux := newTestMux(&Handler{Store: st})
	raw, _ := json.Marshal(map[string]any{
		"kind":        "actor",
		"external_id": "Actor.secret01",
		"name":        "Suspect",
		"body":        "Spotted at the docks.",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/bridge/v1/documents", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+playerTok)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	var resp pushDocumentResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.NodeID != "" {
		t.Errorf("player proposal leaked gm_private node_id = %q, want empty", resp.NodeID)
	}
	if resp.ProposalKind != "node" {
		t.Errorf("proposal_kind = %q, want node (not fact referencing gm_private node)", resp.ProposalKind)
	}
}

func TestBridgePushNode_EnforcesMaxTextBytesQuotaOnCreateAndUpdate(t *testing.T) {
	st := newFakeStore()
	tenantID := uuid.New()
	campaignID := uuid.New()
	existingID := uuid.New()

	st.campaigns[campaignID] = storage.Campaign{ID: campaignID, TenantID: tenantID, Name: "Quota Camp"}
	st.nodes[existingID] = storage.KGNode{
		ID:             existingID,
		CampaignID:     campaignID,
		Type:           storage.KGNodeNote,
		Name:           "Small",
		Body:           "Hi",
		ExternalSource: "foundry",
		ExternalID:     "Journal.small",
	}

	gmTok := "glx_gm_quota_token_111111111"
	st.tokensByHash[HashToken(gmTok)] = storage.MachineToken{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID,
		Name: "Foundry GM", Visibility: storage.TokenVisibilityGM,
		Scopes: []string{storage.TokenScopeKGWrite},
	}

	quota := limits.NewQuota(staticQuotaStore{used: limits.Usage{TextBytes: 50}}, limits.BetaDefaults(), limits.BetaDefaults())
	mux := newTestMux(&Handler{Store: st, Quota: quota})

	push := func(payload map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/bridge/v1/documents", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+gmTok)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Update exceeding MaxTextBytes (used 50 + >50 > 100) must return 429.
	rec := push(map[string]any{
		"kind":        "journal",
		"external_id": "Journal.small",
		"name":        "Small",
		"body":        strings.Repeat("x", 60),
		"mode":        "node",
	})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("update over MaxTextBytes status = %d, want 429 (body=%s)", rec.Code, rec.Body.String())
	}

	// Create where public body fits but secret aspect pushes over MaxTextBytes must return 429.
	rec = push(map[string]any{
		"kind":        "journal",
		"external_id": "Journal.secretbig",
		"name":        "Big",
		"body_html":   "<p>ok</p><section class=\"secret\"><p>" + strings.Repeat("s", 60) + "</p></section>",
		"mode":        "node",
	})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("create with secret over MaxTextBytes status = %d, want 429 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestBridgePair_AuthGlobalRateLimit(t *testing.T) {
	st := newFakeStore()
	cfg := limits.DefaultConfig()
	cfg.Auth = limits.Rate{PerMinute: 60, Burst: 10}
	cfg.AuthGlobal = limits.Rate{PerMinute: 1, Burst: 1}
	lim := limits.New(cfg, nil)
	mux := newTestMux(&Handler{Store: st, Limiter: lim, LimitCfg: cfg})

	// First request from IP A consumes the single global burst token.
	req1 := httptest.NewRequest(http.MethodPost, "/api/bridge/v1/pair", strings.NewReader(`{"code":"AAAA-BBBB-CCCC"}`))
	req1.RemoteAddr = "198.51.100.1:1000"
	rec1 := httptest.NewRecorder()
	mux.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusUnauthorized {
		t.Fatalf("first pair status = %d, want 401", rec1.Code)
	}

	// Second request from a DIFFERENT IP B hits AuthGlobal -> 429.
	req2 := httptest.NewRequest(http.MethodPost, "/api/bridge/v1/pair", strings.NewReader(`{"code":"AAAA-BBBB-CCCC"}`))
	req2.RemoteAddr = "198.51.100.2:1000"
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("global-limited pair status = %d, want 429", rec2.Code)
	}
}

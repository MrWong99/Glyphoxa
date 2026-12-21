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
	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type cookieHeaderTransport struct {
	base   http.RoundTripper
	cookie *http.Cookie
	csrf   string
	origin string
}

func (c cookieHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if c.cookie != nil {
		clone.AddCookie(c.cookie)
	}
	if c.csrf != "" {
		clone.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: c.csrf})
		clone.Header.Set("X-CSRF-Token", c.csrf)
	}
	if c.origin != "" {
		clone.Header.Set("Origin", c.origin)
	}
	return c.base.RoundTrip(clone)
}

// TestBridge_EndToEnd_CORS_FoundryImport_Pairing_PartyMarker pins Issue #729
// end-to-end against real Postgres and real managementMounts:
//  1. Cookie-authenticated Connect RPCs emit NO Access-Control-Allow-Origin.
//  2. /api/bridge/v1/... emits Access-Control-Allow-Origin: *, NEVER
//     Access-Control-Allow-Credentials, and rejects cookie-only requests (401).
//  3. Foundry import populates external_source="foundry" + external_id on Maps,
//     Pins, and KG Nodes.
//  4. GM mints a pairing code via Connect RPC, client pairs via POST
//     /api/bridge/v1/pair (single-use), moves the live Party Marker on the
//     Foundry-imported map via PUT /api/bridge/v1/party-marker, a token lacking
//     map:write gets 403, revoking the token immediately yields 401, and the
//     Audit Trail records source="bridge" events without leaking secrets.
func TestBridge_EndToEnd_CORS_FoundryImport_Pairing_PartyMarker(t *testing.T) {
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

	const sessionTok = "e2e-gm-session-token"
	prov, err := store.ProvisionSignup(ctx, storage.SignupParams{
		User:       storage.UpsertUserParams{DiscordUserID: "729000000000000001", Name: "Bridge GM"},
		TenantName: "Bridge Table",
		Session:    storage.NewSession{Token: sessionTok, ExpiresAt: time.Now().Add(time.Hour)},
		PlanSlug:   "trial",
	})
	if err != nil {
		t.Fatalf("ProvisionSignup: %v", err)
	}

	// Import a Foundry world with a Scene, Note Pin, and Journal Entry so
	// external_source="foundry" and external_id are populated in Postgres.
	world := &fvtt.World{
		Title:  "Curse of Strahd",
		System: "dnd5e",
		Scenes: []fvtt.Scene{{
			ID:     "SceneBarovia01",
			Name:   "Village of Barovia",
			Width:  1000,
			Height: 1000,
			Notes: []fvtt.Note{{
				ID:   "NoteTavern01",
				Text: "Blood of the Vine Tavern",
				X:    300,
				Y:    400,
			}},
		}},
		Journals: []fvtt.Journal{{
			ID:   "JournalLore01",
			Name: "History of Barovia",
			Pages: []fvtt.Page{{
				ID:   "Page01",
				Name: "Overview",
				Type: "text",
				HTML: "<p>A mist-shrouded valley.</p>",
			}},
		}},
	}
	b, _, err := foundry.Convert(world, foundry.Options{Visibility: foundry.VisibilityOpen})
	if err != nil {
		t.Fatalf("foundry.Convert: %v", err)
	}
	imp, err := bundle.Import(ctx, bundle.PGStore{Store: store}, prov.Tenant.ID, b)
	if err != nil {
		t.Fatalf("bundle.Import: %v", err)
	}
	if err := store.SetActiveCampaign(ctx, prov.User.DiscordUserID, imp.CampaignID); err != nil {
		t.Fatalf("SetActiveCampaign: %v", err)
	}

	// Verify imported map & node have external_source="foundry" + external_id.
	importedMap, err := store.ResolveMapByExternalID(ctx, imp.CampaignID, foundry.ExternalSource, "SceneBarovia01")
	if err != nil {
		t.Fatalf("ResolveMapByExternalID after Foundry import: %v", err)
	}
	if _, err := store.ResolvePinByExternalID(ctx, imp.CampaignID, importedMap.ID, foundry.ExternalSource, "NoteTavern01"); err != nil {
		t.Fatalf("ResolvePinByExternalID after Foundry import: %v", err)
	}
	if _, err := store.ResolveNodeByExternalID(ctx, imp.CampaignID, foundry.ExternalSource, "JournalLore01"); err != nil {
		t.Fatalf("ResolveNodeByExternalID after Foundry import: %v", err)
	}

	// Start a live voice session row for the imported campaign so Party Marker can update.
	vs, err := store.CreateVoiceSession(ctx, imp.CampaignID)
	if err != nil {
		t.Fatalf("CreateVoiceSession: %v", err)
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
	const csrfTok = "e2e-bridge-csrf-token"
	const vttOrigin = "https://foundry.example.com:30000"

	// 1. Cookie-authenticated Connect RPC MUST NOT emit Access-Control-Allow-Origin.
	connectReq, err := http.NewRequest(http.MethodPost, srv.URL+"/api"+managementv1connect.CampaignServiceGetActiveCampaignProcedure, strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("build connect req: %v", err)
	}
	connectReq.Header.Set("Content-Type", "application/json")
	connectReq.Header.Set("Origin", vttOrigin)
	connectReq.Header.Set("X-CSRF-Token", csrfTok)
	connectReq.AddCookie(gmCookie)
	connectReq.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: csrfTok})
	connectResp, err := http.DefaultClient.Do(connectReq)
	if err != nil {
		t.Fatalf("connect req: %v", err)
	}
	_ = connectResp.Body.Close()
	if connectResp.StatusCode != http.StatusOK {
		t.Fatalf("cookie Connect RPC status = %d, want 200", connectResp.StatusCode)
	}
	if acao := connectResp.Header.Get("Access-Control-Allow-Origin"); acao != "" {
		t.Fatalf("cookie-authenticated Connect RPC emitted Access-Control-Allow-Origin = %q, MUST be empty", acao)
	}

	// 2. Bridge route emits ACAO: *, NEVER ACAC, and rejects cookie-only auth with 401.
	bridgeCookieReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/bridge/v1/status", nil)
	bridgeCookieReq.Header.Set("Origin", vttOrigin)
	bridgeCookieReq.AddCookie(gmCookie)
	bridgeCookieResp, err := http.DefaultClient.Do(bridgeCookieReq)
	if err != nil {
		t.Fatalf("bridge cookie req: %v", err)
	}
	_ = bridgeCookieResp.Body.Close()
	if bridgeCookieResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bridge with session cookie only status = %d, want 401", bridgeCookieResp.StatusCode)
	}
	if acao := bridgeCookieResp.Header.Get("Access-Control-Allow-Origin"); acao != "*" {
		t.Errorf("bridge ACAO = %q, want *", acao)
	}
	if acac := bridgeCookieResp.Header.Get("Access-Control-Allow-Credentials"); acac != "" {
		t.Errorf("bridge ACAC = %q, MUST be empty", acac)
	}

	// 3. GM creates a pairing code (map:write) and a read-only token (kg:read) via Connect RPC.
	rpcClient := managementv1connect.NewCampaignServiceClient(
		&http.Client{Transport: cookieHeaderTransport{base: http.DefaultTransport, cookie: gmCookie, csrf: csrfTok}},
		srv.URL+"/api",
	)
	pairRPCResp, err := rpcClient.CreateBridgePairingCode(ctx, connect.NewRequest(&managementv1.CreateBridgePairingCodeRequest{
		CampaignId: imp.CampaignID.String(),
		Name:       "Foundry Live Table",
		Visibility: storage.TokenVisibilityGM,
		Scopes:     []string{storage.TokenScopeMapWrite},
	}))
	if err != nil {
		t.Fatalf("CreateBridgePairingCode RPC: %v", err)
	}
	rawCode := pairRPCResp.Msg.GetRawCode()
	if rawCode == "" {
		t.Fatal("CreateBridgePairingCode returned empty raw_code")
	}

	readOnlyRPCResp, err := rpcClient.CreateMachineToken(ctx, connect.NewRequest(&managementv1.CreateMachineTokenRequest{
		CampaignId: imp.CampaignID.String(),
		Name:       "Read Only Client",
		Visibility: storage.TokenVisibilityGM,
		Scopes:     []string{storage.TokenScopeKGRead},
	}))
	if err != nil {
		t.Fatalf("CreateMachineToken RPC: %v", err)
	}
	readOnlyToken := readOnlyRPCResp.Msg.GetRawToken()

	// 4. Client pairs via POST /api/bridge/v1/pair (single-use).
	pairBody, _ := json.Marshal(map[string]string{"code": rawCode})
	pairHTTPResp, err := http.Post(srv.URL+"/api/bridge/v1/pair", "application/json", bytes.NewReader(pairBody))
	if err != nil {
		t.Fatalf("POST /api/bridge/v1/pair: %v", err)
	}
	pairRespBytes, _ := io.ReadAll(pairHTTPResp.Body)
	_ = pairHTTPResp.Body.Close()
	if pairHTTPResp.StatusCode != http.StatusOK {
		t.Fatalf("pair status = %d, want 200 (body=%s)", pairHTTPResp.StatusCode, pairRespBytes)
	}
	var paired struct {
		Token   string `json:"token"`
		TokenID string `json:"token_id"`
	}
	if err := json.Unmarshal(pairRespBytes, &paired); err != nil {
		t.Fatalf("decode pair response: %v", err)
	}
	if !strings.HasPrefix(paired.Token, "glx_") {
		t.Fatalf("paired token %q missing glx_ prefix", paired.Token)
	}

	// Reusing the same pairing code fails 401.
	pairReuseResp, err := http.Post(srv.URL+"/api/bridge/v1/pair", "application/json", bytes.NewReader(pairBody))
	if err != nil {
		t.Fatalf("reused pair POST: %v", err)
	}
	_ = pairReuseResp.Body.Close()
	if pairReuseResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reused pairing code status = %d, want 401", pairReuseResp.StatusCode)
	}

	// 5. Move Party Marker on Foundry-imported map using external_id + pin_external_id + coords.
	moveBody := `{"external_id":"SceneBarovia01","pin_external_id":"NoteTavern01","x":0.3,"y":0.4}`
	moveReq, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/bridge/v1/party-marker", strings.NewReader(moveBody))
	moveReq.Header.Set("Authorization", "Bearer "+paired.Token)
	moveReq.Header.Set("Content-Type", "application/json")
	moveResp, err := http.DefaultClient.Do(moveReq)
	if err != nil {
		t.Fatalf("PUT party-marker: %v", err)
	}
	moveBytes, _ := io.ReadAll(moveResp.Body)
	_ = moveResp.Body.Close()
	if moveResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT party-marker status = %d, want 200 (body=%s)", moveResp.StatusCode, moveBytes)
	}

	// Confirm persisted in Postgres.
	pm, err := store.GetPartyMarker(ctx, imp.CampaignID, vs.ID)
	if err != nil {
		t.Fatalf("GetPartyMarker: %v", err)
	}
	if !pm.MapID.Valid || pm.MapID.UUID != importedMap.ID || !pm.PinID.Valid {
		t.Fatalf("persisted party marker mismatch: %+v", pm)
	}

	// 6. Token without map:write gets 403.
	deniedReq, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/bridge/v1/party-marker", strings.NewReader(moveBody))
	deniedReq.Header.Set("Authorization", "Bearer "+readOnlyToken)
	deniedResp, err := http.DefaultClient.Do(deniedReq)
	if err != nil {
		t.Fatalf("denied PUT party-marker: %v", err)
	}
	_ = deniedResp.Body.Close()
	if deniedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("token without map:write status = %d, want 403", deniedResp.StatusCode)
	}

	// 7. Revoking the paired token via Connect RPC immediately invalidates it (401).
	if _, err := rpcClient.RevokeMachineToken(ctx, connect.NewRequest(&managementv1.RevokeMachineTokenRequest{
		CampaignId: imp.CampaignID.String(),
		Id:         paired.TokenID,
	})); err != nil {
		t.Fatalf("RevokeMachineToken RPC: %v", err)
	}
	revokedReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/bridge/v1/status", nil)
	revokedReq.Header.Set("Authorization", "Bearer "+paired.Token)
	revokedResp, err := http.DefaultClient.Do(revokedReq)
	if err != nil {
		t.Fatalf("revoked GET status: %v", err)
	}
	_ = revokedResp.Body.Close()
	if revokedResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d, want 401", revokedResp.StatusCode)
	}

	// 8. Flush Audit Trail and assert source="bridge" rows exist without leaking secrets.
	auditRec.Shutdown()
	events, err := store.ListAuditEvents(ctx, storage.AuditFilter{
		TenantID: &prov.Tenant.ID,
	})
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	var bridgeEvents []storage.AuditEvent
	for _, ev := range events {
		if ev.Source == storage.AuditSourceBridge {
			bridgeEvents = append(bridgeEvents, ev)
		}
	}
	if len(bridgeEvents) < 3 {
		t.Fatalf("expected >= 3 bridge audit events (pair, party-marker, permission_denied), got %d", len(bridgeEvents))
	}
	rawJSON, _ := json.Marshal(bridgeEvents)
	if strings.Contains(string(rawJSON), paired.Token) || strings.Contains(string(rawJSON), rawCode) {
		t.Fatal("audit trail leaked raw machine token or pairing code")
	}
}

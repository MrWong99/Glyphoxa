//go:build integration

package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// discordStubTransport intercepts requests to discord.com so the real
// managementMounts OAuth callback runs end-to-end against Postgres without
// hitting the network.
type discordStubTransport struct {
	base   http.RoundTripper
	userID string
	name   string
}

func (d discordStubTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "discord.com" {
		return d.base.RoundTrip(req)
	}
	var body string
	switch req.URL.Path {
	case "/api/oauth2/token":
		body = `{"access_token":"stub-access","token_type":"Bearer","expires_in":3600}`
	case "/api/users/@me":
		body = `{"id":"` + d.userID + `","username":"` + d.name + `","global_name":"` + d.name + `"}`
	default:
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("unexpected discord path")),
			Request:    req,
		}, nil
	}
	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     hdr,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

// TestManagementMounts_SignupThrottleWiring pins Item 5 of #778 through real
// managementMounts and Postgres:
//  1. open-mode preflight refuses a platform signup Plan whose fallback slug
//     names no synced Plan;
//  2. with SignupPolicy{MaxTenants: 1} and one existing Tenant, an open-mode
//     OAuth callback for a stranger redirects to /login?error=signups_paused.
func TestManagementMounts_SignupThrottleWiring(t *testing.T) {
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

	pol := auth.SignupPolicy{FallbackPlanSlug: "missing-fallback"}
	if err := signupThrottlePreflight(ctx, store, "trial", &pol, log); err == nil || !strings.Contains(err.Error(), "plans-sync") {
		t.Fatalf("signupThrottlePreflight err = %v, want refusal mentioning plans-sync", err)
	}

	// Seed one existing Tenant so MaxTenants: 1 is already reached.
	if _, err := store.ProvisionSignup(ctx, storage.SignupParams{
		User:       storage.UpsertUserParams{DiscordUserID: "610000000000000001", Name: "First GM"},
		TenantName: "First Table",
		Session:    storage.NewSession{Token: "tok-first", ExpiresAt: time.Now().Add(time.Hour)},
		PlanSlug:   "trial",
	}); err != nil {
		t.Fatalf("seed existing tenant: %v", err)
	}

	origTransport := http.DefaultTransport
	http.DefaultTransport = discordStubTransport{
		base:   origTransport,
		userID: "1584271948806881280", // valid snowflake old enough for trial checks
		name:   "Stranger",
	}
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	t.Setenv("GLYPHOXA_RATE_LIMIT", "off")
	t.Setenv("DISCORD_OAUTH_CLIENT_ID", "cid")
	t.Setenv("DISCORD_OAUTH_CLIENT_SECRET", "csecret")
	t.Setenv("DISCORD_OAUTH_REDIRECT_URL", "http://127.0.0.1/auth/discord/callback")

	sessions := session.NewIntentControl(store, log, session.IntentControlConfig{})
	mounts := managementMounts(t.Context(), store, nil, nil, nil, log,
		sessions, nil, nil, nil, nil, nil, nil, nil, nil, "", auth.AdmissionOpen,
		auth.PlatformAdmins{}, "trial", auth.SignupPolicy{MaxTenants: 1}, nil,
		newOffSessionMetering(auth.AdmissionOpen, store, log), llmbuild.DeploymentDefault{}, nil)

	mux := http.NewServeMux()
	for _, m := range mounts {
		mux.Handle(m.Path, m.Handler)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/auth/discord/callback?state=nonce-1&code=code-1", nil)
	if err != nil {
		t.Fatalf("build callback request: %v", err)
	}
	req.AddCookie(&http.Cookie{Name: "glyphoxa_oauth_state", Value: "nonce-1.aup"})

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("callback request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/login?error=signups_paused" {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status=%d location=%q body=%q, want 302 /login?error=signups_paused",
			resp.StatusCode, resp.Header.Get("Location"), string(body))
	}
}

// TestManagementMounts_ApproveProposalHonorsQuota pins Item 24 of #778 through
// real managementMounts and Postgres: dropping campaignSrv.SetQuota(quota)
// lets the approval succeed instead of returning ResourceExhausted with
// Glyphoxa-Limit: max_nodes.
func TestManagementMounts_ApproveProposalHonorsQuota(t *testing.T) {
	ctx := context.Background()
	store := bootMigratedStore(t)
	log := slog.New(slog.DiscardHandler)

	if _, err := store.SyncPlans(ctx, []storage.PlanSpec{{
		Slug:        "tiny",
		DisplayName: "Tiny",
		KeySource:   "byok",
		Limits:      json.RawMessage(`{"max_nodes": 1}`),
	}}, false); err != nil {
		t.Fatalf("sync tiny plan: %v", err)
	}

	const hostToken = "tok-quota-host"
	const csrfToken = "csrf-quota-host"
	host, err := store.ProvisionSignup(ctx, storage.SignupParams{
		User:       storage.UpsertUserParams{DiscordUserID: "620000000000000001", Name: "Quota GM"},
		TenantName: "Quota Table",
		Session:    storage.NewSession{Token: hostToken, ExpiresAt: time.Now().Add(time.Hour)},
		PlanSlug:   "tiny",
	})
	if err != nil {
		t.Fatalf("provision host: %v", err)
	}

	campaignID, err := store.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: host.Tenant.ID, Name: "Cap Campaign", System: "dnd5e", Language: "en",
	})
	if err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	butler, err := store.GetButler(ctx, campaignID)
	if err != nil {
		t.Fatalf("get butler: %v", err)
	}
	if _, err := store.CreateNode(ctx, storage.NewKGNode{
		CampaignID: campaignID, Type: storage.KGNodeNPC, Name: "Existing NPC",
	}); err != nil {
		t.Fatalf("create existing node: %v", err)
	}

	pw, err := json.Marshal(tool.ProposedWrite{
		V:        kgvocab.ProposalWriteVersion,
		Kind:     kgvocab.KindNode,
		Name:     "Second NPC",
		NodeType: "npc",
		Body:     "Over cap",
	})
	if err != nil {
		t.Fatalf("marshal proposed write: %v", err)
	}
	if err := store.CreateKnowledgeProposal(ctx, campaignID, butler.ID, pw, storage.ProposalSurfaceChat); err != nil {
		t.Fatalf("create knowledge proposal: %v", err)
	}
	pending, err := store.ListPendingKnowledgeProposals(ctx, campaignID)
	if err != nil || len(pending) != 1 {
		t.Fatalf("list pending proposals = %d, err = %v; want 1", len(pending), err)
	}

	t.Setenv("GLYPHOXA_RATE_LIMIT", "off")
	sessions := session.NewIntentControl(store, log, session.IntentControlConfig{})
	mounts := managementMounts(t.Context(), store, nil, nil, nil, log,
		sessions, nil, nil, nil, nil, nil, nil, nil, nil, "", auth.AdmissionOpen,
		auth.PlatformAdmins{}, "tiny", auth.SignupPolicy{}, nil,
		newOffSessionMetering(auth.AdmissionOpen, store, log), llmbuild.DeploymentDefault{}, nil)

	mux := http.NewServeMux()
	for _, m := range mounts {
		mux.Handle(m.Path, m.Handler)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	body, _ := json.Marshal(map[string]string{
		"id":          pending[0].ID.String(),
		"campaign_id": campaignID.String(),
	})
	req, err := http.NewRequest(http.MethodPost,
		srv.URL+"/api"+managementv1connect.CampaignServiceApproveKnowledgeProposalProcedure,
		strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("build approve request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", auth.SessionCookieName+"="+hostToken+"; "+auth.CSRFCookieName+"="+csrfToken)
	req.Header.Set("X-CSRF-Token", csrfToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("approve request: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(raw), `"resource_exhausted"`) {
		t.Fatalf("status=%d body=%q, want 429 resource_exhausted", resp.StatusCode, string(raw))
	}
	if got := resp.Header.Get(limits.LimitHeader); got != string(limits.MaxNodes) {
		t.Errorf("%s header = %q, want %q", limits.LimitHeader, got, limits.MaxNodes)
	}
}

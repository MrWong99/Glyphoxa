package auth_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// recordingSink is an audit.Sink that keeps what it was given.
type recordingSink struct {
	mu     sync.Mutex
	events []storage.AuditEvent
}

func (s *recordingSink) Record(_ context.Context, e storage.AuditEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

func (s *recordingSink) all() []storage.AuditEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]storage.AuditEvent(nil), s.events...)
}

// auditedAuthClient mounts the real AuthServer behind an audited stack whose
// session resolves to u in workspace ws.
func auditedAuthClient(t *testing.T, u storage.User, ws auth.WorkspaceResolver, renamer *fakeRenamer, sink *recordingSink) managementv1connect.AuthServiceClient {
	t.Helper()
	authn := fakeAuthN{users: map[string]storage.User{validToken: u}}
	stack := auth.NewPolicy(authn, nil).WithWorkspaces(ws).WithAudit(sink, auth.EdgeConfig{}).Stack(
		managementv1connect.AuthServiceGetCurrentUserProcedure)
	server := auth.NewAuthServer(&fakeDeleter{}, fakeNamer{}, renamer, auth.AdmissionAllowlist, auth.EdgeConfig{}, slog.New(slog.DiscardHandler))
	mux := http.NewServeMux()
	mux.Handle(server.Handler(stack.HandlerOptions()...))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return managementv1connect.NewAuthServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
}

// A mutation that reaches its handler is recorded with who made it, in which
// Tenant, from where, and how it ended.
func TestAudit_ConnectMutationRecordsActor(t *testing.T) {
	t.Parallel()
	u := storage.User{ID: uuid.New(), DiscordUserID: "777", Name: "Ilse Brandt", Role: "operator"}
	tenant := uuid.New()
	sink := &recordingSink{}
	client := auditedAuthClient(t, u, &fakeWorkspaces{ws: storage.Workspace{TenantID: tenant}}, &fakeRenamer{}, sink)

	if _, err := client.RenameTenant(context.Background(), signedIn(&managementv1.RenameTenantRequest{Name: "Ilse's Table"})); err != nil {
		t.Fatalf("RenameTenant: %v", err)
	}
	got := sink.all()
	if len(got) != 1 {
		t.Fatalf("events = %d, want 1: %+v", len(got), got)
	}
	e := got[0]
	if e.Source != storage.AuditSourceWeb || e.Action != managementv1connect.AuthServiceRenameTenantProcedure || e.Outcome != storage.AuditOutcomeOK {
		t.Errorf("event = %s %s %s, want web RenameTenant ok", e.Source, e.Action, e.Outcome)
	}
	if e.ActorUserID == nil || *e.ActorUserID != u.ID || e.ActorDiscordID != "777" || e.ActorName != "Ilse Brandt" {
		t.Errorf("actor = %v/%q/%q, want the session's user", e.ActorUserID, e.ActorDiscordID, e.ActorName)
	}
	if e.TenantID == nil || *e.TenantID != tenant || e.Guest || e.CampaignID != nil {
		t.Errorf("scope = tenant %v guest %v campaign %v, want the own Tenant", e.TenantID, e.Guest, e.CampaignID)
	}
	if e.IP == "" {
		t.Error("no client address recorded")
	}
	// The new name is payload, not identity: it must not reach the trail.
	for k, v := range e.Targets {
		if v == "Ilse's Table" {
			t.Errorf("payload leaked into targets[%q]", k)
		}
	}
}

// A handler failure is recorded with the Connect code it answered.
func TestAudit_ConnectMutationRecordsFailure(t *testing.T) {
	t.Parallel()
	u := storage.User{ID: uuid.New(), DiscordUserID: "777", Name: "Ilse Brandt", Role: "operator"}
	sink := &recordingSink{}
	client := auditedAuthClient(t, u, &fakeWorkspaces{ws: storage.Workspace{TenantID: uuid.New()}}, &fakeRenamer{err: errors.New("db down")}, sink)

	if _, err := client.RenameTenant(context.Background(), signedIn(&managementv1.RenameTenantRequest{Name: "x"})); err == nil {
		t.Fatal("RenameTenant succeeded over a failing store")
	}
	got := sink.all()
	if len(got) != 1 || got[0].Outcome == storage.AuditOutcomeOK || got[0].Outcome == "" {
		t.Fatalf("events = %+v, want one non-ok outcome", got)
	}
}

// Reads are not audited — the trail answers "who changed this".
func TestAudit_ReadsAreNotRecorded(t *testing.T) {
	t.Parallel()
	u := storage.User{ID: uuid.New(), DiscordUserID: "777", Name: "Ilse Brandt", Role: "operator"}
	sink := &recordingSink{}
	client := auditedAuthClient(t, u, &fakeWorkspaces{ws: storage.Workspace{TenantID: uuid.New()}}, &fakeRenamer{}, sink)

	_, _ = client.GetAdmissionMode(context.Background(), signedIn(&managementv1.GetAdmissionModeRequest{}))
	if got := sink.all(); len(got) != 0 {
		t.Fatalf("a read was audited: %+v", got)
	}
}

// A Campaign Guest refused a GM-only mutation is recorded — who probed what —
// while an anonymous refusal is not (anyone can produce those at will).
func TestAudit_Denials(t *testing.T) {
	t.Parallel()
	u := storage.User{ID: uuid.New(), DiscordUserID: "888", Name: "Mika Tran", Role: "operator"}
	host, campaign := uuid.New(), uuid.New()

	t.Run("authenticated guest", func(t *testing.T) {
		t.Parallel()
		sink := &recordingSink{}
		client := auditedAuthClient(t, u, guestOf(host, campaign, auth.RightWikiRead), &fakeRenamer{}, sink)
		_, err := client.RenameTenant(context.Background(), signedIn(&managementv1.RenameTenantRequest{Name: "mine now"}))
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("RenameTenant as guest = %v, want permission_denied", err)
		}
		got := sink.all()
		if len(got) != 1 {
			t.Fatalf("events = %+v, want the refusal", got)
		}
		e := got[0]
		if e.Outcome != "denied_guest" || !e.Guest || e.CampaignID == nil || *e.CampaignID != campaign ||
			e.ActorUserID == nil || *e.ActorUserID != u.ID || e.TenantID == nil || *e.TenantID != host {
			t.Errorf("refusal = %+v, want denied_guest by the guest in their Campaign", e)
		}
	})

	t.Run("anonymous", func(t *testing.T) {
		t.Parallel()
		sink := &recordingSink{}
		client := auditedAuthClient(t, u, &fakeWorkspaces{}, &fakeRenamer{}, sink)
		_, err := client.RenameTenant(context.Background(), connect.NewRequest(&managementv1.RenameTenantRequest{Name: "x"}))
		if connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("anonymous RenameTenant = %v, want unauthenticated", err)
		}
		if got := sink.all(); len(got) != 0 {
			t.Fatalf("an anonymous refusal was audited: %+v", got)
		}
	})
}

// A state-changing plain mount is recorded with its path ids and status; a
// GET mount is not.
func TestAudit_PlainMounts(t *testing.T) {
	t.Parallel()
	u := storage.User{ID: uuid.New(), DiscordUserID: "777", Name: "Ilse Brandt", Role: "operator"}
	tenant := uuid.New()
	sink := &recordingSink{}
	policy := auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: u}}, nil).
		WithWorkspaces(&fakeWorkspaces{ws: storage.Workspace{TenantID: tenant}}).
		WithAudit(sink, auth.EdgeConfig{ClientIPHeader: "CF-Connecting-IP"})
	mounts := auth.MustGuardMounts(policy, []auth.GuardedMount{
		{Pattern: "POST /api/things/{id}/import", Tenant: auth.TenantRequired, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
		})},
		{Pattern: "GET /api/things/{id}", Tenant: auth.TenantRequired, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		})},
	})
	mux := http.NewServeMux()
	for _, m := range mounts {
		mux.Handle(m.Pattern, m.Handler)
	}
	do := func(method, path string) {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Cookie", auth.SessionCookieName+"="+validToken+"; "+auth.CSRFCookieName+"="+csrfValue)
		req.Header.Set("X-CSRF-Token", csrfValue)
		req.Header.Set("CF-Connecting-IP", "203.0.113.9")
		mux.ServeHTTP(httptest.NewRecorder(), req)
	}
	do(http.MethodGet, "/api/things/abc")
	do(http.MethodPost, "/api/things/abc/import")

	got := sink.all()
	if len(got) != 1 {
		t.Fatalf("events = %+v, want only the POST", got)
	}
	e := got[0]
	if e.Source != storage.AuditSourceHTTP || e.Action != "POST /api/things/{id}/import" || e.Outcome != "422" {
		t.Errorf("event = %s %q %s, want http POST … 422", e.Source, e.Action, e.Outcome)
	}
	if e.Targets["id"] != "abc" || e.IP != "203.0.113.9" || e.ActorDiscordID != "777" {
		t.Errorf("targets %v ip %q actor %q, want id=abc from the trusted header by 777", e.Targets, e.IP, e.ActorDiscordID)
	}
}

// Every sign-in outcome is recorded — the admitted one with its route, a
// refusal with who was refused and why.
func TestAudit_OAuthSignIns(t *testing.T) {
	t.Parallel()
	round := func(du auth.DiscordUser, adm auth.Admission, sink *recordingSink) {
		o := auth.NewOAuth(&fakeOAuthStore{}, &fakeDiscord{user: du}, "/", adm, auth.EdgeConfig{}, nil)
		o.SetAudit(sink)
		form := url.Values{"code": {"the-code"}, "state": {"st-1"}}
		req := httptest.NewRequest(http.MethodGet, "/auth/discord/callback?"+form.Encode(), nil)
		req.AddCookie(&http.Cookie{Name: "glyphoxa_oauth_state", Value: "st-1"})
		o.Callback(httptest.NewRecorder(), req)
	}

	t.Run("platform admin", func(t *testing.T) {
		t.Parallel()
		sink := &recordingSink{}
		round(auth.DiscordUser{ID: "42", Username: "gm"}, allowlistAdmission(&fakeSignup{}, &fakeAccess{}), sink)
		got := sink.all()
		if len(got) != 1 || got[0].Source != storage.AuditSourceAuth || got[0].Action != "login.platform_admin" ||
			got[0].Outcome != storage.AuditOutcomeOK || got[0].ActorDiscordID != "42" || got[0].ActorUserID == nil {
			t.Fatalf("events = %+v, want one ok platform-admin login by 42", got)
		}
	})

	t.Run("stranger refused", func(t *testing.T) {
		t.Parallel()
		sink := &recordingSink{}
		round(auth.DiscordUser{ID: "999", Username: "stranger", GlobalName: "Stranger"}, allowlistAdmission(&fakeSignup{}, &fakeAccess{}), sink)
		got := sink.all()
		if len(got) != 1 || got[0].Action != "login.rejected" || got[0].Outcome != "denied_not_admitted" ||
			got[0].ActorDiscordID != "999" || got[0].ActorName != "Stranger" || got[0].ActorUserID != nil {
			t.Fatalf("events = %+v, want one refusal of 999 with no user row", got)
		}
	})
}

// GetActiveCampaign is fetched on nearly every screen and must not flood the
// trail; it is not recorded because the proto marks it NO_SIDE_EFFECTS (#752).
func TestAudit_ReadIsNotRecorded(t *testing.T) {
	t.Parallel()
	u := storage.User{ID: uuid.New(), DiscordUserID: "777", Name: "Ilse Brandt", Role: "operator"}
	sink := &recordingSink{}
	stack := auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: u}}, nil).
		WithWorkspaces(&fakeWorkspaces{ws: storage.Workspace{TenantID: uuid.New()}}).
		WithAudit(sink, auth.EdgeConfig{}).Stack()
	mux := http.NewServeMux()
	mux.Handle(managementv1connect.NewCampaignServiceHandler(managementv1connect.UnimplementedCampaignServiceHandler{}, stack.HandlerOptions()...))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := managementv1connect.NewCampaignServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())

	_, _ = client.GetActiveCampaign(context.Background(), signedIn(&managementv1.GetActiveCampaignRequest{}))
	_, _ = client.DeleteMap(context.Background(), signedIn(&managementv1.DeleteMapRequest{Id: "m-1"}))
	got := sink.all()
	if len(got) != 1 || got[0].Action != managementv1connect.CampaignServiceDeleteMapProcedure || got[0].Targets["id"] != "m-1" {
		t.Fatalf("events = %+v, want only DeleteMap with its id", got)
	}
}

// A mutation refused for a malformed Campaign Scope (#692) is still a
// mutation that failed: the trail records it like any other failure.
func TestAudit_InvalidCampaignScopeIsRecorded(t *testing.T) {
	t.Parallel()
	u := storage.User{ID: uuid.New(), DiscordUserID: "777", Name: "Ilse Brandt", Role: "operator"}
	sink := &recordingSink{}
	stack := auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: u}}, nil).
		WithWorkspaces(&fakeWorkspaces{ws: storage.Workspace{TenantID: uuid.New()}}).
		WithAudit(sink, auth.EdgeConfig{}).Stack()
	mux := http.NewServeMux()
	mux.Handle(managementv1connect.NewCampaignServiceHandler(managementv1connect.UnimplementedCampaignServiceHandler{}, stack.HandlerOptions()...))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := managementv1connect.NewCampaignServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())

	_, err := client.DeleteMap(context.Background(), signedIn(&managementv1.DeleteMapRequest{Id: "m-1", CampaignId: "not-a-uuid"}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument", connect.CodeOf(err))
	}
	got := sink.all()
	if len(got) != 1 || got[0].Action != managementv1connect.CampaignServiceDeleteMapProcedure || got[0].Outcome != "invalid_argument" {
		t.Fatalf("events = %+v, want one DeleteMap invalid_argument", got)
	}
}

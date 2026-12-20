package auth_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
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

	t.Run("authenticated csrf denial", func(t *testing.T) {
		t.Parallel()
		sink := &recordingSink{}
		client := auditedAuthClient(t, u, guestOf(host, campaign, auth.RightWikiRead), &fakeRenamer{}, sink)
		req := connect.NewRequest(&managementv1.RenameTenantRequest{Name: "forged"})
		req.Header().Set("Cookie", auth.SessionCookieName+"="+validToken)
		_, err := client.RenameTenant(context.Background(), req)
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("CSRF-denied RenameTenant = %v, want permission_denied", err)
		}
		got := sink.all()
		if len(got) != 1 {
			t.Fatalf("events = %+v, want one CSRF denial", got)
		}
		e := got[0]
		if e.Outcome != "denied_csrf" || e.Action != managementv1connect.AuthServiceRenameTenantProcedure {
			t.Errorf("event = %s %s, want RenameTenant denied_csrf", e.Action, e.Outcome)
		}
		if e.ActorUserID == nil || *e.ActorUserID != u.ID || e.ActorDiscordID != u.DiscordUserID {
			t.Errorf("actor = %v/%q, want %s/%q", e.ActorUserID, e.ActorDiscordID, u.ID, u.DiscordUserID)
		}
		// Pin today's fields: CSRF runs before workspace resolution, so tenant,
		// guest and campaign are unset until #692 changes that.
		if e.TenantID != nil || e.Guest || e.CampaignID != nil {
			t.Errorf("scope = tenant %v guest %v campaign %v, want all unset today", e.TenantID, e.Guest, e.CampaignID)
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

	// A read with a malformed Campaign Scope is refused too, and writes no row.
	_, err = client.GetActiveCampaign(context.Background(), signedIn(&managementv1.GetActiveCampaignRequest{CampaignId: "not-a-uuid"}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("GetActiveCampaign code = %v, want InvalidArgument", connect.CodeOf(err))
	}
	if got := sink.all(); len(got) != 1 {
		t.Fatalf("events after malformed read = %+v, want still 1 (reads must not be audited)", got)
	}
}

// tableActionService stands in for the rpc tier's Table Actions (ADR-0070):
// Say and Direct succeed.
type tableActionService struct {
	managementv1connect.UnimplementedSessionServiceHandler
}

func (tableActionService) Say(context.Context, *connect.Request[managementv1.SayRequest]) (*connect.Response[managementv1.SayResponse], error) {
	return connect.NewResponse(&managementv1.SayResponse{}), nil
}

func (tableActionService) Direct(context.Context, *connect.Request[managementv1.DirectRequest]) (*connect.Response[managementv1.DirectResponse], error) {
	return connect.NewResponse(&managementv1.DirectResponse{}), nil
}

// tableActionClient mounts tableActionService behind an audited stack whose
// session resolves to workspace ws.
func tableActionClient(t *testing.T, ws auth.WorkspaceResolver, sink *recordingSink) managementv1connect.SessionServiceClient {
	t.Helper()
	u := storage.User{ID: uuid.New(), DiscordUserID: "777", Name: "Ilse Brandt", Role: "operator"}
	stack := auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: u}}, nil).
		WithWorkspaces(ws).WithAudit(sink, auth.EdgeConfig{}).Stack()
	mux := http.NewServeMux()
	mux.Handle(managementv1connect.NewSessionServiceHandler(tableActionService{}, stack.HandlerOptions()...))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
}

// A Direct and a Say are audited like any mutation: who, which Agent, which
// Campaign. The GM Directive's note and the spoken line are payload, never
// identity, so neither reaches the row (ADR-0059: the note is never
// persisted). The same holds for the row of a Campaign Guest's refused call.
func TestAudit_TableActionsRecordNoNoteAndNoText(t *testing.T) {
	t.Parallel()
	const (
		note = "bart-secretly-works-for-the-baron"
		line = "the-vault-code-is-4471"
	)
	agent, campaign := uuid.NewString(), uuid.New()
	direct := &managementv1.DirectRequest{AgentId: agent, Note: note, Turns: 3, CampaignId: campaign.String()}
	say := &managementv1.SayRequest{AgentId: agent, Text: line, CampaignId: campaign.String()}

	// wantClean asserts the row names the Agent and carries neither secret in
	// any field.
	wantClean := func(t *testing.T, e storage.AuditEvent, action, outcome string) {
		t.Helper()
		if e.Action != action || e.Outcome != outcome {
			t.Errorf("event = %s %s, want %s %s", e.Action, e.Outcome, action, outcome)
		}
		if e.Targets["agent_id"] != agent || e.Targets["campaign_id"] != campaign.String() {
			t.Errorf("targets = %v, want the Agent and the Campaign the call named", e.Targets)
		}
		if len(e.Targets) != 2 {
			t.Errorf("targets = %v, want the two id fields only", e.Targets)
		}
		if row := fmt.Sprintf("%+v", e); strings.Contains(row, note) || strings.Contains(row, line) {
			t.Errorf("the audit row carries the note or the line: %s", row)
		}
	}

	t.Run("gm", func(t *testing.T) {
		t.Parallel()
		sink := &recordingSink{}
		client := tableActionClient(t, gm(), sink)
		if _, err := client.Direct(context.Background(), signedIn(direct)); err != nil {
			t.Fatalf("Direct: %v", err)
		}
		if _, err := client.Say(context.Background(), signedIn(say)); err != nil {
			t.Fatalf("Say: %v", err)
		}
		got := sink.all()
		if len(got) != 2 {
			t.Fatalf("events = %+v, want the Direct and the Say", got)
		}
		wantClean(t, got[0], managementv1connect.SessionServiceDirectProcedure, storage.AuditOutcomeOK)
		wantClean(t, got[1], managementv1connect.SessionServiceSayProcedure, storage.AuditOutcomeOK)
	})

	t.Run("refused guest", func(t *testing.T) {
		t.Parallel()
		sink := &recordingSink{}
		client := tableActionClient(t, guestOf(uuid.New(), campaign, auth.RightWikiEdit, auth.RightMapsEdit), sink)
		if _, err := client.Direct(context.Background(), signedIn(direct)); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("Direct as guest = %v, want permission_denied", err)
		}
		if _, err := client.Say(context.Background(), signedIn(say)); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("Say as guest = %v, want permission_denied", err)
		}
		got := sink.all()
		if len(got) != 2 {
			t.Fatalf("events = %+v, want both refusals", got)
		}
		wantClean(t, got[0], managementv1connect.SessionServiceDirectProcedure, "denied_guest")
		wantClean(t, got[1], managementv1connect.SessionServiceSayProcedure, "denied_guest")
	})
}

type panickingAuthService struct {
	managementv1connect.UnimplementedAuthServiceHandler
	val any
}

func (p panickingAuthService) RenameTenant(context.Context, *connect.Request[managementv1.RenameTenantRequest]) (*connect.Response[managementv1.RenameTenantResponse], error) {
	panic(p.val)
}

// A panicking unary handler or plain mount records one panic (or aborted for
// http.ErrAbortHandler) row via defer and re-raises the panic unchanged (#750).
func TestAudit_PanicsAndAborts(t *testing.T) {
	t.Parallel()
	u := storage.User{ID: uuid.New(), DiscordUserID: "777", Name: "Ilse Brandt", Role: "operator"}
	tenant := uuid.New()

	callWithRecover := func(fn func()) (recovered any) {
		defer func() { recovered = recover() }()
		fn()
		return nil
	}

	t.Run("unary panic", func(t *testing.T) {
		t.Parallel()
		sink := &recordingSink{}
		stack := auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: u}}, nil).
			WithWorkspaces(&fakeWorkspaces{ws: storage.Workspace{TenantID: tenant}}).
			WithAudit(sink, auth.EdgeConfig{}).Stack()
		mux := http.NewServeMux()
		mux.Handle(managementv1connect.NewAuthServiceHandler(panickingAuthService{val: "boom"}, stack.HandlerOptions()...))

		req := httptest.NewRequest(http.MethodPost, managementv1connect.AuthServiceRenameTenantProcedure, strings.NewReader(`{"name":"x"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Cookie", auth.SessionCookieName+"="+validToken+"; "+auth.CSRFCookieName+"="+csrfValue)
		req.Header.Set("X-CSRF-Token", csrfValue)

		rec := callWithRecover(func() { mux.ServeHTTP(httptest.NewRecorder(), req) })
		if rec != "boom" {
			t.Fatalf("recovered = %v, want %q re-raised unchanged", rec, "boom")
		}
		got := sink.all()
		if len(got) != 1 || got[0].Outcome != storage.AuditOutcomePanic || got[0].Action != managementv1connect.AuthServiceRenameTenantProcedure {
			t.Fatalf("events = %+v, want one RenameTenant panic row", got)
		}
	})

	t.Run("unary ErrAbortHandler", func(t *testing.T) {
		t.Parallel()
		sink := &recordingSink{}
		stack := auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: u}}, nil).
			WithWorkspaces(&fakeWorkspaces{ws: storage.Workspace{TenantID: tenant}}).
			WithAudit(sink, auth.EdgeConfig{}).Stack()
		mux := http.NewServeMux()
		mux.Handle(managementv1connect.NewAuthServiceHandler(panickingAuthService{val: http.ErrAbortHandler}, stack.HandlerOptions()...))

		req := httptest.NewRequest(http.MethodPost, managementv1connect.AuthServiceRenameTenantProcedure, strings.NewReader(`{"name":"x"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Cookie", auth.SessionCookieName+"="+validToken+"; "+auth.CSRFCookieName+"="+csrfValue)
		req.Header.Set("X-CSRF-Token", csrfValue)

		rec := callWithRecover(func() { mux.ServeHTTP(httptest.NewRecorder(), req) })
		if rec != http.ErrAbortHandler {
			t.Fatalf("recovered = %v, want http.ErrAbortHandler re-raised unchanged", rec)
		}
		got := sink.all()
		if len(got) != 1 || got[0].Outcome != storage.AuditOutcomeAborted {
			t.Fatalf("events = %+v, want one aborted row", got)
		}
	})

	for name, tc := range map[string]struct {
		val         any
		wantOutcome string
	}{
		"plain mount panic":           {val: "mount-boom", wantOutcome: storage.AuditOutcomePanic},
		"plain mount ErrAbortHandler": {val: http.ErrAbortHandler, wantOutcome: storage.AuditOutcomeAborted},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sink := &recordingSink{}
			policy := auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: u}}, nil).
				WithWorkspaces(&fakeWorkspaces{ws: storage.Workspace{TenantID: tenant}}).
				WithAudit(sink, auth.EdgeConfig{})
			mounts := auth.MustGuardMounts(policy, []auth.GuardedMount{
				{Pattern: "POST /api/things/{id}/import", Tenant: auth.TenantRequired, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
					panic(tc.val)
				})},
			})
			mux := http.NewServeMux()
			for _, m := range mounts {
				mux.Handle(m.Pattern, m.Handler)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/things/abc/import", nil)
			req.Header.Set("Cookie", auth.SessionCookieName+"="+validToken+"; "+auth.CSRFCookieName+"="+csrfValue)
			req.Header.Set("X-CSRF-Token", csrfValue)

			rec := callWithRecover(func() { mux.ServeHTTP(httptest.NewRecorder(), req) })
			if rec != tc.val {
				t.Fatalf("recovered = %v, want %v re-raised unchanged", rec, tc.val)
			}
			got := sink.all()
			if len(got) != 1 || got[0].Source != storage.AuditSourceHTTP || got[0].Outcome != tc.wantOutcome || got[0].Targets["id"] != "abc" {
				t.Fatalf("events = %+v, want one http %s row with id=abc", got, tc.wantOutcome)
			}
		})
	}
}

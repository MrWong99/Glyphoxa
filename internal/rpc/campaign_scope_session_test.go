package rpc_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// sessionScopeWorld is one Tenant with campaign A (durable, and live when the
// manager says so) and campaign B, which the request names (#692).
type sessionScopeWorld struct {
	tenant uuid.UUID
	a, b   storage.Campaign
	store  *fakeSessionStore
	logs   bytes.Buffer
}

func newSessionScopeWorld() *sessionScopeWorld {
	w := &sessionScopeWorld{tenant: uuid.New()}
	w.a = storage.Campaign{ID: uuid.New(), TenantID: w.tenant, Name: "A"}
	w.b = storage.Campaign{ID: uuid.New(), TenantID: w.tenant, Name: "B"}
	w.store = &fakeSessionStore{
		forUser: w.a, campaign: w.a, latestErr: storage.ErrNotFound,
		byID: map[uuid.UUID]storage.Campaign{w.a.ID: w.a, w.b.ID: w.b},
	}
	return w
}

func (w *sessionScopeWorld) archiveB() {
	now := time.Now()
	w.b.ArchivedAt = &now
	w.store.byID[w.b.ID] = w.b
}

// client serves the SessionService for a GM of the world's Tenant, standing
// in for the policy interceptor's Campaign Scope extraction.
func (w *sessionScopeWorld) client(t *testing.T, mgr *fakeSessionManager) managementv1connect.SessionServiceClient {
	t.Helper()
	inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx = auth.WithTenant(ctx, w.tenant)
			ctx = auth.WithUser(ctx, storage.User{DiscordUserID: "999"})
			if g, ok := req.Any().(interface{ GetCampaignId() string }); ok {
				id, _ := uuid.Parse(g.GetCampaignId())
				ctx = auth.WithCampaignScope(ctx, auth.NewCampaignScope(id))
			}
			return next(ctx, req)
		}
	})
	log := slog.New(slog.NewTextHandler(&w.logs, &slog.HandlerOptions{Level: slog.LevelError}))
	mux := http.NewServeMux()
	mux.Handle(rpc.NewSessionServer(mgr, w.store, nil, log).Handler(connect.WithInterceptors(inject)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
}

// liveA is a manager whose Tenant session is live on campaign A.
func (w *sessionScopeWorld) liveA() *fakeSessionManager {
	return &fakeSessionManager{active: true, current: storage.VoiceSession{ID: uuid.New(), CampaignID: w.a.ID, Status: storage.VoiceSessionRunning}}
}

func TestSearchCampaign_RequestedBeatsLive(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	client := w.client(t, w.liveA())
	if _, err := client.SearchTranscriptLines(context.Background(), connect.NewRequest(&managementv1.SearchTranscriptLinesRequest{
		Query: "dragon", CampaignId: w.b.ID.String(),
	})); err != nil {
		t.Fatalf("SearchTranscriptLines: %v", err)
	}
	if w.store.searchCampaign != w.b.ID {
		t.Fatalf("searched campaign %s, want the requested B %s (live A %s)", w.store.searchCampaign, w.b.ID, w.a.ID)
	}
}

func TestStartSession_BindsRequestedCampaign(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	mgr := &fakeSessionManager{}
	if _, err := w.client(t, mgr).StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{
		CampaignId: w.b.ID.String(),
	})); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if mgr.startCampaign != w.b.ID {
		t.Fatalf("started campaign %s, want the requested B %s (durable A %s)", mgr.startCampaign, w.b.ID, w.a.ID)
	}
}

func TestStartSession_ArchivedScopeIsFailedPrecondition(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	w.archiveB()
	mgr := &fakeSessionManager{}
	_, err := w.client(t, mgr).StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{
		CampaignId: w.b.ID.String(),
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "campaign_archived" {
		t.Fatalf("err = %v (reason %q), want FailedPrecondition campaign_archived", err, errorReason(err))
	}
	if mgr.startCalls != 0 {
		t.Fatalf("manager Start called %d times, want 0", mgr.startCalls)
	}
}

func TestListSessions_RequestedCampaign(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	if _, err := w.client(t, w.liveA()).ListSessions(context.Background(), connect.NewRequest(&managementv1.ListSessionsRequest{
		CampaignId: w.b.ID.String(),
	})); err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if w.store.listCampaign != w.b.ID {
		t.Fatalf("listed campaign %s, want the requested B %s (live A %s)", w.store.listCampaign, w.b.ID, w.a.ID)
	}
}

// GetSession is a status poll: an archived scope reads as idle, never as a
// logged Internal error.
func TestGetSession_ArchivedScopeIsIdleNotInternal(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	w.archiveB()
	// B has a last Voice Session: serving the archived scope would leak it.
	w.store.latestErr = nil
	w.store.latest = storage.VoiceSession{ID: uuid.New(), CampaignID: w.b.ID, Status: storage.VoiceSessionEnded}
	resp, err := w.client(t, &fakeSessionManager{}).GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{
		CampaignId: w.b.ID.String(),
	}))
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if resp.Msg.GetActive() || resp.Msg.GetSession() != nil {
		t.Fatalf("response = %+v, want idle with no session", resp.Msg)
	}
	if w.logs.Len() != 0 {
		t.Fatalf("GetSession logged an error: %s", w.logs.String())
	}
}

// TestSessionControl_NotesResolvedCampaignForAudit pins that
// requireSessionInScope calls auth.NoteResolvedCampaign on match (so scoped
// StopSession / SetAllMute audit rows carry the campaign id) and leaves the
// holder unresolved on mismatch (so NoCampaignFallback records NULL).
func TestSessionControl_NotesResolvedCampaignForAudit(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	var last *auth.CampaignScope
	capture := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx = auth.WithTenant(ctx, w.tenant)
			ctx = auth.WithUser(ctx, storage.User{DiscordUserID: "999"})
			if g, ok := req.Any().(interface{ GetCampaignId() string }); ok {
				id, _ := uuid.Parse(g.GetCampaignId())
				last = auth.NewCampaignScope(id)
				ctx = auth.WithCampaignScope(ctx, last)
			}
			return next(ctx, req)
		}
	})
	mux := http.NewServeMux()
	mux.Handle(rpc.NewSessionServer(w.liveA(), w.store, nil, slog.New(slog.DiscardHandler)).Handler(connect.WithInterceptors(capture)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())

	// Call SetAllMute first while the fake session is live, then StopSession.
	if _, err := client.SetAllMute(context.Background(), connect.NewRequest(&managementv1.SetAllMuteRequest{
		CampaignId: w.a.ID.String(),
		Muted:      true,
	})); err != nil {
		t.Fatalf("SetAllMute matching scope: %v", err)
	}
	if id, ok := last.Resolved(); !ok || id != w.a.ID {
		t.Errorf("SetAllMute holder resolved = (%s, %v), want (%s, true)", id, ok, w.a.ID)
	}

	if _, err := client.StopSession(context.Background(), connect.NewRequest(&managementv1.StopSessionRequest{
		CampaignId: w.a.ID.String(),
	})); err != nil {
		t.Fatalf("StopSession matching scope: %v", err)
	}
	if id, ok := last.Resolved(); !ok || id != w.a.ID {
		t.Errorf("StopSession holder resolved = (%s, %v), want (%s, true)", id, ok, w.a.ID)
	}

	// Mismatch leaves the holder unresolved (fake manager is still live on A).
	mgr := w.liveA()
	mux2 := http.NewServeMux()
	mux2.Handle(rpc.NewSessionServer(mgr, w.store, nil, slog.New(slog.DiscardHandler)).Handler(connect.WithInterceptors(capture)))
	srv2 := httptest.NewServer(mux2)
	t.Cleanup(srv2.Close)
	client2 := managementv1connect.NewSessionServiceClient(http.DefaultClient, srv2.URL, connect.WithProtoJSON())
	_, err := client2.StopSession(context.Background(), connect.NewRequest(&managementv1.StopSessionRequest{
		CampaignId: w.b.ID.String(),
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("StopSession mismatch code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
	if id, ok := last.Resolved(); ok {
		t.Errorf("mismatch holder resolved = (%s, true), want unresolved", id)
	}
}

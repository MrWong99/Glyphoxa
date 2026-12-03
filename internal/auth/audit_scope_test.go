package auth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// auditScopeService stands in for the rpc tier: DeletePin "resolves" the
// Campaign in resolve (as resolveActiveCampaign notes it) and answers err.
type auditScopeService struct {
	managementv1connect.UnimplementedCampaignServiceHandler
	resolve uuid.UUID
	err     error
}

func (s *auditScopeService) DeletePin(ctx context.Context, _ *connect.Request[managementv1.DeletePinRequest]) (*connect.Response[managementv1.DeletePinResponse], error) {
	if s.resolve != uuid.Nil {
		auth.NoteResolvedCampaign(ctx, s.resolve)
	}
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(&managementv1.DeletePinResponse{}), nil
}

func (s *auditScopeService) ListMaps(context.Context, *connect.Request[managementv1.ListMapsRequest]) (*connect.Response[managementv1.ListMapsResponse], error) {
	return connect.NewResponse(&managementv1.ListMapsResponse{}), nil
}

// auditScopeClient mounts svc behind an audited stack for the given workspace.
func auditScopeClient(t *testing.T, ws *fakeWorkspaces, svc *auditScopeService, sink *recordingSink) managementv1connect.CampaignServiceClient {
	t.Helper()
	u := storage.User{ID: uuid.New(), DiscordUserID: "777", Name: "Ilse Brandt", Role: "operator"}
	stack := auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: u}}, nil).
		WithWorkspaces(ws).WithAudit(sink, auth.EdgeConfig{}).Stack()
	mux := http.NewServeMux()
	mux.Handle(managementv1connect.NewCampaignServiceHandler(svc, stack.HandlerOptions()...))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return managementv1connect.NewCampaignServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
}

// oneEvent asserts the sink holds exactly one row and returns it.
func oneEvent(t *testing.T, sink *recordingSink) storage.AuditEvent {
	t.Helper()
	got := sink.all()
	if len(got) != 1 {
		t.Fatalf("events = %+v, want exactly one", got)
	}
	return got[0]
}

func gm() *fakeWorkspaces { return &fakeWorkspaces{ws: storage.Workspace{TenantID: uuid.New()}} }

// The row carries the Campaign the handler resolved (#692), explicit or
// ambient; only an explicit scope forbids the insert's Active Campaign
// fallback.
func TestAudit_RecordsResolvedCampaign(t *testing.T) {
	t.Parallel()
	for _, explicit := range []bool{true, false} {
		resolved := uuid.New()
		sink := &recordingSink{}
		client := auditScopeClient(t, gm(), &auditScopeService{resolve: resolved}, sink)
		req := &managementv1.DeletePinRequest{Id: "p-1"}
		if explicit {
			req.CampaignId = resolved.String()
		}
		if _, err := client.DeletePin(context.Background(), signedIn(req)); err != nil {
			t.Fatalf("DeletePin: %v", err)
		}
		e := oneEvent(t, sink)
		if e.CampaignID == nil || *e.CampaignID != resolved || e.NoCampaignFallback != explicit {
			t.Fatalf("explicit %v: campaign %v fallback-off %v, want %s and %v", explicit, e.CampaignID, e.NoCampaignFallback, resolved, explicit)
		}
	}
}

// A Campaign Guest's row names the guest Campaign, whatever was resolved.
func TestAudit_GuestCampaignWins(t *testing.T) {
	t.Parallel()
	guestCampaign := uuid.New()
	sink := &recordingSink{}
	client := auditScopeClient(t, guestOf(uuid.New(), guestCampaign, auth.RightMapsEdit), &auditScopeService{resolve: uuid.New()}, sink)
	if _, err := client.DeletePin(context.Background(), signedIn(&managementv1.DeletePinRequest{Id: "p-1", CampaignId: guestCampaign.String()})); err != nil {
		t.Fatalf("DeletePin: %v", err)
	}
	if e := oneEvent(t, sink); e.CampaignID == nil || *e.CampaignID != guestCampaign || !e.Guest {
		t.Fatalf("campaign %v guest %v, want the guest Campaign %s", e.CampaignID, e.Guest, guestCampaign)
	}
}

// A request that named campaign B and never resolved it (not found, archived,
// malformed) acted on no Campaign: the row records none — never the actor's
// Active Campaign — and the attempted id stays visible in the targets.
func TestAudit_ExplicitUnresolvedSetsNoFallback(t *testing.T) {
	t.Parallel()
	b := uuid.NewString()
	cases := map[string]struct {
		campaignID string
		err        error
		outcome    string
	}{
		"not found":         {b, connect.NewError(connect.CodeNotFound, errors.New("no such campaign")), "not_found"},
		"campaign_archived": {b, connect.NewError(connect.CodeFailedPrecondition, errors.New("campaign is archived")), "failed_precondition"},
		"invalid argument":  {"not-a-uuid", nil, "invalid_argument"},
	}
	for name, tc := range cases {
		sink := &recordingSink{}
		client := auditScopeClient(t, gm(), &auditScopeService{err: tc.err}, sink)
		_, err := client.DeletePin(context.Background(), signedIn(&managementv1.DeletePinRequest{Id: "p-1", CampaignId: tc.campaignID}))
		if err == nil {
			t.Fatalf("%s: DeletePin succeeded", name)
		}
		e := oneEvent(t, sink)
		if e.Outcome != tc.outcome || e.CampaignID != nil || !e.NoCampaignFallback {
			t.Fatalf("%s: outcome %q campaign %v fallback-off %v, want %q, none, true", name, e.Outcome, e.CampaignID, e.NoCampaignFallback, tc.outcome)
		}
		if e.Targets["campaign_id"] != tc.campaignID {
			t.Fatalf("%s: targets = %v, want the attempted campaign_id", name, e.Targets)
		}
	}
}

// An ambient request the handler never resolved keeps today's fallback.
func TestAudit_AmbientUnresolvedKeepsFallback(t *testing.T) {
	t.Parallel()
	sink := &recordingSink{}
	client := auditScopeClient(t, gm(), &auditScopeService{err: connect.NewError(connect.CodeNotFound, errors.New("nope"))}, sink)
	_, _ = client.DeletePin(context.Background(), signedIn(&managementv1.DeletePinRequest{Id: "p-1"}))
	if e := oneEvent(t, sink); e.CampaignID != nil || e.NoCampaignFallback {
		t.Fatalf("campaign %v fallback-off %v, want none and the fallback on", e.CampaignID, e.NoCampaignFallback)
	}
}

// A refusal happens before any scope exists: the row carries no scope.
func TestAudit_DenialPassesNoScope(t *testing.T) {
	t.Parallel()
	sink := &recordingSink{}
	client := auditScopeClient(t, guestOf(uuid.New(), uuid.New(), auth.RightWikiRead), &auditScopeService{}, sink)
	_, err := client.DeletePin(context.Background(), signedIn(&managementv1.DeletePinRequest{Id: "p-1", CampaignId: uuid.NewString()}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("DeletePin = %v, want permission_denied", err)
	}
	if e := oneEvent(t, sink); e.Outcome != "denied_guest" || e.NoCampaignFallback {
		t.Fatalf("outcome %q fallback-off %v, want denied_guest with no scope", e.Outcome, e.NoCampaignFallback)
	}
}

// A read is never recorded, also not when its campaign_id is malformed and
// the interceptor refuses it before the handler (S1 review leftover).
func TestAudit_MalformedScopeOnReadIsNotRecorded(t *testing.T) {
	t.Parallel()
	sink := &recordingSink{}
	client := auditScopeClient(t, gm(), &auditScopeService{}, sink)
	_, err := client.ListMaps(context.Background(), signedIn(&managementv1.ListMapsRequest{CampaignId: "not-a-uuid"}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("ListMaps = %v, want invalid_argument", err)
	}
	_, err = client.GetActiveCampaign(context.Background(), signedIn(&managementv1.GetActiveCampaignRequest{CampaignId: "not-a-uuid"}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("GetActiveCampaign = %v, want invalid_argument", err)
	}
	if got := sink.all(); len(got) != 0 {
		t.Fatalf("a refused read was audited: %+v", got)
	}
}

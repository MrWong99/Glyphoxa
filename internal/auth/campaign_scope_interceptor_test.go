package auth_test

import (
	"context"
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

// scopeSeen is what a recording handler saw of the Campaign Scope.
type scopeSeen struct {
	calls     int
	holder    *auth.CampaignScope
	requested uuid.UUID
	explicit  bool
}

func (s *scopeSeen) record(ctx context.Context) {
	s.calls++
	s.holder = auth.CampaignScopeOf(ctx)
	s.requested, s.explicit = auth.RequestedCampaign(ctx)
}

type scopeCampaignService struct {
	managementv1connect.UnimplementedCampaignServiceHandler
	seen *scopeSeen
}

func (s *scopeCampaignService) CreateNode(ctx context.Context, _ *connect.Request[managementv1.CreateNodeRequest]) (*connect.Response[managementv1.CreateNodeResponse], error) {
	s.seen.record(ctx)
	return connect.NewResponse(&managementv1.CreateNodeResponse{}), nil
}

func (s *scopeCampaignService) SetActiveCampaign(ctx context.Context, _ *connect.Request[managementv1.SetActiveCampaignRequest]) (*connect.Response[managementv1.SetActiveCampaignResponse], error) {
	s.seen.record(ctx)
	return connect.NewResponse(&managementv1.SetActiveCampaignResponse{}), nil
}

type scopeAuthService struct {
	managementv1connect.UnimplementedAuthServiceHandler
	seen *scopeSeen
}

func (s *scopeAuthService) SwitchWorkspace(ctx context.Context, _ *connect.Request[managementv1.SwitchWorkspaceRequest]) (*connect.Response[managementv1.SwitchWorkspaceResponse], error) {
	s.seen.record(ctx)
	return connect.NewResponse(&managementv1.SwitchWorkspaceResponse{}), nil
}

type scopeChatService struct {
	managementv1connect.UnimplementedChatServiceHandler
	seen *scopeSeen
}

func (s *scopeChatService) ListPlanningThreads(ctx context.Context, _ *connect.Request[managementv1.ListPlanningThreadsRequest]) (*connect.Response[managementv1.ListPlanningThreadsResponse], error) {
	s.seen.record(ctx)
	return connect.NewResponse(&managementv1.ListPlanningThreadsResponse{}), nil
}

type scopeSessionService struct {
	managementv1connect.UnimplementedSessionServiceHandler
	seen *scopeSeen
}

func (s *scopeSessionService) ListSessions(ctx context.Context, _ *connect.Request[managementv1.ListSessionsRequest]) (*connect.Response[managementv1.ListSessionsResponse], error) {
	s.seen.record(ctx)
	return connect.NewResponse(&managementv1.ListSessionsResponse{}), nil
}

type scopeClients struct {
	campaign managementv1connect.CampaignServiceClient
	session  managementv1connect.SessionServiceClient
	auth     managementv1connect.AuthServiceClient
	chat     managementv1connect.ChatServiceClient
}

// scopeStack mounts recording Campaign, Session, Auth and Chat services behind the
// full policy stack for a GM of one Tenant.
func scopeStack(t *testing.T) (scopeClients, *scopeSeen) {
	t.Helper()
	seen := &scopeSeen{}
	authn := fakeAuthN{users: map[string]storage.User{validToken: operator()}}
	stack := auth.NewPolicy(authn, nil).
		WithWorkspaces(&fakeWorkspaces{ws: storage.Workspace{TenantID: uuid.New()}}).Stack()
	mux := http.NewServeMux()
	mux.Handle(managementv1connect.NewCampaignServiceHandler(&scopeCampaignService{seen: seen}, stack.HandlerOptions()...))
	mux.Handle(managementv1connect.NewSessionServiceHandler(&scopeSessionService{seen: seen}, stack.HandlerOptions()...))
	mux.Handle(managementv1connect.NewAuthServiceHandler(&scopeAuthService{seen: seen}, stack.HandlerOptions()...))
	mux.Handle(managementv1connect.NewChatServiceHandler(&scopeChatService{seen: seen}, stack.HandlerOptions()...))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return scopeClients{
		campaign: managementv1connect.NewCampaignServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON()),
		session:  managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON()),
		auth:     managementv1connect.NewAuthServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON()),
		chat:     managementv1connect.NewChatServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON()),
	}, seen
}

func TestPolicyInterceptor_CampaignIDReachesHandler(t *testing.T) {
	t.Parallel()
	c, seen := scopeStack(t)
	want := uuid.New()
	if _, err := c.campaign.CreateNode(context.Background(), signedIn(&managementv1.CreateNodeRequest{CampaignId: want.String()})); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	if !seen.explicit || seen.requested != want {
		t.Fatalf("handler saw RequestedCampaign = %v, %v; want %v, true", seen.requested, seen.explicit, want)
	}
}

// SessionService is the second campaign-scoped service: its requests carry a
// Campaign Scope just like CampaignService's.
func TestPolicyInterceptor_SessionServiceCampaignIDReachesHandler(t *testing.T) {
	t.Parallel()
	c, seen := scopeStack(t)
	want := uuid.New()
	if _, err := c.session.ListSessions(context.Background(), signedIn(&managementv1.ListSessionsRequest{CampaignId: want.String()})); err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if !seen.explicit || seen.requested != want {
		t.Fatalf("handler saw RequestedCampaign = %v, %v; want %v, true", seen.requested, seen.explicit, want)
	}
}

func TestPolicyInterceptor_SessionServiceInvalidCampaignID(t *testing.T) {
	t.Parallel()
	c, seen := scopeStack(t)
	_, err := c.session.ListSessions(context.Background(), signedIn(&managementv1.ListSessionsRequest{CampaignId: "not-a-uuid"}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument", connect.CodeOf(err))
	}
	if seen.calls != 0 {
		t.Fatalf("handler ran %d times, want 0", seen.calls)
	}
}

func TestPolicyInterceptor_InvalidCampaignID(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"not-a-uuid", uuid.Nil.String()} {
		c, seen := scopeStack(t)
		_, err := c.campaign.CreateNode(context.Background(), signedIn(&managementv1.CreateNodeRequest{CampaignId: raw}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("campaign_id %q: code = %v, want InvalidArgument", raw, connect.CodeOf(err))
		}
		if seen.calls != 0 {
			t.Fatalf("campaign_id %q: handler ran %d times, want 0", raw, seen.calls)
		}
	}
}

func TestPolicyInterceptor_EmptyCampaignIDIsAmbient(t *testing.T) {
	t.Parallel()
	c, seen := scopeStack(t)
	if _, err := c.campaign.CreateNode(context.Background(), signedIn(&managementv1.CreateNodeRequest{})); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	if seen.explicit {
		t.Fatalf("RequestedCampaign = %v, true; want ambient", seen.requested)
	}
	if seen.holder == nil || seen.holder.Explicit() {
		t.Fatalf("holder = %+v, want an ambient holder", seen.holder)
	}
}

// SetActiveCampaign's campaign_id is the write target, SwitchWorkspace's the
// Workspace to enter, and ChatService validates its own (ADR-0062): none of
// them is a Campaign Scope, so even a malformed id reaches the handler and no
// holder rides the context.
func TestPolicyInterceptor_SetActiveCampaignIsTargetNotScope(t *testing.T) {
	t.Parallel()
	const raw = "not-a-uuid"
	calls := map[string]func(scopeClients) error{
		"SetActiveCampaign": func(c scopeClients) error {
			_, err := c.campaign.SetActiveCampaign(context.Background(), signedIn(&managementv1.SetActiveCampaignRequest{CampaignId: raw}))
			return err
		},
		"SwitchWorkspace": func(c scopeClients) error {
			_, err := c.auth.SwitchWorkspace(context.Background(), signedIn(&managementv1.SwitchWorkspaceRequest{CampaignId: raw}))
			return err
		},
		"ListPlanningThreads": func(c scopeClients) error {
			_, err := c.chat.ListPlanningThreads(context.Background(), signedIn(&managementv1.ListPlanningThreadsRequest{CampaignId: raw}))
			return err
		},
	}
	for name, call := range calls {
		c, seen := scopeStack(t)
		if err := call(c); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if seen.calls != 1 || seen.holder != nil {
			t.Fatalf("%s: calls = %d, holder = %+v; want the handler reached with no holder", name, seen.calls, seen.holder)
		}
	}
}

package rpc_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/appassist"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type stubAppAssistant struct {
	fn func(ctx context.Context, req appassist.Request, ev appassist.Events) (appassist.Result, error)
}

func (s stubAppAssistant) Exchange(ctx context.Context, req appassist.Request, ev appassist.Events) (appassist.Result, error) {
	return s.fn(ctx, req, ev)
}

type ctxInterceptor struct {
	wrap func(context.Context) context.Context
}

func (c ctxInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		return next(c.wrap(ctx), req)
	}
}
func (c ctxInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}
func (c ctxInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		return next(c.wrap(ctx), conn)
	}
}

func newAppAssistantClient(t *testing.T, store *fakeChatStore, engine rpc.AppAssistantEngine, wrap func(context.Context) context.Context) managementv1connect.ChatServiceClient {
	t.Helper()
	server := rpc.NewChatServer(store, nil)
	if engine != nil {
		server.SetAppAssistant(engine)
	}
	mux := http.NewServeMux()
	mux.Handle(server.Handler(connect.WithInterceptors(ctxInterceptor{wrap: wrap})))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return managementv1connect.NewChatServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
}

func TestAppAssistantExchange_GMWithAndWithoutCampaignStreamsAllEvents(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	store := newFakeChatStore(tenantID)
	camp := store.addCampaign()

	var gotReq appassist.Request
	engine := stubAppAssistant{fn: func(_ context.Context, req appassist.Request, ev appassist.Events) (appassist.Result, error) {
		gotReq = req
		ev.Tool("get_setup_status", false)
		if err := ev.UIDirective(appassist.UIDirective{
			Kind: appassist.DirectiveHighlight, Screen: appassist.ScreenConfiguration, TargetID: "setup.discord", Title: "Discord", Description: "Link server",
		}); err != nil {
			return appassist.Result{}, err
		}
		if err := ev.ActionCard(appassist.ActionCard{
			ID: "card-1", Kind: appassist.ActionStartSession, Title: "Start", Description: "Join #table", ConfirmLabel: "Start session",
			Params: map[string]string{"campaign_id": camp.ID.String()},
		}); err != nil {
			return appassist.Result{}, err
		}
		if err := ev.Text("Ready to start!"); err != nil {
			return appassist.Result{}, err
		}
		return appassist.Result{FullText: "Ready to start!"}, nil
	}}

	client := newAppAssistantClient(t, store, engine, func(ctx context.Context) context.Context {
		return auth.WithTenant(ctx, tenantID)
	})

	// 1. GM WITHOUT campaign_id succeeds.
	stream, err := client.AppAssistantExchange(context.Background(), connect.NewRequest(&managementv1.AppAssistantExchangeRequest{
		Message:     "Check my setup",
		PageContext: &managementv1.AppAssistantPageContext{Screen: "configuration", DisplayLanguage: "en"},
	}))
	if err != nil {
		t.Fatalf("AppAssistantExchange (no campaign): %v", err)
	}
	var gotText, gotDone string
	var gotTool, gotDir, gotCard bool
	for stream.Receive() {
		msg := stream.Msg()
		switch e := msg.GetEvent().(type) {
		case *managementv1.AppAssistantExchangeResponse_TextDelta:
			gotText += e.TextDelta
		case *managementv1.AppAssistantExchangeResponse_ToolCall:
			gotTool = e.ToolCall.GetToolName() == "get_setup_status" && !e.ToolCall.GetIsError()
		case *managementv1.AppAssistantExchangeResponse_UiDirective:
			gotDir = e.UiDirective.GetTargetId() == "setup.discord"
		case *managementv1.AppAssistantExchangeResponse_ActionCard:
			gotCard = e.ActionCard.GetKind() == appassist.ActionStartSession
		case *managementv1.AppAssistantExchangeResponse_Done:
			gotDone = e.Done.GetFullText()
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("stream err: %v", err)
	}
	if gotReq.Caller.Campaign != nil || gotReq.Caller.IsGuest {
		t.Errorf("expected GM without campaign, got %+v", gotReq.Caller)
	}
	if gotText != "Ready to start!" || gotDone != "Ready to start!" || !gotTool || !gotDir || !gotCard {
		t.Errorf("stream events incomplete: text=%q done=%q tool=%t dir=%t card=%t", gotText, gotDone, gotTool, gotDir, gotCard)
	}

	// 2. GM WITH owned campaign_id resolves Campaign.
	stream2, err := client.AppAssistantExchange(context.Background(), connect.NewRequest(&managementv1.AppAssistantExchangeRequest{
		CampaignId: camp.ID.String(),
		Message:    "Who is in my cast?",
	}))
	if err != nil {
		t.Fatalf("AppAssistantExchange (with campaign): %v", err)
	}
	for stream2.Receive() {
	}
	if err := stream2.Err(); err != nil {
		t.Fatalf("stream2 err: %v", err)
	}
	if gotReq.Caller.Campaign == nil || gotReq.Caller.Campaign.ID != camp.ID {
		t.Errorf("expected campaign %s, got %+v", camp.ID, gotReq.Caller.Campaign)
	}

	// 3. GM WITH foreign campaign_id gets CodeNotFound.
	stream3, err := client.AppAssistantExchange(context.Background(), connect.NewRequest(&managementv1.AppAssistantExchangeRequest{
		CampaignId: uuid.NewString(),
		Message:    "Spy on another tenant",
	}))
	if err == nil {
		for stream3.Receive() {
		}
		err = stream3.Err()
	}
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("foreign campaign_id err = %v, want CodeNotFound", err)
	}

	// 4. GM WITH archived campaign_id gets CodeFailedPrecondition + campaign_archived.
	archivedAt := time.Now()
	archived := store.addCampaign()
	archived.ArchivedAt = &archivedAt
	store.campaigns[archived.ID] = archived
	stream4, err := client.AppAssistantExchange(context.Background(), connect.NewRequest(&managementv1.AppAssistantExchangeRequest{
		CampaignId: archived.ID.String(),
		Message:    "Create an NPC in an archived campaign",
	}))
	if err == nil {
		for stream4.Receive() {
		}
		err = stream4.Err()
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("archived campaign_id err = %v, want CodeFailedPrecondition", err)
	}
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Meta().Get("Glyphoxa-Error-Reason") != "campaign_archived" {
		t.Errorf("archived campaign_id reason = %q, want campaign_archived", ce.Meta().Get("Glyphoxa-Error-Reason"))
	}
}

func TestAppAssistantExchange_GuestPinnedToOwnCampaignAndAsGuestMetering(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	store := newFakeChatStore(tenantID)
	guestCamp := store.addCampaign()
	otherCamp := store.addCampaign()

	var seenCaller appassist.Caller
	engine := stubAppAssistant{fn: func(_ context.Context, req appassist.Request, ev appassist.Events) (appassist.Result, error) {
		seenCaller = req.Caller
		_ = ev.Text("Hi guest")
		return appassist.Result{FullText: "Hi guest"}, nil
	}}

	client := newAppAssistantClient(t, store, engine, func(ctx context.Context) context.Context {
		ctx = auth.WithTenant(ctx, tenantID)
		ctx = auth.WithGuest(ctx, auth.GuestScope{
			CampaignID: guestCamp.ID,
			Rights:     auth.NewRightSet(auth.RightWikiRead),
		})
		return ctx
	})

	// Guest addressing their own campaign works and sets billing.AsGuest.
	stream, err := client.AppAssistantExchange(context.Background(), connect.NewRequest(&managementv1.AppAssistantExchangeRequest{
		CampaignId: guestCamp.ID.String(),
		Message:    "Where is the wiki?",
	}))
	if err != nil {
		t.Fatalf("guest AppAssistantExchange: %v", err)
	}
	for stream.Receive() {
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("guest stream err: %v", err)
	}
	if !seenCaller.IsGuest || seenCaller.GuestCampaignID != guestCamp.ID || !seenCaller.GuestRights.Has(auth.RightWikiRead) {
		t.Errorf("unexpected guest caller: %+v", seenCaller)
	}

	// Guest attempting to pass another campaign of the host tenant gets CodeNotFound.
	stream2, err := client.AppAssistantExchange(context.Background(), connect.NewRequest(&managementv1.AppAssistantExchangeRequest{
		CampaignId: otherCamp.ID.String(),
		Message:    "Leak other campaign",
	}))
	if err == nil {
		for stream2.Receive() {
		}
		err = stream2.Err()
	}
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("guest cross-campaign err = %v, want CodeNotFound", err)
	}
}

func TestAppAssistantExchange_ErrorMapping(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	store := newFakeChatStore(tenantID)

	cases := []struct {
		name       string
		err        error
		wantCode   connect.Code
		wantReason string
	}{
		{"allowance exhausted", appassist.ErrAllowanceExhausted, connect.CodeResourceExhausted, "allowance_exhausted"},
		{"paid calls busy", billing.ErrPaidCallsBusy, connect.CodeResourceExhausted, "paid_calls_busy"},
		{"no platform key", llmbuild.ErrNoPlatformKeyEntitlement, connect.CodeFailedPrecondition, ""},
		{"unpriced model", appassist.ErrUnpricedOnPlatformKey, connect.CodeFailedPrecondition, ""},
		{"generic provider error", errors.New("boom"), connect.CodeUnavailable, "unclassified"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := stubAppAssistant{fn: func(context.Context, appassist.Request, appassist.Events) (appassist.Result, error) {
				return appassist.Result{}, tc.err
			}}
			client := newAppAssistantClient(t, store, engine, func(ctx context.Context) context.Context {
				return auth.WithTenant(ctx, tenantID)
			})
			stream, err := client.AppAssistantExchange(context.Background(), connect.NewRequest(&managementv1.AppAssistantExchangeRequest{
				Message: "Help",
			}))
			if err == nil {
				for stream.Receive() {
				}
				err = stream.Err()
			}
			if connect.CodeOf(err) != tc.wantCode {
				t.Fatalf("code = %v, want %v (err=%v)", connect.CodeOf(err), tc.wantCode, err)
			}
			if tc.wantReason != "" {
				var ce *connect.Error
				if !errors.As(err, &ce) || ce.Meta().Get("Glyphoxa-Error-Reason") != tc.wantReason {
					t.Errorf("Glyphoxa-Error-Reason = %q, want %q", ce.Meta().Get("Glyphoxa-Error-Reason"), tc.wantReason)
				}
			}
		})
	}
}

// TestAppAssistantExchange_CSRFEnforcedBehindPolicyStack verifies that
// AppAssistantExchange (state-changing / paid) requires a valid double-submit
// CSRF token behind the real auth.Policy.Stack().
func TestAppAssistantExchange_CSRFEnforcedBehindPolicyStack(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	store := newFakeChatStore(tenantID)
	op := storage.User{ID: uuid.New(), DiscordUserID: "111222333444555666"}

	server := rpc.NewChatServer(store, nil)
	server.SetAppAssistant(stubAppAssistant{fn: func(_ context.Context, _ appassist.Request, ev appassist.Events) (appassist.Result, error) {
		_ = ev.Text("ok")
		return appassist.Result{FullText: "ok"}, nil
	}})

	stack := auth.NewPolicy(
		staticAuthN{token: "tok-1", user: op},
		staticTenant{id: tenantID},
	).Stack()

	mux := http.NewServeMux()
	mux.Handle(server.Handler(stack.HandlerOptions()...))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client := managementv1connect.NewChatServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())

	// Without CSRF header -> CodePermissionDenied.
	reqNoCSRF := connect.NewRequest(&managementv1.AppAssistantExchangeRequest{Message: "hello"})
	reqNoCSRF.Header().Set("Cookie", auth.SessionCookieName+"=tok-1; "+auth.CSRFCookieName+"=csrf-1")
	stream, err := client.AppAssistantExchange(context.Background(), reqNoCSRF)
	if err == nil {
		for stream.Receive() {
		}
		err = stream.Err()
	}
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("missing CSRF err = %v, want CodePermissionDenied", err)
	}

	// With matching CSRF header -> succeeds.
	reqOK := connect.NewRequest(&managementv1.AppAssistantExchangeRequest{Message: "hello"})
	reqOK.Header().Set("Cookie", auth.SessionCookieName+"=tok-1; "+auth.CSRFCookieName+"=csrf-1")
	reqOK.Header().Set("X-CSRF-Token", "csrf-1")
	streamOK, err := client.AppAssistantExchange(context.Background(), reqOK)
	if err != nil {
		t.Fatalf("valid CSRF AppAssistantExchange: %v", err)
	}
	for streamOK.Receive() {
	}
	if err := streamOK.Err(); err != nil {
		t.Fatalf("valid CSRF stream err: %v", err)
	}
}

type staticAuthN struct {
	token string
	user  storage.User
}

func (a staticAuthN) AuthenticateSession(_ context.Context, tok string) (storage.User, error) {
	if tok == a.token {
		return a.user, nil
	}
	return storage.User{}, storage.ErrNotFound
}

type staticTenant struct{ id uuid.UUID }

func (s staticTenant) TenantForUser(context.Context, uuid.UUID) (uuid.UUID, error) {
	return s.id, nil
}

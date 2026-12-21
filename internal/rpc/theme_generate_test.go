package rpc_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/imagegen"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/planchat"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/theme"
	"github.com/MrWong99/Glyphoxa/internal/themegen"
)

type stubThemeGenerator struct {
	draft   themegen.Draft
	err     error
	calls   int
	lastIn  themegen.Input
	lastTID uuid.UUID
}

func (s *stubThemeGenerator) Generate(_ context.Context, tenantID uuid.UUID, in themegen.Input) (themegen.Draft, error) {
	s.calls++
	s.lastTID = tenantID
	s.lastIn = in
	if s.err != nil {
		return themegen.Draft{}, s.err
	}
	return s.draft, nil
}

type stubThemeCampaignStore struct {
	rpc.CampaignStores
	campaigns map[uuid.UUID]storage.Campaign
}

func (s *stubThemeCampaignStore) ListCampaignsInTenant(context.Context, uuid.UUID) ([]storage.Campaign, error) {
	return nil, nil
}
func (s *stubThemeCampaignStore) ListAllCampaignsInTenant(context.Context, uuid.UUID) ([]storage.Campaign, error) {
	return nil, nil
}
func (s *stubThemeCampaignStore) CreateCampaign(context.Context, storage.NewCampaign) (uuid.UUID, error) {
	return uuid.Nil, nil
}
func (s *stubThemeCampaignStore) UpdateCampaign(context.Context, storage.CampaignUpdate) (storage.Campaign, error) {
	return storage.Campaign{}, nil
}
func (s *stubThemeCampaignStore) SetActiveCampaign(context.Context, string, uuid.UUID) error {
	return nil
}
func (s *stubThemeCampaignStore) GetCampaignInTenant(_ context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	c, ok := s.campaigns[id]
	if !ok || c.TenantID != tenantID {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return c, nil
}

func newThemeGenTestClient(
	t *testing.T,
	gen rpc.ThemeGenerator,
	campStore *stubThemeCampaignStore,
	ctxInject func(context.Context) context.Context,
) managementv1connect.CampaignServiceClient {
	t.Helper()
	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{
		Campaigns: campStore,
	})
	if gen != nil {
		srv.SetThemeGenerator(gen)
	}
	path, h := srv.Handler()
	mux := http.NewServeMux()
	mux.Handle(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ctxInject != nil {
			r = r.WithContext(ctxInject(r.Context()))
		}
		h.ServeHTTP(w, r)
	}))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return managementv1connect.NewCampaignServiceClient(ts.Client(), ts.URL)
}

func TestGenerateTheme_GMHappyPathAndCampaignContext(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	otherTenantID := uuid.New()
	ownCampaignID := uuid.New()
	foreignCampaignID := uuid.New()

	campStore := &stubThemeCampaignStore{campaigns: map[uuid.UUID]storage.Campaign{
		ownCampaignID:     {ID: ownCampaignID, TenantID: tenantID, Name: "Curse of Strahd", System: "D&D 5e"},
		foreignCampaignID: {ID: foreignCampaignID, TenantID: otherTenantID, Name: "Secret Foreign", System: "PF2e"},
	}}
	gen := &stubThemeGenerator{
		draft: themegen.Draft{
			ManifestJSON: json.RawMessage(`{"schema_version":1,"name":"Barovia Mist","mode":"dark","seeds":{"background":"#0e0d12","foreground":"#f1eff5","primary":"#7f1d1d","primaryForeground":"#ffffff","accent":"#d97706"}}`),
			Assets: []themegen.DraftAsset{{
				Surface:     theme.SurfaceApp,
				Filename:    "app.svg",
				ContentType: theme.ContentTypeSVG,
				Data:        []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"/>`),
				SHA256:      "deadbeef",
			}},
			Warnings:        []string{"auto-repaired contrast"},
			DegradationHint: "",
			Model:           "claude-sonnet",
		},
	}

	client := newThemeGenTestClient(t, gen, campStore, func(ctx context.Context) context.Context {
		ctx = auth.WithUser(ctx, storage.User{ID: uuid.New(), Name: "GM"})
		return auth.WithTenant(ctx, tenantID)
	})

	resp, err := client.GenerateTheme(context.Background(), connect.NewRequest(&managementv1.GenerateThemeRequest{
		Prompt:        "Barovian mist and gothic castle",
		Mode:          "dark",
		WallpaperMode: "svg",
		Surfaces:      []string{"app"},
		CampaignId:    ownCampaignID.String(),
	}))
	if err != nil {
		t.Fatalf("GenerateTheme: %v", err)
	}
	if gen.calls != 1 || gen.lastTID != tenantID {
		t.Fatalf("calls=%d tid=%s, want 1/%s", gen.calls, gen.lastTID, tenantID)
	}
	if gen.lastIn.CampaignName != "Curse of Strahd" || gen.lastIn.CampaignSystem != "D&D 5e" {
		t.Errorf("campaign context not forwarded: %+v", gen.lastIn)
	}
	d := resp.Msg.GetDraft()
	if d == nil || !strings.Contains(d.GetManifestJson(), "Barovia Mist") || len(d.GetAssets()) != 1 || d.GetModel() != "claude-sonnet" {
		t.Fatalf("unexpected response draft: %+v", d)
	}

	// Cross-tenant campaign_id must return NotFound without invoking generator.
	_, err = client.GenerateTheme(context.Background(), connect.NewRequest(&managementv1.GenerateThemeRequest{
		Prompt:     "Steal foreign campaign name",
		CampaignId: foreignCampaignID.String(),
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("cross-tenant campaign_id code = %v, want NotFound", connect.CodeOf(err))
	}
	if gen.calls != 1 {
		t.Errorf("generator invoked on cross-tenant campaign_id")
	}
}

func TestGenerateTheme_AuditScopeRecordsResolvedCampaign(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	otherTenantID := uuid.New()
	ownCampaignID := uuid.New()
	foreignCampaignID := uuid.New()
	gmUser := storage.User{ID: uuid.New(), DiscordUserID: "500000000000000001", Name: "GM"}

	campStore := &stubThemeCampaignStore{campaigns: map[uuid.UUID]storage.Campaign{
		ownCampaignID:     {ID: ownCampaignID, TenantID: tenantID, Name: "Saltmarsh", System: "D&D 5e"},
		foreignCampaignID: {ID: foreignCampaignID, TenantID: otherTenantID, Name: "Other", System: "PF2e"},
	}}
	gen := &stubThemeGenerator{
		draft: themegen.Draft{
			ManifestJSON: json.RawMessage(`{"schema_version":1,"name":"Harbour","mode":"dark","seeds":{"background":"#0e0d12","foreground":"#f1eff5","primary":"#2b6cb0","primaryForeground":"#ffffff","accent":"#d97706"}}`),
			Model:        "claude-sonnet",
		},
	}

	sink := &auditTestSink{}
	policy := auth.NewPolicy(
		auditTestAuthN{users: map[string]storage.User{"tok-gm": gmUser}},
		nil,
	).WithWorkspaces(auditTestWorkspaces{ws: map[string]storage.Workspace{
		"tok-gm": {TenantID: tenantID},
	}}).WithAudit(sink, auth.EdgeConfig{})

	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Campaigns: campStore})
	srv.SetThemeGenerator(gen)
	path, h := policy.Stack().Handler(srv.Handler)
	mux := http.NewServeMux()
	mux.Handle(path, h)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	client := managementv1connect.NewCampaignServiceClient(ts.Client(), ts.URL)
	withSession := func(req *connect.Request[managementv1.GenerateThemeRequest]) *connect.Request[managementv1.GenerateThemeRequest] {
		req.Header().Set("Cookie", auth.SessionCookieName+"=tok-gm; "+auth.CSRFCookieName+"=csrf123")
		req.Header().Set("X-CSRF-Token", "csrf123")
		return req
	}

	// Valid own-tenant campaign_id must populate audit_event.campaign_id and never log prompt/manifest.
	_, err := client.GenerateTheme(context.Background(), withSession(connect.NewRequest(&managementv1.GenerateThemeRequest{
		Prompt:     "secret-prompt-marker-xyz",
		CampaignId: ownCampaignID.String(),
	})))
	if err != nil {
		t.Fatalf("GenerateTheme scoped: %v", err)
	}
	if len(sink.events) != 1 {
		t.Fatalf("audit events = %d, want 1", len(sink.events))
	}
	ev := sink.events[0]
	if ev.CampaignID == nil || *ev.CampaignID != ownCampaignID {
		t.Errorf("audit event CampaignID = %v, want %s", ev.CampaignID, ownCampaignID)
	}
	for k, v := range ev.Targets {
		if strings.Contains(v, "secret-prompt-marker-xyz") || strings.Contains(v, "schema_version") {
			t.Errorf("audit target %q leaked prompt or manifest: %q", k, v)
		}
	}

	// Cross-tenant campaign_id must return NotFound and keep audit_event.campaign_id NULL.
	_, err = client.GenerateTheme(context.Background(), withSession(connect.NewRequest(&managementv1.GenerateThemeRequest{
		Prompt:     "probe",
		CampaignId: foreignCampaignID.String(),
	})))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("cross-tenant code = %v, want NotFound", connect.CodeOf(err))
	}
	if len(sink.events) != 2 {
		t.Fatalf("audit events = %d, want 2", len(sink.events))
	}
	if sink.events[1].CampaignID != nil {
		t.Errorf("cross-tenant probe should leave audit CampaignID NULL, got %v", *sink.events[1].CampaignID)
	}
}

func TestGenerateTheme_RejectsCampaignGuest(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	campaignID := uuid.New()
	gen := &stubThemeGenerator{}
	client := newThemeGenTestClient(t, gen, nil, func(ctx context.Context) context.Context {
		ctx = auth.WithUser(ctx, storage.User{ID: uuid.New(), Name: "Guest"})
		ctx = auth.WithTenant(ctx, tenantID)
		return auth.WithGuest(ctx, auth.GuestScope{CampaignID: campaignID, Rights: auth.NewRightSet(auth.RightPlanningUse)})
	})

	_, err := client.GenerateTheme(context.Background(), connect.NewRequest(&managementv1.GenerateThemeRequest{
		Prompt: "Guest should not generate themes",
	}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("guest code = %v, want PermissionDenied", connect.CodeOf(err))
	}
	if gen.calls != 0 {
		t.Errorf("generator called for guest")
	}
}

func TestGenerateTheme_ErrorMappingsAndRateLimitClass(t *testing.T) {
	t.Parallel()

	// Verify Rate Limit Class is ClassPaid (ADR-0076 §6).
	lim := auth.LimitFor(managementv1connect.CampaignServiceGenerateThemeProcedure, connect.IdempotencyUnknown)
	if lim.Class != limits.ClassPaid {
		t.Fatalf("GenerateTheme rate limit class = %s, want paid", lim.Class)
	}

	tenantID := uuid.New()
	injectGM := func(ctx context.Context) context.Context {
		ctx = auth.WithUser(ctx, storage.User{ID: uuid.New(), Name: "GM"})
		return auth.WithTenant(ctx, tenantID)
	}

	t.Run("unwired returns Unavailable", func(t *testing.T) {
		t.Parallel()
		client := newThemeGenTestClient(t, nil, nil, injectGM)
		_, err := client.GenerateTheme(context.Background(), connect.NewRequest(&managementv1.GenerateThemeRequest{Prompt: "Dark"}))
		if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("code = %v, want Unavailable", connect.CodeOf(err))
		}
	})

	t.Run("empty prompt returns InvalidArgument", func(t *testing.T) {
		t.Parallel()
		gen := &stubThemeGenerator{}
		client := newThemeGenTestClient(t, gen, nil, injectGM)
		_, err := client.GenerateTheme(context.Background(), connect.NewRequest(&managementv1.GenerateThemeRequest{Prompt: "   "}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("code = %v, want InvalidArgument", connect.CodeOf(err))
		}
	})

	errCases := []struct {
		name string
		err  error
		want connect.Code
	}{
		{"allowance exhausted", billing.ErrAllowanceExhausted, connect.CodeResourceExhausted},
		{"no platform entitlement", llmbuild.ErrNoPlatformKeyEntitlement, connect.CodeFailedPrecondition},
		{"unpriced on platform key", themegen.ErrUnpricedOnPlatformKey, connect.CodeFailedPrecondition},
		{"invalid input", themegen.ErrInvalidInput, connect.CodeInvalidArgument},
		{"image too large", imagegen.ErrImageTooLarge, connect.CodeInvalidArgument},
		{"validation failure", themegen.ErrGenerationFailed, connect.CodeUnavailable},
		{"unknown fault", errors.New("boom"), connect.CodeUnavailable},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := newThemeGenTestClient(t, &stubThemeGenerator{err: tc.err}, nil, injectGM)
			_, err := client.GenerateTheme(context.Background(), connect.NewRequest(&managementv1.GenerateThemeRequest{Prompt: "Obsidian"}))
			if connect.CodeOf(err) != tc.want {
				t.Fatalf("%s: code = %v, want %v (err=%v)", tc.name, connect.CodeOf(err), tc.want, err)
			}
		})
	}
}

// TestChatServer_PlanningExchangeStreamsTransientThemeDraft verifies that when
// the Butler invokes propose_theme during a GM PlanningExchange, ChatServer
// emits a transient PlanningExchangeResponse_ThemeDraft frame on the stream,
// and that Campaign Guests receive planchat.WithoutThemeDrafts(ctx).
func TestChatServer_PlanningExchangeStreamsTransientThemeDraft(t *testing.T) {
	t.Parallel()

	tenantID := uuid.New()
	campaignID := uuid.New()
	threadID := uuid.New()
	st := &stubThemeChatStore{
		campaigns: map[uuid.UUID]storage.Campaign{
			campaignID: {ID: campaignID, TenantID: tenantID, Name: "Saltmarsh"},
		},
		threads: map[uuid.UUID]storage.PlanningThread{
			threadID: {ID: threadID, CampaignID: campaignID, Title: "Theme Prep"},
		},
	}

	var sawWithheldForGuest bool
	eng := &stubChatEngine{
		fn: func(ctx context.Context, _ uuid.UUID, _ storage.Campaign, _ uuid.UUID, _ string, ev planchat.Events) (planchat.Result, error) {
			if planchat.ThemeDraftsWithheld(ctx) {
				sawWithheldForGuest = true
				_ = ev.Text("No themes for guests.")
				return planchat.Result{
					AssistantMessage: storage.PlanningMessage{ID: uuid.New(), Role: "assistant", Content: "No themes for guests."},
					Thread:           st.threads[threadID],
				}, nil
			}
			if sink, ok := ev.(planchat.ThemeDraftSink); ok {
				sink.ThemeDraft(themegen.Draft{
					ManifestJSON:    json.RawMessage(`{"schema_version":1,"name":"Saltmarsh Fog","mode":"dark"}`),
					DegradationHint: "SVG mode available",
					Model:           "claude-sonnet",
				})
			}
			ev.Tool("propose_theme", false)
			_ = ev.Text("Here is a draft you can preview.")
			return planchat.Result{
				AssistantMessage: storage.PlanningMessage{ID: uuid.New(), Role: "assistant", Content: "Here is a draft you can preview."},
				Thread:           st.threads[threadID],
			}, nil
		},
	}

	var injectCtx func(context.Context) context.Context
	srv := rpc.NewChatServer(st, nil)
	srv.SetEngine(eng)
	path, h := srv.Handler()
	mux := http.NewServeMux()
	mux.Handle(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(injectCtx(r.Context()))
		h.ServeHTTP(w, r)
	}))
	ts := httptest.NewServer(mux)
	defer ts.Close()
	client := managementv1connect.NewChatServiceClient(ts.Client(), ts.URL)

	// GM receives the transient ThemeDraft frame on the stream.
	injectCtx = func(ctx context.Context) context.Context {
		ctx = auth.WithUser(ctx, storage.User{ID: uuid.New(), Name: "GM"})
		return auth.WithTenant(ctx, tenantID)
	}
	stream, err := client.PlanningExchange(context.Background(), connect.NewRequest(&managementv1.PlanningExchangeRequest{
		CampaignId: campaignID.String(),
		ThreadId:   threadID.String(),
		Message:    "Design a misty harbour theme",
	}))
	if err != nil {
		t.Fatalf("PlanningExchange GM: %v", err)
	}
	var gotDraft *managementv1.ThemeDraft
	var gotDone *managementv1.PlanningExchangeDone
	for stream.Receive() {
		msg := stream.Msg()
		if d := msg.GetThemeDraft(); d != nil {
			gotDraft = d
		}
		if dn := msg.GetDone(); dn != nil {
			gotDone = dn
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("stream err: %v", err)
	}
	if gotDraft == nil || !strings.Contains(gotDraft.GetManifestJson(), "Saltmarsh Fog") {
		t.Fatalf("expected transient ThemeDraft frame, got %+v", gotDraft)
	}
	if gotDone == nil || gotDone.GetAssistantMessage().GetContent() != "Here is a draft you can preview." {
		t.Fatalf("unexpected done frame: %+v", gotDone)
	}

	// Campaign Guest gets planchat.WithoutThemeDrafts(ctx).
	guestID := uuid.New()
	st.threads[threadID] = storage.PlanningThread{ID: threadID, CampaignID: campaignID, Title: "Guest Thread", CreatedBy: uuid.NullUUID{UUID: guestID, Valid: true}}
	injectCtx = func(ctx context.Context) context.Context {
		ctx = auth.WithUser(ctx, storage.User{ID: guestID, Name: "Guest"})
		ctx = auth.WithTenant(ctx, tenantID)
		return auth.WithGuest(ctx, auth.GuestScope{CampaignID: campaignID, Rights: auth.NewRightSet(auth.RightPlanningUse)})
	}
	gStream, err := client.PlanningExchange(context.Background(), connect.NewRequest(&managementv1.PlanningExchangeRequest{
		CampaignId: campaignID.String(),
		ThreadId:   threadID.String(),
		Message:    "Design a theme",
	}))
	if err != nil {
		t.Fatalf("PlanningExchange Guest: %v", err)
	}
	for gStream.Receive() {
		if gStream.Msg().GetThemeDraft() != nil {
			t.Fatal("guest stream must never receive a ThemeDraft frame")
		}
	}
	if err := gStream.Err(); err != nil {
		t.Fatalf("guest stream err: %v", err)
	}
	if !sawWithheldForGuest {
		t.Fatal("expected planchat.WithoutThemeDrafts(ctx) to be set for Campaign Guest")
	}
}

// stubChatEngine implements rpc.ChatEngine for TestChatServer_PlanningExchangeStreamsTransientThemeDraft.
type stubChatEngine struct {
	fn func(ctx context.Context, tenantID uuid.UUID, campaign storage.Campaign, threadID uuid.UUID, text string, ev planchat.Events) (planchat.Result, error)
}

func (s *stubChatEngine) Exchange(ctx context.Context, tenantID uuid.UUID, campaign storage.Campaign, threadID uuid.UUID, text string, ev planchat.Events) (planchat.Result, error) {
	return s.fn(ctx, tenantID, campaign, threadID, text, ev)
}

type stubThemeChatStore struct {
	campaigns map[uuid.UUID]storage.Campaign
	threads   map[uuid.UUID]storage.PlanningThread
}

func (f *stubThemeChatStore) GetCampaignInTenant(_ context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	c, ok := f.campaigns[id]
	if !ok || c.TenantID != tenantID {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return c, nil
}
func (f *stubThemeChatStore) ListPlanningThreads(context.Context, uuid.UUID) ([]storage.PlanningThread, error) {
	return nil, nil
}
func (f *stubThemeChatStore) GetPlanningThread(_ context.Context, _, id uuid.UUID) (storage.PlanningThread, error) {
	t, ok := f.threads[id]
	if !ok {
		return storage.PlanningThread{}, storage.ErrNotFound
	}
	return t, nil
}
func (f *stubThemeChatStore) ListPlanningMessagesPage(context.Context, uuid.UUID, uuid.UUID, storage.PlanningMessagePage) ([]storage.PlanningMessage, error) {
	return nil, nil
}
func (f *stubThemeChatStore) CreatePlanningThread(context.Context, uuid.UUID, string) (storage.PlanningThread, error) {
	return storage.PlanningThread{}, nil
}
func (f *stubThemeChatStore) RenamePlanningThread(context.Context, uuid.UUID, uuid.UUID, string) (storage.PlanningThread, error) {
	return storage.PlanningThread{}, nil
}
func (f *stubThemeChatStore) DeletePlanningThread(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}
func (f *stubThemeChatStore) CreatePlanningThreadBy(context.Context, uuid.UUID, string, uuid.UUID) (storage.PlanningThread, error) {
	return storage.PlanningThread{}, nil
}
func (f *stubThemeChatStore) GetPlanningThreadBy(_ context.Context, _, id, createdBy uuid.UUID) (storage.PlanningThread, error) {
	t, ok := f.threads[id]
	if !ok || !t.CreatedBy.Valid || t.CreatedBy.UUID != createdBy {
		return storage.PlanningThread{}, storage.ErrNotFound
	}
	return t, nil
}
func (f *stubThemeChatStore) ListPlanningThreadsBy(context.Context, uuid.UUID, uuid.UUID) ([]storage.PlanningThread, error) {
	return nil, nil
}
func (f *stubThemeChatStore) RenamePlanningThreadBy(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string) (storage.PlanningThread, error) {
	return storage.PlanningThread{}, nil
}
func (f *stubThemeChatStore) DeletePlanningThreadBy(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error {
	return nil
}
func (f *stubThemeChatStore) GetCampaignGuest(context.Context, uuid.UUID, uuid.UUID) (storage.CampaignGuest, error) {
	return storage.CampaignGuest{}, storage.ErrNotFound
}

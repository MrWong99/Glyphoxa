package rpc_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type auditTestSink struct {
	events []storage.AuditEvent
}

func (s *auditTestSink) Record(_ context.Context, e storage.AuditEvent) {
	s.events = append(s.events, e)
}

type auditTestAuthN struct {
	users map[string]storage.User
}

func (a auditTestAuthN) AuthenticateSession(_ context.Context, token string) (storage.User, error) {
	if u, ok := a.users[token]; ok {
		return u, nil
	}
	return storage.User{}, storage.ErrNotFound
}

type auditTestWorkspaces struct {
	ws map[string]storage.Workspace
}

func (w auditTestWorkspaces) ResolveWorkspace(_ context.Context, _ storage.User, token string) (storage.Workspace, error) {
	if ws, ok := w.ws[token]; ok {
		return ws, nil
	}
	return storage.Workspace{}, storage.ErrNotFound
}

func TestAuditTrail_GatesAndNeverAudited(t *testing.T) {
	t.Parallel()

	tenantA := uuid.New()
	campaignA := uuid.New()
	guestUser := storage.User{ID: uuid.New(), DiscordUserID: "400000000000000001", Name: "Guest Gil"}

	adminStore := &fakeAdminStore{}
	adminSrv := newAdminServer(adminStore, auth.AdmissionAllowlist)

	providerStore := newFakeProviderStore()
	providerSrv := rpc.NewProviderServer(providerStore, testCipher(t), slog.New(slog.DiscardHandler))

	sink := &auditTestSink{}
	allRights := auth.GuestRightStrings([]auth.GuestRight{
		auth.RightWikiRead, auth.RightWikiEdit,
		auth.RightMapsRead, auth.RightMapsEdit,
		auth.RightTranscriptsRead, auth.RightHighlightsRead,
		auth.RightPlanningUse,
	})
	policy := auth.NewPolicy(
		auditTestAuthN{users: map[string]storage.User{
			"tok-admin":       adminUser,
			"tok-admin-guest": adminUser,
			"tok-gm":          plainUser,
			"tok-guest":       guestUser,
		}},
		nil,
	).WithWorkspaces(auditTestWorkspaces{ws: map[string]storage.Workspace{
		"tok-admin":       {TenantID: tenantA},
		"tok-admin-guest": {TenantID: tenantA, Guest: true, CampaignID: campaignA, Rights: allRights},
		"tok-gm":          {TenantID: tenantA},
		"tok-guest":       {TenantID: tenantA, Guest: true, CampaignID: campaignA, Rights: allRights},
	}}).WithAudit(sink, auth.EdgeConfig{})

	stack := policy.Stack()
	mux := http.NewServeMux()
	mux.Handle(adminSrv.Handler(stack.HandlerOptions()...))
	mux.Handle(providerSrv.Handler(stack.HandlerOptions()...))

	post := func(proc, token string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, proc, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	// Admin RPC: unauthenticated, plain GM, and guest are all refused before touching the store.
	if code, _ := post(managementv1connect.AdminServiceListAuditEventsProcedure, ""); code != http.StatusUnauthorized {
		t.Errorf("admin audit unauthenticated = %d, want 401", code)
	}
	if code, _ := post(managementv1connect.AdminServiceListAuditEventsProcedure, "tok-gm"); code != http.StatusForbidden {
		t.Errorf("admin audit as GM = %d, want 403", code)
	}
	if code, _ := post(managementv1connect.AdminServiceListAuditEventsProcedure, "tok-guest"); code != http.StatusForbidden {
		t.Errorf("admin audit as guest = %d, want 403", code)
	}
	if len(adminStore.calls) != 0 {
		t.Errorf("refused admin audit calls reached store: %v", adminStore.calls)
	}

	// Admin RPC succeeds for Platform Admin (both in own workspace and while acting as a guest).
	for _, tok := range []string{"tok-admin", "tok-admin-guest"} {
		if code, body := post(managementv1connect.AdminServiceListAuditEventsProcedure, tok); code != http.StatusOK {
			t.Errorf("admin audit (%s) = %d %s, want 200", tok, code, body)
		}
	}

	// Tenant RPC: unauthenticated and Campaign Guest (even holding every right) are denied.
	if code, _ := post(managementv1connect.ProviderServiceListTenantAuditEventsProcedure, ""); code != http.StatusUnauthorized {
		t.Errorf("tenant audit unauthenticated = %d, want 401", code)
	}
	if code, _ := post(managementv1connect.ProviderServiceListTenantAuditEventsProcedure, "tok-guest"); code != http.StatusForbidden {
		t.Errorf("tenant audit as guest = %d, want 403", code)
	}
	if providerStore.auditCalls != 0 {
		t.Errorf("refused tenant audit calls reached store: %d", providerStore.auditCalls)
	}

	// Direct handler defense-in-depth: a guest context without the interceptor is still denied.
	guestCtx := auth.WithTenant(auth.WithGuest(context.Background(), auth.GuestScope{CampaignID: campaignA}), tenantA)
	_, err := providerSrv.ListTenantAuditEvents(guestCtx, connect.NewRequest(&managementv1.ListTenantAuditEventsRequest{}))
	wantCode(t, "tenant audit direct guest", err, connect.CodePermissionDenied)
	if providerStore.auditCalls != 0 {
		t.Errorf("direct guest call reached store: %d", providerStore.auditCalls)
	}

	// Tenant RPC succeeds for a GM in their own workspace.
	if code, body := post(managementv1connect.ProviderServiceListTenantAuditEventsProcedure, "tok-gm"); code != http.StatusOK {
		t.Errorf("tenant audit as GM = %d %s, want 200", code, body)
	}
	if providerStore.auditFilter.TenantID == nil || *providerStore.auditFilter.TenantID != tenantA {
		t.Errorf("tenant audit filter TenantID = %v, want %s", providerStore.auditFilter.TenantID, tenantA)
	}

	// Reading the Audit Trail is NO_SIDE_EFFECTS and MUST NEVER be audited itself.
	if len(sink.events) != 0 {
		t.Errorf("reading the audit trail recorded %d audit events: %+v", len(sink.events), sink.events)
	}
}

func TestAuditTrail_GDPRMinimal_NoIPOrUAOnWire(t *testing.T) {
	t.Parallel()

	// Proto schema guard: AuditEvent must never grow ip, ua, user_agent, or payload fields.
	md := (&managementv1.AuditEvent{}).ProtoReflect().Descriptor()
	for i := range md.Fields().Len() {
		name := strings.ToLower(string(md.Fields().Get(i).Name()))
		for _, forbidden := range []string{"ip", "ua", "user_agent", "payload"} {
			if name == forbidden || strings.Contains(name, "_"+forbidden) || strings.HasPrefix(name, forbidden+"_") {
				t.Errorf("AuditEvent proto message has forbidden field %q", name)
			}
		}
	}

	tenantID := uuid.New()
	campaignID := uuid.New()
	row := storage.AuditEvent{
		ID:             42,
		At:             adminNow.Add(-2 * time.Hour),
		Source:         storage.AuditSourceWeb,
		Action:         "/glyphoxa.management.v1.CampaignService/DeleteNode",
		Outcome:        "denied_guest",
		ActorDiscordID: "5551234567890",
		ActorName:      "Ada Quill",
		TenantID:       &tenantID,
		TenantName:     "Ada's Table",
		CampaignID:     &campaignID,
		CampaignName:   "Saltmarsh",
		Guest:          true,
		Targets:        map[string]string{"id": "node-99"},
		IP:             "198.51.100.77",
		UA:             "SecretBrowser/9.9",
	}

	adminStore := &fakeAdminStore{auditEvents: []storage.AuditEvent{row}}
	adminResp, err := newAdminServer(adminStore, auth.AdmissionAllowlist).ListAuditEvents(
		asAdmin(), connect.NewRequest(&managementv1.ListAuditEventsRequest{}),
	)
	if err != nil {
		t.Fatalf("admin ListAuditEvents: %v", err)
	}
	if len(adminResp.Msg.GetEvents()) != 1 {
		t.Fatalf("admin events = %d, want 1", len(adminResp.Msg.GetEvents()))
	}
	adminEv := adminResp.Msg.GetEvents()[0]
	if adminEv.GetActorName() != "Ada Quill" || adminEv.GetActorDiscordId() != "5551234567890" ||
		adminEv.GetTenantId() != tenantID.String() || adminEv.GetTenantName() != "Ada's Table" ||
		adminEv.GetCampaignId() != campaignID.String() || adminEv.GetCampaignName() != "Saltmarsh" ||
		adminEv.GetOutcomeCategory() != managementv1.AuditOutcomeCategory_AUDIT_OUTCOME_CATEGORY_DENIED ||
		!adminEv.GetGuest() || adminEv.GetTargets()["id"] != "node-99" {
		t.Errorf("admin event = %+v", adminEv)
	}

	pStore := newFakeProviderStore()
	pStore.auditEvents = []storage.AuditEvent{row}
	pSrv := rpc.NewProviderServer(pStore, testCipher(t), slog.New(slog.DiscardHandler))
	tenantResp, err := pSrv.ListTenantAuditEvents(
		auth.WithTenant(context.Background(), tenantID),
		connect.NewRequest(&managementv1.ListTenantAuditEventsRequest{}),
	)
	if err != nil {
		t.Fatalf("tenant ListTenantAuditEvents: %v", err)
	}
	if len(tenantResp.Msg.GetEvents()) != 1 {
		t.Fatalf("tenant events = %d, want 1", len(tenantResp.Msg.GetEvents()))
	}
	tenantEv := tenantResp.Msg.GetEvents()[0]
	// Tenant GM view omits Discord snowflake and Tenant fields (already scoped to caller's Tenant).
	if tenantEv.GetActorName() != "Ada Quill" || tenantEv.GetActorDiscordId() != "" ||
		tenantEv.GetTenantId() != "" || tenantEv.GetTenantName() != "" ||
		tenantEv.GetCampaignName() != "Saltmarsh" || tenantEv.GetTargets()["id"] != "node-99" {
		t.Errorf("tenant event = %+v", tenantEv)
	}

	for label, b := range map[string][]byte{
		"admin":  mustProtoJSON(t, adminResp.Msg),
		"tenant": mustProtoJSON(t, tenantResp.Msg),
	} {
		wire := string(b)
		for _, leak := range []string{"198.51.100.77", "SecretBrowser"} {
			if strings.Contains(wire, leak) {
				t.Errorf("%s wire JSON leaked %q: %s", label, leak, wire)
			}
		}
	}
}

func mustProtoJSON(t *testing.T, msg interface {
	Reset()
}) []byte {
	t.Helper()
	switch m := msg.(type) {
	case *managementv1.ListAuditEventsResponse:
		b, err := protojson.Marshal(m)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	case *managementv1.ListTenantAuditEventsResponse:
		b, err := protojson.Marshal(m)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	default:
		t.Fatalf("unexpected message type %T", msg)
		return nil
	}
}

func TestAuditTrail_FiltersDefaultsCapsAndPaging(t *testing.T) {
	t.Parallel()

	campaignID := uuid.New()
	tenantID := uuid.New()
	otherCampaignID := uuid.New()

	// Default window (30 days) and default page size (50 -> Limit 51).
	adminStore := &fakeAdminStore{}
	_, err := newAdminServer(adminStore, auth.AdmissionAllowlist).ListAuditEvents(
		asAdmin(), connect.NewRequest(&managementv1.ListAuditEventsRequest{}),
	)
	if err != nil {
		t.Fatalf("default ListAuditEvents: %v", err)
	}
	wantSince := adminNow.Add(-30 * 24 * time.Hour)
	if !adminStore.auditFilter.Since.Equal(wantSince) {
		t.Errorf("default Since = %v, want %v", adminStore.auditFilter.Since, wantSince)
	}
	if adminStore.auditFilter.Limit != 51 {
		t.Errorf("default Limit = %d, want 51 (page_size 50 + 1)", adminStore.auditFilter.Limit)
	}
	if adminStore.auditFilter.TenantID != nil {
		t.Errorf("admin TenantID = %v, want nil (deployment-wide)", adminStore.auditFilter.TenantID)
	}

	// Server-side page_size cap (500 -> capped at 100 -> Limit 101).
	_, err = newAdminServer(adminStore, auth.AdmissionAllowlist).ListAuditEvents(
		asAdmin(), connect.NewRequest(&managementv1.ListAuditEventsRequest{
			Since:           timestamppb.New(adminNow.Add(-7 * 24 * time.Hour)),
			Until:           timestamppb.New(adminNow),
			CampaignId:      campaignID.String(),
			Action:          "  DeleteNode  ",
			OutcomeCategory: managementv1.AuditOutcomeCategory_AUDIT_OUTCOME_CATEGORY_ERROR,
			Actor:           "  Ada  ",
			PageSize:        500,
		}),
	)
	if err != nil {
		t.Fatalf("filtered ListAuditEvents: %v", err)
	}
	if adminStore.auditFilter.Limit != 101 {
		t.Errorf("capped Limit = %d, want 101 (max 100 + 1)", adminStore.auditFilter.Limit)
	}
	if adminStore.auditFilter.CampaignID == nil || *adminStore.auditFilter.CampaignID != campaignID ||
		adminStore.auditFilter.ActionQuery != "DeleteNode" || adminStore.auditFilter.ActorQuery != "Ada" ||
		adminStore.auditFilter.OutcomeCategory != storage.AuditOutcomeCategoryError {
		t.Errorf("unexpected filter: %+v", adminStore.auditFilter)
	}

	// Pagination token round-trip: 3 rows returned for page_size=2 yields 2 events + next_page_token.
	t1 := adminNow.Add(-1 * time.Minute)
	t2 := adminNow.Add(-2 * time.Minute)
	t3 := adminNow.Add(-3 * time.Minute)
	adminStore.auditEvents = []storage.AuditEvent{
		{ID: 103, At: t1, Source: storage.AuditSourceWeb, Action: "/a", Outcome: storage.AuditOutcomeOK},
		{ID: 102, At: t2, Source: storage.AuditSourceWeb, Action: "/b", Outcome: storage.AuditOutcomeOK},
		{ID: 101, At: t3, Source: storage.AuditSourceWeb, Action: "/c", Outcome: storage.AuditOutcomeOK},
	}
	page1, err := newAdminServer(adminStore, auth.AdmissionAllowlist).ListAuditEvents(
		asAdmin(), connect.NewRequest(&managementv1.ListAuditEventsRequest{PageSize: 2}),
	)
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if len(page1.Msg.GetEvents()) != 2 || page1.Msg.GetNextPageToken() == "" {
		t.Fatalf("page1 = %d events, token=%q; want 2 events + token", len(page1.Msg.GetEvents()), page1.Msg.GetNextPageToken())
	}
	adminStore.auditEvents = adminStore.auditEvents[2:]
	page2, err := newAdminServer(adminStore, auth.AdmissionAllowlist).ListAuditEvents(
		asAdmin(), connect.NewRequest(&managementv1.ListAuditEventsRequest{
			PageSize:  2,
			PageToken: page1.Msg.GetNextPageToken(),
		}),
	)
	if err != nil {
		t.Fatalf("page2: %v", err)
	}
	if !adminStore.auditFilter.BeforeAt.Equal(t2) || adminStore.auditFilter.BeforeID != 102 {
		t.Errorf("decoded cursor = (%v, %d), want (%v, 102)", adminStore.auditFilter.BeforeAt, adminStore.auditFilter.BeforeID, t2)
	}
	if len(page2.Msg.GetEvents()) != 1 || page2.Msg.GetNextPageToken() != "" {
		t.Errorf("page2 = %d events, token=%q; want 1 event and empty token", len(page2.Msg.GetEvents()), page2.Msg.GetNextPageToken())
	}

	// Cross-tenant isolation: Tenant RPC ALWAYS pins TenantID to caller's Tenant even with another Campaign UUID.
	pStore := newFakeProviderStore()
	pSrv := rpc.NewProviderServer(pStore, testCipher(t), slog.New(slog.DiscardHandler))
	_, err = pSrv.ListTenantAuditEvents(
		auth.WithTenant(context.Background(), tenantID),
		connect.NewRequest(&managementv1.ListTenantAuditEventsRequest{CampaignId: otherCampaignID.String()}),
	)
	if err != nil {
		t.Fatalf("tenant scoped call: %v", err)
	}
	if pStore.auditFilter.TenantID == nil || *pStore.auditFilter.TenantID != tenantID {
		t.Errorf("tenant filter TenantID = %v, want %s", pStore.auditFilter.TenantID, tenantID)
	}
	if pStore.auditFilter.CampaignID == nil || *pStore.auditFilter.CampaignID != otherCampaignID {
		t.Errorf("tenant filter CampaignID = %v, want %s", pStore.auditFilter.CampaignID, otherCampaignID)
	}

	// Invalid arguments are rejected before touching the store.
	badRequests := map[string]*managementv1.ListAuditEventsRequest{
		"negative page_size": {PageSize: -1},
		"invalid campaign":   {CampaignId: "not-a-uuid"},
		"invalid token":      {PageToken: "!!!not-base64!!!"},
		"until before since": {
			Since: timestamppb.New(adminNow),
			Until: timestamppb.New(adminNow.Add(-time.Hour)),
		},
		"unknown outcome": {OutcomeCategory: managementv1.AuditOutcomeCategory(99)},
	}
	for name, req := range badRequests {
		s := &fakeAdminStore{}
		_, err := newAdminServer(s, auth.AdmissionAllowlist).ListAuditEvents(asAdmin(), connect.NewRequest(req))
		wantCode(t, name, err, connect.CodeInvalidArgument)
		if len(s.calls) != 0 {
			t.Errorf("%s reached store", name)
		}
	}

	// Store failure maps to CodeInternal without leaking raw errors.
	_, err = newAdminServer(&fakeAdminStore{auditErr: errors.New("pg down")}, auth.AdmissionAllowlist).
		ListAuditEvents(asAdmin(), connect.NewRequest(&managementv1.ListAuditEventsRequest{}))
	wantCode(t, "admin store error", err, connect.CodeInternal)
	if err != nil && strings.Contains(err.Error(), "pg down") {
		t.Errorf("leaked raw error: %v", err)
	}

	pStoreErr := newFakeProviderStore()
	pStoreErr.auditErr = errors.New("pg down")
	_, err = rpc.NewProviderServer(pStoreErr, testCipher(t), slog.New(slog.DiscardHandler)).
		ListTenantAuditEvents(auth.WithTenant(context.Background(), tenantID), connect.NewRequest(&managementv1.ListTenantAuditEventsRequest{}))
	wantCode(t, "tenant store error", err, connect.CodeInternal)
	if err != nil && strings.Contains(err.Error(), "pg down") {
		t.Errorf("leaked raw error: %v", err)
	}
}

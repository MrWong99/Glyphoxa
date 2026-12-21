package auth_test

import (
	"context"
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
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type fakeAuthEraser struct {
	target    storage.TenantErasureTarget
	targetErr error
	eraseErr  error
	erased    []uuid.UUID
}

func (f *fakeAuthEraser) GetTenantErasureTarget(_ context.Context, tenantID uuid.UUID) (storage.TenantErasureTarget, error) {
	if f.targetErr != nil {
		return storage.TenantErasureTarget{}, f.targetErr
	}
	t := f.target
	if t.TenantID == uuid.Nil {
		t.TenantID = tenantID
	}
	return t, nil
}

func (f *fakeAuthEraser) EraseTenant(_ context.Context, tenantID uuid.UUID) (storage.EraseTenantResult, error) {
	f.erased = append(f.erased, tenantID)
	if f.eraseErr != nil {
		return storage.EraseTenantResult{}, f.eraseErr
	}
	return storage.EraseTenantResult{
		TenantID:        tenantID,
		UserDeleted:     true,
		SessionsRevoked: 1,
	}, nil
}

func TestAuthServer_DeleteTenant(t *testing.T) {
	t.Parallel()
	op := operator()
	otherUser := uuid.New()
	tid := uuid.New()

	newSrv := func(eraser auth.TenantEraser, secure bool) *auth.AuthServer {
		srv := auth.NewAuthServer(&fakeDeleter{}, fakeNamer{}, nil, auth.AdmissionOpen, auth.EdgeConfig{SecureCookies: secure}, nil)
		if eraser != nil {
			srv.SetTenantEraser(eraser)
		}
		return srv
	}

	gmCtx := auth.WithTenant(auth.WithUser(context.Background(), op), tid)

	t.Run("refuses unauthenticated, guest, unbound, blank confirm, unwired", func(t *testing.T) {
		eraser := &fakeAuthEraser{target: storage.TenantErasureTarget{TenantID: tid, TenantName: "Rin's Table", OperatorUserID: &op.ID}}
		srv := newSrv(eraser, true)

		if _, err := srv.DeleteTenant(context.Background(), connect.NewRequest(&managementv1.DeleteTenantRequest{ConfirmTenantName: "Rin's Table"})); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Errorf("unauthenticated: got %v, want Unauthenticated", err)
		}

		guestCtx := auth.WithGuest(gmCtx, auth.GuestScope{CampaignID: uuid.New(), Rights: auth.RightSetFromStrings([]string{"wiki.read"})})
		if _, err := srv.DeleteTenant(guestCtx, connect.NewRequest(&managementv1.DeleteTenantRequest{ConfirmTenantName: "Rin's Table"})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("guest: got %v, want PermissionDenied", err)
		}

		noTenantCtx := auth.WithUser(context.Background(), op)
		if _, err := srv.DeleteTenant(noTenantCtx, connect.NewRequest(&managementv1.DeleteTenantRequest{ConfirmTenantName: "Rin's Table"})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("unbound tenant: got %v, want FailedPrecondition", err)
		}

		if _, err := srv.DeleteTenant(gmCtx, connect.NewRequest(&managementv1.DeleteTenantRequest{ConfirmTenantName: "   "})); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("blank confirm: got %v, want InvalidArgument", err)
		}

		unwired := newSrv(nil, false)
		if _, err := unwired.DeleteTenant(gmCtx, connect.NewRequest(&managementv1.DeleteTenantRequest{ConfirmTenantName: "Rin's Table"})); connect.CodeOf(err) != connect.CodeUnimplemented {
			t.Errorf("unwired: got %v, want Unimplemented", err)
		}

		if len(eraser.erased) != 0 {
			t.Errorf("refused calls erased %v", eraser.erased)
		}
	})

	t.Run("refuses non-owner and confirmation mismatch", func(t *testing.T) {
		nonOwnerEraser := &fakeAuthEraser{target: storage.TenantErasureTarget{TenantID: tid, TenantName: "Other Table", OperatorUserID: &otherUser}}
		if _, err := newSrv(nonOwnerEraser, true).DeleteTenant(gmCtx, connect.NewRequest(&managementv1.DeleteTenantRequest{ConfirmTenantName: "Other Table"})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("non-owner: got %v, want PermissionDenied", err)
		}

		mismatchEraser := &fakeAuthEraser{target: storage.TenantErasureTarget{TenantID: tid, TenantName: "Rin's Table", OperatorUserID: &op.ID}}
		if _, err := newSrv(mismatchEraser, true).DeleteTenant(gmCtx, connect.NewRequest(&managementv1.DeleteTenantRequest{ConfirmTenantName: "Wrong"})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("mismatch: got %v, want FailedPrecondition", err)
		}
		if len(nonOwnerEraser.erased) != 0 || len(mismatchEraser.erased) != 0 {
			t.Error("refused calls reached EraseTenant")
		}
	})

	t.Run("stop pending and internal error redaction", func(t *testing.T) {
		pendingEraser := &fakeAuthEraser{
			target:   storage.TenantErasureTarget{TenantID: tid, TenantName: "Rin's Table", OperatorUserID: &op.ID},
			eraseErr: auth.ErrErasureStopPending,
		}
		if _, err := newSrv(pendingEraser, true).DeleteTenant(gmCtx, connect.NewRequest(&managementv1.DeleteTenantRequest{ConfirmTenantName: "Rin's Table"})); connect.CodeOf(err) != connect.CodeUnavailable {
			t.Errorf("stop pending: got %v, want Unavailable", err)
		}

		boomEraser := &fakeAuthEraser{
			target:   storage.TenantErasureTarget{TenantID: tid, TenantName: "Rin's Table", OperatorUserID: &op.ID},
			eraseErr: errors.New("db secret detail"),
		}
		_, err := newSrv(boomEraser, true).DeleteTenant(gmCtx, connect.NewRequest(&managementv1.DeleteTenantRequest{ConfirmTenantName: "Rin's Table"}))
		if connect.CodeOf(err) != connect.CodeInternal || strings.Contains(err.Error(), "db secret detail") {
			t.Errorf("internal error = %v, want redacted CodeInternal", err)
		}
	})

	t.Run("happy path erases tenant and clears session + CSRF cookies", func(t *testing.T) {
		eraser := &fakeAuthEraser{
			target: storage.TenantErasureTarget{TenantID: tid, TenantName: "Rin's Table", OperatorUserID: &op.ID},
		}
		resp, err := newSrv(eraser, true).DeleteTenant(gmCtx, connect.NewRequest(&managementv1.DeleteTenantRequest{
			ConfirmTenantName: "  Rin's Table  ",
		}))
		if err != nil {
			t.Fatalf("DeleteTenant: %v", err)
		}
		if len(eraser.erased) != 1 || eraser.erased[0] != tid {
			t.Fatalf("erased = %v, want [%s]", eraser.erased, tid)
		}
		cookies := resp.Header().Values("Set-Cookie")
		var clearedSession, clearedCSRF bool
		for _, c := range cookies {
			if strings.HasPrefix(c, auth.SessionCookieName+"=;") && strings.Contains(c, "Max-Age=0") && strings.Contains(c, "Secure") {
				clearedSession = true
			}
			if strings.HasPrefix(c, auth.CSRFCookieName+"=;") && strings.Contains(c, "Max-Age=0") && strings.Contains(c, "Secure") {
				clearedCSRF = true
			}
		}
		if !clearedSession || !clearedCSRF {
			t.Errorf("expected cleared Secure session + CSRF cookies, got %v", cookies)
		}
	})

	t.Run("guest refused by interceptor stack before reaching handler", func(t *testing.T) {
		eraser := &fakeAuthEraser{target: storage.TenantErasureTarget{TenantID: tid, TenantName: "Host Table", OperatorUserID: &otherUser}}
		srv := newSrv(eraser, false)
		ws := guestOf(tid, uuid.New(), auth.RightWikiEdit, auth.RightMapsEdit, auth.RightPlanningUse)
		stack := auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: op}}, nil).WithWorkspaces(ws).Stack()
		mux := http.NewServeMux()
		mux.Handle(srv.Handler(stack.HandlerOptions()...))
		ts := httptest.NewServer(mux)
		t.Cleanup(ts.Close)

		client := managementv1connect.NewAuthServiceClient(http.DefaultClient, ts.URL, connect.WithProtoJSON())
		_, err := client.DeleteTenant(context.Background(), signedIn(&managementv1.DeleteTenantRequest{ConfirmTenantName: "Host Table"}))
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("guest via stack: err = %v, want PermissionDenied", err)
		}
		if len(eraser.erased) != 0 {
			t.Error("guest call reached eraser")
		}
	})
}

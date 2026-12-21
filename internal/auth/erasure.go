package auth

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// ErrErasureStopPending reports that a live Voice Session or Planning Call
// belonging to the Tenant being erased has not confirmed stopping yet. Callers
// map it to CodeUnavailable so the client can retry once teardown completes.
var ErrErasureStopPending = errors.New("live session or planning call is still stopping")

// TenantEraser is the atomic GDPR Art. 17 Tenant erasure service (#829) shared
// by AuthServer.DeleteTenant (GM self-service) and rpc.AdminServer.EraseTenant
// (Platform Admin). Implementations stop any live Voice Session or Planning
// Call, remove stored blobs through the blob seam, delete the Tenant and revoke
// active login sessions, and remove the operator's user row when unbound.
type TenantEraser interface {
	GetTenantErasureTarget(ctx context.Context, tenantID uuid.UUID) (storage.TenantErasureTarget, error)
	EraseTenant(ctx context.Context, tenantID uuid.UUID) (storage.EraseTenantResult, error)
}

// SetTenantEraser wires the GDPR Art. 17 Tenant erasure service backing
// DeleteTenant (#829). Unset, DeleteTenant answers CodeUnimplemented.
func (s *AuthServer) SetTenantEraser(e TenantEraser) { s.eraser = e }

// DeleteTenant permanently erases the signed-in GM's own Tenant and associated
// data (GDPR Art. 17, #829). The Tenant is resolved server-side from the
// session (ADR-0039); Campaign Guests are refused; the caller must confirm by
// sending the Tenant's exact current display name. On success all server-side
// sessions are revoked and the response clears both the session and CSRF
// cookies.
func (s *AuthServer) DeleteTenant(
	ctx context.Context,
	req *connect.Request[managementv1.DeleteTenantRequest],
) (*connect.Response[managementv1.DeleteTenantResponse], error) {
	u, ok := CurrentUser(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}
	// The guest gate refuses a Campaign Guest before this handler runs
	// (ADR-0065). Repeated here as defense-in-depth: the context's Tenant is
	// the HOST's, so a guest must never erase someone else's Tenant.
	if _, guest := Guest(ctx); guest {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New(DenyGuest.Message()))
	}
	tid, ok := TenantID(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("no tenant bound"))
	}
	confirm := strings.TrimSpace(req.Msg.GetConfirmTenantName())
	if confirm == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("confirmation name is required"))
	}
	if s.eraser == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("tenant erasure is not configured"))
	}

	target, err := s.eraser.GetTenantErasureTarget(ctx, tid)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return nil, connect.NewError(connect.CodeNotFound, errors.New("tenant not found"))
	case err != nil:
		s.log.Error("delete tenant: load target", "tenant_id", tid, "user_id", u.ID, "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	// Defense-in-depth: ensure the caller actually operates this Tenant.
	if target.OperatorUserID == nil || *target.OperatorUserID != u.ID {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("only the table owner can delete this table"))
	}
	if confirm != strings.TrimSpace(target.TenantName) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("confirmation does not match your table name"))
	}

	res, err := s.eraser.EraseTenant(ctx, tid)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return nil, connect.NewError(connect.CodeNotFound, errors.New("tenant not found"))
	case errors.Is(err, ErrErasureStopPending):
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("a live session or planning call is still stopping; try again shortly"))
	case err != nil:
		s.log.Error("delete tenant: erase failed", "tenant_id", tid, "user_id", u.ID, "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	s.log.Info("tenant self-erased (GDPR Art. 17)",
		"tenant_id", tid,
		"user_id", u.ID,
		"user_deleted", res.UserDeleted,
		"sessions_revoked", res.SessionsRevoked,
	)

	resp := connect.NewResponse(&managementv1.DeleteTenantResponse{})
	resp.Header().Add("Set-Cookie", clearCookie(SessionCookieName, true, s.secure).String())
	resp.Header().Add("Set-Cookie", clearCookie(CSRFCookieName, false, s.secure).String())
	return resp, nil
}

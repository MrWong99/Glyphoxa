package rpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// ErasureStore is the narrow storage surface [TenantEraserService] requires.
// *storage.Store satisfies it.
type ErasureStore interface {
	GetTenantErasureTarget(ctx context.Context, tenantID uuid.UUID) (storage.TenantErasureTarget, error)
	EraseTenant(ctx context.Context, tenantID uuid.UUID) (storage.EraseTenantResult, error)
	EraseTenantWithJob(ctx context.Context, tenantID uuid.UUID, jobKind string, jobPayload []byte) (storage.EraseTenantResult, error)
}

// ErasureSessionStopper stops any live Voice Session belonging to a Tenant
// before erasure. *session.Manager and *session.IntentControl satisfy it.
type ErasureSessionStopper interface {
	Stop(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSession, error)
}

// ErasurePlanningStopper stops any live Planning Call belonging to a Tenant
// before erasure. *session.Manager and *session.PlanningIntentControl satisfy it.
type ErasurePlanningStopper interface {
	StopPlanningCall(ctx context.Context, tenantID uuid.UUID) (session.PlanningCall, error)
}

// ErasureBlobStore is the narrow blob seam [TenantEraserService] uses to
// enumerate and delete every physical asset belonging to a Tenant
// (ADR-0048 / ADR-0073). blob.Store satisfies it.
type ErasureBlobStore interface {
	List(ctx context.Context, prefix string) ([]string, error)
	Delete(ctx context.Context, key string) error
}

// Compile-time assertions that *storage.Store and blob.Store satisfy the narrow seams.
var (
	_ ErasureStore      = (*storage.Store)(nil)
	_ ErasureBlobStore  = (blob.Store)(nil)
	_ auth.TenantEraser = (*TenantEraserService)(nil)
)

// TenantEraserService orchestrates atomic GDPR Art. 17 Tenant and account
// erasure (#829):
//  1. Stops any live Voice Session and any live Planning Call for the Tenant.
//  2. Enumerates all stored blobs under `t/<tenantID>/` through the blob seam.
//  3. Atomically deletes the Tenant (cascading Campaigns, Nodes, Transcripts,
//     Highlights, Blobs, Provider/Deployment Configs, etc.), revokes active
//     login sessions, deletes the operator's user row when no longer bound to
//     any Tenant (preserving non-FK audit_event rows per ADR-0068), and
//     enqueues a durable blob-sweep job in the same transaction when blobs
//     exist.
//  4. Immediately removes every collected blob through the blob seam.
//  5. Detaches any standing Discord presence client for the erased Tenant.
type TenantEraserService struct {
	store           ErasureStore
	blobs           ErasureBlobStore
	sessions        ErasureSessionStopper
	calls           ErasurePlanningStopper
	presenceRefresh func(tenantID uuid.UUID)
	log             *slog.Logger
}

// NewTenantEraser constructs a [TenantEraserService]. Any of blobs, sessions,
// calls, or presenceRefresh may be nil when that subsystem is inactive in the
// current deployment mode or test.
func NewTenantEraser(
	store ErasureStore,
	blobs ErasureBlobStore,
	sessions ErasureSessionStopper,
	calls ErasurePlanningStopper,
	presenceRefresh func(tenantID uuid.UUID),
	log *slog.Logger,
) *TenantEraserService {
	if log == nil {
		log = slog.Default()
	}
	return &TenantEraserService{
		store:           store,
		blobs:           blobs,
		sessions:        sessions,
		calls:           calls,
		presenceRefresh: presenceRefresh,
		log:             log,
	}
}

// GetTenantErasureTarget loads the Tenant's display name and bound operator.
func (e *TenantEraserService) GetTenantErasureTarget(ctx context.Context, tenantID uuid.UUID) (storage.TenantErasureTarget, error) {
	return e.store.GetTenantErasureTarget(ctx, tenantID)
}

// EraseTenant runs the full GDPR Art. 17 erasure pipeline for tenantID.
func (e *TenantEraserService) EraseTenant(ctx context.Context, tenantID uuid.UUID) (storage.EraseTenantResult, error) {
	// 1. Stop any live Voice Session belonging to the Tenant so no background
	// loop writes rows or blobs while erasure runs.
	if e.sessions != nil {
		_, err := e.sessions.Stop(ctx, tenantID)
		switch {
		case err == nil,
			errors.Is(err, session.ErrNoActiveSession),
			errors.Is(err, session.ErrVoiceUnavailable),
			errors.Is(err, session.ErrSplitMode):
		case errors.Is(err, session.ErrStopPending):
			return storage.EraseTenantResult{}, fmt.Errorf("%w: %w", auth.ErrErasureStopPending, err)
		default:
			return storage.EraseTenantResult{}, fmt.Errorf("erasure: stop live voice session: %w", err)
		}
	}

	// 2. Stop any live Planning Call belonging to the Tenant.
	if e.calls != nil {
		_, err := e.calls.StopPlanningCall(ctx, tenantID)
		switch {
		case err == nil,
			errors.Is(err, session.ErrNoPlanningCall),
			errors.Is(err, session.ErrVoiceUnavailable),
			errors.Is(err, session.ErrSplitMode):
		case errors.Is(err, session.ErrStopPending):
			return storage.EraseTenantResult{}, fmt.Errorf("%w: %w", auth.ErrErasureStopPending, err)
		default:
			return storage.EraseTenantResult{}, fmt.Errorf("erasure: stop live planning call: %w", err)
		}
	}

	// 3. Collect every blob key owned by the Tenant through the blob seam
	// before deleting rows so future non-Postgres backends (ADR-0048) leave
	// zero orphaned objects.
	var blobKeys []string
	if e.blobs != nil {
		prefix := fmt.Sprintf("t/%s/", tenantID)
		keys, err := e.blobs.List(ctx, prefix)
		if err != nil {
			return storage.EraseTenantResult{}, fmt.Errorf("erasure: list tenant blobs: %w", err)
		}
		blobKeys = keys
	}

	// 4. Atomically erase the Tenant (and enqueue a durable blob-sweep backstop
	// job in the same transaction when blobs exist, mirroring DeleteCampaign).
	var (
		res storage.EraseTenantResult
		err error
	)
	if len(blobKeys) > 0 {
		payload, merr := highlight.MarshalCampaignSweep(blobKeys)
		if merr != nil {
			return storage.EraseTenantResult{}, fmt.Errorf("erasure: marshal blob sweep payload: %w", merr)
		}
		res, err = e.store.EraseTenantWithJob(ctx, tenantID, highlight.JobKindSweepCampaignClips, payload)
	} else {
		res, err = e.store.EraseTenant(ctx, tenantID)
	}
	if err != nil {
		return storage.EraseTenantResult{}, err
	}

	// 5. Immediately delete every listed blob through the seam. On Postgres,
	// migration 00078's ON DELETE CASCADE already dropped the rows in step 4;
	// Delete is idempotent and ensures non-Postgres backends reclaim bytes now,
	// with the durable sweep job as crash backstop.
	if e.blobs != nil {
		for _, k := range blobKeys {
			if derr := e.blobs.Delete(ctx, k); derr != nil {
				e.log.Warn("erasure: blob delete deferred to sweep job", "tenant_id", tenantID, "key", k, "err", derr)
			}
		}
	}

	// 6. Detach any standing Discord presence client asynchronously, matching
	// ProviderServer: EnsureTenant can block on ensureSem / gateway teardown
	// for up to 60s and must never stall the HTTP response after DB commit.
	if e.presenceRefresh != nil {
		go e.presenceRefresh(tenantID)
	}
	return res, nil
}

// SetTenantEraser wires the GDPR Art. 17 Tenant erasure service backing
// AdminService.EraseTenant (#829). Unset, EraseTenant answers CodeUnimplemented.
func (s *AdminServer) SetTenantEraser(e auth.TenantEraser) { s.eraser = e }

// EraseTenant permanently erases a Tenant and its associated data from the
// Platform Admin console (GDPR Art. 17, #829). Every caller must be a Platform
// Admin; Platform Admins' own Tenants cannot be erased from here; and
// confirm_tenant_name must match the Tenant's current display name.
func (s *AdminServer) EraseTenant(
	ctx context.Context,
	req *connect.Request[managementv1.EraseTenantRequest],
) (*connect.Response[managementv1.EraseTenantResponse], error) {
	caller, err := s.requireAdmin(ctx)
	if err != nil {
		return nil, err
	}
	tenantID, err := uuid.Parse(req.Msg.GetTenantId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid tenant id"))
	}
	confirm := strings.TrimSpace(req.Msg.GetConfirmTenantName())
	if confirm == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("confirmation tenant name is required"))
	}
	if s.eraser == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("tenant erasure is not configured"))
	}

	target, err := s.eraser.GetTenantErasureTarget(ctx, tenantID)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return nil, connect.NewError(connect.CodeNotFound, errors.New("tenant not found"))
	case err != nil:
		return nil, internalErr(s.log, "admin: load tenant erasure target", err, "tenant_id", tenantID)
	}

	// Platform Admins are configured in the environment (ADR-0065) and their
	// Tenants are read-only in the Admin console, matching RevokeAccess and
	// SetUserSuspended.
	if target.OperatorDiscordUserID != "" {
		if target.OperatorDiscordUserID == caller.DiscordUserID {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("you cannot erase your own tenant from the admin console"))
		}
		if s.admins.IsDiscordUser(target.OperatorDiscordUserID) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errPlatformAdminTarget)
		}
	}

	if confirm != strings.TrimSpace(target.TenantName) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("confirmation does not match the tenant name"))
	}

	res, err := s.eraser.EraseTenant(ctx, tenantID)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return nil, connect.NewError(connect.CodeNotFound, errors.New("tenant not found"))
	case errors.Is(err, auth.ErrErasureStopPending), errors.Is(err, session.ErrStopPending):
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("a live session or planning call is still stopping; try again shortly"))
	case err != nil:
		return nil, internalErr(s.log, "admin: erase tenant", err, "tenant_id", tenantID)
	}

	s.log.Info("admin: tenant erased (GDPR Art. 17)",
		"tenant_id", tenantID,
		"operator_discord_id", res.OperatorDiscordUserID,
		"user_deleted", res.UserDeleted,
		"sessions_revoked", res.SessionsRevoked,
		"by", caller.DiscordUserID,
	)
	return connect.NewResponse(&managementv1.EraseTenantResponse{}), nil
}

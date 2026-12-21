package rpc_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type fakeErasureStore struct {
	target          storage.TenantErasureTarget
	targetErr       error
	eraseResult     storage.EraseTenantResult
	eraseErr        error
	erasedIDs       []uuid.UUID
	enqueuedKind    string
	enqueuedPayload []byte
}

func (f *fakeErasureStore) GetTenantErasureTarget(_ context.Context, tenantID uuid.UUID) (storage.TenantErasureTarget, error) {
	if f.targetErr != nil {
		return storage.TenantErasureTarget{}, f.targetErr
	}
	t := f.target
	if t.TenantID == uuid.Nil {
		t.TenantID = tenantID
	}
	return t, nil
}

func (f *fakeErasureStore) EraseTenant(_ context.Context, tenantID uuid.UUID) (storage.EraseTenantResult, error) {
	f.erasedIDs = append(f.erasedIDs, tenantID)
	if f.eraseErr != nil {
		return storage.EraseTenantResult{}, f.eraseErr
	}
	res := f.eraseResult
	res.TenantID = tenantID
	return res, nil
}

func (f *fakeErasureStore) EraseTenantWithJob(_ context.Context, tenantID uuid.UUID, jobKind string, jobPayload []byte) (storage.EraseTenantResult, error) {
	f.erasedIDs = append(f.erasedIDs, tenantID)
	f.enqueuedKind = jobKind
	f.enqueuedPayload = append([]byte(nil), jobPayload...)
	if f.eraseErr != nil {
		return storage.EraseTenantResult{}, f.eraseErr
	}
	res := f.eraseResult
	res.TenantID = tenantID
	return res, nil
}

type fakeErasureBlobs struct {
	keys      []string
	listErr   error
	deleteErr error
	listed    []string
	deleted   []string
}

func (f *fakeErasureBlobs) List(_ context.Context, prefix string) ([]string, error) {
	f.listed = append(f.listed, prefix)
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]string(nil), f.keys...), nil
}

func (f *fakeErasureBlobs) Delete(_ context.Context, key string) error {
	f.deleted = append(f.deleted, key)
	return f.deleteErr
}

type fakeSessionStopper struct {
	stopped []uuid.UUID
	err     error
}

func (f *fakeSessionStopper) Stop(_ context.Context, tenantID uuid.UUID) (storage.VoiceSession, error) {
	f.stopped = append(f.stopped, tenantID)
	return storage.VoiceSession{}, f.err
}

type fakePlanningStopper struct {
	stopped []uuid.UUID
	err     error
}

func (f *fakePlanningStopper) StopPlanningCall(_ context.Context, tenantID uuid.UUID) (session.PlanningCall, error) {
	f.stopped = append(f.stopped, tenantID)
	return session.PlanningCall{}, f.err
}

func TestTenantEraserService_FullPipeline(t *testing.T) {
	t.Parallel()
	tid := uuid.New()
	store := &fakeErasureStore{
		eraseResult: storage.EraseTenantResult{UserDeleted: true, SessionsRevoked: 2},
	}
	blobs := &fakeErasureBlobs{
		keys: []string{
			"t/" + tid.String() + "/highlight/1/clip.wav",
			"t/" + tid.String() + "/map/2/world.png",
		},
	}
	sessStop := &fakeSessionStopper{}
	callStop := &fakePlanningStopper{}
	refreshedCh := make(chan uuid.UUID, 1)

	svc := rpc.NewTenantEraser(store, blobs, sessStop, callStop, func(id uuid.UUID) {
		refreshedCh <- id
	}, slog.New(slog.DiscardHandler))

	res, err := svc.EraseTenant(context.Background(), tid)
	if err != nil {
		t.Fatalf("EraseTenant: %v", err)
	}
	if !res.UserDeleted || res.SessionsRevoked != 2 {
		t.Fatalf("res = %+v", res)
	}
	if !slices.Equal(sessStop.stopped, []uuid.UUID{tid}) {
		t.Errorf("voice session stopped = %v, want [%s]", sessStop.stopped, tid)
	}
	if !slices.Equal(callStop.stopped, []uuid.UUID{tid}) {
		t.Errorf("planning call stopped = %v, want [%s]", callStop.stopped, tid)
	}
	if wantPrefix := "t/" + tid.String() + "/"; !slices.Equal(blobs.listed, []string{wantPrefix}) {
		t.Errorf("blobs.listed = %v, want [%q]", blobs.listed, wantPrefix)
	}
	if !slices.Equal(blobs.deleted, blobs.keys) {
		t.Errorf("blobs.deleted = %v, want %v", blobs.deleted, blobs.keys)
	}
	if store.enqueuedKind == "" || len(store.enqueuedPayload) == 0 {
		t.Error("expected durable sweep backstop job when tenant has blobs")
	}
	select {
	case got := <-refreshedCh:
		if got != tid {
			t.Errorf("presence refreshed = %s, want %s", got, tid)
		}
	case <-time.After(2 * time.Second):
		t.Error("timed out waiting for async presenceRefresh")
	}
}

func TestTenantEraserService_IdleSessionsAndStopPending(t *testing.T) {
	t.Parallel()
	tid := uuid.New()

	// ErrNoActiveSession and ErrNoPlanningCall are ignored cleanly; with no
	// blobs plain EraseTenant runs without enqueuing a sweep job.
	store := &fakeErasureStore{}
	blobs := &fakeErasureBlobs{}
	svc := rpc.NewTenantEraser(
		store,
		blobs,
		&fakeSessionStopper{err: session.ErrNoActiveSession},
		&fakePlanningStopper{err: session.ErrNoPlanningCall},
		nil,
		slog.New(slog.DiscardHandler),
	)
	if _, err := svc.EraseTenant(context.Background(), tid); err != nil {
		t.Fatalf("idle EraseTenant: %v", err)
	}
	if store.enqueuedKind != "" {
		t.Errorf("enqueued job %q for blobless tenant, want none", store.enqueuedKind)
	}

	// ErrStopPending halts erasure BEFORE listing blobs or deleting the Tenant.
	storePending := &fakeErasureStore{}
	blobsPending := &fakeErasureBlobs{}
	svcPending := rpc.NewTenantEraser(
		storePending,
		blobsPending,
		&fakeSessionStopper{err: session.ErrStopPending},
		nil,
		nil,
		slog.New(slog.DiscardHandler),
	)
	_, err := svcPending.EraseTenant(context.Background(), tid)
	if !errors.Is(err, auth.ErrErasureStopPending) {
		t.Fatalf("err = %v, want ErrErasureStopPending", err)
	}
	if len(storePending.erasedIDs) != 0 || len(blobsPending.listed) != 0 {
		t.Error("ErrStopPending must stop before touching blobs or storage")
	}
}

func TestAdminEraseTenant(t *testing.T) {
	t.Parallel()
	tid := uuid.New()
	opID := plainUser.ID

	newSrv := func(eraser auth.TenantEraser) *rpc.AdminServer {
		srv := newAdminServer(&fakeAdminStore{}, auth.AdmissionAllowlist)
		if eraser != nil {
			srv.SetTenantEraser(eraser)
		}
		return srv
	}

	t.Run("validation and unwired", func(t *testing.T) {
		srv := newSrv(nil)
		_, err := srv.EraseTenant(asAdmin(), connect.NewRequest(&managementv1.EraseTenantRequest{
			TenantId:          "not-a-uuid",
			ConfirmTenantName: "Rin's Table",
		}))
		wantCode(t, "invalid tenant id", err, connect.CodeInvalidArgument)

		_, err = srv.EraseTenant(asAdmin(), connect.NewRequest(&managementv1.EraseTenantRequest{
			TenantId:          tid.String(),
			ConfirmTenantName: "   ",
		}))
		wantCode(t, "blank confirmation", err, connect.CodeInvalidArgument)

		_, err = srv.EraseTenant(asAdmin(), connect.NewRequest(&managementv1.EraseTenantRequest{
			TenantId:          tid.String(),
			ConfirmTenantName: "Rin's Table",
		}))
		wantCode(t, "unwired eraser", err, connect.CodeUnimplemented)
	})

	t.Run("platform admin and self protection", func(t *testing.T) {
		for name, discordID := range map[string]string{
			"caller's own tenant":  adminSnowflake,
			"other platform admin": otherAdminSnowflake,
		} {
			store := &fakeErasureStore{
				target: storage.TenantErasureTarget{
					TenantID:              tid,
					TenantName:            "Admin Table",
					OperatorUserID:        &adminUser.ID,
					OperatorDiscordUserID: discordID,
				},
			}
			srv := newSrv(rpc.NewTenantEraser(store, nil, nil, nil, nil, slog.New(slog.DiscardHandler)))
			_, err := srv.EraseTenant(asAdmin(), connect.NewRequest(&managementv1.EraseTenantRequest{
				TenantId:          tid.String(),
				ConfirmTenantName: "Admin Table",
			}))
			wantCode(t, name, err, connect.CodeFailedPrecondition)
			if len(store.erasedIDs) != 0 {
				t.Errorf("%s: erased store despite refusal", name)
			}
		}
	})

	t.Run("confirmation mismatch and not found", func(t *testing.T) {
		store := &fakeErasureStore{
			target: storage.TenantErasureTarget{
				TenantID:              tid,
				TenantName:            "Rin's Table",
				OperatorUserID:        &opID,
				OperatorDiscordUserID: gmSnowflakeAdminT,
			},
		}
		srv := newSrv(rpc.NewTenantEraser(store, nil, nil, nil, nil, slog.New(slog.DiscardHandler)))
		_, err := srv.EraseTenant(asAdmin(), connect.NewRequest(&managementv1.EraseTenantRequest{
			TenantId:          tid.String(),
			ConfirmTenantName: "Wrong Name",
		}))
		wantCode(t, "wrong confirmation", err, connect.CodeFailedPrecondition)
		if len(store.erasedIDs) != 0 {
			t.Error("mismatched confirmation reached EraseTenant")
		}

		missingStore := &fakeErasureStore{targetErr: storage.ErrNotFound}
		missingSrv := newSrv(rpc.NewTenantEraser(missingStore, nil, nil, nil, nil, slog.New(slog.DiscardHandler)))
		_, err = missingSrv.EraseTenant(asAdmin(), connect.NewRequest(&managementv1.EraseTenantRequest{
			TenantId:          tid.String(),
			ConfirmTenantName: "Rin's Table",
		}))
		wantCode(t, "missing tenant", err, connect.CodeNotFound)
	})

	t.Run("happy path, stop pending, and redacted internal error", func(t *testing.T) {
		store := &fakeErasureStore{
			target: storage.TenantErasureTarget{
				TenantID:              tid,
				TenantName:            "Rin's Table",
				OperatorUserID:        &opID,
				OperatorDiscordUserID: gmSnowflakeAdminT,
			},
		}
		blobs := &fakeErasureBlobs{keys: []string{"t/" + tid.String() + "/highlight/1/clip.wav"}}
		srv := newSrv(rpc.NewTenantEraser(store, blobs, &fakeSessionStopper{}, &fakePlanningStopper{}, nil, slog.New(slog.DiscardHandler)))
		if _, err := srv.EraseTenant(asAdmin(), connect.NewRequest(&managementv1.EraseTenantRequest{
			TenantId:          tid.String(),
			ConfirmTenantName: "  Rin's Table  ",
		})); err != nil {
			t.Fatalf("EraseTenant happy path: %v", err)
		}
		if !slices.Equal(store.erasedIDs, []uuid.UUID{tid}) {
			t.Errorf("erasedIDs = %v, want [%s]", store.erasedIDs, tid)
		}
		if len(blobs.deleted) != 1 {
			t.Errorf("blobs deleted = %v, want 1", blobs.deleted)
		}

		// Stop pending -> CodeUnavailable.
		pendingSrv := newSrv(rpc.NewTenantEraser(store, nil, &fakeSessionStopper{err: session.ErrStopPending}, nil, nil, slog.New(slog.DiscardHandler)))
		_, err := pendingSrv.EraseTenant(asAdmin(), connect.NewRequest(&managementv1.EraseTenantRequest{
			TenantId:          tid.String(),
			ConfirmTenantName: "Rin's Table",
		}))
		wantCode(t, "stop pending", err, connect.CodeUnavailable)

		// Internal error is redacted via internalErr.
		boomStore := &fakeErasureStore{
			target:   store.target,
			eraseErr: errors.New("pq: secret internal detail"),
		}
		boomSrv := newSrv(rpc.NewTenantEraser(boomStore, nil, nil, nil, nil, slog.New(slog.DiscardHandler)))
		_, err = boomSrv.EraseTenant(asAdmin(), connect.NewRequest(&managementv1.EraseTenantRequest{
			TenantId:          tid.String(),
			ConfirmTenantName: "Rin's Table",
		}))
		wantCode(t, "internal error", err, connect.CodeInternal)
		if err != nil && strings.Contains(err.Error(), "secret internal detail") {
			t.Errorf("internal error leaked to wire: %v", err)
		}
	})
}

package rpc_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type fakeRecordingControl struct {
	mu           sync.Mutex
	startRec     storage.VoiceSessionRecording
	startErr     error
	startCalls   int
	startTenants []uuid.UUID

	stopRec     storage.VoiceSessionRecording
	stopErr     error
	stopCalls   int
	stopTenants []uuid.UUID
}

func (f *fakeRecordingControl) StartRecording(_ context.Context, tenantID uuid.UUID) (storage.VoiceSessionRecording, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startCalls++
	f.startTenants = append(f.startTenants, tenantID)
	if f.startErr != nil {
		return storage.VoiceSessionRecording{}, f.startErr
	}
	return f.startRec, nil
}

func (f *fakeRecordingControl) StopRecording(_ context.Context, tenantID uuid.UUID) (storage.VoiceSessionRecording, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopCalls++
	f.stopTenants = append(f.stopTenants, tenantID)
	if f.stopErr != nil {
		return storage.VoiceSessionRecording{}, f.stopErr
	}
	return f.stopRec, nil
}

type fakeRecordingStore struct {
	mu sync.Mutex

	listRows       []storage.VoiceSessionRecording
	listErr        error
	listCalls      int
	listTenant     uuid.UUID
	listCampaign   uuid.UUID
	listSessionPtr *uuid.UUID

	activeRec   map[uuid.UUID]storage.VoiceSessionRecording
	activeErr   error
	activeCalls int

	takeKeys     []string
	takeErr      error
	takeCalls    int
	takeTenant   uuid.UUID
	takeCampaign uuid.UUID
	takeID       uuid.UUID
}

func (f *fakeRecordingStore) ListCampaignRecordings(_ context.Context, tenantID, campaignID uuid.UUID, voiceSessionID *uuid.UUID) ([]storage.VoiceSessionRecording, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	f.listTenant = tenantID
	f.listCampaign = campaignID
	if voiceSessionID != nil {
		cp := *voiceSessionID
		f.listSessionPtr = &cp
	} else {
		f.listSessionPtr = nil
	}
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]storage.VoiceSessionRecording(nil), f.listRows...), nil
}

func (f *fakeRecordingStore) GetActiveRecordingForSession(_ context.Context, voiceSessionID uuid.UUID) (storage.VoiceSessionRecording, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.activeCalls++
	if f.activeErr != nil {
		return storage.VoiceSessionRecording{}, f.activeErr
	}
	rec, ok := f.activeRec[voiceSessionID]
	if !ok {
		return storage.VoiceSessionRecording{}, storage.ErrNotFound
	}
	return rec, nil
}

func (f *fakeRecordingStore) TakeRecording(_ context.Context, tenantID, campaignID, id uuid.UUID) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.takeCalls++
	f.takeTenant = tenantID
	f.takeCampaign = campaignID
	f.takeID = id
	if f.takeErr != nil {
		return nil, f.takeErr
	}
	return append([]string(nil), f.takeKeys...), nil
}

type fakeRecordingBlobs struct {
	mu           sync.Mutex
	deleted      []string
	deleteErrs   map[string]error
	sawLiveCtx   []bool
	sawDeadlines []bool
	onDelete     func(ctx context.Context, key string)
}

func (f *fakeRecordingBlobs) Delete(ctx context.Context, key string) error {
	if f.onDelete != nil {
		f.onDelete(ctx, key)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, key)
	f.sawLiveCtx = append(f.sawLiveCtx, ctx.Err() == nil)
	_, hasDeadline := ctx.Deadline()
	f.sawDeadlines = append(f.sawDeadlines, hasDeadline)
	if err := f.deleteErrs[key]; err != nil {
		return err
	}
	return nil
}

type recordingWorld struct {
	tenant   uuid.UUID
	campA    storage.Campaign
	campB    storage.Campaign
	mgr      *fakeSessionManager
	sstore   *fakeSessionStore
	ctl      *fakeRecordingControl
	rstore   *fakeRecordingStore
	blobs    *fakeRecordingBlobs
	srv      *rpc.SessionServer
	logs     bytes.Buffer
	clientGM managementv1connect.SessionServiceClient
}

func newRecordingWorld(t *testing.T) *recordingWorld {
	t.Helper()
	w := &recordingWorld{
		tenant: uuid.New(),
		ctl:    &fakeRecordingControl{},
		rstore: &fakeRecordingStore{activeRec: map[uuid.UUID]storage.VoiceSessionRecording{}},
		blobs:  &fakeRecordingBlobs{deleteErrs: map[string]error{}},
	}
	w.campA = storage.Campaign{ID: uuid.New(), TenantID: w.tenant, Name: "Campaign A"}
	w.campB = storage.Campaign{ID: uuid.New(), TenantID: w.tenant, Name: "Campaign B"}
	w.mgr = &fakeSessionManager{
		active:   true,
		tenantID: w.tenant,
		current: storage.VoiceSession{
			ID:         uuid.New(),
			CampaignID: w.campA.ID,
			Status:     storage.VoiceSessionRunning,
			StartedAt:  time.Date(2026, 8, 1, 18, 0, 0, 0, time.UTC),
		},
	}
	w.sstore = &fakeSessionStore{
		forUser:   w.campA,
		campaign:  w.campA,
		latestErr: storage.ErrNotFound,
		byID: map[uuid.UUID]storage.Campaign{
			w.campA.ID: w.campA,
			w.campB.ID: w.campB,
		},
	}
	log := slog.New(slog.NewTextHandler(&w.logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	w.srv = rpc.NewSessionServer(w.mgr, w.sstore, nil, log)
	w.srv.SetRecordings(w.ctl, w.rstore, w.blobs)

	inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx = auth.WithTenant(ctx, w.tenant)
			ctx = auth.WithUser(ctx, storage.User{ID: uuid.New(), DiscordUserID: "42", Name: "GM"})
			if g, ok := req.Any().(interface{ GetCampaignId() string }); ok && g.GetCampaignId() != "" {
				id, _ := uuid.Parse(g.GetCampaignId())
				ctx = auth.WithCampaignScope(ctx, auth.NewCampaignScope(id))
			}
			return next(ctx, req)
		}
	})
	mux := http.NewServeMux()
	mux.Handle(w.srv.Handler(connect.WithInterceptors(inject)))
	httpSrv := httptest.NewServer(mux)
	t.Cleanup(httpSrv.Close)
	w.clientGM = managementv1connect.NewSessionServiceClient(http.DefaultClient, httpSrv.URL, connect.WithProtoJSON())
	return w
}

func TestStartRecording_HappyPathAndWireFields(t *testing.T) {
	t.Parallel()
	w := newRecordingWorld(t)
	now := time.Date(2026, 8, 1, 18, 5, 0, 0, time.UTC)
	expires := now.Add(7 * 24 * time.Hour)
	recID := uuid.New()
	w.ctl.startRec = storage.VoiceSessionRecording{
		ID:             recID,
		TenantID:       w.tenant,
		CampaignID:     w.campA.ID,
		VoiceSessionID: w.mgr.current.ID,
		Status:         storage.RecordingStatusRecording,
		StartedAt:      now,
		ContentType:    "audio/ogg",
		ExpiresAt:      expires,
		CreatedAt:      now,
	}

	resp, err := w.clientGM.StartRecording(context.Background(), connect.NewRequest(&managementv1.StartRecordingRequest{
		CampaignId: w.campA.ID.String(),
	}))
	if err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	got := resp.Msg.GetRecording()
	if got == nil {
		t.Fatal("StartRecording returned nil recording")
	}
	if got.GetId() != recID.String() || got.GetCampaignId() != w.campA.ID.String() ||
		got.GetVoiceSessionId() != w.mgr.current.ID.String() || got.GetStatus() != "recording" ||
		got.GetContentType() != "audio/ogg" || got.GetEndedAt() != nil ||
		!got.GetStartedAt().AsTime().Equal(now) || !got.GetExpiresAt().AsTime().Equal(expires) ||
		!got.GetCreatedAt().AsTime().Equal(now) {
		t.Fatalf("unexpected recording wire payload: %+v", got)
	}
	if w.ctl.startCalls != 1 || w.ctl.startTenants[0] != w.tenant {
		t.Fatalf("StartRecording control calls = %d tenants=%v, want 1 [%s]", w.ctl.startCalls, w.ctl.startTenants, w.tenant)
	}
}

func TestStartRecording_ErrorMappings(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		err        error
		wantCode   connect.Code
		wantReason string
	}{
		{"already_active_recording_sentinel", recording.ErrAlreadyActive, connect.CodeAlreadyExists, "recording_already_active"},
		{"already_active_storage_sentinel", storage.ErrRecordingActive, connect.CodeAlreadyExists, "recording_already_active"},
		{"codec_unavailable", recording.ErrCodecUnavailable, connect.CodeFailedPrecondition, "recording_unavailable"},
		{"quota_exceeded_sentinel", recording.ErrQuotaExceeded, connect.CodeResourceExhausted, "recording_quota_exceeded"},
		{"quota_exceeded_limits_error", &limits.ExceededError{Resource: limits.MaxBlobBytes, Limit: 100, Used: 100}, connect.CodeResourceExhausted, "recording_quota_exceeded"},
		{"control_pending", session.ErrControlPending, connect.CodeUnavailable, "control_pending"},
		{"no_active_session", session.ErrNoActiveSession, connect.CodeFailedPrecondition, "no_active_session"},
		{"split_mode", session.ErrSplitMode, connect.CodeFailedPrecondition, ""},
		{"unexpected_internal", errors.New("boom secret detail"), connect.CodeInternal, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newRecordingWorld(t)
			w.ctl.startErr = tc.err
			_, err := w.clientGM.StartRecording(context.Background(), connect.NewRequest(&managementv1.StartRecordingRequest{}))
			if got := connect.CodeOf(err); got != tc.wantCode {
				t.Fatalf("code = %v, want %v (err=%v)", got, tc.wantCode, err)
			}
			if got := errorReason(err); got != tc.wantReason {
				t.Fatalf("reason = %q, want %q (err=%v)", got, tc.wantReason, err)
			}
		})
	}
}

func TestStartAndStopRecording_ScopeMismatchRefused(t *testing.T) {
	t.Parallel()
	w := newRecordingWorld(t)

	// Session is live on campA; requesting campB must refuse without hitting ctl.
	_, err := w.clientGM.StartRecording(context.Background(), connect.NewRequest(&managementv1.StartRecordingRequest{
		CampaignId: w.campB.ID.String(),
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "no_active_session" {
		t.Fatalf("StartRecording scope mismatch = %v (reason %q), want FailedPrecondition/no_active_session", err, errorReason(err))
	}
	_, err = w.clientGM.StopRecording(context.Background(), connect.NewRequest(&managementv1.StopRecordingRequest{
		CampaignId: w.campB.ID.String(),
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "no_active_session" {
		t.Fatalf("StopRecording scope mismatch = %v (reason %q), want FailedPrecondition/no_active_session", err, errorReason(err))
	}
	if w.ctl.startCalls != 0 || w.ctl.stopCalls != 0 {
		t.Fatalf("control was called on scope mismatch: start=%d stop=%d", w.ctl.startCalls, w.ctl.stopCalls)
	}
}

func TestStopRecording_HappyPathAndErrorMappings(t *testing.T) {
	t.Parallel()
	w := newRecordingWorld(t)
	started := time.Date(2026, 8, 1, 18, 5, 0, 0, time.UTC)
	ended := started.Add(45 * time.Minute)
	expires := ended.Add(7 * 24 * time.Hour)
	recID := uuid.New()
	w.ctl.stopRec = storage.VoiceSessionRecording{
		ID:             recID,
		TenantID:       w.tenant,
		CampaignID:     w.campA.ID,
		VoiceSessionID: w.mgr.current.ID,
		Status:         storage.RecordingStatusReady,
		StartedAt:      started,
		EndedAt:        &ended,
		DurationMs:     int64((45 * time.Minute) / time.Millisecond),
		SizeBytes:      10_485_760,
		ContentType:    "audio/ogg",
		LastError:      "recording stopped: storage quota reached",
		ExpiresAt:      expires,
		CreatedAt:      started,
	}

	resp, err := w.clientGM.StopRecording(context.Background(), connect.NewRequest(&managementv1.StopRecordingRequest{
		CampaignId: w.campA.ID.String(),
	}))
	if err != nil {
		t.Fatalf("StopRecording: %v", err)
	}
	got := resp.Msg.GetRecording()
	if got.GetId() != recID.String() || got.GetStatus() != "ready" ||
		got.GetDurationMs() != 2_700_000 || got.GetSizeBytes() != 10_485_760 ||
		got.GetLastError() != "recording stopped: storage quota reached" ||
		got.GetEndedAt() == nil || !got.GetEndedAt().AsTime().Equal(ended) {
		t.Fatalf("StopRecording wire payload mismatch: %+v", got)
	}

	cases := []struct {
		name       string
		err        error
		wantCode   connect.Code
		wantReason string
	}{
		{"not_active", recording.ErrNotActive, connect.CodeFailedPrecondition, "no_active_recording"},
		{"control_pending", session.ErrControlPending, connect.CodeUnavailable, "control_pending"},
		{"no_active_session", session.ErrNoActiveSession, connect.CodeFailedPrecondition, "no_active_session"},
		{"codec_unavailable", recording.ErrCodecUnavailable, connect.CodeFailedPrecondition, "recording_unavailable"},
		{"quota_exceeded", recording.ErrQuotaExceeded, connect.CodeResourceExhausted, "recording_quota_exceeded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w2 := newRecordingWorld(t)
			w2.ctl.stopErr = tc.err
			_, err := w2.clientGM.StopRecording(context.Background(), connect.NewRequest(&managementv1.StopRecordingRequest{}))
			if connect.CodeOf(err) != tc.wantCode || errorReason(err) != tc.wantReason {
				t.Fatalf("StopRecording(%s) = %v (reason %q), want %v/%q", tc.name, err, errorReason(err), tc.wantCode, tc.wantReason)
			}
		})
	}
}

func TestListRecordings_FiltersExpiredAndSessionFilter(t *testing.T) {
	t.Parallel()
	w := newRecordingWorld(t)
	now := time.Now().UTC()
	future := now.Add(24 * time.Hour)
	past := now.Add(-time.Minute)
	ended := now.Add(-2 * time.Minute)
	sessionID := uuid.New()

	activeRec := storage.VoiceSessionRecording{
		ID: uuid.New(), TenantID: w.tenant, CampaignID: w.campB.ID, VoiceSessionID: sessionID,
		Status: storage.RecordingStatusRecording, StartedAt: now, ExpiresAt: past, CreatedAt: now,
	}
	readyRec := storage.VoiceSessionRecording{
		ID: uuid.New(), TenantID: w.tenant, CampaignID: w.campB.ID, VoiceSessionID: sessionID,
		Status: storage.RecordingStatusReady, StartedAt: now.Add(-time.Hour), EndedAt: &ended,
		DurationMs: 60_000, SizeBytes: 240_000, ContentType: "audio/ogg", ExpiresAt: future, CreatedAt: now.Add(-time.Hour),
	}
	failedRec := storage.VoiceSessionRecording{
		ID: uuid.New(), TenantID: w.tenant, CampaignID: w.campB.ID, VoiceSessionID: sessionID,
		Status: storage.RecordingStatusFailed, StartedAt: now.Add(-2 * time.Hour), EndedAt: &ended,
		LastError: "recording stopped: storage quota reached", ExpiresAt: future, CreatedAt: now.Add(-2 * time.Hour),
	}
	expiredReady := storage.VoiceSessionRecording{
		ID: uuid.New(), TenantID: w.tenant, CampaignID: w.campB.ID, VoiceSessionID: sessionID,
		Status: storage.RecordingStatusReady, StartedAt: now.Add(-8 * 24 * time.Hour), EndedAt: &ended,
		ExpiresAt: past, CreatedAt: now.Add(-8 * 24 * time.Hour),
	}
	expiredFailed := storage.VoiceSessionRecording{
		ID: uuid.New(), TenantID: w.tenant, CampaignID: w.campB.ID, VoiceSessionID: sessionID,
		Status: storage.RecordingStatusFailed, StartedAt: now.Add(-9 * 24 * time.Hour), EndedAt: &ended,
		ExpiresAt: past, CreatedAt: now.Add(-9 * 24 * time.Hour),
	}
	w.rstore.listRows = []storage.VoiceSessionRecording{activeRec, readyRec, failedRec, expiredReady, expiredFailed}

	// Explicit Campaign Scope B beats live session A; optional voice_session_id forwarded.
	resp, err := w.clientGM.ListRecordings(context.Background(), connect.NewRequest(&managementv1.ListRecordingsRequest{
		CampaignId:     w.campB.ID.String(),
		VoiceSessionId: sessionID.String(),
	}))
	if err != nil {
		t.Fatalf("ListRecordings: %v", err)
	}
	if w.rstore.listTenant != w.tenant || w.rstore.listCampaign != w.campB.ID {
		t.Fatalf("ListCampaignRecordings args = tenant %s campaign %s, want %s / %s",
			w.rstore.listTenant, w.rstore.listCampaign, w.tenant, w.campB.ID)
	}
	if w.rstore.listSessionPtr == nil || *w.rstore.listSessionPtr != sessionID {
		t.Fatalf("ListCampaignRecordings voiceSessionID = %v, want %s", w.rstore.listSessionPtr, sessionID)
	}
	got := resp.Msg.GetRecordings()
	if len(got) != 3 {
		t.Fatalf("ListRecordings returned %d rows, want 3 (active + non-expired ready + non-expired failed): %+v", len(got), got)
	}
	if got[0].GetId() != activeRec.ID.String() || got[1].GetId() != readyRec.ID.String() ||
		got[2].GetId() != failedRec.ID.String() || got[2].GetLastError() != failedRec.LastError {
		t.Fatalf("unexpected recordings order/fields: %+v", got)
	}

	// Invalid voice_session_id → CodeInvalidArgument.
	for _, bad := range []string{"not-a-uuid", uuid.Nil.String()} {
		_, err := w.clientGM.ListRecordings(context.Background(), connect.NewRequest(&managementv1.ListRecordingsRequest{
			VoiceSessionId: bad,
		}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("ListRecordings(voice_session_id=%q) = %v, want CodeInvalidArgument", bad, err)
		}
	}

	// Empty voice_session_id passes nil pointer.
	if _, err := w.clientGM.ListRecordings(context.Background(), connect.NewRequest(&managementv1.ListRecordingsRequest{})); err != nil {
		t.Fatalf("ListRecordings(empty filter): %v", err)
	}
	if w.rstore.listSessionPtr != nil {
		t.Fatalf("empty voice_session_id passed %v, want nil", w.rstore.listSessionPtr)
	}
}

func TestDeleteRecording_HappyPathCancelImmuneAndBestEffortBlobDrop(t *testing.T) {
	t.Parallel()
	w := newRecordingWorld(t)
	recID := uuid.New()
	w.rstore.takeKeys = []string{"t/tenant/recording/r1/chunk-000000.ogg", "t/tenant/recording/r1/chunk-000001.ogg"}
	w.blobs.deleteErrs["t/tenant/recording/r1/chunk-000000.ogg"] = errors.New("transient blob error")

	// Cancel the caller context right inside TakeRecording's aftermath (before blob
	// deletes finish) to verify the 30s cancel-immune context is used.
	callCtx, cancel := context.WithCancel(auth.WithTenant(context.Background(), w.tenant))
	callCtx = auth.WithUser(callCtx, storage.User{ID: uuid.New(), DiscordUserID: "42"})
	callCtx = auth.WithCampaignScope(callCtx, auth.NewCampaignScope(w.campB.ID))
	w.blobs.onDelete = func(_ context.Context, _ string) {
		cancel()
	}

	if _, err := w.srv.DeleteRecording(callCtx, connect.NewRequest(&managementv1.DeleteRecordingRequest{
		Id:         recID.String(),
		CampaignId: w.campB.ID.String(),
	})); err != nil {
		t.Fatalf("DeleteRecording: %v", err)
	}

	if w.rstore.takeCalls != 1 || w.rstore.takeTenant != w.tenant || w.rstore.takeCampaign != w.campB.ID || w.rstore.takeID != recID {
		t.Fatalf("TakeRecording args = (%s, %s, %s) calls=%d, want (%s, %s, %s)",
			w.rstore.takeTenant, w.rstore.takeCampaign, w.rstore.takeID, w.rstore.takeCalls,
			w.tenant, w.campB.ID, recID)
	}
	if !slices.Equal(w.blobs.deleted, w.rstore.takeKeys) {
		t.Fatalf("deleted blobs = %v, want %v", w.blobs.deleted, w.rstore.takeKeys)
	}
	for i, live := range w.blobs.sawLiveCtx {
		if !live {
			t.Errorf("blob delete %d saw cancelled ctx; want cancel-immune ctx", i)
		}
		if !w.blobs.sawDeadlines[i] {
			t.Errorf("blob delete %d had no timeout deadline", i)
		}
	}
}

func TestDeleteRecording_ErrorsAndValidation(t *testing.T) {
	t.Parallel()

	t.Run("invalid_id", func(t *testing.T) {
		t.Parallel()
		w := newRecordingWorld(t)
		for _, bad := range []string{"", "bad-id", uuid.Nil.String()} {
			_, err := w.clientGM.DeleteRecording(context.Background(), connect.NewRequest(&managementv1.DeleteRecordingRequest{Id: bad}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("DeleteRecording(id=%q) = %v, want InvalidArgument", bad, err)
			}
		}
	})

	t.Run("not_found", func(t *testing.T) {
		t.Parallel()
		w := newRecordingWorld(t)
		w.rstore.takeErr = storage.ErrNotFound
		_, err := w.clientGM.DeleteRecording(context.Background(), connect.NewRequest(&managementv1.DeleteRecordingRequest{Id: uuid.NewString()}))
		if connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("DeleteRecording(not found) = %v, want NotFound", err)
		}
	})

	t.Run("active_recording_refused", func(t *testing.T) {
		t.Parallel()
		w := newRecordingWorld(t)
		w.rstore.takeErr = storage.ErrRecordingActive
		_, err := w.clientGM.DeleteRecording(context.Background(), connect.NewRequest(&managementv1.DeleteRecordingRequest{Id: uuid.NewString()}))
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "recording_already_active" {
			t.Fatalf("DeleteRecording(active) = %v (reason %q), want FailedPrecondition/recording_already_active", err, errorReason(err))
		}
	})

	t.Run("archived_campaign_scope_refused", func(t *testing.T) {
		t.Parallel()
		w := newRecordingWorld(t)
		now := time.Now().UTC()
		w.campB.ArchivedAt = &now
		w.sstore.byID[w.campB.ID] = w.campB
		_, err := w.clientGM.DeleteRecording(context.Background(), connect.NewRequest(&managementv1.DeleteRecordingRequest{
			Id:         uuid.NewString(),
			CampaignId: w.campB.ID.String(),
		}))
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "campaign_archived" {
			t.Fatalf("DeleteRecording(archived) = %v (reason %q), want FailedPrecondition/campaign_archived", err, errorReason(err))
		}
		if w.rstore.takeCalls != 0 {
			t.Fatal("TakeRecording should not be called for archived campaign")
		}
	})
}

func TestRecordingRPCs_GMOnlyDefenseInDepthAndUnwired(t *testing.T) {
	t.Parallel()
	w := newRecordingWorld(t)
	guestCtx := asGuest(w.tenant, w.campA.ID, auth.RightTranscriptsRead, auth.RightHighlightsRead)

	if _, err := w.srv.StartRecording(guestCtx, connect.NewRequest(&managementv1.StartRecordingRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("guest StartRecording = %v, want PermissionDenied", err)
	}
	if _, err := w.srv.StopRecording(guestCtx, connect.NewRequest(&managementv1.StopRecordingRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("guest StopRecording = %v, want PermissionDenied", err)
	}
	if _, err := w.srv.ListRecordings(guestCtx, connect.NewRequest(&managementv1.ListRecordingsRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("guest ListRecordings = %v, want PermissionDenied", err)
	}
	if _, err := w.srv.DeleteRecording(guestCtx, connect.NewRequest(&managementv1.DeleteRecordingRequest{Id: uuid.NewString()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("guest DeleteRecording = %v, want PermissionDenied", err)
	}
	if w.ctl.startCalls != 0 || w.ctl.stopCalls != 0 || w.rstore.listCalls != 0 || w.rstore.takeCalls != 0 {
		t.Fatalf("guest calls reached backends: start=%d stop=%d list=%d take=%d",
			w.ctl.startCalls, w.ctl.stopCalls, w.rstore.listCalls, w.rstore.takeCalls)
	}

	// Unwired server answers CodeUnimplemented for GM calls.
	unwired := rpc.NewSessionServer(w.mgr, w.sstore, nil, nil)
	gmCtx := asGM(w.tenant)
	if _, err := unwired.StartRecording(gmCtx, connect.NewRequest(&managementv1.StartRecordingRequest{})); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("unwired StartRecording = %v, want Unimplemented", err)
	}
	if _, err := unwired.StopRecording(gmCtx, connect.NewRequest(&managementv1.StopRecordingRequest{})); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("unwired StopRecording = %v, want Unimplemented", err)
	}
	if _, err := unwired.ListRecordings(gmCtx, connect.NewRequest(&managementv1.ListRecordingsRequest{})); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("unwired ListRecordings = %v, want Unimplemented", err)
	}
	if _, err := unwired.DeleteRecording(gmCtx, connect.NewRequest(&managementv1.DeleteRecordingRequest{Id: uuid.NewString()})); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("unwired DeleteRecording = %v, want Unimplemented", err)
	}
}

func TestRecordingRPCs_CSRFGuardsMutationsNotList(t *testing.T) {
	t.Parallel()
	w := newRecordingWorld(t)
	mux := http.NewServeMux()
	mux.Handle(w.srv.Handler(connect.WithInterceptors(auth.NewCSRFInterceptor())))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
	ctx := context.Background()

	if _, err := client.StartRecording(ctx, connect.NewRequest(&managementv1.StartRecordingRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("StartRecording without CSRF = %v, want PermissionDenied", err)
	}
	if _, err := client.StopRecording(ctx, connect.NewRequest(&managementv1.StopRecordingRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("StopRecording without CSRF = %v, want PermissionDenied", err)
	}
	if _, err := client.DeleteRecording(ctx, connect.NewRequest(&managementv1.DeleteRecordingRequest{Id: uuid.NewString()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("DeleteRecording without CSRF = %v, want PermissionDenied", err)
	}
	// ListRecordings is NO_SIDE_EFFECTS so CSRF exempt (reaches tenant check -> Unauthenticated, NOT PermissionDenied).
	if _, err := client.ListRecordings(ctx, connect.NewRequest(&managementv1.ListRecordingsRequest{})); connect.CodeOf(err) == connect.CodePermissionDenied {
		t.Error("ListRecordings must be CSRF-exempt (NO_SIDE_EFFECTS)")
	}
}

func TestGetSession_ActiveRecordingGMOnlyAndScoped(t *testing.T) {
	t.Parallel()
	w := newRecordingWorld(t)
	recID := uuid.New()
	started := time.Date(2026, 8, 1, 18, 12, 0, 0, time.UTC)
	w.rstore.activeRec[w.mgr.current.ID] = storage.VoiceSessionRecording{
		ID:             recID,
		TenantID:       w.tenant,
		CampaignID:     w.campA.ID,
		VoiceSessionID: w.mgr.current.ID,
		Status:         storage.RecordingStatusRecording,
		StartedAt:      started,
	}

	// GM viewing live campaign A sees active_recording.
	resp, err := w.clientGM.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{
		CampaignId: w.campA.ID.String(),
	}))
	if err != nil {
		t.Fatalf("GetSession(GM, campA): %v", err)
	}
	ar := resp.Msg.GetActiveRecording()
	if ar == nil || ar.GetId() != recID.String() || !ar.GetStartedAt().AsTime().Equal(started) {
		t.Fatalf("GetSession active_recording = %+v, want id=%s started=%v", ar, recID, started)
	}

	// GM viewing campaign B while A is live gets idle and NO active_recording.
	otherResp, err := w.clientGM.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{
		CampaignId: w.campB.ID.String(),
	}))
	if err != nil {
		t.Fatalf("GetSession(GM, campB): %v", err)
	}
	if otherResp.Msg.GetActive() || otherResp.Msg.GetActiveRecording() != nil {
		t.Fatalf("GetSession(campB) = active:%v active_recording:%+v, want idle/nil",
			otherResp.Msg.GetActive(), otherResp.Msg.GetActiveRecording())
	}

	// Campaign Guest on the SAME live campaign A MUST NEVER see active_recording.
	guestCtx := asGuest(w.tenant, w.campA.ID, auth.RightTranscriptsRead)
	guestResp, err := w.srv.GetSession(guestCtx, connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil {
		t.Fatalf("GetSession(guest): %v", err)
	}
	if !guestResp.Msg.GetActive() {
		t.Fatal("guest GetSession expected active=true for guest's own live campaign")
	}
	if guestResp.Msg.GetActiveRecording() != nil {
		t.Fatalf("guest GetSession leaked active_recording: %+v", guestResp.Msg.GetActiveRecording())
	}

	// Store failure while reading active_recording must degrade to nil (not fail GetSession).
	w.rstore.activeErr = errors.New("db blip")
	degraded, err := w.clientGM.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil {
		t.Fatalf("GetSession(store error): %v", err)
	}
	if !degraded.Msg.GetActive() || degraded.Msg.GetActiveRecording() != nil {
		t.Fatalf("degraded GetSession = active:%v active_recording:%+v, want active/nil",
			degraded.Msg.GetActive(), degraded.Msg.GetActiveRecording())
	}
}

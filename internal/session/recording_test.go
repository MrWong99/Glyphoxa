package session_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/presence"
	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// Compile-time assertions that both *session.Manager and *session.IntentControl
// satisfy presence.RecordControl (ADR-0081).
var (
	_ presence.RecordControl = (*session.Manager)(nil)
	_ presence.RecordControl = (*session.IntentControl)(nil)
)

// fakeRecStore implements session.RecordingStore and session.IntentRecordingReader.
type fakeRecStore struct {
	mu         sync.Mutex
	recordings map[uuid.UUID]storage.VoiceSessionRecording
	chunks     map[uuid.UUID][]storage.RecordingChunk
	activeByVS map[uuid.UUID]uuid.UUID
	consent    map[uuid.UUID][]string
}

func newFakeRecStore() *fakeRecStore {
	return &fakeRecStore{
		recordings: make(map[uuid.UUID]storage.VoiceSessionRecording),
		chunks:     make(map[uuid.UUID][]storage.RecordingChunk),
		activeByVS: make(map[uuid.UUID]uuid.UUID),
		consent:    make(map[uuid.UUID][]string),
	}
}

func (s *fakeRecStore) setConsent(campaignID uuid.UUID, ids ...string) {
	s.mu.Lock()
	s.consent[campaignID] = append([]string(nil), ids...)
	s.mu.Unlock()
}

func (s *fakeRecStore) ListTapeConsent(_ context.Context, campaignID uuid.UUID) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.consent[campaignID]...), nil
}

func (s *fakeRecStore) CreateVoiceSessionRecording(_ context.Context, r storage.VoiceSessionRecording) (storage.VoiceSessionRecording, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.activeByVS[r.VoiceSessionID]; exists {
		return storage.VoiceSessionRecording{}, storage.ErrRecordingActive
	}
	if r.ID == uuid.Nil {
		r.ID = uuid.New()
	}
	if r.Status == "" {
		r.Status = storage.RecordingStatusRecording
	}
	if r.ContentType == "" {
		r.ContentType = "audio/ogg"
	}
	if r.SpeakerIDs == nil {
		r.SpeakerIDs = []string{}
	}
	r.CreatedAt = r.StartedAt
	s.recordings[r.ID] = r
	s.activeByVS[r.VoiceSessionID] = r.ID
	return r, nil
}

func (s *fakeRecStore) AppendRecordingChunk(_ context.Context, c storage.RecordingChunk, nextPageSeq int, durationMs int64, speakerIDs []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.recordings[c.RecordingID]
	if !ok {
		return storage.ErrNotFound
	}
	s.chunks[c.RecordingID] = append(s.chunks[c.RecordingID], c)
	r.SizeBytes += c.SizeBytes
	r.ChunkCount++
	r.OggNextPageSeq = nextPageSeq
	if durationMs > r.DurationMs {
		r.DurationMs = durationMs
	}
	if speakerIDs != nil {
		r.SpeakerIDs = append([]string(nil), speakerIDs...)
	}
	s.recordings[c.RecordingID] = r
	return nil
}

func (s *fakeRecStore) FinalizeVoiceSessionRecording(_ context.Context, id uuid.UUID, endedAt time.Time, durationMs int64, speakerIDs []string, lastError string, expiresAt time.Time) (storage.VoiceSessionRecording, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.recordings[id]
	if !ok || r.Status != storage.RecordingStatusRecording {
		return storage.VoiceSessionRecording{}, storage.ErrNotFound
	}
	r.Status = storage.RecordingStatusReady
	t := endedAt
	r.EndedAt = &t
	if durationMs > r.DurationMs {
		r.DurationMs = durationMs
	}
	if speakerIDs != nil {
		r.SpeakerIDs = append([]string(nil), speakerIDs...)
	}
	r.LastError = lastError
	r.ExpiresAt = expiresAt
	s.recordings[id] = r
	delete(s.activeByVS, r.VoiceSessionID)
	return r, nil
}

func (s *fakeRecStore) FailVoiceSessionRecording(_ context.Context, id uuid.UUID, endedAt time.Time, lastError string, expiresAt time.Time) (storage.VoiceSessionRecording, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.recordings[id]
	if !ok || r.Status != storage.RecordingStatusRecording {
		return storage.VoiceSessionRecording{}, storage.ErrNotFound
	}
	r.Status = storage.RecordingStatusFailed
	t := endedAt
	r.EndedAt = &t
	r.LastError = lastError
	r.ExpiresAt = expiresAt
	s.recordings[id] = r
	delete(s.activeByVS, r.VoiceSessionID)
	return r, nil
}

func (s *fakeRecStore) GetRecording(_ context.Context, tenantID, id uuid.UUID) (storage.VoiceSessionRecording, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.recordings[id]
	if !ok || r.TenantID != tenantID {
		return storage.VoiceSessionRecording{}, storage.ErrNotFound
	}
	return r, nil
}

func (s *fakeRecStore) GetActiveRecordingForSession(_ context.Context, voiceSessionID uuid.UUID) (storage.VoiceSessionRecording, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.activeByVS[voiceSessionID]
	if !ok {
		return storage.VoiceSessionRecording{}, storage.ErrNotFound
	}
	r, ok := s.recordings[id]
	if !ok || r.Status != storage.RecordingStatusRecording {
		return storage.VoiceSessionRecording{}, storage.ErrNotFound
	}
	return r, nil
}

// memBlobStore is a minimal in-memory blob.Store with optional quota failure injection.
type memBlobStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	putErr  error
}

func newMemBlobStore() *memBlobStore {
	return &memBlobStore{objects: make(map[string][]byte)}
}

func (b *memBlobStore) Put(_ context.Context, key, _ string, r io.Reader, _ int64) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.putErr != nil {
		return b.putErr
	}
	b.objects[key] = append([]byte(nil), data...)
	return nil
}

func (b *memBlobStore) Get(_ context.Context, key string) (io.ReadCloser, blob.Meta, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, ok := b.objects[key]
	if !ok {
		return nil, blob.Meta{}, blob.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(data)), blob.Meta{Size: int64(len(data))}, nil
}

func (b *memBlobStore) Delete(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objects, key)
	return nil
}

func (b *memBlobStore) List(_ context.Context, prefix string) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for k := range b.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out, nil
}

// stubDecoder / stubEncoder let session recording tests run under plain `go test`
// without CGO libopus.
type stubDecoder struct{}

func (stubDecoder) Decode(_ []byte) ([]int16, error) {
	pcm := make([]int16, recording.OpusFrameSamples)
	for i := range pcm {
		pcm[i] = 100
	}
	return pcm, nil
}

type stubEncoder struct{}

func (stubEncoder) Encode(_ []int16) ([]byte, error) {
	return []byte{0xAA, 0xBB, 0xCC, 0xDD}, nil
}

func (stubEncoder) Lookahead() int { return 312 }

func testRecorderOptions() []recording.RecorderOption {
	return []recording.RecorderOption{
		recording.WithDecoderFactory(func() (recording.Decoder, error) { return stubDecoder{}, nil }),
		recording.WithEncoderFactory(func() (recording.Encoder, error) { return stubEncoder{}, nil }),
		recording.WithSegmentTick(10 * time.Millisecond),
		recording.WithJitterLag(0),
	}
}

func TestControlFailCode_RecordingErrorsRoundTrip(t *testing.T) {
	cases := map[string]error{
		"recording_already_active": recording.ErrAlreadyActive,
		"no_active_recording":      recording.ErrNotActive,
		"recording_unavailable":    recording.ErrCodecUnavailable,
		"recording_quota_exceeded": recording.ErrQuotaExceeded,
	}
	for code, want := range cases {
		encoded := session.EncodeControlFailure(want)
		if !strings.HasPrefix(encoded, "code="+code+":") {
			t.Errorf("EncodeControlFailure(%v) = %q, want prefix code=%s:", want, encoded, code)
		}
		got, ok := session.DecodeControlFailure(encoded)
		if !ok || !errors.Is(got, want) {
			t.Errorf("DecodeControlFailure(%q) = (%v, %v), want (%v, true)", encoded, got, ok, want)
		}
	}
}

func TestManagerRecording_LifecycleConsentDisclosureAndEvents(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	recStore := newFakeRecStore()
	blobs := newMemBlobStore()
	bus := voiceevent.NewBus()

	var (
		mu              sync.Mutex
		recEvents       []voiceevent.RecordingStateChanged
		disclosureCalls int
		disclosureHasDL bool
		disclosureRem   time.Duration
		capturedRec     *recording.Recorder
	)
	unsub := voiceevent.On(bus, func(e voiceevent.RecordingStateChanged) {
		mu.Lock()
		recEvents = append(recEvents, e)
		mu.Unlock()
	})
	defer unsub()

	ready := make(chan struct{})
	runner := func(rctx context.Context, cfg wirenpc.Config) error {
		mu.Lock()
		capturedRec = cfg.Recorder
		mu.Unlock()
		if cfg.OnRecordingDisclosure != nil {
			cfg.OnRecordingDisclosure(func(dctx context.Context) error {
				mu.Lock()
				disclosureCalls++
				if dl, ok := dctx.Deadline(); ok {
					disclosureHasDL = true
					disclosureRem = time.Until(dl)
				}
				mu.Unlock()
				return nil
			})
			defer cfg.OnRecordingDisclosure(nil)
		}
		close(ready)
		<-rctx.Done()
		return nil
	}

	ttl := 48 * time.Hour
	mgr := session.NewManager(store, runner, wirenpc.Config{Token: "test-token", Bus: bus}, nil,
		slog.New(slog.DiscardHandler), true, session.Deps{
			BlobStore:       blobs,
			RecordingStore:  recStore,
			RecordingTTL:    ttl,
			RecorderOptions: testRecorderOptions(),
		})
	t.Cleanup(mgr.Shutdown)

	// Idle session -> ErrNoActiveSession / inactive.
	tenantID, campaignID := uuid.New(), uuid.New()
	if _, err := mgr.StartRecording(ctx, tenantID); !errors.Is(err, session.ErrNoActiveSession) {
		t.Fatalf("StartRecording idle = %v, want ErrNoActiveSession", err)
	}
	if _, err := mgr.StopRecording(ctx, tenantID); !errors.Is(err, session.ErrNoActiveSession) {
		t.Fatalf("StopRecording idle = %v, want ErrNoActiveSession", err)
	}
	if _, active, err := mgr.ActiveRecording(ctx, tenantID); err != nil || active {
		t.Fatalf("ActiveRecording idle = (%v, %v), want (false, nil)", active, err)
	}

	// Start Voice Session and seed consent before starting recording.
	recStore.setConsent(campaignID, "player-consented")
	vs, err := mgr.Start(ctx, tenantID, campaignID, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-ready

	// Stop when not recording -> ErrNotActive.
	if _, err := mgr.StopRecording(ctx, tenantID); !errors.Is(err, recording.ErrNotActive) {
		t.Fatalf("StopRecording before start = %v, want ErrNotActive", err)
	}

	// StartRecording: seeds consent, triggers disclosure once with bounded <=2.5s timeout, emits Active:true.
	started, err := mgr.StartRecording(ctx, tenantID)
	if err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	if started.Status != storage.RecordingStatusRecording || started.VoiceSessionID != vs.ID {
		t.Fatalf("started = %+v, want status=recording for session %s", started, vs.ID)
	}
	if gotTTL := started.ExpiresAt.Sub(started.StartedAt); gotTTL != ttl {
		t.Errorf("TTL = %s, want %s", gotTTL, ttl)
	}

	mu.Lock()
	if disclosureCalls != 1 || !disclosureHasDL || disclosureRem > 2500*time.Millisecond {
		t.Errorf("disclosure calls=%d hasDL=%v rem=%s, want 1 call bounded <= 2.5s", disclosureCalls, disclosureHasDL, disclosureRem)
	}
	rec := capturedRec
	mu.Unlock()

	// ActiveRecording reports the active recording.
	activeRec, isActive, err := mgr.ActiveRecording(ctx, tenantID)
	if err != nil || !isActive || activeRec.ID != started.ID {
		t.Fatalf("ActiveRecording = (%+v, %v, %v), want id=%s active=true", activeRec, isActive, err, started.ID)
	}

	// Duplicate StartRecording -> ErrAlreadyActive (no duplicate disclosure).
	if _, err := mgr.StartRecording(ctx, tenantID); !errors.Is(err, recording.ErrAlreadyActive) {
		t.Fatalf("duplicate StartRecording = %v, want ErrAlreadyActive", err)
	}

	// Feed both consented and unconsented inbound audio + agent audio.
	now := time.Now()
	rec.AppendInbound("player-unconsented", []byte{0x01, 0x02}, now)
	rec.AppendInbound("player-consented", []byte{0x03, 0x04}, now)
	rec.AppendAgent([]byte{0x05, 0x06}, now)
	time.Sleep(35 * time.Millisecond)

	// StopRecording finalizes chunks and emits Active:false synchronously exactly once.
	stopped, err := mgr.StopRecording(ctx, tenantID)
	if err != nil {
		t.Fatalf("StopRecording: %v", err)
	}
	if stopped.Status != storage.RecordingStatusReady || stopped.ChunkCount < 1 {
		t.Fatalf("stopped = %+v, want ready with >=1 chunk", stopped)
	}
	for _, sp := range stopped.SpeakerIDs {
		if sp == "player-unconsented" {
			t.Fatalf("unconsented speaker appeared in SpeakerIDs: %v", stopped.SpeakerIDs)
		}
	}

	// Allow ownerLoop defer to run and confirm no duplicate Active:false event is published.
	time.Sleep(25 * time.Millisecond)
	mu.Lock()
	events := append([]voiceevent.RecordingStateChanged(nil), recEvents...)
	mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("RecordingStateChanged events = %d (%+v), want exactly 2 (start + stop)", len(events), events)
	}
	if !events[0].Active || events[0].RecordingID != started.ID.String() || events[0].SessionID != vs.ID.String() {
		t.Errorf("event[0] = %+v, want Active=true rec=%s session=%s", events[0], started.ID, vs.ID)
	}
	if events[1].Active || events[1].RecordingID != started.ID.String() || events[1].SessionID != vs.ID.String() {
		t.Errorf("event[1] = %+v, want Active=false rec=%s session=%s", events[1], started.ID, vs.ID)
	}

	// ActiveRecording is now false.
	if _, active, err := mgr.ActiveRecording(ctx, tenantID); err != nil || active {
		t.Fatalf("ActiveRecording after stop = (%v, %v), want (false, nil)", active, err)
	}

	// Starting a second recording in the same session does NOT re-post disclosure.
	if _, err := mgr.StartRecording(ctx, tenantID); err != nil {
		t.Fatalf("second StartRecording: %v", err)
	}
	mu.Lock()
	calls := disclosureCalls
	mu.Unlock()
	if calls != 1 {
		t.Errorf("disclosureCalls after second StartRecording = %d, want 1", calls)
	}
}

func TestManagerRecording_TapeArmedSkipsDuplicateDisclosure(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	recStore := newFakeRecStore()
	blobs := newMemBlobStore()

	var disclosureCalls atomic.Int32
	ready := make(chan struct{})
	runner := func(rctx context.Context, cfg wirenpc.Config) error {
		if cfg.OnConsentDisclosed != nil {
			cfg.OnConsentDisclosed() // simulates tape-armed session-start disclosure
		}
		if cfg.OnRecordingDisclosure != nil {
			cfg.OnRecordingDisclosure(func(context.Context) error {
				disclosureCalls.Add(1)
				return nil
			})
		}
		close(ready)
		<-rctx.Done()
		return nil
	}

	mgr := session.NewManager(store, runner, wirenpc.Config{Token: "test-token"}, nil,
		slog.New(slog.DiscardHandler), true, session.Deps{
			BlobStore:       blobs,
			RecordingStore:  recStore,
			RecorderOptions: testRecorderOptions(),
		})
	t.Cleanup(mgr.Shutdown)

	tenantID := uuid.New()
	if _, err := mgr.Start(ctx, tenantID, uuid.New(), ""); err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-ready

	if _, err := mgr.StartRecording(ctx, tenantID); err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	if got := disclosureCalls.Load(); got != 0 {
		t.Errorf("disclosureCalls = %d, want 0 when tape-armed disclosure already posted", got)
	}
}

func TestManagerRecording_DisclosureFailureDoesNotAbortCapture(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	recStore := newFakeRecStore()
	blobs := newMemBlobStore()

	ready := make(chan struct{})
	runner := func(rctx context.Context, cfg wirenpc.Config) error {
		if cfg.OnRecordingDisclosure != nil {
			cfg.OnRecordingDisclosure(func(context.Context) error {
				return errors.New("discord 403 missing permissions")
			})
		}
		close(ready)
		<-rctx.Done()
		return nil
	}

	mgr := session.NewManager(store, runner, wirenpc.Config{Token: "test-token"}, nil,
		slog.New(slog.DiscardHandler), true, session.Deps{
			BlobStore:       blobs,
			RecordingStore:  recStore,
			RecorderOptions: testRecorderOptions(),
		})
	t.Cleanup(mgr.Shutdown)

	tenantID := uuid.New()
	if _, err := mgr.Start(ctx, tenantID, uuid.New(), ""); err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-ready

	started, err := mgr.StartRecording(ctx, tenantID)
	if err != nil {
		t.Fatalf("StartRecording failed on disclosure error: %v", err)
	}
	stopped, err := mgr.StopRecording(ctx, tenantID)
	if err != nil {
		t.Fatalf("StopRecording: %v", err)
	}
	if stopped.ID != started.ID || stopped.Status != storage.RecordingStatusReady {
		t.Fatalf("stopped = %+v, want ready recording %s", stopped, started.ID)
	}
}

func TestManagerRecording_QuotaAutoStopEmitsStoppedEvent(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	recStore := newFakeRecStore()
	blobs := newMemBlobStore()
	blobs.putErr = &limits.ExceededError{Resource: limits.MaxBlobBytes, Limit: 1024, Used: 1024}
	bus := voiceevent.NewBus()

	stoppedCh := make(chan voiceevent.RecordingStateChanged, 2)
	unsub := voiceevent.On(bus, func(e voiceevent.RecordingStateChanged) {
		if !e.Active {
			stoppedCh <- e
		}
	})
	defer unsub()

	ready := make(chan struct{})
	runner := func(rctx context.Context, cfg wirenpc.Config) error {
		close(ready)
		<-rctx.Done()
		return nil
	}

	opts := append(testRecorderOptions(), recording.WithChunkMaxBytes(1)) // force immediate chunk flush
	mgr := session.NewManager(store, runner, wirenpc.Config{Token: "test-token", Bus: bus}, nil,
		slog.New(slog.DiscardHandler), true, session.Deps{
			BlobStore:       blobs,
			RecordingStore:  recStore,
			RecorderOptions: opts,
		})
	t.Cleanup(mgr.Shutdown)

	tenantID := uuid.New()
	if _, err := mgr.Start(ctx, tenantID, uuid.New(), ""); err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-ready

	started, err := mgr.StartRecording(ctx, tenantID)
	if err != nil {
		t.Fatalf("StartRecording: %v", err)
	}

	select {
	case ev := <-stoppedCh:
		if ev.RecordingID != started.ID.String() || ev.Active {
			t.Fatalf("quota auto-stop event = %+v, want Active=false rec=%s", ev, started.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RecordingStateChanged{Active: false} on quota auto-stop")
	}
}

func TestManagerRecording_RunLoopTeardownAutoFinalizes(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	recStore := newFakeRecStore()
	blobs := newMemBlobStore()

	ready := make(chan struct{})
	runner := func(rctx context.Context, cfg wirenpc.Config) error {
		close(ready)
		<-rctx.Done()
		return nil
	}

	mgr := session.NewManager(store, runner, wirenpc.Config{Token: "test-token"}, nil,
		slog.New(slog.DiscardHandler), true, session.Deps{
			BlobStore:       blobs,
			RecordingStore:  recStore,
			RecorderOptions: testRecorderOptions(),
		})
	t.Cleanup(mgr.Shutdown)

	tenantID := uuid.New()
	if _, err := mgr.Start(ctx, tenantID, uuid.New(), ""); err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-ready

	started, err := mgr.StartRecording(ctx, tenantID)
	if err != nil {
		t.Fatalf("StartRecording: %v", err)
	}

	// End the Voice Session directly WITHOUT calling StopRecording.
	if _, err := mgr.Stop(ctx, tenantID); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	got, err := recStore.GetRecording(ctx, tenantID, started.ID)
	if err != nil {
		t.Fatalf("GetRecording after session stop: %v", err)
	}
	if got.Status != storage.RecordingStatusReady || got.ChunkCount < 1 {
		t.Fatalf("recording after session teardown = %+v, want status=ready with >=1 chunk", got)
	}
}

func TestManagerRecording_DisabledWithoutBlobStore(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	mgr := session.NewManager(store, reRunnableRunner, wirenpc.Config{Token: "test-token"}, nil,
		slog.New(slog.DiscardHandler), true, session.Deps{})
	t.Cleanup(mgr.Shutdown)

	tenantID, _ := startMuteSession(t, mgr)
	if _, err := mgr.StartRecording(ctx, tenantID); !errors.Is(err, recording.ErrCodecUnavailable) {
		t.Fatalf("StartRecording without BlobStore = %v, want ErrCodecUnavailable", err)
	}
	if _, err := mgr.StopRecording(ctx, tenantID); !errors.Is(err, recording.ErrNotActive) {
		t.Fatalf("StopRecording without BlobStore = %v, want ErrNotActive", err)
	}
}

func TestSplitMode_RecordingControlRelayEndToEnd(t *testing.T) {
	ctx := context.Background()
	mstore := newFakeStore()
	recStore := newFakeRecStore()
	blobs := newMemBlobStore()

	mgr := session.NewManager(mstore, reRunnableRunner,
		wirenpc.Config{Token: "test-token", Bus: voiceevent.NewBus()}, nil,
		slog.New(slog.DiscardHandler), true, session.Deps{
			BlobStore:       blobs,
			RecordingStore:  recStore,
			RecorderOptions: testRecorderOptions(),
		})
	t.Cleanup(mgr.Shutdown)

	cstore := newFakeControlStore()
	loop := session.NewClaimLoop(cstore, mgr, "worker-rec", slog.New(slog.DiscardHandler),
		session.ClaimLoopConfig{Poll: time.Millisecond, Heartbeat: time.Millisecond, Expiry: 30 * time.Second})

	ic := session.NewIntentControl(cstore, slog.New(slog.DiscardHandler),
		session.IntentControlConfig{Poll: time.Millisecond, ControlBudget: 2 * time.Second})
	ic.SetRecordingReader(recStore)

	tenantID, campaignID := uuid.New(), uuid.New()
	intent := cstore.add(tenantID, campaignID)
	loop.TickForTest(ctx)
	waitFor(t, 2*time.Second, func() bool { return cstore.get(intent.ID).Status == storage.VoiceIntentLive })

	// No active recording before start.
	if _, active, err := ic.ActiveRecording(ctx, tenantID); err != nil || active {
		t.Fatalf("IntentControl.ActiveRecording before start = (%v, %v), want (false, nil)", active, err)
	}

	// Stop before start surfaces recording.ErrNotActive across the split relay.
	if _, err := ic.StopRecording(ctx, tenantID); !errors.Is(err, recording.ErrNotActive) {
		t.Fatalf("IntentControl.StopRecording before start = %v, want ErrNotActive", err)
	}

	// Start via IntentControl -> ClaimLoop -> Manager.StartRecording.
	started, err := ic.StartRecording(ctx, tenantID)
	if err != nil {
		t.Fatalf("IntentControl.StartRecording: %v", err)
	}
	if started.Status != storage.RecordingStatusRecording || started.TenantID != tenantID {
		t.Fatalf("relayed started recording = %+v, want recording for tenant %s", started, tenantID)
	}

	// ActiveRecording reads directly from durable store in split mode.
	activeRec, active, err := ic.ActiveRecording(ctx, tenantID)
	if err != nil || !active || activeRec.ID != started.ID {
		t.Fatalf("IntentControl.ActiveRecording = (%+v, %v, %v), want active id=%s", activeRec, active, err, started.ID)
	}

	// Duplicate start surfaces recording.ErrAlreadyActive across the split relay.
	if _, err := ic.StartRecording(ctx, tenantID); !errors.Is(err, recording.ErrAlreadyActive) {
		t.Fatalf("duplicate IntentControl.StartRecording = %v, want ErrAlreadyActive", err)
	}

	// Stop via IntentControl -> ClaimLoop (10s exec timeout) -> Manager.StopRecording.
	stopped, err := ic.StopRecording(ctx, tenantID)
	if err != nil {
		t.Fatalf("IntentControl.StopRecording: %v", err)
	}
	if stopped.ID != started.ID || stopped.Status != storage.RecordingStatusReady || stopped.ChunkCount < 1 {
		t.Fatalf("relayed stopped recording = %+v, want ready id=%s with >=1 chunk", stopped, started.ID)
	}

	// ActiveRecording is now false.
	if _, active, err := ic.ActiveRecording(ctx, tenantID); err != nil || active {
		t.Fatalf("IntentControl.ActiveRecording after stop = (%v, %v), want (false, nil)", active, err)
	}

	cstore.requestStop(intent.ID)
	loop.DrainForTest()
}

// orderingStore wraps fakeStore to record when CloseVoiceSession runs relative
// to FinalizeVoiceSessionRecording.
type orderingStore struct {
	*fakeStore
	onClose func()
}

func (o *orderingStore) CloseVoiceSession(ctx context.Context, id uuid.UUID, status storage.VoiceSessionStatus, lineCount int, endReason *string) (storage.VoiceSession, error) {
	if o.onClose != nil {
		o.onClose()
	}
	return o.fakeStore.CloseVoiceSession(ctx, id, status, lineCount, endReason)
}

func TestManagerRecording_FinalizeRunsBeforeCloseVoiceSession(t *testing.T) {
	ctx := context.Background()
	recStore := newFakeRecStore()
	blobs := newMemBlobStore()

	var recID uuid.UUID
	var statusAtClose string
	store := &orderingStore{
		fakeStore: newFakeStore(),
		onClose: func() {
			recStore.mu.Lock()
			if r, ok := recStore.recordings[recID]; ok {
				statusAtClose = r.Status
			}
			recStore.mu.Unlock()
		},
	}

	ready := make(chan struct{})
	runner := func(rctx context.Context, _ wirenpc.Config) error {
		close(ready)
		<-rctx.Done()
		return nil
	}

	mgr := session.NewManager(store, runner, wirenpc.Config{Token: "test-token"}, nil,
		slog.New(slog.DiscardHandler), true, session.Deps{
			BlobStore:       blobs,
			RecordingStore:  recStore,
			RecorderOptions: testRecorderOptions(),
		})
	t.Cleanup(mgr.Shutdown)

	tenantID := uuid.New()
	if _, err := mgr.Start(ctx, tenantID, uuid.New(), ""); err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-ready

	started, err := mgr.StartRecording(ctx, tenantID)
	if err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	recID = started.ID

	if _, err := mgr.Stop(ctx, tenantID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if statusAtClose != storage.RecordingStatusReady {
		t.Fatalf("recording status when CloseVoiceSession ran = %q, want ready (Finalize must run before CloseVoiceSession)", statusAtClose)
	}
}

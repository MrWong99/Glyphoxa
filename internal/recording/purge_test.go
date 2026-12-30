package recording

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type fakePurgeStore struct {
	mu               sync.Mutex
	orphans          []storage.OrphanedActiveRecording
	chunks           map[uuid.UUID][]storage.RecordingChunk
	finalized        map[uuid.UUID]storage.VoiceSessionRecording
	failed           map[uuid.UUID]storage.VoiceSessionRecording
	expiredKeys      []string
	expiredCount     int
	existingIDs      map[uuid.UUID]bool
	appendErr        error
	reconcileCalls   atomic.Int32
	takeExpiredCalls atomic.Int32
	existCalls       atomic.Int32
}

func newFakePurgeStore() *fakePurgeStore {
	return &fakePurgeStore{
		chunks:      make(map[uuid.UUID][]storage.RecordingChunk),
		finalized:   make(map[uuid.UUID]storage.VoiceSessionRecording),
		failed:      make(map[uuid.UUID]storage.VoiceSessionRecording),
		existingIDs: make(map[uuid.UUID]bool),
	}
}

func (s *fakePurgeStore) ListOrphanedActiveRecordings(_ context.Context) ([]storage.OrphanedActiveRecording, error) {
	s.reconcileCalls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]storage.OrphanedActiveRecording(nil), s.orphans...), nil
}

func (s *fakePurgeStore) ListRecordingChunks(_ context.Context, recordingID uuid.UUID) ([]storage.RecordingChunk, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]storage.RecordingChunk(nil), s.chunks[recordingID]...), nil
}

func (s *fakePurgeStore) AppendRecordingChunk(_ context.Context, c storage.RecordingChunk, _ int, _ int64, _ []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.appendErr != nil {
		return s.appendErr
	}
	s.chunks[c.RecordingID] = append(s.chunks[c.RecordingID], c)
	return nil
}

func (s *fakePurgeStore) FinalizeVoiceSessionRecording(_ context.Context, id uuid.UUID, endedAt time.Time, durationMs int64, _ []string, lastError string, expiresAt time.Time) (storage.VoiceSessionRecording, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := endedAt
	rec := storage.VoiceSessionRecording{
		ID:         id,
		Status:     storage.RecordingStatusReady,
		EndedAt:    &t,
		DurationMs: durationMs,
		LastError:  lastError,
		ExpiresAt:  expiresAt,
	}
	s.finalized[id] = rec
	return rec, nil
}

func (s *fakePurgeStore) FailVoiceSessionRecording(_ context.Context, id uuid.UUID, endedAt time.Time, lastError string, expiresAt time.Time) (storage.VoiceSessionRecording, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := endedAt
	rec := storage.VoiceSessionRecording{
		ID:        id,
		Status:    storage.RecordingStatusFailed,
		EndedAt:   &t,
		LastError: lastError,
		ExpiresAt: expiresAt,
	}
	s.failed[id] = rec
	return rec, nil
}

func (s *fakePurgeStore) TakeExpiredRecordings(_ context.Context, _ time.Time, _ int) ([]string, int, error) {
	s.takeExpiredCalls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := s.expiredKeys
	n := s.expiredCount
	s.expiredKeys = nil
	s.expiredCount = 0
	return keys, n, nil
}

func (s *fakePurgeStore) RecordingsExist(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	s.existCalls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		if s.existingIDs[id] {
			out[id] = true
		}
	}
	return out, nil
}

type purgeBlobStore struct {
	mu          sync.Mutex
	objects     map[string][]byte
	meta        map[string]blob.Meta
	deleted     []string
	deleteErr   map[string]error
	putErr      error
	deleteCtxOK bool
}

func newPurgeBlobStore() *purgeBlobStore {
	return &purgeBlobStore{
		objects:     make(map[string][]byte),
		meta:        make(map[string]blob.Meta),
		deleteErr:   make(map[string]error),
		deleteCtxOK: true,
	}
}

func (s *purgeBlobStore) Put(_ context.Context, key, contentType string, r io.Reader, size int64) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.putErr != nil {
		return s.putErr
	}
	s.objects[key] = data
	s.meta[key] = blob.Meta{ContentType: contentType, Size: size, CreatedAt: time.Now()}
	return nil
}

func (s *purgeBlobStore) Get(_ context.Context, key string) (io.ReadCloser, blob.Meta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[key]
	if !ok {
		return nil, blob.Meta{}, blob.ErrNotFound
	}
	return blob.NewReader(append([]byte(nil), data...)), s.meta[key], nil
}

func (s *purgeBlobStore) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		s.deleteCtxOK = false
		return ctx.Err()
	}
	if err, ok := s.deleteErr[key]; ok {
		return err
	}
	delete(s.objects, key)
	delete(s.meta, key)
	s.deleted = append(s.deleted, key)
	return nil
}

func (s *purgeBlobStore) List(_ context.Context, _ string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.objects))
	for k := range s.objects {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys, nil
}

func TestReconcileOrphanedRecordings(t *testing.T) {
	store := newFakePurgeStore()
	blobs := newPurgeBlobStore()
	now := time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)
	sessEnded := now.Add(-10 * time.Minute)
	tenantID := uuid.New()

	// Orphan 1: 0 chunks -> should be marked failed.
	emptyID := uuid.New()

	// Orphan 2: 1 real Ogg/Opus chunk (without EOS) -> should get 27-byte EOS chunk + ready.
	recID := uuid.New()
	w := NewOggWriter(0x55443322, 312)
	for range 100 { // 2 seconds
		if err := w.WritePacket(silentOpusPacket); err != nil {
			t.Fatalf("WritePacket: %v", err)
		}
	}
	chunk0Bytes := w.DrainPages()
	chunk0Key, err := blob.Key(tenantID, RecordingOwnerKind, recID, ChunkBlobName(0))
	if err != nil {
		t.Fatalf("blob.Key: %v", err)
	}
	blobs.objects[chunk0Key] = chunk0Bytes
	blobs.meta[chunk0Key] = blob.Meta{ContentType: "audio/ogg", Size: int64(len(chunk0Bytes))}
	store.chunks[recID] = []storage.RecordingChunk{
		{
			RecordingID: recID,
			Seq:         0,
			BlobKey:     chunk0Key,
			ByteOffset:  0,
			SizeBytes:   int64(len(chunk0Bytes)),
			GranuleEnd:  w.GranulePos(),
		},
	}

	store.orphans = []storage.OrphanedActiveRecording{
		{
			Recording: storage.VoiceSessionRecording{
				ID:       emptyID,
				TenantID: tenantID,
				Status:   storage.RecordingStatusRecording,
			},
			SessionEndedAt: &sessEnded,
		},
		{
			Recording: storage.VoiceSessionRecording{
				ID:             recID,
				TenantID:       tenantID,
				Status:         storage.RecordingStatusRecording,
				OggSerial:      w.Serial(),
				OggNextPageSeq: int(w.NextPageSeq()),
				DurationMs:     w.DurationMs(),
				ChunkCount:     1,
			},
			SessionEndedAt: &sessEnded,
		},
	}

	ttl := 72 * time.Hour
	if err := reconcileOrphanedRecordings(context.Background(), store, blobs, ttl, slog.New(slog.DiscardHandler), func() time.Time { return now }); err != nil {
		t.Fatalf("ReconcileOrphanedRecordings: %v", err)
	}

	// Verify empty orphan marked failed with sessionEnded + ttl.
	failedRec, ok := store.failed[emptyID]
	if !ok {
		t.Fatalf("empty orphan was not marked failed")
	}
	if !failedRec.ExpiresAt.Equal(sessEnded.Add(ttl)) {
		t.Fatalf("failed orphan ExpiresAt = %v, want %v", failedRec.ExpiresAt, sessEnded.Add(ttl))
	}

	// Verify chunked orphan got EOS chunk and was finalized ready.
	readyRec, ok := store.finalized[recID]
	if !ok {
		t.Fatalf("chunked orphan was not finalized ready")
	}
	if !readyRec.ExpiresAt.Equal(sessEnded.Add(ttl)) {
		t.Fatalf("ready orphan ExpiresAt = %v, want %v", readyRec.ExpiresAt, sessEnded.Add(ttl))
	}
	chunks := store.chunks[recID]
	if len(chunks) != 2 {
		t.Fatalf("recovered chunks = %d, want 2", len(chunks))
	}
	if chunks[1].Seq != 1 || chunks[1].ByteOffset != int64(len(chunk0Bytes)) || chunks[1].SizeBytes != oggHeaderSize {
		t.Fatalf("unexpected EOS chunk metadata: %+v", chunks[1])
	}

	// Concatenated recovered chunks must form a valid Ogg/Opus file with EOS.
	recovered := append(append([]byte(nil), blobs.objects[chunks[0].BlobKey]...), blobs.objects[chunks[1].BlobKey]...)
	pages := parseOggStream(t, recovered)
	if pages[0].Flags != oggFlagBOS || pages[len(pages)-1].Flags != oggFlagEOS {
		t.Fatalf("recovered stream missing BOS/EOS")
	}

	if ffmpegPath, err := exec.LookPath("ffmpeg"); err == nil {
		path := filepath.Join(t.TempDir(), "reconciled.ogg")
		if err := os.WriteFile(path, recovered, 0o600); err != nil {
			t.Fatalf("write temp ogg: %v", err)
		}
		if out, err := exec.Command(ffmpegPath, "-v", "error", "-i", path, "-f", "null", "-").CombinedOutput(); err != nil || len(bytes.TrimSpace(out)) != 0 {
			t.Fatalf("ffmpeg rejected reconciled.ogg: err=%v out=%q", err, string(out))
		}
	}
}

func TestReconcileOrphanedRecordingsQuotaStillFinalizes(t *testing.T) {
	store := newFakePurgeStore()
	blobs := newPurgeBlobStore()
	blobs.putErr = &limits.ExceededError{Resource: limits.MaxBlobBytes, Limit: 100, Used: 100}

	tenantID := uuid.New()
	recID := uuid.New()
	store.chunks[recID] = []storage.RecordingChunk{
		{RecordingID: recID, Seq: 0, BlobKey: "k0", ByteOffset: 0, SizeBytes: 100, GranuleEnd: 48000},
	}
	store.orphans = []storage.OrphanedActiveRecording{
		{
			Recording: storage.VoiceSessionRecording{
				ID:             recID,
				TenantID:       tenantID,
				Status:         storage.RecordingStatusRecording,
				OggSerial:      123,
				OggNextPageSeq: 3,
				DurationMs:     1000,
			},
		},
	}

	if err := ReconcileOrphanedRecordings(context.Background(), store, blobs, DefaultTTL, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("ReconcileOrphanedRecordings: %v", err)
	}
	fin, ok := store.finalized[recID]
	if !ok || fin.LastError != QuotaAutoStopError {
		t.Fatalf("expected quota-constrained orphan to finalize with QuotaAutoStopError, got %+v (ok=%v)", fin, ok)
	}
}

func TestPurgeExpiredRecordingsCancelImmuneBlobDrop(t *testing.T) {
	store := newFakePurgeStore()
	blobs := newPurgeBlobStore()

	store.expiredKeys = []string{"k1", "k2", "k3"}
	store.expiredCount = 2
	blobs.objects["k1"] = []byte("a")
	blobs.objects["k2"] = []byte("b")
	blobs.objects["k3"] = []byte("c")
	blobs.deleteErr["k2"] = errors.New("transient blob error")

	// Pass an already-cancelled ctx to prove blob deletes run under WithoutCancel.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	n, err := PurgeExpiredRecordings(ctx, store, blobs, time.Now(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("PurgeExpiredRecordings: %v", err)
	}
	if n != 2 {
		t.Fatalf("deleted count = %d, want 2", n)
	}
	if !blobs.deleteCtxOK {
		t.Fatalf("blobs.Delete received cancelled context; expected cancel-immune context")
	}
	if !slices.Equal(blobs.deleted, []string{"k1", "k3"}) {
		t.Fatalf("deleted keys = %v, want [k1 k3]", blobs.deleted)
	}
}

func TestSweepOrphanedBlobsGraceWindowAndFiltering(t *testing.T) {
	store := newFakePurgeStore()
	blobs := newPurgeBlobStore()
	now := time.Date(2026, 6, 16, 15, 0, 0, 0, time.UTC)

	tenantID := uuid.New()
	liveRecID := uuid.New()
	inFlightRecID := uuid.New()
	orphanRecID := uuid.New()
	highlightID := uuid.New()

	store.existingIDs[liveRecID] = true

	liveKey, _ := blob.Key(tenantID, RecordingOwnerKind, liveRecID, ChunkBlobName(0))
	inFlightKey, _ := blob.Key(tenantID, RecordingOwnerKind, inFlightRecID, ChunkBlobName(0))
	orphanKey, _ := blob.Key(tenantID, RecordingOwnerKind, orphanRecID, ChunkBlobName(0))
	otherKey, _ := blob.Key(tenantID, "highlight", highlightID, "clip.wav")

	blobs.objects[liveKey] = []byte("live")
	blobs.meta[liveKey] = blob.Meta{CreatedAt: now.Add(-1 * time.Hour)}

	blobs.objects[inFlightKey] = []byte("inflight")
	blobs.meta[inFlightKey] = blob.Meta{CreatedAt: now.Add(-5 * time.Minute)} // inside 10m grace

	blobs.objects[orphanKey] = []byte("orphan")
	blobs.meta[orphanKey] = blob.Meta{CreatedAt: now.Add(-15 * time.Minute)} // past 10m grace

	blobs.objects[otherKey] = []byte("highlight")
	blobs.meta[otherKey] = blob.Meta{CreatedAt: now.Add(-2 * time.Hour)}

	if err := sweepOrphanedBlobs(context.Background(), store, blobs, slog.New(slog.DiscardHandler), func() time.Time { return now }); err != nil {
		t.Fatalf("SweepOrphanedBlobs: %v", err)
	}

	if !slices.Equal(blobs.deleted, []string{orphanKey}) {
		t.Fatalf("deleted = %v, want only [%s]", blobs.deleted, orphanKey)
	}
	if _, ok := blobs.objects[liveKey]; !ok {
		t.Fatalf("live recording blob was deleted")
	}
	if _, ok := blobs.objects[inFlightKey]; !ok {
		t.Fatalf("in-flight recording blob within 10m grace was deleted")
	}
	if _, ok := blobs.objects[otherKey]; !ok {
		t.Fatalf("non-recording highlight blob was deleted")
	}
}

func TestRunPurgeLoopExecutesBootAndPeriodicTicks(t *testing.T) {
	store := newFakePurgeStore()
	blobs := newPurgeBlobStore()
	now := time.Date(2026, 6, 16, 16, 0, 0, 0, time.UTC)

	tenantID := uuid.New()
	orphanID := uuid.New()
	orphanKey, _ := blob.Key(tenantID, RecordingOwnerKind, orphanID, ChunkBlobName(0))
	blobs.objects[orphanKey] = []byte("old-orphan")
	blobs.meta[orphanKey] = blob.Meta{CreatedAt: now.Add(-30 * time.Minute)}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runPurgeLoop(ctx, store, blobs, DefaultTTL, slog.New(slog.DiscardHandler),
			15*time.Millisecond, 25*time.Millisecond, func() time.Time { return now })
	}()

	// Wait until both hourly ticks (>=2) and orphan sweep (>=1) have executed.
	deadline := time.After(2 * time.Second)
	for store.reconcileCalls.Load() < 2 || store.takeExpiredCalls.Load() < 2 || store.existCalls.Load() < 1 {
		select {
		case <-deadline:
			cancel()
			<-done
			t.Fatalf("timed out: reconcile=%d expired=%d exist=%d",
				store.reconcileCalls.Load(), store.takeExpiredCalls.Load(), store.existCalls.Load())
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}

	cancel()
	<-done

	blobs.mu.Lock()
	defer blobs.mu.Unlock()
	if _, exists := blobs.objects[orphanKey]; exists {
		t.Fatalf("expected periodic orphan sweep to remove %s", orphanKey)
	}
}

func TestReconcileOrphanedRecordings_ConflictDoesNotDeleteCommittedBlob(t *testing.T) {
	for _, tc := range []struct {
		name      string
		appendErr error
	}{
		{"conflict_from_peer_replica", storage.ErrConflict},
		{"not_found_from_peer_delete", storage.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakePurgeStore()
			store.appendErr = tc.appendErr
			blobs := newPurgeBlobStore()
			now := time.Date(2026, 6, 16, 17, 0, 0, 0, time.UTC)

			tenantID := uuid.New()
			recID := uuid.New()
			c0Key, _ := blob.Key(tenantID, RecordingOwnerKind, recID, ChunkBlobName(0))
			eosKey, _ := blob.Key(tenantID, RecordingOwnerKind, recID, ChunkBlobName(1))
			blobs.objects[c0Key] = []byte("chunk0")
			blobs.objects[eosKey] = []byte("committed-by-pod-a")

			store.orphans = []storage.OrphanedActiveRecording{{
				Recording: storage.VoiceSessionRecording{
					ID:             recID,
					TenantID:       tenantID,
					Status:         storage.RecordingStatusRecording,
					OggSerial:      42,
					OggNextPageSeq: 3,
					DurationMs:     1000,
				},
			}}
			store.chunks[recID] = []storage.RecordingChunk{{
				RecordingID: recID,
				Seq:         0,
				BlobKey:     c0Key,
				ByteOffset:  0,
				SizeBytes:   6,
				GranuleEnd:  48_000,
			}}

			if err := reconcileOrphanedRecordings(context.Background(), store, blobs, DefaultTTL, slog.New(slog.DiscardHandler), func() time.Time { return now }); err != nil {
				t.Fatalf("reconcileOrphanedRecordings err = %v, want nil on peer race", err)
			}
			if len(blobs.deleted) != 0 {
				t.Fatalf("peer race deleted shared deterministic EOS blob: %v", blobs.deleted)
			}
			if _, ok := blobs.objects[eosKey]; !ok {
				t.Fatalf("shared EOS blob %s disappeared", eosKey)
			}
		})
	}
}

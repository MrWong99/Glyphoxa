package recording

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// fakeRecorderStore is a thread-safe in-memory implementation of RecorderStore.
type fakeRecorderStore struct {
	mu         sync.Mutex
	recordings map[uuid.UUID]storage.VoiceSessionRecording
	chunks     map[uuid.UUID][]storage.RecordingChunk
	activeByVS map[uuid.UUID]uuid.UUID
}

func newFakeRecorderStore() *fakeRecorderStore {
	return &fakeRecorderStore{
		recordings: make(map[uuid.UUID]storage.VoiceSessionRecording),
		chunks:     make(map[uuid.UUID][]storage.RecordingChunk),
		activeByVS: make(map[uuid.UUID]uuid.UUID),
	}
}

func (s *fakeRecorderStore) CreateVoiceSessionRecording(_ context.Context, r storage.VoiceSessionRecording) (storage.VoiceSessionRecording, error) {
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

func (s *fakeRecorderStore) AppendRecordingChunk(_ context.Context, c storage.RecordingChunk, nextPageSeq int, durationMs int64, speakerIDs []string) error {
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

func (s *fakeRecorderStore) FinalizeVoiceSessionRecording(_ context.Context, id uuid.UUID, endedAt time.Time, durationMs int64, speakerIDs []string, lastError string, expiresAt time.Time) (storage.VoiceSessionRecording, error) {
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

func (s *fakeRecorderStore) FailVoiceSessionRecording(_ context.Context, id uuid.UUID, endedAt time.Time, lastError string, expiresAt time.Time) (storage.VoiceSessionRecording, error) {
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

func (s *fakeRecorderStore) GetRecording(_ context.Context, tenantID, id uuid.UUID) (storage.VoiceSessionRecording, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.recordings[id]
	if !ok || r.TenantID != tenantID {
		return storage.VoiceSessionRecording{}, storage.ErrNotFound
	}
	return r, nil
}

func (s *fakeRecorderStore) getChunks(id uuid.UUID) []storage.RecordingChunk {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]storage.RecordingChunk(nil), s.chunks[id]...)
}

func (s *fakeRecorderStore) getRow(id uuid.UUID) storage.VoiceSessionRecording {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recordings[id]
}

// quotaBlobStore wraps an in-memory blob.Store with optional Put failure
// injection (e.g. *limits.ExceededError after allowPuts successful puts).
type quotaBlobStore struct {
	mu        sync.Mutex
	objects   map[string][]byte
	meta      map[string]blob.Meta
	putCount  int
	allowPuts int // -1 = unlimited
	putErr    error
}

func newQuotaBlobStore() *quotaBlobStore {
	return &quotaBlobStore{
		objects:   make(map[string][]byte),
		meta:      make(map[string]blob.Meta),
		allowPuts: -1,
	}
}

func (s *quotaBlobStore) Put(_ context.Context, key, contentType string, r io.Reader, size int64) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return fmt.Errorf("put size mismatch: got %d want %d", len(data), size)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.allowPuts >= 0 && s.putCount >= s.allowPuts {
		return s.putErr
	}
	s.putCount++
	s.objects[key] = data
	s.meta[key] = blob.Meta{ContentType: contentType, Size: size, CreatedAt: time.Now()}
	return nil
}

func (s *quotaBlobStore) Get(_ context.Context, key string) (io.ReadCloser, blob.Meta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[key]
	if !ok {
		return nil, blob.Meta{}, blob.ErrNotFound
	}
	return blob.NewReader(append([]byte(nil), data...)), s.meta[key], nil
}

func (s *quotaBlobStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	delete(s.objects, key)
	delete(s.meta, key)
	s.mu.Unlock()
	return nil
}

func (s *quotaBlobStore) List(_ context.Context, _ string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.objects))
	for k := range s.objects {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys, nil
}

func (s *quotaBlobStore) concatChunks(t *testing.T, chunks []storage.RecordingChunk) []byte {
	t.Helper()
	var buf bytes.Buffer
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range chunks {
		data, ok := s.objects[c.BlobKey]
		if !ok {
			t.Fatalf("missing blob %s", c.BlobKey)
		}
		buf.Write(data)
	}
	return buf.Bytes()
}

// constValueDecoder decodes a 2-byte little-endian int16 into a constant 960-sample PCM frame.
type constValueDecoder struct{}

func (*constValueDecoder) Decode(pkt []byte) ([]int16, error) {
	if len(pkt) < 2 {
		return nil, errors.New("short synthetic packet")
	}
	v := int16(binary.LittleEndian.Uint16(pkt[:2]))
	out := make([]int16, OpusFrameSamples)
	for i := range out {
		out[i] = v
	}
	return out, nil
}

func synthPacket(val int16) []byte {
	b := make([]byte, 2)
	binary.LittleEndian.PutUint16(b, uint16(val))
	return b
}

// peakRecordingEncoder records the peak sample value of each encoded 20 ms
// frame and emits a deterministic 16-byte packet carrying sample[0] + sample[480].
type peakRecordingEncoder struct {
	mu      sync.Mutex
	samples []int16 // first sample of every encoded frame
	minVal  int16
	maxVal  int16
}

func (e *peakRecordingEncoder) Encode(pcm []int16) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.samples = append(e.samples, pcm[0])
	for _, s := range pcm {
		if s > e.maxVal {
			e.maxVal = s
		}
		if s < e.minVal {
			e.minVal = s
		}
	}
	pkt := make([]byte, 16)
	binary.LittleEndian.PutUint16(pkt[0:2], uint16(pcm[0]))
	binary.LittleEndian.PutUint16(pkt[2:4], uint16(pcm[len(pcm)/2]))
	return pkt, nil
}

func (*peakRecordingEncoder) Lookahead() int { return 312 }

func (e *peakRecordingEncoder) peak() (int16, int16) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.minVal, e.maxVal
}

func TestRecorderLifecycleAndConsentMixing(t *testing.T) {
	store := newFakeRecorderStore()
	blobs := newQuotaBlobStore()
	enc := &peakRecordingEncoder{}

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 6, 15, 20, 0, 0, 0, time.UTC)
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var (
		evMu   sync.Mutex
		events []StateChangeEvent
	)
	rec := NewRecorder(store, blobs,
		WithDecoderFactory(func() (Decoder, error) { return &constValueDecoder{}, nil }),
		WithEncoderFactory(func() (Encoder, error) { return enc, nil }),
		WithSegmentTick(5*time.Millisecond),
		WithJitterLag(20*time.Millisecond),
		WithClock(getNow),
		WithLogger(slog.New(slog.DiscardHandler)),
		WithOnStateChanged(func(e StateChangeEvent) {
			evMu.Lock()
			events = append(events, e)
			evMu.Unlock()
		}),
	)

	// Idle state checks.
	if rec.IsRecording() {
		t.Fatalf("expected IsRecording() == false initially")
	}
	if _, err := rec.Stop(context.Background()); !errors.Is(err, ErrNotActive) {
		t.Fatalf("idle Stop err = %v, want ErrNotActive", err)
	}
	if err := rec.Finalize(context.Background()); err != nil {
		t.Fatalf("idle Finalize err = %v, want nil", err)
	}
	rec.AppendInbound("user-a", synthPacket(1000), getNow())
	rec.AppendAgent(synthPacket(1000), getNow())

	tenantID := uuid.New()
	campaignID := uuid.New()
	sessionID := uuid.New()

	started, err := rec.Start(context.Background(), StartParams{
		TenantID:       tenantID,
		CampaignID:     campaignID,
		VoiceSessionID: sessionID,
		Consented:      []string{"user-a"},
		TTL:            48 * time.Hour,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !rec.IsRecording() {
		t.Fatalf("expected IsRecording() == true after Start")
	}
	if activeID, ok := rec.ActiveRecordingID(); !ok || activeID != started.ID {
		t.Fatalf("ActiveRecordingID() = %v, %v; want %v, true", activeID, ok, started.ID)
	}

	// Second Start while active must fail with ErrAlreadyActive.
	if _, err := rec.Start(context.Background(), StartParams{
		TenantID:       tenantID,
		CampaignID:     campaignID,
		VoiceSessionID: sessionID,
	}); !errors.Is(err, ErrAlreadyActive) {
		t.Fatalf("second Start err = %v, want ErrAlreadyActive", err)
	}

	// Feed 5 × 20 ms frames (100 ms):
	// - user-a (consented): +20000
	// - user-unconsented (NOT consented): +5000 (MUST BE DROPPED!)
	// - agent (always captured): +20000
	// Sum of consented user-a + agent = 40000 -> clamps to 32767!
	base := getNow()
	for i := range 5 {
		at := base.Add(time.Duration(i) * 20 * time.Millisecond)
		rec.AppendInbound("user-a", synthPacket(20000), at)
		rec.AppendInbound("user-unconsented", synthPacket(5000), at)
		rec.AppendAgent(synthPacket(20000), at)
	}

	// Advance clock by 200 ms so the mixer processes the frames, then Stop.
	advance(200 * time.Millisecond)
	time.Sleep(25 * time.Millisecond)

	finalRec, err := rec.Stop(context.Background())
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if rec.IsRecording() {
		t.Fatalf("expected IsRecording() == false after Stop")
	}
	if finalRec.Status != storage.RecordingStatusReady {
		t.Fatalf("final status = %q, want ready", finalRec.Status)
	}
	if finalRec.ChunkCount < 1 {
		t.Fatalf("ChunkCount = %d, want >= 1", finalRec.ChunkCount)
	}
	if !slices.Equal(finalRec.SpeakerIDs, []string{"user-a"}) {
		t.Fatalf("SpeakerIDs = %v, want [user-a]", finalRec.SpeakerIDs)
	}
	if finalRec.EndedAt == nil || !finalRec.ExpiresAt.Equal(finalRec.EndedAt.Add(48*time.Hour)) {
		t.Fatalf("ExpiresAt = %v, want EndedAt + 48h", finalRec.ExpiresAt)
	}

	_, maxPeak := enc.peak()
	if maxPeak != 32767 {
		t.Fatalf("mixed clamped peak = %d, want 32767 (20000+20000 clamped)", maxPeak)
	}

	// Verify concatenated stored chunks form a valid Ogg/Opus stream.
	chunks := store.getChunks(finalRec.ID)
	raw := blobs.concatChunks(t, chunks)
	pages := parseOggStream(t, raw)
	if pages[0].Flags != oggFlagBOS || pages[len(pages)-1].Flags != oggFlagEOS {
		t.Fatalf("Ogg stream missing BOS/EOS flags")
	}

	// Verify StateChangeEvent fired start + stop.
	evMu.Lock()
	defer evMu.Unlock()
	if len(events) != 2 || !events[0].Active || events[1].Active {
		t.Fatalf("unexpected state change events: %+v", events)
	}
}

func TestRecorderMidRecordingConsentRevokeDropsPendingFrames(t *testing.T) {
	store := newFakeRecorderStore()
	blobs := newQuotaBlobStore()
	enc := &peakRecordingEncoder{}

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 6, 15, 20, 0, 0, 0, time.UTC)
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	rec := NewRecorder(store, blobs,
		WithDecoderFactory(func() (Decoder, error) { return &constValueDecoder{}, nil }),
		WithEncoderFactory(func() (Encoder, error) { return enc, nil }),
		WithSegmentTick(10*time.Millisecond),
		WithJitterLag(500*time.Millisecond), // holds frames unmixed until clock advances
		WithClock(getNow),
		WithLogger(slog.New(slog.DiscardHandler)),
	)

	_, err := rec.Start(context.Background(), StartParams{
		TenantID:       uuid.New(),
		CampaignID:     uuid.New(),
		VoiceSessionID: uuid.New(),
		Consented:      []string{"revoked-speaker", "kept-speaker"},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Enqueue frames for both speakers while inside the jitter window (not yet mixed).
	base := getNow()
	for i := range 5 {
		at := base.Add(time.Duration(i) * 20 * time.Millisecond)
		rec.AppendInbound("revoked-speaker", synthPacket(10000), at)
		rec.AppendInbound("kept-speaker", synthPacket(1234), at)
	}

	// Revoke "revoked-speaker" before the jitter lag elapses.
	rec.ReconcileConsent([]string{"kept-speaker"})

	// Also attempt an additional frame after revocation (must be dropped on caller goroutine).
	rec.AppendInbound("revoked-speaker", synthPacket(10000), base.Add(100*time.Millisecond))

	// Advance clock past jitter lag so kept-speaker frames get mixed.
	advance(800 * time.Millisecond)
	time.Sleep(30 * time.Millisecond)

	finalRec, err := rec.Stop(context.Background())
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !slices.Equal(finalRec.SpeakerIDs, []string{"kept-speaker"}) {
		t.Fatalf("SpeakerIDs = %v, want [kept-speaker]", finalRec.SpeakerIDs)
	}
	// Peak must be 1234 (kept-speaker only), never 11234 or 10000!
	_, maxPeak := enc.peak()
	if maxPeak != 1234 {
		t.Fatalf("mixed peak = %d, want 1234 (revoked speaker frames leaked!)", maxPeak)
	}
}

func TestRecorderMultiChunkSplitting(t *testing.T) {
	store := newFakeRecorderStore()
	blobs := newQuotaBlobStore()
	enc := &peakRecordingEncoder{}

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 6, 15, 21, 0, 0, 0, time.UTC)
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	// Tiny chunkMaxBytes so 3 seconds of audio flushes across multiple chunks.
	rec := NewRecorder(store, blobs,
		WithDecoderFactory(func() (Decoder, error) { return &constValueDecoder{}, nil }),
		WithEncoderFactory(func() (Encoder, error) { return enc, nil }),
		WithChunkMaxBytes(512),
		WithSegmentTick(5*time.Millisecond),
		WithJitterLag(0),
		WithClock(getNow),
		WithLogger(slog.New(slog.DiscardHandler)),
	)

	_, err := rec.Start(context.Background(), StartParams{
		TenantID:       uuid.New(),
		CampaignID:     uuid.New(),
		VoiceSessionID: uuid.New(),
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Advance 3 seconds in 1-second steps so multiple chunks flush.
	for range 3 {
		advance(1 * time.Second)
		time.Sleep(20 * time.Millisecond)
	}

	finalRec, err := rec.Stop(context.Background())
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	chunks := store.getChunks(finalRec.ID)
	if len(chunks) < 2 {
		t.Fatalf("got %d chunks, expected >= 2 with 512-byte split", len(chunks))
	}

	// Verify contiguous ByteOffsets and valid single-stream Ogg concatenation.
	var expectedOff int64
	for i, c := range chunks {
		if c.Seq != i {
			t.Fatalf("chunk %d has Seq=%d", i, c.Seq)
		}
		if c.ByteOffset != expectedOff {
			t.Fatalf("chunk %d ByteOffset=%d, want %d", i, c.ByteOffset, expectedOff)
		}
		expectedOff += c.SizeBytes
	}
	if finalRec.SizeBytes != expectedOff {
		t.Fatalf("SizeBytes=%d, want %d", finalRec.SizeBytes, expectedOff)
	}

	raw := blobs.concatChunks(t, chunks)
	pages := parseOggStream(t, raw)
	if pages[0].Flags != oggFlagBOS || pages[len(pages)-1].Flags != oggFlagEOS {
		t.Fatalf("concatenated multi-chunk Ogg missing BOS/EOS")
	}
}

func TestRecorderQuotaExceededAutoStop(t *testing.T) {
	t.Run("preserves_already_persisted_chunks_as_ready", func(t *testing.T) {
		store := newFakeRecorderStore()
		blobs := newQuotaBlobStore()
		blobs.allowPuts = 1 // chunk 0 succeeds, chunk 1 hits quota!
		blobs.putErr = &limits.ExceededError{Resource: limits.MaxBlobBytes, Limit: 1024, Used: 1024}
		enc := &peakRecordingEncoder{}

		var (
			clockMu sync.Mutex
			now     = time.Date(2026, 6, 15, 22, 0, 0, 0, time.UTC)
		)
		getNow := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			clockMu.Lock()
			now = now.Add(d)
			clockMu.Unlock()
		}

		stoppedCh := make(chan StateChangeEvent, 2)
		rec := NewRecorder(store, blobs,
			WithDecoderFactory(func() (Decoder, error) { return &constValueDecoder{}, nil }),
			WithEncoderFactory(func() (Encoder, error) { return enc, nil }),
			WithChunkMaxBytes(512),
			WithSegmentTick(5*time.Millisecond),
			WithJitterLag(0),
			WithClock(getNow),
			WithLogger(slog.New(slog.DiscardHandler)),
			WithOnStateChanged(func(e StateChangeEvent) {
				if !e.Active {
					stoppedCh <- e
				}
			}),
		)

		started, err := rec.Start(context.Background(), StartParams{
			TenantID:       uuid.New(),
			CampaignID:     uuid.New(),
			VoiceSessionID: uuid.New(),
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		// Trigger chunk 0 (succeeds) and chunk 1 (hits quota -> auto-stop).
		for range 5 {
			advance(1 * time.Second)
			time.Sleep(15 * time.Millisecond)
			if !rec.IsRecording() {
				break
			}
		}

		select {
		case ev := <-stoppedCh:
			if ev.RecordingID != started.ID || ev.Active {
				t.Fatalf("unexpected stop event: %+v", ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for quota auto-stop")
		}

		if rec.IsRecording() {
			t.Fatalf("expected IsRecording() == false after quota auto-stop")
		}
		row := store.getRow(started.ID)
		if row.Status != storage.RecordingStatusReady {
			t.Fatalf("row status = %q, want ready (preserving chunk 0)", row.Status)
		}
		if row.LastError != QuotaAutoStopError {
			t.Fatalf("LastError = %q, want %q", row.LastError, QuotaAutoStopError)
		}
		if row.ChunkCount != 1 {
			t.Fatalf("ChunkCount = %d, want 1", row.ChunkCount)
		}
		// Finalize after auto-stop must be a clean no-op.
		if err := rec.Finalize(context.Background()); err != nil {
			t.Fatalf("Finalize after auto-stop: %v", err)
		}
	})

	t.Run("zero_chunks_persisted_marks_failed_and_returns_ErrQuotaExceeded", func(t *testing.T) {
		store := newFakeRecorderStore()
		blobs := newQuotaBlobStore()
		blobs.allowPuts = 0 // even chunk 0 hits quota!
		blobs.putErr = &limits.ExceededError{Resource: limits.MaxBlobBytes, Limit: 1024, Used: 1024}

		rec := NewRecorder(store, blobs,
			WithDecoderFactory(func() (Decoder, error) { return &constValueDecoder{}, nil }),
			WithEncoderFactory(func() (Encoder, error) { return &peakRecordingEncoder{}, nil }),
			WithSegmentTick(10*time.Millisecond),
			WithLogger(slog.New(slog.DiscardHandler)),
		)

		started, err := rec.Start(context.Background(), StartParams{
			TenantID:       uuid.New(),
			CampaignID:     uuid.New(),
			VoiceSessionID: uuid.New(),
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		finalRec, err := rec.Stop(context.Background())
		if !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("Stop err = %v, want ErrQuotaExceeded", err)
		}
		if finalRec.ID != started.ID || finalRec.Status != storage.RecordingStatusFailed {
			t.Fatalf("finalRec = %+v, want status=failed", finalRec)
		}
		if finalRec.LastError != QuotaAutoStopError {
			t.Fatalf("LastError = %q, want %q", finalRec.LastError, QuotaAutoStopError)
		}
	})
}

func TestRecorderRealOpusEndToEnd(t *testing.T) {
	if !Available {
		t.Skip("built without -tags opus")
	}

	store := newFakeRecorderStore()
	blobs := newQuotaBlobStore()

	// Pre-encode 25 frames (500 ms) of 440 Hz tone for a consented speaker and
	// 25 frames of 660 Hz tone for the agent.
	spkEnc, err := NewEncoder()
	if err != nil {
		t.Fatalf("NewEncoder speaker: %v", err)
	}
	agtEnc, err := NewEncoder()
	if err != nil {
		t.Fatalf("NewEncoder agent: %v", err)
	}

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 6, 15, 23, 0, 0, 0, time.UTC)
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	rec := NewRecorder(store, blobs,
		WithSegmentTick(5*time.Millisecond),
		WithJitterLag(20*time.Millisecond),
		WithClock(getNow),
		WithLogger(slog.New(slog.DiscardHandler)),
	)

	_, err = rec.Start(context.Background(), StartParams{
		TenantID:       uuid.New(),
		CampaignID:     uuid.New(),
		VoiceSessionID: uuid.New(),
		Consented:      []string{"player-1"},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	base := getNow()
	pcmA := make([]int16, OpusFrameSamples)
	pcmB := make([]int16, OpusFrameSamples)
	for f := range 25 {
		for i := range OpusFrameSamples {
			idx := f*OpusFrameSamples + i
			pcmA[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(idx)/OpusSampleRate))
			pcmB[i] = int16(8000 * math.Sin(2*math.Pi*660*float64(idx)/OpusSampleRate))
		}
		pktA, err := spkEnc.Encode(pcmA)
		if err != nil {
			t.Fatalf("encode speaker: %v", err)
		}
		pktB, err := agtEnc.Encode(pcmB)
		if err != nil {
			t.Fatalf("encode agent: %v", err)
		}
		at := base.Add(time.Duration(f) * 20 * time.Millisecond)
		rec.AppendInbound("player-1", pktA, at)
		rec.AppendAgent(pktB, at)
	}

	advance(600 * time.Millisecond)
	time.Sleep(30 * time.Millisecond)

	finalRec, err := rec.Stop(context.Background())
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if finalRec.Status != storage.RecordingStatusReady {
		t.Fatalf("status = %q, want ready", finalRec.Status)
	}

	raw := blobs.concatChunks(t, store.getChunks(finalRec.ID))
	pages := parseOggStream(t, raw)
	if pages[0].Flags != oggFlagBOS || pages[len(pages)-1].Flags != oggFlagEOS {
		t.Fatalf("real opus recording missing BOS/EOS")
	}

	if ffmpegPath, err := exec.LookPath("ffmpeg"); err == nil {
		path := filepath.Join(t.TempDir(), "recorded.ogg")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatalf("write temp ogg: %v", err)
		}
		if out, err := exec.Command(ffmpegPath, "-v", "error", "-i", path, "-f", "null", "-").CombinedOutput(); err != nil || len(bytes.TrimSpace(out)) != 0 {
			t.Fatalf("ffmpeg rejected recorded.ogg: err=%v out=%q", err, string(out))
		}
	}

	// Ensure no stale active atomic state.
	if rec.IsRecording() {
		t.Fatalf("still marked recording after Stop")
	}
}

// failOnceBlobStore fails only the single Put call matching failAtCall (1-based)
// with a non-quota transient error so we can prove flusherLoop skips subsequent
// queued chunks instead of creating a ByteOffset gap.
type failOnceBlobStore struct {
	*quotaBlobStore
	mu         sync.Mutex
	calls      int
	failAtCall int
	err        error
}

func (f *failOnceBlobStore) Put(ctx context.Context, key, contentType string, r io.Reader, size int64) error {
	f.mu.Lock()
	f.calls++
	n := f.calls
	f.mu.Unlock()
	if n == f.failAtCall {
		_, _ = io.Copy(io.Discard, r)
		return f.err
	}
	return f.quotaBlobStore.Put(ctx, key, contentType, r, size)
}

func TestRecorderPersistErrorSkipsSubsequentQueuedChunks(t *testing.T) {
	store := newFakeRecorderStore()
	blobs := &failOnceBlobStore{
		quotaBlobStore: newQuotaBlobStore(),
		failAtCall:     2, // chunk 0 succeeds, chunk 1 fails, chunk 2+ must be skipped!
		err:            errors.New("transient postgres timeout"),
	}

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 6, 15, 23, 30, 0, 0, time.UTC)
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	rec := NewRecorder(store, blobs,
		WithDecoderFactory(func() (Decoder, error) { return &constValueDecoder{}, nil }),
		WithEncoderFactory(func() (Encoder, error) { return &peakRecordingEncoder{}, nil }),
		WithChunkMaxBytes(512),
		WithSegmentTick(5*time.Millisecond),
		WithJitterLag(0),
		WithClock(getNow),
		WithLogger(slog.New(slog.DiscardHandler)),
	)

	started, err := rec.Start(context.Background(), StartParams{
		TenantID:       uuid.New(),
		CampaignID:     uuid.New(),
		VoiceSessionID: uuid.New(),
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	for range 8 {
		advance(1 * time.Second)
		time.Sleep(15 * time.Millisecond)
		if !rec.IsRecording() {
			break
		}
	}
	if err := rec.Finalize(context.Background()); err != nil {
		t.Fatalf("Finalize: %v", err)
	}

	chunks := store.getChunks(started.ID)
	if len(chunks) != 1 || chunks[0].Seq != 0 {
		t.Fatalf("chunks after chunk-1 persist error = %+v, want strictly contiguous [seq=0] with no ByteOffset gap", chunks)
	}
	// NewChunkedReadSeeker must accept the persisted chunk set without error.
	refs := make([]ChunkRef, len(chunks))
	for i, c := range chunks {
		refs[i] = ChunkRef{BlobKey: c.BlobKey, ByteOffset: c.ByteOffset, SizeBytes: c.SizeBytes}
	}
	if _, err := NewChunkedReadSeeker(context.Background(), blobs, refs); err != nil {
		t.Fatalf("NewChunkedReadSeeker rejected persisted chunks: %v", err)
	}
}

func TestRecorderStartConsentRevokeRaceAndNonBlockingReconcile(t *testing.T) {
	store := newFakeRecorderStore()
	blobs := newQuotaBlobStore()
	enc := &peakRecordingEncoder{}

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 6, 15, 23, 45, 0, 0, time.UTC)
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	rec := NewRecorder(store, blobs,
		WithDecoderFactory(func() (Decoder, error) { return &constValueDecoder{}, nil }),
		WithEncoderFactory(func() (Encoder, error) { return enc, nil }),
		WithSegmentTick(5*time.Millisecond),
		WithJitterLag(0),
		WithClock(getNow),
		WithLogger(slog.New(slog.DiscardHandler)),
	)

	// First LoadConsent simulates a stale snapshot while Bob concurrently revokes;
	// Start must detect consentGen advancing and re-read before arming capture.
	loadCalls := 0
	_, err := rec.Start(context.Background(), StartParams{
		TenantID:       uuid.New(),
		CampaignID:     uuid.New(),
		VoiceSessionID: uuid.New(),
		LoadConsent: func(context.Context) ([]string, error) {
			loadCalls++
			if loadCalls == 1 {
				rec.ReconcileConsent([]string{"alice"})
				return []string{"alice", "bob"}, nil
			}
			return []string{"alice"}, nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if loadCalls != 2 {
		t.Fatalf("LoadConsent calls = %d, want 2 (retried after mid-start ReconcileConsent)", loadCalls)
	}

	// Bob must NOT be captured even immediately after Start.
	bobPkt := make([]byte, 2)
	binary.LittleEndian.PutUint16(bobPkt, 9000)
	alicePkt := make([]byte, 2)
	binary.LittleEndian.PutUint16(alicePkt, 3000)
	base := getNow()
	rec.AppendInbound("bob", bobPkt, base)
	rec.AppendInbound("alice", alicePkt, base)

	// Burst of ReconcileConsent calls must never block.
	for i := range 20 {
		if i%2 == 0 {
			rec.ReconcileConsent([]string{"alice"})
		} else {
			rec.ReconcileConsent([]string{"alice"})
		}
	}

	advance(200 * time.Millisecond)
	time.Sleep(25 * time.Millisecond)

	finalRec, err := rec.Stop(context.Background())
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if slices.Contains(finalRec.SpeakerIDs, "bob") {
		t.Fatalf("revoked speaker bob was recorded: speakers=%v", finalRec.SpeakerIDs)
	}
	if !slices.Contains(finalRec.SpeakerIDs, "alice") {
		t.Fatalf("consented speaker alice missing: speakers=%v", finalRec.SpeakerIDs)
	}
	enc.mu.Lock()
	peak := enc.maxVal
	enc.mu.Unlock()
	if peak >= 8000 {
		t.Fatalf("peak = %d, bob's revoked audio leaked into mix", peak)
	}
}

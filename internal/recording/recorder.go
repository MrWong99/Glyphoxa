package recording

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
)

const (
	// DefaultTTL is the default retention window for Voice Session audio
	// recordings when GLYPHOXA_RECORDING_TTL is not overridden (7 days).
	DefaultTTL = 7 * 24 * time.Hour

	// RecordingOwnerKind is the blob.Key owner-kind segment for recording chunk
	// blobs (t/<tenant>/recording/<recording_id>/chunk-000000.ogg).
	RecordingOwnerKind = "recording"

	// AgentLaneID identifies the always-captured synthetic TTS (agent) audio
	// lane, mirroring internal/tape.AgentLaneID.
	AgentLaneID = "agent"

	// QuotaAutoStopError is persisted in voice_session_recording.last_error
	// when a recording stops automatically because the tenant's max_blob_bytes
	// quota was reached.
	QuotaAutoStopError = "recording stopped: storage quota reached"

	defaultChunkMaxBytes       = 4 << 20 // 4 MiB (well below blob.MaxSize = 32 MiB)
	defaultChunkMaxInterval    = 5 * time.Minute
	defaultSegmentTick         = 1 * time.Second
	defaultJitterLag           = 200 * time.Millisecond
	mixerRunGap                = 100 * time.Millisecond
	mixerMaxLanes              = 16
	mixerLaneIdleTTL           = 5 * time.Minute
	mixerMailboxCap            = 512
	mixerFlushQueueCap         = 2
	defaultChunkPersistTimeout = 15 * time.Second
	defaultSettleTimeout       = 15 * time.Second
)

// ChunkBlobName returns the canonical blob name for chunk sequence seq.
func ChunkBlobName(seq int) string {
	return fmt.Sprintf("chunk-%06d.ogg", seq)
}

// RecorderStore is the narrow persistence surface [Recorder] requires;
// *storage.Store satisfies it.
type RecorderStore interface {
	CreateVoiceSessionRecording(ctx context.Context, r storage.VoiceSessionRecording) (storage.VoiceSessionRecording, error)
	AppendRecordingChunk(ctx context.Context, c storage.RecordingChunk, nextPageSeq int, durationMs int64, speakerIDs []string) error
	FinalizeVoiceSessionRecording(ctx context.Context, id uuid.UUID, endedAt time.Time, durationMs int64, speakerIDs []string, lastError string, expiresAt time.Time) (storage.VoiceSessionRecording, error)
	FailVoiceSessionRecording(ctx context.Context, id uuid.UUID, endedAt time.Time, lastError string, expiresAt time.Time) (storage.VoiceSessionRecording, error)
	GetRecording(ctx context.Context, tenantID, id uuid.UUID) (storage.VoiceSessionRecording, error)
}

var _ RecorderStore = (*storage.Store)(nil)

// StateChangeEvent describes a recording start or stop transition delivered to
// [WithOnStateChanged] so the session layer can publish
// voiceevent.RecordingStateChanged (including on quota auto-stop).
type StateChangeEvent struct {
	RecordingID uuid.UUID
	Active      bool
	StartedAt   time.Time
}

// StartParams configures one recording run started via [Recorder.Start].
type StartParams struct {
	TenantID       uuid.UUID
	CampaignID     uuid.UUID
	VoiceSessionID uuid.UUID
	// Consented seeds the initial set of consented Discord speaker IDs when
	// LoadConsent is nil (authoritatively loaded before arming capture).
	Consented []string
	// LoadConsent, when non-nil, loads the authoritative consented speaker set
	// under Recorder's consent-generation guard so a concurrent ReconcileConsent
	// revoke can never be clobbered by a stale snapshot (ADR-0051).
	LoadConsent func(context.Context) ([]string, error)
	// TTL sets how long the finalized recording is retained; <= 0 uses [DefaultTTL].
	TTL time.Duration
}

// RecorderOption customizes a [Recorder] at construction time.
type RecorderOption func(*Recorder)

// WithDecoderFactory overrides the per-lane Opus decoder factory (defaults to
// [NewDecoder]). Tests inject a deterministic decoder so the mixer runs under
// plain `go test ./...`.
func WithDecoderFactory(f DecoderFactory) RecorderOption {
	return func(r *Recorder) {
		if f != nil {
			r.decoderFactory = f
		}
	}
}

// WithEncoderFactory overrides the stream Opus encoder factory (defaults to
// [NewEncoder]).
func WithEncoderFactory(f EncoderFactory) RecorderOption {
	return func(r *Recorder) {
		if f != nil {
			r.encoderFactory = f
		}
	}
}

// WithChunkMaxBytes sets the byte threshold that triggers a page-aligned chunk
// flush (defaults to 4 MiB).
func WithChunkMaxBytes(n int) RecorderOption {
	return func(r *Recorder) {
		if n > 0 {
			r.chunkMaxBytes = n
		}
	}
}

// WithChunkMaxInterval sets the elapsed audio duration threshold that triggers
// a page-aligned chunk flush (defaults to 5 minutes).
func WithChunkMaxInterval(d time.Duration) RecorderOption {
	return func(r *Recorder) {
		if d > 0 {
			r.chunkMaxInterval = d
		}
	}
}

// WithSegmentTick sets the 1 s mixer tick cadence (defaults to 1 s; tests use a
// shorter tick).
func WithSegmentTick(d time.Duration) RecorderOption {
	return func(r *Recorder) {
		if d > 0 {
			r.segmentTick = d
		}
	}
}

// WithJitterLag sets how far behind wall-clock the segment mixer trails to
// absorb packet arrival jitter (defaults to 200 ms).
func WithJitterLag(d time.Duration) RecorderOption {
	return func(r *Recorder) {
		if d >= 0 {
			r.jitterLag = d
		}
	}
}

// WithClock overrides time.Now for deterministic tests.
func WithClock(now func() time.Time) RecorderOption {
	return func(r *Recorder) {
		if now != nil {
			r.now = now
		}
	}
}

// WithOnStateChanged installs a callback invoked whenever a recording starts or
// stops (including automatic stop on blob quota exhaustion).
func WithOnStateChanged(fn func(StateChangeEvent)) RecorderOption {
	return func(r *Recorder) {
		r.onStateChanged = fn
	}
}

// WithLogger sets the structured logger used by the recorder.
func WithLogger(log *slog.Logger) RecorderOption {
	return func(r *Recorder) {
		if log != nil {
			r.log = log
		}
	}
}

// Recorder manages GM-controlled Ogg/Opus audio recording for one live Voice
// Session. A single Recorder is attached to the session's inbound and outbound
// audio taps for the session's lifetime: when idle, [Recorder.AppendInbound]
// and [Recorder.AppendAgent] return after a single atomic check with zero
// allocations; when active, consented speaker frames and synthetic agent frames
// are mixed on a 1 s cadence into bounded, page-aligned encrypted Ogg/Opus
// chunks.
type Recorder struct {
	store RecorderStore
	blobs blob.Store
	log   *slog.Logger

	decoderFactory   DecoderFactory
	encoderFactory   EncoderFactory
	chunkMaxBytes    int
	chunkMaxInterval time.Duration
	segmentTick      time.Duration
	jitterLag        time.Duration
	now              func() time.Time
	onStateChanged   func(StateChangeEvent)

	// consent holds the immutable copy-on-write map[string]struct{} of
	// consented Discord speaker IDs (ADR-0051). Checked lock-free on the
	// AppendInbound caller goroutine before any frame touches a buffer.
	// consentGen increments monotonically under consentMu on every
	// ReconcileConsent call so Start detects concurrent revokes.
	consent    atomic.Value
	consentMu  sync.Mutex
	consentGen uint64

	// active and hotRun form the lock-free hot path for audio taps.
	active atomic.Bool
	hotRun atomic.Pointer[activeRun]

	// mu serializes Start / Stop / Finalize lifecycle transitions.
	mu  sync.Mutex
	run *activeRun
}

// NewRecorder constructs a [Recorder] backed by store and blobs.
func NewRecorder(store RecorderStore, blobs blob.Store, opts ...RecorderOption) *Recorder {
	r := &Recorder{
		store:            store,
		blobs:            blobs,
		log:              slog.Default(),
		decoderFactory:   NewDecoder,
		encoderFactory:   NewEncoder,
		chunkMaxBytes:    defaultChunkMaxBytes,
		chunkMaxInterval: defaultChunkMaxInterval,
		segmentTick:      defaultSegmentTick,
		jitterLag:        defaultJitterLag,
		now:              time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	r.consent.Store(make(map[string]struct{}))
	return r
}

// IsRecording reports whether audio capture is currently active.
func (r *Recorder) IsRecording() bool {
	return r.active.Load()
}

// ActiveRecordingID returns the UUID of the currently running recording, or
// false if no recording is active.
func (r *Recorder) ActiveRecordingID() (uuid.UUID, bool) {
	run := r.hotRun.Load()
	if run == nil || !r.active.Load() {
		return uuid.Nil, false
	}
	return run.rec.ID, true
}

// AppendInbound captures one inbound Opus frame from userID at wall-clock at.
// Non-blocking and drop-oldest: unconsented speakers are rejected on the caller
// goroutine BEFORE any buffer is touched (ADR-0051).
func (r *Recorder) AppendInbound(userID string, opus []byte, at time.Time) {
	if !r.active.Load() || len(opus) == 0 || userID == "" {
		return
	}
	set, _ := r.consent.Load().(map[string]struct{})
	if _, ok := set[userID]; !ok {
		return
	}
	run := r.hotRun.Load()
	if run == nil {
		return
	}
	run.enqueue(userID, opus, at)
}

// AppendAgent captures one outbound (synthetic TTS) Opus frame at wall-clock
// at. Agent speech is synthetic and always recorded while active.
func (r *Recorder) AppendAgent(opus []byte, at time.Time) {
	if !r.active.Load() || len(opus) == 0 {
		return
	}
	run := r.hotRun.Load()
	if run == nil {
		return
	}
	run.enqueue(AgentLaneID, opus, at)
}

func toConsentSet(consented []string) map[string]struct{} {
	set := make(map[string]struct{}, len(consented))
	for _, id := range consented {
		if id != "" {
			set[id] = struct{}{}
		}
	}
	return set
}

// ReconcileConsent atomically replaces the consented speaker set with
// consented (matching [tape.Tape.ReconcileConsent]) and instructs any active
// recording owner to immediately discard pending unmixed frames and decoder
// state for speakers no longer in the set. Strictly non-blocking.
func (r *Recorder) ReconcileConsent(consented []string) {
	set := toConsentSet(consented)
	r.consentMu.Lock()
	r.consentGen++
	r.consent.Store(set)
	run := r.hotRun.Load()
	if run != nil {
		// Coalesce onto the cap-1 control channel under consentMu so the newest
		// consent set always wins and ReconcileConsent never blocks even while
		// ownerLoop is waiting on a chunk flush.
		select {
		case <-run.ctrl:
		default:
		}
		select {
		case run.ctrl <- recCtrl{reconcile: true, allowed: set}:
		case <-run.ownerDone:
		default:
		}
	}
	r.consentMu.Unlock()
}

// Start begins a new recording for the live Voice Session. Returns
// [ErrAlreadyActive] if a recording is already running, or
// [ErrCodecUnavailable] if the build lacks an Opus encoder and no factory was
// injected.
func (r *Recorder) Start(ctx context.Context, params StartParams) (storage.VoiceSessionRecording, error) {
	if r.store == nil || r.blobs == nil {
		return storage.VoiceSessionRecording{}, errors.New("recording: store and blob store are required")
	}

	r.mu.Lock()
	if r.run != nil {
		if !r.run.finished.Load() {
			r.mu.Unlock()
			return storage.VoiceSessionRecording{}, ErrAlreadyActive
		}
		// Previous run auto-stopped; wait briefly for its teardown goroutine to finish.
		prev := r.run
		r.mu.Unlock()
		<-prev.ownerDone
		r.mu.Lock()
		if r.run == prev {
			r.run = nil
		}
		if r.run != nil {
			r.mu.Unlock()
			return storage.VoiceSessionRecording{}, ErrAlreadyActive
		}
	}

	enc, err := r.encoderFactory()
	if err != nil {
		r.mu.Unlock()
		return storage.VoiceSessionRecording{}, err
	}

	serial := randomOggSerial()
	ogg := NewOggWriter(serial, uint16(enc.Lookahead()))

	ttl := params.TTL
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	startedAt := r.now().UTC()

	// Seed consent authoritatively BEFORE creating the row or arming capture
	// (ADR-0051 fail-closed). When LoadConsent is provided, retry if a
	// concurrent ReconcileConsent advanced consentGen during the DB read so a
	// stale snapshot can never clobber a mid-start revoke.
	if params.LoadConsent != nil {
		for {
			r.consentMu.Lock()
			genBefore := r.consentGen
			r.consentMu.Unlock()

			consented, lerr := params.LoadConsent(ctx)
			if lerr != nil {
				r.mu.Unlock()
				return storage.VoiceSessionRecording{}, lerr
			}
			set := toConsentSet(consented)

			r.consentMu.Lock()
			if r.consentGen == genBefore {
				r.consent.Store(set)
				r.consentMu.Unlock()
				break
			}
			r.consentMu.Unlock()
		}
	} else {
		set := toConsentSet(params.Consented)
		r.consentMu.Lock()
		r.consent.Store(set)
		r.consentMu.Unlock()
	}

	rec, err := r.store.CreateVoiceSessionRecording(ctx, storage.VoiceSessionRecording{
		TenantID:       params.TenantID,
		CampaignID:     params.CampaignID,
		VoiceSessionID: params.VoiceSessionID,
		Status:         storage.RecordingStatusRecording,
		StartedAt:      startedAt,
		OggSerial:      serial,
		OggNextPageSeq: int(ogg.NextPageSeq()),
		ContentType:    "audio/ogg",
		ExpiresAt:      startedAt.Add(ttl),
	})
	if err != nil {
		r.mu.Unlock()
		if errors.Is(err, storage.ErrRecordingActive) {
			return storage.VoiceSessionRecording{}, ErrAlreadyActive
		}
		return storage.VoiceSessionRecording{}, fmt.Errorf("recording: create row: %w", err)
	}

	run := newActiveRun(r, rec, ttl, enc, ogg, startedAt)
	r.run = run
	r.hotRun.Store(run)
	r.active.Store(true)
	r.mu.Unlock()

	safego.Go(safego.WithLogger(context.Background(), r.log), safego.ComponentWireNPC, run.flusherLoop)
	safego.Go(safego.WithLogger(context.Background(), r.log), safego.ComponentWireNPC, run.ownerLoop)

	if r.onStateChanged != nil {
		r.onStateChanged(StateChangeEvent{
			RecordingID: rec.ID,
			Active:      true,
			StartedAt:   rec.StartedAt,
		})
	}
	return rec, nil
}

// Stop cleanly stops the active recording, flushes remaining audio and the Ogg
// EOS page, persists the final chunk, and marks the recording ready (or failed
// if 0 chunks could be stored). Returns [ErrNotActive] when no recording is
// running.
func (r *Recorder) Stop(ctx context.Context) (storage.VoiceSessionRecording, error) {
	r.mu.Lock()
	run := r.run
	r.mu.Unlock()

	if run == nil {
		return storage.VoiceSessionRecording{}, ErrNotActive
	}

	run.requestStop()
	select {
	case <-run.ownerDone:
		return run.result()
	case <-ctx.Done():
		return storage.VoiceSessionRecording{}, ctx.Err()
	}
}

// Finalize is the idempotent session-teardown hook called when a Voice Session
// ends (GM stop, /end, idle close, spend cap, disconnect, SIGTERM). If no
// recording is active it returns nil immediately.
func (r *Recorder) Finalize(ctx context.Context) error {
	_, err := r.Stop(ctx)
	if errors.Is(err, ErrNotActive) {
		return nil
	}
	return err
}

// ---------------------------------------------------------------------------
// Per-recording activeRun owner + sequential chunk flusher
// ---------------------------------------------------------------------------

type recFrame struct {
	lane string
	opus []byte
	at   time.Time
}

type recCtrl struct {
	reconcile bool
	allowed   map[string]struct{}
}

type flushJob struct {
	seq         int
	byteOffset  int64
	data        []byte
	nextPageSeq int
	granuleEnd  int64
	durationMs  int64
	speakers    []string
}

type mixerLane struct {
	dec         Decoder
	frames      []recFrame
	carry       []int16
	lastFrameAt time.Time
	hasRun      bool
	nextRunPos  int
	lastSeen    time.Time
}

type activeRun struct {
	parent *Recorder
	rec    storage.VoiceSessionRecording
	ttl    time.Duration
	enc    Encoder
	ogg    *OggWriter

	startCursor time.Time

	appends     chan recFrame
	ctrl        chan recCtrl
	stopCh      chan struct{}
	stopOnce    sync.Once
	ownerDone   chan struct{}
	flushes     chan flushJob
	flusherDone chan struct{}
	quotaStop   chan struct{}
	quotaOnce   sync.Once
	persistStop chan struct{}
	persistOnce sync.Once

	finished        atomic.Bool
	quotaExceeded   atomic.Bool
	persistedChunks atomic.Int64
	persistedDurMs  atomic.Int64

	errMu      sync.Mutex
	persistErr error

	resMu    sync.Mutex
	finalRec storage.VoiceSessionRecording
	finalErr error
}

func newActiveRun(parent *Recorder, rec storage.VoiceSessionRecording, ttl time.Duration, enc Encoder, ogg *OggWriter, startedAt time.Time) *activeRun {
	return &activeRun{
		parent:      parent,
		rec:         rec,
		ttl:         ttl,
		enc:         enc,
		ogg:         ogg,
		startCursor: startedAt,
		appends:     make(chan recFrame, mixerMailboxCap),
		ctrl:        make(chan recCtrl, 1),
		stopCh:      make(chan struct{}),
		ownerDone:   make(chan struct{}),
		flushes:     make(chan flushJob, mixerFlushQueueCap),
		flusherDone: make(chan struct{}),
		quotaStop:   make(chan struct{}),
		persistStop: make(chan struct{}),
	}
}

func (a *activeRun) requestStop() {
	a.stopOnce.Do(func() { close(a.stopCh) })
}

func (a *activeRun) triggerQuotaStop() {
	a.quotaExceeded.Store(true)
	a.quotaOnce.Do(func() { close(a.quotaStop) })
	a.requestStop()
}

func (a *activeRun) setPersistErr(err error) {
	a.errMu.Lock()
	if a.persistErr == nil {
		a.persistErr = err
	}
	a.errMu.Unlock()
	a.persistOnce.Do(func() { close(a.persistStop) })
}

func (a *activeRun) getPersistErr() error {
	a.errMu.Lock()
	defer a.errMu.Unlock()
	return a.persistErr
}

func (a *activeRun) result() (storage.VoiceSessionRecording, error) {
	a.resMu.Lock()
	defer a.resMu.Unlock()
	return a.finalRec, a.finalErr
}

// enqueue delivers one frame to the owner mailbox with drop-oldest overflow
// semantics so the live audio pipeline never blocks.
func (a *activeRun) enqueue(lane string, opus []byte, at time.Time) {
	if a.finished.Load() {
		return
	}
	f := recFrame{lane: lane, opus: opus, at: at}
	select {
	case a.appends <- f:
		return
	default:
	}
	select {
	case <-a.appends:
	default:
	}
	select {
	case a.appends <- f:
	default:
	}
}

// flusherLoop persists page-aligned Ogg chunks sequentially so slow DB/blob I/O
// never stalls the 1 s segment mixer tick.
func (a *activeRun) flusherLoop() {
	defer close(a.flusherDone)

	for job := range a.flushes {
		if a.quotaExceeded.Load() || a.getPersistErr() != nil {
			continue
		}
		if err := a.persistChunk(job); err != nil {
			var exc *limits.ExceededError
			if errors.As(err, &exc) {
				a.parent.log.Warn("recording: blob storage quota reached; auto-stopping recording",
					"recording", a.rec.ID, "tenant", a.rec.TenantID, "limit", exc.Limit, "used", exc.Used)
				a.triggerQuotaStop()
				continue
			}
			a.parent.log.Error("recording: persist chunk failed",
				"recording", a.rec.ID, "seq", job.seq, "err", err)
			a.setPersistErr(err)
			a.requestStop()
		}
	}
}

func (a *activeRun) persistChunk(job flushJob) error {
	key, err := blob.Key(a.rec.TenantID, RecordingOwnerKind, a.rec.ID, ChunkBlobName(job.seq))
	if err != nil {
		return fmt.Errorf("build chunk blob key: %w", err)
	}
	pctx, cancel := context.WithTimeout(context.Background(), defaultChunkPersistTimeout)
	defer cancel()

	if err := a.parent.blobs.Put(pctx, key, "audio/ogg", bytes.NewReader(job.data), int64(len(job.data))); err != nil {
		return err
	}

	chunk := storage.RecordingChunk{
		RecordingID: a.rec.ID,
		Seq:         job.seq,
		BlobKey:     key,
		ByteOffset:  job.byteOffset,
		SizeBytes:   int64(len(job.data)),
		GranuleEnd:  job.granuleEnd,
	}
	if err := a.parent.store.AppendRecordingChunk(pctx, chunk, job.nextPageSeq, job.durationMs, job.speakers); err != nil {
		// Best-effort cleanup of the just-written blob; any failure is reclaimed
		// by SweepOrphanedBlobs.
		_ = a.parent.blobs.Delete(pctx, key)
		return fmt.Errorf("append recording chunk row %d: %w", job.seq, err)
	}

	a.persistedChunks.Add(1)
	a.persistedDurMs.Store(job.durationMs)
	return nil
}

// ownerLoop owns every per-lane decoder, the reusable 1 s mix buffers, and the
// OggWriter. No locks are needed inside ownerLoop.
func (a *activeRun) ownerLoop() {
	defer func() {
		a.finished.Store(true)
		a.parent.active.Store(false)
		a.parent.hotRun.CompareAndSwap(a, nil)

		a.parent.mu.Lock()
		if a.parent.run == a {
			a.parent.run = nil
		}
		a.parent.mu.Unlock()

		close(a.ownerDone)

		if a.parent.onStateChanged != nil {
			a.parent.onStateChanged(StateChangeEvent{
				RecordingID: a.rec.ID,
				Active:      false,
			})
		}
	}()

	const maxStepFrames = 50 // 1 second = 50 × 20 ms = 48000 samples
	const maxStepSamples = maxStepFrames * OpusFrameSamples

	accum := make([]int32, maxStepSamples)
	lbuf := make([]int32, maxStepSamples+maxDecodedSamples)
	lwritten := make([]bool, maxStepSamples+maxDecodedSamples)
	pcmBuf := make([]int16, maxStepSamples)

	lanes := make(map[string]*mixerLane)
	warnedLanes := make(map[string]struct{})
	speakersSeen := make(map[string]struct{})

	cursor := a.startCursor
	lastFlushCursor := a.startCursor
	chunkSeq := 0
	var byteOffset int64

	sortedSpeakers := func() []string {
		if len(speakersSeen) == 0 {
			return []string{}
		}
		out := make([]string, 0, len(speakersSeen))
		for id := range speakersSeen {
			out = append(out, id)
		}
		slices.Sort(out)
		return out
	}

	enqueueFrame := func(f recFrame) {
		if f.lane != AgentLaneID {
			// Re-check consent on owner goroutine to drop stragglers that passed
			// AppendInbound just before a revoke (ADR-0051).
			set, _ := a.parent.consent.Load().(map[string]struct{})
			if _, ok := set[f.lane]; !ok {
				return
			}
		}
		lane := lanes[f.lane]
		if lane == nil {
			if len(lanes) >= mixerMaxLanes {
				if _, warned := warnedLanes[f.lane]; !warned {
					warnedLanes[f.lane] = struct{}{}
					a.parent.log.Warn("recording: lane cap reached, dropping frames", "lane", f.lane, "max", mixerMaxLanes)
				}
				return
			}
			lane = &mixerLane{lastSeen: a.parent.now()}
			lanes[f.lane] = lane
		}
		lane.frames = append(lane.frames, f)
		lane.lastSeen = a.parent.now()
	}

	drainAppends := func() {
		for {
			select {
			case f := <-a.appends:
				enqueueFrame(f)
			default:
				return
			}
		}
	}

	applyCtrl := func(c recCtrl) {
		drainAppends()
		if c.reconcile {
			for id := range lanes {
				if id == AgentLaneID {
					continue
				}
				if _, ok := c.allowed[id]; !ok {
					delete(lanes, id)
					delete(warnedLanes, id)
				}
			}
		}
	}

	sendFlush := func(data []byte) bool {
		if len(data) == 0 {
			return true
		}
		job := flushJob{
			seq:         chunkSeq,
			byteOffset:  byteOffset,
			data:        data,
			nextPageSeq: int(a.ogg.NextPageSeq()),
			granuleEnd:  a.ogg.GranulePos(),
			durationMs:  a.ogg.DurationMs(),
			speakers:    sortedSpeakers(),
		}
		if a.quotaExceeded.Load() || a.getPersistErr() != nil {
			return false
		}
		select {
		case a.flushes <- job:
			chunkSeq++
			byteOffset += int64(len(data))
			lastFlushCursor = cursor
			return true
		case <-a.quotaStop:
			return false
		case <-a.persistStop:
			return false
		}
	}

	mixUntil := func(target time.Time) {
		frameDur := time.Duration(OpusFrameMs) * time.Millisecond
		totalFrames := int(target.Sub(cursor) / frameDur)
		if totalFrames <= 0 {
			return
		}

		for totalFrames > 0 && !a.quotaExceeded.Load() && a.getPersistErr() == nil {
			stepFrames := min(totalFrames, maxStepFrames)
			stepSamples := stepFrames * OpusFrameSamples
			segEnd := cursor.Add(time.Duration(stepFrames) * frameDur)

			clear(accum[:stepSamples])

			// Re-check authoritative consent before decoding/mixing any human
			// lane so a revoke landing during Stop teardown (after hotRun is
			// cleared) immediately drops queued frames too (ADR-0051).
			currentConsent, _ := a.parent.consent.Load().(map[string]struct{})
			for laneID, lane := range lanes {
				if laneID != AgentLaneID {
					if _, ok := currentConsent[laneID]; !ok {
						delete(lanes, laneID)
						delete(warnedLanes, laneID)
						continue
					}
				}
				// Partition lane.frames into [at < segEnd] and [at >= segEnd].
				var due []recFrame
				var later []recFrame
				for _, f := range lane.frames {
					if f.at.Before(segEnd) {
						due = append(due, f)
					} else {
						later = append(later, f)
					}
				}
				lane.frames = later

				if len(due) == 0 && len(lane.carry) == 0 {
					continue
				}

				if len(due) > 1 {
					slices.SortStableFunc(due, func(x, y recFrame) int { return x.at.Compare(y.at) })
				}

				maxWrite := stepSamples
				clear(lbuf)
				clear(lwritten)

				// Apply carry-over samples from the previous segment first.
				for i, s := range lane.carry {
					if i >= len(lbuf) {
						break
					}
					lbuf[i] = int32(s)
					lwritten[i] = true
					if i+1 > maxWrite {
						maxWrite = i + 1
					}
				}
				lane.carry = lane.carry[:0]

				for _, f := range due {
					if lane.dec == nil {
						dec, err := a.parent.decoderFactory()
						if err != nil {
							a.parent.log.Warn("recording: create lane decoder failed", "lane", laneID, "err", err)
							break
						}
						lane.dec = dec
					}
					decoded, err := lane.dec.Decode(f.opus)
					if err != nil {
						a.parent.log.Warn("recording: decode packet failed, skipping", "lane", laneID, "err", err)
						continue
					}
					if laneID != AgentLaneID {
						speakersSeen[laneID] = struct{}{}
					}

					var pos int
					if !lane.hasRun || f.at.Sub(lane.lastFrameAt) > mixerRunGap {
						pos = int(math.Round(f.at.Sub(cursor).Seconds() * OpusSampleRate))
						if pos < 0 {
							pos = 0
						}
					} else {
						pos = lane.nextRunPos
						if pos < 0 {
							pos = 0
						}
					}

					for j, s := range decoded {
						idx := pos + j
						if idx < 0 || idx >= len(lbuf) {
							continue
						}
						lbuf[idx] = int32(s) // later-frame-wins within a lane
						lwritten[idx] = true
						if idx+1 > maxWrite {
							maxWrite = idx + 1
						}
					}
					lane.lastFrameAt = f.at
					lane.hasRun = true
					lane.nextRunPos = pos + len(decoded)
				}

				for i := range stepSamples {
					if lwritten[i] {
						accum[i] += lbuf[i]
					}
				}

				// Preserve overflow samples beyond stepSamples for the next segment.
				if maxWrite > stepSamples {
					carryLen := maxWrite - stepSamples
					if cap(lane.carry) < carryLen {
						lane.carry = make([]int16, carryLen)
					} else {
						lane.carry = lane.carry[:carryLen]
					}
					for i := range carryLen {
						if lwritten[stepSamples+i] {
							lane.carry[i] = clamp16(lbuf[stepSamples+i])
						} else {
							lane.carry[i] = 0
						}
					}
				}
				if lane.hasRun {
					lane.nextRunPos -= stepSamples
				}
			}

			for i := range stepSamples {
				pcmBuf[i] = clamp16(accum[i])
			}

			for f := range stepFrames {
				framePCM := pcmBuf[f*OpusFrameSamples : (f+1)*OpusFrameSamples]
				pkt, err := a.enc.Encode(framePCM)
				if err != nil {
					a.parent.log.Error("recording: encode opus frame failed", "recording", a.rec.ID, "err", err)
					a.setPersistErr(err)
					a.requestStop()
					return
				}
				if err := a.ogg.WritePacket(pkt); err != nil {
					a.parent.log.Error("recording: ogg write packet failed", "recording", a.rec.ID, "err", err)
					a.setPersistErr(err)
					a.requestStop()
					return
				}
			}

			cursor = segEnd
			totalFrames -= stepFrames

			// Flush chunk strictly on Ogg page boundaries when byte or interval cap is hit.
			if a.ogg.BufferedBytes() >= a.parent.chunkMaxBytes || cursor.Sub(lastFlushCursor) >= a.parent.chunkMaxInterval {
				a.ogg.FlushPage()
				if data := a.ogg.DrainPages(); len(data) > 0 {
					if !sendFlush(data) {
						return
					}
				}
			}
		}

		// Prune idle lanes (no pending frames/carry and quiet for >5m).
		cutoff := a.parent.now().Add(-mixerLaneIdleTTL)
		for id, lane := range lanes {
			if len(lane.frames) == 0 && len(lane.carry) == 0 && lane.lastSeen.Before(cutoff) {
				delete(lanes, id)
				delete(warnedLanes, id)
			}
		}
	}

	ticker := time.NewTicker(a.parent.segmentTick)
	defer ticker.Stop()

loop:
	for {
		select {
		case <-a.stopCh:
			break loop
		default:
		}
		select {
		case <-a.stopCh:
			break loop
		case f := <-a.appends:
			enqueueFrame(f)
		case c := <-a.ctrl:
			applyCtrl(c)
		case <-ticker.C:
			drainAppends()
			mixUntil(a.parent.now().Add(-a.parent.jitterLag))
		}
	}

	// Stop accepting new hot-path frames before draining remaining audio.
	a.parent.active.Store(false)
	a.parent.hotRun.CompareAndSwap(a, nil)

	// Finalize remaining audio & EOS page unless we are stopping due to quota.
	if !a.quotaExceeded.Load() && a.getPersistErr() == nil {
		drainAppends()
		// Drain any pending consent revoke before mixing the final tail.
	ctrlDrain:
		for {
			select {
			case c := <-a.ctrl:
				applyCtrl(c)
			default:
				break ctrlDrain
			}
		}
		mixUntil(a.parent.now())
		if !a.quotaExceeded.Load() && a.getPersistErr() == nil {
			if finalBytes := a.ogg.FlushEOS(); len(finalBytes) > 0 {
				sendFlush(finalBytes)
			}
		}
	}

	close(a.flushes)
	<-a.flusherDone

	a.settleRow(sortedSpeakers())
}

func (a *activeRun) settleRow(speakers []string) {
	sctx, cancel := context.WithTimeout(context.Background(), defaultSettleTimeout)
	defer cancel()

	endedAt := a.parent.now().UTC()
	expiresAt := endedAt.Add(a.ttl)
	persisted := a.persistedChunks.Load()
	quotaHit := a.quotaExceeded.Load()
	pErr := a.getPersistErr()

	var (
		finalRec storage.VoiceSessionRecording
		finalErr error
	)

	switch {
	case quotaHit:
		if persisted > 0 {
			rec, err := a.parent.store.FinalizeVoiceSessionRecording(
				sctx, a.rec.ID, endedAt, a.persistedDurMs.Load(), speakers, QuotaAutoStopError, expiresAt,
			)
			if err != nil {
				finalErr = fmt.Errorf("recording: finalize after quota cap: %w", err)
			} else {
				finalRec = rec
			}
		} else {
			rec, err := a.parent.store.FailVoiceSessionRecording(
				sctx, a.rec.ID, endedAt, QuotaAutoStopError, expiresAt,
			)
			if err != nil {
				finalErr = fmt.Errorf("recording: fail after quota cap: %w", err)
			} else {
				finalRec = rec
				finalErr = ErrQuotaExceeded
			}
		}

	case pErr != nil:
		if persisted > 0 {
			rec, err := a.parent.store.FinalizeVoiceSessionRecording(
				sctx, a.rec.ID, endedAt, a.persistedDurMs.Load(), speakers, pErr.Error(), expiresAt,
			)
			if err != nil {
				finalErr = fmt.Errorf("recording: finalize after error: %w", err)
			} else {
				finalRec = rec
			}
		} else {
			rec, err := a.parent.store.FailVoiceSessionRecording(
				sctx, a.rec.ID, endedAt, pErr.Error(), expiresAt,
			)
			if err != nil {
				finalErr = fmt.Errorf("recording: fail after error: %w", err)
			} else {
				finalRec = rec
				finalErr = pErr
			}
		}

	case persisted > 0:
		rec, err := a.parent.store.FinalizeVoiceSessionRecording(
			sctx, a.rec.ID, endedAt, a.ogg.DurationMs(), speakers, "", expiresAt,
		)
		if err != nil {
			finalErr = fmt.Errorf("recording: finalize row: %w", err)
		} else {
			finalRec = rec
		}

	default:
		rec, err := a.parent.store.FailVoiceSessionRecording(
			sctx, a.rec.ID, endedAt, "recording produced no audio chunks", expiresAt,
		)
		if err != nil {
			finalErr = fmt.Errorf("recording: fail empty recording: %w", err)
		} else {
			finalRec = rec
		}
	}

	a.resMu.Lock()
	a.finalRec = finalRec
	a.finalErr = finalErr
	a.resMu.Unlock()
}

func clamp16(v int32) int16 {
	switch {
	case v > 32767:
		return 32767
	case v < -32768:
		return -32768
	default:
		return int16(v)
	}
}

func randomOggSerial() uint32 {
	var b [4]byte
	if _, err := rand.Read(b[:]); err == nil {
		if s := binary.LittleEndian.Uint32(b[:]); s != 0 {
			return s
		}
	}
	return 0x47585243 // "GXRC" fallback
}

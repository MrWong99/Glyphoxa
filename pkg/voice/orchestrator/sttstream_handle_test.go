package orchestrator_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/stt"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// handleTestStream is a thread-safe [stt.Stream] for black-box StreamManager
// utterance-handle tests: it records sent frames and commits, exposes the
// adapter's OnPartial and OnClosed callbacks, and supports scripted send/commit
// errors or pending commits.
type handleTestStream struct {
	mu        sync.Mutex
	sent      []audio.Frame
	commits   int
	closed    bool
	sendErr   error
	commitErr error
	result    *stt.CommitResult
	onPartial func(string)
	onClosed  func(error)
}

func (s *handleTestStream) Send(frame audio.Frame) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendErr != nil {
		return s.sendErr
	}
	s.sent = append(s.sent, frame)
	return nil
}

func (s *handleTestStream) Commit() (<-chan stt.CommitResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commits++
	if s.commitErr != nil {
		return nil, s.commitErr
	}
	ch := make(chan stt.CommitResult, 1)
	if s.result != nil {
		ch <- *s.result
	}
	return ch, nil
}

func (s *handleTestStream) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

func (s *handleTestStream) emitPartial(text string) {
	s.mu.Lock()
	cb := s.onPartial
	s.mu.Unlock()
	if cb != nil {
		cb(text)
	}
}

func (s *handleTestStream) closeFromProvider(cause error) {
	s.mu.Lock()
	cb := s.onClosed
	s.mu.Unlock()
	if cb != nil {
		cb(cause)
	}
}

func (s *handleTestStream) sentCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

func (s *handleTestStream) commitCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commits
}

func (s *handleTestStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// handleTestRecognizer hands out fresh [handleTestStream] instances on each
// OpenStream call and signals their indices on opened.
type handleTestRecognizer struct {
	mu      sync.Mutex
	streams []*handleTestStream
	opened  chan int
	nextRes func(idx int) *stt.CommitResult
}

func newHandleTestRecognizer() *handleTestRecognizer {
	return &handleTestRecognizer{
		opened: make(chan int, 64),
		nextRes: func(int) *stt.CommitResult {
			return &stt.CommitResult{Transcript: stt.Transcript{Text: "committed"}}
		},
	}
}

func (r *handleTestRecognizer) OpenStream(_ context.Context, cfg stt.StreamConfig) (stt.Stream, error) {
	r.mu.Lock()
	idx := len(r.streams)
	res := r.nextRes(idx)
	s := &handleTestStream{
		result:    res,
		onPartial: cfg.OnPartial,
		onClosed:  cfg.OnClosed,
	}
	r.streams = append(r.streams, s)
	r.mu.Unlock()
	select {
	case r.opened <- idx:
	default:
	}
	return s, nil
}

func (r *handleTestRecognizer) session(idx int) *handleTestStream {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.streams[idx]
}

func (r *handleTestRecognizer) awaitOpen(t *testing.T) int {
	t.Helper()
	select {
	case idx := <-r.opened:
		return idx
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OpenStream")
		return -1
	}
}

// handleMetricsSpy captures STTAudioSeconds, STTRequest, and STTFinal calls.
type handleMetricsSpy struct {
	observe.Discard
	mu       sync.Mutex
	audio    []time.Duration
	requests int
	finals   []struct {
		transport observe.STTTransport
		reason    observe.STTFinalReason
	}
}

func (s *handleMetricsSpy) STTAudioSeconds(_ observe.Provider, d time.Duration) {
	s.mu.Lock()
	s.audio = append(s.audio, d)
	s.mu.Unlock()
}

func (s *handleMetricsSpy) STTRequest(observe.Provider, time.Duration) {
	s.mu.Lock()
	s.requests++
	s.mu.Unlock()
}

func (s *handleMetricsSpy) STTFinal(_ observe.Provider, tr observe.STTTransport, why observe.STTFinalReason) {
	s.mu.Lock()
	s.finals = append(s.finals, struct {
		transport observe.STTTransport
		reason    observe.STTFinalReason
	}{tr, why})
	s.mu.Unlock()
}

func handleFrame(t *testing.T, marker int16) audio.Frame {
	t.Helper()
	samples := make([]int16, 512)
	samples[0] = marker
	f, err := audio.NewFrame(samples, 16000, 32)
	if err != nil {
		t.Fatalf("audio.NewFrame: %v", err)
	}
	return f
}

// TestUtteranceHandle_MidSocketDeathFallsBackWithoutSplitting pins the core #454
// contract directly at the public StreamManager/Utterance seam (no Segmenter, no
// white-box access): if the socket dies mid-utterance and redials before End, the
// in-flight Utterance sends nothing to the fresh session, bills only the accepted
// audio, and returns a nil PendingCommit (batch fallback) while the next Utterance
// streams cleanly on the fresh session.
func TestUtteranceHandle_MidSocketDeathFallsBackWithoutSplitting(t *testing.T) {
	rec := newHandleTestRecognizer()
	spy := &handleMetricsSpy{}
	bus := voiceevent.NewBus()
	var partials []voiceevent.STTPartial
	var partialsMu sync.Mutex
	voiceevent.On(bus, func(e voiceevent.STTPartial) {
		partialsMu.Lock()
		partials = append(partials, e)
		partialsMu.Unlock()
	})

	sm := orchestrator.NewStreamManager(rec,
		orchestrator.WithPreRoll(2),
		orchestrator.WithStreamBackoff(time.Millisecond, 10*time.Millisecond),
		orchestrator.WithStreamMetrics(spy, observe.ProviderElevenLabs))
	t.Cleanup(sm.Bind(t.Context(), bus))
	if idx := rec.awaitOpen(t); idx != 0 {
		t.Fatalf("first dial opened session %d, want 0", idx)
	}
	if !sm.WaitStreamUp(2 * time.Second) {
		t.Fatal("initial stream never came up")
	}

	sm.IdleFrame(handleFrame(t, 1))
	u1 := sm.Begin(time.Now())
	u1.Send(handleFrame(t, 2))
	rec.session(0).emitPartial("hel")

	// Socket dies mid-utterance and redials before u1 finishes.
	rec.session(0).closeFromProvider(&stt.StreamError{Code: stt.CodeTransport, Fatal: true, Err: errors.New("eof")})
	if idx := rec.awaitOpen(t); idx != 1 {
		t.Fatalf("redial opened session %d, want 1", idx)
	}
	if !sm.WaitStreamUp(2 * time.Second) {
		t.Fatal("redialed stream never came up")
	}

	// Trailing frames on u1 must never land on the fresh session.
	u1.Send(handleFrame(t, 3))
	u1.Send(handleFrame(t, 4))
	if got := rec.session(1).sentCount(); got != 0 {
		t.Fatalf("fresh session received %d frames from dead utterance, want 0", got)
	}

	// End signals batch fallback (nil PendingCommit) and nil.Await() is ok=false.
	pc1 := u1.End()
	if pc1 != nil {
		t.Fatal("u1.End() returned non-nil after mid-utterance socket death; want nil for batch fallback")
	}
	if _, ok := pc1.Await(); ok {
		t.Fatal("nil PendingCommit.Await() returned ok=true, want false")
	}
	if got := rec.session(1).commitCount(); got != 0 {
		t.Fatalf("fresh session committed %d times for dead utterance, want 0", got)
	}

	// The next utterance streams cleanly on session 1, and a stale partial from
	// session 0 must not pollute u2.
	u2 := sm.Begin(time.Now())
	u2.Send(handleFrame(t, 5))
	rec.session(0).emitPartial("stale from dead session")
	rec.session(1).emitPartial("fresh partial")

	pc2 := u2.End()
	if pc2 == nil {
		t.Fatal("u2.End() returned nil on the redialed session")
	}
	tr, ok := pc2.Await()
	if !ok || tr.Text != "committed" {
		t.Fatalf("pc2.Await() = (%+v, %v), want (committed, true)", tr, ok)
	}

	partialsMu.Lock()
	gotPartials := append([]voiceevent.STTPartial(nil), partials...)
	partialsMu.Unlock()
	if len(gotPartials) != 2 || gotPartials[0].UtteranceID != u1.ID() || gotPartials[1].UtteranceID != u2.ID() || gotPartials[1].Text != "fresh partial" {
		t.Fatalf("partials = %+v, want [u1:'hel', u2:'fresh partial'] with stale partial dropped", gotPartials)
	}

	spy.mu.Lock()
	defer spy.mu.Unlock()
	if len(spy.audio) != 2 || spy.audio[0] != 2*32*time.Millisecond || spy.audio[1] != 32*time.Millisecond {
		t.Errorf("STTAudioSeconds = %v, want [64ms (1 pre-roll + 1 voiced), 32ms]", spy.audio)
	}
	if len(spy.finals) != 2 ||
		spy.finals[0].transport != observe.STTTransportBatchFallback || spy.finals[0].reason != observe.STTFinalStreamDied ||
		spy.finals[1].transport != observe.STTTransportStream || spy.finals[1].reason != observe.STTFinalCommitted {
		t.Errorf("STTFinal = %+v, want [batch_fallback/stream_died, stream/committed]", spy.finals)
	}
}

// TestUtteranceHandle_OrderingAndIdempotency pins the type-level safety
// guarantees: Send after End is a no-op, End is idempotent (no double-commit or
// double-metering), Await is idempotent under concurrent calls, and nil receivers
// are safe.
func TestUtteranceHandle_OrderingAndIdempotency(t *testing.T) {
	// Nil receivers are safe no-ops.
	var nilUtter *orchestrator.Utterance
	if nilUtter.ID() != "" {
		t.Errorf("nil Utterance.ID() = %q, want empty", nilUtter.ID())
	}
	nilUtter.Send(handleFrame(t, 1))
	if nilUtter.End() != nil {
		t.Error("nil Utterance.End() != nil")
	}
	var nilCommit *orchestrator.PendingCommit
	if nilCommit.UtteranceID() != "" {
		t.Errorf("nil PendingCommit.UtteranceID() = %q, want empty", nilCommit.UtteranceID())
	}
	if _, ok := nilCommit.Await(); ok {
		t.Error("nil PendingCommit.Await() ok=true, want false")
	}

	rec := newHandleTestRecognizer()
	spy := &handleMetricsSpy{}
	sm := orchestrator.NewStreamManager(rec,
		orchestrator.WithStreamMetrics(spy, observe.ProviderElevenLabs))
	t.Cleanup(sm.Bind(t.Context(), voiceevent.NewBus()))
	rec.awaitOpen(t)
	if !sm.WaitStreamUp(2 * time.Second) {
		t.Fatal("stream never came up")
	}

	u := sm.Begin(time.Now())
	u.Send(handleFrame(t, 1))
	pc := u.End()
	if pc == nil {
		t.Fatal("first End() returned nil")
	}

	// Send after End and a second End must both be no-ops.
	u.Send(handleFrame(t, 2))
	if pc2 := u.End(); pc2 != nil {
		t.Fatal("second End() returned non-nil; want nil (idempotent)")
	}
	if got := rec.session(0).sentCount(); got != 1 {
		t.Errorf("Send after End sent %d frames total, want 1", got)
	}
	if got := rec.session(0).commitCount(); got != 1 {
		t.Errorf("second End issued %d commits total, want 1", got)
	}

	// Concurrent Await calls on the same PendingCommit resolve once and share the result.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tr, ok := pc.Await()
			if !ok || tr.Text != "committed" {
				t.Errorf("concurrent Await = (%+v, %v), want (committed, true)", tr, ok)
			}
		}()
	}
	wg.Wait()

	spy.mu.Lock()
	defer spy.mu.Unlock()
	if len(spy.audio) != 1 || spy.audio[0] != 32*time.Millisecond {
		t.Errorf("STTAudioSeconds = %v, want exactly one 32ms span", spy.audio)
	}
	if spy.requests != 1 {
		t.Errorf("STTRequest count = %d, want 1 across concurrent Await calls", spy.requests)
	}
	if len(spy.finals) != 1 {
		t.Errorf("STTFinal count = %d, want 1", len(spy.finals))
	}
}

// TestUtteranceHandle_SupersedingOpenUtteranceRetiresOrphanedAudio pins that if
// a caller begins a new utterance while an earlier one streamed audio and was
// never ended, the abandoned session is retired so uncommitted audio cannot bleed
// into the new utterance, and stale calls on the old handle are harmless.
func TestUtteranceHandle_SupersedingOpenUtteranceRetiresOrphanedAudio(t *testing.T) {
	rec := newHandleTestRecognizer()
	sm := orchestrator.NewStreamManager(rec,
		orchestrator.WithStreamBackoff(time.Millisecond, 10*time.Millisecond))
	t.Cleanup(sm.Bind(t.Context(), voiceevent.NewBus()))
	rec.awaitOpen(t)
	if !sm.WaitStreamUp(2 * time.Second) {
		t.Fatal("stream never came up")
	}

	u1 := sm.Begin(time.Now())
	u1.Send(handleFrame(t, 1)) // audio sits uncommitted on session 0

	// Begin u2 without ending u1: session 0 is retired and u2 falls back to batch.
	u2 := sm.Begin(time.Now())
	if pc := u2.End(); pc != nil {
		t.Fatal("u2 streamed on a session holding u1's uncommitted audio; want batch fallback")
	}
	// Late Send/End on superseded u1 cannot commit or touch a fresh session.
	u1.Send(handleFrame(t, 2))
	if pc := u1.End(); pc != nil {
		t.Fatal("superseded u1.End() returned non-nil; want nil")
	}

	if idx := rec.awaitOpen(t); idx != 1 {
		t.Fatalf("redial after abandoned utterance opened session %d, want 1", idx)
	}
	deadline := time.Now().Add(time.Second)
	for !rec.session(0).isClosed() {
		if time.Now().After(deadline) {
			t.Fatal("orphaned session 0 was never closed")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestUtteranceHandle_ConcurrentLifecycleUnderRace exercises concurrent audio-loop
// handle operations (IdleFrame, Begin, Send, End), async worker Await calls, and
// adapter callbacks (OnPartial, OnClosed) under -race to verify there are no data
// races, panics, or deadlocks across repeated mid-utterance deaths and redials.
func TestUtteranceHandle_ConcurrentLifecycleUnderRace(t *testing.T) {
	rec := newHandleTestRecognizer()
	sm := orchestrator.NewStreamManager(rec,
		orchestrator.WithPreRoll(3),
		orchestrator.WithStreamBackoff(time.Millisecond, 5*time.Millisecond),
		orchestrator.WithCommitTimeout(50*time.Millisecond))
	bus := voiceevent.NewBus()
	var partialCount atomic.Int64
	voiceevent.On(bus, func(voiceevent.STTPartial) { partialCount.Add(1) })
	t.Cleanup(sm.Bind(t.Context(), bus))
	rec.awaitOpen(t)

	// Background chaos goroutine firing partials and periodic socket deaths.
	done := make(chan struct{})
	var chaosWG sync.WaitGroup
	chaosWG.Add(1)
	go func() {
		defer chaosWG.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			rec.mu.Lock()
			n := len(rec.streams)
			var last *handleTestStream
			if n > 0 {
				last = rec.streams[n-1]
			}
			rec.mu.Unlock()
			if last != nil {
				last.emitPartial("partial")
				if n%2 == 1 {
					last.closeFromProvider(&stt.StreamError{Code: stt.CodeTransport, Fatal: true, Err: errors.New("chaos close")})
				}
			}
			time.Sleep(time.Millisecond)
		}
	}()

	// Async transcription worker awaiting PendingCommits concurrently with the audio loop.
	commits := make(chan *orchestrator.PendingCommit, 32)
	var workerWG sync.WaitGroup
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		for pc := range commits {
			_, _ = pc.Await()
		}
	}()

	for i := range 25 {
		sm.IdleFrame(handleFrame(t, int16(i)))
		u := sm.Begin(time.Now())
		for j := range 4 {
			u.Send(handleFrame(t, int16(i*10+j)))
		}
		if pc := u.End(); pc != nil {
			commits <- pc
		}
		// Duplicate End and late Send under concurrency must stay safe.
		u.Send(handleFrame(t, 99))
		if u.End() != nil {
			t.Errorf("utterance %d: second End() returned non-nil", i)
		}
	}

	close(commits)
	workerWG.Wait()
	close(done)
	chaosWG.Wait()
}

package orchestrator

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
	"github.com/MrWong99/Glyphoxa/pkg/voice/stt"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// fakeStream is a scriptable [stt.Stream] for StreamManager unit tests: it records
// the frames it is Sent and how many times it is Committed, can be told to fail
// Send, and resolves each Commit with a preset result (or leaves it pending for the
// commit-timeout path).
type fakeStream struct {
	mu        sync.Mutex
	sent      []audio.Frame
	commits   int
	closed    bool
	sendErr   error                 // returned by Send once set
	commitErr error                 // returned by Commit once set (the synchronous failure)
	result    *stt.CommitResult     // resolves each Commit; nil leaves the commit pending
	pending   chan stt.CommitResult // the last Commit's channel, for a test to resolve
	onPartial func(string)
}

func (f *fakeStream) Send(frame audio.Frame) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sent = append(f.sent, frame)
	return nil
}

func (f *fakeStream) Commit() (<-chan stt.CommitResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commits++
	if f.commitErr != nil {
		return nil, f.commitErr
	}
	ch := make(chan stt.CommitResult, 1)
	if f.result != nil {
		ch <- *f.result
	}
	f.pending = ch
	return ch, nil
}

func (f *fakeStream) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func (f *fakeStream) sentFrames() []audio.Frame {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]audio.Frame(nil), f.sent...)
}

func (f *fakeStream) commitCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.commits
}

func (f *fakeStream) emitPartial(text string) {
	f.mu.Lock()
	cb := f.onPartial
	f.mu.Unlock()
	if cb != nil {
		cb(text)
	}
}

// fakeStreamingRecognizer hands out a scripted [fakeStream] (or a dial error) and
// counts OpenStream calls; it wires each session's OnPartial back onto the stream
// so a test can drive partials through the adapter's callback path.
type fakeStreamingRecognizer struct {
	mu      sync.Mutex
	opens   int
	stream  *fakeStream
	openErr error
	lastCfg stt.StreamConfig
}

func (r *fakeStreamingRecognizer) OpenStream(_ context.Context, cfg stt.StreamConfig) (stt.Stream, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.opens++
	r.lastCfg = cfg
	if r.openErr != nil {
		return nil, r.openErr
	}
	if r.stream != nil {
		r.stream.mu.Lock()
		r.stream.onPartial = cfg.OnPartial
		r.stream.mu.Unlock()
	}
	return r.stream, nil
}

func (r *fakeStreamingRecognizer) openCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.opens
}

// spyStage records STTRequest and provider-call/error invocations; every other
// StageRecorder method is the no-op from the embedded Discard.
type spyStage struct {
	observe.Discard
	mu           sync.Mutex
	sttRequests  int
	lastProvider observe.Provider
	calls        []spyProviderCall
	errs         int
	audio        []time.Duration // #127 STTAudioSeconds durations
	finals       []spyFinal      // #702 STTFinal transport/reason counts
}

// spyFinal is one captured STTFinal's bounded labels.
type spyFinal struct {
	transport observe.STTTransport
	reason    observe.STTFinalReason
}

func (s *spyStage) STTFinal(_ observe.Provider, tr observe.STTTransport, why observe.STTFinalReason) {
	s.mu.Lock()
	s.finals = append(s.finals, spyFinal{transport: tr, reason: why})
	s.mu.Unlock()
}

func (s *spyStage) finalCounts() []spyFinal {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]spyFinal(nil), s.finals...)
}

// spyProviderCall is one captured ProviderCall's bounded labels.
type spyProviderCall struct {
	stage    observe.Stage
	provider observe.Provider
	outcome  observe.Outcome
}

func (s *spyStage) STTRequest(p observe.Provider, _ time.Duration) {
	s.mu.Lock()
	s.sttRequests++
	s.lastProvider = p
	s.mu.Unlock()
}

func (s *spyStage) ProviderCall(stage observe.Stage, p observe.Provider, o observe.Outcome) {
	s.mu.Lock()
	s.calls = append(s.calls, spyProviderCall{stage: stage, provider: p, outcome: o})
	s.mu.Unlock()
}

func (s *spyStage) ProviderError(observe.Stage, observe.Provider) {
	s.mu.Lock()
	s.errs++
	s.mu.Unlock()
}

func (s *spyStage) STTAudioSeconds(_ observe.Provider, d time.Duration) {
	s.mu.Lock()
	s.audio = append(s.audio, d)
	s.mu.Unlock()
}

func (s *spyStage) audioSeconds() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.audio...)
}

func (s *spyStage) requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sttRequests
}

func (s *spyStage) providerCalls() ([]spyProviderCall, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]spyProviderCall(nil), s.calls...), s.errs
}

// streamFrame builds a 32 ms / 16 kHz frame with marker written to sample 0, so a
// test can read back which frame reached the stream and in what order.
func streamFrame(t *testing.T, marker int16) audio.Frame {
	t.Helper()
	s := make([]int16, 512)
	s[0] = marker
	f, err := audio.NewFrame(s, streamSampleRate, 32)
	if err != nil {
		t.Fatalf("audio.NewFrame: %v", err)
	}
	return f
}

// bindFakeStream binds m against a recognizer serving fs on bus and waits for
// the eager dial to install fs.
func bindFakeStream(t *testing.T, fs *fakeStream, bus *voiceevent.Bus, opts ...StreamManagerOption) *StreamManager {
	t.Helper()
	if bus == nil {
		bus = voiceevent.NewBus()
	}
	m := NewStreamManager(&fakeStreamingRecognizer{stream: fs}, opts...)
	t.Cleanup(m.Bind(t.Context(), bus))
	if !m.WaitStreamUp(2 * time.Second) {
		t.Fatal("eager dial never installed the fake stream")
	}
	return m
}

// TestStreamManager_BeginSendsPreRollThenLiveFrames pins the per-utterance wire
// contract: idle frames only fill the pre-roll ring (silence is not billed);
// Begin streams the ring first, in order; voiced frames follow via Send;
// and End requests exactly one manual commit for a live utterance.
func TestStreamManager_BeginSendsPreRollThenLiveFrames(t *testing.T) {
	fs := &fakeStream{result: &stt.CommitResult{Transcript: stt.Transcript{Text: "ok"}}}
	m := bindFakeStream(t, fs, nil, WithPreRoll(3))

	m.IdleFrame(streamFrame(t, 1))
	m.IdleFrame(streamFrame(t, 2))
	if got := len(fs.sentFrames()); got != 0 {
		t.Fatalf("idle frames streamed %d frames; want 0 (silence must not be billed)", got)
	}

	u := m.Begin(time.Now())
	if u.ID() == "" {
		t.Fatal("Begin returned an utterance with an empty id")
	}
	u.Send(streamFrame(t, 9))

	sent := fs.sentFrames()
	if len(sent) != 3 {
		t.Fatalf("streamed %d frames; want 3 (2 pre-roll + 1 voiced)", len(sent))
	}
	markers := []int16{sent[0].Samples()[0], sent[1].Samples()[0], sent[2].Samples()[0]}
	want := []int16{1, 2, 9}
	for i := range want {
		if markers[i] != want[i] {
			t.Fatalf("streamed frame order = %v, want %v (pre-roll ring in order, then voiced)", markers, want)
		}
	}

	commit := u.End()
	if commit == nil {
		t.Fatal("End = nil; want a PendingCommit for a live utterance")
	}
	if commit.UtteranceID() != u.ID() {
		t.Errorf("PendingCommit.UtteranceID = %q, want %q", commit.UtteranceID(), u.ID())
	}
	if fs.commitCount() != 1 {
		t.Errorf("Commit called %d times; want exactly 1", fs.commitCount())
	}
}

// TestStreamManager_MetersStreamedAudioSecondsAtEndUtterance is the #127 streaming
// AC (ADR-0045/0042): End meters the voiced+pre-roll duration accumulated
// for the utterance — (P pre-roll + M voiced) × 32ms — recorded once per utterance,
// regardless of the commit outcome (audio sent is audio billed).
func TestStreamManager_MetersStreamedAudioSecondsAtEndUtterance(t *testing.T) {
	spy := &spyStage{}
	fs := &fakeStream{result: &stt.CommitResult{Transcript: stt.Transcript{Text: "ok"}}}
	m := bindFakeStream(t, fs, nil,
		WithPreRoll(2), WithStreamMetrics(spy, observe.ProviderElevenLabs))

	m.IdleFrame(streamFrame(t, 1))
	m.IdleFrame(streamFrame(t, 2)) // 2 pre-roll frames
	u := m.Begin(time.Now())
	u.Send(streamFrame(t, 3))
	u.Send(streamFrame(t, 4))
	u.Send(streamFrame(t, 5)) // 3 voiced frames
	if commit := u.End(); commit == nil {
		t.Fatal("End returned nil on a healthy utterance")
	}

	got := spy.audioSeconds()
	if len(got) != 1 || got[0] != 5*32*time.Millisecond {
		t.Errorf("stt_audio_seconds = %v, want one 160ms span ((2 pre-roll + 3 voiced)×32ms)", got)
	}
}

// TestStreamManager_MetersOnlyStreamedAudioWhenUtteranceDies pins the truthful
// billing on a mid-utterance death (ADR-0045): only the frames the provider actually
// accepted before the death are billed by the streaming path (the batch fallback then
// bills its own clip — both calls billed). Here 2 pre-roll frames stream, then a fatal
// voiced send kills the utterance, so End meters exactly 2×32ms and returns nil
// (the batch-fallback signal).
func TestStreamManager_MetersOnlyStreamedAudioWhenUtteranceDies(t *testing.T) {
	spy := &spyStage{}
	fs := &fakeStream{}
	m := bindFakeStream(t, fs, nil,
		WithPreRoll(2), WithStreamMetrics(spy, observe.ProviderElevenLabs))

	m.IdleFrame(streamFrame(t, 1))
	m.IdleFrame(streamFrame(t, 2))
	u := m.Begin(time.Now()) // 2 pre-roll frames stream OK (sendErr still nil)

	// The websocket dies before the first voiced frame.
	fs.mu.Lock()
	fs.sendErr = &stt.StreamError{Code: stt.CodeTransport, Fatal: true, Err: errors.New("ws dead")}
	fs.mu.Unlock()
	u.Send(streamFrame(t, 3)) // fails → utterance dead

	if commit := u.End(); commit != nil {
		t.Fatal("End returned non-nil after a fatal send; want batch fallback (nil)")
	}
	got := spy.audioSeconds()
	if len(got) != 1 || got[0] != 2*32*time.Millisecond {
		t.Errorf("stt_audio_seconds = %v, want one 64ms span (only the 2 pre-roll frames the provider accepted)", got)
	}
}

// TestStreamManager_PureBatchUtteranceMetersNoStreamedAudio pins that an utterance
// that never streamed (session down at begin) bills nothing on the streaming path —
// the batch path bills the whole clip instead (no double count when nothing streamed).
func TestStreamManager_PureBatchUtteranceMetersNoStreamedAudio(t *testing.T) {
	spy := &spyStage{}
	m := NewStreamManager(&fakeStreamingRecognizer{},
		WithPreRoll(2), WithStreamMetrics(spy, observe.ProviderElevenLabs))

	m.IdleFrame(streamFrame(t, 1))
	u := m.Begin(time.Now()) // pure batch: nothing streamed
	u.Send(streamFrame(t, 2))
	if commit := u.End(); commit != nil {
		t.Fatal("End returned non-nil with no session; want batch (nil)")
	}
	if got := spy.audioSeconds(); len(got) != 0 {
		t.Errorf("stt_audio_seconds on a pure-batch utterance = %v, want none (batch path bills it)", got)
	}
}

// TestStreamManager_IdleFrameRingIsBounded pins that the pre-roll ring keeps only
// the most recent preRoll frames (a paused speaker leaves unbounded idle silence).
func TestStreamManager_IdleFrameRingIsBounded(t *testing.T) {
	fs := &fakeStream{}
	m := bindFakeStream(t, fs, nil, WithPreRoll(2))

	for i := int16(1); i <= 5; i++ {
		m.IdleFrame(streamFrame(t, i))
	}
	u := m.Begin(time.Now())
	defer u.End()

	sent := fs.sentFrames()
	if len(sent) != 2 {
		t.Fatalf("pre-roll streamed %d frames; want 2 (bounded ring)", len(sent))
	}
	if sent[0].Samples()[0] != 4 || sent[1].Samples()[0] != 5 {
		t.Errorf("pre-roll = [%d %d], want the two most recent idle frames [4 5]",
			sent[0].Samples()[0], sent[1].Samples()[0])
	}
}

// TestStreamManager_PublishesPartialsWithDedupe pins the STTPartial contract:
// interim texts publish with the utterance id, a consecutive duplicate is deduped,
// and once the utterance is ended no further partial publishes (no open utterance
// to attribute it to).
func TestStreamManager_PublishesPartialsWithDedupe(t *testing.T) {
	bus := voiceevent.NewBus()
	var partials []voiceevent.STTPartial
	voiceevent.On(bus, func(e voiceevent.STTPartial) { partials = append(partials, e) })

	fs := &fakeStream{result: &stt.CommitResult{Transcript: stt.Transcript{Text: "hello"}}}
	m := bindFakeStream(t, fs, bus)

	u := m.Begin(time.Now())
	fs.emitPartial("he")
	fs.emitPartial("he") // consecutive duplicate → deduped
	fs.emitPartial("hello")

	if len(partials) != 2 {
		t.Fatalf("published %d partials; want 2 (consecutive duplicate deduped)", len(partials))
	}
	if partials[0].Text != "he" || partials[1].Text != "hello" {
		t.Errorf("partial texts = [%q %q], want [he hello]", partials[0].Text, partials[1].Text)
	}
	if partials[0].UtteranceID != u.ID() || partials[1].UtteranceID != u.ID() {
		t.Errorf("partials not stamped with the utterance id %q", u.ID())
	}

	u.End()
	fs.emitPartial("late")
	if len(partials) != 2 {
		t.Errorf("a partial published after End (%d total); want dropped (no open utterance)", len(partials))
	}
}

// TestStreamManager_SendFailureMakesUtteranceBatch pins mid-utterance stream death
// (AC): a fatal send drops the dead session, nudges the maintainer, and forces the
// utterance onto the batch path (End returns nil), so no in-flight utterance is lost.
func TestStreamManager_SendFailureMakesUtteranceBatch(t *testing.T) {
	fs := &fakeStream{sendErr: &stt.StreamError{Code: stt.CodeTransport, Fatal: true, Err: errors.New("ws dead")}}
	m := NewStreamManager(&fakeStreamingRecognizer{})
	m.stream = fs

	u := m.Begin(time.Now())
	u.Send(streamFrame(t, 1))

	if commit := u.End(); commit != nil {
		t.Fatal("End returned non-nil after a fatal send; want batch fallback (nil)")
	}
	m.mu.Lock()
	s := m.stream
	m.mu.Unlock()
	if s != nil {
		t.Error("a fatal send did not drop the dead session")
	}
	select {
	case <-m.poke:
	default:
		t.Error("a fatal send did not poke the maintainer to re-establish")
	}
}

// TestStreamManager_StreamDownAtBeginIsBatch pins the "stream down at speech_start"
// AC: the utterance is pure batch (no mid-utterance catch-up) and the maintainer is
// nudged to heal in the background.
func TestStreamManager_StreamDownAtBeginIsBatch(t *testing.T) {
	m := NewStreamManager(&fakeStreamingRecognizer{})

	u := m.Begin(time.Now())
	u.Send(streamFrame(t, 1)) // no-op: utterance already batch
	if commit := u.End(); commit != nil {
		t.Fatal("End returned non-nil with no session; want batch (nil)")
	}
	select {
	case <-m.poke:
	default:
		t.Error("a stream-down begin did not nudge the maintainer")
	}
}

// TestStreamManager_AwaitCommitSuccess pins the happy path: a resolved commit
// yields the committed transcript (ok=true), records one stt_request span, and
// resets the backoff (a healthy session forgives past failures).
func TestStreamManager_AwaitCommitSuccess(t *testing.T) {
	spy := &spyStage{}
	fs := &fakeStream{result: &stt.CommitResult{Transcript: stt.Transcript{Text: "roll a d20"}}}
	m := bindFakeStream(t, fs, nil,
		WithStreamMetrics(spy, observe.ProviderElevenLabs),
		WithStreamBackoff(time.Second, 30*time.Second),
		WithCommitTimeout(time.Second))
	m.mu.Lock()
	m.backoff = 8 * time.Second // grown by prior failures
	m.mu.Unlock()

	u := m.Begin(time.Now())
	u.Send(streamFrame(t, 1))
	tr, ok := u.End().Await()
	if !ok || tr.Text != "roll a d20" {
		t.Fatalf("Await = (%q, %v); want (roll a d20, true)", tr.Text, ok)
	}
	if spy.requests() != 1 {
		t.Errorf("stt_request recorded %d times; want exactly 1 per streamed commit", spy.requests())
	}
	if spy.lastProvider != observe.ProviderElevenLabs {
		t.Errorf("stt_request provider = %q, want elevenlabs", spy.lastProvider)
	}
	// #125: a resolved commit moves provider_calls with outcome=ok and no errors.
	calls, errs := spy.providerCalls()
	wantOK := spyProviderCall{stage: observe.StageSTT, provider: observe.ProviderElevenLabs, outcome: observe.OutcomeOK}
	if len(calls) != 1 || calls[0] != wantOK {
		t.Errorf("provider_calls = %+v, want one %+v", calls, wantOK)
	}
	if errs != 0 {
		t.Errorf("provider_errors = %d on a healthy commit, want 0", errs)
	}
	m.mu.Lock()
	b := m.backoff
	m.mu.Unlock()
	if b != time.Second {
		t.Errorf("backoff after a successful commit = %v, want reset to the initial 1s", b)
	}
}

// TestStreamManager_AwaitCommitEmptyIsFinal pins insufficient_audio parity: an
// empty committed transcript with a nil error is a SUCCESS (ok=true, empty text),
// not a fallback — the batch path publishes an empty STTFinal too.
func TestStreamManager_AwaitCommitEmptyIsFinal(t *testing.T) {
	fs := &fakeStream{result: &stt.CommitResult{Transcript: stt.Transcript{Text: ""}}}
	m := bindFakeStream(t, fs, nil, WithCommitTimeout(time.Second))

	u := m.Begin(time.Now())
	tr, ok := u.End().Await()
	if !ok {
		t.Fatal("empty commit treated as a fallback; want ok=true (empty text is a valid final)")
	}
	if tr.Text != "" {
		t.Errorf("empty commit text = %q, want empty", tr.Text)
	}
}

// TestStreamManager_AwaitCommitTimesOut pins the commit-timeout guard (R2): a
// stalled pending commit falls back to batch (ok=false) rather than wedging the
// worker, and it STILL records an stt_request span — a stalled provider is exactly
// what the series surfaces (batch parity).
func TestStreamManager_AwaitCommitTimesOut(t *testing.T) {
	spy := &spyStage{}
	fs := &fakeStream{} // Commit never resolves
	m := bindFakeStream(t, fs, nil,
		WithStreamMetrics(spy, observe.ProviderElevenLabs),
		WithCommitTimeout(20*time.Millisecond))

	u := m.Begin(time.Now())
	u.Send(streamFrame(t, 1))
	pc := u.End()
	if pc == nil {
		t.Fatal("End returned nil on a live utterance")
	}

	start := time.Now()
	if _, ok := pc.Await(); ok {
		t.Fatal("Await ok=true on a stalled commit; want false → batch fallback")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Await blocked %v; the commit timeout did not fire", elapsed)
	}
	if spy.requests() != 1 {
		t.Errorf("commit timeout recorded %d stt_request spans, want 1 (a stalled provider is a recorded round-trip)", spy.requests())
	}
	// #125: a stalled commit moves provider_calls with outcome=timeout PLUS one error.
	calls, errs := spy.providerCalls()
	wantTimeout := spyProviderCall{stage: observe.StageSTT, provider: observe.ProviderElevenLabs, outcome: observe.OutcomeTimeout}
	if len(calls) != 1 || calls[0] != wantTimeout {
		t.Errorf("provider_calls = %+v, want one %+v", calls, wantTimeout)
	}
	if errs != 1 {
		t.Errorf("provider_errors = %d on a commit timeout, want 1", errs)
	}
}

// TestStreamManager_AwaitCommitTimeout_RetiresSessionAndRedials is #639 A: a
// commit the provider never answers (e.g. it replied with a droppable error frame
// instead) stays at the head of the adapter's FIFO, so every later commit would
// resolve one slot behind. The timeout therefore retires the session that ISSUED
// the commit — dropped, closed, maintainer nudged to redial — but never a newer
// session the maintainer already installed.
func TestStreamManager_AwaitCommitTimeout_RetiresSessionAndRedials(t *testing.T) {
	stale := &fakeStream{} // Commit leaves the commit pending forever
	m := NewStreamManager(&fakeStreamingRecognizer{}, WithCommitTimeout(20*time.Millisecond))
	m.stream = stale

	u := m.Begin(time.Now())
	u.Send(streamFrame(t, 1))
	c := u.End()
	if c == nil {
		t.Fatal("End returned nil on a live utterance")
	}
	if _, ok := c.Await(); ok {
		t.Fatal("Await ok=true on a never-answered commit; want the batch fallback")
	}
	m.mu.Lock()
	cur := m.stream
	m.mu.Unlock()
	if cur != nil {
		t.Fatal("the desynchronized session is still installed; the next commit would resolve against the wrong FIFO slot")
	}
	select {
	case <-m.poke:
	default:
		t.Error("the maintainer was not nudged to redial after retiring the session")
	}
	deadline := time.Now().Add(time.Second)
	for !stale.isClosed() {
		if time.Now().After(deadline) {
			t.Fatal("the retired session was never closed")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// A stale timeout for an OLD session must not kill a freshly redialed one:
	// issue a pending commit on oldSess, replace it with fresh, then let the
	// old PendingCommit time out.
	oldSess := &fakeStream{}
	m.mu.Lock()
	m.stream = oldSess
	m.mu.Unlock()
	uOld := m.Begin(time.Now())
	uOld.Send(streamFrame(t, 2))
	oldCommit := uOld.End()
	if oldCommit == nil {
		t.Fatal("End returned nil on oldSess")
	}

	fresh := &fakeStream{}
	m.mu.Lock()
	m.stream = fresh
	m.mu.Unlock()

	if _, ok := oldCommit.Await(); ok {
		t.Fatal("Await ok=true on a stalled commit")
	}
	m.mu.Lock()
	cur = m.stream
	m.mu.Unlock()
	if cur != fresh {
		t.Fatal("a stale commit timeout retired the freshly redialed session")
	}
}

// TestStreamManager_RecoverableSendFailureAfterAudio_RetiresSession is #639 B on
// the manager side: a send error the adapter calls recoverable, arriving after the
// utterance already streamed audio, leaves that audio uncommitted at the provider
// (the utterance goes batch) — the next utterance's commit would replay it. The
// session is retired; before any audio streamed the same error is harmless.
func TestStreamManager_RecoverableSendFailureAfterAudio_RetiresSession(t *testing.T) {
	recoverable := &stt.StreamError{Code: stt.CodeSampleRateMismatch, Fatal: false, Err: errors.New("bad frame")}

	fs := &fakeStream{}
	m := NewStreamManager(&fakeStreamingRecognizer{})
	m.stream = fs
	u := m.Begin(time.Now())
	u.Send(streamFrame(t, 1)) // accepted: audio now sits at the provider
	fs.mu.Lock()
	fs.sendErr = recoverable
	fs.mu.Unlock()
	u.Send(streamFrame(t, 2))

	m.mu.Lock()
	cur := m.stream
	m.mu.Unlock()
	if cur != nil {
		t.Fatal("a session holding this utterance's uncommitted audio survived; the next commit would replay it")
	}
	if commit := u.End(); commit != nil {
		t.Fatal("End returned non-nil after a failed send; want the batch fallback")
	}

	// Nothing streamed yet: the recoverable error leaves the session alone.
	clean := &fakeStream{sendErr: recoverable}
	m2 := NewStreamManager(&fakeStreamingRecognizer{}, WithPreRoll(0))
	m2.stream = clean
	u2 := m2.Begin(time.Now())
	u2.Send(streamFrame(t, 1))
	m2.mu.Lock()
	cur = m2.stream
	m2.mu.Unlock()
	if cur != clean {
		t.Fatal("a recoverable error before any audio streamed retired the session")
	}
}

// TestStreamManager_AuthDialBacksOffAtCap pins that an auth-class DIAL rejection
// (401/403 → auth_error from the adapter) jumps the re-establish backoff straight
// to the cap, so a revoked key is not hammered with the 1,2,4,8,16,30s fast redials
// a plain transport failure would get.
func TestStreamManager_AuthDialBacksOffAtCap(t *testing.T) {
	rec := &fakeStreamingRecognizer{openErr: &stt.StreamError{Code: "auth_error", Fatal: true, Err: errors.New("HTTP 401")}}
	m := NewStreamManager(rec, WithStreamBackoff(time.Second, 30*time.Second))

	delays := make(chan time.Duration, 1)
	m.sleep = func(ctx context.Context, d time.Duration) error {
		select {
		case delays <- d:
		case <-ctx.Done():
			return ctx.Err()
		}
		<-ctx.Done() // hold until the test cancels, so only the first sleep is observed
		return ctx.Err()
	}

	ctx, cancel := context.WithCancel(context.Background())
	stop := m.Bind(ctx, voiceevent.NewBus())
	defer stop()
	defer cancel()

	select {
	case d := <-delays:
		if d != 30*time.Second {
			t.Errorf("first backoff after an auth-class dial = %v, want the 30s cap", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no backoff sleep observed after an auth-class dial failure")
	}
}

// TestStreamManager_AwaitCommitErrorFallsBack pins that a provider commit error
// falls back to batch (ok=false) and does not reset the backoff.
func TestStreamManager_AwaitCommitErrorFallsBack(t *testing.T) {
	spy := &spyStage{}
	fs := &fakeStream{result: &stt.CommitResult{Err: &stt.StreamError{Code: "commit_throttled", Fatal: false, Err: errors.New("throttled")}}}
	m := NewStreamManager(&fakeStreamingRecognizer{},
		WithStreamMetrics(spy, observe.ProviderElevenLabs),
		WithStreamBackoff(time.Second, 30*time.Second), WithCommitTimeout(time.Second))
	m.stream = fs
	m.backoff = 8 * time.Second

	u := m.Begin(time.Now())
	u.Send(streamFrame(t, 1))
	pc := u.End()
	if pc == nil {
		t.Fatal("End returned nil on a live utterance")
	}
	if _, ok := pc.Await(); ok {
		t.Fatal("Await ok=true on a commit error; want false → batch fallback")
	}
	// #125: a commit error moves provider_calls with outcome=error PLUS one error,
	// and still records the round-trip span (batch parity).
	if spy.requests() != 1 {
		t.Errorf("commit error recorded %d stt_request spans, want 1", spy.requests())
	}
	calls, errs := spy.providerCalls()
	wantErr := spyProviderCall{stage: observe.StageSTT, provider: observe.ProviderElevenLabs, outcome: observe.OutcomeError}
	if len(calls) != 1 || calls[0] != wantErr {
		t.Errorf("provider_calls = %+v, want one %+v", calls, wantErr)
	}
	if errs != 1 {
		t.Errorf("provider_errors = %d on a commit error, want 1", errs)
	}
	m.mu.Lock()
	b := m.backoff
	m.mu.Unlock()
	if b != 8*time.Second {
		t.Errorf("a commit error changed the backoff to %v; want it unchanged (not forgiven)", b)
	}
	if got := spy.finalCounts(); len(got) != 1 || got[0] != (spyFinal{observe.STTTransportBatchFallback, observe.STTFinalCommitError}) {
		t.Errorf("stt_final = %+v, want one batch_fallback/commit_error", got)
	}
}

// TestStreamManager_AuthClassBacksOffAtCap pins that an auth-class error jumps the
// re-establish backoff straight to the cap (a durable rejection must not hammer),
// and that a healthy commit resets it back to the initial delay.
func TestStreamManager_AuthClassBacksOffAtCap(t *testing.T) {
	m := NewStreamManager(&fakeStreamingRecognizer{}, WithStreamBackoff(time.Second, 30*time.Second))
	if m.backoff != time.Second {
		t.Fatalf("initial backoff = %v, want 1s", m.backoff)
	}
	m.noteAuthBackoff(&stt.StreamError{Code: "auth_error", Fatal: true})
	if m.backoff != 30*time.Second {
		t.Errorf("after auth_error backoff = %v, want the 30s cap", m.backoff)
	}
	m.resetBackoff()
	if m.backoff != time.Second {
		t.Errorf("after a healthy commit backoff = %v, want reset to 1s", m.backoff)
	}
}

// TestStreamManager_BoundedBackoff pins the dial re-establish schedule: with the
// sleep seam injected, repeated dial failures back off 1s → 2s → 4s → … → 30s cap,
// no jitter.
func TestStreamManager_BoundedBackoff(t *testing.T) {
	rec := &fakeStreamingRecognizer{openErr: &stt.StreamError{Code: stt.CodeTransport, Fatal: true, Err: errors.New("dial fail")}}
	m := NewStreamManager(rec, WithStreamBackoff(time.Second, 30*time.Second))

	delays := make(chan time.Duration)
	release := make(chan struct{})
	m.sleep = func(ctx context.Context, d time.Duration) error {
		select {
		case delays <- d:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	stop := m.Bind(ctx, voiceevent.NewBus())
	defer stop()
	defer cancel()

	want := []time.Duration{
		time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 30 * time.Second, 30 * time.Second,
	}
	for i, w := range want {
		select {
		case d := <-delays:
			if d != w {
				t.Errorf("backoff sleep[%d] = %v, want %v", i, d, w)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("backoff sleep[%d]: none observed", i)
		}
		release <- struct{}{}
	}
	if rec.openCount() < len(want) {
		t.Errorf("only %d dial attempts; want at least %d (one per failed dial)", rec.openCount(), len(want))
	}
}

// TestStreamManager_PartialsCarryLaneSpeakerID pins step 11 (ADR-0050): a manager
// built for a Speaker Lane stamps that lane's SpeakerID on every STTPartial it
// publishes, so a live-view/speculation consumer can attribute an in-flight
// hypothesis to its speaker. The default lane leaves it "".
func TestStreamManager_PartialsCarryLaneSpeakerID(t *testing.T) {
	bus := voiceevent.NewBus()
	var partials []voiceevent.STTPartial
	voiceevent.On(bus, func(e voiceevent.STTPartial) { partials = append(partials, e) })

	fs := &fakeStream{}
	m := bindFakeStream(t, fs, bus, WithStreamSpeakerID("222"))

	u := m.Begin(time.Now())
	defer u.End()
	fs.emitPartial("he")
	fs.emitPartial("hello")

	if len(partials) != 2 {
		t.Fatalf("published %d partials, want 2", len(partials))
	}
	for _, p := range partials {
		if p.SpeakerID != "222" {
			t.Errorf("partial SpeakerID = %q, want \"222\"", p.SpeakerID)
		}
	}
}

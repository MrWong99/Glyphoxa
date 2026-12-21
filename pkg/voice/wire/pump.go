package wire

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	gxvoice "github.com/MrWong99/Glyphoxa/pkg/voice"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// PlaybackPump is the outbound playback half of the live loop: a [PlaybackSink]
// that speaks each synthesized sentence on a voice Session via the [Codec].
//
// It serializes playback across sentences. [TeeSynthesizer] calls
// [PlaybackPump.HandleSentence] once per sentence, on the orchestrator's reply
// goroutine, and that call must return promptly — but the sentences must still
// be spoken one after another, because [gxvoice.Session.Play] auto-interrupts
// the current playback (playing sentence N+1 concurrently would cut off N's
// tail). So HandleSentence only enqueues; a single worker goroutine plays each
// sentence to completion (via playSentenceBus, which blocks on the playback's
// Done) before taking the next. That preserves both order and full tails.
//
// Consequence of strict serialization with the lockstep tee: while sentence N
// plays, sentence N+1's chunk channel is not drained, so its synthesis
// back-pressures until N finishes — on the ORDINARY queue an inter-sentence gap
// is therefore N+1's whole TTS startup latency. Correct speech over gapless is
// the right tradeoff for that queue; the look-ahead lane below is how a
// coordinator buys the gap back without weakening it.
//
// The ONE exception is the keyed look-ahead lane (#626): a sentence marked
// [voiceevent.WithPlaybackLookahead] — the NEXT sentence of a pipelined turn —
// is HELD in the lane.
// It is synthesized eagerly (its first chunk pre-paid at the tee, so its TTFB is
// spent DURING the previous sentence's playback) but never drained nor played
// until the coordinator calls [PlaybackPump.ReleaseLookahead]. The hold is pure
// readiness with ZERO chunk buffering: the tee stays blocked on its play<-chunk
// send, so its forward goroutine never closes the sentence and its Dispatch never
// returns and nothing commits (ADR-0012 deliver-then-commit unbroken) until the
// lane is released and the sentence plays. On a barge/yield the coordinator calls
// [PlaybackPump.DiscardLookahead] to drain-and-drop the held-but-unplayed audio.
// The worker NEVER reads the lane — only Release/Discard/Close move a held job.
type PlaybackPump struct {
	player sessionPlayer
	codec  Codec
	logger *slog.Logger
	bus    *voiceevent.Bus // optional; when set, the playback Source publishes FirstOpus (task #7)

	queue chan playJob
	stop  chan struct{} // closed by Close to tell the worker to exit
	done  chan struct{} // closed by the worker when it has exited
	once  sync.Once

	// life is the pump's lifetime ctx, cancelled by Close (#644). Every played
	// sentence runs under a ctx cancelled by EITHER its own ctx or life, so Close
	// ends an in-flight sentence whose own ctx never cancels (a sender that is
	// already gone would otherwise never finish it, wedging the cycle teardown).
	life       context.Context
	cancelLife context.CancelFunc

	// laneMu guards the keyed look-ahead lane (#626). laneJob is the single
	// held job (depth 1) and laneKey its owning LANE KEY — a per-sentence key for
	// the intra-turn pre-synthesis pipeline; released latches
	// a ReleaseLookahead that arrived BEFORE the sentence was primed (release-before-
	// prime race), so the imminent prime bypasses the lane straight to the queue. The
	// lane is keyed — NOT a bare "held/not-held" flag — so a stale defer discard
	// from an older turn can never drain the CURRENT turn's held job (cross-turn
	// supersede race). The worker never touches these fields.
	laneMu   sync.Mutex
	laneJob  *playJob
	laneKey  string
	released string

	// outboundTap, when set, is called with every Opus frame pulled to the wire
	// (the rollover tape's agent-speech capture point, #306). Agent audio is always
	// on tape (ADR-0051). Nil by default — no tap means unchanged playback; the tap
	// MUST NOT block, it runs on disgo's 20 ms sender goroutine.
	outboundTap func(opus []byte)

	// rec, when set, receives the inter-sentence playback gap and the look-ahead
	// lane events (#606). Nil by default — every recording path is then a no-op.
	rec PumpRecorder

	// lastEndAt / lastEndTurn are the gap measurement's start stamp: when sentence
	// N of a turn finished cleanly, and which turn it belonged to. They are owned
	// EXCLUSIVELY by the run() worker goroutine — read and written there and
	// nowhere else — so they need no lock. Release/Discard run on coordinator
	// goroutines and must never touch them.
	lastEndAt   time.Time
	lastEndTurn string
}

// PumpRecorder receives the pump's playback-quality measurements (#606): the
// audible silence between consecutive sentences of one turn, and the #375
// look-ahead lane's events. It is the wire-side view of the observe adapter, kept
// narrow so wire depends on no recorder internals.
type PumpRecorder interface {
	// IntersentenceGap records the silence between sentence N's last frame and
	// sentence N+1's first frame, for consecutive sentences of the SAME turn.
	IntersentenceGap(d time.Duration)
	// PlaybackLookahead counts one look-ahead lane event.
	PlaybackLookahead(ev observe.LookaheadEvent)
}

// PumpOption configures a [PlaybackPump] at construction.
type PumpOption func(*PlaybackPump)

// WithOutboundOpusTap installs a tap called with each Opus frame the pump pulls to
// the wire (#306's agent-speech capture). The tap MUST NOT block. Without it,
// playback is unchanged.
func WithOutboundOpusTap(tap func(opus []byte)) PumpOption {
	return func(p *PlaybackPump) { p.outboundTap = tap }
}

// WithPumpRecorder installs the recorder for the inter-sentence playback gap and
// the look-ahead lane counters (#606). Without it the pump records nothing.
func WithPumpRecorder(rec PumpRecorder) PumpOption {
	return func(p *PlaybackPump) { p.rec = rec }
}

// WithPumpContext carries the caller's context values (such as a per-session
// safego.Scope for panic isolation, #828) onto the pump's worker lifetime
// context WITHOUT binding cancellation to ctx — the pump's Close() remains the
// sole lifetime cancel so teardown ordering is preserved.
func WithPumpContext(ctx context.Context) PumpOption {
	return func(p *PlaybackPump) {
		if ctx != nil {
			p.life, p.cancelLife = context.WithCancel(context.WithoutCancel(ctx))
		}
	}
}

type playJob struct {
	ctx    context.Context
	chunks <-chan tts.AudioChunk
	report func(error) // optional; set by TeeSynthesizer via deliverySink (#761)
}

func (j playJob) finish(err error) {
	if j.report != nil {
		j.report(err)
	}
}

func (j playJob) ownFirstAudio() bool {
	return j.report != nil || voiceevent.IsPlaybackLookahead(j.ctx)
}

func playbackClosedErr() error {
	return fmt.Errorf("%w: playback pump closed", tts.ErrPlaybackFailed)
}

// NewPlaybackPump builds a pump speaking on sess via codec and starts its worker.
// Call [PlaybackPump.Close] at teardown to stop the worker. sess and codec must
// be non-nil. logger receives a warning per failed sentence playback (a mute
// NPC must be diagnosable, not silent); nil discards them. bus is optional: when
// non-nil, the first Opus frame of each turn publishes [voiceevent.FirstOpus] —
// the audible-on-wire SLO boundary (task #7) — and the worker publishes
// [voiceevent.PlaybackEnded] when a sentence it played is over; nil disables
// both. opts add optional taps (see [WithOutboundOpusTap]).
func NewPlaybackPump(sess *gxvoice.Session, codec Codec, logger *slog.Logger, bus *voiceevent.Bus, opts ...PumpOption) *PlaybackPump {
	if sess == nil {
		panic("wire.NewPlaybackPump: session must not be nil")
	}
	return newPump(realPlayer{sess}, codec, logger, bus, opts...)
}

// newPump is the testable core over the sessionPlayer seam, so the cross-
// sentence serialization can be exercised with a fake player and no live Session.
func newPump(player sessionPlayer, codec Codec, logger *slog.Logger, bus *voiceevent.Bus, opts ...PumpOption) *PlaybackPump {
	if codec == nil {
		panic("wire.NewPlaybackPump: codec must not be nil")
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	p := &PlaybackPump{
		player: player,
		codec:  codec,
		logger: logger,
		bus:    bus,
		// Cap 1 is provably sufficient: the orchestrator's TTS.Dispatch does not
		// return (and so the Replier does not Dispatch the next sentence, which is
		// what triggers the next HandleSentence) until the tee's forward goroutine
		// has drained that sentence's channel — which only happens once the worker
		// has dequeued the job and playSentenceBus is consuming it. So the queue is
		// empty at every enqueue; the buffer only decouples the enqueue from the
		// worker's in-flight playSentenceBus so HandleSentence returns at once.
		//
		// The look-ahead lane (#626) preserves this invariant: a held sentence sits
		// in the LANE, never the queue, so it adds no queue depth. The pipelined
		// turn releases sentence k only after sentence k-1 has resolved (its job
		// dequeued and drained) — so the queue is still empty at every enqueue.
		queue: make(chan playJob, 1),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	p.life, p.cancelLife = context.WithCancel(context.Background())
	for _, o := range opts {
		o(p)
	}
	go p.run()
	return p
}

// HandleSentence implements [PlaybackSink]: it enqueues the sentence for the
// worker and returns immediately, never blocking the synthesis goroutine. The
// worker drains chunks; a sentence whose ctx is already cancelled is played as a
// no-op (playSentenceBus returns promptly on a cancelled context). After [Close]
// it drains chunks so the tee's lockstep forward goroutine never blocks.
func (p *PlaybackPump) HandleSentence(ctx context.Context, chunks <-chan tts.AudioChunk) {
	p.handleSentenceWithResult(ctx, chunks, nil)
}

// handleSentenceWithResult implements deliverySink: when called by
// [TeeSynthesizer], report receives nil on clean/cut completion or a wrapped
// [tts.ErrPlaybackFailed] whenever chunks are drained without reaching the wire
// (#761), and the wire's firstAudioSource owns [voiceevent.FirstAudio].
func (p *PlaybackPump) handleSentenceWithResult(ctx context.Context, chunks <-chan tts.AudioChunk, report func(error)) {
	// Priority-check stop first: after Close the queue is empty, so a plain
	// select could randomly enqueue a job no worker will ever play or drain,
	// orphaning the tee's lockstep producer. Once stopped we always drain. The
	// stop check precedes the lane routing too, so a look-ahead sentence handed
	// after Close is drained, never parked in a lane no Release will ever reach.
	job := playJob{ctx: ctx, chunks: chunks, report: report}
	select {
	case <-p.stop:
		job.finish(playbackClosedErr())
		go drain(chunks)
		return
	default:
	}
	// A look-ahead sentence (#375) is HELD in the turn-keyed lane, not queued: the
	// worker never plays nor drains it until ReleaseLookahead moves it to the queue.
	if voiceevent.IsPlaybackLookahead(ctx) {
		p.prime(job, voiceevent.LookaheadKeyFrom(ctx))
		return
	}
	p.enqueue(job)
}

// enqueue hands a job to the worker's queue, or drains it if Close has already
// stopped the worker (so the tee's lockstep producer is never orphaned). It is the
// shared tail of the ordinary HandleSentence path and the ReleaseLookahead move.
func (p *PlaybackPump) enqueue(job playJob) {
	select {
	case <-p.stop:
		job.finish(playbackClosedErr())
		go drain(job.chunks)
		return
	default:
	}
	select {
	case p.queue <- job:
	case <-p.stop:
		job.finish(playbackClosedErr())
		go drain(job.chunks)
	}
}

// prime installs a look-ahead sentence in the lane under its lane key (#375, #626).
// If a matching Release already latched (release-before-prime), the sentence
// bypasses the lane straight to the queue. If the lane already holds an OLDER job (a
// superseded turn's, stale by construction), that job is drained before the new
// one is held — the lane key makes the supersede unambiguous.
func (p *PlaybackPump) prime(job playJob, id string) {
	// A sentence whose ctx already cancelled (a barge that landed before the tee
	// primed it) must NEVER be held or enqueued — it produced no committable audio.
	// Drain it and return (checked BEFORE the release latch, so a latch-bypass of an
	// already-dead sentence is caught too). Its tee forward goroutine is unblocked.
	if job.ctx.Err() != nil {
		job.finish(nil)
		go drain(job.chunks)
		return
	}
	p.laneMu.Lock()
	select {
	case <-p.stop:
		p.laneMu.Unlock()
		job.finish(playbackClosedErr())
		go drain(job.chunks)
		return
	default:
	}
	if p.released == id {
		// Release arrived first: consume the latch and enqueue now.
		p.released = ""
		p.laneMu.Unlock()
		p.enqueue(job)
		return
	}
	var stale *playJob
	if p.laneJob != nil {
		stale = p.laneJob
		p.logger.Warn("wire: look-ahead lane superseded", "stale", p.laneKey, "new", id)
	}
	j := job
	p.laneJob = &j
	p.laneKey = id
	p.laneMu.Unlock()
	if stale != nil {
		stale.finish(fmt.Errorf("%w: look-ahead superseded", tts.ErrPlaybackFailed))
		go drain(stale.chunks)
	}
}

// ReleaseLookahead moves the look-ahead sentence held under key into the play
// queue so it plays after the in-flight sentence (order preserved). If the sentence
// has not been primed yet, it latches so the imminent prime enqueues directly
// (release-before-prime). It is non-blocking and never waits for a prime. A key
// that owns no held job and no pending prime is a no-op. The key is the
// per-sentence key of a pipelined turn (#626).
func (p *PlaybackPump) ReleaseLookahead(turnID string) {
	p.laneMu.Lock()
	if p.laneJob != nil && p.laneKey == turnID {
		job := *p.laneJob
		p.laneJob = nil
		p.laneKey = ""
		p.laneMu.Unlock()
		// Counted here, on the coordinator goroutine, NOT in the worker: the worker
		// must never touch the lane (#375). A released job is the lane
		// doing its job — its pre-paid TTS startup hid an inter-sentence gap.
		p.lookahead(observe.LookaheadReleased)
		p.enqueue(job)
		return
	}
	p.released = turnID
	p.laneMu.Unlock()
	p.lookahead(observe.LookaheadLatched)
}

// DiscardLookahead drains-and-drops the look-ahead sentence held under key (a
// barge/yield tore the unit down, ADR-0027): the pre-rendered-but-unplayed audio
// is dropped, unblocking the tee's held forward goroutine, and nothing commits
// (ADR-0012). It clears a pending release latch for the key too. A key that owns
// no held job and no latch is a no-op — a stale keyed discard is harmless, so the
// coordinator can defer it unconditionally.
func (p *PlaybackPump) DiscardLookahead(turnID string) {
	p.laneMu.Lock()
	if p.laneJob != nil && p.laneKey == turnID {
		job := *p.laneJob
		p.laneJob = nil
		p.laneKey = ""
		p.laneMu.Unlock()
		job.finish(nil)
		go drain(job.chunks)
		// Only a real held job dropped counts: the coordinator defers this discard
		// unconditionally, so a stale keyed no-op (and the latch-clear below) must
		// leave the series alone or it would measure calls, not dropped audio.
		p.lookahead(observe.LookaheadDiscarded)
		return
	}
	if p.released == turnID {
		p.released = ""
	}
	p.laneMu.Unlock()
}

// run is the single serial worker: it plays one sentence to completion before
// taking the next, which is what serializes playback and preserves order. It
// exits when Close signals stop — Close's lifetime cancel ends any in-flight
// sentence first (#644) — draining any job still queued (its tee forwarder must
// never be orphaned).
func (p *PlaybackPump) run() {
	defer close(p.done)
	defer safego.Recover(safego.WithLogger(p.life, p.logger), safego.ComponentWire)
	for {
		select {
		case job := <-p.queue:
			// Stop wins over a dequeued job: a select with both arms ready picks
			// randomly, and a sentence enqueued just before Close must be dropped
			// (drained), not spoken into the teardown — a queued one hasn't started.
			select {
			case <-p.stop:
				job.finish(playbackClosedErr())
				go drain(job.chunks)
				continue
			default:
			}
			p.runJob(job)
		case <-p.stop:
			// A job can already sit in queue when stop closes (enqueued before
			// Close, never dequeued because this select picked the stop arm).
			// Abandoning it undrained would block the tee's lockstep forwarder
			// on its chunk channel — drain everything left before exiting.
			for {
				select {
				case job := <-p.queue:
					job.finish(playbackClosedErr())
					go drain(job.chunks)
				default:
					return
				}
			}
		}
	}
}

func (p *PlaybackPump) runJob(job playJob) {
	// playSentence blocks until this sentence's playback finishes or is
	// interrupted; only then do we take the next, so Session.Play never
	// auto-interrupts a still-playing sentence. A playback error is not
	// fatal to the loop — one bad sentence must not silence the rest —
	// but it must not be invisible either: a persistent failure here is
	// "the NPC went mute", so warn on everything except the expected
	// barge-in interrupt and ctx cancellation.
	turn := voiceevent.TurnIDFrom(job.ctx)
	// audible flips on this sentence's first frame reaching the wire. It is
	// written on disgo's sender goroutine and read here after the playback's
	// Done, hence atomic.
	var audible atomic.Bool
	// The play ctx ends with the sentence's own ctx OR the pump's lifetime
	// (#644), keeping the sentence ctx's values (TurnID, look-ahead marks).
	playCtx, cancel := context.WithCancel(job.ctx)
	stopWatch := context.AfterFunc(p.life, cancel)
	defer cancel()
	defer stopWatch()
	defer func() {
		if val := recover(); val != nil {
			panicCtx := playCtx
			if safego.ScopeFrom(panicCtx) == nil {
				panicCtx = p.life
			}
			safego.HandlePanic(safego.WithLogger(panicCtx, p.logger), safego.ComponentWire, val)
			job.finish(fmt.Errorf("%w: playback panicked: %v", tts.ErrPlaybackFailed, val))
			go drain(job.chunks)
			p.publishPlaybackEnded(turn)
			p.lastEndAt, p.lastEndTurn = time.Time{}, ""
		}
	}()
	err := playSentenceCore(playCtx, p.player, p.codec, job.chunks, p.bus, p.outboundTap,
		p.firstFrameStamp(turn, &audible), job.ownFirstAudio())
	// Report the delivery outcome to TeeSynthesizer (#761) so a sentence
	// drained on a codec/Play/playback fault — or killed mid-flight by
	// PlaybackPump.Close / Session.Close under a live job.ctx — surfaces
	// tts.ErrPlaybackFailed instead of committing as spoken. Only a
	// deliberate cut where job.ctx itself was cancelled stays nil.
	switch {
	case err == nil, job.ctx.Err() != nil:
		job.finish(nil)
	case p.life.Err() != nil:
		job.finish(playbackClosedErr())
	default:
		job.finish(fmt.Errorf("%w: %w", tts.ErrPlaybackFailed, err))
	}
	// The sentence is off the wire, however it ended: say so before the next
	// one is taken, so its PlaybackEnded always precedes the next FirstOpus.
	// Unconditional on purpose — also for a sentence that put no frame on the
	// wire — because the subscriber only clears a mark with it.
	p.publishPlaybackEnded(turn)
	if err != nil && !errors.Is(err, gxvoice.ErrInterrupted) && !errors.Is(err, context.Canceled) {
		p.logger.Warn("wire: sentence playback failed", "err", err)
	}
	// Only a sentence that ended CLEANLY opens a gap span for the next one.
	// Any error — a barge-in interrupt, a cancellation, a playback fault —
	// clears the stamp: the silence after a torn-down sentence is the turn
	// ending, not an inter-sentence gap, and measuring it would fabricate a
	// giant outlier the GM never experienced as a stutter.
	if err != nil {
		p.lastEndAt, p.lastEndTurn = time.Time{}, ""
		return
	}
	// A sentence that put NOTHING on the wire has no audible end to anchor
	// the next gap to, so it leaves the previous anchor untouched: the span
	// then correctly runs from the last sentence the room actually heard to
	// the next frame it hears, silent sentence included.
	if !audible.Load() {
		return
	}
	p.lastEndAt, p.lastEndTurn = time.Now(), turn
}

// publishPlaybackEnded announces that a sentence of turn has stopped playing
// ([voiceevent.PlaybackEnded]) — the counterpart of the FirstOpus its playback
// Source published. Like that one it needs a bus and a turn id; without either
// there is nobody to tell and nothing to attribute it to. Called on the worker
// goroutine only.
func (p *PlaybackPump) publishPlaybackEnded(turn string) {
	if p.bus == nil || turn == "" {
		return
	}
	p.bus.Publish(voiceevent.PlaybackEnded{At: time.Now(), TurnID: turn})
}

// lookahead counts one look-ahead lane event, or nothing when no recorder is
// installed. It runs on the coordinator goroutine that moved the lane, never on
// the worker, and takes no lane lock.
func (p *PlaybackPump) lookahead(ev observe.LookaheadEvent) {
	if p.rec == nil {
		return
	}
	p.rec.PlaybackLookahead(ev)
}

// firstFrameStamp returns the callback fired when the sentence about to play puts
// its first frame on the wire (#606). It always marks the sentence audible — that
// is what qualifies its end as an anchor for the NEXT gap — and additionally
// records the gap when this sentence closes one.
//
// A gap exists ONLY between consecutive sentences of the SAME turn: a turn's first
// sentence measures nothing (that span is response_latency's, ADR-0032), and the
// silence across a turn boundary is conversational, not a pipeline stutter — so
// neither is sampled. Called on (and only on) the worker goroutine, which owns the
// lastEnd fields; the returned closure runs on disgo's 20 ms sender goroutine and
// so does no logging and takes no lock. Nil recorder → nil callback, no wrapper.
func (p *PlaybackPump) firstFrameStamp(turn string, audible *atomic.Bool) func(time.Time) {
	if p.rec == nil {
		return nil
	}
	if turn == "" || turn != p.lastEndTurn || p.lastEndAt.IsZero() {
		return func(time.Time) { audible.Store(true) }
	}
	start := p.lastEndAt
	rec := p.rec
	return func(t time.Time) {
		audible.Store(true)
		rec.IntersentenceGap(t.Sub(start))
	}
}

// Close stops the worker and blocks until it has exited. An in-flight sentence
// is ENDED (its playback stopped, as a barge would), not waited for (#644): its
// own ctx may never cancel while the sender that would finish it is already
// gone. It is idempotent and safe to call once at teardown; the pump must not be
// used afterwards.
func (p *PlaybackPump) Close() {
	p.once.Do(func() {
		close(p.stop)
		p.cancelLife()
	})
	<-p.done
	// The worker never touches the lane, so a look-ahead sentence primed but never
	// released/discarded would wedge its tee's lockstep forward goroutine forever.
	// Drain it UNCONDITIONALLY after the worker has exited (go drain, matching the
	// worker's queue-drain path: the tee's deferred close ends the range).
	p.laneMu.Lock()
	job := p.laneJob
	p.laneJob = nil
	p.laneKey = ""
	p.released = ""
	p.laneMu.Unlock()
	if job != nil {
		job.finish(playbackClosedErr())
		go drain(job.chunks)
	}
}

// drain discards a chunk channel so a lockstep producer never blocks on it.
func drain(chunks <-chan tts.AudioChunk) {
	for range chunks {
	}
}

// PlaybackPump is a PlaybackSink and deliverySink.
var (
	_ PlaybackSink = (*PlaybackPump)(nil)
	_ deliverySink = (*PlaybackPump)(nil)
)

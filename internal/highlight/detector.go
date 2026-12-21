package highlight

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/tape"
	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

const (
	// featureMailboxCap is the PCM-tap mailbox depth. Matched to the tape's append
	// mailbox: deep enough to absorb scheduling jitter, dropped (never blocking the
	// audio loop) once full — the highlight signal is best-effort (ADR-0020).
	featureMailboxCap = 512
	// eventMailboxCap bounds non-STTFinal dialog/tool events (NPC replies, tool
	// executions) queued into the worker without blocking any bus publisher.
	eventMailboxCap = 128
	// windowCap bounds the rolling transcript window fed to the classifier. A
	// classify sees at most this many recent dialog lines; older lines roll off.
	windowCap = 40
	// maxTrackedTurns bounds the worker's in-flight agent-turn map so dropped
	// TurnEnded events can never leak memory.
	maxTrackedTurns = 64
	// minAutoClipDuration is the minimum duration for an offset-trimmed
	// auto-detected clip (#694).
	minAutoClipDuration = 10 * time.Second
)

// classifyMetrics counts Session-Highlights classifier passes by bounded outcome
// (#428). It is the detector's non-StageRecorder metric seam: the production
// *observe.PrometheusRecorder satisfies it, so the injected StageRecorder is
// type-asserted onto it — no constructor widening (ADR-0032 bounded-label counter).
type classifyMetrics interface {
	HighlightClassify(observe.HighlightOutcome)
}

// noopClassifyMetrics is the default when the injected recorder does not implement
// the outcome sink (a test Discard, a keyless build): outcomes are simply not counted.
type noopClassifyMetrics struct{}

func (noopClassifyMetrics) HighlightClassify(observe.HighlightOutcome) {}

// finalLine is one transcript/NPC/tool line retained in the rolling window.
type finalLine struct {
	speaker     string // raw Discord SpeakerID for human lanes ("" for NPC/tool lines)
	displayName string // resolved human/NPC/tool label for the prompt
	text        string
	at          time.Time
}

// render formats a line for the classifier prompt (deterministic, ADR-0021).
func (l finalLine) render() string {
	if l.displayName != "" {
		return l.displayName + ": " + l.text
	}
	who := "Speaker"
	if l.speaker != "" {
		who = "Speaker " + l.speaker
	}
	return who + ": " + l.text
}

// pendingAgentTurn tracks one in-flight NPC/Butler/Stand-in reply turn so only
// ACTUALLY DELIVERED sentences (FirstAudio confirmed, not retracted by
// TTSStreamFailed) enter the classifier context (#694).
type pendingAgentTurn struct {
	targetName string
	role       string
	awaiting   []string
	delivered  []string
	at         time.Time
}

// Detector is the per-session highlight moment detector. Construct it with
// [NewDetector] per wirenpc Voice Session cycle and defer [Detector.Close]. Safe
// for concurrent bus callbacks and PCM-tap calls; all detector state lives on the
// single worker goroutine (and shared [SessionState] across reconnects).
type Detector struct {
	// classifyTimeout bounds one provider completion (see classifyTimeout const);
	// a field so white-box tests can shorten it, like saver.go's saveTimeout.
	classifyTimeout time.Duration
	provider        llm.Provider
	model           string
	snap            SnapshotFunc
	sink            Sink
	gate            orchestrator.TurnGate
	metrics         observe.StageRecorder
	// classifyMetric counts one classify-outcome per pass (#428). Never nil.
	classifyMetric classifyMetrics
	log            *slog.Logger
	cfg            Config
	state          *SessionState

	now func() time.Time // injected in tests; time.Now in production

	ctx    context.Context
	cancel context.CancelFunc
	unsub  func()
	done   chan struct{}
	// wg tracks the deferred snapshot-cut goroutines (one per trigger): Close waits
	// on it so a pending Tail-delayed cut is flushed, never leaked (#44-class).
	wg sync.WaitGroup

	signal   chan struct{}         // 1-slot wake for a pending STTFinal (latest-wins)
	features chan frameFeature     // buffered PCM feature mailbox (drop-oldest under load)
	events   chan voiceevent.Event // buffered NPC/tool event mailbox (drop-oldest under load)

	mailMu     sync.Mutex
	pending    voiceevent.STTFinal
	hasPending bool

	// classified, when non-nil (set by white-box tests before start), receives one
	// value per completed classification so a test can await the async worker.
	classified chan classification
	// handled, when non-nil (white-box tests), is notified after each final is
	// folded into the window, so a test can serialize publishing (defeating the
	// latest-wins coalescing) for deterministic cadence assertions.
	handled chan struct{}
}

// workerState is the detector state owned solely by the worker goroutine.
type workerState struct {
	window              []finalLine
	feat                featureState
	turns               map[string]*pendingAgentTurn
	finalsSinceClassify int
	wordsSinceClassify  int
	hadNotableTool      bool
	hadAgentReply       bool
	consecutiveHigh     int
	// firstHighAt is the At of the final that opened the current at-or-above-Bar
	// streak (the consecutiveHigh 0→1 transition). Anchoring on the FIRST high
	// window keeps the moment centred even when ConfirmWindows > 1.
	firstHighAt time.Time
}

// NewDetector builds the detector wired to the session bus (STTFinal, delivered
// NPC/Butler/Stand-in replies, and ToolExecuted), the LLM classifier
// provider/model, the tape snapshot cutter, the trigger sink, the spend gate,
// and the stage-metrics recorder. It subscribes to the bus and launches the
// single worker goroutine immediately; call [Detector.Close] at session end.
func NewDetector(bus *voiceevent.Bus, provider llm.Provider, model string, snap SnapshotFunc, sink Sink, gate orchestrator.TurnGate, metrics observe.StageRecorder, log *slog.Logger, cfg Config) *Detector {
	d := newDetector(provider, model, snap, sink, gate, metrics, log, cfg)
	d.start(bus)
	return d
}

// newDetector builds the struct with production seams but does NOT subscribe or
// start the goroutine — the split lets white-box tests inject the now clock and the
// classified notify channel BEFORE the worker reads them (no data race), then call
// [Detector.start]. Production goes through [NewDetector].
func newDetector(provider llm.Provider, model string, snap SnapshotFunc, sink Sink, gate orchestrator.TurnGate, metrics observe.StageRecorder, log *slog.Logger, cfg Config) *Detector {
	if log == nil {
		log = slog.New(slog.NewTextHandler(discardWriter{}, nil))
	}
	if metrics == nil {
		metrics = observe.Discard{}
	}
	var classifyMetric classifyMetrics = noopClassifyMetrics{}
	if cm, ok := metrics.(classifyMetrics); ok {
		classifyMetric = cm
	}
	resolvedCfg := cfg.withDefaults()
	state := resolvedCfg.State
	if state == nil {
		state = NewSessionState()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Detector{
		provider:        provider,
		model:           model,
		snap:            snap,
		sink:            sink,
		gate:            gate,
		metrics:         metrics,
		classifyMetric:  classifyMetric,
		log:             log,
		cfg:             resolvedCfg,
		state:           state,
		now:             time.Now,
		classifyTimeout: classifyTimeout,
		ctx:             ctx,
		cancel:          cancel,
		done:            make(chan struct{}),
		signal:          make(chan struct{}, 1),
		features:        make(chan frameFeature, featureMailboxCap),
		events:          make(chan voiceevent.Event, eventMailboxCap),
	}
}

// start subscribes to the bus and launches the worker. Called once by [NewDetector]
// (production) or a white-box test after seams are set.
func (d *Detector) start(bus *voiceevent.Bus) {
	unsubs := []func(){
		voiceevent.On(bus, d.onFinal),
		voiceevent.On(bus, func(e voiceevent.AddressRouted) { d.enqueueEvent(e) }),
		voiceevent.On(bus, func(e voiceevent.SpeakRequested) { d.enqueueEvent(e) }),
		voiceevent.On(bus, func(e voiceevent.TTSInvoked) { d.enqueueEvent(e) }),
		voiceevent.On(bus, func(e voiceevent.FirstAudio) { d.enqueueEvent(e) }),
		voiceevent.On(bus, func(e voiceevent.TTSStreamFailed) { d.enqueueEvent(e) }),
		voiceevent.On(bus, func(e voiceevent.TurnEnded) { d.enqueueEvent(e) }),
		voiceevent.On(bus, func(e voiceevent.ToolExecuted) { d.enqueueEvent(e) }),
	}
	d.unsub = func() {
		for _, u := range unsubs {
			u()
		}
	}
	go d.worker()
}

// Close unsubscribes from the bus and stops the worker. Idempotent enough to defer:
// unsubscribe and cancel are no-ops on a second call and the closed done channel
// returns immediately — but wire it once, at session end (a leak is a #44 bug).
func (d *Detector) Close() {
	if d.unsub != nil {
		d.unsub()
	}
	d.cancel()
	<-d.done
	// Flush any Tail-delayed snapshot cut: cancelling the ctx makes each pending cut
	// fire immediately (best-effort, so a session-end highlight is not lost) rather
	// than waiting out its Tail timer.
	d.wg.Wait()
}

// PCMTap returns the tap wired via wire.WithPCMTap: it summarizes each decoded PCM
// frame's energy inline and hands it to the buffered feature mailbox, dropping
// under load. It NEVER blocks the audio loop (ADR-0020/0026).
func (d *Detector) PCMTap() func(audio.Frame) {
	return func(f audio.Frame) {
		ff := computeFrameFeature(f)
		ff.atSec = d.now().Unix()
		select {
		case d.features <- ff:
		default:
			// Mailbox full: drop the oldest to make room, then retry once. The audio
			// loop never waits (the highlight signal is best-effort).
			select {
			case <-d.features:
			default:
			}
			select {
			case d.features <- ff:
			default:
			}
		}
	}
}

// enqueueEvent hands a dialog/tool bus event to the worker without blocking.
func (d *Detector) enqueueEvent(e voiceevent.Event) {
	select {
	case d.events <- e:
	default:
		select {
		case <-d.events:
		default:
		}
		select {
		case d.events <- e:
		default:
		}
	}
}

// onFinal is the bus callback: latest-wins mailbox, never blocks (ADR-0020). Under
// load faster than the worker, intermediate finals are coalesced — acceptable
// degradation for a best-effort side-consumer (internal/recall precedent).
func (d *Detector) onFinal(e voiceevent.STTFinal) {
	d.mailMu.Lock()
	d.pending = e
	d.hasPending = true
	d.mailMu.Unlock()
	select {
	case d.signal <- struct{}{}:
	default:
	}
}

// take pops the pending final, or reports none.
func (d *Detector) take() (voiceevent.STTFinal, bool) {
	d.mailMu.Lock()
	defer d.mailMu.Unlock()
	if !d.hasPending {
		return voiceevent.STTFinal{}, false
	}
	e := d.pending
	d.hasPending = false
	return e, true
}

func (d *Detector) panicCtx() context.Context {
	return safego.WithScope(d.ctx, safego.Scope{
		Logger:     d.log,
		CountPanic: safego.CounterFrom(d.metrics),
	})
}

// worker is the single owner of all detector state. It folds PCM features,
// delivered NPC/Butler/Stand-in replies, notable tool executions, and human
// finals until Close (ctx cancel). The done channel is closed on exit.
func (d *Detector) worker() {
	pctx := d.panicCtx()
	defer close(d.done)
	defer safego.Recover(pctx, safego.ComponentWireNPC)
	w := &workerState{
		feat:  featureState{},
		turns: map[string]*pendingAgentTurn{},
	}
	for {
		select {
		case <-d.ctx.Done():
			return
		case ff := <-d.features:
			w.feat.fold(ff, d.now().Unix())
		case ev := <-d.events:
			safego.Call(pctx, safego.ComponentWireNPC, func() {
				d.handleDialogEvent(w, ev)
			})
		case <-d.signal:
			// Drain already-queued features and NPC/tool events before evaluating
			// this human final so context ordering is deterministic.
			d.drainAuxiliary(pctx, w)
			if e, ok := d.take(); ok {
				safego.Call(pctx, safego.ComponentWireNPC, func() {
					d.handleFinal(w, e)
				})
			}
		}
	}
}

func (d *Detector) drainAuxiliary(pctx context.Context, w *workerState) {
	for {
		select {
		case ff := <-d.features:
			w.feat.fold(ff, d.now().Unix())
		case ev := <-d.events:
			safego.Call(pctx, safego.ComponentWireNPC, func() {
				d.handleDialogEvent(w, ev)
			})
		default:
			return
		}
	}
}

func (d *Detector) resolveDisplayName(speakerID string) string {
	if speakerID == "" {
		return ""
	}
	if d.cfg.SpeakerName != nil {
		if name := strings.TrimSpace(d.cfg.SpeakerName(speakerID)); name != "" {
			return name
		}
	}
	return "Speaker " + speakerID
}

func (d *Detector) handleDialogEvent(w *workerState, ev voiceevent.Event) {
	switch e := ev.(type) {
	case voiceevent.AddressRouted:
		t := w.turn(e.TurnID)
		if t == nil {
			return
		}
		if e.Target.Name != "" {
			t.targetName = e.Target.Name
		}
		if e.Target.AgentRole != "" {
			t.role = e.Target.AgentRole
		}
	case voiceevent.SpeakRequested:
		t := w.turn(e.TurnID)
		if t == nil {
			return
		}
		if e.Target.Name != "" {
			t.targetName = e.Target.Name
		}
		if e.Target.AgentRole != "" {
			t.role = e.Target.AgentRole
		}
	case voiceevent.TTSInvoked:
		t := w.turn(e.TurnID)
		if t == nil {
			return
		}
		if text := strings.TrimSpace(e.Sentence); text != "" {
			t.awaiting = append(t.awaiting, text)
			if !e.At.IsZero() {
				t.at = e.At
			}
		}
	case voiceevent.FirstAudio:
		t := w.turns[e.TurnID]
		if t == nil || len(t.awaiting) == 0 {
			return
		}
		t.delivered = append(t.delivered, t.awaiting[0])
		t.awaiting = t.awaiting[1:]
		if !e.At.IsZero() {
			t.at = e.At
		}
	case voiceevent.TTSStreamFailed:
		t := w.turns[e.TurnID]
		if t == nil {
			return
		}
		// A stream failure always names the most recently dispatched sentence
		// (relay.go's ordering). If that sentence is still awaiting its
		// FirstAudio, drop it from the tail of the queue; if its FirstAudio
		// already arrived (single-sentence turn, or the failure landed after the
		// first chunk), retract it from the delivered set instead, so a sentence
		// the table never fully heard does not reach the classifier.
		if len(t.awaiting) > 0 {
			t.awaiting = t.awaiting[:len(t.awaiting)-1]
		} else if len(t.delivered) > 0 {
			t.delivered = t.delivered[:len(t.delivered)-1]
		}
	case voiceevent.TurnEnded:
		t := w.turns[e.TurnID]
		delete(w.turns, e.TurnID)
		if t == nil || len(t.delivered) == 0 {
			return
		}
		joined := strings.Join(t.delivered, " ")
		at := t.at
		if at.IsZero() {
			at = e.At
		}
		if at.IsZero() {
			at = d.now()
		}
		label := agentRoleLabel(t.targetName, t.role)
		w.appendResolvedLine(finalLine{
			displayName: label,
			text:        joined,
			at:          at,
		})
		d.state.AddLine(at, "", label, joined)
		w.hadAgentReply = true
	case voiceevent.ToolExecuted:
		summary := strings.TrimSpace(e.Summary)
		if summary == "" {
			return
		}
		at := e.At
		if at.IsZero() {
			at = d.now()
		}
		label := "[Tool " + e.Tool + "]"
		if e.AgentName != "" {
			label = fmt.Sprintf("[Tool %s by %s]", e.Tool, e.AgentName)
		}
		w.appendResolvedLine(finalLine{
			displayName: label,
			text:        summary,
			at:          at,
		})
		d.state.AddLine(at, "", label, summary)
		w.hadNotableTool = true
	}
}

func (w *workerState) turn(turnID string) *pendingAgentTurn {
	if turnID == "" {
		return nil
	}
	if t, ok := w.turns[turnID]; ok {
		return t
	}
	if len(w.turns) >= maxTrackedTurns {
		// Evict an arbitrary stale turn to stay bounded.
		for k := range w.turns {
			delete(w.turns, k)
			break
		}
	}
	t := &pendingAgentTurn{}
	w.turns[turnID] = t
	return t
}

func agentRoleLabel(name string, role string) string {
	prefix := "NPC"
	switch role {
	case voiceevent.AgentRoleButler:
		prefix = "Butler"
	case voiceevent.AgentRoleStandIn:
		prefix = "Stand-in"
	}
	if name == "" {
		return prefix
	}
	return prefix + " " + name
}

// handleFinal appends the final to the rolling window and classifies on
// cadence (with smart activity gating: skips pure filler stretches, fires
// early when a vocal spike, multi-speaker overlap, or notable tool occurred).
func (d *Detector) handleFinal(w *workerState, e voiceevent.STTFinal) {
	defer d.notifyHandled()
	// An empty / whitespace-only final carries no new transcript signal (a VAD blip,
	// a dropped recognition). It does NOT count toward the cadence: otherwise a run
	// of blank finals would fire a PAID classify over an unchanged window.
	text := strings.TrimSpace(e.Text)
	if text == "" {
		return
	}
	displayName := d.resolveDisplayName(e.SpeakerID)
	w.appendResolvedLine(finalLine{
		speaker:     e.SpeakerID,
		displayName: displayName,
		text:        text,
		at:          e.At,
	})
	d.state.AddLine(e.At, e.SpeakerID, displayName, text)

	w.finalsSinceClassify++
	w.wordsSinceClassify += len(strings.Fields(text))

	fastThreshold := d.cfg.ClassifyEvery / 2
	if fastThreshold < 2 {
		fastThreshold = 2
	}
	fastTrigger := d.cfg.ClassifyEvery >= 4 &&
		w.finalsSinceClassify >= fastThreshold &&
		(w.hadNotableTool || w.feat.hasExcitementHint())

	if !fastTrigger && w.finalsSinceClassify < d.cfg.ClassifyEvery {
		return
	}

	// Smart activity gating (#694): skip an LLM call on pure single-word filler
	// stretches when there are no NPC replies, notable tool calls, or vocal
	// excitement hints. Never triggers when ClassifyEvery < 4 (preserves tight
	// unit-test cadences).
	if !fastTrigger && d.cfg.ClassifyEvery >= 4 &&
		w.wordsSinceClassify < d.cfg.ClassifyEvery*2 &&
		!w.hadNotableTool && !w.hadAgentReply && !w.feat.hasExcitementHint() {
		w.finalsSinceClassify = 0
		w.wordsSinceClassify = 0
		return
	}

	w.finalsSinceClassify = 0
	w.wordsSinceClassify = 0
	w.hadNotableTool = false
	w.hadAgentReply = false
	d.classify(w, e)
}

// notifyHandled is the white-box serialization hook (no-op in production).
func (d *Detector) notifyHandled() {
	if d.handled == nil {
		return
	}
	select {
	case d.handled <- struct{}{}:
	default:
	}
}

func (w *workerState) appendResolvedLine(l finalLine) {
	w.window = append(w.window, l)
	if len(w.window) > windowCap {
		w.window = w.window[len(w.window)-windowCap:]
	}
}

// classify runs one classifier pass, honoring the session-scoped cap, cooldown,
// and spend gate, and promotes to a trigger after ConfirmWindows consecutive
// at-or-above-Bar scores.
func (d *Detector) classify(w *workerState, e voiceevent.STTFinal) {
	now := d.now()
	canRun, inCooldown := d.state.CanClassify(now, d.cfg.MaxCandidates, d.cfg.Cooldown)
	if !canRun {
		if inCooldown {
			w.consecutiveHigh = 0
			w.firstHighAt = time.Time{}
		}
		return
	}
	// Spend gate: never classify (an LLM call is spend) when the session's soft cap
	// is crossed. Checked before EVERY classify (ADR-0046).
	if d.gate != nil && !d.gate.AllowTurn() {
		d.state.MarkDisarmed()
		d.log.Info("highlight detector disarmed: spend gate closed")
		return
	}

	summary := w.feat.summarize(d.cfg.SpeakerName)
	req := buildRequest(d.model, w.window, summary.Text)
	cls, outcome, raw := d.runClassifier(req)
	d.classifyMetric.HighlightClassify(outcome)
	d.logClassify(w, cls, outcome, raw)
	d.notifyClassified(cls)

	if cls.score >= d.cfg.Bar {
		if w.consecutiveHigh == 0 {
			w.firstHighAt = e.At
			if w.firstHighAt.IsZero() {
				w.firstHighAt = now
			}
		}
		w.consecutiveHigh++
	} else {
		w.consecutiveHigh = 0
		w.firstHighAt = time.Time{}
	}
	if w.consecutiveHigh < d.cfg.ConfirmWindows {
		return
	}
	d.emit(w, w.firstHighAt, cls, now)
	w.consecutiveHigh = 0
	w.firstHighAt = time.Time{}
	d.state.RecordTrigger(now)
}

// emit builds the trigger anchored on the moment's tight offsets (when provided
// by the classifier) or its first-evidence time, and cuts the tape snapshot
// after any remaining Tail wait so reaction audio exists in the ring.
func (d *Detector) emit(w *workerState, anchor time.Time, cls classification, now time.Time) {
	at := anchor
	if at.IsZero() {
		at = now
	}
	from, to := d.computeClipRange(w, at, cls, now)
	excerpt := cls.excerpt
	if excerpt == "" {
		excerpt = w.recentText()
	}
	reason := cls.reason
	if cls.title != "" {
		if reason == "" {
			reason = cls.title
		} else if !strings.Contains(strings.ToLower(reason), strings.ToLower(cls.title)) {
			reason = cls.title + " — " + reason
		}
	}
	trig := Trigger{
		At:         at,
		From:       from,
		To:         to,
		Score:      cls.score,
		Title:      cls.title,
		Category:   cls.category,
		SpeakerIDs: w.speakerIDs(),
		Excerpt:    excerpt,
		Reason:     reason,
	}
	d.log.Info("highlight trigger confirmed",
		"score", trig.Score,
		"category", trig.Category,
		"title", trig.Title,
		"from", trig.From,
		"to", trig.To)
	wait := d.cfg.Tail
	if cls.startOffsetSec != nil && cls.endOffsetSec != nil {
		// When the model picked an explicit end offset, wait only if `to` is still
		// in the future relative to `now` (capped at Tail).
		if rem := to.Sub(now); rem <= 0 {
			wait = 0
		} else if rem < wait {
			wait = rem
		}
	}
	d.scheduleCutAfter(from, to, wait, trig)
}

// computeClipRange computes [from, to] for an auto-detected trigger. When the
// classifier supplies valid start_offset_sec > end_offset_sec inside the 120s
// Rollover Tape window, those tight bounds are used (expanded to at least
// minAutoClipDuration so clips are never jarring 2s fragments); otherwise it
// falls back to [anchor - Lead, anchor + Tail].
func (d *Detector) computeClipRange(w *workerState, anchor time.Time, cls classification, now time.Time) (time.Time, time.Time) {
	lo := now.Add(-tape.Window)
	hi := now.Add(d.cfg.Tail)

	if cls.startOffsetSec != nil && cls.endOffsetSec != nil {
		s := *cls.startOffsetSec
		e := *cls.endOffsetSec
		maxSec := float64(tape.Window / time.Second)
		if s >= 0 && e >= 0 && s <= maxSec && e <= maxSec && s > e {
			ref := w.latestAt()
			if ref.IsZero() {
				ref = now
			}
			from := ref.Add(-time.Duration(s * float64(time.Second)))
			to := ref.Add(-time.Duration(e * float64(time.Second)))
			if to.Sub(from) < minAutoClipDuration {
				need := minAutoClipDuration - to.Sub(from)
				from = from.Add(-need)
			}
			if from.Before(lo) {
				from = lo
			}
			if to.After(hi) {
				to = hi
			}
			if !to.After(from) {
				to = from.Add(minAutoClipDuration)
				if to.After(hi) {
					to = hi
				}
			}
			return from, to
		}
	}

	from := anchor.Add(-d.cfg.Lead)
	to := anchor.Add(d.cfg.Tail)
	if from.Before(lo) {
		from = lo
	}
	return from, to
}

func (w *workerState) latestAt() time.Time {
	var latest time.Time
	for _, l := range w.window {
		if !l.at.IsZero() && l.at.After(latest) {
			latest = l.at
		}
	}
	return latest
}

// scheduleCut waits out Tail on a goroutine, then cuts the tape snapshot for
// [from, to] and hands the completed trigger to the sink.
func (d *Detector) scheduleCut(from, to time.Time, trig Trigger) {
	d.scheduleCutAfter(from, to, d.cfg.Tail, trig)
}

// scheduleCutAfter waits out wait on a goroutine, then cuts the tape snapshot
// for [from, to] and hands the completed trigger to the sink.
func (d *Detector) scheduleCutAfter(from, to time.Time, wait time.Duration, trig Trigger) {
	pctx := d.panicCtx()
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer safego.Recover(pctx, safego.ComponentWireNPC)
		if wait > 0 {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-d.ctx.Done():
			}
		}
		if d.snap != nil {
			trig.Snapshot = d.snap(from, to)
			// The clip's audio is the authority on whose voice it holds (ADR-0051).
			// A reaction-driven moment (laughter, gasps, overlap) often carries a
			// consented player who produced no STTFinal in the transcript window, or
			// who only reacted during Tail — their voice is in clip.wav but would be
			// missing from speaker_ids, so a later consent Revoke
			// (Store.TakeSpeakerCandidates, `$2 = ANY(speaker_ids)`) would miss the
			// candidate. The snapshot's lanes are exactly the consented humans whose
			// frames are in the clip (the tape never holds an unconsented lane), so
			// they replace the transcript-derived set whenever audio was captured.
			// The transcript set stays only as the fallback for an audio-less cut.
			if trig.Snapshot.HasAudio() {
				trig.SpeakerIDs = trig.Snapshot.SpeakerIDs()
			}
		}
		d.sink.HandleTrigger(trig)
	}()
}

const classifyExcerptRunes = 200
const classifyTimeout = 30 * time.Second

func (d *Detector) runClassifier(req llm.Request) (classification, observe.HighlightOutcome, string) {
	ctx, cancel := context.WithTimeout(d.ctx, d.classifyTimeout)
	defer cancel()
	stream, err := d.provider.Complete(ctx, req)
	if err != nil {
		d.log.Warn("highlight classify: llm complete", "err", err)
		return classification{}, observe.HighlightLLMError, ""
	}
	var sb strings.Builder
	var usage llm.Usage
	var haveUsage bool
	var streamErr bool
	for ev := range stream {
		switch ev.Type {
		case llm.EventText:
			sb.WriteString(ev.Text)
		case llm.EventUsage:
			usage, haveUsage = ev.Usage, true
		case llm.EventError:
			d.log.Warn("highlight classify: llm stream error", "err", ev.Err)
			streamErr = true
		}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) && d.ctx.Err() == nil {
		d.log.Warn("highlight classify: timeout", "after", d.classifyTimeout)
		streamErr = true
	}
	in, out := usage.InputTokens, usage.OutputTokens
	if !haveUsage {
		in = estimateTokens(promptRunes(req))
		out = estimateTokens(utf8.RuneCountInString(sb.String()))
	}
	d.metrics.LLMTokens(d.cfg.ProviderLabel, d.model, in, out)
	raw := sb.String()
	cls, parsed := parseClassification(raw)
	if streamErr {
		return cls, observe.HighlightLLMError, raw
	}
	if !parsed {
		return cls, observe.HighlightParseFailed, raw
	}
	return cls, observe.HighlightOK, raw
}

func boundExcerpt(text string, n int) string {
	if utf8.RuneCountInString(text) <= n {
		return text
	}
	runes := []rune(text)
	return string(runes[:n])
}

func (d *Detector) logClassify(w *workerState, cls classification, outcome observe.HighlightOutcome, raw string) {
	switch outcome {
	case observe.HighlightParseFailed:
		d.log.Warn("highlight classify: unparseable verdict",
			"outcome", string(outcome),
			"window", len(w.window),
			"excerpt", boundExcerpt(raw, classifyExcerptRunes))
	case observe.HighlightLLMError:
		d.log.Warn("highlight classify",
			"parsed", false,
			"window", len(w.window),
			"outcome", string(outcome))
	case observe.HighlightOK:
		d.log.Info("highlight classify",
			"score", cls.score,
			"bar", d.cfg.Bar,
			"category", cls.category,
			"parsed", true,
			"window", len(w.window),
			"outcome", string(outcome))
	}
}

func (d *Detector) notifyClassified(c classification) {
	if d.classified == nil {
		return
	}
	select {
	case d.classified <- c:
	default:
	}
}

func (w *workerState) recentText() string {
	n := len(w.window)
	if n > 4 {
		n = 4
	}
	parts := make([]string, 0, n)
	for _, l := range w.window[len(w.window)-n:] {
		parts = append(parts, l.text)
	}
	return strings.Join(parts, " ")
}

func (w *workerState) speakerIDs() []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range w.window {
		if l.speaker == "" || seen[l.speaker] {
			continue
		}
		seen[l.speaker] = true
		out = append(out, l.speaker)
	}
	return out
}

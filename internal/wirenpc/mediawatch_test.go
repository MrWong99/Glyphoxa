package wirenpc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	gxvoice "github.com/MrWong99/Glyphoxa/pkg/voice"
)

// stallMetrics counts MediaStallRebuild; every other MetricsRecorder method is
// unreachable through the watchdog, so the embedded nil interface never fires.
type stallMetrics struct {
	gxvoice.MetricsRecorder
	mu sync.Mutex
	n  int
}

func (m *stallMetrics) MediaStallRebuild(string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.n++
}

func (m *stallMetrics) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.n
}

// watchHarness drives mediaWatchdog.check by hand — the idleclose test shape:
// a hand-advanced clock, a mutable liveness snapshot, and the cancel cause
// observable on a real context.
type watchHarness struct {
	w       *mediaWatchdog
	ctx     context.Context
	metrics *stallMetrics
	logs    *bytes.Buffer

	mu       sync.Mutex
	liveness gxvoice.MediaLiveness
	ok       bool
	suspects int
	now      time.Time
}

var watchBase = time.Date(2026, 8, 29, 20, 0, 0, 0, time.UTC)

func newWatchHarness(t *testing.T, window time.Duration) *watchHarness {
	t.Helper()
	ctx, cancel := context.WithCancelCause(context.Background())
	t.Cleanup(func() { cancel(nil) })
	h := &watchHarness{ctx: ctx, metrics: &stallMetrics{}, logs: &bytes.Buffer{}, ok: true, now: watchBase}
	h.w = newMediaWatchdog(
		func() (gxvoice.MediaLiveness, bool) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.liveness, h.ok
		},
		cancel,
		func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.suspects++
		},
		h.metrics,
		slog.New(slog.NewTextHandler(h.logs, nil)),
		"g1",
		window,
	)
	// run() stamps these; the by-hand tests drive check() directly, so mirror
	// run's initialization here.
	h.w.lastMove = watchBase
	h.w.lastAnyMove = watchBase
	h.w.lastLog = watchBase
	return h
}

// set installs a snapshot from a connection whose DAVE session is ready — the
// state every tier-1/tier-2 test is about. setRaw leaves DaveReady as given.
func (h *watchHarness) set(ml gxvoice.MediaLiveness, ok bool) {
	ml.DaveReady = true
	h.setRaw(ml, ok)
}

func (h *watchHarness) setRaw(ml gxvoice.MediaLiveness, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.liveness = ml
	h.ok = ok
}

// advance moves the clock and runs one check, like idleclose's advance helper.
func (h *watchHarness) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	now := h.now
	h.mu.Unlock()
	h.w.check(now)
}

func (h *watchHarness) suspectCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.suspects
}

func TestMediaWatchdogQuietTableNeverFires(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	// Packets flowed once, then a genuinely quiet table: no Speaking events.
	h.set(gxvoice.MediaLiveness{Packets: 100}, true)
	for range 60 { // 10 minutes of silence
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatal("watchdog fired on a quiet table with no speaking evidence")
	}
	if context.Cause(h.ctx) != nil {
		t.Fatal("cycle was cancelled on a quiet table")
	}
}

func TestMediaWatchdogFiresOnStallWithSpeakingEvidence(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	h.set(gxvoice.MediaLiveness{Packets: 100}, true)
	h.advance(10 * time.Second) // counter move observed; lastMove = base+10s

	// The pipe dies; participants keep announcing speech on the healthy ws.
	h.set(gxvoice.MediaLiveness{Packets: 100, Keepalives: 7, LastSpeaking: watchBase.Add(30 * time.Second)}, true)
	h.advance(20 * time.Second) // 20s stall: under the window, no verdict
	if h.w.fired {
		t.Fatal("fired before the stall window elapsed")
	}
	h.advance(40 * time.Second) // 60s since lastMove: verdict
	if !h.w.fired {
		t.Fatal("did not fire on a stall with speaking evidence")
	}
	if cause := context.Cause(h.ctx); !errors.Is(cause, errMediaStall) {
		t.Fatalf("cycle cause = %v, want errMediaStall", cause)
	}
	if h.metrics.count() != 1 {
		t.Fatalf("MediaStallRebuild recorded %d times, want 1", h.metrics.count())
	}
	if h.suspectCount() != 1 {
		t.Fatalf("MediaSuspect called %d times, want 1", h.suspectCount())
	}
	if !bytes.Contains(h.logs.Bytes(), []byte("inbound media path stalled")) {
		t.Fatal("stall verdict was not logged")
	}
}

func TestMediaWatchdogMovingPacketsResetTheWindow(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	packets := uint64(0)
	for i := range 20 { // 200s of healthy flow with steady speaking
		packets += 50
		h.set(gxvoice.MediaLiveness{Packets: packets, Delivered: packets, LastSpeaking: watchBase.Add(time.Duration(i) * 10 * time.Second)}, true)
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatal("fired while packets kept flowing and decrypting")
	}
}

func TestMediaWatchdogSpeakingBeforeLastAudioIsNotEvidence(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	// Someone spoke, audio flowed, and THEN the table went quiet: the speaking
	// event predates the last audio movement, so silence is not suspicious.
	h.set(gxvoice.MediaLiveness{Packets: 100, LastSpeaking: watchBase.Add(5 * time.Second)}, true)
	h.advance(10 * time.Second) // move observed at base+10s, after the speak
	for range 30 {
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatal("fired although the last speaking event predates the last audio")
	}
}

func TestMediaWatchdogNeverReceivedDoublesTheWindow(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	// No packet ever arrived (e.g. a long DAVE handshake), but someone speaks
	// (comfortably past the one-tick slack on lastMove, which starts at base).
	h.set(gxvoice.MediaLiveness{Packets: 0, LastSpeaking: watchBase.Add(20 * time.Second)}, true)
	h.advance(60 * time.Second) // over the window, under 2x
	if h.w.fired {
		t.Fatal("fired inside the doubled never-received grace window")
	}
	h.advance(40 * time.Second) // 100s > 90s
	if !h.w.fired {
		t.Fatal("never fired on a connection that never received a packet despite speaking")
	}
}

func TestMediaWatchdogDisabledWindowLogsButNeverFires(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, -1)
	h.set(gxvoice.MediaLiveness{Packets: 100, LastSpeaking: watchBase.Add(30 * time.Second)}, true)
	for range 30 { // 5 minutes of dead pipe with speaking evidence
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatal("fired although the verdict is disabled")
	}
	if !bytes.Contains(h.logs.Bytes(), []byte("voice media liveness")) {
		t.Fatal("liveness log did not run with the verdict disabled")
	}
}

func TestMediaWatchdogDisabledWindowNeverFiresOnDaveNotReady(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, -1)
	h.setRaw(gxvoice.MediaLiveness{Echoes: 5, Keepalives: 20, DavePeers: 1}, true)
	for range 30 { // 5 minutes of a stuck handshake
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatal("fired although the verdict is disabled")
	}
	if !bytes.Contains(h.logs.Bytes(), []byte("dave_ready=false")) {
		t.Fatalf("liveness line does not say the receiver is gated: %s", h.logs)
	}
}

func TestMediaWatchdogNoTransportMonitorStaysInert(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	h.set(gxvoice.MediaLiveness{LastSpeaking: watchBase.Add(10 * time.Second)}, false)
	for range 30 {
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatal("fired without a transport monitor: no signal is not no traffic")
	}
	if bytes.Contains(h.logs.Bytes(), []byte("voice media liveness")) {
		t.Fatal("liveness log ran without a transport monitor to read")
	}
}

func TestMediaWatchdogLivenessLogCadence(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	h.set(gxvoice.MediaLiveness{Packets: 10, Keepalives: 3}, true)
	for range 6 { // one minute
		h.advance(10 * time.Second)
	}
	logs := h.logs.String()
	if got := bytes.Count([]byte(logs), []byte("voice media liveness")); got != 1 {
		t.Fatalf("liveness lines after 60s = %d, want exactly 1", got)
	}
	if !bytes.Contains([]byte(logs), []byte("packets_delta=10")) {
		t.Fatalf("liveness line missing packet delta: %s", logs)
	}
}

func TestClassifyFatalTreatsMediaStallAsTransient(t *testing.T) {
	t.Parallel()
	if fe := classifyFatal(errMediaStall); fe != nil {
		t.Fatalf("classifyFatal(errMediaStall) = %v; a media stall must reconnect, not kill the session", fe)
	}
}

func TestMediaWatchdogEchoCessationFiresWithoutSpeaking(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	// The socket proved the server echoes keepalives; then EVERYTHING stops —
	// the #633 signature, with no reliance on Speaking relays at all.
	h.set(gxvoice.MediaLiveness{Packets: 100, Echoes: 5, Keepalives: 20}, true)
	h.advance(10 * time.Second)
	h.advance(20 * time.Second)
	if h.w.fired {
		t.Fatal("fired before the stall window")
	}
	h.advance(30 * time.Second) // 50s since anything arrived
	if !h.w.fired {
		t.Fatal("echo cessation did not fire: the watchdog depends on Speaking relays Discord does not guarantee")
	}
	if cause := context.Cause(h.ctx); !errors.Is(cause, errMediaStall) {
		t.Fatalf("cycle cause = %v, want errMediaStall", cause)
	}
	if h.suspectCount() != 1 || h.metrics.count() != 1 {
		t.Fatalf("suspect/metric = %d/%d, want 1/1", h.suspectCount(), h.metrics.count())
	}
}

func TestMediaWatchdogQuietTableWithEchoesNeverFires(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	// A quiet table on a HEALTHY socket: RTP stops but the server keeps
	// echoing our keepalives — the echoes moving is proof of life.
	echoes := uint64(0)
	for range 90 { // 15 minutes of silence
		echoes += 2
		h.set(gxvoice.MediaLiveness{Packets: 100, Echoes: echoes, Keepalives: echoes}, true)
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatal("fired on a quiet table whose socket was demonstrably alive")
	}
}

func TestMediaWatchdogUnprovenEchoesNeverArmTheEchoTier(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	// A server generation that never echoes: echo count stays under the arm
	// threshold, so echo absence alone must never be read as death.
	h.set(gxvoice.MediaLiveness{Packets: 100, Echoes: 2, Keepalives: 50}, true)
	for range 60 { // 10 minutes of quiet
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatal("fired on echo absence although the socket never proved the server echoes")
	}
}

func TestMediaWatchdogAloneInEmptyChannelNeverFires(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	// A Voice Session started before any player joined: Discord establishes
	// the DAVE group only with a second member, so the Bot is not ready for as
	// long as it sits alone. Nothing is wrong and a rebuild would only rejoin
	// the same empty channel — Idle Close is this table's only policy.
	keepalives := uint64(0)
	for range 120 { // 20 minutes, past a whole Idle Close Window
		keepalives += 2
		h.setRaw(gxvoice.MediaLiveness{Keepalives: keepalives}, true)
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatalf("a Bot waiting alone in an empty channel was convicted: %s", h.logs)
	}
	if h.suspectCount() != 0 || h.metrics.count() != 0 {
		t.Fatalf("suspect/metric = %d/%d, want 0/0", h.suspectCount(), h.metrics.count())
	}
	if !bytes.Contains(h.logs.Bytes(), []byte("dave_ready=false dave_peers=0")) {
		t.Fatalf("liveness line does not show the Bot waiting alone: %s", h.logs)
	}
}

func TestMediaWatchdogLeftAloneAfterBeingReadyNeverFires(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	h.set(gxvoice.MediaLiveness{Packets: 100, Echoes: 5, Keepalives: 20, DavePeers: 1}, true)
	h.advance(10 * time.Second)
	// Everyone left and the voice connection re-negotiated in place: the group
	// is unestablished again and the Bot is alone. Being ready once does not
	// make this a stuck handshake.
	h.setRaw(gxvoice.MediaLiveness{Packets: 100, Echoes: 5, Keepalives: 24}, true)
	for range 60 {
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatalf("a Bot left alone was convicted: %s", h.logs)
	}
}

func TestMediaWatchdogPeerJoiningALoneBotGetsAFullWindow(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	h.setRaw(gxvoice.MediaLiveness{Keepalives: 3}, true)
	for range 30 { // five minutes alone
		h.advance(10 * time.Second)
	}
	// A player joins. The time spent alone is not handshake time: the group
	// gets the whole (doubled, never-ready) window from here.
	h.setRaw(gxvoice.MediaLiveness{Keepalives: 3, DavePeers: 1}, true)
	h.advance(10 * time.Second) // peer observed at base+310s
	for range 8 {               // 80s of handshake, under the doubled 90s
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatalf("the wait alone was charged to the handshake: %s", h.logs)
	}
	// The player leaves again before the window is out: back to waiting.
	h.setRaw(gxvoice.MediaLiveness{Keepalives: 3}, true)
	for range 30 {
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatalf("fired after the only peer left: %s", h.logs)
	}
}

func TestMediaWatchdogNeverReadyWithSpeakingPeerFiresDaveNotReady(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	h.setRaw(gxvoice.MediaLiveness{Keepalives: 3}, true)
	h.advance(10 * time.Second) // not-ready observed at base+10s
	// No peer was ever announced, but a remote participant announced speech
	// during the spell: someone is there, so this is a handshake.
	h.setRaw(gxvoice.MediaLiveness{Keepalives: 3, LastSpeaking: watchBase.Add(15 * time.Second)}, true)
	h.advance(10 * time.Second) // evidence observed at base+20s
	h.advance(80 * time.Second) // 80s of handshake
	if h.w.fired {
		t.Fatal("fired inside a first handshake's doubled grace window")
	}
	h.advance(10 * time.Second) // 90s
	if !h.w.fired {
		t.Fatal("a handshake that never completed while someone spoke was never convicted")
	}
	if !bytes.Contains(h.logs.Bytes(), []byte("evidence=dave_not_ready")) {
		t.Fatalf("verdict not labelled dave_not_ready: %s", h.logs)
	}
}

func TestMediaWatchdogDaveNeverReadyWithPeerFiresDaveNotReady(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	// A first handshake that never completes although another member is in
	// the channel: the receiver never reads, so no echo ever arms tier 1 and
	// nobody has to announce speech for tier 2.
	h.setRaw(gxvoice.MediaLiveness{Keepalives: 3, DavePeers: 1}, true)
	h.advance(10 * time.Second) // handshake observed at base+10s
	for range 8 {               // base+90s: 80s gated, under the doubled 90s
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatal("fired inside a first handshake's doubled grace window")
	}
	h.advance(10 * time.Second) // 90s gated
	if !h.w.fired {
		t.Fatal("a handshake that never completed was never convicted")
	}
	if cause := context.Cause(h.ctx); !errors.Is(cause, errMediaStall) {
		t.Fatalf("cycle cause = %v, want errMediaStall", cause)
	}
	if h.suspectCount() != 1 || h.metrics.count() != 1 {
		t.Fatalf("suspect/metric = %d/%d, want 1/1", h.suspectCount(), h.metrics.count())
	}
	if !bytes.Contains(h.logs.Bytes(), []byte("evidence=dave_not_ready")) {
		t.Fatalf("verdict not labelled dave_not_ready: %s", h.logs)
	}
}

func TestMediaWatchdogStuckHandshakeOnArmedSocketIsNotEchoCessation(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	h.set(gxvoice.MediaLiveness{Packets: 100, Echoes: 5, Keepalives: 20}, true)
	h.advance(10 * time.Second)
	h.advance(10 * time.Second)

	// A re-handshake sticks: the receiver stops reading, so both counters
	// freeze exactly as they would on a dead socket.
	h.setRaw(gxvoice.MediaLiveness{Packets: 100, Echoes: 5, Keepalives: 24, DavePeers: 1}, true)
	h.advance(10 * time.Second) // not-ready observed at base+30s
	h.advance(40 * time.Second) // 40s gated: under the window
	if h.w.fired {
		t.Fatal("fired before the stall window")
	}
	h.advance(10 * time.Second) // 50s gated; ready before, so no doubling
	if !h.w.fired {
		t.Fatal("a stuck handshake on a once-ready connection was not convicted after one window")
	}
	if !bytes.Contains(h.logs.Bytes(), []byte("evidence=dave_not_ready")) {
		t.Fatalf("verdict not labelled dave_not_ready: %s", h.logs)
	}
	if bytes.Contains(h.logs.Bytes(), []byte("echo_cessation")) {
		t.Fatalf("a gated receiver was blamed on the socket: %s", h.logs)
	}
}

func TestMediaWatchdogHandshakeWindowIsNotChargedToOtherTiers(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	armed := gxvoice.MediaLiveness{Packets: 100, Echoes: 5, Keepalives: 20, DavePeers: 1}
	h.set(armed, true)
	h.advance(10 * time.Second) // counters seen moving at base+10s

	h.setRaw(armed, true)
	h.advance(10 * time.Second) // not-ready observed at base+20s
	h.advance(30 * time.Second) // base+50s: 30s gated, under the window

	// The handshake completes, the counters are still where the gate froze
	// them, and someone is talking. The gated time must not count as stall.
	armed.LastSpeaking = watchBase.Add(55 * time.Second)
	h.set(armed, true)
	h.advance(10 * time.Second) // base+60s: ready again
	h.advance(10 * time.Second)
	h.advance(20 * time.Second) // base+90s: 30s since readiness returned
	if h.w.fired {
		t.Fatalf("the handshake window was charged as a stall: %s", h.logs)
	}
	h.advance(20 * time.Second) // base+110s: 50s of real silence since ready
	if !h.w.fired {
		t.Fatal("a socket that stayed dead after the handshake was never convicted")
	}
	if !bytes.Contains(h.logs.Bytes(), []byte("evidence=echo_cessation")) {
		t.Fatalf("verdict after readiness returned should be echo_cessation: %s", h.logs)
	}
}

func TestMediaWatchdogShortHandshakeNeverFires(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	h.setRaw(gxvoice.MediaLiveness{DavePeers: 1}, true)
	h.advance(10 * time.Second)
	h.advance(10 * time.Second) // an ordinary handshake
	echoes := uint64(0)
	for range 30 { // 5 minutes of a healthy, quiet socket
		echoes += 2
		h.set(gxvoice.MediaLiveness{Echoes: echoes, Keepalives: echoes, DavePeers: 1}, true)
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatalf("fired after an ordinary handshake: %s", h.logs)
	}
}

func TestMediaWatchdogCounterResetRestartsTheGrace(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	h.set(gxvoice.MediaLiveness{Packets: 500, Echoes: 5}, true)
	h.advance(10 * time.Second)

	// The transport re-opened (voice server migration): both counters reset.
	// The rebuilt path earns a fresh grace window — and a fresh, DOUBLED one
	// for the speaking tier, since the new socket has yet to carry a packet.
	// Speaking evidence from BEFORE the reset must not convict the new socket,
	// so the announcement below lands after it.
	h.set(gxvoice.MediaLiveness{Packets: 0, Echoes: 0}, true)
	h.advance(10 * time.Second) // reset observed at base+20s
	if h.w.everMoved {
		t.Fatal("a reset packet counter did not reset everMoved")
	}
	h.set(gxvoice.MediaLiveness{Packets: 0, Echoes: 0, LastSpeaking: watchBase.Add(35 * time.Second)}, true)
	h.advance(60 * time.Second) // base+80s: 60s stall < doubled 90s window
	if h.w.fired {
		t.Fatal("fired inside the re-opened connection's doubled grace window")
	}
	h.advance(40 * time.Second) // base+120s: 100s > 90s
	if !h.w.fired {
		t.Fatal("never fired on a re-opened connection that stayed dead despite speaking")
	}
}

// The run tests execute in a synctest bubble: run's own time.Now and ticker
// are the bubble's fake clock, so no assertion waits on wall time and a
// starved scheduler cannot fail them (#689).
func TestMediaWatchdogRunLifecycle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testMediaWatchdogRunLifecycle)
}

func testMediaWatchdogRunLifecycle(t *testing.T) {
	// The cycle the watchdog ends. run is handed a DIFFERENT context, one that
	// outlives the verdict: run returning below is then run's own "fired, nothing
	// left to watch" exit, not the cancellation it has just caused.
	cycle, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	runCtx, stopRun := context.WithCancel(context.Background())
	// A failed assertion must still unwind the bubble: stopRun ends run, and
	// waiting on done keeps the goroutine from outliving the bubble.
	done := make(chan struct{})
	defer func() { stopRun(); <-done }()

	w := newMediaWatchdog(func() (gxvoice.MediaLiveness, bool) {
		return gxvoice.MediaLiveness{Packets: 1, Echoes: 5, DaveReady: true}, true
	}, cancel, nil, nil, slog.New(slog.DiscardHandler), "g1", 45*time.Second)
	go func() { w.run(runCtx); close(done) }()

	// Ticks at +10s..+50s: +10s sees the counters move and starts the stall
	// clock; at +50s nothing has arrived for 40s, still inside the 45s window.
	time.Sleep(59 * time.Second)
	synctest.Wait()
	select {
	case <-done:
		t.Fatal("run exited before the stall window elapsed")
	default:
	}
	if cause := context.Cause(cycle); cause != nil {
		t.Fatalf("cause = %v before the window elapsed, want nil", cause)
	}

	// +60s: 50s with nothing inbound >= the 45s window. run must fire on its
	// own ticker and exit after firing (it fires at most once).
	time.Sleep(time.Second)
	synctest.Wait()
	select {
	case <-done:
	default:
		t.Fatal("run did not exit after firing")
	}
	if cause := context.Cause(cycle); !errors.Is(cause, errMediaStall) {
		t.Fatalf("cause = %v, want errMediaStall", cause)
	}
}

func TestMediaWatchdogRunExitsOnCycleEnd(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testMediaWatchdogRunExitsOnCycleEnd)
}

func testMediaWatchdogRunExitsOnCycleEnd(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	w := newMediaWatchdog(func() (gxvoice.MediaLiveness, bool) { return gxvoice.MediaLiveness{DaveReady: true}, true },
		cancel, nil, nil, slog.New(slog.DiscardHandler), "g1", 45*time.Second)

	done := make(chan struct{})
	go func() { w.run(ctx); close(done) }()
	synctest.Wait() // run is parked on its ticker and the cycle
	cancel(nil)
	synctest.Wait()
	select {
	case <-done:
	default:
		t.Fatal("run leaked past its cycle's cancellation")
	}
}

func TestResolveStallCause(t *testing.T) {
	t.Parallel()
	plain := context.Background()
	if err := resolveStallCause(plain, nil); err != nil {
		t.Fatalf("clean cycle rewritten: %v", err)
	}

	fired, cancel := context.WithCancelCause(context.Background())
	cancel(errMediaStall)
	if err := resolveStallCause(fired, context.Canceled); !errors.Is(err, errMediaStall) {
		t.Fatalf("watchdog cancellation = %v, want errMediaStall", err)
	}
	// An independent error in the same tick keeps its identity — rewriting it
	// could hide a fatal classification.
	other := errors.New("gateway exploded")
	if err := resolveStallCause(fired, other); !errors.Is(err, other) {
		t.Fatalf("independent error rewritten to %v", err)
	}
}

func TestMediaWatchdogUndecryptedRTPFiresAfterWindow(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	// Start healthy: packets arrive and decrypt.
	h.set(gxvoice.MediaLiveness{Packets: 50, Delivered: 50, Echoes: 5, Keepalives: 10}, true)
	h.advance(10 * time.Second)

	// Persistent DAVE desync (#688): RTP keeps arriving (echoes also keep moving,
	// so neither tier 1 nor tier 2 sees a stall), while Delivered stays flat at 50.
	// Tick 1 stamps undecryptedSince; ticks 2..5 reach 40s elapsed (< 45s window).
	packets := uint64(50)
	echoes := uint64(5)
	for i := range 5 {
		packets += 50
		echoes += 2
		h.set(gxvoice.MediaLiveness{Packets: packets, Delivered: 50, Echoes: echoes, Keepalives: echoes}, true)
		h.advance(10 * time.Second)
		if h.w.fired {
			t.Fatalf("fired too early at tick %d", i+1)
		}
	}

	// Tick 6 reaches 50s since undecryptedSince (>= 45s stall window): verdict.
	// Plaintext silence frames arriving alongside undecrypted RTP must NOT mask it.
	packets += 55
	echoes += 2
	h.set(gxvoice.MediaLiveness{Packets: packets, Delivered: 50, SilenceDelivered: 5, Echoes: echoes, Keepalives: echoes}, true)
	h.advance(10 * time.Second)
	if !h.w.fired {
		t.Fatal("did not fire on persistent undecrypted RTP")
	}
	if cause := context.Cause(h.ctx); !errors.Is(cause, errMediaStall) {
		t.Fatalf("cycle cause = %v, want errMediaStall", cause)
	}
	if h.suspectCount() != 1 || h.metrics.count() != 1 {
		t.Fatalf("suspect/metric = %d/%d, want 1/1", h.suspectCount(), h.metrics.count())
	}
	if !bytes.Contains(h.logs.Bytes(), []byte("evidence=undecrypted_rtp")) {
		t.Fatalf("verdict not labelled undecrypted_rtp: %s", h.logs)
	}
}

func TestMediaWatchdogPlaintextSilenceOnlyNeverTripsUndecryptedRTP(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	packets := uint64(50)
	silence := uint64(0)
	echoes := uint64(5)
	h.set(gxvoice.MediaLiveness{Packets: packets, Delivered: 50, Echoes: echoes}, true)
	h.advance(10 * time.Second)

	// SFU-synthesized plaintext silence bursts on a quiet table (Packets delta
	// equals SilenceDelivered delta) must never trip undecrypted_rtp.
	for range 10 {
		packets += 5
		silence += 5
		echoes += 2
		h.set(gxvoice.MediaLiveness{Packets: packets, Delivered: 50, SilenceDelivered: silence, Echoes: echoes}, true)
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatalf("plaintext silence frames falsely tripped undecrypted_rtp: %s", h.logs)
	}
}

func TestMediaWatchdogSingleUndecryptedTickFollowedBySilenceNeverFires(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	h.set(gxvoice.MediaLiveness{Packets: 50, Delivered: 50, Echoes: 5}, true)
	h.advance(10 * time.Second)

	// A brief DAVE key-roll hiccup straddling a tick boundary (two adjacent
	// ticks of undecrypted RTP), followed by a genuinely quiet room with
	// healthy keepalive echoes, must never convict undecrypted_rtp.
	echoes := uint64(5)
	h.set(gxvoice.MediaLiveness{Packets: 51, Delivered: 50, Echoes: echoes}, true)
	h.advance(10 * time.Second)
	echoes += 2
	h.set(gxvoice.MediaLiveness{Packets: 52, Delivered: 50, Echoes: echoes}, true)
	h.advance(10 * time.Second)
	for range 12 { // 2 minutes of silence
		echoes += 2
		h.set(gxvoice.MediaLiveness{Packets: 52, Delivered: 50, Echoes: echoes}, true)
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatalf("transient undecrypted hiccup straddling a tick boundary followed by silence falsely fired: %s", h.logs)
	}
}

func TestMediaWatchdogDeliveredFrameResetsUndecryptedClock(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	packets := uint64(50)
	delivered := uint64(50)
	echoes := uint64(5)
	h.set(gxvoice.MediaLiveness{Packets: packets, Delivered: delivered, Echoes: echoes}, true)
	h.advance(10 * time.Second)

	// 30s of undecrypted RTP (under window).
	for range 3 {
		packets += 50
		echoes += 2
		h.set(gxvoice.MediaLiveness{Packets: packets, Delivered: delivered, Echoes: echoes}, true)
		h.advance(10 * time.Second)
	}
	// Recovery: a decrypted frame arrives, resetting undecryptedSince.
	packets += 50
	delivered += 1
	echoes += 2
	h.set(gxvoice.MediaLiveness{Packets: packets, Delivered: delivered, Echoes: echoes}, true)
	h.advance(10 * time.Second)

	// Another 30s of undecrypted RTP: still under the fresh 45s window.
	for range 3 {
		packets += 50
		echoes += 2
		h.set(gxvoice.MediaLiveness{Packets: packets, Delivered: delivered, Echoes: echoes}, true)
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatalf("delivered frame did not reset undecrypted_rtp clock: %s", h.logs)
	}
}

func TestMediaWatchdogUndecryptedRTPResetOnDaveNotReadyAndSocketReset(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	packets := uint64(50)
	echoes := uint64(5)
	h.set(gxvoice.MediaLiveness{Packets: packets, Delivered: 50, Echoes: echoes}, true)
	h.advance(10 * time.Second)

	// 30s of undecrypted RTP, then a short DAVE re-handshake (DaveReady=false).
	for range 3 {
		packets += 50
		echoes += 2
		h.set(gxvoice.MediaLiveness{Packets: packets, Delivered: 50, Echoes: echoes}, true)
		h.advance(10 * time.Second)
	}
	h.setRaw(gxvoice.MediaLiveness{Packets: packets, Delivered: 50, Echoes: echoes, DaveReady: false, DavePeers: 1}, true)
	h.advance(10 * time.Second)

	// Ready again: 30s of undecrypted RTP must still be under a fresh 45s window.
	for range 3 {
		packets += 50
		echoes += 2
		h.set(gxvoice.MediaLiveness{Packets: packets, Delivered: 50, Echoes: echoes}, true)
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatalf("DAVE-not-ready spell did not reset undecrypted_rtp clock: %s", h.logs)
	}

	// Socket re-open resets Packets to 0: restarts clock again.
	packets = 0
	h.set(gxvoice.MediaLiveness{Packets: 0, Delivered: 50, Echoes: 0}, true)
	h.advance(10 * time.Second)
	for range 3 {
		packets += 50
		h.set(gxvoice.MediaLiveness{Packets: packets, Delivered: 50, Echoes: 0}, true)
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatalf("socket reset did not clear undecrypted_rtp clock: %s", h.logs)
	}
}

func TestMediaWatchdogServerDeafSkipsSpeakingTierAndLogs(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	h.set(gxvoice.MediaLiveness{Packets: 100, Delivered: 100, Echoes: 5}, true)
	h.advance(10 * time.Second)

	// Bot is server-deafened: remote speakers keep announcing speech while no
	// RTP arrives (echoes keep proving the UDP socket itself is alive).
	echoes := uint64(5)
	for i := range 12 { // 2 minutes while server-deafened
		echoes += 2
		h.set(gxvoice.MediaLiveness{
			Packets:      100,
			Delivered:    100,
			Echoes:       echoes,
			Keepalives:   echoes,
			LastSpeaking: watchBase.Add(time.Duration(i+2) * 10 * time.Second),
			ServerDeaf:   true,
		}, true)
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatalf("speaking_without_audio fired while Bot was server-deafened: %s", h.logs)
	}
	logs := h.logs.Bytes()
	if got := bytes.Count(logs, []byte("voice bot is server-deafened")); got != 1 {
		t.Fatalf("server-deaf WARN logged %d times, want 1 (once per transition): %s", got, logs)
	}
	if !bytes.Contains(logs, []byte("server_deaf=true")) {
		t.Fatalf("liveness log missing server_deaf=true: %s", logs)
	}
}

func TestMediaWatchdogServerDeafEchoCessationStillFires(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	h.set(gxvoice.MediaLiveness{Packets: 100, Delivered: 100, Echoes: 5, ServerDeaf: true}, true)
	h.advance(10 * time.Second)
	// Echoes cease completely on an echo-armed socket: UDP socket itself is dead
	// even though the Bot is server-deafened.
	h.advance(50 * time.Second)
	if !h.w.fired {
		t.Fatal("echo_cessation did not fire while server-deafened")
	}
	if !bytes.Contains(h.logs.Bytes(), []byte("evidence=echo_cessation")) {
		t.Fatalf("verdict not labelled echo_cessation: %s", h.logs)
	}
}

func TestMediaWatchdogUnDeafenGrantsFreshGraceWindow(t *testing.T) {
	t.Parallel()
	h := newWatchHarness(t, 45*time.Second)
	h.set(gxvoice.MediaLiveness{Packets: 100, Delivered: 100, Echoes: 5}, true)
	h.advance(10 * time.Second) // base+10s

	// Server-deafened for 2 minutes while people speak.
	echoes := uint64(5)
	for i := range 12 {
		echoes += 2
		h.set(gxvoice.MediaLiveness{
			Packets:      100,
			Delivered:    100,
			Echoes:       echoes,
			LastSpeaking: watchBase.Add(time.Duration(i+2) * 10 * time.Second),
			ServerDeaf:   true,
		}, true)
		h.advance(10 * time.Second)
	}
	if h.w.fired {
		t.Fatal("fired while server-deafened")
	}

	// Admin un-deafens the Bot at base+140s. Time spent deafened must NOT be
	// charged to speaking_without_audio: a full 45s window starts from here.
	// Echoes keep moving so echo_cessation does not preempt speaking_without_audio.
	for _, step := range []time.Duration{10 * time.Second, 30 * time.Second} {
		echoes += 2
		h.set(gxvoice.MediaLiveness{
			Packets:      100,
			Delivered:    100,
			Echoes:       echoes,
			LastSpeaking: watchBase.Add(155 * time.Second),
			ServerDeaf:   false,
		}, true)
		h.advance(step)
	}
	if h.w.fired {
		t.Fatalf("time spent server-deafened was charged after un-deafening: %s", h.logs)
	}
	if !bytes.Contains(h.logs.Bytes(), []byte("voice bot is no longer server-deafened")) {
		t.Fatalf("un-deafen INFO log missing: %s", h.logs)
	}

	// Past the full 45s window after un-deafening with speech still arriving and
	// no RTP (echoes still alive): speaking_without_audio must fire.
	echoes += 2
	h.set(gxvoice.MediaLiveness{
		Packets:      100,
		Delivered:    100,
		Echoes:       echoes,
		LastSpeaking: watchBase.Add(155 * time.Second),
		ServerDeaf:   false,
	}, true)
	h.advance(20 * time.Second) // base+190s: 50s since un-deafen (>= 45s)
	if !h.w.fired {
		t.Fatal("speaking_without_audio did not fire after full post-un-deafen window")
	}
	if !bytes.Contains(h.logs.Bytes(), []byte("evidence=speaking_without_audio")) {
		t.Fatalf("verdict not labelled speaking_without_audio: %s", h.logs)
	}
}

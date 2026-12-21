package tape

import (
	"log/slog"
	"strconv"
	"sync"
	"testing"
	"time"
)

// base is a fixed wall-clock origin so tests can reason about At windows without
// touching the real clock.
var base = time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)

// fixedTape is a tape whose retention clock is frozen at base, so the frames
// these tests stamp at base+offset are always inside the window: they exercise
// capture, consent and the ring, not time-based retention (which has its own
// tests below).
func fixedTape(window time.Duration, consented []string, log *slog.Logger) *Tape {
	return newTape(window, consented, log, func() time.Time { return base }, time.Hour)
}

// waitDrained blocks until the owner goroutine has processed every append enqueued
// so far, by round-tripping a Snapshot (serviced on the same owner after the
// appends it follows). It makes the async mailbox observable to assertions.
func drainedSnapshot(t *testing.T, tp *Tape, from, to time.Time) Snapshot {
	t.Helper()
	return tp.Snapshot(from, to)
}

func TestAppendSnapshotRoundTrip(t *testing.T) {
	tp := fixedTape(Window, []string{"alice"}, nil)
	defer tp.Close()

	tp.AppendInbound("alice", []byte{0x01}, base)
	tp.AppendInbound("alice", []byte{0x02}, base.Add(20*time.Millisecond))

	snap := drainedSnapshot(t, tp, base.Add(-time.Second), base.Add(time.Second))
	if len(snap.Lanes) != 1 {
		t.Fatalf("lanes = %d, want 1", len(snap.Lanes))
	}
	lane := snap.Lanes[0]
	if lane.LaneID != "alice" {
		t.Fatalf("lane id = %q, want alice", lane.LaneID)
	}
	if len(lane.Frames) != 2 {
		t.Fatalf("frames = %d, want 2", len(lane.Frames))
	}
	if lane.Frames[0].Opus[0] != 0x01 || lane.Frames[1].Opus[0] != 0x02 {
		t.Fatalf("frames out of order: %v", lane.Frames)
	}
}

func TestCloseDiscards(t *testing.T) {
	tp := fixedTape(Window, []string{"alice"}, nil)
	tp.AppendInbound("alice", []byte{0x01}, base)
	// Ensure the frame is processed before Close.
	drainedSnapshot(t, tp, base.Add(-time.Second), base.Add(time.Second))

	tp.Close()

	snap := tp.Snapshot(base.Add(-time.Second), base.Add(time.Second))
	if len(snap.Lanes) != 0 {
		t.Fatalf("after Close: lanes = %d, want 0", len(snap.Lanes))
	}
	// Appends after Close are no-ops and must not panic.
	tp.AppendInbound("alice", []byte{0x99}, base)
	tp.AppendAgent([]byte{0x99}, base)
	tp.Close() // idempotent
}

func TestRingBounded(t *testing.T) {
	// A 1-second window holds 50 frames (20ms each). Append 7000-scaled: use a
	// small window so the test is fast but the drop-oldest bound is exact.
	window := time.Second // 50 frames
	tp := fixedTape(window, []string{"alice"}, nil)
	defer tp.Close()

	total := 1050
	for i := 0; i < total; i++ {
		tp.AppendInbound("alice", []byte{byte(i)}, base.Add(time.Duration(i)*20*time.Millisecond))
	}
	// Wide range so every retained frame is in-range.
	snap := drainedSnapshot(t, tp, base, base.Add(time.Hour))
	if len(snap.Lanes) != 1 {
		t.Fatalf("lanes = %d, want 1", len(snap.Lanes))
	}
	got := len(snap.Lanes[0].Frames)
	want := int(window / frameInterval) // 50
	if got != want {
		t.Fatalf("retained frames = %d, want %d (bounded drop-oldest)", got, want)
	}
	// Oldest retained frame is total-want, i.e. the earliest survivors were dropped.
	first := snap.Lanes[0].Frames[0]
	wantFirstAt := base.Add(time.Duration(total-want) * 20 * time.Millisecond)
	if !first.At.Equal(wantFirstAt) {
		t.Fatalf("oldest retained At = %v, want %v (older dropped)", first.At, wantFirstAt)
	}
}

func TestUnconsentedNeverAppears(t *testing.T) {
	tp := fixedTape(Window, []string{"alice"}, nil)
	defer tp.Close()

	tp.AppendInbound("bob", []byte{0x01}, base) // bob never consented
	tp.AppendInbound("alice", []byte{0x02}, base)

	snap := drainedSnapshot(t, tp, base.Add(-time.Second), base.Add(time.Second))
	for _, lane := range snap.Lanes {
		if lane.LaneID == "bob" {
			t.Fatalf("unconsented speaker bob appeared in tape: %+v", lane)
		}
	}
	if len(snap.Lanes) != 1 || snap.Lanes[0].LaneID != "alice" {
		t.Fatalf("want only alice lane, got %+v", snap.Lanes)
	}
}

func TestSetConsentGrantThenCapture(t *testing.T) {
	tp := fixedTape(Window, nil, nil)
	defer tp.Close()

	tp.AppendInbound("carol", []byte{0x01}, base) // not yet consented -> dropped
	tp.SetConsent("carol", true)
	tp.AppendInbound("carol", []byte{0x02}, base.Add(20*time.Millisecond))

	snap := drainedSnapshot(t, tp, base.Add(-time.Second), base.Add(time.Second))
	if len(snap.Lanes) != 1 || len(snap.Lanes[0].Frames) != 1 {
		t.Fatalf("want 1 frame after grant, got %+v", snap.Lanes)
	}
	if snap.Lanes[0].Frames[0].Opus[0] != 0x02 {
		t.Fatalf("captured the wrong frame: %v", snap.Lanes[0].Frames[0].Opus)
	}
}

func TestSetConsentRevokeClearsLane(t *testing.T) {
	tp := fixedTape(Window, []string{"alice"}, nil)
	defer tp.Close()

	tp.AppendInbound("alice", []byte{0x01}, base)
	drainedSnapshot(t, tp, base, base.Add(time.Second)) // ensure captured

	tp.SetConsent("alice", false) // revoke clears the ring

	snap := tp.Snapshot(base.Add(-time.Second), base.Add(time.Second))
	if len(snap.Lanes) != 0 {
		t.Fatalf("after revoke: lanes = %d, want 0 (ring cleared)", len(snap.Lanes))
	}
	// And future frames from alice no longer captured.
	tp.AppendInbound("alice", []byte{0x02}, base.Add(40*time.Millisecond))
	snap = drainedSnapshot(t, tp, base.Add(-time.Second), base.Add(time.Second))
	if len(snap.Lanes) != 0 {
		t.Fatalf("after revoke: alice still captured: %+v", snap.Lanes)
	}
}

func TestAppendAgentAlwaysOn(t *testing.T) {
	// No consented speakers at all: agent audio is still captured (ADR-0051).
	tp := fixedTape(Window, nil, nil)
	defer tp.Close()

	tp.AppendAgent([]byte{0x01}, base)

	snap := drainedSnapshot(t, tp, base.Add(-time.Second), base.Add(time.Second))
	if len(snap.Lanes) != 1 || snap.Lanes[0].LaneID != AgentLaneID {
		t.Fatalf("agent lane missing: %+v", snap.Lanes)
	}
	if len(snap.Lanes[0].Frames) != 1 {
		t.Fatalf("agent frames = %d, want 1", len(snap.Lanes[0].Frames))
	}
}

// TestReconcileConsentIsAuthoritative pins that ReconcileConsent replaces the
// whole consent set and clears the buffered audio of any Speaker no longer in it,
// while keeping the survivors and agent audio (#306, ADR-0051): the reseed the
// live wiring drives from the durable rows.
func TestReconcileConsentIsAuthoritative(t *testing.T) {
	tp := fixedTape(Window, []string{"alice", "bob"}, nil)
	defer tp.Close()

	tp.AppendInbound("alice", []byte{0x01}, base)
	tp.AppendInbound("bob", []byte{0x02}, base)
	tp.AppendAgent([]byte{0x03}, base)
	drainedSnapshot(t, tp, base.Add(-time.Second), base.Add(time.Second)) // ensure captured

	// Durable truth is now: only alice consents. Reconcile to it.
	tp.ReconcileConsent([]string{"alice"})

	snap := tp.Snapshot(base.Add(-time.Second), base.Add(time.Second))
	lanes := map[string]int{}
	for _, l := range snap.Lanes {
		lanes[l.LaneID] = len(l.Frames)
	}
	if _, ok := lanes["bob"]; ok {
		t.Fatalf("bob's ring not cleared by reconcile: %+v", snap.Lanes)
	}
	if lanes["alice"] != 1 {
		t.Fatalf("alice dropped by reconcile: %+v", snap.Lanes)
	}
	if lanes[AgentLaneID] != 1 {
		t.Fatalf("agent audio dropped by reconcile: %+v", snap.Lanes)
	}

	// bob is no longer consented -> future frames dropped; alice still captured.
	tp.AppendInbound("bob", []byte{0x04}, base.Add(20*time.Millisecond))
	tp.AppendInbound("alice", []byte{0x05}, base.Add(20*time.Millisecond))
	snap = drainedSnapshot(t, tp, base.Add(-time.Second), base.Add(time.Second))
	for _, l := range snap.Lanes {
		if l.LaneID == "bob" {
			t.Fatalf("bob recaptured after reconcile-out: %+v", l)
		}
	}
}

// TestAppendRingDropsStragglerAfterRevoke pins finding 3's guard: the owner
// re-checks consent inside appendRing, so a frame that was consented at enqueue
// but whose Speaker lost consent before it is applied never enters the ring — even
// bypassing the enqueue-time gate (white-box: call the owner path directly).
func TestAppendRingDropsStragglerAfterRevoke(t *testing.T) {
	tp := fixedTape(Window, []string{"alice"}, nil)
	defer tp.Close()

	// Simulate the race: consent revoked (set no longer has alice), but a straggler
	// frame reaches the owner's appendRing. It must be dropped, not stored.
	tp.ReconcileConsent(nil) // nobody consented
	rings := map[string]*ring{}
	tp.warnedLanes = map[string]struct{}{}
	tp.appendRing(rings, "alice", Frame{Opus: []byte{0x01}, At: base})
	if _, ok := rings["alice"]; ok {
		t.Fatalf("straggler frame for revoked speaker entered the ring")
	}

	// Agent lane is never consent-gated: its straggler is always kept.
	tp.appendRing(rings, AgentLaneID, Frame{Opus: []byte{0x02}, At: base})
	if _, ok := rings[AgentLaneID]; !ok {
		t.Fatalf("agent frame dropped by consent re-check")
	}
}

func TestSnapshotConsistentUnderConcurrentAppends(t *testing.T) {
	tp := fixedTape(Window, []string{"alice", "bob"}, nil)
	defer tp.Close()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for _, id := range []string{"alice", "bob"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				tp.AppendInbound(id, []byte{byte(i)}, base.Add(time.Duration(i)*time.Millisecond))
			}
		}(id)
	}
	// Take many snapshots concurrently; the race detector guards internal state.
	for i := 0; i < 200; i++ {
		snap := tp.Snapshot(base, base.Add(time.Hour))
		for _, lane := range snap.Lanes {
			// Frames must be sorted ascending — a torn read would violate this.
			for j := 1; j < len(lane.Frames); j++ {
				if lane.Frames[j].At.Before(lane.Frames[j-1].At) {
					t.Errorf("snapshot frames not sorted: lane %s", lane.LaneID)
				}
			}
		}
	}
	close(stop)
	wg.Wait()
}

func BenchmarkAppendInbound(b *testing.B) {
	tp := fixedTape(Window, []string{"alice"}, nil)
	defer tp.Close()
	// The owner goroutine drains the mailbox; steady-state append is enqueue (or,
	// under backlog, the drop-oldest path) — both must be allocation-free.
	opus := []byte{0x01, 0x02, 0x03}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tp.AppendInbound("alice", opus, base)
	}
}

// fakeClock is a settable retention clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// TestSnapshotNeverReturnsAudioOlderThanTheWindow (A3, ADR-0051): a Speaker who
// said ten seconds an hour ago and has been silent since (Discord sends no frames
// in silence, so nothing ever overwrote the ring) has NO audio on tape now,
// however wide a range the Snapshot asks for. The ring was bounded by frame
// count only, so that audio used to be returned.
func TestSnapshotNeverReturnsAudioOlderThanTheWindow(t *testing.T) {
	tp := New(Window, []string{"u1"}, nil)
	defer tp.Close()
	t0 := time.Now().Add(-time.Hour)
	for i := 0; i < 500; i++ { // 10s of frames, an hour ago
		tp.AppendInbound("u1", []byte{1}, t0.Add(time.Duration(i)*20*time.Millisecond))
	}
	recent := time.Now().Add(-time.Second)
	tp.AppendInbound("u1", []byte{2}, recent)

	s := tp.Snapshot(t0.Add(-time.Minute), time.Now().Add(time.Minute))
	if len(s.Lanes) != 1 || len(s.Lanes[0].Frames) != 1 || !s.Lanes[0].Frames[0].At.Equal(recent) {
		n := 0
		for _, l := range s.Lanes {
			n += len(l.Frames)
		}
		t.Fatalf("snapshot holds %d frames, want exactly the 1 inside the %s window", n, Window)
	}
}

// TestSweepDropsExpiredAudioWithoutAnyTraffic (A3): retention does not wait for
// someone to ask. With no append and no Snapshot, the periodic sweep alone drops
// audio once it is older than the window.
func TestSweepDropsExpiredAudioWithoutAnyTraffic(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	tp := newTape(Window, []string{"u1"}, nil, clock.now, 2*time.Millisecond)
	defer tp.Close()
	for i := 0; i < 50; i++ {
		tp.AppendInbound("u1", []byte{1}, clock.now())
	}
	if got := tp.heldFrames(); got != 50 {
		t.Fatalf("held frames = %d, want 50 while inside the window", got)
	}

	clock.advance(Window + time.Second)
	deadline := time.Now().Add(3 * time.Second)
	for tp.heldFrames() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("sweep left %d frames older than the window on tape", tp.heldFrames())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestSilentLanesExpireAndFreeTheirSlot (A3): a lane with no audio inside the
// window is forgotten, so Speakers who left (or whose id changed) do not pin the
// maxLanes cap for the rest of the session and lock a new Speaker out.
func TestSilentLanesExpireAndFreeTheirSlot(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	ids := make([]string, 0, maxLanes+1)
	for i := 0; i <= maxLanes; i++ {
		ids = append(ids, "u"+strconv.Itoa(i))
	}
	// An hour-long sweep period: expiry here must come from the cap check itself.
	tp := newTape(Window, ids, nil, clock.now, time.Hour)
	defer tp.Close()

	for _, id := range ids[:maxLanes] { // fill every lane slot
		tp.AppendInbound(id, []byte{1}, clock.now())
	}
	clock.advance(Window + time.Second) // ...and let them all fall silent

	newcomer := ids[maxLanes]
	at := clock.now()
	tp.AppendInbound(newcomer, []byte{9}, at)

	s := tp.Snapshot(at.Add(-time.Second), at.Add(time.Second))
	if len(s.Lanes) != 1 || s.Lanes[0].LaneID != newcomer {
		t.Fatalf("lanes = %+v, want only the newcomer %q (expired lanes must free their slot)", s.Lanes, newcomer)
	}
}

func TestSnapshot_HasAudioAndSpeakerIDs(t *testing.T) {
	empty := Snapshot{}
	if empty.HasAudio() {
		t.Fatal("empty snapshot HasAudio = true, want false")
	}
	if ids := empty.SpeakerIDs(); len(ids) != 0 {
		t.Fatalf("empty SpeakerIDs = %v, want empty", ids)
	}

	agentOnly := Snapshot{
		Lanes: []LaneSnapshot{
			{LaneID: AgentLaneID, Frames: []Frame{{Opus: []byte{1}, At: base}}},
			{LaneID: "200", Frames: nil},
		},
	}
	if !agentOnly.HasAudio() {
		t.Fatal("agent-only snapshot HasAudio = false, want true")
	}
	if ids := agentOnly.SpeakerIDs(); len(ids) != 0 {
		t.Fatalf("agent-only SpeakerIDs = %v, want empty", ids)
	}

	mixed := Snapshot{
		Lanes: []LaneSnapshot{
			{LaneID: "300", Frames: []Frame{{Opus: []byte{1}, At: base}}},
			{LaneID: AgentLaneID, Frames: []Frame{{Opus: []byte{2}, At: base}}},
			{LaneID: "100", Frames: []Frame{{Opus: []byte{3}, At: base}}},
		},
	}
	if !mixed.HasAudio() {
		t.Fatal("mixed snapshot HasAudio = false, want true")
	}
	ids := mixed.SpeakerIDs()
	if len(ids) != 2 || ids[0] != "100" || ids[1] != "300" {
		t.Fatalf("mixed SpeakerIDs = %v, want [100 300]", ids)
	}
}

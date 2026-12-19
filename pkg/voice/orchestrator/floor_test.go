package orchestrator_test

import (
	"context"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// TestFloor_ZeroValueUsable proves a bare Floor{} (no constructor) does not panic
// on its nil clock in Take — the clock defaults to time.Now. Guards the sharp
// edge code-quality flagged: the constructors set now, but the type must be
// usable zero-valued too.
func TestFloor_ZeroValueUsable(t *testing.T) {
	var f orchestrator.Floor // zero value, now == nil
	ctx, release, coalesced := f.Take(context.Background(), "")
	defer release()
	if coalesced {
		t.Fatal("a zero-value floor has no coalesce window; Take must not coalesce")
	}
	if ctx.Err() != nil {
		t.Fatalf("turn ctx must be live: %v", ctx.Err())
	}
	if !f.Active() {
		t.Fatal("floor must be active after Take on a zero-value floor")
	}
}

func TestFloor_TakeActiveReleaseInactive(t *testing.T) {
	f := orchestrator.NewFloor()
	if f.Active() {
		t.Fatal("a fresh floor must be inactive")
	}
	ctx, release, _ := f.Take(context.Background(), "")
	if !f.Active() {
		t.Fatal("floor must be active after Take")
	}
	if ctx.Err() != nil {
		t.Fatalf("turn ctx must be live while held: %v", ctx.Err())
	}
	release()
	if f.Active() {
		t.Fatal("floor must be inactive after release")
	}
	if ctx.Err() == nil {
		t.Fatal("release must cancel the turn ctx")
	}
}

func TestFloor_YieldCancelsHeldTurnAndReportsTrue(t *testing.T) {
	f := orchestrator.NewFloor()
	// The turn carries its TurnID in the parent ctx (as the production reply
	// reactor does) so Yield can attribute the barge to the cut turn.
	parent := voiceevent.WithTurnID(context.Background(), "T7")
	ctx, release, _ := f.Take(parent, "")
	defer release()

	turnID, yielded := f.Yield()
	if !yielded {
		t.Fatal("Yield must report true when a turn was held")
	}
	if turnID != "T7" {
		t.Fatalf("Yield returned turnID %q, want the held turn's T7 (barge attribution)", turnID)
	}
	if ctx.Err() == nil {
		t.Fatal("Yield must cancel the held turn ctx")
	}
	if f.Active() {
		t.Fatal("floor must be free after Yield")
	}
}

func TestFloor_YieldOnFreeFloorReportsFalse(t *testing.T) {
	f := orchestrator.NewFloor()
	if turnID, yielded := f.Yield(); yielded || turnID != "" {
		t.Fatalf("Yield on a free floor must report (\"\", false), got (%q, %v)", turnID, yielded)
	}
}

func TestFloor_TakeSupersedesPreviousTurn(t *testing.T) {
	f := orchestrator.NewFloor()
	ctx1, release1, _ := f.Take(context.Background(), "")
	defer release1()

	ctx2, release2, coalesced := f.Take(context.Background(), "")
	defer release2()

	if coalesced {
		t.Fatal("a plain (no-coalesce) Take must never report coalesced")
	}
	if ctx1.Err() == nil {
		t.Fatal("a new Take must cancel the previous turn's ctx")
	}
	if ctx2.Err() != nil {
		t.Fatalf("the new turn's ctx must be live: %v", ctx2.Err())
	}
	if !f.Active() {
		t.Fatal("floor must remain held by the new turn")
	}
}

// collectTurnEnded subscribes a collector for TurnEnded events on bus (#443).
func collectTurnEnded(bus *voiceevent.Bus) func() []voiceevent.TurnEnded {
	var got []voiceevent.TurnEnded
	voiceevent.On(bus, func(e voiceevent.TurnEnded) { got = append(got, e) })
	return func() []voiceevent.TurnEnded { return append([]voiceevent.TurnEnded(nil), got...) }
}

// TestFloor_SupersedePublishesCutTurnTerminal pins #443: a Take that supersedes
// a live holder publishes EXACTLY ONE TurnEnded{superseded} for the CUT turn —
// the terminal event downstream consumers previously had to TTL-reap around.
func TestFloor_SupersedePublishesCutTurnTerminal(t *testing.T) {
	bus := voiceevent.NewBus()
	events := collectTurnEnded(bus)
	f := orchestrator.NewFloor()
	f.BindSupersedeTerminal(bus)

	_, release1, _ := f.Take(voiceevent.WithTurnID(context.Background(), "turn-a"), "bart")
	defer release1()
	_, release2, _ := f.Take(voiceevent.WithTurnID(context.Background(), "turn-b"), "greta")
	defer release2()

	evs := events()
	if len(evs) != 1 {
		t.Fatalf("supersede published %d TurnEnded, want exactly 1: %+v", len(evs), evs)
	}
	if evs[0].TurnID != "turn-a" || evs[0].Reason != voiceevent.TurnEndSuperseded {
		t.Fatalf("supersede terminal = %+v, want {turn-a superseded}", evs[0])
	}
}

// TestFloor_SupersedeTerminalQuietPaths pins the exactly-once discipline (#443):
// no supersede terminal fires for a Take on a free floor, a Take after the
// holder released (natural completion), a Take after a Yield (the barge path
// already published its own terminal), or a coalesced same-target re-take (the
// caller publishes supersede_coalesced for the NEW segment; the HOLDER keeps
// speaking and must get no terminal).
func TestFloor_SupersedeTerminalQuietPaths(t *testing.T) {
	t.Run("free floor", func(t *testing.T) {
		bus := voiceevent.NewBus()
		events := collectTurnEnded(bus)
		f := orchestrator.NewFloor()
		f.BindSupersedeTerminal(bus)
		_, release, _ := f.Take(voiceevent.WithTurnID(context.Background(), "turn-a"), "bart")
		defer release()
		if evs := events(); len(evs) != 0 {
			t.Fatalf("a Take on a free floor must publish nothing, got %+v", evs)
		}
	})
	t.Run("after release", func(t *testing.T) {
		bus := voiceevent.NewBus()
		events := collectTurnEnded(bus)
		f := orchestrator.NewFloor()
		f.BindSupersedeTerminal(bus)
		_, release1, _ := f.Take(voiceevent.WithTurnID(context.Background(), "turn-a"), "bart")
		release1() // natural completion: the floor is free again
		_, release2, _ := f.Take(voiceevent.WithTurnID(context.Background(), "turn-b"), "greta")
		defer release2()
		if evs := events(); len(evs) != 0 {
			t.Fatalf("a completed turn must not get a superseded terminal, got %+v", evs)
		}
	})
	t.Run("after yield", func(t *testing.T) {
		bus := voiceevent.NewBus()
		events := collectTurnEnded(bus)
		f := orchestrator.NewFloor()
		f.BindSupersedeTerminal(bus)
		_, release1, _ := f.Take(voiceevent.WithTurnID(context.Background(), "turn-a"), "bart")
		defer release1()
		f.Yield() // the barge path publishes its own TurnEnded{barge}
		_, release2, _ := f.Take(voiceevent.WithTurnID(context.Background(), "turn-b"), "greta")
		defer release2()
		if evs := events(); len(evs) != 0 {
			t.Fatalf("a yielded (barged) turn must not ALSO get a superseded terminal, got %+v", evs)
		}
	})
	t.Run("coalesced re-take", func(t *testing.T) {
		now := time.Unix(0, 0)
		bus := voiceevent.NewBus()
		events := collectTurnEnded(bus)
		f := orchestrator.NewFloorWithCoalesce(300 * time.Millisecond)
		f.SetClock(func() time.Time { return now })
		f.BindSupersedeTerminal(bus)
		ctx1, release1, _ := f.Take(voiceevent.WithTurnID(context.Background(), "seg1"), "bart")
		defer release1()
		now = now.Add(100 * time.Millisecond)
		_, release2, coalesced := f.Take(voiceevent.WithTurnID(context.Background(), "seg2"), "bart")
		defer release2()
		if !coalesced {
			t.Fatal("same-target re-take inside the window must coalesce")
		}
		if ctx1.Err() != nil {
			t.Fatal("the holder must keep the floor across a coalesced re-take")
		}
		if evs := events(); len(evs) != 0 {
			t.Fatalf("a coalesced re-take supersedes nobody; floor must publish nothing, got %+v", evs)
		}
	})
}

// TestFloor_CoalesceWindowKeepsInFlightTurn pins root cause #2's fix: a re-Take
// landing inside the coalesce window (one utterance VAD-split into two segments)
// must NOT cancel the in-flight turn. The late segment's context comes back
// already cancelled (its reply is suppressed) and the original turn keeps the
// floor.
func TestFloor_CoalesceWindowKeepsInFlightTurn(t *testing.T) {
	now := time.Unix(0, 0)
	f := orchestrator.NewFloorWithCoalesce(500 * time.Millisecond)
	f.SetClock(func() time.Time { return now })

	ctx1, release1, c1 := f.Take(context.Background(), "bart")
	defer release1()
	if c1 {
		t.Fatal("the first Take must not coalesce (nothing is holding the floor)")
	}

	// Second segment arrives 100ms later — inside the 500ms window.
	now = now.Add(100 * time.Millisecond)
	ctx2, release2, c2 := f.Take(context.Background(), "bart")
	defer release2()

	if !c2 {
		t.Fatal("a re-take inside the coalesce window must report coalesced=true so the caller can announce TurnYielded")
	}
	if ctx1.Err() != nil {
		t.Fatal("a re-take inside the coalesce window must NOT cancel the in-flight turn")
	}
	if ctx2.Err() == nil {
		t.Fatal("the coalesced (late-segment) turn's ctx must come back cancelled so its reply is suppressed")
	}
	if !f.Active() {
		t.Fatal("the original turn must still hold the floor after a coalesced re-take")
	}
	// The coalesced turn's release is a no-op on the floor: it must not free the
	// holder.
	release2()
	if !f.Active() {
		t.Fatal("a coalesced turn's release must not clear the in-flight turn's floor")
	}
	if ctx1.Err() != nil {
		t.Fatal("a coalesced turn's release must not cancel the in-flight turn")
	}
}

// TestFloor_CoalesceWindowCrossTargetSupersedes pins #146: the coalesce window
// folds takes into the in-flight turn only when they address the SAME target
// agent. A take routed to a DIFFERENT agent inside the window is not "the same
// utterance continuing" — the matcher routed it elsewhere ("Bart, hold the
// door. Greta, run!") — so it must supersede the holder as a normal take, not
// be silently coalesced away.
func TestFloor_CoalesceWindowCrossTargetSupersedes(t *testing.T) {
	now := time.Unix(0, 0)
	f := orchestrator.NewFloorWithCoalesce(600 * time.Millisecond)
	f.SetClock(func() time.Time { return now })

	ctx1, release1, _ := f.Take(context.Background(), "bart")
	defer release1()

	// Greta's take lands 100ms later — inside the window, but for another agent.
	now = now.Add(100 * time.Millisecond)
	ctx2, release2, coalesced := f.Take(context.Background(), "greta")
	defer release2()

	if coalesced {
		t.Fatal("a cross-target take inside the coalesce window must supersede, not coalesce")
	}
	if ctx1.Err() == nil {
		t.Fatal("a cross-target take must cancel the prior holder's ctx (supersede)")
	}
	if ctx2.Err() != nil {
		t.Fatalf("the cross-target turn's ctx must be live so its reply is spoken: %v", ctx2.Err())
	}
	if !f.Active() {
		t.Fatal("the cross-target turn must hold the floor")
	}
}

// TestFloor_CoalesceWindowExpiresToSupersession proves the window is bounded: a
// re-Take after the window elapses is a genuine new utterance and supersedes the
// prior turn as normal.
func TestFloor_CoalesceWindowExpiresToSupersession(t *testing.T) {
	now := time.Unix(0, 0)
	f := orchestrator.NewFloorWithCoalesce(500 * time.Millisecond)
	f.SetClock(func() time.Time { return now })

	ctx1, release1, _ := f.Take(context.Background(), "bart")
	defer release1()

	// Real conversational gap: past the window.
	now = now.Add(800 * time.Millisecond)
	ctx2, release2, coalesced := f.Take(context.Background(), "bart")
	defer release2()

	if coalesced {
		t.Fatal("a re-take past the coalesce window is a genuine new turn, not coalesced")
	}
	if ctx1.Err() == nil {
		t.Fatal("a re-take past the coalesce window must supersede the prior turn")
	}
	if ctx2.Err() != nil {
		t.Fatalf("the new turn's ctx must be live: %v", ctx2.Err())
	}
	if !f.Active() {
		t.Fatal("the new turn must hold the floor")
	}
}

// TestFloor_CoalesceChainKeepsCoalescing proves a run of closely-spaced splits
// all coalesce: each segment is within the window of the previous one (the anchor
// is refreshed), not just the first, so a 3-segment over-split still maps to one
// turn.
func TestFloor_CoalesceChainKeepsCoalescing(t *testing.T) {
	now := time.Unix(0, 0)
	f := orchestrator.NewFloorWithCoalesce(300 * time.Millisecond)
	f.SetClock(func() time.Time { return now })

	ctx1, release1, _ := f.Take(context.Background(), "bart")
	defer release1()

	// Segment 2 at +200ms (inside window of seg1), segment 3 at +400ms (outside
	// window of seg1 but inside window of seg2 — anchor refreshed).
	now = now.Add(200 * time.Millisecond)
	_, r2, c2 := f.Take(context.Background(), "bart")
	defer r2()
	now = now.Add(200 * time.Millisecond)
	_, r3, c3 := f.Take(context.Background(), "bart")
	defer r3()

	if !c2 || !c3 {
		t.Fatalf("every segment in the rolling window must coalesce: seg2=%v seg3=%v", c2, c3)
	}
	if ctx1.Err() != nil {
		t.Fatal("a chain of splits inside the rolling window must all coalesce; the first turn must survive")
	}
	if !f.Active() {
		t.Fatal("the original turn must still hold the floor after a coalesced chain")
	}
}

// TestFloor_ZeroCoalesceIsPlainSupersession guards the default: NewFloor (and a
// zero coalesce window) keeps the always-supersede behaviour the barge path and
// the tracer-bullet tests depend on, even on a back-to-back re-take.
func TestFloor_ZeroCoalesceIsPlainSupersession(t *testing.T) {
	f := orchestrator.NewFloorWithCoalesce(0)
	ctx1, release1, _ := f.Take(context.Background(), "")
	defer release1()
	ctx2, release2, coalesced := f.Take(context.Background(), "")
	defer release2()

	if coalesced {
		t.Fatal("a zero coalesce window must never coalesce")
	}
	if ctx1.Err() == nil {
		t.Fatal("a zero coalesce window must supersede the prior turn (no debounce)")
	}
	if ctx2.Err() != nil {
		t.Fatalf("the new turn's ctx must be live: %v", ctx2.Err())
	}
}

func TestFloor_StaleReleaseDoesNotClearNewerTurn(t *testing.T) {
	f := orchestrator.NewFloor()
	_, release1, _ := f.Take(context.Background(), "")
	_, release2, _ := f.Take(context.Background(), "")
	defer release2()

	// Releasing the first (already-superseded) turn must not wipe the second
	// turn's hold on the floor.
	release1()
	if !f.Active() {
		t.Fatal("a stale release must not clear the newer turn's floor")
	}
}

// TestFloor_YieldAgentCutsMatchingHolder pins the per-Agent mute cut (#211): a
// YieldAgent whose agentID matches the current holder's target cancels that turn
// and reports its TurnID — the same hard cut Yield does, but keyed to one Agent.
func TestFloor_YieldAgentCutsMatchingHolder(t *testing.T) {
	f := orchestrator.NewFloor()
	parent := voiceevent.WithTurnID(context.Background(), "Tm")
	ctx, release, _ := f.Take(parent, "bart")
	defer release()

	turnID, yielded := f.YieldAgent("bart")
	if !yielded {
		t.Fatal("YieldAgent must report true when the matching Agent holds the floor")
	}
	if turnID != "Tm" {
		t.Fatalf("YieldAgent returned turnID %q, want the held turn's Tm", turnID)
	}
	if ctx.Err() == nil {
		t.Fatal("YieldAgent must cancel the matching holder's turn ctx")
	}
	if f.Active() {
		t.Fatal("floor must be free after a matching YieldAgent")
	}
}

// TestFloor_YieldAgentIgnoresNonHolder proves a mute of an Agent that is NOT the
// current holder is a no-op: the speaking Agent keeps the floor (a muted
// addressee must never disturb whoever holds the floor, AC3).
func TestFloor_YieldAgentIgnoresNonHolder(t *testing.T) {
	f := orchestrator.NewFloor()
	parent := voiceevent.WithTurnID(context.Background(), "Tb")
	ctx, release, _ := f.Take(parent, "bart")
	defer release()

	turnID, yielded := f.YieldAgent("greta")
	if yielded || turnID != "" {
		t.Fatalf("YieldAgent for a non-holder must report (\"\", false), got (%q, %v)", turnID, yielded)
	}
	if ctx.Err() != nil {
		t.Fatal("YieldAgent for a non-holder must NOT cancel the current holder's turn")
	}
	if !f.Active() {
		t.Fatal("the current holder must keep the floor after a non-matching YieldAgent")
	}
}

// TestFloor_YieldAgentCutsHeldButSilentTurn pins AC2: muting the holder kills its
// turn even in the pre-audio (held-but-silent LLM "thinking") phase — YieldAgent
// deliberately ignores f.speaking, unlike the barge gate, so a just-muted Agent
// never starts speaking after the fact.
func TestFloor_YieldAgentCutsHeldButSilentTurn(t *testing.T) {
	f := orchestrator.NewFloor()
	parent := voiceevent.WithTurnID(context.Background(), "Ts")
	ctx, release, _ := f.Take(parent, "bart") // never marked speaking (no FirstOpus)
	defer release()

	turnID, yielded := f.YieldAgent("bart")
	if !yielded || turnID != "Ts" {
		t.Fatalf("YieldAgent must cut a held-but-silent turn: got (%q, %v)", turnID, yielded)
	}
	if ctx.Err() == nil {
		t.Fatal("YieldAgent must cancel a held-but-silent (pre-audio) holder — a mute kills the thinking turn too")
	}
}

// TestFloor_YieldAgentOnFreeFloorReportsFalse proves a mute with nothing speaking
// is a clean no-op.
func TestFloor_YieldAgentOnFreeFloorReportsFalse(t *testing.T) {
	f := orchestrator.NewFloor()
	if turnID, yielded := f.YieldAgent("bart"); yielded || turnID != "" {
		t.Fatalf("YieldAgent on a free floor must report (\"\", false), got (%q, %v)", turnID, yielded)
	}
}

// TestFloor_SpeakingTurn pins the arm-time Gate-1 read of the barge window
// (#432): a free floor and a held-but-silent (pre-audio) holder both report
// not-speaking, and only once the holder is marked speaking does its TurnID
// come back — the id [Floor.YieldTurn] later re-validates at window expiry.
func TestFloor_SpeakingTurn(t *testing.T) {
	f := orchestrator.NewFloor()
	if id, speaking := f.SpeakingTurn(); speaking || id != "" {
		t.Fatalf("free floor: SpeakingTurn = (%q, %v), want (\"\", false)", id, speaking)
	}

	parent := voiceevent.WithTurnID(context.Background(), "T1")
	_, release, _ := f.Take(parent, "bart")
	defer release()
	if id, speaking := f.SpeakingTurn(); speaking || id != "" {
		t.Fatalf("held-but-silent holder: SpeakingTurn = (%q, %v), want (\"\", false)", id, speaking)
	}

	f.MarkSpeaking("T1")
	if id, speaking := f.SpeakingTurn(); !speaking || id != "T1" {
		t.Fatalf("speaking holder: SpeakingTurn = (%q, %v), want (\"T1\", true)", id, speaking)
	}
}

// TestFloor_YieldTurnCutsMatchingSpeakingHolder is the happy barge path: the
// turn captured at arm time still holds the floor and is still speaking, so
// YieldTurn cancels it and frees the floor.
func TestFloor_YieldTurnCutsMatchingSpeakingHolder(t *testing.T) {
	f := orchestrator.NewFloor()
	parent := voiceevent.WithTurnID(context.Background(), "T1")
	ctx, release, _ := f.Take(parent, "bart")
	defer release()
	f.MarkSpeaking("T1")

	if _, ok := f.YieldTurn("T1"); !ok {
		t.Fatal("YieldTurn(T1) must cut the speaking holder T1")
	}
	if ctx.Err() == nil {
		t.Fatal("YieldTurn must cancel the turn ctx")
	}
	if f.Active() {
		t.Fatal("YieldTurn must free the floor")
	}
	if _, ok := f.YieldTurn("T1"); ok {
		t.Fatal("a second YieldTurn(T1) must report false: the floor is free")
	}
}

// TestFloor_YieldTurnSparesDifferentHolder is the #432 Gate-1 re-check: the
// armed-on turn ended and a NEW turn holds the floor — YieldTurn for the old
// id must be a no-op, even when the new holder is itself speaking.
func TestFloor_YieldTurnSparesDifferentHolder(t *testing.T) {
	f := orchestrator.NewFloor()
	parent1 := voiceevent.WithTurnID(context.Background(), "T1")
	_, release1, _ := f.Take(parent1, "bart")
	f.MarkSpeaking("T1")
	release1() // T1 ends naturally

	parent2 := voiceevent.WithTurnID(context.Background(), "T2")
	ctx2, release2, _ := f.Take(parent2, "bart")
	defer release2()
	f.MarkSpeaking("T2") // even audible: still not the armed-on turn

	if _, ok := f.YieldTurn("T1"); ok {
		t.Fatal("YieldTurn(T1) must be a no-op once T2 holds the floor")
	}
	if ctx2.Err() != nil {
		t.Fatal("YieldTurn(T1) must not cancel T2's ctx")
	}
	if !f.Active() {
		t.Fatal("T2 must still hold the floor")
	}
}

// TestFloor_YieldTurnSparesSilentHolder: YieldTurn requires the holder to be
// audibly speaking — a held-but-silent (pre-audio) turn is never barge-cut,
// even under its own TurnID (the `no_audio` protection, ADR-0027).
func TestFloor_YieldTurnSparesSilentHolder(t *testing.T) {
	f := orchestrator.NewFloor()
	parent := voiceevent.WithTurnID(context.Background(), "T1")
	ctx, release, _ := f.Take(parent, "bart")
	defer release()

	if _, ok := f.YieldTurn("T1"); ok {
		t.Fatal("YieldTurn must not cut a held-but-silent (pre-audio) holder")
	}
	if ctx.Err() != nil {
		t.Fatal("the silent holder's ctx must stay alive")
	}
}

// TestFloor_AudibleTurn pins the "audible now" read of the floor: a free floor
// and a holder that has made no sound are not audible; the holder is audible
// from a sentence's first frame until that sentence's playback has ended, and
// again from the next sentence's first frame.
func TestFloor_AudibleTurn(t *testing.T) {
	f := orchestrator.NewFloor()
	if id, audible := f.AudibleTurn(); audible || id != "" {
		t.Fatalf("free floor: AudibleTurn = (%q, %v), want (\"\", false)", id, audible)
	}

	_, release, _ := f.Take(voiceevent.WithTurnID(context.Background(), "T1"), "butler")
	defer release()
	if id, audible := f.AudibleTurn(); audible || id != "" {
		t.Fatalf("holder before its first frame: AudibleTurn = (%q, %v), want (\"\", false)", id, audible)
	}

	if !f.MarkAudible("T1") {
		t.Fatal("MarkAudible(T1) = false for the holder T1")
	}
	if id, audible := f.AudibleTurn(); !audible || id != "T1" {
		t.Fatalf("holder with a sentence on the wire: AudibleTurn = (%q, %v), want (\"T1\", true)", id, audible)
	}

	f.ClearAudible("T1")
	if id, audible := f.AudibleTurn(); audible || id != "" {
		t.Fatalf("holder between two sentences: AudibleTurn = (%q, %v), want (\"\", false)", id, audible)
	}

	f.MarkAudible("T1")
	if _, audible := f.AudibleTurn(); !audible {
		t.Fatal("the next sentence's first frame must make the holder audible again")
	}
}

// TestFloor_AudibleIsNotTheSpeakingLatch: the end of a sentence clears
// "audible now" and leaves the speaking latch alone, so [Floor.YieldTurn] — the
// barge of a Voice Session — still cuts a holder that is between two sentences.
func TestFloor_AudibleIsNotTheSpeakingLatch(t *testing.T) {
	f := orchestrator.NewFloor()
	ctx, release, _ := f.Take(voiceevent.WithTurnID(context.Background(), "T1"), "bart")
	defer release()
	f.MarkSpeaking("T1")
	f.MarkAudible("T1")
	f.ClearAudible("T1")

	if id, speaking := f.SpeakingTurn(); !speaking || id != "T1" {
		t.Fatalf("SpeakingTurn after the sentence ended = (%q, %v), want the latch to hold (\"T1\", true)", id, speaking)
	}
	if !f.Speaking() {
		t.Fatal("Speaking() must stay true after the sentence ended")
	}
	if _, ok := f.YieldTurn("T1"); !ok {
		t.Fatal("YieldTurn must still cut a holder that is between two sentences")
	}
	if ctx.Err() == nil {
		t.Fatal("YieldTurn must cancel the turn ctx")
	}
}

// TestFloor_YieldAudibleTurn: the cut of a Planning Call's barge needs a
// sentence of the named turn on the wire at that moment. Between two sentences
// it is a no-op that leaves the turn alive; while one plays it cuts.
func TestFloor_YieldAudibleTurn(t *testing.T) {
	f := orchestrator.NewFloor()
	ctx, release, _ := f.Take(voiceevent.WithTurnID(context.Background(), "T1"), "butler")
	defer release()

	if _, ok := f.YieldAudibleTurn("T1"); ok {
		t.Fatal("YieldAudibleTurn must not cut a holder that has made no sound")
	}
	f.MarkSpeaking("T1")
	f.MarkAudible("T1")
	f.ClearAudible("T1")
	if _, ok := f.YieldAudibleTurn("T1"); ok {
		t.Fatal("YieldAudibleTurn must not cut a holder that is silent between two sentences")
	}
	if ctx.Err() != nil || !f.Active() {
		t.Fatal("the silent holder must keep the floor and its ctx")
	}

	f.MarkAudible("T1")
	if _, ok := f.YieldAudibleTurn("other"); ok {
		t.Fatal("YieldAudibleTurn for another turn must not cut the holder")
	}
	agent, ok := f.YieldAudibleTurn("T1")
	if !ok || agent != "butler" {
		t.Fatalf("YieldAudibleTurn(T1) = (%q, %v), want the audible holder cut and named (\"butler\", true)", agent, ok)
	}
	if ctx.Err() == nil || f.Active() {
		t.Fatal("YieldAudibleTurn must cancel the turn ctx and free the floor")
	}
	if _, audible := f.AudibleTurn(); audible {
		t.Fatal("a yielded floor is not audible")
	}
}

// TestFloor_AudibleMarksOfAnotherTurnIgnored: a late first frame or playback
// end of a turn that no longer holds the floor must not touch the holder.
func TestFloor_AudibleMarksOfAnotherTurnIgnored(t *testing.T) {
	f := orchestrator.NewFloor()
	_, release, _ := f.Take(voiceevent.WithTurnID(context.Background(), "T2"), "butler")
	defer release()

	if f.MarkAudible("T1") {
		t.Fatal("MarkAudible(T1) = true while T2 holds the floor")
	}
	if _, audible := f.AudibleTurn(); audible {
		t.Fatal("a first frame of a superseded turn made the new holder audible")
	}

	f.MarkAudible("T2")
	f.ClearAudible("T1")
	if id, audible := f.AudibleTurn(); !audible || id != "T2" {
		t.Fatalf("a playback end of a superseded turn cleared the holder: AudibleTurn = (%q, %v)", id, audible)
	}
}

// TestFloor_NewHolderStartsNotAudible: a take resets "audible now" with the
// rest of the holder's state.
func TestFloor_NewHolderStartsNotAudible(t *testing.T) {
	f := orchestrator.NewFloor()
	_, release1, _ := f.Take(voiceevent.WithTurnID(context.Background(), "T1"), "butler")
	defer release1()
	f.MarkAudible("T1")

	_, release2, _ := f.Take(voiceevent.WithTurnID(context.Background(), "T2"), "butler")
	defer release2()
	if _, audible := f.AudibleTurn(); audible {
		t.Fatal("a fresh holder must not inherit the superseded turn's audible mark")
	}
}

package orchestrator

import (
	"context"
	"sync"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// BargeIn is the [Reactor] that yields the conversational floor when a human
// reclaims it while an Agent is speaking (ADR-0027). It subscribes to the VAD
// stage's speech transitions and, on a confirmed barge, calls [Floor.YieldTurn]
// — cancelling the Agent's turn — and publishes [voiceevent.BargeDetected].
//
// Trigger has two gates. First, the Agent must be AUDIBLY speaking: a barge can
// only fire once the held turn has produced its first audible frame
// ([voiceevent.FirstOpus] → [Floor.MarkSpeaking] → [Floor.SpeakingTurn]), never
// during its held-but-silent pre-audio LLM phase. Cancelling a silent turn was
// the no-NPC-response self-cancel — the addressing user's own continued/over-split
// speech, under the single shared VAD session, looked like a barge against a turn
// that had made no sound (ADR-0027). Gate 1 is re-checked when the confirm window
// EXPIRES, not only when it arms (#432): the window captures the speaking turn's
// id at arm time and only that same, still-speaking turn is cancellable at fire
// time — if the turn ended naturally inside the window and a new pre-audio turn
// took the floor, the expiry is a no-op instead of killing a turn the human never
// heard. Second, given a speaking Agent, floor-yielding waits for the speech to
// persist for confirmWindow continuous milliseconds, separating a genuine
// interruption from a sub-threshold backchannel ("mhm", a cough), which is left
// to run the normal transcription path and never cancels the Agent. A
// confirmWindow of 0 yields instantly once speech onsets over a speaking Agent —
// the simplest form, used to validate the async-turn plumbing before the window
// is tuned in.
//
// Soft-overlap is decided on VOICED duration, not on the segment boundary
// (#431): the production VAD leaves its speaking state only after a min-silence
// hangover LONGER than the confirm window, so the segment-final
// [voiceevent.VADSpeechEnd] can never beat the timer — disarming only on it
// would make every backchannel a barge. The reactor therefore disarms on the
// provisional [voiceevent.VADVoicingStopped] (the first sub-threshold frame,
// published as soon as the speaker actually falls silent) and re-arms on
// [voiceevent.VADVoicingResumed] (voicing picking back up inside the still-open
// utterance, which fires no fresh speech_start). VADSpeechEnd still disarms as a
// belt-and-braces fallback for VAD sources that emit no provisional transitions.
//
// Gate 1 as described is a latch: once a turn has been audible it stays
// barge-able until it ends, also while it is silent between two sentences or
// waiting on a Tool. [AudibleOnly] narrows it to "a sentence is on the wire
// right now", which is what a Planning Call runs with (ADR-0074).
//
// Per ADR-0027 an Agent's own TTS never triggers a barge: only inbound
// participant audio is VAD'd, so every speech_start here is a human's.
//
// Per-speaker confirm windows (ADR-0050): the VAD speech transitions carry a
// SpeakerID (the Speaker Lane the transition came off), so a confirm window is
// armed and disarmed PER speaker — a speech_end from speaker B no longer disarms
// the window speaker A's interruption armed (the pre-lane caveat this fixes).
// Single-lane wiring runs one "" key, so the behaviour is identical to before
// lanes existed. The fired [voiceevent.BargeDetected] names the barging speaker.
type BargeIn struct {
	floor   *Floor
	confirm time.Duration
	// audibleOnly is the gate of a Planning Call ([AudibleOnly]).
	audibleOnly bool

	mu sync.Mutex
	// ctx is the bound conversation context, captured in Bind so confirm-window
	// timer goroutines inherit the session's safego.Scope (#828).
	ctx context.Context
	// pending maps SpeakerID → the channel closed to cancel that speaker's armed
	// confirm timer. A key is present only while that speaker's window is armed.
	pending map[string]chan struct{}
	// voicing maps SpeakerID → when that speaker's current run of unbroken
	// voicing began. Kept only with audibleOnly, which must know at a sentence's
	// first frame who has been talking and for how long.
	voicing map[string]time.Time
	// now is the clock the voicing onsets are stamped and aged with: time.Now
	// outside tests.
	now func() time.Time
}

// bargeOnsetMaxAge is how old a voicing onset may be to count at a sentence's
// first frame ([BargeIn.onAudible], [AudibleOnly] only). An older one is taken
// for an onset whose stop event was lost, not for a speaker.
//
// A remembered onset is removed only by its speaker's stop event, and that
// event can go missing for good: a client that drops mid-word sends no trailing
// silence, so the lane's VAD stays in its speaking state, and a lane reaped in
// that state publishes no stop at all. Without a bound such an onset would cut
// every later sentence of the call on its first frame.
//
// The VAD offers no "still voicing" signal to check instead: it publishes
// transitions only. Inside an utterance the onset is refreshed by
// [voiceevent.VADVoicingResumed], which takes one frame under the silence
// threshold and one back over it, so an onset's age is the length of the
// current run of frames without a single sub-threshold one. Real speech breaks
// such a run at every pause between phrases. The bound was chosen from a
// one-off measurement of 2026-12-19 on the two natural monologues among the
// corpus clips under tests/voice-clips (ttrpg-intro-en and ttrpg-intro-de:
// 71 s of a real speaker over room noise and music, production VAD settings):
// 18 runs, a median of 1.7 s, a longest of 6.3 s, so the bound is more than
// twice the longest run seen. The measurement is not in the repo and no test
// checks these figures: they are not an invariant, and a change of the VAD
// model or its thresholds calls for measuring again.
//
// Both errors are bounded. A speaker who does voice for longer than this
// without a break is not cut on the first frame; their next resume arms a
// normal confirm window. An onset whose stop was lost still cuts a sentence
// that starts while it is no older than this. The bound must stay well above
// the confirm window: an onset is checked against it first.
const bargeOnsetMaxAge = 15 * time.Second

// BargeInOption configures a [BargeIn] at construction.
type BargeInOption func(*BargeIn)

// AudibleOnly makes Gate 1 mean "audible NOW" instead of "has been audible"
// (ADR-0074). Without it a turn is barge-able from its first frame until it
// ends, the silent stretches in between included: an NPC waiting on a Tool is
// cut like one that is talking, which at the table is what an interruption
// means. A Planning Call's Butler says "One moment." and then thinks in silence
// for seconds; a cough in that silence would cancel the pending answer, and
// since a cough opens no new turn, nothing would be said at all. With this
// option:
//
//   - a window arms only while a sentence of the turn is on the wire, and a
//     window that expires with nothing on the wire cuts nothing
//     ([Floor.YieldAudibleTurn]);
//   - when a sentence's first frame goes out, every speaker who is voicing at
//     that moment is measured from their own onset: one who has been voicing
//     for the whole confirm window cuts the turn on that frame, anyone else
//     gets a window for the remainder. So a follow-up begun in the silence is
//     not talked over for a further window, and a window armed over one
//     sentence survives the gap to the next. An onset older than
//     [bargeOnsetMaxAge] is forgotten there instead: its stop event was lost.
//
// What cancels a SILENT pending answer is then only the routed transcript of a
// follow-up ([Floor.Take] supersedes), which always opens a new turn.
func AudibleOnly() BargeInOption {
	return func(b *BargeIn) { b.audibleOnly = true }
}

// NewBargeIn builds a barge-in reactor that yields floor after confirmWindow of
// continuous speech (0 = yield instantly on onset). floor must be non-nil.
func NewBargeIn(floor *Floor, confirmWindow time.Duration, opts ...BargeInOption) *BargeIn {
	if floor == nil {
		panic("orchestrator.NewBargeIn: floor must not be nil")
	}
	b := &BargeIn{
		floor:   floor,
		confirm: confirmWindow,
		pending: make(map[string]chan struct{}),
		voicing: make(map[string]time.Time),
		now:     time.Now,
	}
	for _, o := range opts {
		o(b)
	}
	return b
}

// Bind subscribes the reactor to the VAD speech transitions on bus and returns a
// function that removes the subscriptions and disarms any pending timer. It
// implements [Reactor]; bus must be non-nil. The speech_start callback never
// blocks: the confirm window is timed on its own goroutine so the synchronous
// bus fan-out is not held up.
//
// It also subscribes to [voiceevent.FirstOpus] — the audible-on-wire signal — to
// drive [Floor.MarkSpeaking]: a turn counts as speaking (and so barge-able) only
// once its first Opus packet reaches Discord, not while it merely holds the floor
// during its pre-audio LLM phase. This is what stops the addressing user's own
// continued speech (single shared VAD session, no speaker identity) from
// self-cancelling the turn it just triggered, before the Agent has made a sound.
func (b *BargeIn) Bind(ctx context.Context, bus *voiceevent.Bus) (cancel func()) {
	if bus == nil {
		panic("orchestrator.BargeIn.Bind: bus must not be nil")
	}
	b.mu.Lock()
	b.ctx = ctx
	b.mu.Unlock()

	unsubSpeaking := voiceevent.On(bus, func(e voiceevent.FirstOpus) {
		// The holder is now audible on the wire: arm the barge for this turn.
		b.floor.MarkSpeaking(e.TurnID)
		if b.audibleOnly {
			b.onAudible(bus, e.TurnID)
		}
	})
	unsubEnded := func() {}
	if b.audibleOnly {
		unsubEnded = voiceevent.On(bus, func(e voiceevent.PlaybackEnded) {
			// The sentence is over: nothing of the turn is on the wire until its
			// next sentence's first frame. A window still armed is left to run —
			// its expiry re-checks the floor and cuts nothing in the silence.
			b.floor.ClearAudible(e.TurnID)
		})
	}
	unsubStart := voiceevent.On(bus, func(e voiceevent.VADSpeechStart) {
		b.onVoicing(bus, e.SpeakerID)
	})
	unsubResumed := voiceevent.On(bus, func(e voiceevent.VADVoicingResumed) {
		// Voicing picked back up inside a still-open utterance (#431): the VAD
		// fires no fresh speech_start (the hangover never elapsed), so this is the
		// only onset a pause-and-keep-talking interruption produces. Treated
		// exactly like a speech_start: the window (re-)arms from now, so only
		// confirmWindow of CONTINUOUS voicing fires the barge.
		b.onVoicing(bus, e.SpeakerID)
	})
	unsubStopped := voiceevent.On(bus, func(e voiceevent.VADVoicingStopped) {
		// This speaker actually fell silent before their window elapsed: a
		// soft-overlap backchannel, no cancel (#431). This — not the segment-final
		// speech_end below, which the production hangover delays past any sane
		// confirm window — is the disarm that makes Soft-overlap reachable.
		b.disarm(e.SpeakerID)
	})
	unsubEnd := voiceevent.On(bus, func(e voiceevent.VADSpeechEnd) {
		// Belt-and-braces: a VAD source that publishes no provisional voicing
		// transitions still disarms at its segment boundary.
		b.disarm(e.SpeakerID)
	})

	return func() {
		unsubSpeaking()
		unsubEnded()
		unsubStart()
		unsubResumed()
		unsubStopped()
		unsubEnd()
		b.disarmAll()
	}
}

// onVoicing is the shared onset path for a speech_start and an in-utterance
// voicing_resumed from speaker sp: only fight for the floor if an Agent is
// AUDIBLY speaking (ADR-0027) — otherwise this is the user's own utterance and
// the normal STT → AddressRouted → Floor.Take path (coalesce/supersede) handles
// it without cancelling a turn that has produced no audio. The speaking turn's
// id is captured HERE, so the eventual fire can only ever cancel this turn
// (#432), never whichever turn happens to hold the floor by then.
//
// With [AudibleOnly] the gate read is [Floor.AudibleTurn] — a sentence must be
// on the wire at the onset — and the onset is remembered either way, for the
// sentence that may start under this speaker ([BargeIn.onAudible]).
func (b *BargeIn) onVoicing(bus *voiceevent.Bus, sp string) {
	var turnID string
	var open bool
	if b.audibleOnly {
		// The onset is recorded BEFORE the floor is read, and onAudible marks the
		// floor before it reads the onsets: however the two interleave (they run
		// on the VAD's and the sender's goroutines), at least one of them sees
		// the other, so a speaker voicing over a playing sentence is always armed.
		b.mu.Lock()
		b.voicing[sp] = b.now()
		b.mu.Unlock()
		turnID, open = b.floor.AudibleTurn()
	} else {
		turnID, open = b.floor.SpeakingTurn()
	}
	if !open {
		return
	}
	if b.confirm <= 0 {
		b.fire(bus, sp, turnID)
		return
	}
	b.arm(bus, sp, turnID, b.confirm)
}

// onAudible runs with [AudibleOnly] when a sentence of turnID puts its first
// frame on the wire. It marks the floor audible and then settles every speaker
// who is voicing at that moment against their own onset: the one who has been
// voicing longest cuts the turn at once when that is the whole confirm window
// or more; everybody else gets a window for what is left of theirs. A speaker
// whose window was armed over the previous sentence is re-armed for the same
// expiry, now against this turn. An onset that no VAD event has refreshed for
// longer than [bargeOnsetMaxAge] is dropped without cutting or arming.
func (b *BargeIn) onAudible(bus *voiceevent.Bus, turnID string) {
	if !b.floor.MarkAudible(turnID) {
		return // a late frame of a turn that no longer holds the floor
	}
	var (
		due      bool
		dueSp    string
		dueSince time.Time
	)
	b.mu.Lock()
	now := b.now()
	for sp, since := range b.voicing {
		age := now.Sub(since)
		if age > bargeOnsetMaxAge {
			delete(b.voicing, sp)
			continue
		}
		if rest := b.confirm - age; rest > 0 {
			// Armed under b.mu, with the voicing read: a voicing_stopped cannot
			// slip between the two and leave a window armed for a silent speaker.
			b.armLocked(bus, sp, turnID, rest)
			continue
		}
		if done := b.pending[sp]; done != nil {
			close(done)
			delete(b.pending, sp)
		}
		if !due || since.Before(dueSince) || (since.Equal(dueSince) && sp < dueSp) {
			due, dueSp, dueSince = true, sp, since
		}
	}
	b.mu.Unlock()
	if due {
		b.fire(bus, dueSp, turnID)
	}
}

// arm starts (or restarts) speaker sp's confirm-window timer of d against the
// speaking turn turnID. When it elapses without an intervening voicing_stopped /
// speech_end from the SAME speaker, the barge fires — against turnID only.
func (b *BargeIn) arm(bus *voiceevent.Bus, sp, turnID string, d time.Duration) {
	b.mu.Lock()
	b.armLocked(bus, sp, turnID, d)
	b.mu.Unlock()
}

// armLocked is [BargeIn.arm] for a caller that holds b.mu.
func (b *BargeIn) armLocked(bus *voiceevent.Bus, sp, turnID string, d time.Duration) {
	done := make(chan struct{})
	if prev := b.pending[sp]; prev != nil {
		close(prev) // supersede this speaker's still-armed window
	}
	b.pending[sp] = done
	ctx := b.ctx

	go func() {
		defer safego.Recover(ctx, safego.ComponentOrchestrator)
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			b.mu.Lock()
			// Only fire if still this speaker's armed window (not disarmed/superseded).
			current := b.pending[sp] == done
			if current {
				delete(b.pending, sp)
			}
			b.mu.Unlock()
			if current {
				b.fire(bus, sp, turnID)
			}
		case <-done:
		}
	}()
}

// disarm cancels speaker sp's pending confirm timer, if any, and forgets their
// voicing onset: the speaker fell silent. Another speaker's armed window is left
// untouched (ADR-0050).
func (b *BargeIn) disarm(sp string) {
	b.mu.Lock()
	delete(b.voicing, sp)
	if done := b.pending[sp]; done != nil {
		close(done)
		delete(b.pending, sp)
	}
	b.mu.Unlock()
}

// disarmAll cancels every pending confirm timer (teardown).
func (b *BargeIn) disarmAll() {
	b.mu.Lock()
	for sp, done := range b.pending {
		close(done)
		delete(b.pending, sp)
	}
	clear(b.voicing)
	b.mu.Unlock()
}

// fire re-validates Gate 1 and yields the floor: [Floor.YieldTurn] cancels the
// turn ONLY if turnID — the turn that was audibly speaking when the window
// armed — still holds the floor and is still speaking (#432). A holder change
// inside the window (the turn ended naturally; a new, possibly still-silent
// turn took the floor) or an already-free floor makes the expiry a silent
// no-op: no cancel, no BargeDetected. On a real cut it announces the barge —
// the BargeDetected observability signal (ADR-0027) carrying the barging
// speaker (sp, ADR-0050) and the CUT Agent — reported by the yield itself, in the
// critical section that performed it — and a TurnEnded carrying the cut
// turn's TurnID + the barge reason, so the metrics subscriber attributes this
// turn's death to the barge rather than the coarse no-first-audio catch-all. The
// AgentID is what lets Address Detection revoke the interrupted Agent's
// continuation claim (ADR-0027 amendment).
//
// With [AudibleOnly] the re-check is [Floor.YieldAudibleTurn]: the same turn
// must have a sentence on the wire at this moment, so a window that expires in
// the silence after a sentence is a no-op too.
func (b *BargeIn) fire(bus *voiceevent.Bus, sp, turnID string) {
	yield := b.floor.YieldTurn
	if b.audibleOnly {
		yield = b.floor.YieldAudibleTurn
	}
	agentID, yielded := yield(turnID)
	if !yielded {
		return
	}
	now := time.Now()
	bus.Publish(voiceevent.BargeDetected{At: now, SpeakerID: sp, AgentID: agentID, TurnID: turnID})
	bus.Publish(voiceevent.TurnEnded{At: now, TurnID: turnID, Reason: voiceevent.TurnEndBarge})
}

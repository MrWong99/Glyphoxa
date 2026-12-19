package orchestrator_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voicetest"
)

// These tests pin the barge-in of a Planning Call (ADR-0074): with
// [orchestrator.AudibleOnly] a barge fires only while a sentence of the turn is
// on the wire. They replay the events of one Butler turn — FirstOpus when a
// sentence's first frame goes out, PlaybackEnded when that sentence is over —
// against a real BargeIn in real time, with a window short enough to keep them
// fast and long enough to leave scheduling slack on either side.

const (
	// audibleConfirm is the confirm window these tests run with.
	audibleConfirm = 150 * time.Millisecond
	// audibleQuiet is how long a test watches for a cut that must not come:
	// well past any window that could still be armed.
	audibleQuiet = audibleConfirm + 150*time.Millisecond
	// audibleWideConfirm is the window of the tests that sleep between arming
	// it and the event that must land inside it. The window runs on wall time,
	// so that sleep overshooting the window would cut the turn and fail the
	// test for no fault of the code: these get audibleWideConfirm-audibleHead
	// of slack instead of the 100 ms the short window would leave.
	audibleWideConfirm = 400 * time.Millisecond
	// audibleWideQuiet is [audibleQuiet] for a call with the wide window.
	audibleWideQuiet = audibleWideConfirm + 150*time.Millisecond
	// audibleHead is how long those tests let the armed window run before the
	// event that must land inside it.
	audibleHead = 50 * time.Millisecond
	// audiblePublished is how long a test waits for the events of a cut it has
	// already seen on the turn's ctx. The barge cancels the turn first and
	// publishes second, on the window's timer goroutine, so the events can
	// trail the cut by however long that goroutine is descheduled.
	audiblePublished = 5 * time.Second
)

// audibleCall is one Butler turn holding the floor of a call, with the barge-in
// reactor of a call bound to its bus.
type audibleCall struct {
	t     *testing.T
	h     *voicetest.Harness
	floor *orchestrator.Floor
	barge *orchestrator.BargeIn
	turn  context.Context
}

func newAudibleCall(t *testing.T, confirm time.Duration) *audibleCall {
	t.Helper()
	c := &audibleCall{t: t, h: voicetest.New(t), floor: orchestrator.NewFloor()}
	turn, release, _ := c.floor.Take(voiceevent.WithTurnID(context.Background(), "T1"), "butler")
	t.Cleanup(release)
	c.turn = turn
	c.barge = orchestrator.NewBargeIn(c.floor, confirm, orchestrator.AudibleOnly())
	t.Cleanup(c.barge.Bind(t.Context(), c.h.Bus))
	return c
}

// onsetClock is a hand-driven clock for the voicing onsets of a call, so a test
// can age an onset past [orchestrator.BargeOnsetMaxAge] without sleeping for it.
type onsetClock struct {
	mu sync.Mutex
	t  time.Time
}

func (k *onsetClock) now() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.t
}

func (k *onsetClock) advance(d time.Duration) {
	k.mu.Lock()
	k.t = k.t.Add(d)
	k.mu.Unlock()
}

// withOnsetClock puts the call's voicing onsets on a hand-driven clock. The
// confirm-window timers stay on wall time.
func (c *audibleCall) withOnsetClock() *onsetClock {
	k := &onsetClock{t: time.Now()}
	c.barge.SetClock(k.now)
	return k
}

// sentenceStarts puts a sentence's first frame on the wire; sentenceEnds ends
// that sentence's playback.
func (c *audibleCall) sentenceStarts() {
	c.h.Bus.Publish(voiceevent.FirstOpus{At: time.Now(), TurnID: "T1"})
}
func (c *audibleCall) sentenceEnds() {
	c.h.Bus.Publish(voiceevent.PlaybackEnded{At: time.Now(), TurnID: "T1"})
}

func (c *audibleCall) voicingStarts(speaker string) {
	c.h.Bus.Publish(voiceevent.VADSpeechStart{At: time.Now(), SpeakerID: speaker})
}

func (c *audibleCall) voicingStops(speaker string) {
	c.h.Bus.Publish(voiceevent.VADVoicingStopped{At: time.Now(), SpeakerID: speaker})
}

// staysAlive fails when the turn is cut within d.
func (c *audibleCall) staysAlive(d time.Duration, why string) {
	c.t.Helper()
	select {
	case <-c.turn.Done():
		c.t.Fatalf("the turn was cut: %s", why)
	case <-time.After(d):
	}
	voicetest.AssertNoEvent[voiceevent.BargeDetected](c.t, c.h)
}

// isCut fails unless the turn is cut within d, and returns how long it took.
func (c *audibleCall) isCut(d time.Duration, why string) time.Duration {
	c.t.Helper()
	start := time.Now()
	select {
	case <-c.turn.Done():
	case <-time.After(d):
		c.t.Fatalf("the turn was not cut: %s", why)
	}
	return time.Since(start)
}

// TestBargeInAudibleOnly_CoughDuringThinking is the reported failure: the
// Butler said "One moment." and is thinking in silence. A sound in that
// silence — however long — cancels nothing, and the answer that follows plays.
func TestBargeInAudibleOnly_CoughDuringThinking(t *testing.T) {
	c := newAudibleCall(t, audibleConfirm)
	c.sentenceStarts() // "One moment."
	c.sentenceEnds()   // the cue is over; the model is still thinking

	c.voicingStarts("gm")
	c.staysAlive(audibleQuiet, "a sound during the silent thinking phase must not cancel the pending answer")
	c.voicingStops("gm")

	c.sentenceStarts() // the answer
	c.staysAlive(audibleQuiet, "a sound that ended before the answer must not cut the answer")
}

// TestBargeInAudibleOnly_CoughOverTheCueTail: the sound begins while the cue is
// still playing, which arms the window, and the cue ends inside it. When the
// window expires nothing is on the wire, so nothing is cut — also when the
// sound itself goes on for longer than the window.
func TestBargeInAudibleOnly_CoughOverTheCueTail(t *testing.T) {
	c := newAudibleCall(t, audibleWideConfirm)
	c.sentenceStarts() // "One moment."
	c.voicingStarts("gm")
	time.Sleep(audibleHead)
	c.sentenceEnds() // the cue ends with the window still armed

	c.staysAlive(audibleWideQuiet, "a window that expires in the silence after the cue must not cancel the pending answer")
	c.voicingStops("gm")

	c.sentenceStarts() // the answer
	c.staysAlive(audibleWideQuiet, "a sound that ended before the answer must not cut the answer")
}

// TestBargeInAudibleOnly_BeforeAnyAudio: a turn that has made no sound at all
// is not barge-able, as in a Voice Session.
func TestBargeInAudibleOnly_BeforeAnyAudio(t *testing.T) {
	c := newAudibleCall(t, audibleConfirm)
	c.voicingStarts("gm")
	c.staysAlive(audibleQuiet, "speech before the turn's first audio is the speaker's own utterance")
}

// TestBargeInAudibleOnly_InterruptionDuringAnswerAudio: somebody who keeps
// talking over a sentence that is playing cuts the Butler once the confirm
// window has passed, and the barge names who, whom and which turn.
func TestBargeInAudibleOnly_InterruptionDuringAnswerAudio(t *testing.T) {
	c := newAudibleCall(t, audibleConfirm)
	c.sentenceStarts()
	c.voicingStarts("gm")

	took := c.isCut(audibleConfirm+2*time.Second, "sustained speech over a playing sentence must cut the Butler")
	if took < audibleConfirm-20*time.Millisecond {
		t.Errorf("cut after %v, before the %v confirm window", took, audibleConfirm)
	}
	if c.floor.Active() {
		t.Error("the barge must free the floor")
	}
	// The window fired on its timer goroutine, which cancels the turn BEFORE it
	// publishes: the cut wakes this test ahead of the two events, so wait for them.
	voicetest.WaitEvent(t, c.h, audiblePublished, func(e voiceevent.BargeDetected) bool {
		return e.SpeakerID == "gm" && e.AgentID == "butler" && e.TurnID == "T1"
	}, "barge.detected naming the speaker, the Butler and the cut turn")
	voicetest.WaitEvent(t, c.h, audiblePublished, func(e voiceevent.TurnEnded) bool {
		return e.TurnID == "T1" && e.Reason == voiceevent.TurnEndBarge
	}, "turn.ended (barge) for the cut turn")
}

// TestBargeInAudibleOnly_BackchannelDuringAnswerAudio: a sound over a playing
// sentence that stops inside the confirm window cuts nothing.
func TestBargeInAudibleOnly_BackchannelDuringAnswerAudio(t *testing.T) {
	c := newAudibleCall(t, audibleWideConfirm)
	c.sentenceStarts()
	c.voicingStarts("gm")
	time.Sleep(audibleHead)
	c.voicingStops("gm")
	c.staysAlive(audibleWideQuiet, "a backchannel shorter than the confirm window must not cut the Butler")
}

// TestBargeInAudibleOnly_LongNoiseDuringAnswerAudioStillCuts records the
// residual: the gate hears voicing, not words, so a cough or a laugh that
// lasts the whole confirm window over a playing sentence cuts the Butler
// exactly as speech does.
func TestBargeInAudibleOnly_LongNoiseDuringAnswerAudioStillCuts(t *testing.T) {
	c := newAudibleCall(t, audibleConfirm)
	c.sentenceStarts()
	c.voicingStarts("gm") // no words will ever come of it
	c.isCut(audibleConfirm+2*time.Second, "voicing for the whole confirm window over a playing sentence cuts, words or not")
	c.voicingStops("gm")
}

// TestBargeInAudibleOnly_StillTalkingWhenAudioStarts: the speaker began in
// silence — a follow-up during the thinking phase — and has been talking for
// the whole confirm window when the next sentence's first frame goes out. The
// Butler must not talk over them for another window: it is cut on that frame.
func TestBargeInAudibleOnly_StillTalkingWhenAudioStarts(t *testing.T) {
	c := newAudibleCall(t, audibleConfirm)
	c.sentenceStarts() // "One moment."
	c.sentenceEnds()

	c.voicingStarts("gm")
	c.staysAlive(audibleConfirm+50*time.Millisecond, "nothing is on the wire yet")

	c.sentenceStarts() // the answer begins under the speaker
	if c.turn.Err() == nil {
		t.Fatal("a speaker voicing for the whole confirm window must cut the Butler on the sentence's first frame")
	}
	voicetest.AssertEvent(t, c.h, func(e voiceevent.BargeDetected) bool {
		return e.SpeakerID == "gm" && e.TurnID == "T1"
	}, "barge.detected naming the speaker who was still talking")
}

// TestBargeInAudibleOnly_ArmsForTheRemainderWhenAudioStarts: the speaker began
// in silence and has been talking for part of the confirm window when a
// sentence starts. The window counts from their onset, not from the frame: the
// Butler is cut once the REST of the window has passed.
func TestBargeInAudibleOnly_ArmsForTheRemainderWhenAudioStarts(t *testing.T) {
	const confirm = 400 * time.Millisecond
	const head = 250 * time.Millisecond // voiced before the sentence starts
	c := newAudibleCall(t, confirm)

	onset := time.Now()
	c.voicingStarts("gm")
	time.Sleep(head)
	c.sentenceStarts()
	if c.turn.Err() != nil {
		t.Fatalf("cut on the first frame after only %v of voicing, before the %v confirm window", head, confirm)
	}

	took := c.isCut(confirm+2*time.Second, "the rest of the window passed with the speaker still talking")
	if total := time.Since(onset); total < confirm-20*time.Millisecond {
		t.Errorf("cut %v after the onset, before the %v confirm window", total, confirm)
	}
	// A whole new window from the frame would be the full confirm; the rest is
	// confirm-head (150 ms). The bound sits between the two.
	if took >= confirm-50*time.Millisecond {
		t.Errorf("cut %v after the sentence started: a new %v window was armed instead of the remaining %v", took, confirm, confirm-head)
	}
}

// TestBargeInAudibleOnly_StoppedBeforeAudioStarts: voicing that ended in the
// silence is over. It does not count against the sentence that starts later.
func TestBargeInAudibleOnly_StoppedBeforeAudioStarts(t *testing.T) {
	c := newAudibleCall(t, audibleConfirm)
	c.voicingStarts("gm")
	time.Sleep(audibleConfirm + 50*time.Millisecond)
	c.voicingStops("gm")

	c.sentenceStarts()
	c.staysAlive(audibleQuiet, "voicing that stopped before the sentence started must not cut it")
}

// TestBargeInAudibleOnly_ResumedVoicingCountsFromTheResume: continuous means
// continuous. A speaker who paused and picked up again right before a sentence
// starts has not been voicing for the window, so the sentence is not cut on
// its first frame — only once a whole window of unbroken voicing has passed.
func TestBargeInAudibleOnly_ResumedVoicingCountsFromTheResume(t *testing.T) {
	c := newAudibleCall(t, audibleConfirm)
	c.voicingStarts("gm")
	time.Sleep(audibleConfirm + 50*time.Millisecond)
	c.voicingStops("gm")
	c.h.Bus.Publish(voiceevent.VADVoicingResumed{At: time.Now(), SpeakerID: "gm"})

	c.sentenceStarts()
	if c.turn.Err() != nil {
		t.Fatal("voicing before a pause must not count: the sentence was cut on its first frame")
	}
	c.isCut(audibleConfirm+2*time.Second, "a whole window of unbroken voicing over the sentence must cut it")
}

// TestBargeInAudibleOnly_NoiseSpanningASentenceGap pins the three ways a sound
// can lie across the silence between two sentences of one answer.
func TestBargeInAudibleOnly_NoiseSpanningASentenceGap(t *testing.T) {
	t.Run("ends in the gap: the next sentence plays", func(t *testing.T) {
		c := newAudibleCall(t, audibleWideConfirm)
		c.sentenceStarts()
		c.voicingStarts("gm")
		time.Sleep(audibleHead)
		c.sentenceEnds()
		c.voicingStops("gm")

		c.sentenceStarts()
		c.staysAlive(audibleWideQuiet, "a sound that ended in the gap must not cut the next sentence")
	})

	t.Run("window expires in the gap, still voicing: cut on the next sentence's first frame", func(t *testing.T) {
		c := newAudibleCall(t, audibleWideConfirm)
		c.sentenceStarts()
		c.voicingStarts("gm")
		time.Sleep(audibleHead)
		c.sentenceEnds()
		c.staysAlive(audibleWideConfirm, "the window expired in the gap, with nothing on the wire")

		c.sentenceStarts()
		if c.turn.Err() == nil {
			t.Fatal("a speaker voicing across the whole gap must cut the next sentence on its first frame")
		}
	})

	t.Run("window expires after the gap: cut when it expires", func(t *testing.T) {
		const confirm = 400 * time.Millisecond
		c := newAudibleCall(t, confirm)
		c.sentenceStarts()
		onset := time.Now()
		c.voicingStarts("gm")
		time.Sleep(confirm / 8)
		c.sentenceEnds()
		time.Sleep(confirm / 8)
		c.sentenceStarts() // the gap is over well inside the window
		if c.turn.Err() != nil {
			t.Fatal("cut on the next sentence's first frame, before the confirm window had passed")
		}

		c.isCut(confirm+2*time.Second, "the window armed over the first sentence expired over the second")
		if total := time.Since(onset); total < confirm-20*time.Millisecond {
			t.Errorf("cut %v after the onset, before the %v confirm window", total, confirm)
		}
	})
}

// TestBargeInAudibleOnly_PerSpeaker: the carry-over is per speaker. One who
// fell silent does not count; the barge names the one still talking.
func TestBargeInAudibleOnly_PerSpeaker(t *testing.T) {
	c := newAudibleCall(t, audibleConfirm)
	c.voicingStarts("gm")
	c.voicingStarts("player")
	time.Sleep(audibleConfirm + 50*time.Millisecond)
	c.voicingStops("gm")

	c.sentenceStarts()
	if c.turn.Err() == nil {
		t.Fatal("the speaker still talking must cut the sentence on its first frame")
	}
	voicetest.AssertEvent(t, c.h, func(e voiceevent.BargeDetected) bool { return e.SpeakerID == "player" },
		"barge.detected naming the speaker who was still talking")
	voicetest.AssertEventCount[voiceevent.BargeDetected](t, c.h, 1)
}

// TestBargeInAudibleOnly_OnsetWithoutAStopIsDropped: a participant starts a
// word and their client drops, so no frame ever tells the VAD they stopped and
// their onset has no stop event. An onset that old is no speaker: the sentences
// that follow are not cut, and the onset is forgotten at the first of them.
func TestBargeInAudibleOnly_OnsetWithoutAStopIsDropped(t *testing.T) {
	c := newAudibleCall(t, audibleConfirm)
	clock := c.withOnsetClock()
	c.sentenceStarts() // "One moment."
	c.sentenceEnds()

	c.voicingStarts("player") // the stop for this onset is lost
	clock.advance(orchestrator.BargeOnsetMaxAge + time.Millisecond)

	c.sentenceStarts() // the answer's first sentence
	if c.turn.Err() != nil {
		t.Fatal("an onset no VAD event has refreshed for longer than the bound cut the sentence on its first frame")
	}
	if n := c.barge.VoicingOnsets(); n != 0 {
		t.Errorf("%d voicing onsets remembered after the sentence's first frame, want the stale one dropped", n)
	}
	c.sentenceEnds()

	c.sentenceStarts() // the second sentence
	c.staysAlive(audibleQuiet, "a dropped onset must cut no later sentence and arm no window")
}

// TestBargeInAudibleOnly_ContinuousSpeakerInsideTheBoundStillCuts: the bound
// only drops what is older than it. A speaker whose unbroken voicing is as old
// as the bound allows is still talking, and cuts the sentence that starts
// under them on its first frame.
func TestBargeInAudibleOnly_ContinuousSpeakerInsideTheBoundStillCuts(t *testing.T) {
	c := newAudibleCall(t, audibleConfirm)
	clock := c.withOnsetClock()
	c.sentenceStarts() // "One moment."
	c.sentenceEnds()

	c.voicingStarts("gm")
	clock.advance(orchestrator.BargeOnsetMaxAge)

	c.sentenceStarts()
	if c.turn.Err() == nil {
		t.Fatal("a speaker voicing without a break for no longer than the bound must cut the sentence on its first frame")
	}
	voicetest.AssertEvent(t, c.h, func(e voiceevent.BargeDetected) bool {
		return e.SpeakerID == "gm" && e.TurnID == "T1"
	}, "barge.detected naming the speaker who was still talking")
}

// TestBargeInAudibleOnly_RefreshedOnsetIsNotStale: the age that counts is that
// of the last VAD onset, not of the utterance. A speaker whose remembered
// onset is older than the bound and whose voicing then resumes is measured
// from the resume: the resume overwrites the old onset, and the speaker cuts
// once the resume is a whole confirm window old. No stop is published in
// between, so the onset the resume finds is the stale one; were it kept, the
// sentence's first frame would drop it instead of cutting.
func TestBargeInAudibleOnly_RefreshedOnsetIsNotStale(t *testing.T) {
	c := newAudibleCall(t, audibleConfirm)
	clock := c.withOnsetClock()

	c.voicingStarts("gm")
	clock.advance(orchestrator.BargeOnsetMaxAge + time.Second)
	c.h.Bus.Publish(voiceevent.VADVoicingResumed{At: time.Now(), SpeakerID: "gm"})
	clock.advance(audibleConfirm)

	c.sentenceStarts()
	if c.turn.Err() == nil {
		t.Fatal("a speaker whose voicing resumed a whole confirm window ago must cut the sentence on its first frame")
	}
}

// TestBargeInAudibleOnly_FrameOfAnotherTurnIgnored: a late first frame of a
// turn that no longer holds the floor makes nothing audible, so a speaker
// talking for the whole window does not cut the turn that holds it now.
func TestBargeInAudibleOnly_FrameOfAnotherTurnIgnored(t *testing.T) {
	c := newAudibleCall(t, audibleConfirm)
	c.voicingStarts("gm")
	time.Sleep(audibleConfirm + 50*time.Millisecond)

	c.h.Bus.Publish(voiceevent.FirstOpus{At: time.Now(), TurnID: "superseded"})
	c.staysAlive(audibleQuiet, "a first frame of another turn must not make the holder barge-able")
}

// TestBargeInAudibleOnly_InstantWindow: with no confirm window the same rule
// holds — an onset cuts while a sentence plays, never in the silence, and a
// speaker already voicing cuts the sentence that starts under them.
func TestBargeInAudibleOnly_InstantWindow(t *testing.T) {
	c := newAudibleCall(t, 0)
	c.sentenceStarts()
	c.sentenceEnds()
	c.voicingStarts("gm")
	if c.turn.Err() != nil {
		t.Fatal("an onset in the silence between two sentences must not cut")
	}

	c.sentenceStarts()
	if c.turn.Err() == nil {
		t.Fatal("a sentence starting under a voicing speaker must be cut on its first frame")
	}
}

// The two tests below pin a Voice Session — a BargeIn built WITHOUT
// [orchestrator.AudibleOnly] — against the events the gate of a call reads. Its
// barge keeps meaning "has been audible": the end of a sentence does not close
// the gate, and a sentence starting under a voicing speaker fires nothing.

// TestBargeIn_VoiceSession_PlaybackEndedDoesNotCloseTheGate: an NPC that spoke
// and is silent (a Tool round, the gap before its next sentence) is still cut
// by a sustained interruption.
func TestBargeIn_VoiceSession_PlaybackEndedDoesNotCloseTheGate(t *testing.T) {
	h := voicetest.New(t)
	floor := orchestrator.NewFloor()
	turn, release, _ := floor.Take(voiceevent.WithTurnID(context.Background(), "T1"), "bart")
	defer release()
	t.Cleanup(orchestrator.NewBargeIn(floor, audibleConfirm).Bind(t.Context(), h.Bus))

	h.Bus.Publish(voiceevent.FirstOpus{At: time.Now(), TurnID: "T1"})
	h.Bus.Publish(voiceevent.PlaybackEnded{At: time.Now(), TurnID: "T1"})
	h.Bus.Publish(voiceevent.VADSpeechStart{At: time.Now(), SpeakerID: "gm"})

	select {
	case <-turn.Done():
	case <-time.After(audibleConfirm + 2*time.Second):
		t.Fatal("a Voice Session's barge must still cut a turn that spoke and is silent now")
	}
	// The timer goroutine cancels the turn before it publishes the barge: wait
	// for the event, then count.
	voicetest.WaitEvent(t, h, audiblePublished, func(voiceevent.BargeDetected) bool { return true },
		"barge.detected for the cut turn")
	voicetest.AssertEventCount[voiceevent.BargeDetected](t, h, 1)
}

// TestBargeIn_VoiceSession_NoCarryOverAtFirstOpus: in a Voice Session only a
// voicing ONSET over a speaking turn arms the window. A speaker already voicing
// when the turn's first frame goes out — the addressing user finishing their
// own sentence — is not a barge.
func TestBargeIn_VoiceSession_NoCarryOverAtFirstOpus(t *testing.T) {
	h := voicetest.New(t)
	floor := orchestrator.NewFloor()
	turn, release, _ := floor.Take(voiceevent.WithTurnID(context.Background(), "T1"), "bart")
	defer release()
	t.Cleanup(orchestrator.NewBargeIn(floor, audibleConfirm).Bind(t.Context(), h.Bus))

	h.Bus.Publish(voiceevent.VADSpeechStart{At: time.Now(), SpeakerID: "gm"})
	time.Sleep(audibleConfirm + 50*time.Millisecond)
	h.Bus.Publish(voiceevent.FirstOpus{At: time.Now(), TurnID: "T1"})

	select {
	case <-turn.Done():
		t.Fatal("a Voice Session's barge fired for a speaker who was already voicing when the turn became audible")
	case <-time.After(audibleQuiet):
	}
	voicetest.AssertNoEvent[voiceevent.BargeDetected](t, h)
}

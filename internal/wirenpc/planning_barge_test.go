package wirenpc

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// These tests pin when a sound cuts the Butler in a Planning Call (ADR-0074):
// only while a sentence of its answer is on the wire. They run the call's REAL
// loop (see planning_cycle_test.go) with the production confirm window, and
// play the two things the loop gets from Discord by hand: the playback pump's
// FirstOpus and PlaybackEnded around each sentence, and the VAD's voicing
// transitions of whoever is making a sound.

// thinkingBrain is a planning engine that says a cue, thinks in silence until
// it is released, and then answers — the shape of a call's exchange that takes
// longer than the cue delay.
type thinkingBrain struct {
	cue, answer string
	release     chan struct{}

	mu        sync.Mutex
	asked     []string
	cancelled int
}

func newThinkingBrain(cue, answer string) *thinkingBrain {
	return &thinkingBrain{cue: cue, answer: answer, release: make(chan struct{})}
}

func (b *thinkingBrain) Generate(context.Context, []llm.Message) (string, error) {
	return b.cue + " " + b.answer, nil
}

func (b *thinkingBrain) GenerateStream(ctx context.Context, messages []llm.Message, onText func(string) error) (string, error) {
	var question string
	for _, m := range messages {
		if m.Role == llm.RoleUser {
			question = m.Text
		}
	}
	b.mu.Lock()
	b.asked = append(b.asked, question)
	b.mu.Unlock()

	if err := onText(b.cue + " "); err != nil {
		return "", err
	}
	select {
	case <-b.release:
	case <-ctx.Done():
		b.mu.Lock()
		b.cancelled++
		b.mu.Unlock()
		return b.cue, ctx.Err()
	}
	if err := onText(b.answer); err != nil {
		return b.cue, err
	}
	return b.cue + " " + b.answer, nil
}

func (b *thinkingBrain) questions() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.asked)
}

func (b *thinkingBrain) cancels() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cancelled
}

// thinkingCall starts a call over brain and counts the barges it announces.
func thinkingCall(t *testing.T, brain *thinkingBrain) (*testCall, *atomic.Int32) {
	t.Helper()
	c := startCall(t, callSetup{engine: brain})
	barges := &atomic.Int32{}
	voiceevent.On(c.bus, func(voiceevent.BargeDetected) { barges.Add(1) })
	return c, barges
}

// sentenceStarts puts the first frame of turnID's next sentence on the wire;
// sentenceEnds ends that sentence's playback.
func (c *testCall) sentenceStarts(turnID string) {
	c.bus.Publish(voiceevent.FirstOpus{At: time.Now(), TurnID: turnID})
}

func (c *testCall) sentenceEnds(turnID string) {
	c.bus.Publish(voiceevent.PlaybackEnded{At: time.Now(), TurnID: turnID})
}

// voicingStarts and voicingStops are the VAD's transitions for a sound speaker
// makes: the onset, and the first frame of silence after it.
func (c *testCall) voicingStarts(speaker string) {
	c.bus.Publish(voiceevent.VADSpeechStart{At: time.Now(), SpeakerID: speaker})
}

func (c *testCall) voicingStops(speaker string) {
	c.bus.Publish(voiceevent.VADVoicingStopped{At: time.Now(), SpeakerID: speaker})
}

// spoken waits until the call's synthesizer was asked for sentence.
func (c *testCall) spoken(sentence string) {
	c.t.Helper()
	c.until("the Butler to say "+sentence, func() bool { return slices.Contains(c.synth.sentences(), sentence) })
}

// pastTheWindow is a sound that outlasts the call's confirm window, with room
// for the timer to have fired.
const pastTheWindow = planningBargeConfirmWindow + 200*time.Millisecond

// TestPlanningCallBarge_CoughDuringThinking is the failure this gate exists
// for. The Butler said "One moment." and thinks in silence; a sound in that
// silence, even one longer than the confirm window, cancels nothing, and the
// answer is spoken when it comes. The second half starts the sound over the
// cue's tail, where it arms a window that then expires in the silence.
func TestPlanningCallBarge_CoughDuringThinking(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cough func(c *testCall)
	}{
		{name: "in the silence after the cue", cough: func(c *testCall) {
			c.sentenceStarts("t1")
			c.sentenceEnds("t1")
			c.voicingStarts(callGM)
			time.Sleep(pastTheWindow)
			c.voicingStops(callGM)
		}},
		{name: "over the tail of the cue", cough: func(c *testCall) {
			c.sentenceStarts("t1")
			c.voicingStarts(callGM)
			time.Sleep(100 * time.Millisecond)
			c.sentenceEnds("t1")
			time.Sleep(pastTheWindow)
			c.voicingStops(callGM)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			brain := newThinkingBrain("One moment.", "The cellar was flooded.")
			c, barges := thinkingCall(t, brain)

			c.cycle.Hear(callGM, "t1", "What happened in the cellar last time?")
			c.spoken("One moment.")
			tc.cough(c)

			if reason := c.turnEnd("t1"); reason != "" {
				t.Fatalf("the sound ended the pending answer's turn (%s)", reason)
			}
			if n := brain.cancels(); n != 0 {
				t.Fatalf("the sound cancelled the engine %d time(s) while it was thinking", n)
			}

			close(brain.release)
			c.spoken("The cellar was flooded.")
			c.sentenceStarts("t1")
			c.sentenceEnds("t1")
			c.until("the answer's turn to end", func() bool { return c.turnEnd("t1") != "" })
			if reason := c.turnEnd("t1"); reason != voiceevent.TurnEndCompleted {
				t.Errorf("the answer's turn ended as %q, want it to run to its end", reason)
			}
			if n := barges.Load(); n != 0 {
				t.Errorf("%d barge(s) announced for a sound that interrupted nothing", n)
			}
		})
	}
}

// TestPlanningCallBarge_FollowUpDuringThinking: a real sentence spoken into
// the thinking phase works as it did before the gate. While the GM talks
// nothing is cut, since nothing is playing; the transcript of the sentence is
// routed and takes the floor, which supersedes the pending answer, and the
// engine is asked again. (Putting the two utterances into one exchange is the
// call brain's part, internal/planvoice; this loop hands it both.)
func TestPlanningCallBarge_FollowUpDuringThinking(t *testing.T) {
	brain := newThinkingBrain("One moment.", "Bart was down there, and it was flooded.")
	c, barges := thinkingCall(t, brain)

	c.cycle.Hear(callGM, "t1", "What happened in the cellar last time?")
	c.spoken("One moment.")
	c.sentenceStarts("t1")
	c.sentenceEnds("t1")

	c.voicingStarts(callGM) // "And who was down there?"
	time.Sleep(pastTheWindow)
	if reason := c.turnEnd("t1"); reason != "" {
		t.Fatalf("the GM's voice alone ended the pending answer's turn (%s), before a word of it was transcribed", reason)
	}
	c.voicingStops(callGM)
	c.cycle.Hear(callGM, "t2", "And who was down there?")

	c.until("the follow-up to supersede the pending answer", func() bool { return c.turnEnd("t1") != "" })
	if reason := c.turnEnd("t1"); reason != voiceevent.TurnEndSuperseded {
		t.Fatalf("the pending answer's turn ended as %q, want %q", reason, voiceevent.TurnEndSuperseded)
	}
	c.until("the engine to be asked again", func() bool { return len(brain.questions()) == 2 })
	if got := brain.questions(); got[1] != "And who was down there?" {
		t.Errorf("the engine was asked %q for the follow-up", got[1])
	}

	close(brain.release)
	c.spoken("Bart was down there, and it was flooded.")
	c.until("the follow-up's turn to end", func() bool { return c.turnEnd("t2") != "" })
	if reason := c.turnEnd("t2"); reason != voiceevent.TurnEndCompleted {
		t.Errorf("the follow-up's turn ended as %q, want it answered", reason)
	}
	if n := barges.Load(); n != 0 {
		t.Errorf("%d barge(s) announced; a follow-up in the silence is a supersede, not a barge", n)
	}
}

// TestPlanningCallBarge_FollowUpStillSpokenWhenAudioStarts: the GM is in the
// middle of a follow-up, and has been talking for longer than the confirm
// window, when the Butler's next sentence starts. The Butler does not talk over
// them for another window: it is cut on that sentence's first frame. The cut
// is a barge, and the call is not left mute by it — the follow-up's transcript
// is routed like any other and opens the turn that answers.
func TestPlanningCallBarge_FollowUpStillSpokenWhenAudioStarts(t *testing.T) {
	brain := newThinkingBrain("One moment.", "Bart was down there, and it was flooded.")
	c, barges := thinkingCall(t, brain)

	c.cycle.Hear(callGM, "t1", "What happened in the cellar last time?")
	c.spoken("One moment.")
	c.voicingStarts(callGM) // "And who was down there?", begun before the cue is heard
	time.Sleep(pastTheWindow)
	if reason := c.turnEnd("t1"); reason != "" {
		t.Fatalf("the turn ended (%s) before any of it was on the wire", reason)
	}

	c.sentenceStarts("t1") // the cue starts under the GM
	if reason := c.turnEnd("t1"); reason != voiceevent.TurnEndBarge {
		t.Fatalf("turn end on the cue's first frame = %q, want %q: the GM has been talking for the whole window", reason, voiceevent.TurnEndBarge)
	}
	if n := barges.Load(); n != 1 {
		t.Errorf("%d barges announced, want 1", n)
	}

	c.voicingStops(callGM)
	c.cycle.Hear(callGM, "t2", "And who was down there?")
	c.until("the engine to be asked again", func() bool { return len(brain.questions()) == 2 })
	close(brain.release)
	c.spoken("Bart was down there, and it was flooded.")
	c.until("the follow-up's turn to end", func() bool { return c.turnEnd("t2") != "" })
	if reason := c.turnEnd("t2"); reason != voiceevent.TurnEndCompleted {
		t.Errorf("the follow-up's turn ended as %q, want it answered", reason)
	}
}

// TestPlanningCallBarge_InterruptionDuringAnswerAudio: somebody who talks over
// a sentence of the answer for the whole confirm window cuts the Butler, and
// not sooner.
func TestPlanningCallBarge_InterruptionDuringAnswerAudio(t *testing.T) {
	brain := &callBrain{deltas: []string{"The cellar was flooded. "}, hold: make(chan struct{})}
	c := startCall(t, callSetup{brain: brain})

	c.cycle.Hear(callGM, "t1", "What happened in the cellar last time?")
	c.spoken("The cellar was flooded.")
	c.sentenceStarts("t1")

	onset := time.Now()
	c.voicingStarts(callGM)
	c.until("the interruption to cut the Butler", func() bool { return c.turnEnd("t1") != "" })
	if reason := c.turnEnd("t1"); reason != voiceevent.TurnEndBarge {
		t.Fatalf("the interrupted turn ended as %q, want %q", reason, voiceevent.TurnEndBarge)
	}
	if took := time.Since(onset); took < planningBargeConfirmWindow-20*time.Millisecond {
		t.Errorf("cut after %v, before the %v confirm window", took, planningBargeConfirmWindow)
	}
}

// TestPlanningCallBarge_LongNoiseDuringAnswerAudioStillCuts records what the
// gate does NOT solve. It hears voicing, not words: a cough or a laugh that
// lasts the whole confirm window over a playing sentence cuts the Butler like
// speech would, and since no words follow, no new turn opens and the rest of
// the answer is never said.
func TestPlanningCallBarge_LongNoiseDuringAnswerAudioStillCuts(t *testing.T) {
	brain := &callBrain{deltas: []string{"The cellar was flooded. "}, hold: make(chan struct{})}
	c := startCall(t, callSetup{brain: brain})

	c.cycle.Hear(callGM, "t1", "What happened in the cellar last time?")
	c.spoken("The cellar was flooded.")
	c.sentenceStarts("t1")

	c.voicingStarts(callGM)
	c.until("the noise to cut the Butler", func() bool { return c.turnEnd("t1") != "" })
	if reason := c.turnEnd("t1"); reason != voiceevent.TurnEndBarge {
		t.Fatalf("the turn ended as %q, want %q", reason, voiceevent.TurnEndBarge)
	}
	c.voicingStops(callGM)
	c.cycle.Hear(callGM, "t2", "") // the recognizer made no words of it

	time.Sleep(quiet)
	if got := len(c.routes()); got != 1 {
		t.Errorf("%d routes after the noise, want the one question: no words, no new turn", got)
	}
	if got := brain.questions(); len(got) != 1 {
		t.Errorf("the engine was asked %d times, want once: nothing answers after a noise cut", len(got))
	}
}

// TestPlanningCallBarge_NoiseAcrossASentenceGap: an answer of two sentences
// with a silence between them, and a sound that starts over the first.
func TestPlanningCallBarge_NoiseAcrossASentenceGap(t *testing.T) {
	answering := func(t *testing.T) (*testCall, *callBrain) {
		brain := &callBrain{deltas: []string{"The cellar was flooded. "}, hold: make(chan struct{})}
		c := startCall(t, callSetup{brain: brain})
		c.cycle.Hear(callGM, "t1", "What happened in the cellar last time?")
		c.spoken("The cellar was flooded.")
		c.sentenceStarts("t1")
		return c, brain
	}

	t.Run("the sound ends in the gap: the answer goes on", func(t *testing.T) {
		c, _ := answering(t)
		c.voicingStarts(callGM)
		time.Sleep(100 * time.Millisecond)
		c.sentenceEnds("t1")
		time.Sleep(pastTheWindow) // the window expires with nothing on the wire
		c.voicingStops(callGM)

		c.sentenceStarts("t1") // the second sentence
		time.Sleep(pastTheWindow)
		if reason := c.turnEnd("t1"); reason != "" {
			t.Fatalf("a sound that ended in the gap cut the answer (%s)", reason)
		}
	})

	t.Run("the sound lasts into the next sentence: cut on its first frame", func(t *testing.T) {
		c, _ := answering(t)
		c.voicingStarts(callGM)
		time.Sleep(100 * time.Millisecond)
		c.sentenceEnds("t1")
		time.Sleep(pastTheWindow) // the window expires with nothing on the wire
		if reason := c.turnEnd("t1"); reason != "" {
			t.Fatalf("the answer was cut in the gap (%s), with nothing playing", reason)
		}

		c.sentenceStarts("t1") // the second sentence starts under the speaker
		if reason := c.turnEnd("t1"); reason != voiceevent.TurnEndBarge {
			t.Fatalf("turn end after the second sentence's first frame = %q, want %q at once: the speaker has been voicing for the whole window", reason, voiceevent.TurnEndBarge)
		}
	})
}

// TestVoiceSessionBarge_StillCutsASilentTurn pins the other side: a Voice
// Session is not a call and keeps its gate. An NPC that spoke and is silent —
// the gap before its next sentence, a Tool round — is cut by a sustained
// interruption exactly as before, the playback-ended event notwithstanding.
func TestVoiceSessionBarge_StillCutsASilentTurn(t *testing.T) {
	bus := voiceevent.NewBus()
	synth := &callSynth{block: make(chan struct{})}
	cycles := ServeCyclesWithoutDiscord(t, &requestCapturingProvider{}, synth)

	var mu sync.Mutex
	var ended []voiceevent.TurnEnded
	voiceevent.On(bus, func(e voiceevent.TurnEnded) {
		mu.Lock()
		defer mu.Unlock()
		ended = append(ended, e)
	})
	turnEnd := func() voiceevent.TurnEndReason {
		mu.Lock()
		defer mu.Unlock()
		for _, e := range ended {
			if e.TurnID == "t1" {
				return e.Reason
			}
		}
		return ""
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunWithNPCsForTest(ctx, Config{Guild: "1", Channel: "2", Bus: bus}, "Bart") }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the session's loop ended with %v, want a clean stop", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the session's loop did not stop")
		}
	})
	cycle := cycles.Next(t)

	cycle.Hear("111", "t1", "Bart, what do you think?")
	deadline := time.Now().Add(10 * time.Second)
	for len(synth.sentences()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("Bart never spoke")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := synth.sentences()[0]; !strings.Contains(got, "wait for the others") {
		t.Fatalf("Bart said %q, want the scripted line", got)
	}

	bus.Publish(voiceevent.FirstOpus{At: time.Now(), TurnID: "t1"})
	bus.Publish(voiceevent.PlaybackEnded{At: time.Now(), TurnID: "t1"})
	bus.Publish(voiceevent.VADSpeechStart{At: time.Now(), SpeakerID: "111"})

	deadline = time.Now().Add(bargeConfirmWindow + 5*time.Second)
	for turnEnd() == "" {
		if time.Now().After(deadline) {
			t.Fatal("a sustained interruption no longer cuts a Voice Session's turn that spoke and is silent")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if reason := turnEnd(); reason != voiceevent.TurnEndBarge {
		t.Fatalf("the turn ended as %q, want %q", reason, voiceevent.TurnEndBarge)
	}
}

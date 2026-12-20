package wire

import (
	"context"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// TestPlaybackPump_DrivesTheAudibleOnlyBarge runs the pump's worker and the
// barge-in reactor of a Planning Call on one bus, with nothing published by
// hand but the VAD's transitions: the pump's own FirstOpus and PlaybackEnded
// are what open and close the gate. A sound in the silence between two
// sentences cuts nothing; the same sound over the next sentence cuts the turn.
func TestPlaybackPump_DrivesTheAudibleOnlyBarge(t *testing.T) {
	bus := voiceevent.NewBus()
	floor := orchestrator.NewFloor()
	turn, release, _ := floor.Take(turnCtx("T1"), "butler")
	defer release()
	// No confirm window: every onset is decided on the spot, by the gate alone.
	t.Cleanup(orchestrator.NewBargeIn(floor, 0, orchestrator.AudibleOnly()).Bind(context.Background(), bus))

	p := newGapPlayer(0)
	pump := newPump(p, fakeCodec{}, nil, bus)
	defer pump.Close()

	audible := func() bool {
		_, ok := floor.AudibleTurn()
		return ok
	}
	waitUntil := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("never happened: %s", what)
			}
			time.Sleep(time.Millisecond)
		}
	}

	// The cue plays to its end.
	cCue, cue := openChunks()
	defer close(cCue)
	pump.HandleSentence(turn, cue)
	playing := p.waitPlay(t)
	if !audible() {
		t.Fatal("the turn is not audible while its first sentence plays")
	}
	playing.finish(nil)
	waitUntil("the floor to stop being audible once the sentence ended", func() bool { return !audible() })

	// A sound in the silence after it.
	bus.Publish(voiceevent.VADSpeechStart{At: time.Now(), SpeakerID: "gm"})
	if turn.Err() != nil {
		t.Fatal("a sound in the silence after a sentence cut the turn")
	}
	bus.Publish(voiceevent.VADVoicingStopped{At: time.Now(), SpeakerID: "gm"})

	// The answer's sentence plays, and the same sound comes over it.
	cAnswer, answer := openChunks()
	defer close(cAnswer)
	pump.HandleSentence(turn, answer)
	p.waitPlay(t)
	if !audible() {
		t.Fatal("the turn is not audible while its next sentence plays")
	}
	bus.Publish(voiceevent.VADSpeechStart{At: time.Now(), SpeakerID: "gm"})
	if turn.Err() == nil {
		t.Fatal("a sound over a playing sentence did not cut the turn")
	}
}

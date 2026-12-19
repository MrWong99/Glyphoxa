package orchestrator_test

import (
	"context"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voicetest"
)

// TestConversation_BargeAudibleOnlyReachesTheReactor pins the wiring of
// [orchestrator.Barge.AudibleOnly] through Conversation.Register, on a turn
// that holds the real floor: a speaker talking for longer than the confirm
// window in the silence after a sentence cuts the turn of a default barge group
// — a Voice Session — and leaves the turn of an audible-only group alone until
// its next sentence starts.
func TestConversation_BargeAudibleOnlyReachesTheReactor(t *testing.T) {
	const confirm = 50 * time.Millisecond
	for _, tc := range []struct {
		name        string
		audibleOnly bool
	}{
		{name: "default group: cut in the silence after a sentence", audibleOnly: false},
		{name: "audible-only group: cut only once a sentence plays", audibleOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := voicetest.New(t)
			synth := &recordSynth{block: make(chan struct{})}
			conv := mustConversation(orchestrator.NewConversation(h.Bus,
				orchestrator.NewVAD(h.Bus, &scriptedVAD{}),
				orchestrator.NewSTT(h.Bus, &recordingRecognizer{}),
				orchestrator.NewTTS(h.Bus, synth),
				orchestrator.WithReply(orchestrator.ReplyStrategy{Stream: func(context.Context, voiceevent.AddressRouted, func(orchestrator.Reply) error) error { return nil }}),
				orchestrator.WithBargeIn(orchestrator.Barge{Confirm: confirm, AudibleOnly: tc.audibleOnly}),
				orchestrator.WithDirectSpeech(voiceOf("bart", bartVoice())),
			))
			t.Cleanup(conv.Register(t.Context()))

			// A turn that holds the floor mid-synthesis until it is cut.
			h.Bus.Publish(voiceevent.SpeakRequested{At: time.Now(), TurnID: "Ts", Target: sayTarget("bart", "Bart"), Text: "A long line."})
			waitFor(t, func() bool { return len(synth.requests()) == 1 })
			synth.mu.Lock()
			turn := synth.ctxs[0]
			synth.mu.Unlock()

			h.Bus.Publish(voiceevent.FirstOpus{At: time.Now(), TurnID: "Ts"})
			h.Bus.Publish(voiceevent.PlaybackEnded{At: time.Now(), TurnID: "Ts"})
			h.Bus.Publish(voiceevent.VADSpeechStart{At: time.Now(), SpeakerID: "gm"})

			if !tc.audibleOnly {
				waitFor(t, func() bool { return turn.Err() != nil })
				return
			}
			select {
			case <-turn.Done():
				t.Fatal("the audible-only group cut a turn with nothing on the wire: Barge.AudibleOnly did not reach the BargeIn reactor")
			case <-time.After(4 * confirm):
			}
			h.Bus.Publish(voiceevent.FirstOpus{At: time.Now(), TurnID: "Ts"})
			waitFor(t, func() bool { return turn.Err() != nil })
		})
	}
}

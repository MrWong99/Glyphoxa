package agent_test

import (
	"context"
	"testing"

	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
)

// The speaker of a turn rides the context: WithSpeaker sets it and SpeakerFrom
// reads it back. A context nobody stamped, and one stamped with an unattributed
// speaker, both read as "".
func TestSpeakerContext(t *testing.T) {
	if got := agent.SpeakerFrom(context.Background()); got != "" {
		t.Errorf("SpeakerFrom of a bare context = %q, want \"\"", got)
	}
	ctx := agent.WithSpeaker(context.Background(), "190000000000000001")
	if got := agent.SpeakerFrom(ctx); got != "190000000000000001" {
		t.Errorf("SpeakerFrom = %q, want the stamped id", got)
	}
	// A later turn's stamp replaces an earlier one on the same chain.
	if got := agent.SpeakerFrom(agent.WithSpeaker(ctx, "")); got != "" {
		t.Errorf("SpeakerFrom after an unattributed stamp = %q, want \"\"", got)
	}
}

// A streaming turn hands its engine the Discord id of the speaker it answers,
// on the context, for both kinds of engine. The engine's messages are what
// they were: the id is not put into the prompt.
func TestReplyStream_StampsTheSpeakerOnTheEngineContext(t *testing.T) {
	for _, speaker := range []string{"190000000000000001", ""} {
		stream := &ctxCaptureStreamEngine{reply: "Aye."}
		batch := &ctxCaptureEngine{reply: "Aye."}
		for name, cfg := range map[string]agent.Config{
			"streaming engine":  {Engine: stream},
			"batch-only engine": {Engine: batch},
		} {
			cfg.Persona = agent.Persona{AgentID: "bart", Markdown: "You are Bart.", Voice: testVoice()}
			cfg.Synthesizer = stubSynth{}
			r := agent.NewReplier(cfg)
			err := r.ReplyStream()(t.Context(), routedFrom("bart", speaker, "Hello."), func(orchestrator.Reply) error { return nil })
			if err != nil {
				t.Fatalf("%s: ReplyStream: %v", name, err)
			}
		}
		for name, ctx := range map[string]context.Context{"streaming engine": stream.ctx, "batch-only engine": batch.ctx} {
			if ctx == nil {
				t.Fatalf("%s was never asked", name)
			}
			if got := agent.SpeakerFrom(ctx); got != speaker {
				t.Errorf("%s: speaker on the engine context = %q, want %q", name, got, speaker)
			}
		}
	}
}

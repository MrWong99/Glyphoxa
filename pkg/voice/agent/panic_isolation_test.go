package agent_test

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

type panickingStreamEngine struct{}

func (panickingStreamEngine) Generate(context.Context, []llm.Message) (string, error) {
	panic("generate exploded")
}

func (panickingStreamEngine) GenerateStream(context.Context, []llm.Message, func(string) error) (string, error) {
	panic("generate stream exploded")
}

type panickingMemory struct{}

func (panickingMemory) Recall(context.Context, string, string) agent.Memory {
	panic("memory recaller exploded")
}

type staticFacts struct{}

func (staticFacts) Facts(context.Context, string) []string {
	return []string{"some fact"}
}

type slowMemory struct {
	started  chan struct{}
	finished atomic.Bool
}

func (m *slowMemory) Recall(context.Context, string, string) agent.Memory {
	close(m.started)
	time.Sleep(30 * time.Millisecond)
	m.finished.Store(true)
	return agent.Memory{}
}

type panickingFacts struct {
	waitFor <-chan struct{}
}

func (f panickingFacts) Facts(context.Context, string) []string {
	<-f.waitFor
	panic("inline facts recaller exploded")
}

// TestAgentReplyStreamRecoversPanic verifies that a panic in the streaming
// generation goroutine of Replier.ReplyStream is recovered, metered, triggers
// OnPanic, and returns an error cleanly without deadlocking or leaking timers.
func TestAgentReplyStreamRecoversPanic(t *testing.T) {
	t.Parallel()

	var count atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = safego.WithScope(ctx, safego.Scope{
		Logger:     slog.New(slog.DiscardHandler),
		CountPanic: func(safego.Component) { count.Add(1) },
		OnPanic:    func(safego.Component, any, []byte) { cancel() },
	})

	rep := agent.NewReplier(agent.Config{
		Persona: agent.Persona{
			AgentID: "bart",
			Name:    "Bart",
			Voice:   tts.Voice{VoiceID: "v1"},
		},
		Engine:            panickingStreamEngine{},
		Synthesizer:       stubSynth{},
		SentenceIdleFlush: 5 * time.Millisecond,
	})

	_ = rep.ReplyStream()(ctx, voiceevent.AddressRouted{
		At:     time.Now(),
		TurnID: "turn-1",
		Text:   "Bart, hello",
		Target: voiceevent.AddressTarget{AgentID: "bart"},
	}, func(orchestrator.Reply) error { return nil })

	if count.Load() != 1 {
		t.Fatalf("panic count = %d, want 1", count.Load())
	}
	if ctx.Err() == nil {
		t.Fatal("ctx was not cancelled by OnPanic")
	}

	// Without a cancelling OnPanic, ReplyStream reports the panic via OnError.
	var count2 atomic.Int64
	var gotErr atomic.Value
	rep2 := agent.NewReplier(agent.Config{
		Persona: agent.Persona{
			AgentID: "bart",
			Name:    "Bart",
			Voice:   tts.Voice{VoiceID: "v1"},
		},
		Engine:      panickingStreamEngine{},
		Synthesizer: stubSynth{},
		OnError:     func(err error) { gotErr.Store(err) },
	})
	ctx2 := safego.WithScope(context.Background(), safego.Scope{
		Logger:     slog.New(slog.DiscardHandler),
		CountPanic: func(safego.Component) { count2.Add(1) },
	})
	_ = rep2.ReplyStream()(ctx2, voiceevent.AddressRouted{
		At:     time.Now(),
		TurnID: "turn-1b",
		Text:   "Bart, hello again",
		Target: voiceevent.AddressTarget{AgentID: "bart"},
	}, func(orchestrator.Reply) error { return nil })
	if gotErr.Load() == nil {
		t.Fatal("expected OnError to receive wrapped panic error when parent ctx stays live")
	}
	if count2.Load() != 1 {
		t.Fatalf("panic count2 = %d, want 1", count2.Load())
	}
}

// TestAgentGatherRecoversRecallerPanic verifies that a panic inside one of
// Replier.gather's parallel recaller goroutines is recovered, metered, and
// triggers OnPanic without hanging wg.Wait().
func TestAgentGatherRecoversRecallerPanic(t *testing.T) {
	t.Parallel()

	var count atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = safego.WithScope(ctx, safego.Scope{
		Logger:     slog.New(slog.DiscardHandler),
		CountPanic: func(safego.Component) { count.Add(1) },
		OnPanic:    func(safego.Component, any, []byte) { cancel() },
	})

	rep := agent.NewReplier(agent.Config{
		Persona: agent.Persona{
			AgentID: "bart",
			Name:    "Bart",
			Voice:   tts.Voice{VoiceID: "v1"},
		},
		Engine:      panickingStreamEngine{},
		Synthesizer: stubSynth{},
		Memory:      panickingMemory{},
		Facts:       staticFacts{},
	})

	_ = rep.ReplyStream()(ctx, voiceevent.AddressRouted{
		At:     time.Now(),
		TurnID: "turn-2",
		Text:   "Bart, remember?",
		Target: voiceevent.AddressTarget{AgentID: "bart"},
	}, func(orchestrator.Reply) error { return nil })

	if count.Load() < 1 {
		t.Fatalf("panic count = %d, want >= 1", count.Load())
	}
	if ctx.Err() == nil {
		t.Fatal("ctx was not cancelled by OnPanic")
	}
}

// TestAgentGatherJoinsSpawnedRecallerOnInlinePanic verifies that when the last
// recaller job (run inline on gather's caller goroutine) panics, defer wg.Wait()
// joins every spawned sibling recaller goroutine before gather unwinds (#828).
func TestAgentGatherJoinsSpawnedRecallerOnInlinePanic(t *testing.T) {
	t.Parallel()

	mem := &slowMemory{started: make(chan struct{})}
	rep := agent.NewReplier(agent.Config{
		Persona: agent.Persona{
			AgentID: "bart",
			Name:    "Bart",
			Voice:   tts.Voice{VoiceID: "v1"},
		},
		Engine:      panickingStreamEngine{},
		Synthesizer: stubSynth{},
		Memory:      mem,
		Facts:       panickingFacts{waitFor: mem.started},
	})

	ctx := safego.WithScope(context.Background(), safego.Scope{
		Logger:     slog.New(slog.DiscardHandler),
		CountPanic: func(safego.Component) {},
	})

	panicked := safego.Call(ctx, safego.ComponentAgent, func() {
		_ = rep.ReplyStream()(ctx, voiceevent.AddressRouted{
			At:     time.Now(),
			TurnID: "turn-inline-panic",
			Text:   "Bart, inline panic",
			Target: voiceevent.AddressTarget{AgentID: "bart"},
		}, func(orchestrator.Reply) error { return nil })
	})
	if !panicked {
		t.Fatal("expected inline recaller panic")
	}
	if !mem.finished.Load() {
		t.Fatal("spawned sibling recaller goroutine was not joined before gather unwound")
	}
}

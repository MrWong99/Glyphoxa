package orchestrator_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/stt"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/vad"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

type lockedLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type noopSynthesizer struct {
	mu    sync.Mutex
	texts []string
	panic bool
}

func (s *noopSynthesizer) Synthesize(_ context.Context, req tts.SynthesizeRequest) (<-chan tts.AudioChunk, error) {
	if s.panic {
		panic("synthesizer exploded")
	}
	s.mu.Lock()
	s.texts = append(s.texts, req.Sentence)
	s.mu.Unlock()
	ch := make(chan tts.AudioChunk, 1)
	ch <- tts.AudioChunk{PCM: []byte{1, 2, 3, 4}, SampleRate: 24000, Channels: 1}
	close(ch)
	return ch, nil
}

func (s *noopSynthesizer) AudioMarkupPrompt(tts.Voice) string { return "" }

func (s *noopSynthesizer) spoken() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.texts...)
}

type panickingRecognizer struct{}

func (panickingRecognizer) Transcribe(context.Context, []audio.Frame) (stt.Transcript, error) {
	panic("stt recognizer exploded")
}

// TestOrchestratorTurnPanic_IsolatedFromSiblingConversation verifies that a
// panic inside one Conversation's per-turn Replier goroutine is recovered,
// logged at ERROR with a stack trace, metered, publishes TurnEnded and releases
// the floor, triggers ONLY that conversation's OnPanic teardown, and leaves a
// concurrent sibling Conversation completely unaffected.
func TestOrchestratorTurnPanic_IsolatedFromSiblingConversation(t *testing.T) {
	t.Parallel()

	var logBufA lockedLogBuf
	loggerA := slog.New(slog.NewTextHandler(&logBufA, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var panicCountA, panicCountB atomic.Int64
	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	ctxA = safego.WithScope(ctxA, safego.Scope{
		Logger:     loggerA,
		CountPanic: func(safego.Component) { panicCountA.Add(1) },
		OnPanic:    func(safego.Component, any, []byte) { cancelA() },
		Attrs:      []slog.Attr{slog.String("voice_session", "sess-A")},
	})

	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	ctxB = safego.WithScope(ctxB, safego.Scope{
		Logger:     slog.New(slog.DiscardHandler),
		CountPanic: func(safego.Component) { panicCountB.Add(1) },
		OnPanic:    func(safego.Component, any, []byte) { cancelB() },
		Attrs:      []slog.Attr{slog.String("voice_session", "sess-B")},
	})

	busA := voiceevent.NewBus()
	busB := voiceevent.NewBus()

	synthA := &noopSynthesizer{}
	synthB := &noopSynthesizer{}

	convA, err := orchestrator.NewConversation(
		busA,
		orchestrator.NewVAD(busA, &scriptedVAD{}),
		orchestrator.NewSTT(busA, &recordingRecognizer{}),
		orchestrator.NewTTS(busA, synthA),
		orchestrator.WithReply(orchestrator.ReplyStrategy{
			Whole: func(context.Context, voiceevent.AddressRouted) []orchestrator.Reply {
				panic("turn reply exploded")
			},
		}),
		orchestrator.WithBargeIn(orchestrator.Barge{}),
	)
	if err != nil {
		t.Fatalf("NewConversation A: %v", err)
	}

	convB, err := orchestrator.NewConversation(
		busB,
		orchestrator.NewVAD(busB, &scriptedVAD{}),
		orchestrator.NewSTT(busB, &recordingRecognizer{}),
		orchestrator.NewTTS(busB, synthB),
		orchestrator.WithReply(orchestrator.ReplyStrategy{
			Whole: func(context.Context, voiceevent.AddressRouted) []orchestrator.Reply {
				return []orchestrator.Reply{{Sentence: "Sibling still speaks.", Voice: tts.Voice{VoiceID: "vB"}}}
			},
		}),
		orchestrator.WithBargeIn(orchestrator.Barge{}),
	)
	if err != nil {
		t.Fatalf("NewConversation B: %v", err)
	}

	turnEndedA := make(chan voiceevent.TurnEnded, 1)
	turnEndedB := make(chan voiceevent.TurnEnded, 1)
	unsubEndA := voiceevent.On(busA, func(e voiceevent.TurnEnded) { turnEndedA <- e })
	defer unsubEndA()
	unsubEndB := voiceevent.On(busB, func(e voiceevent.TurnEnded) { turnEndedB <- e })
	defer unsubEndB()

	unsubA := convA.Register(ctxA)
	defer unsubA()
	unsubB := convB.Register(ctxB)
	defer unsubB()

	// Trigger the panicking turn on A.
	busA.Publish(voiceevent.AddressRouted{
		At:     time.Now(),
		TurnID: "turn-A",
		Text:   "Bart, panic now",
		Target: voiceevent.AddressTarget{AgentID: "bart"},
	})

	select {
	case <-ctxA.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("conversation A ctx was not cancelled by OnPanic")
	}

	select {
	case ev := <-turnEndedA:
		if ev.TurnID != "turn-A" {
			t.Errorf("TurnEnded TurnID = %q, want turn-A", ev.TurnID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TurnEnded was not published after panicking turn")
	}

	if panicCountA.Load() != 1 {
		t.Fatalf("panicCountA = %d, want 1", panicCountA.Load())
	}
	logsA := logBufA.String()
	for _, want := range []string{"level=ERROR", "turn reply exploded", "component=orchestrator", "voice_session=sess-A", "goroutine "} {
		if !strings.Contains(logsA, want) {
			t.Errorf("ERROR log missing %q:\n%s", want, logsA)
		}
	}

	// Sibling conversation B must be completely unaffected and deliver its reply.
	if ctxB.Err() != nil {
		t.Fatalf("sibling conversation B ctx cancelled: %v", ctxB.Err())
	}
	busB.Publish(voiceevent.AddressRouted{
		At:     time.Now(),
		TurnID: "turn-B",
		Text:   "Greta, hello",
		Target: voiceevent.AddressTarget{AgentID: "greta"},
	})

	select {
	case ev := <-turnEndedB:
		if ev.TurnID != "turn-B" || ev.Reason != voiceevent.TurnEndCompleted {
			t.Errorf("sibling TurnEnded = %+v, want turn-B completed", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sibling turn did not complete")
	}
	if panicCountB.Load() != 0 {
		t.Fatalf("panicCountB = %d, want 0", panicCountB.Load())
	}
	if spoken := synthB.spoken(); len(spoken) != 1 || spoken[0] != "Sibling still speaks." {
		t.Fatalf("sibling spoken = %v, want [Sibling still speaks.]", spoken)
	}
}

// TestOrchestratorSegmenterWorkerPanic_DoesNotDeadlockFlush verifies that a
// panic inside the Segmenter's serial transcription worker is recovered,
// metered, triggers OnPanic, and still marks the job done so Flush() and
// teardown return without deadlocking.
func TestOrchestratorSegmenterWorkerPanic_DoesNotDeadlockFlush(t *testing.T) {
	t.Parallel()

	var count atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = safego.WithScope(ctx, safego.Scope{
		Logger:     slog.New(slog.DiscardHandler),
		CountPanic: func(safego.Component) { count.Add(1) },
		OnPanic:    func(safego.Component, any, []byte) { cancel() },
	})

	bus := voiceevent.NewBus()
	vadStage := orchestrator.NewVAD(bus, &scriptedVAD{events: []vad.VADEventType{
		vad.VADSpeechStart,
		vad.VADSpeechEnd,
	}})
	sttStage := orchestrator.NewSTT(bus, panickingRecognizer{})
	seg := orchestrator.NewSegmenter(vadStage, sttStage)

	unbind := seg.Bind(ctx, bus)
	if err := seg.Process(segFrame(t)); err != nil {
		t.Fatalf("Process 1: %v", err)
	}
	if err := seg.Process(segFrame(t)); err != nil {
		t.Fatalf("Process 2: %v", err)
	}

	// Flush must return promptly even though Transcribe panicked.
	flushDone := make(chan error, 1)
	go func() { flushDone <- seg.Flush() }()
	select {
	case err := <-flushDone:
		if err != nil {
			t.Fatalf("Flush: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Segmenter.Flush deadlocked after worker panic")
	}
	unbind()

	if count.Load() != 1 {
		t.Fatalf("panic count = %d, want 1", count.Load())
	}
	if ctx.Err() == nil {
		t.Fatal("ctx was not cancelled by OnPanic")
	}
}

// TestOrchestratorDirectSpeechAndClipReplayPanic_RecoveredAndReleasesFloor
// verifies panics in DirectSpeech and ClipReplay per-turn goroutines are
// recovered, metered, trigger OnPanic, and still publish TurnEnded.
func TestOrchestratorDirectSpeechAndClipReplayPanic_RecoveredAndReleasesFloor(t *testing.T) {
	t.Parallel()

	t.Run("DirectSpeech", func(t *testing.T) {
		var count atomic.Int64
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ctx = safego.WithScope(ctx, safego.Scope{
			Logger:     slog.New(slog.DiscardHandler),
			CountPanic: func(safego.Component) { count.Add(1) },
			OnPanic:    func(safego.Component, any, []byte) { cancel() },
		})

		bus := voiceevent.NewBus()
		conv, err := orchestrator.NewConversation(
			bus,
			orchestrator.NewVAD(bus, &scriptedVAD{}),
			orchestrator.NewSTT(bus, &recordingRecognizer{}),
			orchestrator.NewTTS(bus, &noopSynthesizer{panic: true}),
			orchestrator.WithReply(orchestrator.ReplyStrategy{
				Whole: func(context.Context, voiceevent.AddressRouted) []orchestrator.Reply { return nil },
			}),
			orchestrator.WithBargeIn(orchestrator.Barge{}),
			orchestrator.WithDirectSpeech(func(string) (tts.Voice, bool) { return tts.Voice{VoiceID: "v1"}, true }),
		)
		if err != nil {
			t.Fatalf("NewConversation: %v", err)
		}

		ended := make(chan voiceevent.TurnEnded, 1)
		unsubEnd := voiceevent.On(bus, func(e voiceevent.TurnEnded) { ended <- e })
		defer unsubEnd()
		unsub := conv.Register(ctx)
		defer unsub()

		bus.Publish(voiceevent.SpeakRequested{
			At:     time.Now(),
			TurnID: "say-1",
			Text:   "hello",
			Target: voiceevent.AddressTarget{AgentID: "bart"},
		})

		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("ctx not cancelled on DirectSpeech panic")
		}
		select {
		case ev := <-ended:
			if ev.TurnID != "say-1" {
				t.Errorf("TurnEnded = %+v, want say-1", ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("TurnEnded not published on DirectSpeech panic")
		}
		if count.Load() != 1 {
			t.Fatalf("count = %d, want 1", count.Load())
		}
	})

	t.Run("ClipReplay", func(t *testing.T) {
		var count atomic.Int64
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ctx = safego.WithScope(ctx, safego.Scope{
			Logger:     slog.New(slog.DiscardHandler),
			CountPanic: func(safego.Component) { count.Add(1) },
			OnPanic:    func(safego.Component, any, []byte) { cancel() },
		})

		bus := voiceevent.NewBus()
		conv, err := orchestrator.NewConversation(
			bus,
			orchestrator.NewVAD(bus, &scriptedVAD{}),
			orchestrator.NewSTT(bus, &recordingRecognizer{}),
			orchestrator.NewTTS(bus, &noopSynthesizer{}),
			orchestrator.WithReply(orchestrator.ReplyStrategy{
				Whole: func(context.Context, voiceevent.AddressRouted) []orchestrator.Reply { return nil },
			}),
			orchestrator.WithBargeIn(orchestrator.Barge{}),
			orchestrator.WithClipReplay(
				func(context.Context, string) ([]tts.AudioChunk, error) {
					panic("clip loader exploded")
				},
				func(context.Context, <-chan tts.AudioChunk) {},
			),
		)
		if err != nil {
			t.Fatalf("NewConversation: %v", err)
		}

		ended := make(chan voiceevent.TurnEnded, 1)
		unsubEnd := voiceevent.On(bus, func(e voiceevent.TurnEnded) { ended <- e })
		defer unsubEnd()
		unsub := conv.Register(ctx)
		defer unsub()

		bus.Publish(voiceevent.ReplayRequested{
			At:      time.Now(),
			TurnID:  "replay-1",
			ClipKey: "clips/test.wav",
		})

		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("ctx not cancelled on ClipReplay panic")
		}
		select {
		case ev := <-ended:
			if ev.TurnID != "replay-1" {
				t.Errorf("TurnEnded = %+v, want replay-1", ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("TurnEnded not published on ClipReplay panic")
		}
		if count.Load() != 1 {
			t.Fatalf("count = %d, want 1", count.Load())
		}
	})
}

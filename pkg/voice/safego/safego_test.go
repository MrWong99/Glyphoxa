package safego_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestGoRecoversLogsMetersAndTearsDown(t *testing.T) {
	t.Parallel()

	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var counted atomic.Int64
	var gotComp atomic.Value
	onPanicDone := make(chan struct{})
	var gotVal atomic.Value
	var gotStack atomic.Value

	ctx := safego.WithScope(context.Background(), safego.Scope{
		Logger: logger,
		CountPanic: func(c safego.Component) {
			counted.Add(1)
			gotComp.Store(c)
		},
		OnPanic: func(_ safego.Component, val any, stack []byte) {
			gotVal.Store(val)
			gotStack.Store(string(stack))
			close(onPanicDone)
		},
		Attrs: []slog.Attr{slog.String("voice_session", "sess-123")},
	})

	safego.Go(ctx, safego.ComponentOrchestrator, func() {
		panic("boom in turn")
	})

	select {
	case <-onPanicDone:
	case <-time.After(2 * time.Second):
		t.Fatal("OnPanic was not invoked")
	}

	if counted.Load() != 1 {
		t.Fatalf("counted = %d, want 1", counted.Load())
	}
	if gotComp.Load() != safego.ComponentOrchestrator {
		t.Fatalf("component = %v, want %q", gotComp.Load(), safego.ComponentOrchestrator)
	}
	if gotVal.Load() != "boom in turn" {
		t.Fatalf("panic val = %v, want %q", gotVal.Load(), "boom in turn")
	}
	stack, _ := gotStack.Load().(string)
	if !strings.Contains(stack, "goroutine ") {
		t.Fatalf("stack trace missing goroutine header: %q", stack)
	}

	logs := logBuf.String()
	for _, want := range []string{"level=ERROR", "boom in turn", "component=orchestrator", "voice_session=sess-123", "stack="} {
		if !strings.Contains(logs, want) {
			t.Errorf("ERROR log missing %q:\n%s", want, logs)
		}
	}
}

func TestGoWaitHappensBefore(t *testing.T) {
	t.Parallel()

	var count int
	var tornDown bool
	ctx := safego.WithScope(context.Background(), safego.Scope{
		Logger: slog.New(slog.DiscardHandler),
		CountPanic: func(safego.Component) {
			count++
		},
		OnPanic: func(safego.Component, any, []byte) {
			tornDown = true
		},
	})

	var wg sync.WaitGroup
	safego.GoWait(ctx, &wg, safego.ComponentAgent, func() {
		panic("agent panic")
	})
	wg.Wait()

	// Unsynchronized reads here prove GoWait's recovery happens-before wg.Wait() under -race.
	if count != 1 || !tornDown {
		t.Fatalf("after wg.Wait(): count=%d tornDown=%v, want 1/true", count, tornDown)
	}
}

func TestCallReturnsPanicked(t *testing.T) {
	t.Parallel()

	var count atomic.Int64
	ctx := safego.WithScope(context.Background(), safego.Scope{
		Logger:     slog.New(slog.DiscardHandler),
		CountPanic: func(safego.Component) { count.Add(1) },
	})

	if safego.Call(ctx, safego.ComponentSession, func() {}) {
		t.Fatal("Call returned true for non-panicking func")
	}
	if !safego.Call(ctx, safego.ComponentSession, func() { panic("sync boom") }) {
		t.Fatal("Call returned false for panicking func")
	}
	if count.Load() != 1 {
		t.Fatalf("count = %d, want 1", count.Load())
	}
}

func TestRecordPanicOnlySkipsOnPanic(t *testing.T) {
	t.Parallel()

	var count atomic.Int64
	var onPanicCalled atomic.Bool
	ctx := safego.WithScope(context.Background(), safego.Scope{
		Logger:     slog.New(slog.DiscardHandler),
		CountPanic: func(safego.Component) { count.Add(1) },
		OnPanic:    func(safego.Component, any, []byte) { onPanicCalled.Store(true) },
	})

	safego.RecordPanicOnly(ctx, safego.ComponentOrchestrator, "lane factory boom")

	if count.Load() != 1 {
		t.Fatalf("count = %d, want 1", count.Load())
	}
	if onPanicCalled.Load() {
		t.Fatal("RecordPanicOnly must not invoke OnPanic")
	}
}

func TestWithFallbackOnPanicPreservesParent(t *testing.T) {
	t.Parallel()

	var parentCalled, fallbackCalled atomic.Bool
	parentCtx := safego.WithScope(context.Background(), safego.Scope{
		Logger:     slog.New(slog.DiscardHandler),
		CountPanic: func(safego.Component) {},
		OnPanic:    func(safego.Component, any, []byte) { parentCalled.Store(true) },
	})

	childCtx := safego.WithFallbackOnPanic(parentCtx, nil, nil, func(safego.Component, any, []byte) {
		fallbackCalled.Store(true)
	}, slog.String("guild", "g1"))

	safego.Call(childCtx, safego.ComponentWireNPC, func() { panic("child boom") })

	if !parentCalled.Load() {
		t.Fatal("parent OnPanic was not invoked")
	}
	if fallbackCalled.Load() {
		t.Fatal("fallback OnPanic must not override parent OnPanic")
	}

	// Without a parent OnPanic, fallback is used.
	standaloneCtx := safego.WithFallbackOnPanic(context.Background(), slog.New(slog.DiscardHandler), func(safego.Component) {}, func(safego.Component, any, []byte) {
		fallbackCalled.Store(true)
	})
	safego.Call(standaloneCtx, safego.ComponentWireNPC, func() { panic("standalone boom") })
	if !fallbackCalled.Load() {
		t.Fatal("fallback OnPanic was not invoked when parent had none")
	}
}

func TestPanickingOnPanicCallbackDoesNotEscape(t *testing.T) {
	t.Parallel()

	var logBuf syncBuffer
	ctx := safego.WithScope(context.Background(), safego.Scope{
		Logger:     slog.New(slog.NewTextHandler(&logBuf, nil)),
		CountPanic: func(safego.Component) {},
		OnPanic:    func(safego.Component, any, []byte) { panic("callback boom") },
	})

	var wg sync.WaitGroup
	safego.GoWait(ctx, &wg, safego.ComponentSession, func() {
		panic("original boom")
	})
	wg.Wait()

	if !strings.Contains(logBuf.String(), "callback boom") {
		t.Fatalf("expected teardown callback panic to be logged:\n%s", logBuf.String())
	}
}

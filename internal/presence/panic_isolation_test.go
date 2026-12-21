package presence

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRegistryDispatchRecoversPanicAndRepliesEphemeral(t *testing.T) {
	var logBuf lockedBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	reg := NewRegistry(NewGate(gmIn(tenantA, operatorID), fakeTenants{testGuild: tenantA}), logger)
	reg.Register(Command{
		Path:   "boom",
		GMOnly: true,
		Handle: func(context.Context, *Interaction) error {
			panic("slash handler exploded")
		},
	})

	var counted atomic.Int64
	base := safego.WithScope(context.Background(), safego.Scope{
		Logger:     logger,
		CountPanic: func(safego.Component) { counted.Add(1) },
	})

	resp := &fakeResponder{}
	reg.dispatch(base, "boom", &Interaction{
		guildID: testGuild,
		userID:  operatorID,
		resp:    resp,
	})

	if counted.Load() != 1 {
		t.Fatalf("panic counter = %d, want 1", counted.Load())
	}
	if len(resp.replies) != 1 || !resp.replies[0].ephemeral {
		t.Fatalf("replies = %+v, want 1 ephemeral fallback reply", resp.replies)
	}
	logs := logBuf.String()
	for _, want := range []string{"level=ERROR", "slash handler exploded", "component=presence", "command=boom", "stack="} {
		if !strings.Contains(logs, want) {
			t.Errorf("ERROR log missing %q:\n%s", want, logs)
		}
	}
}

func TestRegistryAutocompleteRecoversPanic(t *testing.T) {
	var logBuf lockedBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	reg := NewRegistry(NewGate(gmIn(tenantA, operatorID), fakeTenants{testGuild: tenantA}), logger)
	reg.Register(Command{
		Path:   "boomac",
		GMOnly: true,
		Handle: func(context.Context, *Interaction) error { return nil },
		Autocomplete: func(context.Context, *Autocomplete) ([]discord.AutocompleteChoice, error) {
			panic("autocomplete exploded")
		},
	})

	var counted atomic.Int64
	base := safego.WithScope(context.Background(), safego.Scope{
		Logger:     logger,
		CountPanic: func(safego.Component) { counted.Add(1) },
	})

	resp := &recordingAutoResponder{}
	reg.handleAutocomplete(base, "boomac", &Autocomplete{guildID: testGuild, userID: operatorID}, resp)

	if counted.Load() != 1 {
		t.Fatalf("panic counter = %d, want 1", counted.Load())
	}
	if !resp.called.Load() {
		t.Fatal("autocomplete responder was not sent an empty fallback result after panic")
	}
	if !strings.Contains(logBuf.String(), "autocomplete exploded") {
		t.Fatalf("ERROR log missing panic message:\n%s", logBuf.String())
	}
}

type recordingAutoResponder struct {
	called atomic.Bool
}

func (r *recordingAutoResponder) result(choices []discord.AutocompleteChoice) error {
	if choices != nil && len(choices) == 0 {
		r.called.Store(true)
	}
	return nil
}

func TestRegistryHandleComponentRecoversPanicAndRunsNextHandler(t *testing.T) {
	var logBuf lockedBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	reg := NewRegistry(NewGate(gmIn(tenantA, operatorID), fakeTenants{testGuild: tenantA}), logger)
	var secondCalled atomic.Bool
	reg.RegisterComponentHandler(func(*events.ComponentInteractionCreate) {
		panic("component handler exploded")
	})
	reg.RegisterComponentHandler(func(*events.ComponentInteractionCreate) {
		secondCalled.Store(true)
	})

	reg.HandleComponent(&events.ComponentInteractionCreate{})

	if !secondCalled.Load() {
		t.Fatal("second component handler did not run after first panicked")
	}
	if !strings.Contains(logBuf.String(), "component handler exploded") {
		t.Fatalf("ERROR log missing panic message:\n%s", logBuf.String())
	}
}

func TestClientsCloseBoundedRecoversPanicAndMeters(t *testing.T) {
	var logBuf lockedBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rec := observe.NewPrometheusRecorder()

	clients := NewClients(nil, nil, NewRegistry(NewGate(gmIn(uuid.New(), "op"), fakeTenants{}), logger), "", logger)
	clients.SetVoiceMetrics(rec)
	clients.closeClient = func(*bot.Client) {
		panic("closeClient exploded")
	}

	// Must return promptly without crashing the process.
	clients.closeBounded(&bot.Client{})

	if !strings.Contains(logBuf.String(), "closeClient exploded") {
		t.Fatalf("ERROR log missing panic message:\n%s", logBuf.String())
	}

	srv := httptest.NewServer(rec.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /metrics: %v", err)
	}
	if want := `glyphoxa_voice_panics_total{component="presence"} 1`; !strings.Contains(string(body), want) {
		t.Fatalf("metrics scrape missing %q", want)
	}
}

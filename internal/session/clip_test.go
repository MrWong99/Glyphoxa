package session_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/tape"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
)

type recordingHighlighter struct {
	mu       sync.Mutex
	triggers []highlight.Trigger
}

func (r *recordingHighlighter) Begin(_, _, _ uuid.UUID) highlight.Sink {
	return r
}

func (r *recordingHighlighter) Finalize(context.Context, uuid.UUID) error {
	return nil
}

func (r *recordingHighlighter) HandleTrigger(t highlight.Trigger) {
	r.mu.Lock()
	r.triggers = append(r.triggers, t)
	r.mu.Unlock()
}

func (r *recordingHighlighter) all() []highlight.Trigger {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]highlight.Trigger(nil), r.triggers...)
}

func TestManagerClipHighlight_HappyPathAndRefusals(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	hl := &recordingHighlighter{}

	tp := tape.New(tape.Window, []string{"player-1"}, nil)
	t.Cleanup(tp.Close)
	hlState := highlight.NewSessionState()
	bound := make(chan struct{})

	runner := func(rctx context.Context, cfg wirenpc.Config) error {
		if cfg.BindTape != nil {
			cfg.BindTape(tp, hlState)
			defer cfg.BindTape(nil, nil)
		}
		close(bound)
		<-rctx.Done()
		return nil
	}

	mgr := session.NewManager(store, runner, wirenpc.Config{Token: "test-token"}, nil,
		slog.New(slog.DiscardHandler), true, session.Deps{Highlights: hl})
	t.Cleanup(mgr.Shutdown)

	// No active session -> ErrNoActiveSession.
	if _, err := mgr.ClipHighlight(ctx, uuid.New(), 30); !errors.Is(err, session.ErrNoActiveSession) {
		t.Fatalf("ClipHighlight idle = %v, want ErrNoActiveSession", err)
	}

	tenantID, campaignID := uuid.New(), uuid.New()
	if _, err := mgr.Start(ctx, tenantID, campaignID, ""); err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-bound

	// Tape armed, but no consented audio buffered yet -> ErrNoConsentedAudio.
	if _, err := mgr.ClipHighlight(ctx, tenantID, 30); !errors.Is(err, session.ErrNoConsentedAudio) {
		t.Fatalf("ClipHighlight empty tape = %v, want ErrNoConsentedAudio", err)
	}

	// Add consented audio + resolved line, then clip with default duration (0 -> 45s).
	now := time.Now()
	tp.AppendInbound("player-1", []byte{0xAA, 0xBB}, now.Add(-5*time.Second))
	hlState.AddLine(now.Add(-5*time.Second), "player-1", "Lyra", "I throw the grapple hook!")

	res, err := mgr.ClipHighlight(ctx, tenantID, 0)
	if err != nil {
		t.Fatalf("ClipHighlight: %v", err)
	}
	if res.Seconds != highlight.DefaultClipSeconds {
		t.Errorf("seconds = %d, want %d", res.Seconds, highlight.DefaultClipSeconds)
	}
	trigs := hl.all()
	if len(trigs) != 1 {
		t.Fatalf("triggers = %d, want 1", len(trigs))
	}
	if trigs[0].Score != highlight.ManualClipScore || trigs[0].Reason != highlight.ManualClipReason {
		t.Errorf("trigger score/reason = (%v, %q), want (%v, %q)", trigs[0].Score, trigs[0].Reason, highlight.ManualClipScore, highlight.ManualClipReason)
	}
	if len(trigs[0].SpeakerIDs) != 1 || trigs[0].SpeakerIDs[0] != "player-1" {
		t.Errorf("trigger SpeakerIDs = %v, want [player-1]", trigs[0].SpeakerIDs)
	}
	if !trigs[0].Snapshot.HasAudio() {
		t.Error("trigger Snapshot has no audio")
	}
}

func TestManagerClipHighlight_TapeDisabled(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	mgr := session.NewManager(store, reRunnableRunner, wirenpc.Config{Token: "test-token"}, nil,
		slog.New(slog.DiscardHandler), true, session.Deps{})
	t.Cleanup(mgr.Shutdown)

	tenantID, _ := startMuteSession(t, mgr)
	if _, err := mgr.ClipHighlight(ctx, tenantID, 45); !errors.Is(err, session.ErrTapeDisabled) {
		t.Fatalf("ClipHighlight unarmed = %v, want ErrTapeDisabled", err)
	}
}

func TestControlFailCode_ClipErrorsRoundTrip(t *testing.T) {
	for _, want := range []error{session.ErrTapeDisabled, session.ErrNoConsentedAudio} {
		encoded := session.EncodeControlFailure(want)
		got, ok := session.DecodeControlFailure(encoded)
		if !ok || !errors.Is(got, want) {
			t.Errorf("round-trip %v via %q -> (%v, %v)", want, encoded, got, ok)
		}
	}
}

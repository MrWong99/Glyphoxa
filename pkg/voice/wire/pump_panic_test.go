package wire

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	gxvoice "github.com/MrWong99/Glyphoxa/pkg/voice"
	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
)

type panickingCodec struct{}

func (panickingCodec) DecodeInbound(gxvoice.Frame) ([]audio.Frame, error) { return nil, nil }
func (panickingCodec) PlaybackSource(<-chan tts.AudioChunk) (gxvoice.Source, error) {
	panic("codec PlaybackSource exploded")
}

type noopPlayer struct{}

func (noopPlayer) Play(context.Context, gxvoice.Source) (playback, error) { return nil, nil }

// TestPlaybackPumpRecoversPanicAndDrains verifies that a panic inside the
// PlaybackPump's worker goroutine is recovered, metered, triggers OnPanic,
// reports playback failure, drains chunks, and lets Close() exit cleanly.
func TestPlaybackPumpRecoversPanicAndDrains(t *testing.T) {
	t.Parallel()

	var count atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = safego.WithScope(ctx, safego.Scope{
		Logger:     slog.New(slog.DiscardHandler),
		CountPanic: func(safego.Component) { count.Add(1) },
		OnPanic:    func(safego.Component, any, []byte) { cancel() },
	})

	pump := newPump(noopPlayer{}, panickingCodec{}, nil, nil, WithPumpContext(ctx))

	chunks := make(chan tts.AudioChunk, 1)
	chunks <- tts.AudioChunk{PCM: []byte{1, 2}, SampleRate: 24000, Channels: 1}
	close(chunks)

	reported := make(chan error, 1)
	pump.handleSentenceWithResult(ctx, chunks, func(err error) { reported <- err })

	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("OnPanic was not triggered by PlaybackPump worker panic")
	}
	select {
	case err := <-reported:
		if err == nil {
			t.Fatal("expected non-nil error reported after playback panic")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("job.finish was not called after playback panic")
	}

	closeDone := make(chan struct{})
	go func() {
		pump.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("PlaybackPump.Close deadlocked after worker panic")
	}

	if count.Load() != 1 {
		t.Fatalf("panic count = %d, want 1", count.Load())
	}
}

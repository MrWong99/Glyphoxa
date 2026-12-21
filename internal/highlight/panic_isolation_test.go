package highlight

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
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/tape"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

type panicLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *panicLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *panicLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type panickingLLM struct{}

func (panickingLLM) Complete(context.Context, llm.Request) (<-chan llm.StreamEvent, error) {
	panic("highlight classifier exploded")
}

type panickingSink struct {
	called chan struct{}
}

func (s panickingSink) HandleTrigger(Trigger) {
	close(s.called)
	panic("highlight sink exploded")
}

type panickingBlobStore struct {
	blob.Store
	panicked atomic.Bool
}

func (b *panickingBlobStore) Put(ctx context.Context, key, contentType string, r io.Reader, size int64) error {
	if b.panicked.CompareAndSwap(false, true) {
		panic("blob put exploded")
	}
	return b.Store.Put(ctx, key, contentType, r, size)
}

func scrapeHighlightMetrics(t *testing.T, rec *observe.PrometheusRecorder) string {
	t.Helper()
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
	return string(body)
}

func TestDetectorWorkerAndScheduleCutPanicRecovered(t *testing.T) {
	t.Parallel()

	t.Run("worker", func(t *testing.T) {
		var logBuf panicLogBuf
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		rec := observe.NewPrometheusRecorder()
		bus := voiceevent.NewBus()

		d := newDetector(panickingLLM{}, "test-model", nil, nil, nil, rec, logger, Config{
			ClassifyEvery:  1,
			ConfirmWindows: 1,
		})
		handled := make(chan struct{}, 2)
		d.handled = handled
		d.start(bus)

		bus.Publish(voiceevent.STTFinal{At: time.Now(), SpeakerID: "u1", Text: "Natural twenty!"})
		select {
		case <-handled:
		case <-time.After(2 * time.Second):
			t.Fatal("detector worker did not process final")
		}

		closeDone := make(chan struct{})
		go func() {
			d.Close()
			close(closeDone)
		}()
		select {
		case <-closeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Detector.Close deadlocked after worker panic")
		}

		if want := `glyphoxa_voice_panics_total{component="wirenpc"} 1`; !strings.Contains(scrapeHighlightMetrics(t, rec), want) {
			t.Fatalf("metrics scrape missing %q", want)
		}
		if !strings.Contains(logBuf.String(), "highlight classifier exploded") {
			t.Fatalf("ERROR log missing panic value:\n%s", logBuf.String())
		}
	})

	t.Run("scheduleCut", func(t *testing.T) {
		var logBuf panicLogBuf
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		rec := observe.NewPrometheusRecorder()
		bus := voiceevent.NewBus()
		sink := panickingSink{called: make(chan struct{})}

		d := newDetector(panickingLLM{}, "test-model", func(from, to time.Time) tape.Snapshot {
			return tape.Snapshot{From: from, To: to}
		}, sink, nil, rec, logger, Config{Tail: time.Millisecond})
		d.start(bus)

		now := time.Now()
		d.scheduleCut(now.Add(-time.Second), now, Trigger{From: now.Add(-time.Second), To: now})

		select {
		case <-sink.called:
		case <-time.After(2 * time.Second):
			t.Fatal("scheduleCut did not reach sink")
		}

		closeDone := make(chan struct{})
		go func() {
			d.Close()
			close(closeDone)
		}()
		select {
		case <-closeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Detector.Close deadlocked after scheduleCut panic")
		}

		if want := `glyphoxa_voice_panics_total{component="wirenpc"} 1`; !strings.Contains(scrapeHighlightMetrics(t, rec), want) {
			t.Fatalf("metrics scrape missing %q", want)
		}
		if !strings.Contains(logBuf.String(), "highlight sink exploded") {
			t.Fatalf("ERROR log missing panic value:\n%s", logBuf.String())
		}
	})
}

func TestSaverWorkerPanicRecoveredAndFinalizeCompletes(t *testing.T) {
	t.Parallel()

	var logBuf panicLogBuf
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rec := observe.NewPrometheusRecorder()
	store := &fakeHighlightStore{}
	enq := &fakeEnqueuer{}
	blobs := &panickingBlobStore{Store: newFakeBlobs()}

	s := NewSaver(store, blobs, enq, rec, logger)
	vsID, campID, tenantID := uuid.New(), uuid.New(), uuid.New()
	sink := s.Begin(vsID, campID, tenantID)

	now := time.Now()
	snap := tape.Snapshot{From: now.Add(-time.Second), To: now}
	// First trigger panics in blob.Put; second trigger must still drain and persist.
	sink.HandleTrigger(Trigger{From: snap.From, To: snap.To, Score: 9.0, Snapshot: snap})
	sink.HandleTrigger(Trigger{From: snap.From, To: snap.To, Score: 9.5, Snapshot: snap})

	finCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.Finalize(finCtx, vsID); err != nil {
		t.Fatalf("Saver.Finalize: %v", err)
	}

	if want := `glyphoxa_voice_panics_total{component="session"} 1`; !strings.Contains(scrapeHighlightMetrics(t, rec), want) {
		t.Fatalf("metrics scrape missing %q", want)
	}
	if !strings.Contains(logBuf.String(), "blob put exploded") {
		t.Fatalf("ERROR log missing panic value:\n%s", logBuf.String())
	}
	if got := len(store.created); got != 1 {
		t.Fatalf("persisted highlights after recovered panic = %d, want 1", got)
	}
}

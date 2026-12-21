package tape

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestTapeRunPanicRecoveredAndCloseUnblocks verifies that a panic inside the
// Tape owner goroutine is recovered, logged at ERROR with a stack trace, and
// closes done so Snapshot() and Close() return without deadlocking (#828).
func TestTapeRunPanicRecoveredAndCloseUnblocks(t *testing.T) {
	var logBuf lockedBuf
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	tp := newTape(Window, []string{"alice"}, logger, func() time.Time {
		panic("tape clock exploded")
	}, time.Hour)

	// Trigger prune() on the owner goroutine via Snapshot().
	snapDone := make(chan Snapshot, 1)
	go func() {
		snapDone <- tp.Snapshot(base, base.Add(time.Second))
	}()
	select {
	case <-snapDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Tape.Snapshot deadlocked after owner panic")
	}

	closeDone := make(chan struct{})
	go func() {
		tp.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Tape.Close deadlocked after owner panic")
	}

	logs := logBuf.String()
	for _, want := range []string{"level=ERROR", "tape clock exploded", "component=wirenpc", "goroutine "} {
		if !strings.Contains(logs, want) {
			t.Errorf("ERROR log missing %q:\n%s", want, logs)
		}
	}
}

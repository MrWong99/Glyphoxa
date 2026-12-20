package audit_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/audit"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Targets copies identifiers only — never the payload around them.
func TestTargets_IdentifiersOnly(t *testing.T) {
	t.Parallel()
	got := audit.Targets(&managementv1.UpdateBoardRequest{
		Id:      "board-1",
		Name:    "Secret plot twists",
		NodeIds: []string{"n1", "n2"},
	})
	want := map[string]string{"id": "board-1", "node_ids": "n1,n2"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("Targets = %v, want %v", got, want)
	}
}

// One level of nesting is followed, with a dotted key.
func TestTargets_Nested(t *testing.T) {
	t.Parallel()
	got := audit.Targets(&managementv1.CreateBoardResponse{Board: &managementv1.Board{Id: "b-9", Name: "Villains"}})
	if got["board.id"] != "b-9" || len(got) != 1 {
		t.Fatalf("Targets = %v, want only board.id", got)
	}
}

// Long id lists are cut, and a request with no identifiers yields nil.
func TestTargets_Bounds(t *testing.T) {
	t.Parallel()
	ids := make([]string, 25)
	for i := range ids {
		ids[i] = fmt.Sprintf("id%d", i)
	}
	got := audit.Targets(&managementv1.UpdateBoardRequest{NodeIds: ids})
	if n := strings.Count(got["node_ids"], ","); n != 10 || !strings.HasSuffix(got["node_ids"], "…") {
		t.Errorf("node_ids = %q, want 10 ids and an ellipsis", got["node_ids"])
	}
	if got := audit.Targets(&managementv1.CreateBoardRequest{Name: "x"}); got != nil {
		t.Errorf("Targets without ids = %v, want nil", got)
	}
	if got := audit.Targets("not a proto"); got != nil {
		t.Errorf("Targets(non-proto) = %v, want nil", got)
	}
}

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

type fakeStore struct {
	mu       sync.Mutex
	got      []storage.AuditEvent
	err      error
	entered  chan struct{}
	enterHit sync.Once
	release  <-chan struct{}
}

func (f *fakeStore) AppendAuditEvent(ctx context.Context, e storage.AuditEvent) error {
	if f.entered != nil {
		f.enterHit.Do(func() { close(f.entered) })
	}
	if f.release != nil {
		select {
		case <-f.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.mu.Lock()
	f.got = append(f.got, e)
	f.mu.Unlock()
	return f.err
}

func (f *fakeStore) events() []storage.AuditEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]storage.AuditEvent, len(f.got))
	copy(out, f.got)
	return out
}

type fakeMetrics struct {
	dropped atomic.Int64
}

func (m *fakeMetrics) AuditEventDropped() { m.dropped.Add(1) }

// Record writes the row even when the request's context is already gone —
// the handler has answered by then — and always emits the log line.
func TestRecorder_DetachedFromRequestCancellation(t *testing.T) {
	t.Parallel()
	var buf syncBuffer
	st := &fakeStore{}
	r := audit.NewRecorder(st, slog.New(slog.NewJSONHandler(&buf, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.Record(ctx, storage.AuditEvent{Source: "web", Action: "/x/Delete", Outcome: "ok", ActorDiscordID: "42"})
	r.Shutdown()
	if got := st.events(); len(got) != 1 {
		t.Fatalf("rows = %d, want 1 despite the cancelled request context", len(got))
	}
	if !strings.Contains(buf.String(), `"msg":"audit"`) || !strings.Contains(buf.String(), `"actor_discord_id":"42"`) {
		t.Errorf("log = %s, want an audit line naming the actor", buf.String())
	}
}

// A failed write is logged, not propagated.
func TestRecorder_WriteFailureIsLogged(t *testing.T) {
	t.Parallel()
	var buf syncBuffer
	r := audit.NewRecorder(&fakeStore{err: errors.New("db down")}, slog.New(slog.NewJSONHandler(&buf, nil)))
	r.Record(context.Background(), storage.AuditEvent{Source: "web", Action: "/x/Delete", Outcome: "ok"})
	r.Shutdown()
	if !strings.Contains(buf.String(), "audit: append failed") {
		t.Errorf("log = %s, want the append failure", buf.String())
	}
}

// A blocked store must not delay Record, and the structured audit log line is
// still emitted synchronously before Record returns.
func TestRecorder_BlockedStoreDoesNotDelayRecord(t *testing.T) {
	t.Parallel()
	var buf syncBuffer
	release := make(chan struct{})
	entered := make(chan struct{})
	st := &fakeStore{entered: entered, release: release}
	r := audit.NewRecorder(st, slog.New(slog.NewJSONHandler(&buf, nil)), audit.WithQueueSize(4))

	start := time.Now()
	r.Record(context.Background(), storage.AuditEvent{Source: "web", Action: "/x/One", Outcome: "ok", ActorDiscordID: "7"})
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Fatalf("Record blocked for %v while store was stalled", took)
	}
	if !strings.Contains(buf.String(), `"msg":"audit"`) || !strings.Contains(buf.String(), `"action":"/x/One"`) {
		t.Errorf("log = %s, want synchronous audit line before store finishes", buf.String())
	}
	<-entered
	close(release)
	r.Shutdown()
	if got := st.events(); len(got) != 1 || got[0].Action != "/x/One" {
		t.Fatalf("drained events = %+v, want [/x/One]", got)
	}
}

// When the queue is full, extra events are dropped from the table, logged at
// ERROR with the existing failed-append message, and counted in the drop metric.
func TestRecorder_QueueOverflowDropsAndCounts(t *testing.T) {
	t.Parallel()
	var buf syncBuffer
	release := make(chan struct{})
	entered := make(chan struct{})
	st := &fakeStore{entered: entered, release: release}
	m := &fakeMetrics{}
	r := audit.NewRecorder(st, slog.New(slog.NewJSONHandler(&buf, nil)),
		audit.WithQueueSize(1),
		audit.WithMetrics(m),
	)

	// Event 1 is pulled immediately by the writer and blocks in the store.
	r.Record(context.Background(), storage.AuditEvent{Source: "web", Action: "/x/1", Outcome: "ok"})
	<-entered
	// Event 2 fills the 1-slot queue.
	r.Record(context.Background(), storage.AuditEvent{Source: "web", Action: "/x/2", Outcome: "ok"})
	// Events 3 and 4 overflow and must drop without blocking.
	r.Record(context.Background(), storage.AuditEvent{Source: "web", Action: "/x/3", Outcome: "ok"})
	r.Record(context.Background(), storage.AuditEvent{Source: "web", Action: "/x/4", Outcome: "ok"})

	if got := m.dropped.Load(); got != 2 {
		t.Errorf("dropped metric = %d, want 2", got)
	}
	logStr := buf.String()
	if got := strings.Count(logStr, "audit: append failed — the event above is only in the log"); got != 2 {
		t.Errorf("ERROR log count = %d, want 2\nlog:\n%s", got, logStr)
	}
	if got := strings.Count(logStr, `"msg":"audit"`); got != 4 {
		t.Errorf("sync audit log count = %d, want 4", got)
	}

	close(release)
	r.Shutdown()
	got := st.events()
	if len(got) != 2 || got[0].Action != "/x/1" || got[1].Action != "/x/2" {
		t.Fatalf("persisted events = %+v, want [/x/1 /x/2]", got)
	}
}

// Shutdown drains all buffered events and the single writer preserves order.
func TestRecorder_ShutdownDrainsAndPreservesOrder(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	entered := make(chan struct{})
	st := &fakeStore{entered: entered, release: release}
	const n = 20
	r := audit.NewRecorder(st, nil, audit.WithQueueSize(n))

	for i := range n {
		r.Record(context.Background(), storage.AuditEvent{
			Source: "web", Action: fmt.Sprintf("/x/%d", i), Outcome: "ok", ActorDiscordID: "42",
		})
	}
	<-entered
	go func() {
		time.Sleep(20 * time.Millisecond)
		close(release)
	}()
	r.Shutdown()

	got := st.events()
	if len(got) != n {
		t.Fatalf("drained count = %d, want %d", len(got), n)
	}
	for i := range n {
		want := fmt.Sprintf("/x/%d", i)
		if got[i].Action != want {
			t.Errorf("event[%d].Action = %q, want %q", i, got[i].Action, want)
		}
	}
}

// Calling Record concurrently with or after Shutdown never panics; events sent
// after Shutdown are logged and counted as dropped.
func TestRecorder_RecordAfterShutdownDropsAndCounts(t *testing.T) {
	t.Parallel()
	var buf syncBuffer
	m := &fakeMetrics{}
	st := &fakeStore{}
	r := audit.NewRecorder(st, slog.New(slog.NewJSONHandler(&buf, nil)), audit.WithMetrics(m))
	r.Shutdown()
	r.Shutdown() // idempotent

	r.Record(context.Background(), storage.AuditEvent{Source: "web", Action: "/x/late", Outcome: "ok"})
	if m.dropped.Load() != 1 {
		t.Errorf("dropped = %d, want 1", m.dropped.Load())
	}
	if !strings.Contains(buf.String(), "audit: append failed — the event above is only in the log") {
		t.Errorf("log = %s, want dropped error line", buf.String())
	}
	if len(st.events()) != 0 {
		t.Errorf("late event persisted: %+v", st.events())
	}
}

// A recorder with a nil store still emits the synchronous log line and handles
// Shutdown safely.
func TestRecorder_NilStore(t *testing.T) {
	t.Parallel()
	var buf syncBuffer
	r := audit.NewRecorder(nil, slog.New(slog.NewJSONHandler(&buf, nil)))
	r.Record(context.Background(), storage.AuditEvent{Source: "web", Action: "/x/noop", Outcome: "ok"})
	r.Shutdown()
	if !strings.Contains(buf.String(), `"msg":"audit"`) || !strings.Contains(buf.String(), `"action":"/x/noop"`) {
		t.Errorf("log = %s, want synchronous audit line", buf.String())
	}
}

// A NUL (or other control character) in an id field must not reach the
// trail: Postgres refuses it in jsonb, which would let the caller make the
// insert fail and so opt out of being recorded.
func TestTargets_StripsControlCharacters(t *testing.T) {
	t.Parallel()
	got := audit.Targets(&managementv1.UpdateBoardRequest{Id: "b\x00-1\n", NodeIds: []string{"\x00", "n\x072"}})
	if got["id"] != "b-1" || got["node_ids"] != ",n2" {
		t.Fatalf("Targets = %q, want control characters stripped", got)
	}
}

// Record stamps a zero At in UTC before enqueueing so queued events retain the
// event time rather than drifting to the later DB insert time, while preserving
// any caller-supplied timestamp.
func TestRecorder_StampsTimestampBeforeEnqueue(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	entered := make(chan struct{})
	st := &fakeStore{entered: entered, release: release}
	r := audit.NewRecorder(st, nil, audit.WithQueueSize(4))

	before := time.Now().UTC()
	r.Record(context.Background(), storage.AuditEvent{Source: "web", Action: "/x/stamped", Outcome: "ok"})
	afterFirstRecord := time.Now().UTC()

	explicit := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	r.Record(context.Background(), storage.AuditEvent{At: explicit, Source: "web", Action: "/x/explicit", Outcome: "ok"})

	<-entered
	time.Sleep(30 * time.Millisecond)
	releasedAt := time.Now().UTC()
	close(release)
	r.Shutdown()

	got := st.events()
	if len(got) != 2 {
		t.Fatalf("events = %d, want 2", len(got))
	}
	if got[0].At.IsZero() {
		t.Fatal("first event At is zero; want UTC timestamp stamped before enqueue")
	}
	if got[0].At.Location() != time.UTC {
		t.Errorf("first event At location = %v, want UTC", got[0].At.Location())
	}
	if got[0].At.Before(before) || got[0].At.After(afterFirstRecord) || !got[0].At.Before(releasedAt) {
		t.Errorf("first event At = %v, want in [%v, %v] (before release %v)", got[0].At, before, afterFirstRecord, releasedAt)
	}
	if !got[1].At.Equal(explicit) {
		t.Errorf("second event At = %v, want preserved %v", got[1].At, explicit)
	}
}

// When Shutdown hits the drain timeout on a stalled store, the writer's drain
// context is cancelled so the in-flight insert aborts promptly, all undrained
// events are counted as dropped, and the writer goroutine exits without leaking.
func TestRecorder_ShutdownTimeoutCancelsWriterAndCountsDrops(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	var buf syncBuffer
	release := make(chan struct{})
	entered := make(chan struct{})
	st := &fakeStore{entered: entered, release: release}
	m := &fakeMetrics{}
	r := audit.NewRecorder(st, slog.New(slog.NewJSONHandler(&buf, nil)),
		audit.WithQueueSize(4),
		audit.WithMetrics(m),
		audit.WithShutdownTimeoutForTest(40*time.Millisecond),
	)

	r.Record(context.Background(), storage.AuditEvent{Source: "web", Action: "/x/1", Outcome: "ok"})
	<-entered
	r.Record(context.Background(), storage.AuditEvent{Source: "web", Action: "/x/2", Outcome: "ok"})
	r.Record(context.Background(), storage.AuditEvent{Source: "web", Action: "/x/3", Outcome: "ok"})

	start := time.Now()
	r.Shutdown()
	if took := time.Since(start); took > time.Second {
		t.Fatalf("Shutdown blocked for %v after drain timeout", took)
	}

	if got := len(st.events()); got != 0 {
		t.Errorf("persisted events = %d, want 0 while store stalled", got)
	}
	if got := m.dropped.Load(); got != 3 {
		t.Errorf("dropped metric = %d, want 3 (1 in-flight aborted + 2 queued)", got)
	}
	logStr := buf.String()
	if !strings.Contains(logStr, "audit: shutdown drain timed out") {
		t.Errorf("log missing timeout warning:\n%s", logStr)
	}
	if got := strings.Count(logStr, "audit: append failed — the event above is only in the log"); got != 3 {
		t.Errorf("ERROR drop log count = %d, want 3\nlog:\n%s", got, logStr)
	}
}

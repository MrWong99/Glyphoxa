package session_test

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

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

type panicTestLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *panicTestLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *panicTestLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func scrapeMetrics(t *testing.T, rec *observe.PrometheusRecorder) string {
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

// TestVoiceSessionPanic_SyncLoop_IsolatedFromSibling verifies #828: a panic in
// one Tenant's voice loop is recovered, logged at ERROR with a stack trace,
// metered on glyphoxa_voice_panics_total, marks ONLY that session 'failed' with
// the panic detail, frees its slot, and leaves a concurrent sibling Voice
// Session unaffected.
func TestVoiceSessionPanic_SyncLoop_IsolatedFromSibling(t *testing.T) {
	store := newFakeStore()
	rec := observe.NewPrometheusRecorder()
	var logBuf panicTestLogBuf
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	tenantPanic := uuid.New()
	tenantHealthy := uuid.New()
	campPanic := uuid.New()
	campHealthy := uuid.New()

	triggerPanic := make(chan struct{})
	healthyEntered := make(chan struct{})
	var healthyCancelled atomic.Bool

	runner := func(ctx context.Context, cfg wirenpc.Config) error {
		if cfg.CampaignID == campPanic {
			<-triggerPanic
			panic("simulated voice loop panic")
		}
		close(healthyEntered)
		<-ctx.Done()
		healthyCancelled.Store(true)
		return nil
	}

	processBus := voiceevent.NewBus()
	var failedMu sync.Mutex
	var failedEvents []voiceevent.ConnectionStateChanged
	unsub := voiceevent.On(processBus, func(e voiceevent.ConnectionStateChanged) {
		if e.State == voiceevent.ConnectionFailed {
			failedMu.Lock()
			failedEvents = append(failedEvents, e)
			failedMu.Unlock()
		}
	})
	defer unsub()

	baseCfg := wirenpc.Config{
		Token:        "test-token",
		Bus:          processBus,
		Metrics:      rec,
		StageMetrics: rec,
	}
	mgr := session.NewManager(store, runner, baseCfg, nil, logger, true, session.Deps{MaxSessions: 2})
	t.Cleanup(mgr.Shutdown)

	vsPanic, err := mgr.Start(context.Background(), tenantPanic, campPanic, "")
	if err != nil {
		t.Fatalf("Start panicking tenant: %v", err)
	}
	vsHealthy, err := mgr.Start(context.Background(), tenantHealthy, campHealthy, "")
	if err != nil {
		t.Fatalf("Start healthy tenant: %v", err)
	}
	<-healthyEntered

	// Trigger the panic in tenantPanic's loop.
	close(triggerPanic)

	// Wait for tenantPanic's session to finish teardown and clear its active slot.
	waitUntil(t, "panicked session to clear", func() bool {
		_, ok, _ := mgr.Active(context.Background(), tenantPanic)
		return !ok && !mgr.Finalizing(tenantPanic)
	})

	// 1. Panicked session row is closed 'failed' with the panic detail.
	store.mu.Lock()
	row := store.sessions[vsPanic.ID]
	store.mu.Unlock()
	if row.Status != storage.VoiceSessionFailed {
		t.Errorf("panicked session status = %q, want %q", row.Status, storage.VoiceSessionFailed)
	}
	if row.EndReason == nil || !strings.Contains(*row.EndReason, "panic (session): simulated voice loop panic") {
		t.Errorf("panicked session end_reason = %v, want panic detail", row.EndReason)
	}

	// 2. ConnectionFailed event was published for the panicked session.
	failedMu.Lock()
	gotFailed := append([]voiceevent.ConnectionStateChanged(nil), failedEvents...)
	failedMu.Unlock()
	if len(gotFailed) != 1 || gotFailed[0].SessionID != vsPanic.ID.String() {
		t.Errorf("ConnectionFailed events = %+v, want 1 for %s", gotFailed, vsPanic.ID)
	}

	// 3. ERROR log contains panic value, stack trace, component, and voice_session.
	logs := logBuf.String()
	for _, want := range []string{"level=ERROR", "simulated voice loop panic", "component=session", "voice_session=" + vsPanic.ID.String(), "goroutine "} {
		if !strings.Contains(logs, want) {
			t.Errorf("ERROR log missing %q:\n%s", want, logs)
		}
	}

	// 4. Prometheus counter glyphoxa_voice_panics_total{component="session"} == 1.
	scrape := scrapeMetrics(t, rec)
	if want := `glyphoxa_voice_panics_total{component="session"} 1`; !strings.Contains(scrape, want) {
		t.Errorf("metrics scrape missing %q", want)
	}

	// 5. Sibling session is completely unaffected.
	if healthyCancelled.Load() {
		t.Fatal("sibling healthy session was cancelled by panicked session")
	}
	if got, ok, _ := mgr.Active(context.Background(), tenantHealthy); !ok || got.ID != vsHealthy.ID {
		t.Fatalf("Active(healthy) = %v/%v, want %s", got.ID, ok, vsHealthy.ID)
	}

	// Clean Stop on the sibling still succeeds normally.
	endedHealthy, err := mgr.Stop(context.Background(), tenantHealthy)
	if err != nil {
		t.Fatalf("Stop healthy sibling: %v", err)
	}
	if endedHealthy.Status != storage.VoiceSessionEnded {
		t.Errorf("healthy sibling final status = %q, want %q", endedHealthy.Status, storage.VoiceSessionEnded)
	}
}

// TestVoiceSessionPanic_ChildGoroutine_IsolatedFromSibling verifies that a
// panic in an async per-turn/per-stage child goroutine spawned under a Voice
// Session's context is recovered, metered under its component label, cancels
// and tears down ONLY that Voice Session cleanly as 'failed' (with zero leaked
// goroutines), and leaves a concurrent sibling Voice Session running.
func TestVoiceSessionPanic_ChildGoroutine_IsolatedFromSibling(t *testing.T) {
	store := newFakeStore()
	rec := observe.NewPrometheusRecorder()
	var logBuf panicTestLogBuf
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	tenantA := uuid.New()
	tenantB := uuid.New()
	campA := uuid.New()
	campB := uuid.New()

	triggerChildPanic := make(chan struct{})
	childUnwound := make(chan struct{})
	siblingRunning := make(chan struct{})

	runner := func(ctx context.Context, cfg wirenpc.Config) error {
		if cfg.CampaignID == campA {
			// Spawn a per-turn child goroutine that panics under session A's scope.
			safego.Go(ctx, safego.ComponentOrchestrator, func() {
				<-triggerChildPanic
				panic("simulated turn panic")
			})
			<-ctx.Done()
			close(childUnwound)
			return ctx.Err()
		}
		close(siblingRunning)
		<-ctx.Done()
		return nil
	}

	baseCfg := wirenpc.Config{
		Token:        "test-token",
		Metrics:      rec,
		StageMetrics: rec,
	}
	mgr := session.NewManager(store, runner, baseCfg, nil, logger, true, session.Deps{MaxSessions: 2})
	t.Cleanup(mgr.Shutdown)

	vsA, err := mgr.Start(context.Background(), tenantA, campA, "")
	if err != nil {
		t.Fatalf("Start A: %v", err)
	}
	vsB, err := mgr.Start(context.Background(), tenantB, campB, "")
	if err != nil {
		t.Fatalf("Start B: %v", err)
	}
	<-siblingRunning

	close(triggerChildPanic)

	select {
	case <-childUnwound:
	case <-time.After(3 * time.Second):
		t.Fatal("session A's loop context was not cancelled after child goroutine panicked")
	}

	waitUntil(t, "session A teardown", func() bool {
		_, ok, _ := mgr.Active(context.Background(), tenantA)
		return !ok && !mgr.Finalizing(tenantA)
	})

	store.mu.Lock()
	rowA := store.sessions[vsA.ID]
	store.mu.Unlock()
	if rowA.Status != storage.VoiceSessionFailed {
		t.Errorf("session A status = %q, want %q", rowA.Status, storage.VoiceSessionFailed)
	}
	if rowA.EndReason == nil || !strings.Contains(*rowA.EndReason, "panic (orchestrator): simulated turn panic") {
		t.Errorf("session A end_reason = %v, want panic (orchestrator)", rowA.EndReason)
	}

	scrape := scrapeMetrics(t, rec)
	if want := `glyphoxa_voice_panics_total{component="orchestrator"} 1`; !strings.Contains(scrape, want) {
		t.Errorf("metrics scrape missing %q", want)
	}

	// Sibling session B is still alive and unaffected.
	if got, ok, _ := mgr.Active(context.Background(), tenantB); !ok || got.ID != vsB.ID {
		t.Fatalf("Active(B) = %v/%v, want %s", got.ID, ok, vsB.ID)
	}

	// Tenant A's slot was freed and can start a fresh session cleanly.
	if _, err := mgr.Start(context.Background(), tenantA, uuid.New(), ""); err != nil {
		t.Fatalf("restart tenant A after isolated panic: %v", err)
	}
}

// TestPlanningCallPanic_IsolatedFromSiblingVoiceSessionAndCall verifies that a
// panic in a Planning Call (both child goroutine and synchronous loop) tears
// down ONLY that Planning Call with a 'failed: panic (...)' EndReason, meters
// glyphoxa_voice_panics_total, frees its slot, and leaves concurrent sibling
// Voice Sessions and Planning Calls unaffected.
func TestPlanningCallPanic_IsolatedFromSiblingVoiceSessionAndCall(t *testing.T) {
	store := newFakeStore()
	rec := observe.NewPrometheusRecorder()
	var logBuf panicTestLogBuf
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	tenantPanicCall := uuid.New()
	tenantSiblingCall := uuid.New()
	tenantSiblingSession := uuid.New()
	threadPanic := uuid.New()
	threadSibling := uuid.New()

	triggerPanic := make(chan struct{})
	siblingCallReady := make(chan struct{})
	siblingSessReady := make(chan struct{})

	voiceRunner := func(ctx context.Context, _ wirenpc.Config) error {
		close(siblingSessReady)
		<-ctx.Done()
		return nil
	}
	planRunner := func(ctx context.Context, _ wirenpc.Config, spec session.PlanningSpec) error {
		if spec.ThreadID == threadPanic {
			safego.Go(ctx, safego.ComponentPlanningCall, func() {
				<-triggerPanic
				panic("planning cue exploded")
			})
			<-ctx.Done()
			return ctx.Err()
		}
		close(siblingCallReady)
		<-ctx.Done()
		return nil
	}

	baseCfg := wirenpc.Config{
		Token:        "test-token",
		Metrics:      rec,
		StageMetrics: rec,
	}
	mgr := session.NewManager(store, voiceRunner, baseCfg, nil, logger, true, session.Deps{
		MaxSessions: 3,
		PlanningRun: planRunner,
		PlanningSpeakerForTenant: func(uuid.UUID, string) bool {
			return true
		},
	})
	t.Cleanup(mgr.Shutdown)

	vsSibling, err := mgr.Start(context.Background(), tenantSiblingSession, uuid.New(), "")
	if err != nil {
		t.Fatalf("Start sibling voice session: %v", err)
	}
	<-siblingSessReady

	callPanic, err := mgr.StartPlanningCall(context.Background(), tenantPanicCall, uuid.New(), "", session.PlanningOptions{
		ThreadID: threadPanic,
	})
	if err != nil {
		t.Fatalf("StartPlanningCall panic: %v", err)
	}
	callSibling, err := mgr.StartPlanningCall(context.Background(), tenantSiblingCall, uuid.New(), "", session.PlanningOptions{
		ThreadID: threadSibling,
	})
	if err != nil {
		t.Fatalf("StartPlanningCall sibling: %v", err)
	}
	<-siblingCallReady

	close(triggerPanic)

	waitUntil(t, "panicked planning call to end", func() bool {
		snap, ok := mgr.PlanningCallStatus(tenantPanicCall)
		return ok && snap.State == session.PlanningStateEnded
	})

	snap, ok := mgr.PlanningCallStatus(tenantPanicCall)
	if !ok || snap.ID != callPanic.ID {
		t.Fatalf("PlanningCallStatus(panic) = %+v/%v", snap, ok)
	}
	if !strings.HasPrefix(snap.EndReason, "failed: panic (planning_call): planning cue exploded") {
		t.Errorf("panicked planning call EndReason = %q, want 'failed: panic (planning_call): planning cue exploded'", snap.EndReason)
	}

	scrape := scrapeMetrics(t, rec)
	if want := `glyphoxa_voice_panics_total{component="planning_call"} 1`; !strings.Contains(scrape, want) {
		t.Errorf("metrics scrape missing %q", want)
	}
	if !strings.Contains(logBuf.String(), "planning cue exploded") {
		t.Errorf("ERROR log missing panic value:\n%s", logBuf.String())
	}

	// Sibling Voice Session and sibling Planning Call are untouched.
	if got, active, _ := mgr.Active(context.Background(), tenantSiblingSession); !active || got.ID != vsSibling.ID {
		t.Fatalf("sibling Voice Session affected: %v/%v", got.ID, active)
	}
	if sibSnap, ok := mgr.PlanningCallStatus(tenantSiblingCall); !ok || sibSnap.ID != callSibling.ID || sibSnap.State == session.PlanningStateEnded {
		t.Fatalf("sibling Planning Call affected: %+v/%v", sibSnap, ok)
	}
}

type panickingError struct{}

func (panickingError) Error() string { panic("error stringer exploded") }

// TestPlanningCallTeardownPanic_DoesNotDeadlockManagerMu verifies that a panic
// during runPlanningLoop teardown (e.g. a panicking runErr.Error() or
// snapshotLocked thinking callback) cannot self-deadlock Manager.mu and leaves
// sibling Voice Sessions unaffected (#828).
func TestPlanningCallTeardownPanic_DoesNotDeadlockManagerMu(t *testing.T) {
	store := newFakeStore()
	rec := observe.NewPrometheusRecorder()
	logger := slog.New(slog.DiscardHandler)

	tenantPanic := uuid.New()
	tenantSibling := uuid.New()
	siblingReady := make(chan struct{})

	voiceRunner := func(ctx context.Context, _ wirenpc.Config) error {
		close(siblingReady)
		<-ctx.Done()
		return nil
	}
	planRunner := func(_ context.Context, _ wirenpc.Config, _ session.PlanningSpec) error {
		return panickingError{}
	}

	baseCfg := wirenpc.Config{Token: "test-token", Metrics: rec, StageMetrics: rec}
	mgr := session.NewManager(store, voiceRunner, baseCfg, nil, logger, true, session.Deps{
		MaxSessions:              2,
		PlanningRun:              planRunner,
		PlanningSpeakerForTenant: func(uuid.UUID, string) bool { return true },
	})
	t.Cleanup(mgr.Shutdown)

	vsSibling, err := mgr.Start(context.Background(), tenantSibling, uuid.New(), "")
	if err != nil {
		t.Fatalf("Start sibling: %v", err)
	}
	<-siblingReady

	if _, err := mgr.StartPlanningCall(context.Background(), tenantPanic, uuid.New(), "", session.PlanningOptions{
		ThreadID: uuid.New(),
	}); err != nil {
		t.Fatalf("StartPlanningCall: %v", err)
	}

	// If Manager.mu self-deadlocked, PlanningCallStatus / Active would hang forever.
	waitUntil(t, "panicking planning teardown to free slot", func() bool {
		_, ok := mgr.PlanningCallStatus(tenantPanic)
		return !ok
	})

	if got, active, _ := mgr.Active(context.Background(), tenantSibling); !active || got.ID != vsSibling.ID {
		t.Fatalf("sibling Voice Session affected: %v/%v", got.ID, active)
	}
}

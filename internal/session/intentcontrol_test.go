package session_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// fakeControlStore is an in-memory session.IntentControlStore built on top of a
// fakeIntentStore's claim-plane semantics plus a voice_sessions map — the union a
// real *storage.Store presents to BOTH IntentControl (web tier) and ClaimLoop
// (worker), so the end-to-end test wires the two halves through one store exactly
// as production does through one DB.
type fakeControlStore struct {
	*fakeIntentStore
	mu       sync.Mutex
	sessions map[uuid.UUID]storage.VoiceSession
	// onGet, when set, runs against an intent on each GetVoiceSessionIntent — a hook
	// to simulate an external transition (e.g. a stop landing on a pending row) mid
	// Start poll. Guarded by the fakeIntentStore mutex the caller already holds.
	onGet func(*storage.VoiceSessionIntent)
}

func newFakeControlStore() *fakeControlStore {
	return &fakeControlStore{
		fakeIntentStore: newFakeIntentStore(),
		sessions:        map[uuid.UUID]storage.VoiceSession{},
	}
}

// putSession records a voice_sessions row the worker's Manager created, so
// IntentControl can load it once the intent goes live.
func (f *fakeControlStore) putSession(vs storage.VoiceSession) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions[vs.ID] = vs
}

func (f *fakeControlStore) CreateVoiceSessionIntent(_ context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string) (storage.VoiceSessionIntent, error) {
	// One critical section, like the real store's single INSERT: the active check,
	// the insert and the returned snapshot all happen under the lock. The row is
	// visible to a concurrent ClaimLoop the moment it is in the map, so the copy
	// handed back must be taken before the lock is released — and the row must be
	// complete (channel included) before a claimer can see it.
	f.fakeIntentStore.mu.Lock()
	defer f.fakeIntentStore.mu.Unlock()
	for _, i := range f.intents {
		if i.TenantID == tenantID &&
			(i.Status == storage.VoiceIntentPending || i.Status == storage.VoiceIntentClaimed || i.Status == storage.VoiceIntentLive) {
			return storage.VoiceSessionIntent{}, storage.ErrIntentActive
		}
	}
	intent := &storage.VoiceSessionIntent{
		ID:             uuid.New(),
		TenantID:       tenantID,
		CampaignID:     campaignID,
		VoiceChannelID: voiceChannelID,
		Status:         storage.VoiceIntentPending,
		CreatedAt:      time.Now(),
	}
	f.intents[intent.ID] = intent
	return *intent, nil
}

func (f *fakeControlStore) GetVoiceSessionIntent(_ context.Context, id uuid.UUID) (storage.VoiceSessionIntent, error) {
	f.fakeIntentStore.mu.Lock()
	defer f.fakeIntentStore.mu.Unlock()
	i, ok := f.intents[id]
	if !ok {
		return storage.VoiceSessionIntent{}, storage.ErrNotFound
	}
	if f.onGet != nil {
		f.onGet(i)
	}
	return *i, nil
}

func (f *fakeControlStore) RequestVoiceSessionStop(_ context.Context, id uuid.UUID) (storage.VoiceSessionIntent, error) {
	f.fakeIntentStore.mu.Lock()
	defer f.fakeIntentStore.mu.Unlock()
	i, ok := f.intents[id]
	if !ok {
		return storage.VoiceSessionIntent{}, storage.ErrNotFound
	}
	if i.Status == storage.VoiceIntentPending {
		now := time.Now()
		i.Status = storage.VoiceIntentDone
		i.EndedAt = &now
	}
	i.StopRequested = true
	return *i, nil
}

func (f *fakeControlStore) GetLiveVoiceSessionIntentForTenant(_ context.Context, tenantID uuid.UUID) (storage.VoiceSessionIntent, error) {
	f.fakeIntentStore.mu.Lock()
	defer f.fakeIntentStore.mu.Unlock()
	for _, i := range f.intents {
		if i.TenantID == tenantID &&
			(i.Status == storage.VoiceIntentPending || i.Status == storage.VoiceIntentClaimed || i.Status == storage.VoiceIntentLive) {
			return *i, nil
		}
	}
	return storage.VoiceSessionIntent{}, storage.ErrNotFound
}

func (f *fakeControlStore) GetVoiceSession(_ context.Context, id uuid.UUID) (storage.VoiceSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vs, ok := f.sessions[id]
	if !ok {
		return storage.VoiceSession{}, storage.ErrNotFound
	}
	return vs, nil
}

func (f *fakeControlStore) IsCampaignLiveIntent(_ context.Context, campaignID uuid.UUID) (bool, error) {
	f.fakeIntentStore.mu.Lock()
	defer f.fakeIntentStore.mu.Unlock()
	for _, i := range f.intents {
		if i.CampaignID == campaignID &&
			(i.Status == storage.VoiceIntentPending || i.Status == storage.VoiceIntentClaimed || i.Status == storage.VoiceIntentLive) {
			return true, nil
		}
	}
	return false, nil
}

// reapExpiry is the age threshold the test uses; a heartbeat older than now minus
// this is stale. Tests set an intent's heartbeat via markStaleHeartbeat.
func (f *fakeControlStore) ReapVoiceSessionIntentIfExpired(_ context.Context, id uuid.UUID, expiry time.Duration) (bool, error) {
	f.intents_mu().Lock()
	defer f.intents_mu().Unlock()
	i, ok := f.intents[id]
	if !ok || (i.Status != storage.VoiceIntentClaimed && i.Status != storage.VoiceIntentLive) {
		return false, nil
	}
	if i.HeartbeatAt == nil || time.Since(*i.HeartbeatAt) < expiry {
		return false, nil
	}
	now := time.Now()
	i.Status = storage.VoiceIntentDead
	i.LastError = "worker heartbeat expired"
	i.EndedAt = &now
	return true, nil
}

// ReconcileWorkerOrphanedVoiceSessions mirrors the storage sweep: close every
// 'running' voice_sessions row whose owning intent has gone terminal.
func (f *fakeControlStore) ReconcileWorkerOrphanedVoiceSessions(context.Context) (int64, error) {
	f.intents_mu().Lock()
	terminalSessions := map[uuid.UUID]bool{}
	for _, i := range f.intents {
		if i.VoiceSessionID.Valid {
			switch i.Status {
			case storage.VoiceIntentDead, storage.VoiceIntentDone, storage.VoiceIntentFailed:
				terminalSessions[i.VoiceSessionID.UUID] = true
			}
		}
	}
	f.intents_mu().Unlock()

	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for id, vs := range f.sessions {
		if vs.Status == storage.VoiceSessionRunning && terminalSessions[id] {
			now := time.Now()
			vs.Status = storage.VoiceSessionEnded
			vs.EndedAt = &now
			f.sessions[id] = vs
			n++
		}
	}
	return n, nil
}

// markStaleHeartbeat ages an intent's heartbeat so ReapVoiceSessionIntentIfExpired
// treats it as a dead worker's row.
func (f *fakeControlStore) markStaleHeartbeat(id uuid.UUID) {
	f.intents_mu().Lock()
	defer f.intents_mu().Unlock()
	old := time.Now().Add(-time.Hour)
	f.intents[id].HeartbeatAt = &old
}

// intents_mu exposes the embedded fakeIntentStore mutex for the control-store
// methods that touch the shared intent map.
func (f *fakeControlStore) intents_mu() *sync.Mutex { return &f.fakeIntentStore.mu }

func newIntentControl(t *testing.T, store session.IntentControlStore) *session.IntentControl {
	t.Helper()
	return session.NewIntentControl(store, slog.New(slog.DiscardHandler),
		session.IntentControlConfig{Poll: time.Millisecond, StartBudget: 100 * time.Millisecond, StopBudget: time.Second})
}

// TestIntentControl_StartTimesOutPending covers sequence (10) timeout leg: no
// worker claims the intent, so Start returns ErrIntentPending (→ CodeUnavailable).
func TestIntentControl_StartTimesOutPending(t *testing.T) {
	store := newFakeControlStore()
	ctl := newIntentControl(t, store)
	_, err := ctl.Start(context.Background(), uuid.New(), uuid.New(), "")
	if !errors.Is(err, session.ErrIntentPending) {
		t.Fatalf("Start err = %v, want ErrIntentPending", err)
	}
}

// TestIntentControl_StartDuplicateActive covers the per-tenant guard: a second
// Start while an intent is non-terminal maps to ErrSessionActive.
func TestIntentControl_StartDuplicateActive(t *testing.T) {
	store := newFakeControlStore()
	ctl := newIntentControl(t, store)
	tenantID := uuid.New()
	store.add(tenantID, uuid.New()) // a standing pending intent for the tenant
	_, err := ctl.Start(context.Background(), tenantID, uuid.New(), "")
	if !errors.Is(err, session.ErrSessionActive) {
		t.Fatalf("duplicate Start err = %v, want ErrSessionActive", err)
	}
}

// TestIntentControl_ActiveOnlyWhenLive asserts Active reports false for a
// pending/claimed intent and true (with the row) once live.
func TestIntentControl_ActiveOnlyWhenLive(t *testing.T) {
	store := newFakeControlStore()
	ctl := newIntentControl(t, store)
	tenantID, campaignID := uuid.New(), uuid.New()
	intent := store.add(tenantID, campaignID)

	if _, active, _ := ctl.Active(context.Background(), tenantID); active {
		t.Fatal("Active true for a pending intent")
	}

	// Drive it live with a bound voice_sessions row (as the worker would).
	claimed, _ := store.ClaimVoiceSessionIntent(context.Background(), "worker-1")
	vs := storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID, Status: storage.VoiceSessionRunning}
	store.putSession(vs)
	if _, err := store.MarkVoiceSessionIntentLive(context.Background(), claimed.ID, "worker-1", vs.ID); err != nil {
		t.Fatalf("mark live: %v", err)
	}
	got, active, err := ctl.Active(context.Background(), tenantID)
	if err != nil || !active || got.ID != vs.ID {
		t.Fatalf("Active = (%s,%v,%v), want live row %s", got.ID, active, err, vs.ID)
	}
	_ = intent
}

// TestIntentControl_EndToEndWithClaimLoop covers sequence (10) end-to-end: the
// web tier's IntentControl.Start and a worker's in-process ClaimLoop wired
// through ONE store — Start writes the intent, the loop claims + starts + marks
// live, Start returns the live row; then Stop flags it, the loop winds down, Stop
// returns the closed row.
func TestIntentControl_EndToEndWithClaimLoop(t *testing.T) {
	store := newFakeControlStore()

	// The worker half: a Manager over a fake voice-loop, and a ClaimLoop that
	// records the voice_sessions rows the Manager creates into the shared store so
	// IntentControl can load them (mirroring one *storage.Store serving both).
	mstore := &recordingStore{fakeStore: newFakeStore(), control: store}
	runner := newBlockingRunner()
	mgr := newManager(t, mstore, runner.run, true)
	loop := newClaimLoop(t, store, mgr)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	loopDone := make(chan struct{})
	go func() { loop.Run(ctx); close(loopDone) }()

	ctl := session.NewIntentControl(store, slog.New(slog.DiscardHandler),
		session.IntentControlConfig{Poll: time.Millisecond, StartBudget: 3 * time.Second, StopBudget: 3 * time.Second})

	tenantID, campaignID := uuid.New(), uuid.New()
	vs, err := ctl.Start(ctx, tenantID, campaignID, "")
	if err != nil {
		t.Fatalf("Start end-to-end: %v", err)
	}
	if vs.CampaignID != campaignID || vs.Status != storage.VoiceSessionRunning {
		t.Fatalf("Start returned %+v, want a running row for campaign %s", vs, campaignID)
	}

	// The web tier now sees the live session.
	if _, active, _ := ctl.Active(ctx, tenantID); !active {
		t.Fatal("Active false after Start went live")
	}

	// Stop from the web tier: flag the intent, the loop winds the session down.
	closed, err := ctl.Stop(ctx, tenantID)
	if err != nil {
		t.Fatalf("Stop end-to-end: %v", err)
	}
	if closed.ID != vs.ID {
		t.Fatalf("Stop returned session %s, want %s", closed.ID, vs.ID)
	}
	if !runner.wasCancelled() {
		t.Fatal("worker loop not cancelled by the stop flag")
	}

	cancel()
	<-loopDone
}

// recordingStore adapts a fakeStore (the Manager's session.Store) so every
// voice_sessions row it creates/closes is also mirrored into the shared
// fakeControlStore, so IntentControl reads the same rows the worker's Manager
// wrote — as one *storage.Store would.
type recordingStore struct {
	*fakeStore
	control *fakeControlStore
}

func (r *recordingStore) CreateVoiceSession(ctx context.Context, campaignID uuid.UUID) (storage.VoiceSession, error) {
	vs, err := r.fakeStore.CreateVoiceSession(ctx, campaignID)
	if err == nil {
		r.control.putSession(vs)
	}
	return vs, err
}

func (r *recordingStore) CloseVoiceSession(ctx context.Context, id uuid.UUID, status storage.VoiceSessionStatus, lineCount int, endReason *string) (storage.VoiceSession, error) {
	vs, err := r.fakeStore.CloseVoiceSession(ctx, id, status, lineCount, endReason)
	if err == nil {
		r.control.putSession(vs)
	}
	return vs, err
}

// TestIntentControl_StartCancelsPendingOnTimeout covers review item 3: when no
// worker claims within the Start budget, IntentControl cancels the pending intent
// (so a retry does not 23505) and returns ErrIntentPending.
func TestIntentControl_StartCancelsPendingOnTimeout(t *testing.T) {
	store := newFakeControlStore()
	ctl := session.NewIntentControl(store, slog.New(slog.DiscardHandler),
		session.IntentControlConfig{Poll: time.Millisecond, StartBudget: 20 * time.Millisecond, StopBudget: time.Second, Expiry: 30 * time.Second})
	tenantID, campaignID := uuid.New(), uuid.New()

	_, err := ctl.Start(context.Background(), tenantID, campaignID, "")
	if !errors.Is(err, session.ErrIntentPending) {
		t.Fatalf("Start err = %v, want ErrIntentPending", err)
	}
	// The pending intent was cancelled to 'done', so a fresh Start does not collide.
	if _, err := ctl.Start(context.Background(), tenantID, campaignID, ""); !errors.Is(err, session.ErrIntentPending) {
		t.Fatalf("retry Start err = %v, want ErrIntentPending (no 23505 dead-end)", err)
	}
}

// TestIntentControl_StartCtxCancelCancelsIntent covers the epic-#483 hardening
// (residual d): a Start abandoned by its caller (ctx cancelled mid-poll) must
// best-effort cancel the pending intent — mirroring the deadline path — so a
// Voice Instance booting later never claims a row nobody is watching.
func TestIntentControl_StartCtxCancelCancelsIntent(t *testing.T) {
	store := newFakeControlStore()
	ctl := session.NewIntentControl(store, slog.New(slog.DiscardHandler),
		session.IntentControlConfig{Poll: time.Millisecond, StartBudget: time.Minute, StopBudget: time.Second, Expiry: 30 * time.Second})
	tenantID, campaignID := uuid.New(), uuid.New()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	if _, err := ctl.Start(ctx, tenantID, campaignID, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start err = %v, want context.Canceled", err)
	}

	live, err := store.GetLiveVoiceSessionIntentForTenant(context.Background(), tenantID)
	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("intent left non-terminal after ctx cancel: %+v (err %v), want cancelled", live, err)
	}
}

// erroringGetStore makes GetVoiceSessionIntent fail after the intent exists, so
// Start's poll-error return path is exercised.
type erroringGetStore struct {
	*fakeControlStore
	getErr error
}

func (e *erroringGetStore) GetVoiceSessionIntent(context.Context, uuid.UUID) (storage.VoiceSessionIntent, error) {
	return storage.VoiceSessionIntent{}, e.getErr
}

// TestIntentControl_StartPollErrorCancelsIntent covers the epic-#483 hardening
// (residual d): a Start that aborts on a poll error must best-effort cancel the
// pending intent, exactly like the ctx-cancel and deadline exits.
func TestIntentControl_StartPollErrorCancelsIntent(t *testing.T) {
	inner := newFakeControlStore()
	store := &erroringGetStore{fakeControlStore: inner, getErr: errors.New("db blip")}
	ctl := session.NewIntentControl(store, slog.New(slog.DiscardHandler),
		session.IntentControlConfig{Poll: time.Millisecond, StartBudget: time.Minute, StopBudget: time.Second, Expiry: 30 * time.Second})
	tenantID, campaignID := uuid.New(), uuid.New()

	if _, err := ctl.Start(context.Background(), tenantID, campaignID, ""); err == nil {
		t.Fatal("Start err = nil, want poll error")
	}

	if live, err := inner.GetLiveVoiceSessionIntentForTenant(context.Background(), tenantID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("intent left non-terminal after poll error: %+v (err %v), want cancelled", live, err)
	}
}

// TestIntentControl_StartCancelledOutcome covers review item 7: an external stop
// landing on the still-pending row is a distinct ErrIntentCancelled, not
// ErrIntentPending.
func TestIntentControl_StartCancelledOutcome(t *testing.T) {
	store := newFakeControlStore()
	// On the first poll, flip the pending intent straight to done (an external stop).
	store.onGet = func(i *storage.VoiceSessionIntent) {
		if i.Status == storage.VoiceIntentPending {
			now := time.Now()
			i.Status = storage.VoiceIntentDone
			i.EndedAt = &now
		}
	}
	ctl := session.NewIntentControl(store, slog.New(slog.DiscardHandler),
		session.IntentControlConfig{Poll: time.Millisecond, StartBudget: time.Second, StopBudget: time.Second, Expiry: 30 * time.Second})
	_, err := ctl.Start(context.Background(), uuid.New(), uuid.New(), "")
	if !errors.Is(err, session.ErrIntentCancelled) {
		t.Fatalf("Start err = %v, want ErrIntentCancelled", err)
	}
}

// TestIntentControl_ZeroWorkerReapsStaleBlocker covers review item 4: a Start
// blocked by a dead worker's stale claimed/live intent reaps it and proceeds
// (no worker present, so it then times out) — never a permanent AlreadyExists.
func TestIntentControl_ZeroWorkerReapsStaleBlocker(t *testing.T) {
	store := newFakeControlStore()
	ctl := session.NewIntentControl(store, slog.New(slog.DiscardHandler),
		session.IntentControlConfig{Poll: time.Millisecond, StartBudget: 20 * time.Millisecond, StopBudget: time.Second, Expiry: time.Millisecond})
	tenantID, campaignID := uuid.New(), uuid.New()

	old := store.add(tenantID, campaignID)
	claimed, _ := store.ClaimVoiceSessionIntent(context.Background(), "dead-worker")
	vs := storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID, Status: storage.VoiceSessionRunning}
	store.putSession(vs)
	if _, err := store.MarkVoiceSessionIntentLive(context.Background(), claimed.ID, "dead-worker", vs.ID); err != nil {
		t.Fatalf("mark live: %v", err)
	}
	store.markStaleHeartbeat(claimed.ID)

	_, err := ctl.Start(context.Background(), tenantID, campaignID, "")
	if !errors.Is(err, session.ErrIntentPending) {
		t.Fatalf("Start err = %v, want ErrIntentPending (reaped then queued)", err)
	}
	if got := store.get(old.ID).Status; got != storage.VoiceIntentDead {
		t.Fatalf("stale blocker status = %q, want dead (reaped)", got)
	}
}

// TestIntentControl_ZeroWorkerReapReconcilesOrphanedRow covers the epic-#483
// hardening (residual e): when IntentControl's zero-worker escape reaps a dead
// worker's intent, the bound 'running' voice_sessions row must be closed too —
// not left stranded until some Voice Instance's next boot.
func TestIntentControl_ZeroWorkerReapReconcilesOrphanedRow(t *testing.T) {
	store := newFakeControlStore()
	ctl := session.NewIntentControl(store, slog.New(slog.DiscardHandler),
		session.IntentControlConfig{Poll: time.Millisecond, StartBudget: 20 * time.Millisecond, StopBudget: time.Second, Expiry: time.Millisecond})
	tenantID, campaignID := uuid.New(), uuid.New()

	store.add(tenantID, campaignID)
	claimed, _ := store.ClaimVoiceSessionIntent(context.Background(), "dead-worker")
	vs := storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID, Status: storage.VoiceSessionRunning}
	store.putSession(vs)
	if _, err := store.MarkVoiceSessionIntentLive(context.Background(), claimed.ID, "dead-worker", vs.ID); err != nil {
		t.Fatalf("mark live: %v", err)
	}
	store.markStaleHeartbeat(claimed.ID)

	if _, err := ctl.Start(context.Background(), tenantID, campaignID, ""); !errors.Is(err, session.ErrIntentPending) {
		t.Fatalf("Start err = %v, want ErrIntentPending (reaped then queued)", err)
	}
	got, err := store.GetVoiceSession(context.Background(), vs.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if got.Status != storage.VoiceSessionEnded {
		t.Fatalf("orphaned row status = %q, want ended (reconciled after reap)", got.Status)
	}
}

// TestIntentControl_StopBudgetError covers review item 7: a Stop whose worker
// never confirms within the budget returns ErrStopPending, not a false success.
func TestIntentControl_StopBudgetError(t *testing.T) {
	store := newFakeControlStore()
	ctl := session.NewIntentControl(store, slog.New(slog.DiscardHandler),
		session.IntentControlConfig{Poll: time.Millisecond, StartBudget: time.Second, StopBudget: 20 * time.Millisecond, Expiry: 30 * time.Second})
	tenantID, campaignID := uuid.New(), uuid.New()

	store.add(tenantID, campaignID)
	claimed, _ := store.ClaimVoiceSessionIntent(context.Background(), "worker-1")
	vs := storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID, Status: storage.VoiceSessionRunning}
	store.putSession(vs)
	if _, err := store.MarkVoiceSessionIntentLive(context.Background(), claimed.ID, "worker-1", vs.ID); err != nil {
		t.Fatalf("mark live: %v", err)
	}

	// The worker never winds down (no loop), so Stop only flags and polls to budget.
	_, err := ctl.Stop(context.Background(), tenantID)
	if !errors.Is(err, session.ErrStopPending) {
		t.Fatalf("Stop err = %v, want ErrStopPending", err)
	}
}

// TestIntentControl_MgrOnlyDegrade covers review item 6, narrowed by #503: the
// mutes now RELAY through the claim plane (no live intent → ErrNoActiveSession,
// exactly the -mode all Manager's answer — no more ErrSplitMode, sequence 18);
// only replay + the muted-set/spend reads stay degraded (out of #503 AC scope).
func TestIntentControl_MgrOnlyDegrade(t *testing.T) {
	ctl := session.NewIntentControl(newFakeControlStore(), slog.New(slog.DiscardHandler), session.IntentControlConfig{})
	tenantID := uuid.New()

	if _, err := ctl.SetAgentMute(context.Background(), tenantID, uuid.NewString(), true); !errors.Is(err, session.ErrNoActiveSession) {
		t.Errorf("SetAgentMute err = %v, want ErrNoActiveSession (relay, not ErrSplitMode)", err)
	}
	if _, err := ctl.SetAllMute(context.Background(), tenantID, true); !errors.Is(err, session.ErrNoActiveSession) {
		t.Errorf("SetAllMute err = %v, want ErrNoActiveSession (relay, not ErrSplitMode)", err)
	}
	if err := ctl.ReplayHighlight(context.Background(), tenantID, "clip-key"); !errors.Is(err, session.ErrSplitMode) {
		t.Errorf("ReplayHighlight err = %v, want ErrSplitMode", err)
	}
	if ids := ctl.MutedAgentIDs(tenantID); ids != nil {
		t.Errorf("MutedAgentIDs = %v, want nil", ids)
	}
	if sp := ctl.Spend(tenantID); sp != (spend.Status{}) {
		t.Errorf("Spend = %+v, want zero", sp)
	}
}

// TestIntentControl_StartMapsWorkerFailCode covers #483 M4: a worker's typed
// Start refusal crosses the claim plane as a fail code in last_error; the web
// tier's Start must re-map it to the SAME sentinel (here ErrDiscordNotConfigured)
// so the RPC layer answers CodeFailedPrecondition with the actionable message the
// -mode all path gives — never a flattened CodeInternal "internal error".
func TestIntentControl_StartMapsWorkerFailCode(t *testing.T) {
	store := newFakeControlStore()
	// Simulate the worker: the intent fails with the encoded typed refusal the
	// ClaimLoop records (EncodeStartFailure) as soon as the poll first reads it.
	store.onGet = func(i *storage.VoiceSessionIntent) {
		if i.Status == storage.VoiceIntentPending {
			now := time.Now()
			i.Status = storage.VoiceIntentFailed
			i.LastError = session.EncodeStartFailure(session.ErrDiscordNotConfigured)
			i.EndedAt = &now
		}
	}
	ctl := newIntentControl(t, store)

	_, err := ctl.Start(context.Background(), uuid.New(), uuid.New(), "")
	if !errors.Is(err, session.ErrDiscordNotConfigured) {
		t.Fatalf("Start err = %v, want the re-mapped session.ErrDiscordNotConfigured sentinel", err)
	}
}

// TestIntentControl_StopReapsDeadWorker covers #483 L1 (the Stop sibling of the
// zero-worker Start escape): a Stop against a dead worker's claimed/live intent —
// stale heartbeat, no tick will ever sweep it — must reap the row, close its
// orphaned 'running' voice_sessions row, and RESOLVE instead of polling out its
// budget into ErrStopPending forever.
func TestIntentControl_StopReapsDeadWorker(t *testing.T) {
	store := newFakeControlStore()
	tenantID := uuid.New()
	intent := store.add(tenantID, uuid.New())

	// A worker claimed the intent, drove it live with a bound running row, then
	// died: its heartbeat goes stale.
	if _, err := store.ClaimVoiceSessionIntent(context.Background(), "dead-worker"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	vsID := uuid.New()
	store.putSession(storage.VoiceSession{ID: vsID, Status: storage.VoiceSessionRunning})
	if _, err := store.MarkVoiceSessionIntentLive(context.Background(), intent.ID, "dead-worker", vsID); err != nil {
		t.Fatalf("mark live: %v", err)
	}
	store.markStaleHeartbeat(intent.ID)

	ctl := newIntentControl(t, store)
	vs, err := ctl.Stop(context.Background(), tenantID)
	if err != nil {
		t.Fatalf("Stop against a dead worker's intent = %v, want a resolved stop (reap escape)", err)
	}
	if got := store.get(intent.ID).Status; got != storage.VoiceIntentDead {
		t.Fatalf("intent status after Stop = %q, want dead (reaped)", got)
	}
	if vs.ID != vsID || vs.Status == storage.VoiceSessionRunning {
		t.Fatalf("Stop returned row %+v, want the closed voice_sessions row (orphan reconciled)", vs)
	}
}

// addPlanningCall puts a Planning Call's claim-plane row into the store for
// tenantID: claimed, beaten just now, its call reported started. It holds the
// Tenant's voice presence like a session intent does.
func (f *fakeControlStore) addPlanningCall(tenantID, campaignID uuid.UUID) uuid.UUID {
	f.intents_mu().Lock()
	defer f.intents_mu().Unlock()
	now := time.Now()
	call := &storage.VoiceSessionIntent{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID, VoiceChannelID: "200000000000000001",
		Status: storage.VoiceIntentClaimed, InstanceID: "voice-1",
		CreatedAt: now, ClaimedAt: &now, HeartbeatAt: &now,
		Kind: storage.VoiceIntentKindPlanning, ThreadID: uuid.NullUUID{UUID: uuid.New(), Valid: true},
		CallState: "live", CallActivity: "idle",
	}
	f.intents[call.ID] = call
	return call.ID
}

// A Planning Call holds the Tenant's voice presence on the same rows a Voice
// Session does (ADR-0074), but it is not one: every read and control of the
// Voice Session answers as with no session, so StopSession and /glyphoxa end
// never end a call, and a session start is refused with the call's own reason.
func TestIntentControl_APlanningCallIsNotAVoiceSession(t *testing.T) {
	store := newFakeControlStore()
	ctl := newIntentControl(t, store)
	ctx := context.Background()
	tenantID, campaignID := uuid.New(), uuid.New()
	callID := store.addPlanningCall(tenantID, campaignID)

	if _, err := ctl.Stop(ctx, tenantID); !errors.Is(err, session.ErrNoActiveSession) {
		t.Errorf("Stop = %v, want ErrNoActiveSession", err)
	}
	if _, ok, err := ctl.BoundCampaign(ctx, tenantID); ok || err != nil {
		t.Errorf("BoundCampaign = ok %v, err %v; want no bound session", ok, err)
	}
	if _, active, err := ctl.Active(ctx, tenantID); active || err != nil {
		t.Errorf("Active = %v, err %v; want no active session", active, err)
	}
	if _, err := ctl.SetAllMute(ctx, tenantID, true); !errors.Is(err, session.ErrNoActiveSession) {
		t.Errorf("SetAllMute = %v, want ErrNoActiveSession", err)
	}
	if err := ctl.SayAs(ctx, tenantID, uuid.NewString(), "hello"); !errors.Is(err, session.ErrNoActiveSession) {
		t.Errorf("SayAs = %v, want ErrNoActiveSession", err)
	}
	if _, err := ctl.SetScene(ctx, tenantID, uuid.NewString()); !errors.Is(err, session.ErrNoActiveSession) {
		t.Errorf("SetScene = %v, want ErrNoActiveSession", err)
	}
	if ch, ok := ctl.ActiveVoiceChannelID(tenantID); ok {
		t.Errorf("ActiveVoiceChannelID = %q, want none", ch)
	}
	if _, err := ctl.Start(ctx, tenantID, campaignID, ""); !errors.Is(err, session.ErrPlanningCallActive) {
		t.Errorf("Start = %v, want ErrPlanningCallActive", err)
	}

	call := store.get(callID)
	if call.Status != storage.VoiceIntentClaimed || call.StopRequested {
		t.Errorf("the call's row is %q stop_requested=%v, want it untouched", call.Status, call.StopRequested)
	}
	if n := len(store.controls); n != 0 {
		t.Errorf("%d control rows were written against a planning call", n)
	}
}

// The web tier reads a row as a Voice Session only when its kind says so (or
// says nothing, as a row written before the column did). A kind this binary
// does not know is one a later release added while this one still runs: it is
// no Voice Session, and no stop or control of the Voice Session touches it.
func TestIntentControl_OnlyTheSessionKindIsAVoiceSession(t *testing.T) {
	for _, tc := range []struct {
		kind        storage.VoiceIntentKind
		wantSession bool
	}{
		{"", true},
		{storage.VoiceIntentKindSession, true},
		{storage.VoiceIntentKindPlanning, false},
		{"rehearsal", false},
	} {
		t.Run("kind "+string(tc.kind), func(t *testing.T) {
			store := newFakeControlStore()
			ctl := newIntentControl(t, store)
			ctx := context.Background()
			tenantID, campaignID := uuid.New(), uuid.New()
			id := store.addPlanningCall(tenantID, campaignID)
			store.intents_mu().Lock()
			store.intents[id].Kind = tc.kind
			store.intents_mu().Unlock()

			bound, ok, err := ctl.BoundCampaign(ctx, tenantID)
			if err != nil || ok != tc.wantSession || (ok && bound != campaignID) {
				t.Fatalf("BoundCampaign = %s, ok %v, err %v; want ok %v", bound, ok, err, tc.wantSession)
			}
			if tc.wantSession {
				return
			}
			if _, err := ctl.Stop(ctx, tenantID); !errors.Is(err, session.ErrNoActiveSession) {
				t.Errorf("Stop = %v, want ErrNoActiveSession", err)
			}
			if _, err := ctl.SetAllMute(ctx, tenantID, true); !errors.Is(err, session.ErrNoActiveSession) {
				t.Errorf("SetAllMute = %v, want ErrNoActiveSession", err)
			}
			if row := store.get(id); row.Status != storage.VoiceIntentClaimed || row.StopRequested {
				t.Errorf("the row is %q stop_requested=%v, want it untouched", row.Status, row.StopRequested)
			}
			if n := len(store.controls); n != 0 {
				t.Errorf("%d control rows were written against a row that is no Voice Session", n)
			}
		})
	}
}

// A session start still reaps a dead worker's row when that row is a Planning
// Call's, and then goes ahead.
func TestIntentControl_StartReapsAStalePlanningCall(t *testing.T) {
	store := newFakeControlStore()
	ctl := session.NewIntentControl(store, slog.New(slog.DiscardHandler),
		session.IntentControlConfig{Poll: time.Millisecond, StartBudget: 20 * time.Millisecond, StopBudget: time.Second, Expiry: time.Millisecond})
	tenantID, campaignID := uuid.New(), uuid.New()
	callID := store.addPlanningCall(tenantID, campaignID)
	store.markStaleHeartbeat(callID)

	_, err := ctl.Start(context.Background(), tenantID, campaignID, "")
	if !errors.Is(err, session.ErrIntentPending) {
		t.Fatalf("Start err = %v, want ErrIntentPending (reaped, then queued with no worker)", err)
	}
	if got := store.get(callID).Status; got != storage.VoiceIntentDead {
		t.Fatalf("the stale call's row is %q, want dead", got)
	}
}

// offerInFlightStore refuses a session intent the way the store does while a
// Planning Call start of the Tenant is in flight.
type offerInFlightStore struct{ *fakeControlStore }

func (offerInFlightStore) CreateVoiceSessionIntent(context.Context, uuid.UUID, uuid.UUID, string) (storage.VoiceSessionIntent, error) {
	return storage.VoiceSessionIntent{}, storage.ErrPlanningOfferActive
}

// A Planning Call start that is still an unclaimed offer holds no presence
// yet, and refuses a session start all the same: first come, first served.
func TestIntentControl_StartDuringAPlanningCallStart(t *testing.T) {
	ctl := newIntentControl(t, offerInFlightStore{newFakeControlStore()})
	_, err := ctl.Start(context.Background(), uuid.New(), uuid.New(), "")
	if !errors.Is(err, session.ErrPlanningCallActive) {
		t.Fatalf("Start err = %v, want ErrPlanningCallActive", err)
	}
}

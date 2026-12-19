package session_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// These tests pin the web tier's Planning Call control of a split deployment
// (ADR-0074, ADR-0057): what a start, a stop and a status read do to and read
// from the claim-plane rows, against a fake that keeps the row predicates the
// real queries have.

// fakePlanningStore is an in-memory session.PlanningIntentStore. Every write
// is recorded by name, so a test can assert which were issued and which never.
type fakePlanningStore struct {
	mu     sync.Mutex
	rows   map[uuid.UUID]*storage.VoiceSessionIntent
	writes []string

	createErr, getErr, statusErr, liveErr error
	// getErrOnce fails the next GetVoiceSessionIntent only.
	getErrOnce error
	// expireLastError is the last_error the last ExpirePlanningCallOffers was
	// given.
	expireLastError string
	// giveUpCtxDead counts the offer cancels and abandons that arrived on a
	// context that was already over.
	giveUpCtxDead int

	// The hooks run under the lock, before the call they belong to looks at the
	// row: a worker or another request acting in between.
	onGet     func(n int, row *storage.VoiceSessionIntent)
	onCancel  func(row *storage.VoiceSessionIntent)
	onAbandon func(row *storage.VoiceSessionIntent)
	gets      int
}

func newFakePlanningStore() *fakePlanningStore {
	return &fakePlanningStore{rows: map[uuid.UUID]*storage.VoiceSessionIntent{}}
}

// put stores a row as given, filling in an id and a creation time.
func (f *fakePlanningStore) put(row storage.VoiceSessionIntent) uuid.UUID {
	f.mu.Lock()
	defer f.mu.Unlock()
	if row.ID == uuid.Nil {
		row.ID = uuid.New()
	}
	if row.CreatedAt.IsZero() {
		row.CreatedAt = time.Now()
	}
	f.rows[row.ID] = &row
	return row.ID
}

func (f *fakePlanningStore) row(id uuid.UUID) (storage.VoiceSessionIntent, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rows[id]
	if !ok {
		return storage.VoiceSessionIntent{}, false
	}
	return *r, true
}

// only returns the store's one row.
func (f *fakePlanningStore) only(t *testing.T) storage.VoiceSessionIntent {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.rows) != 1 {
		t.Fatalf("the store holds %d rows, want 1", len(f.rows))
	}
	for _, r := range f.rows {
		return *r
	}
	return storage.VoiceSessionIntent{}
}

func (f *fakePlanningStore) wrote() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.writes)
}

func (f *fakePlanningStore) wroteAny(names ...string) bool {
	for _, w := range f.wrote() {
		if slices.Contains(names, w) {
			return true
		}
	}
	return false
}

func holdsPresence(s storage.VoiceSessionIntentStatus) bool {
	return s == storage.VoiceIntentPending || s == storage.VoiceIntentClaimed || s == storage.VoiceIntentLive
}

func settled(s storage.VoiceSessionIntentStatus) bool {
	return s == storage.VoiceIntentDone || s == storage.VoiceIntentFailed || s == storage.VoiceIntentDead
}

func (f *fakePlanningStore) CreatePlanningCallIntent(_ context.Context, tenantID, campaignID, threadID uuid.UUID, voiceChannelID string, openToAll bool) (storage.VoiceSessionIntent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, "create")
	if f.createErr != nil {
		return storage.VoiceSessionIntent{}, f.createErr
	}
	for _, r := range f.rows {
		if r.TenantID == tenantID && r.Status == storage.VoiceIntentOffered {
			return storage.VoiceSessionIntent{}, storage.ErrIntentActive
		}
	}
	row := &storage.VoiceSessionIntent{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID, VoiceChannelID: voiceChannelID,
		Status: storage.VoiceIntentOffered, CreatedAt: time.Now(),
		Kind: storage.VoiceIntentKindPlanning, ThreadID: uuid.NullUUID{UUID: threadID, Valid: true}, OpenToAll: openToAll,
	}
	f.rows[row.ID] = row
	return *row, nil
}

func (f *fakePlanningStore) CancelPlanningCallOffer(ctx context.Context, id uuid.UUID, status storage.VoiceSessionIntentStatus, lastError string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, "cancel:"+string(status))
	if ctx.Err() != nil {
		f.giveUpCtxDead++
		return false, ctx.Err()
	}
	r, ok := f.rows[id]
	if ok && f.onCancel != nil {
		f.onCancel(r)
	}
	if !ok || r.Kind != storage.VoiceIntentKindPlanning || r.Status != storage.VoiceIntentOffered {
		return false, nil
	}
	now := time.Now()
	r.Status, r.LastError, r.EndedAt = status, lastError, &now
	return true, nil
}

func (f *fakePlanningStore) AbandonPlanningCallStart(ctx context.Context, id uuid.UUID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, "abandon")
	if ctx.Err() != nil {
		f.giveUpCtxDead++
		return false, ctx.Err()
	}
	r, ok := f.rows[id]
	if ok && f.onAbandon != nil {
		f.onAbandon(r)
	}
	if !ok || r.Kind != storage.VoiceIntentKindPlanning || r.Status != storage.VoiceIntentClaimed || r.CallState != "" || r.StopRequested {
		return false, nil
	}
	r.StopRequested = true
	return true, nil
}

func (f *fakePlanningStore) ExpirePlanningCallOffers(_ context.Context, tenantID uuid.NullUUID, lastError string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, "expire")
	f.expireLastError = lastError
	var n int64
	for _, r := range f.rows {
		if r.Kind == storage.VoiceIntentKindPlanning && r.Status == storage.VoiceIntentOffered &&
			time.Since(r.CreatedAt) >= storage.PlanningCallOfferTTL && (!tenantID.Valid || r.TenantID == tenantID.UUID) {
			now := time.Now()
			r.Status, r.LastError, r.EndedAt = storage.VoiceIntentFailed, lastError, &now
			n++
		}
	}
	return n, nil
}

func (f *fakePlanningStore) PurgeSettledPlanningCallIntents(context.Context, uuid.NullUUID, time.Duration) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, "purge")
	return 0, nil
}

func (f *fakePlanningStore) GetPlanningCallIntentForTenant(_ context.Context, tenantID uuid.UUID, tombstone time.Duration) (storage.VoiceSessionIntent, time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statusErr != nil {
		return storage.VoiceSessionIntent{}, 0, f.statusErr
	}
	rank := func(r *storage.VoiceSessionIntent) int {
		switch r.Status {
		case storage.VoiceIntentClaimed:
			return 0
		case storage.VoiceIntentOffered:
			return 1
		default:
			return 2
		}
	}
	var found []*storage.VoiceSessionIntent
	for _, r := range f.rows {
		if r.TenantID != tenantID || r.Kind != storage.VoiceIntentKindPlanning {
			continue
		}
		switch {
		case r.Status == storage.VoiceIntentClaimed && (r.CallState != "" || !r.StopRequested),
			r.Status == storage.VoiceIntentOffered && time.Since(r.CreatedAt) < storage.PlanningCallOfferTTL,
			settled(r.Status) && r.CallState != "" && r.EndedAt != nil && time.Since(*r.EndedAt) < tombstone:
			found = append(found, r)
		}
	}
	if len(found) == 0 {
		return storage.VoiceSessionIntent{}, 0, storage.ErrNotFound
	}
	sort.Slice(found, func(i, j int) bool {
		if rank(found[i]) != rank(found[j]) {
			return rank(found[i]) < rank(found[j])
		}
		return found[i].CreatedAt.After(found[j].CreatedAt)
	})
	var beatAge time.Duration
	if found[0].HeartbeatAt != nil {
		beatAge = time.Since(*found[0].HeartbeatAt)
	}
	return *found[0], beatAge, nil
}

func (f *fakePlanningStore) GetVoiceSessionIntent(_ context.Context, id uuid.UUID) (storage.VoiceSessionIntent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return storage.VoiceSessionIntent{}, f.getErr
	}
	if err := f.getErrOnce; err != nil {
		f.getErrOnce = nil
		return storage.VoiceSessionIntent{}, err
	}
	f.gets++
	if r, ok := f.rows[id]; ok && f.onGet != nil {
		f.onGet(f.gets, r)
	}
	r, ok := f.rows[id]
	if !ok {
		return storage.VoiceSessionIntent{}, storage.ErrNotFound
	}
	return *r, nil
}

func (f *fakePlanningStore) GetLiveVoiceSessionIntentForTenant(_ context.Context, tenantID uuid.UUID) (storage.VoiceSessionIntent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.liveErr != nil {
		return storage.VoiceSessionIntent{}, f.liveErr
	}
	for _, r := range f.rows {
		if r.TenantID == tenantID && holdsPresence(r.Status) {
			return *r, nil
		}
	}
	return storage.VoiceSessionIntent{}, storage.ErrNotFound
}

func (f *fakePlanningStore) RequestVoiceSessionStop(_ context.Context, id uuid.UUID) (storage.VoiceSessionIntent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, "stop")
	r, ok := f.rows[id]
	if !ok || !holdsPresence(r.Status) {
		return storage.VoiceSessionIntent{}, storage.ErrNotFound
	}
	r.StopRequested = true
	return *r, nil
}

func (f *fakePlanningStore) ReapVoiceSessionIntentIfExpired(_ context.Context, id uuid.UUID, expiry time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rows[id]
	if !ok || (r.Status != storage.VoiceIntentClaimed && r.Status != storage.VoiceIntentLive) ||
		r.HeartbeatAt == nil || time.Since(*r.HeartbeatAt) < expiry {
		return false, nil
	}
	f.writes = append(f.writes, "reap")
	now := time.Now()
	r.Status, r.EndedAt = storage.VoiceIntentDead, &now
	if r.LastError == "" {
		r.LastError = "worker heartbeat expired"
	}
	return true, nil
}

func (f *fakePlanningStore) ReconcileWorkerOrphanedVoiceSessions(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, "reconcile")
	return 0, nil
}

// planningControlConfig is the control under test with budgets no test runs
// into: whatever a test waits for is done by a hook within a few polls.
func planningControlConfig() session.PlanningIntentControlConfig {
	return session.PlanningIntentControlConfig{
		AcceptStarts: true,
		Poll:         time.Millisecond,
		StartBudget:  10 * time.Second,
		StopBudget:   10 * time.Second,
	}
}

// impatientPlanningControlConfig has budgets that run out at once, for the
// tests of what happens then.
func impatientPlanningControlConfig() session.PlanningIntentControlConfig {
	cfg := planningControlConfig()
	cfg.StartBudget, cfg.StopBudget = 40*time.Millisecond, 40*time.Millisecond
	return cfg
}

func newPlanningControl(store session.PlanningIntentStore, cfg session.PlanningIntentControlConfig) *session.PlanningIntentControl {
	return session.NewPlanningIntentControl(store, slog.New(slog.DiscardHandler), cfg)
}

func ago(d time.Duration) *time.Time {
	t := time.Now().Add(-d)
	return &t
}

// planningRow is a claimed call of tenantID that its host reported started,
// beaten just now.
func planningRow(tenantID uuid.UUID) storage.VoiceSessionIntent {
	return storage.VoiceSessionIntent{
		ID: uuid.New(), TenantID: tenantID, CampaignID: uuid.New(), VoiceChannelID: "200000000000000001",
		Status: storage.VoiceIntentClaimed, InstanceID: "voice-1",
		CreatedAt: time.Now().Add(-time.Minute), ClaimedAt: ago(time.Minute), HeartbeatAt: ago(0),
		Kind: storage.VoiceIntentKindPlanning, ThreadID: uuid.NullUUID{UUID: uuid.New(), Valid: true},
		CallState: "live", CallActivity: "idle",
	}
}

// startArgs is one start's arguments.
type startArgs struct {
	tenant, campaign uuid.UUID
	opts             session.PlanningOptions
}

func newStartArgs() startArgs {
	return startArgs{tenant: uuid.New(), campaign: uuid.New(), opts: session.PlanningOptions{ThreadID: uuid.New(), OpenToAll: true}}
}

func (a startArgs) start(ctx context.Context, ctl *session.PlanningIntentControl) (session.PlanningCall, error) {
	return ctl.StartPlanningCall(ctx, a.tenant, a.campaign, "200000000000000001", a.opts)
}

// claimAndStart is what a Voice Instance does to an offer: claim it and report
// the call started.
func claimAndStart(r *storage.VoiceSessionIntent) {
	if r.Status != storage.VoiceIntentOffered {
		return
	}
	now := time.Now()
	r.Status, r.InstanceID, r.ClaimedAt, r.HeartbeatAt = storage.VoiceIntentClaimed, "voice-1", &now, &now
	r.CallState, r.CallActivity = "connecting", "idle"
}

// claimOnly is a Voice Instance that claimed the offer and is still in
// admission.
func claimOnly(r *storage.VoiceSessionIntent) {
	if r.Status != storage.VoiceIntentOffered {
		return
	}
	now := time.Now()
	r.Status, r.InstanceID, r.ClaimedAt, r.HeartbeatAt = storage.VoiceIntentClaimed, "voice-1", &now, &now
}

func TestPlanningIntentControl_StartsAreOff(t *testing.T) {
	store := newFakePlanningStore()
	cfg := planningControlConfig()
	cfg.AcceptStarts = false
	ctl := newPlanningControl(store, cfg)

	if ctl.PlanningAvailable() {
		t.Error("PlanningAvailable = true with starts switched off")
	}
	_, err := newStartArgs().start(context.Background(), ctl)
	if !errors.Is(err, session.ErrVoiceUnavailable) {
		t.Fatalf("Start err = %v, want ErrVoiceUnavailable", err)
	}
	if w := store.wrote(); len(w) != 0 {
		t.Errorf("a refused start wrote %v, want nothing", w)
	}
	if !newPlanningControl(store, planningControlConfig()).PlanningAvailable() {
		t.Error("PlanningAvailable = false with starts on")
	}
}

// A start is refused at once by whatever holds the Tenant's voice presence,
// with the refusal that names it.
func TestPlanningIntentControl_StartRefusedByTheTenantsPresence(t *testing.T) {
	cases := []struct {
		name    string
		blocker func(tenantID uuid.UUID) storage.VoiceSessionIntent
		want    error
	}{
		{"a voice session is queued", func(id uuid.UUID) storage.VoiceSessionIntent {
			return storage.VoiceSessionIntent{TenantID: id, Status: storage.VoiceIntentPending}
		}, session.ErrSessionActive},
		{"a voice session is live", func(id uuid.UUID) storage.VoiceSessionIntent {
			return storage.VoiceSessionIntent{TenantID: id, Status: storage.VoiceIntentLive, HeartbeatAt: ago(0), Kind: storage.VoiceIntentKindSession}
		}, session.ErrSessionActive},
		{"a planning call runs", planningRow, session.ErrPlanningCallActive},
		{"a planning call is in admission", func(id uuid.UUID) storage.VoiceSessionIntent {
			r := planningRow(id)
			r.CallState, r.CallActivity = "", ""
			return r
		}, session.ErrPlanningCallActive},
		{"an abandoned start is still held by its worker", func(id uuid.UUID) storage.VoiceSessionIntent {
			r := planningRow(id)
			r.CallState, r.CallActivity, r.StopRequested = "", "", true
			return r
		}, session.ErrIntentPending},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakePlanningStore()
			args := newStartArgs()
			store.put(tc.blocker(args.tenant))
			_, err := args.start(context.Background(), newPlanningControl(store, planningControlConfig()))
			if !errors.Is(err, tc.want) {
				t.Fatalf("Start err = %v, want %v", err, tc.want)
			}
			if store.wroteAny("create") {
				t.Error("a start that was refused at once still wrote an offer")
			}
		})
	}
}

// A dead worker's row that still holds the presence is reaped by the start it
// blocks, whichever kind it is, and the start then goes ahead.
func TestPlanningIntentControl_StartReapsAStaleBlocker(t *testing.T) {
	for _, kind := range []storage.VoiceIntentKind{storage.VoiceIntentKindSession, storage.VoiceIntentKindPlanning} {
		t.Run(string(kind), func(t *testing.T) {
			store := newFakePlanningStore()
			args := newStartArgs()
			stale := planningRow(args.tenant)
			stale.Kind, stale.HeartbeatAt = kind, ago(time.Hour)
			staleID := store.put(stale)
			store.onGet = func(_ int, r *storage.VoiceSessionIntent) { claimAndStart(r) }

			call, err := args.start(context.Background(), newPlanningControl(store, planningControlConfig()))
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			if call.ID == staleID || call.State != session.PlanningStateConnecting {
				t.Errorf("Start returned %+v, want the new call, connecting", call)
			}
			if got, _ := store.row(staleID); got.Status != storage.VoiceIntentDead {
				t.Errorf("the stale blocker is %q, want dead", got.Status)
			}
			w := store.wrote()
			reap, reconcile, create := slices.Index(w, "reap"), slices.Index(w, "reconcile"), slices.Index(w, "create")
			if reap < 0 || reconcile < reap || create < reconcile {
				t.Errorf("writes = %v, want reap, then reconcile, then create", w)
			}
		})
	}
}

func TestPlanningIntentControl_StartCollidesWithAnOfferInFlight(t *testing.T) {
	store := newFakePlanningStore()
	args := newStartArgs()
	store.put(storage.VoiceSessionIntent{
		TenantID: args.tenant, Status: storage.VoiceIntentOffered, Kind: storage.VoiceIntentKindPlanning,
	})
	_, err := args.start(context.Background(), newPlanningControl(store, planningControlConfig()))
	if !errors.Is(err, session.ErrPlanningCallActive) {
		t.Fatalf("Start err = %v, want ErrPlanningCallActive", err)
	}
}

// A thread that vanished between the handler's check and the offer is a plain
// failure, not one of the refusals.
func TestPlanningIntentControl_StartOnAVanishedThread(t *testing.T) {
	store := newFakePlanningStore()
	store.createErr = storage.ErrNotFound
	_, err := newStartArgs().start(context.Background(), newPlanningControl(store, planningControlConfig()))
	if err == nil || errors.Is(err, session.ErrPlanningCallActive) || errors.Is(err, session.ErrIntentCancelled) || errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Start err = %v, want a plain error", err)
	}
}

// The start returns as soon as a Voice Instance has claimed the offer and
// reported the call started: the snapshot all Mode returns, connecting.
func TestPlanningIntentControl_StartReturnsTheStartedCall(t *testing.T) {
	store := newFakePlanningStore()
	args := newStartArgs()
	// Stale leftovers of the Tenant are swept first: an offer nobody took.
	old := store.put(storage.VoiceSessionIntent{
		TenantID: args.tenant, Status: storage.VoiceIntentOffered, Kind: storage.VoiceIntentKindPlanning,
		CreatedAt: time.Now().Add(-time.Minute),
	})
	store.onGet = func(n int, r *storage.VoiceSessionIntent) {
		switch n {
		case 2:
			claimOnly(r)
		case 4:
			r.CallState, r.CallActivity, r.VoiceChannelID = "connecting", "idle", "200000000000000009"
		}
	}

	call, err := args.start(context.Background(), newPlanningControl(store, planningControlConfig()))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	row, _ := store.row(call.ID)
	if row.Kind != storage.VoiceIntentKindPlanning || row.CampaignID != args.campaign {
		t.Fatalf("the returned call's row = %+v, want the offer this start wrote", row)
	}
	want := session.PlanningCall{
		ID: row.ID, TenantID: args.tenant, CampaignID: args.campaign, ThreadID: args.opts.ThreadID,
		ChannelID: "200000000000000009", OpenToAll: true,
		State: session.PlanningStateConnecting, Activity: session.PlanningActivityIdle, StartedAt: *row.ClaimedAt,
	}
	if call != want {
		t.Errorf("Start returned %+v, want %+v", call, want)
	}
	if got, _ := store.row(old); got.Status != storage.VoiceIntentFailed {
		t.Errorf("the Tenant's stale offer is %q, want failed", got.Status)
	}
	if sentinel, ok := session.DecodeStartFailure(store.expireLastError); !ok || !errors.Is(sentinel, session.ErrIntentPending) {
		t.Errorf("stale offers were expired with %q, want the worker_pending code", store.expireLastError)
	}
	if w := store.wrote(); len(w) < 3 || w[0] != "expire" || w[1] != "purge" || w[2] != "create" {
		t.Errorf("writes = %v, want expire, purge, create first", w)
	}
}

// A call that started and ended between two polls is returned as ended, with
// its reason, as all Mode would report it one poll later.
func TestPlanningIntentControl_StartOfACallThatAlreadyEnded(t *testing.T) {
	store := newFakePlanningStore()
	store.onGet = func(_ int, r *storage.VoiceSessionIntent) {
		claimAndStart(r)
		now := time.Now()
		r.Status, r.CallState, r.LastError, r.EndedAt = storage.VoiceIntentFailed, "connecting", "failed: could not join the channel", &now
	}
	call, err := newStartArgs().start(context.Background(), newPlanningControl(store, planningControlConfig()))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if call.State != session.PlanningStateEnded || call.EndReason != "failed: could not join the channel" || call.EndedAt.IsZero() {
		t.Errorf("Start returned %+v, want the ended call with its reason", call)
	}
}

// A worker's typed refusal crosses the plane as a fail code and comes back as
// the sentinel all Mode returns; a row that settled without ever starting and
// without a code is a plain failure or a cancelled start.
func TestPlanningIntentControl_StartOutcomeOfARowThatNeverStarted(t *testing.T) {
	sentinels := []error{
		session.ErrSessionActive, session.ErrSessionLimit, session.ErrDiscordNotConfigured,
		session.ErrDiscordTokenMissing, session.ErrDiscordTokenUndecryptable, session.ErrVoiceUnavailable,
		session.ErrPlatformBudgetExhausted, session.ErrAllowanceExhausted, session.ErrManagerClosed,
		session.ErrPlanningCallActive, session.ErrIntentPending,
	}
	finish := func(status storage.VoiceSessionIntentStatus, lastError string) func(int, *storage.VoiceSessionIntent) {
		return func(_ int, r *storage.VoiceSessionIntent) {
			claimOnly(r)
			now := time.Now()
			r.Status, r.LastError, r.EndedAt = status, lastError, &now
		}
	}
	for _, sentinel := range sentinels {
		t.Run("coded "+sentinel.Error(), func(t *testing.T) {
			store := newFakePlanningStore()
			store.onGet = finish(storage.VoiceIntentFailed, session.EncodeStartFailure(sentinel))
			_, err := newStartArgs().start(context.Background(), newPlanningControl(store, planningControlConfig()))
			if !errors.Is(err, sentinel) {
				t.Fatalf("Start err = %v, want %v", err, sentinel)
			}
		})
	}

	plain := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("Start succeeded")
		}
		for _, s := range append(sentinels, session.ErrIntentCancelled) {
			if errors.Is(err, s) {
				t.Fatalf("Start err = %v, want a plain error", err)
			}
		}
	}
	t.Run("failed without a code", func(t *testing.T) {
		store := newFakePlanningStore()
		store.onGet = finish(storage.VoiceIntentFailed, "admission timed out")
		_, err := newStartArgs().start(context.Background(), newPlanningControl(store, planningControlConfig()))
		plain(t, err)
		if !strings.Contains(err.Error(), "admission timed out") {
			t.Errorf("Start err = %v, want it to carry the worker's message", err)
		}
	})
	t.Run("reaped dead", func(t *testing.T) {
		store := newFakePlanningStore()
		store.onGet = finish(storage.VoiceIntentDead, "worker heartbeat expired")
		_, err := newStartArgs().start(context.Background(), newPlanningControl(store, planningControlConfig()))
		plain(t, err)
	})
	t.Run("done", func(t *testing.T) {
		store := newFakePlanningStore()
		store.onGet = finish(storage.VoiceIntentDone, "stopped")
		_, err := newStartArgs().start(context.Background(), newPlanningControl(store, planningControlConfig()))
		if !errors.Is(err, session.ErrIntentCancelled) {
			t.Fatalf("Start err = %v, want ErrIntentCancelled", err)
		}
	})
	t.Run("the row is gone", func(t *testing.T) {
		store := newFakePlanningStore()
		store.onGet = func(_ int, r *storage.VoiceSessionIntent) { delete(store.rows, r.ID) }
		_, err := newStartArgs().start(context.Background(), newPlanningControl(store, planningControlConfig()))
		if !errors.Is(err, session.ErrIntentCancelled) {
			t.Fatalf("Start err = %v, want ErrIntentCancelled", err)
		}
	})
}

// While the offer is unclaimed and something else took the Tenant's presence,
// the start withdraws its offer and answers with what blocks it.
func TestPlanningIntentControl_StartYieldsToAPresenceThatWon(t *testing.T) {
	for _, tc := range []struct {
		kind storage.VoiceIntentKind
		want error
		code string
	}{
		{storage.VoiceIntentKindSession, session.ErrSessionActive, "code=session_active"},
		{storage.VoiceIntentKindPlanning, session.ErrPlanningCallActive, "code=planning_call_active"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			store := newFakePlanningStore()
			args := newStartArgs()
			var offerID uuid.UUID
			store.onGet = func(n int, r *storage.VoiceSessionIntent) {
				if n == 1 {
					offerID = r.ID
					winner := planningRow(args.tenant)
					winner.Kind = tc.kind
					store.rows[winner.ID] = &winner
				}
			}
			_, err := args.start(context.Background(), newPlanningControl(store, planningControlConfig()))
			if !errors.Is(err, tc.want) {
				t.Fatalf("Start err = %v, want %v", err, tc.want)
			}
			offer, _ := store.row(offerID)
			if offer.Status != storage.VoiceIntentFailed || !strings.HasPrefix(offer.LastError, tc.code) {
				t.Errorf("the offer is %q / %q, want failed with %s", offer.Status, offer.LastError, tc.code)
			}
		})
	}
}

// If the withdrawal does not apply the offer was claimed in the meantime (the
// presence the start saw is its own call): it keeps waiting for that call.
func TestPlanningIntentControl_StartKeepsWaitingWhenTheWithdrawalLoses(t *testing.T) {
	store := newFakePlanningStore()
	args := newStartArgs()
	store.onGet = func(n int, r *storage.VoiceSessionIntent) {
		switch n {
		case 1:
			blocker := storage.VoiceSessionIntent{
				ID: uuid.New(), TenantID: args.tenant, Status: storage.VoiceIntentPending, Kind: storage.VoiceIntentKindSession,
			}
			store.rows[blocker.ID] = &blocker
		case 3:
			r.CallState, r.CallActivity = "connecting", "idle"
		}
	}
	store.onCancel = func(r *storage.VoiceSessionIntent) {
		// The claim lands between the start's read and its cancel, and the
		// session start that was in the way is gone again.
		claimOnly(r)
		for id, other := range store.rows {
			if id != r.ID {
				other.Status = storage.VoiceIntentDone
			}
		}
	}
	call, err := args.start(context.Background(), newPlanningControl(store, planningControlConfig()))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if call.State != session.PlanningStateConnecting {
		t.Errorf("Start returned %+v, want the started call", call)
	}
}

// No Voice Instance took the offer within the budget: it is withdrawn and the
// start answers worker_pending.
func TestPlanningIntentControl_StartBudgetWithAnUnclaimedOffer(t *testing.T) {
	store := newFakePlanningStore()
	cfg := impatientPlanningControlConfig()
	outcomes := &outcomeLog{}
	cfg.Metrics = outcomes
	ctl := newPlanningControl(store, cfg)
	_, err := newStartArgs().start(context.Background(), ctl)
	if !errors.Is(err, session.ErrIntentPending) {
		t.Fatalf("Start err = %v, want ErrIntentPending", err)
	}
	offer := store.only(t)
	if offer.Status != storage.VoiceIntentFailed || !strings.HasPrefix(offer.LastError, "code=worker_pending") {
		t.Errorf("the offer is %q / %q, want failed with code=worker_pending", offer.Status, offer.LastError)
	}
	// Nobody claimed the offer and this side settled it: the one place that
	// is counted when the web tier's give-up gets there before a sweep.
	if got := outcomes.all(); !slices.Equal(got, []string{"expired"}) {
		t.Errorf("outcomes counted = %v, want one expired", got)
	}
	if _, ok, err := ctl.PlanningCallStatusContext(context.Background(), offer.TenantID); ok || err != nil {
		t.Errorf("a start that was given up reports a call (ok %v, err %v)", ok, err)
	}
}

// The budget ends while a Voice Instance is still in admission: the start is
// abandoned in one write, after which no call can be reported for the row.
func TestPlanningIntentControl_StartBudgetDuringAdmission(t *testing.T) {
	store := newFakePlanningStore()
	store.onGet = func(_ int, r *storage.VoiceSessionIntent) { claimOnly(r) }
	ctl := newPlanningControl(store, impatientPlanningControlConfig())
	_, err := newStartArgs().start(context.Background(), ctl)
	if !errors.Is(err, session.ErrIntentPending) {
		t.Fatalf("Start err = %v, want ErrIntentPending", err)
	}
	row := store.only(t)
	if row.Status != storage.VoiceIntentClaimed || !row.StopRequested || row.CallState != "" {
		t.Errorf("the row is %q stop_requested=%v call_state=%q, want claimed and abandoned", row.Status, row.StopRequested, row.CallState)
	}
	if store.wroteAny("stop") {
		t.Error("the give-up used the session stop, which would also flag a call that has started")
	}
	if _, ok, err := ctl.PlanningCallStatusContext(context.Background(), row.TenantID); ok || err != nil {
		t.Errorf("an abandoned start reports a call (ok %v, err %v)", ok, err)
	}
	if _, err := ctl.StopPlanningCall(context.Background(), row.TenantID); !errors.Is(err, session.ErrNoPlanningCall) {
		t.Errorf("Stop of an abandoned start = %v, want ErrNoPlanningCall", err)
	}
}

// The worker's mark-started commits between the start's last poll and its
// abandon: the abandon matches nothing, and the start reports the call it
// finds instead of refusing a call that is running.
func TestPlanningIntentControl_StartBudgetLosesToMarkStarted(t *testing.T) {
	store := newFakePlanningStore()
	store.onGet = func(_ int, r *storage.VoiceSessionIntent) { claimOnly(r) }
	store.onAbandon = func(r *storage.VoiceSessionIntent) { r.CallState, r.CallActivity = "connecting", "idle" }

	call, err := newStartArgs().start(context.Background(), newPlanningControl(store, impatientPlanningControlConfig()))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	row := store.only(t)
	if call.ID != row.ID || call.State != session.PlanningStateConnecting {
		t.Errorf("Start returned %+v, want the started call %s", call, row.ID)
	}
	if row.StopRequested || store.wroteAny("stop") {
		t.Errorf("the started call was flagged to stop (stop_requested %v, writes %v)", row.StopRequested, store.wrote())
	}
}

// A stop got to the row before the start's budget ended: the start is
// cancelled, not pending.
func TestPlanningIntentControl_StartBudgetAfterAStop(t *testing.T) {
	store := newFakePlanningStore()
	store.onGet = func(_ int, r *storage.VoiceSessionIntent) {
		claimOnly(r)
		r.StopRequested = true
	}
	_, err := newStartArgs().start(context.Background(), newPlanningControl(store, impatientPlanningControlConfig()))
	if !errors.Is(err, session.ErrIntentCancelled) {
		t.Fatalf("Start err = %v, want ErrIntentCancelled", err)
	}
}

// "expired" counts an offer nobody claimed whose start budget ran out. A start
// given up for any other reason is not one: the offer was claimed, the caller
// went away, or the plane could not be read.
func TestPlanningIntentControl_OnlyAnUnclaimedOfferRunningOutCountsExpired(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cfg   session.PlanningIntentControlConfig
		setup func(store *fakePlanningStore, cancel context.CancelFunc)
	}{
		{"the budget ends during admission", impatientPlanningControlConfig(), func(store *fakePlanningStore, _ context.CancelFunc) {
			store.onGet = func(_ int, r *storage.VoiceSessionIntent) { claimOnly(r) }
		}},
		{"a Voice Instance's sweep expired the offer first", impatientPlanningControlConfig(), func(store *fakePlanningStore, _ context.CancelFunc) {
			store.onCancel = func(r *storage.VoiceSessionIntent) {
				now := time.Now()
				r.Status, r.LastError, r.EndedAt = storage.VoiceIntentFailed, session.EncodeStartFailure(session.ErrIntentPending), &now
			}
		}},
		{"the caller went away", planningControlConfig(), func(store *fakePlanningStore, cancel context.CancelFunc) {
			store.onGet = func(n int, _ *storage.VoiceSessionIntent) {
				if n == 2 {
					cancel()
				}
			}
		}},
		{"a poll failed", planningControlConfig(), func(store *fakePlanningStore, _ context.CancelFunc) {
			store.getErrOnce = errors.New("connection reset")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakePlanningStore()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tc.setup(store, cancel)
			outcomes := &outcomeLog{}
			tc.cfg.Metrics = outcomes
			if _, err := newStartArgs().start(ctx, newPlanningControl(store, tc.cfg)); err == nil {
				t.Fatal("Start succeeded, want the start given up")
			}
			if got := outcomes.all(); len(got) != 0 {
				t.Errorf("outcomes counted = %v, want none", got)
			}
		})
	}
}

// An offer a dead web pod left behind and the Tenant's next start settles is
// counted expired by that start, once per offer, so the sum over all pods
// counts every unclaimed offer exactly once.
func TestPlanningIntentControl_SweepCountsTheOrphansItExpires(t *testing.T) {
	store := newFakePlanningStore()
	args := newStartArgs()
	for range 2 {
		store.put(storage.VoiceSessionIntent{
			TenantID: args.tenant, Status: storage.VoiceIntentOffered, Kind: storage.VoiceIntentKindPlanning,
			CreatedAt: time.Now().Add(-time.Minute),
		})
	}
	store.onGet = func(n int, r *storage.VoiceSessionIntent) {
		if n == 1 {
			claimAndStart(r)
		}
	}
	cfg := planningControlConfig()
	outcomes := &outcomeLog{}
	cfg.Metrics = outcomes
	if _, err := args.start(context.Background(), newPlanningControl(store, cfg)); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got := outcomes.all(); len(got) != 2 || got[0] != "expired" || got[1] != "expired" {
		t.Errorf("outcomes counted = %v, want expired twice", got)
	}
}

// A failed poll gives the start up before it returns, on a context of its own.
func TestPlanningIntentControl_StartPollError(t *testing.T) {
	store := newFakePlanningStore()
	boom := errors.New("connection reset")
	store.getErr = boom
	_, err := newStartArgs().start(context.Background(), newPlanningControl(store, planningControlConfig()))
	if !errors.Is(err, boom) {
		t.Fatalf("Start err = %v, want it to wrap the poll error", err)
	}
	if offer := store.only(t); offer.Status != storage.VoiceIntentFailed {
		t.Errorf("the offer is %q after a failed poll, want failed", offer.Status)
	}
}

// A poll fails just as the Voice Instance reports the call started: the
// give-up finds the call running, and a caller that is still there is answered
// with it. An error would deny a call that is on the air.
func TestPlanningIntentControl_StartPollErrorAfterTheCallStarted(t *testing.T) {
	store := newFakePlanningStore()
	store.getErrOnce = errors.New("connection reset")
	store.onCancel = claimAndStart

	call, err := newStartArgs().start(context.Background(), newPlanningControl(store, planningControlConfig()))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	row := store.only(t)
	if call.ID != row.ID || call.State != session.PlanningStateConnecting {
		t.Errorf("Start returned %+v, want the started call %s", call, row.ID)
	}
	if row.StopRequested || store.wroteAny("stop") {
		t.Errorf("the started call was flagged to stop (stop_requested %v, writes %v)", row.StopRequested, store.wrote())
	}
}

// The same race with the caller gone: nobody is there to be answered, so the
// request's own error stands.
func TestPlanningIntentControl_StartPollErrorAfterTheCallStartedCallerGone(t *testing.T) {
	store := newFakePlanningStore()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store.getErrOnce = errors.New("connection reset")
	store.onCancel = func(r *storage.VoiceSessionIntent) {
		claimAndStart(r)
		cancel()
	}
	_, err := newStartArgs().start(ctx, newPlanningControl(store, planningControlConfig()))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Start err = %v, want context.Canceled", err)
	}
}

// A caller that went away gives the start up too, on a context that outlives
// the request, and gets its own context's error whatever the give-up found.
func TestPlanningIntentControl_StartCallerGone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		claim bool
		check func(*testing.T, storage.VoiceSessionIntent)
	}{
		{"offer unclaimed", false, func(t *testing.T, r storage.VoiceSessionIntent) {
			if r.Status != storage.VoiceIntentFailed {
				t.Errorf("the offer is %q, want failed", r.Status)
			}
		}},
		{"in admission", true, func(t *testing.T, r storage.VoiceSessionIntent) {
			if !r.StopRequested {
				t.Error("the claimed start was not abandoned")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakePlanningStore()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			store.onGet = func(n int, r *storage.VoiceSessionIntent) {
				if tc.claim {
					claimOnly(r)
				}
				if n == 2 {
					cancel()
				}
			}
			_, err := newStartArgs().start(ctx, newPlanningControl(store, planningControlConfig()))
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Start err = %v, want context.Canceled", err)
			}
			tc.check(t, store.only(t))
			if store.giveUpCtxDead != 0 {
				t.Errorf("%d give-up writes ran on the cancelled request context", store.giveUpCtxDead)
			}
		})
	}
}

func TestPlanningIntentControl_StopWithoutACall(t *testing.T) {
	store := newFakePlanningStore()
	tenantID := uuid.New()
	ctl := newPlanningControl(store, planningControlConfig())
	if _, err := ctl.StopPlanningCall(context.Background(), tenantID); !errors.Is(err, session.ErrNoPlanningCall) {
		t.Errorf("Stop with no row = %v, want ErrNoPlanningCall", err)
	}

	ended := planningRow(tenantID)
	ended.Status, ended.LastError, ended.EndedAt = storage.VoiceIntentDone, "stopped", ago(time.Minute)
	store.put(ended)
	// A Voice Session is not a call and is left alone.
	other := uuid.New()
	store.put(storage.VoiceSessionIntent{TenantID: other, Status: storage.VoiceIntentLive, HeartbeatAt: ago(0)})
	for _, id := range []uuid.UUID{tenantID, other} {
		if _, err := ctl.StopPlanningCall(context.Background(), id); !errors.Is(err, session.ErrNoPlanningCall) {
			t.Errorf("Stop = %v, want ErrNoPlanningCall", err)
		}
	}
	if w := store.wrote(); len(w) != 0 {
		t.Errorf("a stop with nothing to stop wrote %v", w)
	}
}

// An offer no Voice Instance has claimed is cancelled outright.
func TestPlanningIntentControl_StopOfAnUnclaimedOffer(t *testing.T) {
	store := newFakePlanningStore()
	tenantID := uuid.New()
	id := store.put(storage.VoiceSessionIntent{
		TenantID: tenantID, CampaignID: uuid.New(), Status: storage.VoiceIntentOffered,
		Kind: storage.VoiceIntentKindPlanning, ThreadID: uuid.NullUUID{UUID: uuid.New(), Valid: true},
	})
	call, err := newPlanningControl(store, planningControlConfig()).StopPlanningCall(context.Background(), tenantID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if call.ID != id || call.State != session.PlanningStateEnded || call.EndReason != session.PlanningEndStopped || call.EndedAt.IsZero() {
		t.Errorf("Stop returned %+v, want the offer ended as stopped", call)
	}
	if row, _ := store.row(id); row.Status != storage.VoiceIntentDone || row.LastError != session.PlanningEndStopped {
		t.Errorf("the offer is %q / %q, want done / stopped", row.Status, row.LastError)
	}
}

// A Voice Instance claims the offer just before the stop's cancel: the stop
// goes on as for a claimed call.
func TestPlanningIntentControl_StopOfAnOfferThatWasJustClaimed(t *testing.T) {
	store := newFakePlanningStore()
	tenantID := uuid.New()
	id := store.put(storage.VoiceSessionIntent{
		TenantID: tenantID, Status: storage.VoiceIntentOffered, Kind: storage.VoiceIntentKindPlanning,
	})
	store.onCancel = claimAndStart
	store.onGet = func(_ int, r *storage.VoiceSessionIntent) {
		if r.StopRequested {
			now := time.Now()
			r.Status, r.LastError, r.EndedAt = storage.VoiceIntentDone, "stopped", &now
		}
	}
	call, err := newPlanningControl(store, planningControlConfig()).StopPlanningCall(context.Background(), tenantID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if call.ID != id || call.State != session.PlanningStateEnded || call.EndReason != session.PlanningEndStopped {
		t.Errorf("Stop returned %+v, want the call ended as stopped", call)
	}
	if !store.wroteAny("stop") {
		t.Error("the claimed call was never flagged to stop")
	}
}

// A running call is flagged, and the stop waits for its host to finish the
// row. It works with new starts switched off, and reports the reason the host
// recorded.
func TestPlanningIntentControl_StopOfARunningCall(t *testing.T) {
	store := newFakePlanningStore()
	tenantID := uuid.New()
	id := store.put(planningRow(tenantID))
	store.onGet = func(n int, r *storage.VoiceSessionIntent) {
		if n == 3 && r.StopRequested {
			now := time.Now()
			r.Status, r.LastError, r.EndedAt = storage.VoiceIntentDone, "spend_cap_hard: the session's spend cap was reached", &now
		}
	}
	cfg := planningControlConfig()
	cfg.AcceptStarts = false
	call, err := newPlanningControl(store, cfg).StopPlanningCall(context.Background(), tenantID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	row, _ := store.row(id)
	if call.ID != id || call.State != session.PlanningStateEnded || !call.EndedAt.Equal(*row.EndedAt) ||
		call.EndReason != "spend_cap_hard: the session's spend cap was reached" {
		t.Errorf("Stop returned %+v, want the call ended with the host's reason", call)
	}
	if store.wroteAny("reap") {
		t.Error("a call with a fresh beat was reaped")
	}
}

// A call whose host is gone is reaped by the stop, which is what frees the
// Tenant's presence when no worker is left to do it.
func TestPlanningIntentControl_StopReapsADeadHostsCall(t *testing.T) {
	store := newFakePlanningStore()
	tenantID := uuid.New()
	stale := planningRow(tenantID)
	stale.HeartbeatAt = ago(time.Minute)
	id := store.put(stale)

	call, err := newPlanningControl(store, planningControlConfig()).StopPlanningCall(context.Background(), tenantID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if call.ID != id || call.State != session.PlanningStateEnded || call.EndReason != session.PlanningEndWorkerLost {
		t.Errorf("Stop returned %+v, want the call ended as worker lost", call)
	}
	if row, _ := store.row(id); row.Status != storage.VoiceIntentDead {
		t.Errorf("the row is %q, want dead", row.Status)
	}
	if w := store.wrote(); !slices.Contains(w, "reconcile") || slices.Contains(w, "stop") {
		t.Errorf("writes = %v, want a reap with its reconcile and no stop flag", w)
	}
}

// The host does not confirm within the budget: an error, never a call
// reported as ended that may still be running. The flag stays set.
func TestPlanningIntentControl_StopBudget(t *testing.T) {
	store := newFakePlanningStore()
	tenantID := uuid.New()
	id := store.put(planningRow(tenantID))
	_, err := newPlanningControl(store, impatientPlanningControlConfig()).StopPlanningCall(context.Background(), tenantID)
	if !errors.Is(err, session.ErrStopPending) {
		t.Fatalf("Stop err = %v, want ErrStopPending", err)
	}
	if row, _ := store.row(id); !row.StopRequested || row.Status != storage.VoiceIntentClaimed {
		t.Errorf("the row is %q stop_requested=%v, want claimed and flagged", row.Status, row.StopRequested)
	}
}

// The host dies after the stop was flagged, with no other Voice Instance to
// reap its row: when the budget ends the beat has run out, so the stop reaps
// the row itself and answers the call as ended. stop_pending would leave the
// Tenant's presence taken by a call nobody hosts.
func TestPlanningIntentControl_StopBudgetReapsAHostThatDiedMeanwhile(t *testing.T) {
	store := newFakePlanningStore()
	tenantID := uuid.New()
	id := store.put(planningRow(tenantID))
	store.onGet = func(_ int, r *storage.VoiceSessionIntent) { r.HeartbeatAt = ago(time.Minute) }

	call, err := newPlanningControl(store, impatientPlanningControlConfig()).StopPlanningCall(context.Background(), tenantID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if call.ID != id || call.State != session.PlanningStateEnded || call.EndReason != session.PlanningEndWorkerLost {
		t.Errorf("Stop returned %+v, want the call ended as worker lost", call)
	}
	if row, _ := store.row(id); row.Status != storage.VoiceIntentDead {
		t.Errorf("the row is %q, want dead", row.Status)
	}
	if w := store.wrote(); !slices.Contains(w, "stop") || !slices.Contains(w, "reconcile") {
		t.Errorf("writes = %v, want the stop flag, then a reap with its reconcile", w)
	}
}

// A stop that lands while the call is still starting ends as "stopped"
// whatever became of the start: a start refusal or a reap is not the end
// reason of a call.
func TestPlanningIntentControl_StopDuringAdmission(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    storage.VoiceSessionIntentStatus
		lastError string
	}{
		{"the worker refuses the start", storage.VoiceIntentFailed, session.EncodeStartFailure(session.ErrAllowanceExhausted)},
		{"the worker is reaped", storage.VoiceIntentDead, "worker heartbeat expired"},
		{"the worker honours the stop", storage.VoiceIntentDone, "stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakePlanningStore()
			tenantID := uuid.New()
			inAdmission := planningRow(tenantID)
			inAdmission.CallState, inAdmission.CallActivity = "", ""
			id := store.put(inAdmission)
			store.onGet = func(_ int, r *storage.VoiceSessionIntent) {
				now := time.Now()
				r.Status, r.LastError, r.EndedAt = tc.status, tc.lastError, &now
			}
			call, err := newPlanningControl(store, planningControlConfig()).StopPlanningCall(context.Background(), tenantID)
			if err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if call.ID != id || call.State != session.PlanningStateEnded || call.EndReason != session.PlanningEndStopped || call.EndedAt.IsZero() {
				t.Errorf("Stop returned %+v, want the call ended as stopped", call)
			}
		})
	}

	t.Run("the row is gone", func(t *testing.T) {
		store := newFakePlanningStore()
		tenantID := uuid.New()
		id := store.put(planningRow(tenantID))
		store.onGet = func(_ int, r *storage.VoiceSessionIntent) { delete(store.rows, r.ID) }
		call, err := newPlanningControl(store, planningControlConfig()).StopPlanningCall(context.Background(), tenantID)
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if call.ID != id || call.State != session.PlanningStateEnded || call.EndReason != session.PlanningEndStopped {
			t.Errorf("Stop returned %+v, want the call ended as stopped", call)
		}
	})
}

// The row a status read finds becomes the call it reports. The mapping is a
// function of the row, the age of its beat and the config alone.
func TestPlanningIntentControl_RowMapping(t *testing.T) {
	ctl := newPlanningControl(newFakePlanningStore(), session.PlanningIntentControlConfig{})
	const expiry, tombstone = 30 * time.Second, 10 * time.Minute // the defaults
	base := planningRow(uuid.New())
	beat := time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)
	ended := beat.Add(time.Minute)
	base.HeartbeatAt = &beat

	type want struct {
		ok       bool
		state    session.PlanningState
		activity session.PlanningActivity
		reason   string
		endedAt  time.Time
	}
	running := func(s session.PlanningState, a session.PlanningActivity) want {
		return want{ok: true, state: s, activity: a}
	}
	over := func(reason string, at time.Time) want {
		return want{ok: true, state: session.PlanningStateEnded, activity: session.PlanningActivityIdle, reason: reason, endedAt: at}
	}
	cases := []struct {
		name    string
		edit    func(*storage.VoiceSessionIntent)
		beatAge time.Duration
		want    want
	}{
		{"offered", func(r *storage.VoiceSessionIntent) {
			r.Status, r.CallState, r.CallActivity, r.ClaimedAt, r.HeartbeatAt = storage.VoiceIntentOffered, "", "", nil, nil
		}, 0, running(session.PlanningStateConnecting, session.PlanningActivityIdle)},
		{"claimed, in admission", func(r *storage.VoiceSessionIntent) { r.CallState, r.CallActivity = "", "" },
			time.Second, running(session.PlanningStateConnecting, session.PlanningActivityIdle)},
		{"claimed, abandoned in admission", func(r *storage.VoiceSessionIntent) { r.CallState, r.StopRequested = "", true },
			time.Second, want{}},
		{"connecting", func(r *storage.VoiceSessionIntent) { r.CallState = "connecting" },
			time.Second, running(session.PlanningStateConnecting, session.PlanningActivityIdle)},
		{"waiting", func(r *storage.VoiceSessionIntent) { r.CallState = "waiting" },
			time.Second, running(session.PlanningStateWaiting, session.PlanningActivityIdle)},
		{"waiting never reports an activity", func(r *storage.VoiceSessionIntent) { r.CallState, r.CallActivity = "waiting", "answering" },
			time.Second, running(session.PlanningStateWaiting, session.PlanningActivityIdle)},
		{"live and idle", nil, time.Second, running(session.PlanningStateLive, session.PlanningActivityIdle)},
		{"live and thinking", func(r *storage.VoiceSessionIntent) { r.CallActivity = "thinking" },
			time.Second, running(session.PlanningStateLive, session.PlanningActivityThinking)},
		{"live and answering", func(r *storage.VoiceSessionIntent) { r.CallActivity = "answering" },
			time.Second, running(session.PlanningStateLive, session.PlanningActivityAnswering)},
		{"an activity this binary does not know", func(r *storage.VoiceSessionIntent) { r.CallActivity = "dreaming" },
			time.Second, running(session.PlanningStateLive, session.PlanningActivityIdle)},
		{"an activity mirrored too long ago", func(r *storage.VoiceSessionIntent) { r.CallActivity = "answering" },
			5 * time.Second, running(session.PlanningStateLive, session.PlanningActivityIdle)},
		{"an activity of a call that is being stopped", func(r *storage.VoiceSessionIntent) { r.CallActivity, r.StopRequested = "answering", true },
			time.Second, running(session.PlanningStateLive, session.PlanningActivityIdle)},
		{"a state this binary does not know", func(r *storage.VoiceSessionIntent) { r.CallState = "paused" },
			time.Second, running(session.PlanningStateConnecting, session.PlanningActivityIdle)},
		{"beat exactly at the expiry", nil, expiry, running(session.PlanningStateLive, session.PlanningActivityIdle)},
		{"beat past the expiry", func(r *storage.VoiceSessionIntent) { r.CallActivity = "answering" },
			expiry + time.Second, over(session.PlanningEndWorkerLost, beat.Add(expiry))},
		{"in admission, beat past the expiry", func(r *storage.VoiceSessionIntent) { r.CallState = "" },
			expiry + time.Second, want{}},
		{"beat past the expiry and the tombstone", nil, expiry + tombstone + time.Second, want{}},
		{"done with a reason", func(r *storage.VoiceSessionIntent) {
			r.Status, r.LastError, r.EndedAt = storage.VoiceIntentDone, "idle_no_audio: nobody spoke for 15m0s", &ended
		}, time.Hour, over("idle_no_audio: nobody spoke for 15m0s", ended)},
		{"done without a reason", func(r *storage.VoiceSessionIntent) {
			r.Status, r.LastError, r.EndedAt = storage.VoiceIntentDone, "", &ended
		}, time.Hour, over(session.PlanningEndStopped, ended)},
		{"failed", func(r *storage.VoiceSessionIntent) {
			r.Status, r.LastError, r.EndedAt = storage.VoiceIntentFailed, session.PlanningEndPlaneLost, &ended
		}, time.Hour, over(session.PlanningEndPlaneLost, ended)},
		{"dead", func(r *storage.VoiceSessionIntent) {
			r.Status, r.LastError, r.EndedAt = storage.VoiceIntentDead, "worker heartbeat expired", &ended
		}, time.Hour, over(session.PlanningEndWorkerLost, ended)},
		{"settled without ever starting", func(r *storage.VoiceSessionIntent) {
			r.Status, r.CallState, r.LastError, r.EndedAt = storage.VoiceIntentFailed, "", "code=worker_pending: x", &ended
		}, time.Hour, want{}},
		{"a voice session's row", func(r *storage.VoiceSessionIntent) {
			r.Kind, r.Status = storage.VoiceIntentKindSession, storage.VoiceIntentLive
		},
			time.Second, want{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := base
			if tc.edit != nil {
				tc.edit(&row)
			}
			call, ok := ctl.PlanningCallFromRowForTest(row, tc.beatAge)
			if ok != tc.want.ok {
				t.Fatalf("reported = %v, want %v (call %+v)", ok, tc.want.ok, call)
			}
			if !ok {
				return
			}
			if call.State != tc.want.state || call.Activity != tc.want.activity || call.EndReason != tc.want.reason || !call.EndedAt.Equal(tc.want.endedAt) {
				t.Errorf("call = state %q activity %q reason %q ended %v, want %q %q %q %v",
					call.State, call.Activity, call.EndReason, call.EndedAt, tc.want.state, tc.want.activity, tc.want.reason, tc.want.endedAt)
			}
			wantStart := row.CreatedAt
			if row.ClaimedAt != nil {
				wantStart = *row.ClaimedAt
			}
			if call.ID != row.ID || call.TenantID != row.TenantID || call.CampaignID != row.CampaignID ||
				call.ThreadID != row.ThreadID.UUID || call.ChannelID != row.VoiceChannelID || call.OpenToAll != row.OpenToAll ||
				!call.StartedAt.Equal(wantStart) {
				t.Errorf("call = %+v, want the row's ids, channel, open flag and start time", call)
			}
		})
	}
}

// Neither status read writes anything, whatever it finds: a call whose host
// is gone is shown as ended and left for a reaper. The web's own expiry only
// changes what is shown.
func TestPlanningIntentControl_StatusNeverWrites(t *testing.T) {
	store := newFakePlanningStore()
	tenantID := uuid.New()
	row := planningRow(tenantID)
	row.CallActivity = "thinking"
	id := store.put(row)
	cfg := planningControlConfig()
	cfg.Expiry = 10 * time.Second
	ctl := newPlanningControl(store, cfg)
	setBeat := func(age time.Duration) {
		store.mu.Lock()
		defer store.mu.Unlock()
		store.rows[id].HeartbeatAt = ago(age)
	}
	read := func() (session.PlanningCall, bool) {
		t.Helper()
		call, ok, err := ctl.PlanningCallStatusContext(context.Background(), tenantID)
		if err != nil {
			t.Fatalf("PlanningCallStatusContext: %v", err)
		}
		plain, plainOK := ctl.PlanningCallStatus(tenantID)
		if plainOK != ok || plain.State != call.State || plain.EndReason != call.EndReason {
			t.Fatalf("PlanningCallStatus = %+v, %v; the ctx-aware read says %+v, %v", plain, plainOK, call, ok)
		}
		return call, ok
	}

	setBeat(2 * time.Second)
	if call, ok := read(); !ok || call.State != session.PlanningStateLive || call.Activity != session.PlanningActivityThinking {
		t.Errorf("beat 2s old: %+v, %v; want the live call, thinking", call, ok)
	}
	setBeat(11 * time.Second)
	call, ok := read()
	if !ok || call.State != session.PlanningStateEnded || call.EndReason != session.PlanningEndWorkerLost {
		t.Errorf("beat 11s old against a 10s expiry: %+v, %v; want ended, worker lost", call, ok)
	}
	if beat := *store.only(t).HeartbeatAt; !call.EndedAt.Equal(beat.Add(10 * time.Second)) {
		t.Errorf("ended_at = %v, want the last beat plus the expiry (%v)", call.EndedAt, beat.Add(10*time.Second))
	}
	setBeat(time.Hour)
	if call, ok := read(); ok {
		t.Errorf("beat an hour old: %+v is still reported", call)
	}

	if got := store.only(t); got.Status != storage.VoiceIntentClaimed {
		t.Errorf("the row is %q after the status reads, want it left claimed", got.Status)
	}
	if w := store.wrote(); len(w) != 0 {
		t.Errorf("the status reads wrote %v, want nothing", w)
	}
}

// What the status read reports besides a running call: nothing, an offer, and
// a call that ended a short while ago.
func TestPlanningIntentControl_StatusOfOtherRows(t *testing.T) {
	store := newFakePlanningStore()
	ctl := newPlanningControl(store, planningControlConfig())
	tenantID := uuid.New()
	if _, ok, err := ctl.PlanningCallStatusContext(context.Background(), tenantID); ok || err != nil {
		t.Fatalf("no row: ok %v, err %v", ok, err)
	}

	ended := planningRow(tenantID)
	ended.Status, ended.LastError, ended.EndedAt = storage.VoiceIntentDone, "stopped", ago(time.Minute)
	store.put(ended)
	call, ok, err := ctl.PlanningCallStatusContext(context.Background(), tenantID)
	if err != nil || !ok || call.ID != ended.ID || call.State != session.PlanningStateEnded || call.EndReason != "stopped" {
		t.Fatalf("ended a minute ago: %+v, %v, %v; want it reported as ended", call, ok, err)
	}

	offer := storage.VoiceSessionIntent{
		ID: uuid.New(), TenantID: tenantID, Status: storage.VoiceIntentOffered, Kind: storage.VoiceIntentKindPlanning,
	}
	store.put(offer)
	call, ok, err = ctl.PlanningCallStatusContext(context.Background(), tenantID)
	if err != nil || !ok || call.ID != offer.ID || call.State != session.PlanningStateConnecting {
		t.Fatalf("a fresh offer beside an ended call: %+v, %v, %v; want the offer, connecting", call, ok, err)
	}
}

// A failed read is an error on the ctx-aware read, so a caller can fail
// closed, and "no call" on the plain one.
func TestPlanningIntentControl_StatusReadFails(t *testing.T) {
	store := newFakePlanningStore()
	boom := errors.New("connection reset")
	store.statusErr = boom
	ctl := newPlanningControl(store, planningControlConfig())
	if _, ok, err := ctl.PlanningCallStatusContext(context.Background(), uuid.New()); ok || !errors.Is(err, boom) {
		t.Errorf("PlanningCallStatusContext = ok %v, err %v; want the read's error", ok, err)
	}
	if call, ok := ctl.PlanningCallStatus(uuid.New()); ok || call != (session.PlanningCall{}) {
		t.Errorf("PlanningCallStatus = %+v, %v; want no call", call, ok)
	}
	if _, err := ctl.StopPlanningCall(context.Background(), uuid.New()); !errors.Is(err, boom) {
		t.Errorf("Stop err = %v, want the read's error", err)
	}
}

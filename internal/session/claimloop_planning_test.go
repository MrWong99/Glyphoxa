package session_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// planningBeat is one BeatPlanningCallIntent that landed: what it mirrored.
type planningBeat struct{ state, activity string }

// planningPlane is the claim plane of a worker that hosts Planning Calls: a
// fakeIntentStore whose rows also answer the five queries of
// session.PlanningClaimStore, with the fences the real statements have (id,
// instance, kind, status) and their refusals: no empty call state is written,
// and only a row that was reported started is beaten. It is handed to the
// loop as both stores, so the drain heartbeat and the finish of the session
// side act on the same rows. Everything is guarded by the fakeIntentStore's
// mutex.
type planningPlane struct {
	*fakeIntentStore

	claims, expires, purges, releases int
	// claimErr, markErr and beatErr are what the next calls of that kind
	// answer while set.
	claimErr, markErr, beatErr error
	// afterClaim runs once a claim has landed and beforeBeat at the start of
	// each beat, both with no lock held. afterMark and afterBeat run when a
	// mark or a beat has landed, before it answers, under the lock.
	afterClaim func()
	afterMark  func(p *planningPlane)
	beforeBeat func()
	afterBeat  func(p *planningPlane)
	// beatHangs parks every beat until its ctx ends: a black-holed connection.
	beatHangs bool
	// onFinish runs at the start of the finish write, with no lock held.
	onFinish func()

	expireReturns  int64
	expireTenant   uuid.NullUUID
	expireError    string
	purgeTenant    uuid.NullUUID
	purgeOlderThan time.Duration
	beats          []planningBeat
}

// errEmptyCallState is what the plane's mark and beat answer for an empty
// state argument. The real statements refuse it too: it would make a started
// call read as one that never started.
var errEmptyCallState = errors.New("planning plane: empty call state")

func newPlanningPlane() *planningPlane {
	return &planningPlane{fakeIntentStore: newFakeIntentStore()}
}

// offer writes the row the web tier writes for a call start.
func (p *planningPlane) offer(tenantID, campaignID uuid.UUID, channelID string, openToAll bool) storage.VoiceSessionIntent {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := &storage.VoiceSessionIntent{
		ID:             uuid.New(),
		TenantID:       tenantID,
		CampaignID:     campaignID,
		VoiceChannelID: channelID,
		Status:         storage.VoiceIntentOffered,
		Kind:           storage.VoiceIntentKindPlanning,
		ThreadID:       uuid.NullUUID{UUID: uuid.New(), Valid: true},
		OpenToAll:      openToAll,
		CreatedAt:      time.Now(),
	}
	p.intents[i.ID] = i
	return *i
}

func (p *planningPlane) ClaimPlanningCallIntent(_ context.Context, instanceID string) (storage.VoiceSessionIntent, error) {
	p.mu.Lock()
	p.claims++
	if p.claimErr != nil {
		defer p.mu.Unlock()
		return storage.VoiceSessionIntent{}, p.claimErr
	}
	var oldest *storage.VoiceSessionIntent
	for _, i := range p.intents {
		if i.Kind != storage.VoiceIntentKindPlanning || i.Status != storage.VoiceIntentOffered || p.presenceLocked(i.TenantID) {
			continue
		}
		if oldest == nil || i.CreatedAt.Before(oldest.CreatedAt) {
			oldest = i
		}
	}
	if oldest == nil {
		p.mu.Unlock()
		return storage.VoiceSessionIntent{}, storage.ErrNotFound
	}
	now := time.Now()
	oldest.Status = storage.VoiceIntentClaimed
	oldest.InstanceID = instanceID
	oldest.ClaimedAt = &now
	oldest.HeartbeatAt = &now
	row, hook := *oldest, p.afterClaim
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
	return row, nil
}

// presenceLocked reports whether tenantID holds its voice presence: a row in
// the one-live index.
func (p *planningPlane) presenceLocked(tenantID uuid.UUID) bool {
	for _, i := range p.intents {
		if i.TenantID != tenantID {
			continue
		}
		switch i.Status {
		case storage.VoiceIntentPending, storage.VoiceIntentClaimed, storage.VoiceIntentLive:
			return true
		}
	}
	return false
}

func (p *planningPlane) MarkPlanningCallStarted(_ context.Context, id uuid.UUID, instanceID, channelID, state string) (storage.VoiceSessionIntent, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.markErr != nil {
		return storage.VoiceSessionIntent{}, p.markErr
	}
	if state == "" {
		return storage.VoiceSessionIntent{}, errEmptyCallState
	}
	i, ok := p.intents[id]
	if !ok || i.InstanceID != instanceID || i.Kind != storage.VoiceIntentKindPlanning ||
		i.Status != storage.VoiceIntentClaimed || i.StopRequested {
		return storage.VoiceSessionIntent{}, storage.ErrNotFound
	}
	now := time.Now()
	i.CallState, i.CallActivity, i.VoiceChannelID, i.HeartbeatAt = state, "idle", channelID, &now
	if p.afterMark != nil {
		p.afterMark(p)
	}
	return *i, nil
}

func (p *planningPlane) BeatPlanningCallIntent(ctx context.Context, id uuid.UUID, instanceID, state, activity string) (bool, error) {
	p.mu.Lock()
	hook, hangs := p.beforeBeat, p.beatHangs
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
	if hangs {
		<-ctx.Done()
		return false, ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.beatErr != nil {
		return false, p.beatErr
	}
	if state == "" {
		return false, errEmptyCallState
	}
	i, ok := p.intents[id]
	if !ok || i.InstanceID != instanceID || i.Kind != storage.VoiceIntentKindPlanning ||
		i.Status != storage.VoiceIntentClaimed || i.CallState == "" {
		return false, storage.ErrNotFound
	}
	now := time.Now()
	i.CallState, i.CallActivity, i.HeartbeatAt = state, activity, &now
	p.beats = append(p.beats, planningBeat{state, activity})
	if p.afterBeat != nil {
		p.afterBeat(p)
	}
	return i.StopRequested, nil
}

func (p *planningPlane) ExpirePlanningCallOffers(_ context.Context, tenantID uuid.NullUUID, lastError string) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expires++
	p.expireTenant, p.expireError = tenantID, lastError
	return p.expireReturns, nil
}

func (p *planningPlane) PurgeSettledPlanningCallIntents(_ context.Context, tenantID uuid.NullUUID, olderThan time.Duration) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.purges++
	p.purgeTenant, p.purgeOlderThan = tenantID, olderThan
	return 0, nil
}

func (p *planningPlane) ReleaseVoiceSessionIntent(ctx context.Context, id uuid.UUID, instanceID string) error {
	p.mu.Lock()
	p.releases++
	p.mu.Unlock()
	return p.fakeIntentStore.ReleaseVoiceSessionIntent(ctx, id, instanceID)
}

func (p *planningPlane) FinishVoiceSessionIntent(ctx context.Context, id uuid.UUID, instanceID string, status storage.VoiceSessionIntentStatus, lastError string) (storage.VoiceSessionIntent, error) {
	p.mu.Lock()
	hook := p.onFinish
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
	return p.fakeIntentStore.FinishVoiceSessionIntent(ctx, id, instanceID, status, lastError)
}

// set runs change under the plane's lock: how a test scripts it mid-run.
func (p *planningPlane) set(change func(p *planningPlane)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change(p)
}

// queries is how many planning queries the loop has issued.
func (p *planningPlane) queries() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.claims + p.expires + p.purges + len(p.beats)
}

func (p *planningPlane) counts() (claims, expires, purges int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.claims, p.expires, p.purges
}

func (p *planningPlane) beatsCopy() []planningBeat {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.beats)
}

func (p *planningPlane) deleteRow(id uuid.UUID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.intents, id)
}

// finishes is how many finish writes were attempted.
func (p *planningPlane) finishes() int {
	n := 0
	for _, e := range p.timelineCopy() {
		if e.kind == "finish" {
			n++
		}
	}
	return n
}

// outcomeLog is a session.PlanningClaimMetrics that remembers every outcome.
type outcomeLog struct {
	mu  sync.Mutex
	got []string
}

func (o *outcomeLog) PlanningCallIntent(outcome string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.got = append(o.got, outcome)
}

func (o *outcomeLog) all() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.got)
}

// planningRig is one Voice Instance that hosts Planning Calls: a Manager with
// a fake call runner and a claim loop over a planningPlane, its mirror
// interval shrunk to a millisecond.
type planningRig struct {
	t       *testing.T
	calls   *callRunner
	mgr     *session.Manager
	plane   *planningPlane
	metrics *outcomeLog
	logs    *syncBuffer
	loop    *session.ClaimLoop
}

func newPlanningRig(t *testing.T, deps session.Deps) *planningRig {
	t.Helper()
	return newPlanningRigOver(t, newFakeStore(), wirenpc.Config{Token: "test-token"}, deps)
}

func newPlanningRigOver(t *testing.T, store session.Store, base wirenpc.Config, deps session.Deps) *planningRig {
	t.Helper()
	r := &planningRig{t: t, calls: newCallRunner(), plane: newPlanningPlane(), metrics: &outcomeLog{}, logs: &syncBuffer{}}
	r.mgr = planningManagerBase(t, store, r.calls, base, deps)
	r.loop = r.newLoop()
	return r
}

// newLoop builds a claim loop of this worker with planning switched on.
func (r *planningRig) newLoop() *session.ClaimLoop {
	return r.newLoopBeating(2 * time.Millisecond)
}

// newLoopBeating is newLoop with an explicit session heartbeat interval, which
// is also the bound of one claim-plane call of a running call.
func (r *planningRig) newLoopBeating(heartbeat time.Duration) *session.ClaimLoop {
	loop := session.NewClaimLoop(r.plane, r.mgr, "worker-test",
		slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		session.ClaimLoopConfig{Poll: 50 * time.Millisecond, Heartbeat: heartbeat, Expiry: 30 * time.Second})
	loop.SetPlanning(r.plane, r.metrics)
	loop.SetPlanningMirrorForTest(time.Millisecond)
	return loop
}

// host offers a call open to all for tenantID, runs one tick and waits for the
// call to be running and its row reported started.
func (r *planningRig) host(tenantID uuid.UUID) storage.VoiceSessionIntent {
	r.t.Helper()
	offer := r.plane.offer(tenantID, uuid.New(), "", true)
	runs := r.calls.runCount()
	r.loop.TickForTest(context.Background())
	waitUntil(r.t, "the call's loop to run", func() bool { return r.calls.runCount() == runs+1 })
	if got := r.plane.get(offer.ID); got.Status != storage.VoiceIntentClaimed || got.CallState == "" {
		r.t.Fatalf("row after the tick = {status %q, call_state %q}, want claimed and started", got.Status, got.CallState)
	}
	return offer
}

// waitRow polls until the row has left 'claimed' and returns it.
func (r *planningRig) waitRow(id uuid.UUID) storage.VoiceSessionIntent {
	r.t.Helper()
	waitUntil(r.t, "the row to be finished", func() bool { return r.plane.get(id).Status != storage.VoiceIntentClaimed })
	return r.plane.get(id)
}

func (r *planningRig) wantOutcomes(want ...string) {
	r.t.Helper()
	if got := r.metrics.all(); !slices.Equal(got, want) {
		r.t.Errorf("metric outcomes = %v, want %v", got, want)
	}
}

func (r *planningRig) wantNoCall(tenantID uuid.UUID) {
	r.t.Helper()
	if r.mgr.AnyPlanningCall() {
		r.t.Error("a Planning Call still holds a slot")
	}
	if call, ok := r.mgr.PlanningCallStatus(tenantID); ok && call.State != session.PlanningStateEnded {
		r.t.Errorf("the Manager still reports a running call: %+v", call)
	}
}

// --- tick ---

// TestClaimLoopPlanning_NoStoreIssuesNoPlanningQuery: a loop that was given no
// planning store never touches the planning side of the plane, whatever is
// offered there.
func TestClaimLoopPlanning_NoStoreIssuesNoPlanningQuery(t *testing.T) {
	r := newPlanningRig(t, session.Deps{})
	loop := session.NewClaimLoop(r.plane, r.mgr, "worker-test", slog.New(slog.DiscardHandler),
		session.ClaimLoopConfig{Poll: time.Millisecond})
	loop.SetPlanning(nil, nil)
	offer := r.plane.offer(uuid.New(), uuid.New(), "", true)
	loop.TickForTest(context.Background())
	if got := r.plane.queries(); got != 0 {
		t.Errorf("planning queries = %d, want 0", got)
	}
	if got := r.plane.get(offer.ID).Status; got != storage.VoiceIntentOffered {
		t.Errorf("offer status = %q, want it left offered", got)
	}
}

// TestClaimLoopPlanning_NoRunnerSweepsAndClaimsNothing: a worker whose Manager
// cannot run a call (the plane is switched off for it) still expires the
// offers nobody claimed and purges settled rows, and counts what it expired.
// It claims no offer.
func TestClaimLoopPlanning_NoRunnerSweepsAndClaimsNothing(t *testing.T) {
	plane, metrics := newPlanningPlane(), &outcomeLog{}
	mgr := newManager(t, newFakeStore(), newBlockingRunner().run, true)
	if mgr.PlanningAvailable() {
		t.Fatal("a Manager without a call runner reports Planning Calls available")
	}
	loop := newClaimLoop(t, plane, mgr)
	loop.SetPlanning(plane, metrics)
	plane.set(func(p *planningPlane) { p.expireReturns = 1 })
	offer := plane.offer(uuid.New(), uuid.New(), "", true)

	loop.TickForTest(context.Background())
	loop.TickForTest(context.Background())

	claims, expires, purges := plane.counts()
	if expires != 2 || purges != 1 {
		t.Errorf("after two ticks: expires %d, purges %d, want 2 (every tick) and 1 (the first tick)", expires, purges)
	}
	if claims != 0 {
		t.Errorf("planning claims = %d, want 0: this Manager cannot run a call", claims)
	}
	if got := plane.get(offer.ID).Status; got != storage.VoiceIntentOffered {
		t.Errorf("offer status = %q, want it left offered", got)
	}
	plane.set(func(p *planningPlane) {
		if p.expireTenant.Valid || p.purgeTenant.Valid {
			t.Errorf("expire tenant %v, purge tenant %v, want both for all Tenants", p.expireTenant, p.purgeTenant)
		}
		if p.purgeOlderThan != session.PlanningSettledRetention {
			t.Errorf("purge horizon = %v, want the retention %v", p.purgeOlderThan, session.PlanningSettledRetention)
		}
	})
	if got := metrics.all(); !slices.Equal(got, []string{"expired", "expired"}) {
		t.Errorf("metric outcomes = %v, want the two expired offers counted", got)
	}
}

// TestClaimLoopPlanning_SessionsBeforeCalls: at a cap of one, a pending Voice
// Session Intent and an offer in the same tick start the session; the offer is
// not even claimed, because no slot is left.
func TestClaimLoopPlanning_SessionsBeforeCalls(t *testing.T) {
	r := newPlanningRig(t, session.Deps{})
	offer := r.plane.offer(uuid.New(), uuid.New(), "", true)
	intent := r.plane.add(uuid.New(), uuid.New())

	r.loop.TickForTest(context.Background())
	t.Cleanup(func() {
		r.mgr.Shutdown()
		r.loop.DrainForTest()
	})

	if got := r.plane.get(intent.ID).Status; got != storage.VoiceIntentLive {
		t.Errorf("session intent status = %q, want live", got)
	}
	if got := r.plane.get(offer.ID).Status; got != storage.VoiceIntentOffered {
		t.Errorf("offer status = %q, want it left offered", got)
	}
	if claims, _, _ := r.plane.counts(); claims != 0 {
		t.Errorf("planning claims = %d, want 0 without a free slot", claims)
	}
	if r.calls.runCount() != 0 {
		t.Error("a Planning Call was started beside the session at a cap of one")
	}
}

// TestClaimLoopPlanning_NoClaimAfterCancel: once shutdown has begun the tick
// claims no offer, neither when it starts cancelled nor when the cancel lands
// in the middle of it.
func TestClaimLoopPlanning_NoClaimAfterCancel(t *testing.T) {
	t.Run("before the tick", func(t *testing.T) {
		r := newPlanningRig(t, session.Deps{})
		r.plane.offer(uuid.New(), uuid.New(), "", true)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r.loop.TickForTest(ctx)
		if got := r.plane.queries(); got != 0 {
			t.Errorf("planning queries on a cancelled tick = %d, want 0", got)
		}
	})
	t.Run("during the tick", func(t *testing.T) {
		r := newPlanningRig(t, session.Deps{MaxSessions: 2})
		first := r.plane.offer(uuid.New(), uuid.New(), "", true)
		second := r.plane.offer(uuid.New(), uuid.New(), "", true)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// The cancel lands while the first start is under way.
		r.plane.set(func(p *planningPlane) { p.afterClaim = cancel })
		r.loop.TickForTest(ctx)
		r.loop.DrainForTest()
		if claims, _, _ := r.plane.counts(); claims != 1 {
			t.Errorf("planning claims = %d, want 1: none after the cancel", claims)
		}
		statuses := []storage.VoiceSessionIntentStatus{r.plane.get(first.ID).Status, r.plane.get(second.ID).Status}
		if !slices.Contains(statuses, storage.VoiceIntentOffered) {
			t.Errorf("offer statuses = %v, want one left offered", statuses)
		}
	})
}

// TestClaimLoopPlanning_PresenceTakenEndsTheTicksClaims: a claim refused
// because the Tenant's presence was taken in the same moment ends the claims
// of this tick, without a warning for what is an ordinary race.
func TestClaimLoopPlanning_PresenceTakenEndsTheTicksClaims(t *testing.T) {
	r := newPlanningRig(t, session.Deps{MaxSessions: 3})
	r.plane.offer(uuid.New(), uuid.New(), "", true)
	r.plane.set(func(p *planningPlane) { p.claimErr = storage.ErrIntentActive })

	r.loop.TickForTest(context.Background())

	if claims, _, _ := r.plane.counts(); claims != 1 {
		t.Errorf("planning claims in the tick = %d, want 1", claims)
	}
	for _, line := range r.logs.lines() {
		if strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR") {
			t.Errorf("the refused claim logged above Info: %s", line)
		}
	}
	r.wantOutcomes()
}

// TestClaimLoopPlanning_ClaimErrorEndsTheTicksClaims: any other claim error is
// logged once and ends the tick's claims too.
func TestClaimLoopPlanning_ClaimErrorEndsTheTicksClaims(t *testing.T) {
	r := newPlanningRig(t, session.Deps{MaxSessions: 3})
	r.plane.set(func(p *planningPlane) { p.claimErr = errors.New("connection reset") })
	r.loop.TickForTest(context.Background())
	if claims, _, _ := r.plane.counts(); claims != 1 {
		t.Errorf("planning claims in the tick = %d, want 1", claims)
	}
	if logs := strings.Join(r.logs.lines(), "\n"); !strings.Contains(logs, "connection reset") {
		t.Errorf("the claim error is not in the log:\n%s", logs)
	}
}

// TestClaimLoopPlanning_ExpiresOffersEachTickAndPurgesOnCadence: every tick
// expires the offers nobody claimed, for all Tenants and with the
// worker_pending fail code, and counts them. The purge of settled rows runs on
// the first tick and then on the slow cadence, with the retention.
func TestClaimLoopPlanning_ExpiresOffersEachTickAndPurgesOnCadence(t *testing.T) {
	r := newPlanningRig(t, session.Deps{})
	clock := time.Unix(1_700_000_000, 0)
	r.loop.SetClockForTest(func() time.Time { return clock })
	r.plane.set(func(p *planningPlane) { p.expireReturns = 2 })

	r.loop.TickForTest(context.Background())
	if _, expires, purges := r.plane.counts(); expires != 1 || purges != 1 {
		t.Fatalf("after the first tick: expires %d, purges %d, want 1 and 1", expires, purges)
	}
	r.plane.set(func(p *planningPlane) {
		if p.expireTenant.Valid || p.purgeTenant.Valid {
			t.Errorf("expire tenant %v, purge tenant %v, want both for all Tenants", p.expireTenant, p.purgeTenant)
		}
		if sentinel, ok := session.DecodeStartFailure(p.expireError); !ok || !errors.Is(sentinel, session.ErrIntentPending) {
			t.Errorf("expired offers' last_error = %q, want the worker_pending fail code", p.expireError)
		}
		if p.purgeOlderThan != session.PlanningSettledRetention {
			t.Errorf("purge horizon = %v, want the retention %v", p.purgeOlderThan, session.PlanningSettledRetention)
		}
		if session.PlanningSettledRetention != 24*time.Hour {
			t.Errorf("retention = %v, want 24h", session.PlanningSettledRetention)
		}
		p.expireReturns = 0
	})
	r.wantOutcomes("expired", "expired")

	r.loop.TickForTest(context.Background())
	clock = clock.Add(session.SettledTextScrubEvery - time.Second)
	r.loop.TickForTest(context.Background())
	if _, expires, purges := r.plane.counts(); expires != 3 || purges != 1 {
		t.Fatalf("within one interval: expires %d, purges %d, want 3 and 1", expires, purges)
	}
	clock = clock.Add(time.Second)
	r.loop.TickForTest(context.Background())
	if _, expires, purges := r.plane.counts(); expires != 4 || purges != 2 {
		t.Fatalf("after a full interval: expires %d, purges %d, want 4 and 2", expires, purges)
	}
	r.wantOutcomes("expired", "expired")
}

// --- start ---

// TestClaimLoopPlanning_ClaimStartsTheCall: a claimed offer becomes a Planning
// Call with the row's thread, open_to_all and channel, and the row is reported
// started with the channel the Bot joins and the call's first state.
func TestClaimLoopPlanning_ClaimStartsTheCall(t *testing.T) {
	for name, tc := range map[string]struct {
		pick, wantChannel string
		openToAll         bool
	}{
		"picked channel, open to all": {"999000111", "999000111", true},
		"default channel, GM only":    {"", "444555666", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPlanningRig(t, session.Deps{
				PlanningSpeakerForTenant: func(uuid.UUID, string) bool { return true },
			})
			tenantID, campaignID := uuid.New(), uuid.New()
			offer := r.plane.offer(tenantID, campaignID, tc.pick, tc.openToAll)

			r.loop.TickForTest(context.Background())
			waitUntil(t, "the call's loop to run", func() bool { return r.calls.runCount() == 1 })

			spec := r.calls.spec()
			if spec.TenantID != tenantID || spec.CampaignID != campaignID || spec.ThreadID != offer.ThreadID.UUID || spec.OpenToAll != tc.openToAll {
				t.Errorf("call spec = %+v, want the row's tenant, campaign, thread %s and open_to_all %v", spec, offer.ThreadID.UUID, tc.openToAll)
			}
			if got := r.calls.cfg().Channel; got != tc.wantChannel {
				t.Errorf("joined channel = %q, want %q", got, tc.wantChannel)
			}
			row := r.plane.get(offer.ID)
			if row.Status != storage.VoiceIntentClaimed || row.InstanceID != "worker-test" || row.VoiceChannelID != tc.wantChannel ||
				row.CallState == "" || row.CallActivity != "idle" {
				t.Errorf("row = %+v, want claimed by this worker, started, on channel %q", row, tc.wantChannel)
			}
			if r.mgr.AnyActive() {
				t.Error("the call was started as a Voice Session")
			}
			r.wantOutcomes("started")

			r.mgr.Shutdown()
			r.loop.DrainForTest()
		})
	}
}

// TestClaimLoopPlanning_StopRequestedBeforeTheStart: a claimed row that
// already carries the stop flag is finished as stopped and no call is started.
func TestClaimLoopPlanning_StopRequestedBeforeTheStart(t *testing.T) {
	r := newPlanningRig(t, session.Deps{})
	offer := r.plane.offer(uuid.New(), uuid.New(), "", true)
	r.plane.requestStop(offer.ID)

	r.loop.TickForTest(context.Background())

	if row := r.plane.get(offer.ID); row.Status != storage.VoiceIntentDone || row.LastError != session.PlanningEndStopped || row.CallState != "" {
		t.Errorf("row = {%q, %q, call_state %q}, want done/stopped and never started", row.Status, row.LastError, row.CallState)
	}
	if r.calls.runCount() != 0 {
		t.Error("a call was started for a row whose stop was already requested")
	}
	r.wantOutcomes("stopped")
}

// TestClaimLoopPlanning_RefusalCarriesFailCode: every typed refusal of the
// Manager finishes the row failed with its fail code, so the web tier answers
// the start exactly as all Mode does.
func TestClaimLoopPlanning_RefusalCarriesFailCode(t *testing.T) {
	undecryptable := func(t *testing.T) *fakeStore {
		const saved = "MT999.saved.bot.token"
		sealed, err := newCipher(t).Seal([]byte(saved))
		if err != nil {
			t.Fatalf("seal: %v", err)
		}
		store := newFakeStore()
		store.dep.DiscordBotTokenCiphertext = sealed
		store.dep.DiscordBotTokenLast4 = crypto.Last4(saved)
		return store
	}
	noToken := wirenpc.Config{}
	withToken := wirenpc.Config{Token: "test-token"}
	cases := []struct {
		name string
		want error
		// rig builds the worker; prepare, when set, puts the Manager into the
		// refusing state for tenantID.
		rig     func(t *testing.T) *planningRig
		prepare func(t *testing.T, r *planningRig, tenantID uuid.UUID)
		gmOnly  bool
	}{
		{
			name: "session_active", want: session.ErrSessionActive,
			rig: func(t *testing.T) *planningRig { return newPlanningRig(t, session.Deps{MaxSessions: 2}) },
			prepare: func(t *testing.T, r *planningRig, tenantID uuid.UUID) {
				if _, err := r.mgr.Start(context.Background(), tenantID, uuid.New(), ""); err != nil {
					t.Fatalf("Start: %v", err)
				}
			},
		},
		{
			name: "session_limit", want: session.ErrSessionLimit,
			rig: func(t *testing.T) *planningRig { return newPlanningRig(t, session.Deps{}) },
			prepare: func(t *testing.T, r *planningRig, _ uuid.UUID) {
				if _, err := r.mgr.Start(context.Background(), uuid.New(), uuid.New(), ""); err != nil {
					t.Fatalf("Start: %v", err)
				}
			},
		},
		{
			name: "discord_not_configured", want: session.ErrDiscordNotConfigured,
			rig: func(t *testing.T) *planningRig {
				store := newFakeStore()
				store.dep = storage.DeploymentConfig{}
				return newPlanningRigOver(t, store, withToken, session.Deps{})
			},
		},
		{
			name: "discord_token_missing", want: session.ErrDiscordTokenMissing,
			rig: func(t *testing.T) *planningRig {
				return newPlanningRigOver(t, newFakeStore(), noToken, session.Deps{})
			},
		},
		{
			name: "discord_token_undecryptable", want: session.ErrDiscordTokenUndecryptable,
			rig: func(t *testing.T) *planningRig {
				return newPlanningRigOver(t, undecryptable(t), noToken, session.Deps{})
			},
		},
		{
			name: "voice_unavailable", want: session.ErrVoiceUnavailable, gmOnly: true,
			rig: func(t *testing.T) *planningRig { return newPlanningRig(t, session.Deps{}) },
		},
		{
			name: "platform_budget_exhausted", want: session.ErrPlatformBudgetExhausted,
			rig: func(t *testing.T) *planningRig {
				return newPlanningRig(t, session.Deps{Allowance: &fakeAllowance{
					state: spend.AllowanceState{CeilingUSD: fp(100), PlatformMonthUSD: 100},
				}})
			},
		},
		{
			name: "allowance_exhausted", want: session.ErrAllowanceExhausted,
			rig: func(t *testing.T) *planningRig {
				return newPlanningRig(t, session.Deps{Allowance: &fakeAllowance{
					state: spend.AllowanceState{IncludedUSD: fp(15), MonthUSD: 15},
				}})
			},
		},
		{
			name: "manager_closed", want: session.ErrManagerClosed,
			rig:     func(t *testing.T) *planningRig { return newPlanningRig(t, session.Deps{}) },
			prepare: func(_ *testing.T, r *planningRig, _ uuid.UUID) { r.mgr.Shutdown() },
		},
		{
			name: "planning_call_active", want: session.ErrPlanningCallActive,
			rig: func(t *testing.T) *planningRig { return newPlanningRig(t, session.Deps{MaxSessions: 2}) },
			prepare: func(t *testing.T, r *planningRig, tenantID uuid.UUID) {
				startCall(t, r.mgr, r.calls, tenantID, uuid.New())
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.rig(t)
			tenantID := uuid.New()
			if tc.prepare != nil {
				tc.prepare(t, r, tenantID)
			}
			runs := r.calls.runCount()
			offer := r.plane.offer(tenantID, uuid.New(), "", !tc.gmOnly)
			claimed, err := r.plane.ClaimPlanningCallIntent(context.Background(), "worker-test")
			if err != nil || claimed.ID != offer.ID {
				t.Fatalf("claim = (%s, %v), want the offer %s", claimed.ID, err, offer.ID)
			}

			r.loop.StartClaimedPlanningForTest(context.Background(), claimed)

			row := r.plane.get(offer.ID)
			if row.Status != storage.VoiceIntentFailed || !strings.HasPrefix(row.LastError, "code="+tc.name+": ") {
				t.Fatalf("row = {%q, %q}, want failed with code %s", row.Status, row.LastError, tc.name)
			}
			if sentinel, ok := session.DecodeStartFailure(row.LastError); !ok || !errors.Is(sentinel, tc.want) {
				t.Errorf("decoded %q to (%v, %v), want %v", row.LastError, sentinel, ok, tc.want)
			}
			if row.CallState != "" {
				t.Errorf("call_state = %q on a refused start, want it never reported started", row.CallState)
			}
			if r.calls.runCount() != runs {
				t.Error("a refused start ran a call loop")
			}
			r.wantOutcomes("refused")
			r.plane.set(func(p *planningPlane) {
				if p.releases != 0 {
					t.Errorf("releases = %d, want 0: a planning row never moves back", p.releases)
				}
			})
		})
	}
}

// hangingDepStore is a Manager store whose deployment-config read never
// answers: it parks until its ctx ends, like a black-holed connection.
type hangingDepStore struct{ *fakeStore }

func (hangingDepStore) GetDeploymentConfig(ctx context.Context, _ uuid.UUID) (storage.DeploymentConfig, error) {
	<-ctx.Done()
	return storage.DeploymentConfig{}, ctx.Err()
}

// TestClaimLoopPlanning_AdmissionIsBounded: a store read that hangs in the
// call's admission is cut after the admission bound, the row is finished
// failed, and the tick returns although its own ctx has no deadline.
func TestClaimLoopPlanning_AdmissionIsBounded(t *testing.T) {
	r := newPlanningRigOver(t, hangingDepStore{newFakeStore()}, wirenpc.Config{Token: "test-token"}, session.Deps{})
	r.loop.SetPlanningAdmissionForTest(20 * time.Millisecond)
	offer := r.plane.offer(uuid.New(), uuid.New(), "", true)

	done := make(chan struct{})
	go func() {
		r.loop.TickForTest(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("a hanging admission read pinned the tick past the admission bound")
	}

	row := r.plane.get(offer.ID)
	if row.Status != storage.VoiceIntentFailed || !strings.Contains(row.LastError, context.DeadlineExceeded.Error()) {
		t.Errorf("row = {%q, %q}, want failed with the deadline error", row.Status, row.LastError)
	}
	if _, coded := session.DecodeStartFailure(row.LastError); coded {
		t.Errorf("last_error %q carries a fail code; an admission timeout is no typed refusal", row.LastError)
	}
	if r.mgr.AnyPlanningCall() || !r.mgr.HasCapacity() {
		t.Error("the cut admission left a call or a reservation behind")
	}
	r.wantOutcomes("refused")
}

// TestClaimLoopPlanning_ShutdownBetweenClaimAndStart: a claim this worker's
// shutdown overtakes is finished failed with manager_closed, so the Game
// Master is told to retry. Unlike a session intent it is not released: a
// planning row never goes back to a claimable status.
func TestClaimLoopPlanning_ShutdownBetweenClaimAndStart(t *testing.T) {
	r := newPlanningRig(t, session.Deps{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.plane.set(func(p *planningPlane) { p.afterClaim = cancel })
	offer := r.plane.offer(uuid.New(), uuid.New(), "", true)

	r.loop.TickForTest(ctx)
	r.loop.DrainForTest()

	row := r.plane.get(offer.ID)
	sentinel, ok := session.DecodeStartFailure(row.LastError)
	if row.Status != storage.VoiceIntentFailed || !ok || !errors.Is(sentinel, session.ErrManagerClosed) {
		t.Errorf("row = {%q, %q}, want failed with code manager_closed", row.Status, row.LastError)
	}
	r.plane.set(func(p *planningPlane) {
		if p.releases != 0 {
			t.Errorf("releases = %d, want 0", p.releases)
		}
	})
	if r.calls.runCount() != 0 {
		t.Error("a call was started after the shutdown began")
	}
	r.wantOutcomes("refused")
}

// TestClaimLoopPlanning_MarkStartedFails: when the row cannot be reported
// started the call must not stay. The tick hands the stop to a goroutine and
// returns while the call is still winding down; the row is finished
// done/stopped when the start was given up or stopped (no row matched), and
// failed on a database error. The mark may have landed although its answer
// was lost, and then the web tier shows the row's reason to the Game Master:
// it is a fixed one in the shape of every end reason, and the storage error
// goes to the worker's log only.
func TestClaimLoopPlanning_MarkStartedFails(t *testing.T) {
	for name, tc := range map[string]struct {
		markErr    error
		wantStatus storage.VoiceSessionIntentStatus
		wantError  string
	}{
		"no row matched": {storage.ErrNotFound, storage.VoiceIntentDone, session.PlanningEndStopped},
		"database error": {errors.New("connection reset by db.internal:5432"), storage.VoiceIntentFailed, "failed: the call could not be reported started"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPlanningRig(t, session.Deps{})
			r.calls.unwind = make(chan struct{})
			r.plane.set(func(p *planningPlane) { p.markErr = tc.markErr })
			tenantID := uuid.New()
			offer := r.plane.offer(tenantID, uuid.New(), "", true)

			ticked := make(chan struct{})
			go func() {
				r.loop.TickForTest(context.Background())
				close(ticked)
			}()
			select {
			case <-ticked:
			case <-time.After(3 * time.Second):
				t.Fatal("the tick waited for the wind-down of a call whose mark-started failed")
			}
			// The tick is back; the call is being stopped and still holds its slot.
			waitUntil(t, "the call to be cancelled", r.calls.wasCancelled)
			if !r.mgr.AnyPlanningCall() {
				t.Fatal("the slot was given up before the call's loop had returned")
			}
			if got := r.plane.get(offer.ID).Status; got != storage.VoiceIntentClaimed {
				t.Fatalf("row status during the wind-down = %q, want still claimed", got)
			}
			waitUntil(t, "a drain beat during the wind-down", func() bool { return r.plane.heartbeatCount() > 0 })

			close(r.calls.unwind)
			r.loop.DrainForTest()

			row := r.plane.get(offer.ID)
			if row.Status != tc.wantStatus || row.LastError != tc.wantError || row.CallState != "" {
				t.Errorf("row = {%q, %q, call_state %q}, want {%q, %q} and never started", row.Status, row.LastError, row.CallState, tc.wantStatus, tc.wantError)
			}
			r.wantNoCall(tenantID)
			if len(r.plane.beatsCopy()) != 0 {
				t.Error("the call's row was mirrored although it was never reported started")
			}
			r.wantOutcomes("aborted")
			if name == "database error" {
				if row.LastError != session.PlanningEndNotReported {
					t.Errorf("last_error = %q, want the loop's reason %q", row.LastError, session.PlanningEndNotReported)
				}
				if logs := strings.Join(r.logs.lines(), "\n"); !strings.Contains(logs, "connection reset by db.internal:5432") {
					t.Errorf("the storage error is not in the worker log:\n%s", logs)
				}
			}
		})
	}
}

// --- run ---

// TestClaimLoopPlanning_BeatsMirrorTheCall: the hosting worker beats the row
// every mirror tick with the call's current state and activity.
func TestClaimLoopPlanning_BeatsMirrorTheCall(t *testing.T) {
	r := newPlanningRig(t, session.Deps{})
	tenantID := uuid.New()
	offer := r.host(tenantID)
	bus := r.calls.cfg().Bus

	sawBeat := func(want planningBeat) func() bool {
		return func() bool { return slices.Contains(r.plane.beatsCopy(), want) }
	}
	waitUntil(t, "a connecting beat", sawBeat(planningBeat{"connecting", "idle"}))
	before := len(r.plane.beatsCopy())
	waitUntil(t, "further beats, one per mirror tick", func() bool { return len(r.plane.beatsCopy()) >= before+3 })

	bus.Publish(voiceevent.ConnectionStateChanged{At: time.Now(), State: voiceevent.ConnectionConnected})
	waitUntil(t, "a waiting beat", sawBeat(planningBeat{"waiting", "idle"}))
	bus.Publish(voiceevent.SpeakRequested{At: time.Now(), TurnID: "t1", Text: "Hello."})
	waitUntil(t, "a live, answering beat", sawBeat(planningBeat{"live", "answering"}))
	if row := r.plane.get(offer.ID); row.CallState != "live" || row.CallActivity != "answering" {
		t.Errorf("row mirrors {%q, %q}, want live and answering", row.CallState, row.CallActivity)
	}
	bus.Publish(voiceevent.TurnEnded{At: time.Now(), TurnID: "t1", Reason: voiceevent.TurnEndCompleted})
	waitUntil(t, "a live, idle beat", sawBeat(planningBeat{"live", "idle"}))

	r.mgr.Shutdown()
	r.loop.DrainForTest()
}

// TestClaimLoopPlanning_StopRequested: the stop flag a beat reads back ends
// the call and finishes the row done/stopped. While the call winds down the
// drain heartbeat keeps the claim fresh, and no beat follows the finish.
func TestClaimLoopPlanning_StopRequested(t *testing.T) {
	r := newPlanningRig(t, session.Deps{})
	r.calls.unwind = make(chan struct{})
	tenantID := uuid.New()
	offer := r.host(tenantID)

	r.plane.requestStop(offer.ID)
	waitUntil(t, "the call to be cancelled", r.calls.wasCancelled)
	drained := r.plane.heartbeatCount()
	waitUntil(t, "drain beats during the wind-down", func() bool { return r.plane.heartbeatCount() >= drained+3 })
	if got := r.plane.get(offer.ID).Status; got != storage.VoiceIntentClaimed {
		t.Fatalf("row status during the wind-down = %q, want claimed until the call is gone", got)
	}
	close(r.calls.unwind)
	r.loop.DrainForTest()

	if row := r.plane.get(offer.ID); row.Status != storage.VoiceIntentDone || row.LastError != session.PlanningEndStopped {
		t.Errorf("row = {%q, %q}, want done/stopped", row.Status, row.LastError)
	}
	timeline := r.plane.timelineCopy()
	if last := timeline[len(timeline)-1]; last.kind != "finish" {
		t.Errorf("last claim-plane write = %q, want the finish: no beat may follow it", last.kind)
	}
	r.wantNoCall(tenantID)
	r.wantOutcomes("started", "stopped")
}

// TestClaimLoopPlanning_Superseded: a beat that finds no row (reaped by any
// worker, or the row cascaded away) stops the local call within a mirror tick
// and writes nothing.
func TestClaimLoopPlanning_Superseded(t *testing.T) {
	for name, take := range map[string]func(r *planningRig, id uuid.UUID){
		"reaped dead": func(r *planningRig, id uuid.UUID) { r.plane.markDead(id) },
		"row deleted": func(r *planningRig, id uuid.UUID) { r.plane.deleteRow(id) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newPlanningRig(t, session.Deps{})
			tenantID := uuid.New()
			offer := r.host(tenantID)

			take(r, offer.ID)
			r.loop.DrainForTest()

			if !r.calls.wasCancelled() {
				t.Error("the local call was not stopped after the superseded beat")
			}
			r.wantNoCall(tenantID)
			if n := r.plane.finishes(); n != 0 {
				t.Errorf("finish writes = %d, want 0: the row is not this worker's any more", n)
			}
			if name == "reaped dead" {
				if got := r.plane.get(offer.ID).Status; got != storage.VoiceIntentDead {
					t.Errorf("row status = %q, want it left dead", got)
				}
			}
			r.wantOutcomes("started", "superseded")
		})
	}
}

// TestClaimLoopPlanning_SelfFence: a beat error keeps the call running and is
// retried every mirror tick. Once no beat has landed for the fence duration
// the worker stops its call itself and tries to finish the row with the
// plane-lost reason. The duration counts from when the last good beat was
// SENT: a beat that took long to answer does not push the fence out.
func TestClaimLoopPlanning_SelfFence(t *testing.T) {
	r := newPlanningRig(t, session.Deps{})
	var clock atomic.Int64
	clock.Store(time.Unix(1_700_000_000, 0).UnixNano())
	r.loop.SetClockForTest(func() time.Time { return time.Unix(0, clock.Load()) })
	const fence = 20 * time.Second
	r.loop.SetPlanningFenceForTest(fence)
	tenantID := uuid.New()
	offer := r.host(tenantID)
	waitUntil(t, "a first beat", func() bool { return len(r.plane.beatsCopy()) > 0 })

	// One slow beat: it is sent now and answers 15 s later. Every beat after it
	// fails.
	r.plane.set(func(p *planningPlane) {
		p.afterBeat = func(p *planningPlane) {
			clock.Add(int64(15 * time.Second))
			p.beatErr = errors.New("connection refused")
			p.afterBeat = nil
		}
	})
	waitUntil(t, "the beats to fail", func() bool {
		var failing bool
		r.plane.set(func(p *planningPlane) { failing = p.beatErr != nil })
		return failing
	})

	// 19 s after the slow beat was sent: inside the fence, the call goes on.
	clock.Add(int64(4 * time.Second))
	time.Sleep(30 * time.Millisecond)
	if call, ok := r.mgr.PlanningCallStatus(tenantID); !ok || call.State == session.PlanningStateEnded {
		t.Fatalf("call = (%+v, %v) after 19s of failed beats, want it running", call, ok)
	}
	if r.calls.wasCancelled() {
		t.Fatal("a transient beat error stopped the call")
	}

	// 20 s after it was sent, which is only 5 s after it answered.
	clock.Add(int64(time.Second))
	waitUntil(t, "the worker to stop its own call", r.calls.wasCancelled)
	r.loop.DrainForTest()

	r.wantNoCall(tenantID)
	if row := r.plane.get(offer.ID); row.Status != storage.VoiceIntentFailed || row.LastError != session.PlanningEndPlaneLost {
		t.Errorf("row = {%q, %q}, want failed with the plane-lost reason", row.Status, row.LastError)
	}
	r.wantOutcomes("started", "fenced")
	if logs := strings.Join(r.logs.lines(), "\n"); !strings.Contains(logs, "lost contact with the claim plane") {
		t.Errorf("the self-fence is not in the log:\n%s", logs)
	}
}

// TestClaimLoopPlanning_SelfFenceFromTheMark: when no beat ever lands, the
// fence duration counts from the moment the mark that reported the call
// started was SENT. That is the last time the database can have stamped the
// row, however long the mark took to answer.
func TestClaimLoopPlanning_SelfFenceFromTheMark(t *testing.T) {
	r := newPlanningRig(t, session.Deps{})
	var clock atomic.Int64
	clock.Store(time.Unix(1_700_000_000, 0).UnixNano())
	r.loop.SetClockForTest(func() time.Time { return time.Unix(0, clock.Load()) })
	const fence = 20 * time.Second
	r.loop.SetPlanningFenceForTest(fence)
	// The mark lands and takes 3 s to answer. Every beat fails from the start.
	r.plane.set(func(p *planningPlane) {
		p.beatErr = errors.New("connection refused")
		p.afterMark = func(*planningPlane) { clock.Add(int64(3 * time.Second)) }
	})
	tenantID := uuid.New()
	offer := r.host(tenantID)

	// 19 s after the mark was sent: inside the fence, the call goes on.
	clock.Add(int64(16 * time.Second))
	time.Sleep(30 * time.Millisecond)
	if call, ok := r.mgr.PlanningCallStatus(tenantID); !ok || call.State == session.PlanningStateEnded {
		t.Fatalf("call = (%+v, %v) 19s after the mark was sent, want it running", call, ok)
	}
	if r.calls.wasCancelled() {
		t.Fatal("the call was stopped inside the fence duration")
	}

	// 20 s after the mark was sent, which is only 17 s after it answered.
	clock.Add(int64(time.Second))
	waitUntil(t, "the worker to stop its own call", r.calls.wasCancelled)
	r.loop.DrainForTest()

	r.wantNoCall(tenantID)
	if row := r.plane.get(offer.ID); row.Status != storage.VoiceIntentFailed || row.LastError != session.PlanningEndPlaneLost {
		t.Errorf("row = {%q, %q}, want failed with the plane-lost reason", row.Status, row.LastError)
	}
	if n := len(r.plane.beatsCopy()); n != 0 {
		t.Errorf("beats that landed = %d, want 0", n)
	}
	r.wantOutcomes("started", "fenced")
}

// TestClaimLoopPlanning_HangingBeatCannotCarryPastTheFence: a beat that never
// answers is cut when the fence is due, not at the much longer bound of a
// claim-plane call, so the host still leaves on time.
func TestClaimLoopPlanning_HangingBeatCannotCarryPastTheFence(t *testing.T) {
	r := newPlanningRig(t, session.Deps{})
	r.loop = r.newLoopBeating(time.Minute) // one claim-plane call may take 3s
	r.loop.SetPlanningFenceForTest(40 * time.Millisecond)
	tenantID := uuid.New()
	r.host(tenantID)
	waitUntil(t, "a first beat", func() bool { return len(r.plane.beatsCopy()) > 0 })

	r.plane.set(func(p *planningPlane) { p.beatHangs = true })
	hungAt := time.Now()
	waitUntil(t, "the worker to stop its own call", r.calls.wasCancelled)
	if took := time.Since(hungAt); took > time.Second {
		t.Errorf("the call was stopped %v after the beats began to hang, want about the 40ms fence", took)
	}
	r.loop.DrainForTest()
	r.wantNoCall(tenantID)
	r.wantOutcomes("started", "fenced")
}

// TestClaimLoopPlanning_BeatRecovers: beats that fail for less than the fence
// duration and then land again leave the call alone.
func TestClaimLoopPlanning_BeatRecovers(t *testing.T) {
	r := newPlanningRig(t, session.Deps{})
	tenantID := uuid.New()
	offer := r.host(tenantID)
	waitUntil(t, "a first beat", func() bool { return len(r.plane.beatsCopy()) > 0 })

	r.plane.set(func(p *planningPlane) { p.beatErr = errors.New("connection refused") })
	time.Sleep(30 * time.Millisecond)
	r.plane.set(func(p *planningPlane) { p.beatErr = nil })
	before := len(r.plane.beatsCopy())
	waitUntil(t, "beats to land again", func() bool { return len(r.plane.beatsCopy()) > before })

	if call, ok := r.mgr.PlanningCallStatus(tenantID); !ok || call.State == session.PlanningStateEnded {
		t.Errorf("call = (%+v, %v) after a short outage, want it running", call, ok)
	}
	if got := r.plane.get(offer.ID).Status; got != storage.VoiceIntentClaimed {
		t.Errorf("row status = %q, want claimed", got)
	}
	r.mgr.Shutdown()
	r.loop.DrainForTest()
}

// TestClaimLoopPlanning_StopsByCallID: the goroutine of a call that is over
// must not touch the Tenant's next call on the same Manager, neither on its
// end path nor on its superseded path.
func TestClaimLoopPlanning_StopsByCallID(t *testing.T) {
	for name, tc := range map[string]struct {
		// release decides how the parked beat of the first call answers.
		release     func(r *planningRig, id uuid.UUID)
		wantStatus  storage.VoiceSessionIntentStatus
		wantError   string
		wantOutcome string
	}{
		"end path": {
			release:    func(r *planningRig, id uuid.UUID) { r.plane.requestStop(id) },
			wantStatus: storage.VoiceIntentFailed, wantError: session.PlanningEndNoStatus, wantOutcome: "failed",
		},
		"superseded path": {
			release:    func(r *planningRig, id uuid.UUID) { r.plane.markDead(id) },
			wantStatus: storage.VoiceIntentDead, wantOutcome: "superseded",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPlanningRig(t, session.Deps{})
			tenantID := uuid.New()
			offer := r.host(tenantID)
			waitUntil(t, "a first beat", func() bool { return len(r.plane.beatsCopy()) > 0 })

			// Park the first call's goroutine inside a beat.
			parked, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			r.plane.set(func(p *planningPlane) {
				p.beforeBeat = func() {
					once.Do(func() {
						close(parked)
						<-release
					})
				}
			})
			<-parked

			// Meanwhile the first call ends and the Tenant's next one starts on the
			// same Manager.
			if _, err := r.mgr.StopPlanningCall(context.Background(), tenantID); err != nil {
				t.Fatalf("StopPlanningCall of the first call: %v", err)
			}
			second, err := r.mgr.StartPlanningCall(context.Background(), tenantID, uuid.New(), "", openCall())
			if err != nil {
				t.Fatalf("StartPlanningCall of the second call: %v", err)
			}

			tc.release(r, offer.ID)
			close(release)
			r.loop.DrainForTest()

			running, ok := r.mgr.PlanningCallStatus(tenantID)
			if !ok || running.ID != second.ID || running.State == session.PlanningStateEnded || running.EndReason != "" {
				t.Errorf("the second call = (%+v, %v), want call %s untouched and running", running, ok, second.ID)
			}
			if row := r.plane.get(offer.ID); row.Status != tc.wantStatus || row.LastError != tc.wantError {
				t.Errorf("first call's row = {%q, %q}, want {%q, %q}", row.Status, row.LastError, tc.wantStatus, tc.wantError)
			}
			r.wantOutcomes("started", tc.wantOutcome)
		})
	}
}

// TestClaimLoopPlanning_SelfEndCarriesTheReason: a call that ends by itself
// finishes its row with the Manager's end reason, word for word: done for a
// policy end, failed for a fault.
func TestClaimLoopPlanning_SelfEndCarriesTheReason(t *testing.T) {
	for name, tc := range map[string]struct {
		end         func(r *planningRig)
		wantStatus  storage.VoiceSessionIntentStatus
		wantError   string
		wantOutcome string
	}{
		"idle close": {
			end:        func(r *planningRig) { r.calls.spec().End("idle_no_audio: nobody spoke") },
			wantStatus: storage.VoiceIntentDone, wantError: "idle_no_audio: nobody spoke", wantOutcome: "ended",
		},
		"spend cap": {
			end:        func(r *planningRig) { r.calls.spec().End("spend_cap_hard: estimated spend crossed the hard cap") },
			wantStatus: storage.VoiceIntentDone, wantError: "spend_cap_hard: estimated spend crossed the hard cap", wantOutcome: "ended",
		},
		"brain ends it without a reason": {
			end:        func(r *planningRig) { r.calls.spec().End("") },
			wantStatus: storage.VoiceIntentFailed, wantError: "failed", wantOutcome: "failed",
		},
		"loop fault": {
			end:        func(r *planningRig) { r.calls.exit(errors.New("gateway exploded")) },
			wantStatus: storage.VoiceIntentFailed, wantError: "failed: loop_error: gateway exploded", wantOutcome: "failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPlanningRig(t, session.Deps{})
			tenantID := uuid.New()
			offer := r.host(tenantID)

			tc.end(r)
			row := r.waitRow(offer.ID)
			r.loop.DrainForTest()

			if row.Status != tc.wantStatus || row.LastError != tc.wantError {
				t.Errorf("row = {%q, %q}, want {%q, %q}", row.Status, row.LastError, tc.wantStatus, tc.wantError)
			}
			if last, ok := r.mgr.PlanningCallStatus(tenantID); !ok || last.EndReason != row.LastError {
				t.Errorf("Manager's end reason = %q (ok=%v), row's = %q, want the same", last.EndReason, ok, row.LastError)
			}
			r.wantOutcomes("started", tc.wantOutcome)
		})
	}
}

// gatedUsageWriter is a usage_ledger whose writes park until the gate is
// closed: a call whose loop has returned but whose slot is not free yet.
type gatedUsageWriter struct {
	gate    chan struct{}
	entered chan struct{}
	once    sync.Once
}

func (u *gatedUsageWriter) AddUsage(context.Context, []storage.UsageRow) error {
	u.once.Do(func() { close(u.entered) })
	<-u.gate
	return nil
}

// TestClaimLoopPlanning_FinishesOnlyAfterTheSlotIsFree: the row of a call that
// ended by itself is finished only once the Manager has given the Tenant's
// slot back. The row is what lets the web tier start the next call, and a
// start that arrived earlier would be refused planning_call_active by this
// very worker.
func TestClaimLoopPlanning_FinishesOnlyAfterTheSlotIsFree(t *testing.T) {
	usage := &gatedUsageWriter{gate: make(chan struct{}), entered: make(chan struct{})}
	r := newPlanningRig(t, session.Deps{Usage: usage})
	var slotHeldAtFinish atomic.Bool
	r.plane.set(func(p *planningPlane) {
		p.onFinish = func() { slotHeldAtFinish.Store(r.mgr.AnyPlanningCall()) }
	})
	tenantID := uuid.New()
	offer := r.host(tenantID)
	r.calls.cfg().StageMetrics.TTSCharacters(observe.ProviderElevenLabs, "eleven_v4_turbo", 40)

	// The call ends by itself and parks in its last usage flush: ended for every
	// reader, the slot still taken.
	r.calls.spec().End("idle_no_audio: nobody spoke")
	<-usage.entered
	time.Sleep(30 * time.Millisecond)
	if got := r.plane.get(offer.ID).Status; got != storage.VoiceIntentClaimed {
		t.Fatalf("row status while the slot is still held = %q, want claimed", got)
	}
	close(usage.gate)
	row := r.waitRow(offer.ID)
	r.loop.DrainForTest()

	if slotHeldAtFinish.Load() {
		t.Error("the row was finished while the call still held its slot")
	}
	if row.Status != storage.VoiceIntentDone || row.LastError != "idle_no_audio: nobody spoke" {
		t.Errorf("row = {%q, %q}, want done with the idle reason", row.Status, row.LastError)
	}

	// The Tenant's next start, right away on the same worker, is accepted.
	next := r.plane.offer(tenantID, uuid.New(), "", true)
	r.loop.TickForTest(context.Background())
	if got := r.plane.get(next.ID); got.Status != storage.VoiceIntentClaimed || got.CallState == "" {
		t.Errorf("the next start's row = {%q, %q, call_state %q}, want claimed and started", got.Status, got.LastError, got.CallState)
	}
	r.mgr.Shutdown()
	r.loop.DrainForTest()
}

// TestClaimLoopPlanning_SigtermEndsTheCall: on shutdown Run returns only after
// the hosted call is over and its row finished, as stopped.
func TestClaimLoopPlanning_SigtermEndsTheCall(t *testing.T) {
	r := newPlanningRig(t, session.Deps{})
	tenantID := uuid.New()
	offer := r.plane.offer(tenantID, uuid.New(), "", true)

	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{})
	go func() {
		r.loop.Run(ctx)
		close(ran)
	}()
	waitUntil(t, "the call's loop to run", func() bool { return r.calls.runCount() == 1 })
	waitUntil(t, "the row to be reported started", func() bool { return r.plane.get(offer.ID).CallState != "" })

	cancel()
	select {
	case <-ran:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not drain the hosted call")
	}
	if row := r.plane.get(offer.ID); row.Status != storage.VoiceIntentDone || row.LastError != session.PlanningEndStopped {
		t.Errorf("row when Run returned = {%q, %q}, want done/stopped", row.Status, row.LastError)
	}
	r.wantNoCall(tenantID)
	r.wantOutcomes("started", "stopped")
}

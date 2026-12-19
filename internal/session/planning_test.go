package session_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/idleclose"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// The RPC layer drives Planning Calls through an interface of exactly these
// four methods, declared on its side (this package does not import it). The
// Manager has to keep satisfying it.
var _ interface {
	StartPlanningCall(ctx context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string, opts session.PlanningOptions) (session.PlanningCall, error)
	StopPlanningCall(ctx context.Context, tenantID uuid.UUID) (session.PlanningCall, error)
	PlanningCallStatus(tenantID uuid.UUID) (session.PlanningCall, bool)
	PlanningAvailable() bool
} = (*session.Manager)(nil)

// callRunner is a fake session.PlanningRunner: it records the cfg and spec each
// run was handed and blocks until its ctx is cancelled — or until exit makes it
// return by itself, the way a loop that broke would. Safe to run more than once
// (a test starts a second call after the first ended); started signals the first.
type callRunner struct {
	started chan struct{}
	once    sync.Once
	exitCh  chan struct{}
	// unwind, when non-nil, parks a cancelled run until it is closed: a loop
	// that takes its time to leave the channel. Set before the call starts.
	unwind chan struct{}

	mu      sync.Mutex
	exitErr error
	gotCfg  wirenpc.Config
	gotSpec session.PlanningSpec
	runs    int
	cancels int
}

func newCallRunner() *callRunner {
	return &callRunner{started: make(chan struct{}), exitCh: make(chan struct{})}
}

func (r *callRunner) run(ctx context.Context, cfg wirenpc.Config, spec session.PlanningSpec) error {
	r.mu.Lock()
	r.gotCfg, r.gotSpec = cfg, spec
	r.runs++
	r.mu.Unlock()
	r.once.Do(func() { close(r.started) })
	select {
	case <-r.exitCh:
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.exitErr
	case <-ctx.Done():
		r.mu.Lock()
		r.cancels++
		r.mu.Unlock()
		if r.unwind != nil {
			<-r.unwind
		}
		return ctx.Err()
	}
}

// exit makes the running loop return err with its ctx still live.
func (r *callRunner) exit(err error) {
	r.mu.Lock()
	r.exitErr = err
	r.mu.Unlock()
	close(r.exitCh)
}

func (r *callRunner) cfg() wirenpc.Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gotCfg
}

func (r *callRunner) spec() session.PlanningSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gotSpec
}

func (r *callRunner) wasCancelled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cancels > 0
}

func (r *callRunner) runCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runs
}

// planningManager builds a Manager that can run Planning Calls through calls,
// beside Voice Sessions through a blocking game runner, and shuts it down with
// the test.
func planningManager(t *testing.T, store session.Store, calls *callRunner, deps session.Deps) *session.Manager {
	t.Helper()
	return planningManagerBase(t, store, calls, wirenpc.Config{Token: "test-token"}, deps)
}

// planningManagerBase is planningManager with an explicit base voice config.
func planningManagerBase(t *testing.T, store session.Store, calls *callRunner, base wirenpc.Config, deps session.Deps) *session.Manager {
	t.Helper()
	deps.PlanningRun = calls.run
	mgr := session.NewManager(store, newReRunner().run, base, nil, slog.New(slog.DiscardHandler), true, deps)
	t.Cleanup(mgr.Shutdown)
	return mgr
}

// openCall is the options of a call everyone may talk in: the tests that are not
// about who is heard use it, so they need no GM gate wired.
func openCall() session.PlanningOptions {
	return session.PlanningOptions{ThreadID: uuid.New(), OpenToAll: true}
}

// startCall starts an open Planning Call and waits for its loop to run.
func startCall(t *testing.T, mgr *session.Manager, calls *callRunner, tenantID, campaignID uuid.UUID) session.PlanningCall {
	t.Helper()
	call, err := mgr.StartPlanningCall(context.Background(), tenantID, campaignID, "", openCall())
	if err != nil {
		t.Fatalf("StartPlanningCall: %v", err)
	}
	select {
	case <-calls.started:
	case <-time.After(2 * time.Second):
		t.Fatal("planning runner never started")
	}
	return call
}

// waitCallOver polls until no Planning Call holds a slot any more and returns
// what is remembered of tenantID's. The slot is released last, after the usage
// flush, so a start right after this returns is accepted.
func waitCallOver(t *testing.T, mgr *session.Manager, tenantID uuid.UUID) session.PlanningCall {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for mgr.AnyPlanningCall() {
		if time.Now().After(deadline) {
			t.Fatal("planning call did not end within the deadline")
		}
		time.Sleep(2 * time.Millisecond)
	}
	call, ok := mgr.PlanningCallStatus(tenantID)
	if !ok {
		t.Fatal("an ended planning call left no tombstone")
	}
	return call
}

// fakeMemory is a marker agent.MemoryRecaller for the config-stripping test.
type fakeMemory struct{}

func (fakeMemory) Recall(context.Context, string, string) agent.Memory { return agent.Memory{} }

// sessionJobSpy counts the end-of-session jobs a Voice Session enqueues: it is
// both the appearance indexer and the journal scheduler.
type sessionJobSpy struct{ calls atomic.Int32 }

func (s *sessionJobSpy) IndexSession(context.Context, uuid.UUID) error {
	s.calls.Add(1)
	return nil
}

func (s *sessionJobSpy) JournalSession(context.Context, uuid.UUID) error {
	s.calls.Add(1)
	return nil
}

// TestStartPlanningCall_IsNotAVoiceSession is the data-separation promise of
// ADR-0074 at the Manager: a Planning Call writes no voice_sessions row, binds
// no Highlights pipeline, names no Campaign→Tenant pair to the transcript's
// speaker resolver, and every read that answers for the live Voice Session —
// Active, Live, Lookup, BoundCampaign, the session's voice channel, Stop —
// reports that there is none.
func TestStartPlanningCall_IsNotAVoiceSession(t *testing.T) {
	store := newFakeStore()
	calls := newCallRunner()
	hl := &spyHighlighter{}
	tenants := &tenantSink{started: make(chan struct{})}
	mgr := planningManager(t, store, calls, session.Deps{Highlights: hl, SpeakerTenants: tenants})

	tenantID, campaignID := uuid.New(), uuid.New()
	opts := session.PlanningOptions{ThreadID: uuid.New(), OpenToAll: true}
	call, err := mgr.StartPlanningCall(context.Background(), tenantID, campaignID, "", opts)
	if err != nil {
		t.Fatalf("StartPlanningCall: %v", err)
	}
	<-calls.started

	want := session.PlanningCall{
		ID: call.ID, TenantID: tenantID, CampaignID: campaignID, ThreadID: opts.ThreadID,
		ChannelID: "444555666", OpenToAll: true, State: session.PlanningStateConnecting,
		Activity: session.PlanningActivityIdle, StartedAt: call.StartedAt,
	}
	if call != want || call.ID == uuid.Nil || call.StartedAt.IsZero() {
		t.Errorf("started call = %+v, want %+v with an id and a start time", call, want)
	}
	spec := calls.spec()
	if spec.CallID != call.ID || spec.TenantID != tenantID || spec.CampaignID != campaignID ||
		spec.ThreadID != opts.ThreadID || !spec.OpenToAll || spec.End == nil {
		t.Errorf("runner spec = %+v, want the call's ids, OpenToAll and a non-nil End", spec)
	}
	if cfg := calls.cfg(); cfg.Guild != "111222333" || cfg.Channel != "444555666" || cfg.CampaignID != campaignID || cfg.Token != "test-token" {
		t.Errorf("runner cfg guild/channel/campaign/token = %q/%q/%s/%q, want the saved guild and channel, the call's campaign and the env token",
			cfg.Guild, cfg.Channel, cfg.CampaignID, cfg.Token)
	}

	if created, _ := store.counts(); created != 0 {
		t.Errorf("voice_sessions rows created = %d, want 0: a Planning Call has no row", created)
	}
	if begins, _ := hl.seen(); begins != 0 {
		t.Errorf("Highlights pipeline bound %d time(s), want 0", begins)
	}
	if tenants.calls != 0 {
		t.Errorf("speaker resolver told of %d campaign(s), want 0", tenants.calls)
	}

	ctx := context.Background()
	if vs, live, _ := mgr.Active(ctx, tenantID); live {
		t.Errorf("Active reports a live Voice Session %+v during a Planning Call", vs)
	}
	if mgr.Live(tenantID) != nil {
		t.Error("Live hands out a session handle during a Planning Call")
	}
	if vs, ok := mgr.Lookup(call.ID); ok {
		t.Errorf("Lookup resolves the call id to a Voice Session %+v", vs)
	}
	if id, ok, _ := mgr.BoundCampaign(ctx, tenantID); ok {
		t.Errorf("BoundCampaign reports %s during a Planning Call", id)
	}
	if ch, ok := mgr.ActiveVoiceChannelID(tenantID); ok {
		t.Errorf("ActiveVoiceChannelID reports %q during a Planning Call", ch)
	}
	if mgr.AnyLive() {
		t.Error("a Planning Call counts as a live Voice Session")
	}
	if _, err := mgr.Stop(ctx, tenantID); !errors.Is(err, session.ErrNoActiveSession) {
		t.Errorf("game Stop during a Planning Call = %v, want ErrNoActiveSession", err)
	}
	if calls.wasCancelled() {
		t.Error("the game Stop cancelled the Planning Call")
	}

	if _, err := mgr.StopPlanningCall(ctx, tenantID); err != nil {
		t.Fatalf("StopPlanningCall: %v", err)
	}
	if created, ended := store.counts(); created != 0 || ended != 0 {
		t.Errorf("voice_sessions writes after the call = %d created / %d closed, want none", created, ended)
	}
}

// TestStartPlanningCall_StripsTheVoiceSessionConfig: the loop config a call's
// runner gets is the base with every Voice Session dependency removed, and its
// own event bus that is not bridged onto the process bus. A Voice Session of
// the same Manager is started beside it to prove the base really carried what
// the call's config lacks.
func TestStartPlanningCall_StripsTheVoiceSessionConfig(t *testing.T) {
	store := newFakeStore()
	calls := newCallRunner()
	game := newReRunner()
	processBus := voiceevent.NewBus()
	var onProcessBus atomic.Int32
	processBus.Subscribe(func(voiceevent.Event) { onProcessBus.Add(1) })

	base := wirenpc.Config{
		Token:             "test-token",
		Bus:               processBus,
		TableTalk:         true,
		ReplyCompleteMark: true,
	}
	mgr := session.NewManager(store, game.run, base, nil, slog.New(slog.DiscardHandler), true, session.Deps{
		PlanningRun:            calls.run,
		MaxSessions:            2,
		Highlights:             &spyHighlighter{},
		Memory:                 fakeMemory{},
		Facts:                  fakeFactsRecaller{},
		StandInMemory:          func(string) agent.MemoryRecaller { return fakeMemory{} },
		StandInFacts:           fakeFactsRecaller{},
		WebSearchAvailable:     func(context.Context, uuid.UUID) bool { return true },
		SpeakerNameForCampaign: func(uuid.UUID, string) string { return "Ada" },
	})
	t.Cleanup(mgr.Shutdown)

	if _, err := mgr.Start(context.Background(), uuid.New(), uuid.New(), ""); err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-game.started
	startCall(t, mgr, calls, uuid.New(), uuid.New())

	sessionCfg, callCfg := reflect.ValueOf(game.cfg()), reflect.ValueOf(calls.cfg())
	for _, field := range []string{
		"Mutes", "Directives", "Memory", "Facts", "Location", "StandIns", "StandInMemory", "StandInFacts",
		"WebSearchAvailable", "SpeakerName", "OnRosterLoaded", "Highlights", "TableTalk", "ReplyCompleteMark",
	} {
		if sessionCfg.FieldByName(field).IsZero() {
			t.Errorf("Voice Session cfg.%s is unset: this test no longer proves the call's config was stripped of it", field)
		}
		if !callCfg.FieldByName(field).IsZero() {
			t.Errorf("Planning Call cfg.%s is set, want it stripped", field)
		}
	}
	// Not on this Manager's base, so only the call's side can be checked.
	for _, field := range []string{"ToolDeps", "Tape", "TapeConsent", "ClipReplayLoader"} {
		if !callCfg.FieldByName(field).IsZero() {
			t.Errorf("Planning Call cfg.%s is set, want it stripped", field)
		}
	}

	callBus := calls.cfg().Bus
	if callBus == nil || callBus == processBus || callBus == game.cfg().Bus {
		t.Fatalf("Planning Call bus = %p, want a bus of its own (process bus %p, session bus %p)", callBus, processBus, game.cfg().Bus)
	}
	before := onProcessBus.Load()
	callBus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "what happened last session"})
	callBus.Publish(voiceevent.AddressRouted{At: time.Now(), Text: "what happened last session"})
	if got := onProcessBus.Load(); got != before {
		t.Errorf("%d event(s) of the Planning Call reached the process bus, want none: that bus feeds the Transcript", got-before)
	}
	// The Voice Session's bus IS bridged; the same publish there arrives.
	game.cfg().Bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "hello"})
	if got := onProcessBus.Load(); got != before+1 {
		t.Errorf("the Voice Session's event did not reach the process bus (%d new), so the check above proves nothing", got-before)
	}
}

// TestPlanningCall_OnePresencePerTenant: a Tenant has one voice presence, so a
// Planning Call and a Voice Session exclude each other in both directions, each
// refusal naming what is in the way.
func TestPlanningCall_OnePresencePerTenant(t *testing.T) {
	ctx := context.Background()

	t.Run("a call refuses a Voice Session and a second call", func(t *testing.T) {
		store := newFakeStore()
		calls := newCallRunner()
		mgr := planningManager(t, store, calls, session.Deps{MaxSessions: 4})
		tenantID := uuid.New()
		startCall(t, mgr, calls, tenantID, uuid.New())

		if _, err := mgr.Start(ctx, tenantID, uuid.New(), ""); !errors.Is(err, session.ErrPlanningCallActive) {
			t.Errorf("Start during a Planning Call = %v, want ErrPlanningCallActive", err)
		}
		if created, _ := store.counts(); created != 0 {
			t.Errorf("the refused Start wrote %d row(s), want 0", created)
		}
		if _, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall()); !errors.Is(err, session.ErrPlanningCallActive) {
			t.Errorf("second StartPlanningCall = %v, want ErrPlanningCallActive", err)
		}
		if n := calls.runCount(); n != 1 {
			t.Errorf("planning runner ran %d time(s), want 1", n)
		}

		// Another Tenant is not affected by either.
		if _, err := mgr.Start(ctx, uuid.New(), uuid.New(), ""); err != nil {
			t.Errorf("another Tenant's Start during the call = %v, want success", err)
		}
	})

	t.Run("a Voice Session refuses a call", func(t *testing.T) {
		calls := newCallRunner()
		mgr := planningManager(t, newFakeStore(), calls, session.Deps{MaxSessions: 4})
		tenantID := uuid.New()
		if _, err := mgr.Start(ctx, tenantID, uuid.New(), ""); err != nil {
			t.Fatalf("Start: %v", err)
		}

		if _, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall()); !errors.Is(err, session.ErrSessionActive) {
			t.Errorf("StartPlanningCall during a Voice Session = %v, want ErrSessionActive", err)
		}
		if n := calls.runCount(); n != 0 {
			t.Errorf("planning runner ran %d time(s), want 0", n)
		}
		if _, err := mgr.StopPlanningCall(ctx, tenantID); !errors.Is(err, session.ErrNoPlanningCall) {
			t.Errorf("StopPlanningCall during a Voice Session = %v, want ErrNoPlanningCall", err)
		}
		if _, live, _ := mgr.Active(ctx, tenantID); !live {
			t.Error("the refused call or the planning stop ended the Voice Session")
		}

		// The presence is free again once the session is over.
		if _, err := mgr.Stop(ctx, tenantID); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if _, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall()); err != nil {
			t.Errorf("StartPlanningCall after the Voice Session ended = %v, want success", err)
		}
	})

	t.Run("a start in flight refuses a call", func(t *testing.T) {
		store := newFakeStore()
		gate := make(chan struct{})
		entered := make(chan struct{}, 1)
		store.depGate, store.depEntered = gate, entered
		mgr := planningManager(t, store, newCallRunner(), session.Deps{MaxSessions: 4})
		tenantID := uuid.New()

		started := make(chan error, 1)
		go func() {
			_, err := mgr.Start(ctx, tenantID, uuid.New(), "")
			started <- err
		}()
		<-entered // the Voice Session start holds its reservation

		if _, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall()); !errors.Is(err, session.ErrSessionActive) {
			t.Errorf("StartPlanningCall during a Voice Session start = %v, want ErrSessionActive", err)
		}
		close(gate)
		if err := <-started; err != nil {
			t.Fatalf("the parked Start = %v, want success", err)
		}
	})
}

// TestPlanningCall_CountsAgainstTheProcessCap: a Planning Call takes one of the
// process's MaxSessions slots, for Voice Sessions and other calls alike, and
// gives it back when it ends.
func TestPlanningCall_CountsAgainstTheProcessCap(t *testing.T) {
	ctx := context.Background()
	calls := newCallRunner()
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{}) // default cap: 1
	tenantA, tenantB := uuid.New(), uuid.New()

	if !mgr.HasCapacity() {
		t.Fatal("an idle Manager reports no capacity")
	}
	startCall(t, mgr, calls, tenantA, uuid.New())
	if mgr.HasCapacity() {
		t.Error("HasCapacity is true with the only slot held by a Planning Call")
	}
	if _, err := mgr.Start(ctx, tenantB, uuid.New(), ""); !errors.Is(err, session.ErrSessionLimit) {
		t.Errorf("another Tenant's Start at the cap = %v, want ErrSessionLimit", err)
	}
	if _, err := mgr.StartPlanningCall(ctx, tenantB, uuid.New(), "", openCall()); !errors.Is(err, session.ErrSessionLimit) {
		t.Errorf("another Tenant's StartPlanningCall at the cap = %v, want ErrSessionLimit", err)
	}

	if _, err := mgr.StopPlanningCall(ctx, tenantA); err != nil {
		t.Fatalf("StopPlanningCall: %v", err)
	}
	if !mgr.HasCapacity() {
		t.Error("the ended Planning Call still holds its slot")
	}

	// And the other way round: a Voice Session at the cap refuses a call.
	if _, err := mgr.Start(ctx, tenantB, uuid.New(), ""); err != nil {
		t.Fatalf("Start after the call ended: %v", err)
	}
	if _, err := mgr.StartPlanningCall(ctx, tenantA, uuid.New(), "", openCall()); !errors.Is(err, session.ErrSessionLimit) {
		t.Errorf("StartPlanningCall with the slot held by a Voice Session = %v, want ErrSessionLimit", err)
	}
}

// gmGateSpy is a per-Tenant GM verdict that records what it was asked.
type gmGateSpy struct {
	mu    sync.Mutex
	asked []gmGateQuestion
}

type gmGateQuestion struct {
	tenantID uuid.UUID
	user     string
}

const planningTestGM = "190000000000000001"

func (g *gmGateSpy) isGM(tenantID uuid.UUID, user string) bool {
	g.mu.Lock()
	g.asked = append(g.asked, gmGateQuestion{tenantID, user})
	g.mu.Unlock()
	return user == planningTestGM
}

func (g *gmGateSpy) questions() []gmGateQuestion {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]gmGateQuestion(nil), g.asked...)
}

// TestPlanningCall_WhoIsHeard pins the speaker predicate a call's loop gets as
// cfg.GMSpeaker — in a call it decides whose audio is processed at all — and
// that it fails closed (ADR-0024): a call that is not open to all never falls
// back to hearing everyone.
func TestPlanningCall_WhoIsHeard(t *testing.T) {
	ctx := context.Background()
	gmOnly := func() session.PlanningOptions { return session.PlanningOptions{ThreadID: uuid.New()} }

	t.Run("GM only asks the call's own gate for the Tenant", func(t *testing.T) {
		calls := newCallRunner()
		gate, butlerGate := &gmGateSpy{}, &gmGateSpy{}
		mgr := planningManager(t, newFakeStore(), calls, session.Deps{
			PlanningSpeakerForTenant: gate.isGM,
			GMSpeakerForTenant:       butlerGate.isGM,
		})
		tenantID := uuid.New()
		if _, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", gmOnly()); err != nil {
			t.Fatalf("StartPlanningCall: %v", err)
		}
		<-calls.started

		// The start asked the gate once already, so a gate that refreshes its
		// identity snapshot lazily does it before the GM's first word.
		if kicked := gate.questions(); len(kicked) != 1 || kicked[0].tenantID != tenantID || kicked[0].user == planningTestGM {
			t.Errorf("gate questions at start = %+v, want exactly one, for the call's Tenant and no real user", kicked)
		}

		heard := calls.cfg().GMSpeaker
		if heard == nil {
			t.Fatal("cfg.GMSpeaker is nil: everyone in the channel would be heard")
		}
		if !heard(planningTestGM) {
			t.Error("the Tenant's GM is not heard")
		}
		if heard("190000000000000002") {
			t.Error("a non-GM is heard in a GM-only call")
		}
		if heard("") {
			t.Error("an unattributed speaker is heard in a GM-only call")
		}
		for _, q := range gate.questions() {
			if q.tenantID != tenantID {
				t.Errorf("gate asked about Tenant %s, want the call's Tenant %s", q.tenantID, tenantID)
			}
		}
		// The Butler's gate of a Voice Session admits Platform Admins in every
		// Tenant. A call never asks it.
		if asked := butlerGate.questions(); len(asked) != 0 {
			t.Errorf("the Voice Session Butler gate was asked %d time(s) by a Planning Call, want 0", len(asked))
		}
	})

	t.Run("GM only never falls back to a wider gate", func(t *testing.T) {
		// Both wider gates are wired and would admit the speaker: the Butler's
		// per-Tenant gate (it includes the Platform Admins) and the base config's
		// deployment-wide one (any Tenant's operator). Without the call's own
		// predicate the start is refused instead of widened.
		store := newFakeStore()
		calls := newCallRunner()
		butlerGate := &gmGateSpy{}
		var baseAsked atomic.Int32
		base := wirenpc.Config{Token: "test-token", GMSpeaker: func(id string) bool {
			baseAsked.Add(1)
			return id == planningTestGM
		}}
		mgr := planningManagerBase(t, store, calls, base, session.Deps{GMSpeakerForTenant: butlerGate.isGM})
		tenantID := uuid.New()

		_, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", gmOnly())
		if !errors.Is(err, session.ErrVoiceUnavailable) {
			t.Fatalf("GM-only StartPlanningCall with only the wider gates = %v, want ErrVoiceUnavailable", err)
		}
		if calls.runCount() != 0 {
			t.Error("the refused start ran the loop")
		}
		if n := len(butlerGate.questions()) + int(baseAsked.Load()); n != 0 {
			t.Errorf("the wider gates were asked %d time(s), want 0", n)
		}
		if _, ok := mgr.PlanningCallStatus(tenantID); ok {
			t.Error("the refused start left a call behind")
		}
	})

	t.Run("GM only without any gate is refused", func(t *testing.T) {
		store := newFakeStore()
		calls := newCallRunner()
		mgr := planningManager(t, store, calls, session.Deps{})
		tenantID := uuid.New()

		_, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", gmOnly())
		if !errors.Is(err, session.ErrVoiceUnavailable) {
			t.Fatalf("GM-only StartPlanningCall with no gate = %v, want ErrVoiceUnavailable", err)
		}
		store.mu.Lock()
		depReads := store.depReads
		store.mu.Unlock()
		if depReads != 0 || calls.runCount() != 0 {
			t.Errorf("the refused start read the store %d time(s) and ran the loop %d time(s), want neither", depReads, calls.runCount())
		}
		if _, ok := mgr.PlanningCallStatus(tenantID); ok {
			t.Error("the refused start left a call behind")
		}
		// Nothing was reserved: the same Tenant can open a call to all right away.
		if _, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall()); err != nil {
			t.Errorf("open StartPlanningCall after the refusal = %v, want success", err)
		}
	})

	t.Run("open to all hears every attributed speaker", func(t *testing.T) {
		calls := newCallRunner()
		gate, callGM := &gmGateSpy{}, &gmGateSpy{}
		mgr := planningManager(t, newFakeStore(), calls, session.Deps{
			GMSpeakerForTenant:       gate.isGM,
			PlanningSpeakerForTenant: callGM.isGM,
		})
		tenantID := uuid.New()
		if _, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall()); err != nil {
			t.Fatalf("StartPlanningCall: %v", err)
		}
		<-calls.started

		// Who is heard does not depend on the call's GM predicate. The start asks
		// it once all the same, for the reason a GM-only start does: the Brain
		// judges the first exchange's speakers against a fresh identity snapshot.
		if kicked := callGM.questions(); len(kicked) != 1 || kicked[0].tenantID != tenantID || kicked[0].user == planningTestGM {
			t.Errorf("call GM predicate questions at start = %+v, want exactly one, for the call's Tenant and no real user", kicked)
		}

		heard := calls.cfg().GMSpeaker
		if heard == nil {
			t.Fatal("cfg.GMSpeaker is nil")
		}
		if !heard(planningTestGM) || !heard("190000000000000002") {
			t.Error("a participant is not heard in a call open to all")
		}
		if heard("") {
			t.Error("an unattributed speaker is heard: the empty id fails closed even in an open call")
		}
		if asked := gate.questions(); len(asked) != 0 {
			t.Errorf("the Voice Session Butler gate was asked %d time(s) in an open call, want 0", len(asked))
		}
		if asked := callGM.questions(); len(asked) != 1 {
			t.Errorf("the call GM predicate was asked %d time(s) by the hearing of an open call, want only the start's one", len(asked))
		}
	})
}

// TestPlanningCall_HandsTheRunnerTheGMPredicate: the runner gets the Tenant's
// Game Master predicate for the Butler's brain, pinned to the call's Tenant.
// In a GM-only call it is the predicate that decides who is heard. In a call
// open to all everyone is heard and it only says who of them is the GM, which
// decides whether an exchange may use the Scene tools. A Manager without the
// predicate hands over none, and the open call still starts: its brain then
// withholds the Scene tools from every exchange.
func TestPlanningCall_HandsTheRunnerTheGMPredicate(t *testing.T) {
	ctx := context.Background()
	for _, open := range []bool{false, true} {
		calls := newCallRunner()
		callGM := &gmGateSpy{}
		mgr := planningManager(t, newFakeStore(), calls, session.Deps{PlanningSpeakerForTenant: callGM.isGM})
		tenantID := uuid.New()
		opts := session.PlanningOptions{ThreadID: uuid.New(), OpenToAll: open}
		if _, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", opts); err != nil {
			t.Fatalf("open=%v: StartPlanningCall: %v", open, err)
		}
		<-calls.started

		isGM := calls.spec().IsGM
		if isGM == nil {
			t.Fatalf("open=%v: spec.IsGM is nil", open)
		}
		if !isGM(planningTestGM) || isGM("190000000000000002") || isGM("") {
			t.Errorf("open=%v: spec.IsGM does not answer like the Tenant's GM predicate", open)
		}
		for _, q := range callGM.questions() {
			if q.tenantID != tenantID {
				t.Errorf("open=%v: predicate asked about Tenant %s, want the call's Tenant %s", open, q.tenantID, tenantID)
			}
		}
		// Heard: only the GM in a GM-only call, everyone in an open one.
		if got := calls.cfg().GMSpeaker("190000000000000002"); got != open {
			t.Errorf("open=%v: a non-GM is heard = %v", open, got)
		}
	}

	calls := newCallRunner()
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	startCall(t, mgr, calls, uuid.New(), uuid.New())
	if calls.spec().IsGM != nil {
		t.Error("spec.IsGM is set although the Manager has no GM predicate for Planning Calls")
	}
}

// TestPlanningCall_StateFollowsItsOwnBus: connecting until the Bot is in the
// channel, waiting until something is said, live from the first thing the
// Butler says (SpeakRequested: its opening) or is told (AddressRouted). The
// state never moves back, and a stop ends it.
func TestPlanningCall_StateFollowsItsOwnBus(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		first voiceevent.Event
	}{
		{"the Butler speaks first", voiceevent.SpeakRequested{At: time.Now(), TurnID: "greeting", Text: "Hello."}},
		{"a participant speaks first", voiceevent.AddressRouted{At: time.Now(), Text: "what happened last session"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := newCallRunner()
			mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
			tenantID := uuid.New()
			started := startCall(t, mgr, calls, tenantID, uuid.New())
			bus := calls.cfg().Bus

			state := func() session.PlanningState {
				call, ok := mgr.PlanningCallStatus(tenantID)
				if !ok {
					t.Fatal("PlanningCallStatus reports no call while one runs")
				}
				if call.ID != started.ID || !call.EndedAt.IsZero() || call.EndReason != "" {
					t.Fatalf("running call status = %+v, want the started call with no end", call)
				}
				return call.State
			}

			if got := state(); got != session.PlanningStateConnecting {
				t.Fatalf("state after start = %q, want connecting", got)
			}
			bus.Publish(voiceevent.ConnectionStateChanged{At: time.Now(), State: voiceevent.ConnectionConnecting})
			if got := state(); got != session.PlanningStateConnecting {
				t.Errorf("state while the Bot joins = %q, want connecting", got)
			}
			bus.Publish(voiceevent.ConnectionStateChanged{At: time.Now(), State: voiceevent.ConnectionConnected})
			if got := state(); got != session.PlanningStateWaiting {
				t.Errorf("state once the Bot joined = %q, want waiting", got)
			}
			bus.Publish(tc.first)
			if got := state(); got != session.PlanningStateLive {
				t.Errorf("state after the first words = %q, want live", got)
			}
			// A reconnect republishes both connection states; the call stays live.
			bus.Publish(voiceevent.ConnectionStateChanged{At: time.Now(), State: voiceevent.ConnectionConnecting})
			bus.Publish(voiceevent.ConnectionStateChanged{At: time.Now(), State: voiceevent.ConnectionConnected})
			if got := state(); got != session.PlanningStateLive {
				t.Errorf("state after a reconnect = %q, want it to stay live", got)
			}

			ended, err := mgr.StopPlanningCall(ctx, tenantID)
			if err != nil {
				t.Fatalf("StopPlanningCall: %v", err)
			}
			if ended.ID != started.ID || ended.State != session.PlanningStateEnded ||
				ended.EndReason != session.PlanningEndStopped || ended.EndedAt.IsZero() {
				t.Errorf("stopped call = %+v, want the same call ended with reason %q and an end time", ended, session.PlanningEndStopped)
			}
			if !calls.wasCancelled() {
				t.Error("the stop did not cancel the call's loop")
			}
			// An event straggling in after the end changes nothing.
			bus.Publish(voiceevent.AddressRouted{At: time.Now(), Text: "late"})
			if last, ok := mgr.PlanningCallStatus(tenantID); !ok || last != ended {
				t.Errorf("status after the stop = %+v (ok=%v), want the ended call %+v", last, ok, ended)
			}

			if _, err := mgr.StopPlanningCall(ctx, tenantID); !errors.Is(err, session.ErrNoPlanningCall) {
				t.Errorf("second StopPlanningCall = %v, want ErrNoPlanningCall", err)
			}
			if _, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall()); err != nil {
				t.Errorf("StartPlanningCall after the stop = %v, want success: the slot is free", err)
			}
		})
	}
}

// TestPlanningCall_LiveWithoutAConnectedEvent: the first words make a call
// live even when the watch never saw the Bot join — the state only moves
// forward, it does not have to visit every step.
func TestPlanningCall_LiveWithoutAConnectedEvent(t *testing.T) {
	calls := newCallRunner()
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	tenantID := uuid.New()
	startCall(t, mgr, calls, tenantID, uuid.New())

	calls.cfg().Bus.Publish(voiceevent.AddressRouted{At: time.Now(), Text: "hello"})
	calls.cfg().Bus.Publish(voiceevent.ConnectionStateChanged{At: time.Now(), State: voiceevent.ConnectionConnected})
	if call, _ := mgr.PlanningCallStatus(tenantID); call.State != session.PlanningStateLive {
		t.Errorf("state = %q, want live and not moved back to waiting", call.State)
	}
}

// TestStopPlanningCall_NoneRunning: a stop with nothing to stop says so.
func TestStopPlanningCall_NoneRunning(t *testing.T) {
	mgr := planningManager(t, newFakeStore(), newCallRunner(), session.Deps{})
	if _, err := mgr.StopPlanningCall(context.Background(), uuid.New()); !errors.Is(err, session.ErrNoPlanningCall) {
		t.Errorf("StopPlanningCall with none running = %v, want ErrNoPlanningCall", err)
	}
}

// TestPlanningCall_IdleCloseEndsIt: a call is enrolled in the Idle Close
// watchdog (ADR-0061) like a Voice Session — its loop gets the activity marks,
// a call nobody talks to is ended with the watchdog's reason, the slot is
// freed and the enrollment released.
func TestPlanningCall_IdleCloseEndsIt(t *testing.T) {
	calls := newCallRunner()
	guard := idleclose.New(idleclose.Policy{Window: 20 * time.Millisecond, Sweep: 2 * time.Millisecond}, slog.New(slog.DiscardHandler))
	guardCtx, stopGuard := context.WithCancel(context.Background())
	t.Cleanup(stopGuard)
	go guard.Run(guardCtx)
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{IdleGuard: guard})

	tenantID := uuid.New()
	startCall(t, mgr, calls, tenantID, uuid.New())
	if cfg := calls.cfg(); cfg.Activity == nil || cfg.ConnectCycle == nil || cfg.MediaSuspect == nil {
		t.Error("the call's loop config lacks the Idle Close marks: the watchdog would end every call on schedule")
	}

	ended := waitCallOver(t, mgr, tenantID)
	if ended.State != session.PlanningStateEnded || ended.EndReason != idleclose.ReasonIdle {
		t.Errorf("idle-closed call = %+v, want ended with reason %q", ended, idleclose.ReasonIdle)
	}
	if !calls.wasCancelled() {
		t.Error("the Idle Close did not cancel the call's loop")
	}
	if n := guard.Enrolled(); n != 0 {
		t.Errorf("watchdog still tracks %d enrollment(s) after the call ended, want 0", n)
	}
	if _, err := mgr.StartPlanningCall(context.Background(), tenantID, uuid.New(), "", openCall()); err != nil {
		t.Errorf("StartPlanningCall after the Idle Close = %v, want success", err)
	}
}

// TestPlanningCall_StoppedCallKeepsItsReason: a stop that lands first is the
// call's reason even if a policy end fires on its heels.
func TestPlanningCall_StoppedCallKeepsItsReason(t *testing.T) {
	calls := newCallRunner()
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	tenantID := uuid.New()
	startCall(t, mgr, calls, tenantID, uuid.New())
	end := calls.spec().End

	ended, err := mgr.StopPlanningCall(context.Background(), tenantID)
	if err != nil {
		t.Fatalf("StopPlanningCall: %v", err)
	}
	end("allowance_exhausted: too late")
	if last, _ := mgr.PlanningCallStatus(tenantID); last != ended || last.EndReason != session.PlanningEndStopped {
		t.Errorf("status after a late policy end = %+v, want the stopped call %+v untouched", last, ended)
	}
}

// TestPlanningCall_PolicyEndKeepsItsReason is the other order: a stop pressed
// while a call the brain already ended is still unwinding must not relabel it
// as stopped — the GM is owed the real reason.
func TestPlanningCall_PolicyEndKeepsItsReason(t *testing.T) {
	calls := newCallRunner()
	calls.unwind = make(chan struct{})
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	tenantID := uuid.New()
	startCall(t, mgr, calls, tenantID, uuid.New())

	const reason = "allowance_exhausted: this month's included usage is used up"
	calls.spec().End(reason)
	waitUntil(t, "the policy end to cancel the loop", calls.wasCancelled)

	stopped := make(chan session.PlanningCall, 1)
	go func() {
		ended, err := mgr.StopPlanningCall(context.Background(), tenantID)
		if err != nil {
			t.Errorf("StopPlanningCall: %v", err)
		}
		stopped <- ended
	}()
	select {
	case ended := <-stopped:
		t.Fatalf("StopPlanningCall returned %+v while the loop was still unwinding", ended)
	case <-time.After(30 * time.Millisecond):
	}
	close(calls.unwind)

	if ended := <-stopped; ended.State != session.PlanningStateEnded || ended.EndReason != reason {
		t.Errorf("call stopped after its policy end = %+v, want ended with the policy's reason %q", ended, reason)
	}
}

// TestStopPlanningCall_CallerGivesUp: a stop whose ctx ends first returns that
// error; the call still ends in the background.
func TestStopPlanningCall_CallerGivesUp(t *testing.T) {
	calls := newCallRunner()
	calls.unwind = make(chan struct{})
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	tenantID := uuid.New()
	startCall(t, mgr, calls, tenantID, uuid.New())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := mgr.StopPlanningCall(ctx, tenantID); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("StopPlanningCall with an expiring ctx = %v, want context.DeadlineExceeded", err)
	}
	close(calls.unwind)
	if ended := waitCallOver(t, mgr, tenantID); ended.EndReason != session.PlanningEndStopped {
		t.Errorf("call after the abandoned stop = %+v, want ended with reason %q", ended, session.PlanningEndStopped)
	}
}

// TestPlanningCall_BrainEndsIt: spec.End is how the Butler's brain ends a call
// it can no longer answer in, and its reason becomes the call's EndReason.
func TestPlanningCall_BrainEndsIt(t *testing.T) {
	calls := newCallRunner()
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	tenantID := uuid.New()
	startCall(t, mgr, calls, tenantID, uuid.New())

	const reason = "planning_model_unavailable: the planning voice model has no usable key"
	calls.spec().End(reason)
	calls.spec().End("allowance_exhausted: a second reason must not replace the first")

	ended := waitCallOver(t, mgr, tenantID)
	if ended.State != session.PlanningStateEnded || ended.EndReason != reason {
		t.Errorf("call ended by its brain = %+v, want ended with reason %q", ended, reason)
	}
	if !calls.wasCancelled() {
		t.Error("spec.End did not cancel the call's loop")
	}
}

// TestPlanningCall_BrainEndsItWithoutAReason: an ended call always says why.
// A brain that gives no reason gets the code a client reads as a failure,
// rather than an ended call with an empty EndReason — which is how a running
// one looks.
func TestPlanningCall_BrainEndsItWithoutAReason(t *testing.T) {
	calls := newCallRunner()
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	tenantID := uuid.New()
	startCall(t, mgr, calls, tenantID, uuid.New())

	calls.spec().End("")

	if ended := waitCallOver(t, mgr, tenantID); ended.EndReason != "failed" {
		t.Errorf("call ended with no reason given = %+v, want EndReason %q", ended, "failed")
	}
}

// TestPlanningCall_LoopFailureEndsItFailed: a loop that returns by itself, with
// its ctx still live, is a fault. The call ends with the "failed" code followed
// by the same classified reason a failed Voice Session records (#123).
func TestPlanningCall_LoopFailureEndsItFailed(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"plain error", errors.New("boom"), "failed: loop_error: boom"},
		{"fatal gateway rejection", &wirenpc.FatalError{Reason: "invalid_bot_token", Err: errors.New("401")}, "failed: invalid_bot_token"},
		{"clean return", nil, "failed: the voice loop exited by itself"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := newCallRunner()
			mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
			tenantID := uuid.New()
			startCall(t, mgr, calls, tenantID, uuid.New())

			calls.exit(tc.err)

			ended := waitCallOver(t, mgr, tenantID)
			if ended.State != session.PlanningStateEnded || !strings.HasPrefix(ended.EndReason, tc.want) {
				t.Errorf("failed call = %+v, want ended with a reason starting %q", ended, tc.want)
			}
			if mgr.HasCapacity() != true {
				t.Error("the failed call still holds its slot")
			}
		})
	}
}

// TestPlanningCall_SpendCapsEndIt: the Tenant's caps apply to a call through
// the same meter a Voice Session gets (ADR-0046) — it is the loop's turn gate
// and rides the usage tee. The hard cap ends the call as it ends a session; the
// SOFT cap ends it too, because a Butler that may no longer answer is the whole
// call gone.
func TestPlanningCall_SpendCapsEndIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps storage.SpendCaps
		want string
	}{
		{"hard cap", storage.SpendCaps{HardUSD: fp(1.0)}, "spend_cap_hard: estimated spend crossed the hard cap"},
		{"soft cap", storage.SpendCaps{SoftUSD: fp(1.0)}, "spend_cap_soft: estimated spend crossed the soft cap"},
		{"soft cap below hard cap", storage.SpendCaps{SoftUSD: fp(1.0), HardUSD: fp(50)}, "spend_cap_soft: estimated spend crossed the soft cap"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.caps = tc.caps
			calls := newCallRunner()
			spy := &usageSpy{}
			mgr := planningManagerBase(t, store, calls, wirenpc.Config{Token: "test-token", StageMetrics: spy}, session.Deps{})
			tenantID := uuid.New()
			startCall(t, mgr, calls, tenantID, uuid.New())

			cfg := calls.cfg()
			if cfg.Gate == nil || !cfg.Gate.AllowTurn() {
				t.Fatal("a capped call needs the meter as its turn gate, open below the cap")
			}
			bigGroqLLM(cfg.StageMetrics) // ≈ $1.38 through the loop's recorder: over the cap
			if spy.count() != 1 {
				t.Errorf("base recorder saw %d usage call(s), want 1: the meter tee must wrap it, not replace it", spy.count())
			}

			ended := waitCallOver(t, mgr, tenantID)
			if ended.State != session.PlanningStateEnded || ended.EndReason != tc.want {
				t.Errorf("capped call = %+v, want ended with reason %q", ended, tc.want)
			}
			if !calls.wasCancelled() {
				t.Error("the cap did not cancel the call's loop")
			}
			// A Planning Call's spend is not the live Voice Session's.
			if got := mgr.Spend(tenantID); got != (spend.Status{}) {
				t.Errorf("Manager.Spend during/after a call = %+v, want the zero Status", got)
			}
		})
	}
}

// TestPlanningCall_SpecUsageIsTheMeter: the exchanges' LLM usage is recorded by
// the planning chat engine, not through the loop's recorder, so the runner is
// handed the call's meter as spec.Usage and usage sent there counts against the
// caps. Without caps there is no meter, and spec.Usage is then a TRUE nil
// interface — never a nil *spend.Meter inside one, which a runner could not
// tell from a real sink until it panicked.
func TestPlanningCall_SpecUsageIsTheMeter(t *testing.T) {
	t.Run("uncapped: nil", func(t *testing.T) {
		calls := newCallRunner()
		mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
		startCall(t, mgr, calls, uuid.New(), uuid.New())

		if usage := calls.spec().Usage; usage != nil {
			t.Fatalf("spec.Usage = %#v with no caps configured, want a nil interface", usage)
		}
		if gate := calls.cfg().Gate; gate != nil {
			t.Errorf("cfg.Gate = %#v with no caps configured, want nil", gate)
		}
	})

	t.Run("capped: counts against the hard cap", func(t *testing.T) {
		store := newFakeStore()
		store.caps = storage.SpendCaps{HardUSD: fp(1.0)}
		calls := newCallRunner()
		mgr := planningManager(t, store, calls, session.Deps{})
		tenantID := uuid.New()
		startCall(t, mgr, calls, tenantID, uuid.New())

		usage := calls.spec().Usage
		if usage == nil {
			t.Fatal("spec.Usage is nil for a capped call: its LLM usage would never reach the caps")
		}
		usage.LLMTokens(observe.ProviderGroq, "llama-3.3-70b-versatile", 1_000_000, 1_000_000)

		if ended := waitCallOver(t, mgr, tenantID); !strings.HasPrefix(ended.EndReason, "spend_cap_hard") {
			t.Errorf("call after LLM usage over the hard cap = %+v, want ended by spend_cap_hard", ended)
		}
	})
}

// TestStartPlanningCall_AllowanceGate: the monthly plan allowance (ADR-0055
// gate (b)) admits a call exactly as it admits a Voice Session — exhausted
// refuses the start and leaves nothing reserved, and a remainder below the
// Tenant's own hard cap becomes the call's hard cap, named in the reason.
func TestStartPlanningCall_AllowanceGate(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name  string
		state spend.AllowanceState
		want  error
	}{
		{"allowance exhausted", spend.AllowanceState{IncludedUSD: fp(15), MonthUSD: 15}, session.ErrAllowanceExhausted},
		{"platform ceiling reached", spend.AllowanceState{IncludedUSD: fp(5), MonthUSD: 1, CeilingUSD: fp(50), PlatformMonthUSD: 50}, session.ErrPlatformBudgetExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := newCallRunner()
			chk := &fakeAllowance{state: tc.state}
			mgr := planningManager(t, newFakeStore(), calls, session.Deps{Allowance: chk})
			tenantID := uuid.New()

			if _, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall()); !errors.Is(err, tc.want) {
				t.Fatalf("StartPlanningCall = %v, want %v", err, tc.want)
			}
			if chk.gotFor != tenantID {
				t.Errorf("allowance consulted for %s, want %s", chk.gotFor, tenantID)
			}
			if calls.runCount() != 0 {
				t.Error("the refused start ran the loop")
			}
			if !mgr.HasCapacity() {
				t.Error("the refused start left its reservation behind")
			}
			if _, ok := mgr.PlanningCallStatus(tenantID); ok {
				t.Error("the refused start left a call behind")
			}
		})
	}

	t.Run("read error fails closed", func(t *testing.T) {
		calls := newCallRunner()
		mgr := planningManager(t, newFakeStore(), calls, session.Deps{Allowance: &fakeAllowance{err: errors.New("db down")}})
		if _, err := mgr.StartPlanningCall(ctx, uuid.New(), uuid.New(), "", openCall()); err == nil {
			t.Fatal("StartPlanningCall succeeded with an unreadable allowance, want it refused")
		}
		if calls.runCount() != 0 || !mgr.HasCapacity() {
			t.Error("the refused start ran the loop or kept its reservation")
		}
	})

	t.Run("the remainder becomes the hard cap", func(t *testing.T) {
		store := newFakeStore()
		store.caps = storage.SpendCaps{HardUSD: fp(50)}
		calls := newCallRunner()
		chk := &fakeAllowance{state: spend.AllowanceState{IncludedUSD: fp(15), MonthUSD: 14.5}} // $0.50 left
		mgr := planningManager(t, store, calls, session.Deps{Allowance: chk})
		tenantID := uuid.New()
		startCall(t, mgr, calls, tenantID, uuid.New())

		bigGroqLLM(calls.cfg().StageMetrics) // ≈ $1.38: over the remainder, far below the Tenant's $50

		const want = "allowance_exhausted: estimated spend crossed the plan's monthly allowance"
		if ended := waitCallOver(t, mgr, tenantID); ended.EndReason != want {
			t.Errorf("call over its allowance remainder ended with %q, want %q", ended.EndReason, want)
		}
	})
}

// TestStartPlanningCall_Admission: the preconditions of a call's start are the
// ones of a Voice Session start, with the same errors, and a refused start
// keeps neither a slot nor a call.
func TestStartPlanningCall_Admission(t *testing.T) {
	ctx := context.Background()
	refused := func(t *testing.T, mgr *session.Manager, calls *callRunner, tenantID uuid.UUID, err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("StartPlanningCall = %v, want %v", err, want)
		}
		if calls.runCount() != 0 {
			t.Error("the refused start ran the loop")
		}
		if _, ok := mgr.PlanningCallStatus(tenantID); ok {
			t.Error("the refused start left a call behind")
		}
	}

	t.Run("no runner wired", func(t *testing.T) {
		mgr := newManager(t, newFakeStore(), newBlockingRunner().run, true)
		if mgr.PlanningAvailable() {
			t.Error("PlanningAvailable is true without a planning runner")
		}
		if _, err := mgr.StartPlanningCall(ctx, uuid.New(), uuid.New(), "", openCall()); !errors.Is(err, session.ErrVoiceUnavailable) {
			t.Errorf("StartPlanningCall without a runner = %v, want ErrVoiceUnavailable", err)
		}
	})

	t.Run("web-only mode", func(t *testing.T) {
		calls := newCallRunner()
		mgr := session.NewManager(newFakeStore(), newBlockingRunner().run, wirenpc.Config{Token: "test-token"}, nil,
			slog.New(slog.DiscardHandler), false, session.Deps{PlanningRun: calls.run})
		if mgr.PlanningAvailable() {
			t.Error("PlanningAvailable is true on a Manager that does not drive voice")
		}
		tenantID := uuid.New()
		_, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall())
		refused(t, mgr, calls, tenantID, err, session.ErrVoiceUnavailable)
	})

	t.Run("available", func(t *testing.T) {
		if mgr := planningManager(t, newFakeStore(), newCallRunner(), session.Deps{}); !mgr.PlanningAvailable() {
			t.Error("PlanningAvailable is false on a voice Manager with a planning runner")
		}
	})

	t.Run("Discord not linked", func(t *testing.T) {
		store := newFakeStore()
		store.dep = storage.DeploymentConfig{}
		calls := newCallRunner()
		mgr := planningManager(t, store, calls, session.Deps{})
		tenantID := uuid.New()
		_, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall())
		refused(t, mgr, calls, tenantID, err, session.ErrDiscordNotConfigured)
		if !mgr.HasCapacity() {
			t.Error("the refused start left its reservation behind")
		}
	})

	t.Run("no Bot token", func(t *testing.T) {
		calls := newCallRunner()
		mgr := planningManagerBase(t, newFakeStore(), calls, wirenpc.Config{}, session.Deps{})
		tenantID := uuid.New()
		_, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall())
		refused(t, mgr, calls, tenantID, err, session.ErrDiscordTokenMissing)
	})

	t.Run("saved Bot token unreadable", func(t *testing.T) {
		store := newFakeStore()
		store.dep.DiscordBotTokenLast4 = "abcd"
		store.dep.DiscordBotTokenCiphertext = []byte("not a ciphertext")
		calls := newCallRunner()
		mgr := planningManager(t, store, calls, session.Deps{})
		tenantID := uuid.New()
		_, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall())
		refused(t, mgr, calls, tenantID, err, session.ErrDiscordTokenUndecryptable)
	})

	t.Run("spend caps unreadable", func(t *testing.T) {
		store := newFakeStore()
		store.capsErr = errors.New("db down")
		calls := newCallRunner()
		mgr := planningManager(t, store, calls, session.Deps{})
		if _, err := mgr.StartPlanningCall(ctx, uuid.New(), uuid.New(), "", openCall()); err == nil {
			t.Fatal("StartPlanningCall succeeded with unreadable spend caps, want it refused")
		}
		if calls.runCount() != 0 || !mgr.HasCapacity() {
			t.Error("the refused start ran the loop or kept its reservation")
		}
	})

	t.Run("a panic in the start releases the reservation", func(t *testing.T) {
		store := newFakeStore()
		store.capsPanic = true
		calls := newCallRunner()
		mgr := planningManager(t, store, calls, session.Deps{})
		tenantID := uuid.New()
		func() {
			defer func() { _ = recover() }()
			_, _ = mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall())
		}()
		if _, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall()); err != nil {
			t.Errorf("StartPlanningCall after a panicked start = %v, want success: the reservation must not be stranded", err)
		}
	})

	t.Run("an explicit channel overrides the default", func(t *testing.T) {
		calls := newCallRunner()
		mgr := planningManager(t, newFakeStore(), calls, session.Deps{}) // default channel 444555666
		call, err := mgr.StartPlanningCall(ctx, uuid.New(), uuid.New(), "777888999", openCall())
		if err != nil {
			t.Fatalf("StartPlanningCall: %v", err)
		}
		<-calls.started
		if call.ChannelID != "777888999" || calls.cfg().Channel != "777888999" {
			t.Errorf("call channel = %q, loop channel = %q, want the explicit pick 777888999", call.ChannelID, calls.cfg().Channel)
		}
	})
}

// TestPlanningCall_UsageReachesTheLedger: a call's speech usage is bucketed
// into its own Usage Ledger (ADR-0054) and written through the UsageWriter
// while the call runs (#660) and once more when it ends.
func TestPlanningCall_UsageReachesTheLedger(t *testing.T) {
	usage := &fakeUsageWriter{}
	meterCh := make(chan int)
	started := make(chan struct{})
	run := func(ctx context.Context, cfg wirenpc.Config, _ session.PlanningSpec) error {
		close(started)
		for {
			select {
			case n := <-meterCh:
				cfg.StageMetrics.TTSCharacters(observe.ProviderElevenLabs, "eleven_v4_turbo", n)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	mgr := session.NewManager(newFakeStore(), newReRunner().run, wirenpc.Config{Token: "test-token"}, nil,
		slog.New(slog.DiscardHandler), true, session.Deps{Usage: usage, PlanningRun: run})
	t.Cleanup(mgr.Shutdown)
	mgr.SetUsageFlushIntervalForTest(5 * time.Millisecond)

	tenantID := uuid.New()
	if _, err := mgr.StartPlanningCall(context.Background(), tenantID, uuid.New(), "", openCall()); err != nil {
		t.Fatalf("StartPlanningCall: %v", err)
	}
	<-started

	meterCh <- 120
	waitUntil(t, "the interval flush while the call runs", func() bool { return usage.flushedChars() == 120 })
	if call, ok := mgr.PlanningCallStatus(tenantID); !ok || call.State == session.PlanningStateEnded {
		t.Fatal("call ended; the flush under test must happen while it runs")
	}

	// Stop the periodic flush from winning the race for the last batch, so the
	// end-of-call flush is what has to deliver it.
	mgr.SetUsageFlushIntervalForTest(time.Hour)
	meterCh <- 30
	if _, err := mgr.StopPlanningCall(context.Background(), tenantID); err != nil {
		t.Fatalf("StopPlanningCall: %v", err)
	}
	if got := usage.flushedChars(); got != 150 {
		t.Errorf("flushed chars after the stop = %d, want 150 (every unit of usage flushed exactly once)", got)
	}
}

// TestPlanningCall_RunsNoSessionFinalizer: nothing a Voice Session does at its
// end happens at the end of a call — no transcript drain, no terminal row, no
// Highlights finalize, no appearance index, no Session Journal, no chunk flush.
// Each of them is keyed by a voice_sessions id a call does not have.
func TestPlanningCall_RunsNoSessionFinalizer(t *testing.T) {
	store := newFakeStore()
	calls := newCallRunner()
	transcript := &fakeFinalizer{}
	chunks := &fakeChunkFinalizer{store: store}
	hl := &spyHighlighter{}
	jobs := &sessionJobSpy{}
	mgr := planningManager(t, store, calls, session.Deps{
		Transcript: transcript, Chunker: chunks, Highlights: hl, Appearances: jobs, Journals: jobs,
	})

	tenantID := uuid.New()
	startCall(t, mgr, calls, tenantID, uuid.New())
	if _, err := mgr.StopPlanningCall(context.Background(), tenantID); err != nil {
		t.Fatalf("StopPlanningCall: %v", err)
	}

	if _, n := transcript.seen(); n != 0 {
		t.Errorf("transcript finalized %d time(s), want 0", n)
	}
	if _, n, _ := chunks.seen(); n != 0 {
		t.Errorf("chunk flush ran %d time(s), want 0", n)
	}
	if begins, finals := hl.seen(); begins != 0 || finals != 0 {
		t.Errorf("Highlights begin/finalize = %d/%d, want 0/0", begins, finals)
	}
	if n := jobs.calls.Load(); n != 0 {
		t.Errorf("appearance index / Session Journal enqueued %d time(s), want 0", n)
	}
	if created, ended := store.counts(); created != 0 || ended != 0 {
		t.Errorf("voice_sessions writes = %d created / %d closed, want none", created, ended)
	}
}

// TestIsCampaignLive_DuringAPlanningCall: the archive/delete guard holds a
// Campaign whose Butler is in a call, and lets go when the call ends.
func TestIsCampaignLive_DuringAPlanningCall(t *testing.T) {
	calls := newCallRunner()
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	tenantID, campaignID := uuid.New(), uuid.New()
	startCall(t, mgr, calls, tenantID, campaignID)

	if !mgr.IsCampaignLive(campaignID) {
		t.Error("IsCampaignLive is false for the Campaign of a running Planning Call")
	}
	if mgr.IsCampaignLive(uuid.New()) {
		t.Error("IsCampaignLive is true for a Campaign with no presence")
	}
	if _, err := mgr.StopPlanningCall(context.Background(), tenantID); err != nil {
		t.Fatalf("StopPlanningCall: %v", err)
	}
	if mgr.IsCampaignLive(campaignID) {
		t.Error("IsCampaignLive is still true after the Planning Call ended")
	}
}

// TestShutdown_DrainsPlanningCalls: Shutdown cancels a running call and waits
// for it to be over, beside the Voice Sessions, and no call starts afterwards.
func TestShutdown_DrainsPlanningCalls(t *testing.T) {
	store := newFakeStore()
	calls := newCallRunner()
	calls.unwind = make(chan struct{})
	usage := &fakeUsageWriter{}
	mgr := planningManager(t, store, calls, session.Deps{MaxSessions: 2, Usage: usage})
	callTenant, sessionTenant := uuid.New(), uuid.New()
	startCall(t, mgr, calls, callTenant, uuid.New())
	calls.cfg().StageMetrics.TTSCharacters(observe.ProviderElevenLabs, "eleven_v4_turbo", 40)
	vs, err := mgr.Start(context.Background(), sessionTenant, uuid.New(), "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	down := make(chan struct{})
	go func() {
		mgr.Shutdown()
		close(down)
	}()
	select {
	case <-down:
		t.Fatal("Shutdown returned while the Planning Call's loop was still unwinding")
	case <-time.After(30 * time.Millisecond):
	}
	close(calls.unwind)
	<-down

	if !calls.wasCancelled() {
		t.Error("Shutdown did not cancel the Planning Call's loop")
	}
	if mgr.AnyPlanningCall() {
		t.Error("Shutdown returned while a Planning Call still held its slot")
	}
	if last, ok := mgr.PlanningCallStatus(callTenant); !ok || last.State != session.PlanningStateEnded || last.EndReason != session.PlanningEndStopped {
		t.Errorf("call after Shutdown = %+v (ok=%v), want ended with reason %q", last, ok, session.PlanningEndStopped)
	}
	if got := usage.flushedChars(); got != 40 {
		t.Errorf("usage flushed by the time Shutdown returned = %d chars, want 40", got)
	}
	if got := store.session(vs.ID).Status; got != storage.VoiceSessionEnded {
		t.Errorf("Voice Session row after Shutdown = %q, want ended: the call must not get in its way", got)
	}
	if _, err := mgr.StartPlanningCall(context.Background(), callTenant, uuid.New(), "", openCall()); !errors.Is(err, session.ErrManagerClosed) {
		t.Errorf("StartPlanningCall after Shutdown = %v, want ErrManagerClosed", err)
	}
}

// TestStartPlanningCall_RacingShutdown: a Shutdown that lands while a start is
// in its unlocked I/O phase wins — no loop is launched that nothing would ever
// cancel, and no Idle Close enrollment is left for the watchdog to sweep.
func TestStartPlanningCall_RacingShutdown(t *testing.T) {
	store := newFakeStore()
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	store.depGate, store.depEntered = gate, entered
	calls := newCallRunner()
	guard := idleclose.New(idleclose.Policy{Window: time.Hour, Sweep: time.Hour}, slog.New(slog.DiscardHandler))
	mgr := planningManager(t, store, calls, session.Deps{IdleGuard: guard})
	tenantID := uuid.New()

	started := make(chan error, 1)
	go func() {
		_, err := mgr.StartPlanningCall(context.Background(), tenantID, uuid.New(), "", openCall())
		started <- err
	}()
	<-entered // the start is parked in its unlocked I/O phase
	mgr.Shutdown()
	close(gate)

	if err := <-started; !errors.Is(err, session.ErrManagerClosed) {
		t.Fatalf("StartPlanningCall racing Shutdown = %v, want ErrManagerClosed", err)
	}
	if calls.runCount() != 0 {
		t.Error("a loop was launched after Shutdown")
	}
	if n := guard.Enrolled(); n != 0 {
		t.Errorf("watchdog tracks %d enrollment(s) for a call that never ran, want 0", n)
	}
	if _, ok := mgr.PlanningCallStatus(tenantID); ok {
		t.Error("the refused start left a call behind")
	}
}

// TestPlanningCallStatus_TombstoneExpires: an ended call stays readable for
// PlanningTombstoneTTL so the web can say why it ended, and no longer. The read
// that finds it too old drops it, and so does any later start.
func TestPlanningCallStatus_TombstoneExpires(t *testing.T) {
	ctx := context.Background()

	t.Run("on read", func(t *testing.T) {
		calls := newCallRunner()
		mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
		tenantID := uuid.New()
		if _, ok := mgr.PlanningCallStatus(tenantID); ok {
			t.Fatal("PlanningCallStatus reports a call for a Tenant that never had one")
		}
		startCall(t, mgr, calls, tenantID, uuid.New())
		ended, err := mgr.StopPlanningCall(ctx, tenantID)
		if err != nil {
			t.Fatalf("StopPlanningCall: %v", err)
		}

		mgr.AgePlanningTombstoneForTest(tenantID, session.PlanningTombstoneTTL-time.Minute)
		if last, ok := mgr.PlanningCallStatus(tenantID); !ok || last.ID != ended.ID {
			t.Fatalf("status a minute before the TTL = %+v (ok=%v), want the ended call", last, ok)
		}
		mgr.AgePlanningTombstoneForTest(tenantID, time.Minute)
		if last, ok := mgr.PlanningCallStatus(tenantID); ok {
			t.Errorf("status at the TTL = %+v, want none", last)
		}
		if n := mgr.PlanningTombstonesForTest(); n != 0 {
			t.Errorf("%d tombstone(s) kept after the expiring read, want 0", n)
		}
	})

	t.Run("replaced and swept by the next start", func(t *testing.T) {
		calls := newCallRunner()
		mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
		tenantA, tenantB, tenantC := uuid.New(), uuid.New(), uuid.New()
		for _, tenantID := range []uuid.UUID{tenantA, tenantB, tenantC} {
			if _, err := mgr.StartPlanningCall(ctx, tenantID, uuid.New(), "", openCall()); err != nil {
				t.Fatalf("StartPlanningCall: %v", err)
			}
			if _, err := mgr.StopPlanningCall(ctx, tenantID); err != nil {
				t.Fatalf("StopPlanningCall: %v", err)
			}
		}
		if n := mgr.PlanningTombstonesForTest(); n != 3 {
			t.Fatalf("%d tombstone(s) after three ended calls, want 3", n)
		}
		mgr.AgePlanningTombstoneForTest(tenantB, session.PlanningTombstoneTTL) // expired, never read again

		running, err := mgr.StartPlanningCall(ctx, tenantA, uuid.New(), "", openCall())
		if err != nil {
			t.Fatalf("StartPlanningCall: %v", err)
		}
		// A's old tombstone gave way to its running call, B's expired one was
		// swept, C's fresh one is untouched.
		if n := mgr.PlanningTombstonesForTest(); n != 1 {
			t.Errorf("%d tombstone(s) after the next start, want 1", n)
		}
		if now, ok := mgr.PlanningCallStatus(tenantA); !ok || now.ID != running.ID || now.State == session.PlanningStateEnded {
			t.Errorf("status of the restarted Tenant = %+v (ok=%v), want its running call", now, ok)
		}
		if _, ok := mgr.PlanningCallStatus(tenantB); ok {
			t.Error("the expired tombstone survived the sweep")
		}
		if last, ok := mgr.PlanningCallStatus(tenantC); !ok || last.State != session.PlanningStateEnded {
			t.Errorf("status of the untouched Tenant = %+v (ok=%v), want its ended call", last, ok)
		}
	})
}

// syncBuffer is a bytes.Buffer safe to log into from the Manager's goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) lines() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Split(strings.TrimSpace(b.buf.String()), "\n")
}

// TestPlanningCall_LogsWhoWasHeard: whether a call was open to all decides
// whose voice was processed, and the audit trail records only the ids of the
// start request — so the flag is in the Manager's start and end log lines.
func TestPlanningCall_LogsWhoWasHeard(t *testing.T) {
	logs := &syncBuffer{}
	calls := newCallRunner()
	mgr := session.NewManager(newFakeStore(), newReRunner().run, wirenpc.Config{Token: "test-token"}, nil,
		slog.New(slog.NewTextHandler(logs, nil)), true, session.Deps{PlanningRun: calls.run})
	t.Cleanup(mgr.Shutdown)

	tenantID := uuid.New()
	call := startCall(t, mgr, calls, tenantID, uuid.New())
	if _, err := mgr.StopPlanningCall(context.Background(), tenantID); err != nil {
		t.Fatalf("StopPlanningCall: %v", err)
	}

	for _, msg := range []string{`msg="planning call started"`, `msg="planning call ended"`} {
		var line string
		for _, l := range logs.lines() {
			if strings.Contains(l, msg) {
				line = l
			}
		}
		if line == "" {
			t.Errorf("no log line with %s", msg)
			continue
		}
		for _, attr := range []string{"open_to_all=true", "planning_call=" + call.ID.String(), "tenant=" + tenantID.String()} {
			if !strings.Contains(line, attr) {
				t.Errorf("log line %q lacks %s", line, attr)
			}
		}
	}
}

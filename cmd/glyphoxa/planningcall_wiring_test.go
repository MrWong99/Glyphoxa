package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/planchat"
	"github.com/MrWong99/Glyphoxa/internal/planvoice"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
)

// The in-process Manager is what managementMounts hands the ChatService as its
// Planning Call control in all Mode (ADR-0074), through a type assertion: if
// the Manager's method set drifts from the RPC seam, that assertion quietly
// fails and the deployment reports calls unavailable. On the web tier of a
// split deployment the same assertion must find the claim-plane pair
// (splitControl), which is also what the Discord health check reads a call
// from.
var (
	_ rpc.PlanningCallControl = (*session.Manager)(nil)
	_ sessionControl          = splitControl{}
	_ rpc.PlanningCallControl = splitControl{}
	_ planningCallReader      = splitControl{}
)

// planningStatusCtx is the optional ctx-aware status read of the RPC layer
// (rpc.planningCallStatusCtx), restated here because that one is unexported.
type planningStatusCtx interface {
	PlanningCallStatusContext(ctx context.Context, tenantID uuid.UUID) (session.PlanningCall, bool, error)
}

// The claim-plane control of Voice Sessions runs no Planning Calls by itself:
// a Voice Instance wires it alone, and must offer none.
func TestIntentControlRunsNoPlanningCalls(t *testing.T) {
	var ctl sessionControl = (*session.IntentControl)(nil)
	if _, ok := ctl.(rpc.PlanningCallControl); ok {
		t.Fatal("the claim-plane IntentControl satisfies rpc.PlanningCallControl by itself")
	}
}

// All Mode is wired as it was: the web tier's control is the Manager itself,
// the ChatService finds its Planning Call control on it, and it has no
// ctx-aware status read, so the handlers read its memory as before. The plane
// switch does not reach it.
func TestWebSessionControl_AllModeIsTheManager(t *testing.T) {
	mgr := &session.Manager{}
	for _, plane := range []string{"", "off"} {
		ctl := webSessionControl(mgr, true, nil, nil, envOf(map[string]string{"GLYPHOXA_PLANNING_CALL_PLANE": plane}), nil)
		if got, ok := ctl.(*session.Manager); !ok || got != mgr {
			t.Fatalf("plane %q: all Mode control is %T, want the Manager it was given", plane, ctl)
		}
		if _, ok := ctl.(rpc.PlanningCallControl); !ok {
			t.Errorf("plane %q: the Manager is not found as the Planning Call control", plane)
		}
		if _, ok := ctl.(planningStatusCtx); ok {
			t.Errorf("plane %q: the Manager has the claim plane's ctx-aware status read", plane)
		}
		if newVoicePresence(ctl).calls == nil {
			t.Errorf("plane %q: the health check does not read the Manager's calls", plane)
		}
	}
}

// The web tier of a split deployment drives both the Voice Session and the
// Planning Call through the claim plane, as one control. With the plane
// switched off it is still that pair, so a running call is reported, guarded
// and can be stopped; only new calls are refused.
func TestWebSessionControl_SplitModeIsTheClaimPlanePair(t *testing.T) {
	for _, tc := range []struct {
		plane string
		want  bool
	}{{"", true}, {"on", true}, {"off", false}} {
		ctl := webSessionControl(&session.Manager{}, false, nil, nil, envOf(map[string]string{"GLYPHOXA_PLANNING_CALL_PLANE": tc.plane}), nil)
		pair, ok := ctl.(splitControl)
		if !ok || pair.IntentControl == nil || pair.PlanningIntentControl == nil {
			t.Fatalf("plane %q: split control is %T, want a splitControl with both halves", tc.plane, ctl)
		}
		calls, ok := ctl.(rpc.PlanningCallControl)
		if !ok {
			t.Fatalf("plane %q: the split control is not found as the Planning Call control", tc.plane)
		}
		if got := calls.PlanningAvailable(); got != tc.want {
			t.Errorf("plane %q: PlanningAvailable = %v, want %v", tc.plane, got, tc.want)
		}
		if _, ok := ctl.(planningStatusCtx); !ok {
			t.Errorf("plane %q: the split control has no ctx-aware status read", tc.plane)
		}
		if newVoicePresence(ctl).calls == nil {
			t.Errorf("plane %q: the health check does not read the plane's calls", tc.plane)
		}
		if !tc.want {
			// Refused before the store (nil here) is touched.
			if _, err := calls.StartPlanningCall(context.Background(), uuid.New(), uuid.New(), "", session.PlanningOptions{}); !errors.Is(err, session.ErrVoiceUnavailable) {
				t.Errorf("plane off: Start = %v, want ErrVoiceUnavailable", err)
			}
		}
	}
}

// GLYPHOXA_PLANNING_CALL_PLANE: "off" switches new calls off, anything else
// (unset included) leaves them on.
func TestPlanningCallPlaneEnabled(t *testing.T) {
	for v, want := range map[string]bool{"": true, "on": true, "true": true, "0": true, "off": false, " OFF ": false, "Off": false} {
		if got := planningCallPlaneEnabled(envOf(map[string]string{"GLYPHOXA_PLANNING_CALL_PLANE": v})); got != want {
			t.Errorf("GLYPHOXA_PLANNING_CALL_PLANE=%q: enabled = %v, want %v", v, got, want)
		}
	}
}

// planeOutcomes is a session.PlanningClaimMetrics that counts nothing.
type planeOutcomes struct{}

func (*planeOutcomes) PlanningCallIntent(string) {}

// The web tier judges a call's heartbeat by the expiry the Voice Instances
// reap by, takes its switch from the plane's env var, and counts the offers
// it gives up on the recorder it is handed. The poll and the budgets are the
// control's own defaults: they are not the session knobs.
func TestPlanningIntentControlConfig(t *testing.T) {
	cfg := planningIntentControlConfig(envOf(nil), nil)
	if !cfg.AcceptStarts || cfg.Expiry != defaultVoiceHeartbeatExpiry || cfg.Metrics != nil {
		t.Errorf("defaults = %+v, want starts accepted, the default heartbeat expiry and no recorder", cfg)
	}
	recorder := &planeOutcomes{}
	cfg = planningIntentControlConfig(envOf(map[string]string{
		"GLYPHOXA_PLANNING_CALL_PLANE":      "off",
		"GLYPHOXA_VOICE_HEARTBEAT_EXPIRY":   "45s",
		"GLYPHOXA_VOICE_CLAIM_POLL":         "9s",
		"GLYPHOXA_VOICE_HEARTBEAT_INTERVAL": "9s",
	}), recorder)
	want := session.PlanningIntentControlConfig{AcceptStarts: false, Expiry: 45 * time.Second, Metrics: recorder}
	if cfg != want {
		t.Errorf("config = %+v, want %+v", cfg, want)
	}
}

// Each process of a split deployment says once at boot whether Planning Calls
// are on for it, so an operator who flips the switch sees that it took. A
// value that is set and is not "off" leaves the plane on and is warned about:
// "false" or "0" was most likely meant to switch it off.
func TestLogPlanningCallPlane(t *testing.T) {
	for _, tc := range []struct {
		value, state string
		warns        int
	}{
		{"", "on", 0},
		{"off", "off", 0},
		{" OFF ", "off", 0},
		{"false", "on", 1},
		{"0", "on", 1},
		{"disabled", "on", 1},
		{"on", "on", 1},
	} {
		var buf bytes.Buffer
		logPlanningCallPlane(slog.New(slog.NewTextHandler(&buf, nil)), envOf(map[string]string{"GLYPHOXA_PLANNING_CALL_PLANE": tc.value}))
		got := buf.String()
		if n := strings.Count(got, `level=INFO msg="planning call plane" state=`+tc.state+"\n"); n != 1 {
			t.Errorf("GLYPHOXA_PLANNING_CALL_PLANE=%q logged %q, want one Info line with state=%s", tc.value, got, tc.state)
		}
		if n := strings.Count(got, "level=WARN"); n != tc.warns {
			t.Errorf("GLYPHOXA_PLANNING_CALL_PLANE=%q warned %d times, want %d: %q", tc.value, n, tc.warns, got)
		}
		if tc.warns > 0 && !strings.Contains(got, "value="+tc.value) {
			t.Errorf("the warning does not name the value %q: %q", tc.value, got)
		}
	}
	// No logger is no reason to panic at boot.
	logPlanningCallPlane(nil, envOf(nil))
}

// The web tier of a split deployment logs the plane's state when it builds
// its control. All Mode has no plane and logs nothing of it.
func TestWebSessionControl_LogsThePlaneStateInSplitModeOnly(t *testing.T) {
	for _, tc := range []struct {
		withVoice bool
		want      int
	}{{false, 1}, {true, 0}} {
		var buf bytes.Buffer
		webSessionControl(&session.Manager{}, tc.withVoice, nil, slog.New(slog.NewTextHandler(&buf, nil)),
			envOf(map[string]string{"GLYPHOXA_PLANNING_CALL_PLANE": "off"}), nil)
		if n := strings.Count(buf.String(), `msg="planning call plane" state=off`); n != tc.want {
			t.Errorf("withVoice=%v: the plane's state was logged %d times, want %d: %q", tc.withVoice, n, tc.want, buf.String())
		}
	}
}

// A Voice Instance logs the plane's state as well, read from its own
// environment.
func TestRunVoiceWorker_LogsThePlaneState(t *testing.T) {
	if n := strings.Count(funcBody(t, "runVoiceWorker"), "logPlanningCallPlane(log, os.Getenv)"); n != 1 {
		t.Errorf("runVoiceWorker logs the plane's state %d times, want once", n)
	}
}

// A Voice Instance that polls too rarely lets offers run out of their claim
// window before it looks: warned at boot, not clamped.
func TestWarnPlanningClaimCadence(t *testing.T) {
	warns := func(poll time.Duration) int {
		h := &countingHandler{}
		warnPlanningClaimCadence(session.ClaimLoopConfig{Poll: poll}, slog.New(h))
		return h.warns
	}
	if n := warns(defaultVoiceClaimPoll); n != 0 {
		t.Errorf("the default claim poll warned %d times, want 0", n)
	}
	if n := warns(5 * time.Second); n != 0 {
		t.Errorf("a 5s claim poll (three polls inside the window) warned %d times, want 0", n)
	}
	if n := warns(6 * time.Second); n != 1 {
		t.Errorf("a 6s claim poll warned %d times, want 1", n)
	}
}

// funcBody returns the source of the named top-level function of main.go.
func funcBody(t *testing.T, name string) string {
	t.Helper()
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	s := string(src)
	i := strings.Index(s, "\nfunc "+name+"(")
	if i < 0 {
		t.Fatalf("main.go has no func %s", name)
	}
	body := s[i:]
	return body[:strings.Index(body, "\n}\n")]
}

// A Voice Instance hosts Planning Calls only with the plane on: the runner
// that makes its Manager able to run one hangs off the switch, and is set
// before the Manager is built from the dependency set it is copied out of. The
// claim loop comes from newVoiceWorkerClaimLoop, which sweeps the planning
// rows whatever the switch says.
func TestRunVoiceWorker_PlanningHangsOffThePlaneSwitch(t *testing.T) {
	body := funcBody(t, "runVoiceWorker")
	for _, want := range []string{
		"planningPlane := planningCallPlaneEnabled(os.Getenv)",
		"if planningPlane {\n\t\tplanEngine := newPlanningChatEngine(",
		"loop := newVoiceWorkerClaimLoop(store, mgr, instanceID, metrics, planningPlane, os.Getenv, log)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("runVoiceWorker no longer contains %q", want)
		}
	}
	for _, once := range []string{"deps.PlanningRun = ", "newVoiceWorkerClaimLoop(", "vd.newManager(", "if planningPlane {"} {
		if n := strings.Count(body, once); n != 1 {
			t.Errorf("runVoiceWorker contains %q %d times, want 1", once, n)
		}
	}
	if strings.Contains(body, "session.NewClaimLoop(") || strings.Contains(body, "loop.SetPlanning(") {
		t.Error("runVoiceWorker builds its claim loop itself, beside newVoiceWorkerClaimLoop")
	}
	// The Manager takes its dependency set by value: a runner set after it is
	// built never reaches it, and the instance would claim no offer.
	if runner, mgr := strings.Index(body, "deps.PlanningRun = "), strings.Index(body, "vd.newManager("); runner > mgr {
		t.Error("runVoiceWorker sets the Planning Call runner after it built the Manager")
	}
	// The worker's own control stays the plain claim-plane one: its slash
	// commands start and end Voice Sessions, never calls.
	if strings.Contains(body, "splitControl") || strings.Contains(body, "NewPlanningIntentControl") {
		t.Error("runVoiceWorker builds a Planning Call control; only the web tier has one")
	}
}

// claimPlaneStub is an empty claim plane: nothing is pending or offered, and
// it counts what a Voice Instance's claim loop asks of its planning side.
// Every query a tick does not issue over an empty plane is the nil embedded
// interface's.
type claimPlaneStub struct {
	session.IntentStore
	session.PlanningClaimStore

	mu                      sync.Mutex
	claims, expires, purges int
}

func (*claimPlaneStub) ReapDeadVoiceSessionIntents(context.Context, time.Duration) (int64, error) {
	return 0, nil
}

func (*claimPlaneStub) ReconcileWorkerOrphanedVoiceSessions(context.Context) (int64, error) {
	return 0, nil
}

func (*claimPlaneStub) SweepOrphanedVoiceSessionControls(context.Context, time.Duration) (int64, error) {
	return 0, nil
}

func (*claimPlaneStub) ScrubSettledVoiceSessionControlText(context.Context) (int64, error) {
	return 0, nil
}

func (*claimPlaneStub) ClaimVoiceSessionIntent(context.Context, string) (storage.VoiceSessionIntent, error) {
	return storage.VoiceSessionIntent{}, storage.ErrNotFound
}

func (s *claimPlaneStub) ClaimPlanningCallIntent(context.Context, string) (storage.VoiceSessionIntent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claims++
	return storage.VoiceSessionIntent{}, storage.ErrNotFound
}

func (s *claimPlaneStub) ExpirePlanningCallOffers(context.Context, uuid.NullUUID, string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expires++
	return 0, nil
}

func (s *claimPlaneStub) PurgeSettledPlanningCallIntents(context.Context, uuid.NullUUID, time.Duration) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purges++
	return 0, nil
}

func (s *claimPlaneStub) counts() (claims, expires, purges int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claims, s.expires, s.purges
}

// The claim loop of a Voice Instance sweeps the planning rows (expires stale
// offers, purges settled rows) whatever the plane switch says, so their
// retention holds while calls are switched off. It looks for offers only over
// a Manager that was given a Planning Call runner, which is what the switch
// decides in runVoiceWorker.
func TestNewVoiceWorkerClaimLoop_SweepsWhateverThePlaneSwitchSays(t *testing.T) {
	for name, planeOn := range map[string]bool{"plane on": true, "plane off": false} {
		t.Run(name, func(t *testing.T) {
			store, vd := unbackedVoiceDeps(nil)
			log := slog.New(slog.DiscardHandler)
			deps := vd.deps
			if planeOn {
				deps.PlanningRun = func(context.Context, wirenpc.Config, session.PlanningSpec) error { return nil }
			}
			mgr := vd.newManager(store, nil, wirenpc.Config{}, nil, log, true, deps)
			t.Cleanup(mgr.Shutdown)
			if got := mgr.PlanningAvailable(); got != planeOn {
				t.Fatalf("Manager.PlanningAvailable() = %v, want %v", got, planeOn)
			}

			plane := &claimPlaneStub{}
			loop := newVoiceWorkerClaimLoop(plane, mgr, "vi-test", nil, planeOn,
				envOf(map[string]string{"GLYPHOXA_VOICE_CLAIM_POLL": "5ms"}), log)
			ctx, cancel := context.WithCancel(context.Background())
			ran := make(chan struct{})
			go func() {
				defer close(ran)
				loop.Run(ctx)
			}()
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, expires, _ := plane.counts(); expires >= 3 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the claim loop did not expire offers on every tick")
				}
				time.Sleep(time.Millisecond)
			}
			cancel()
			<-ran

			claims, _, purges := plane.counts()
			if purges != 1 {
				t.Errorf("purges of settled planning rows = %d, want 1: the first tick's", purges)
			}
			if planeOn && claims == 0 {
				t.Error("an instance with the plane on never looked for an offer")
			}
			if !planeOn && claims != 0 {
				t.Errorf("an instance with the plane off looked for an offer %d times", claims)
			}
		})
	}
}

// The check of the claim poll against an offer's claim window is for an
// instance that hosts calls: one with the plane off claims no offer, however
// rarely it polls.
func TestNewVoiceWorkerClaimLoop_WarnsAboutTheCadenceOnlyWithThePlaneOn(t *testing.T) {
	for planeOn, want := range map[bool]int{true: 1, false: 0} {
		h := &countingHandler{}
		newVoiceWorkerClaimLoop(&claimPlaneStub{}, &session.Manager{}, "vi-test", nil, planeOn,
			envOf(map[string]string{"GLYPHOXA_VOICE_CLAIM_POLL": "6s"}), slog.New(h))
		if h.warns != want {
			t.Errorf("plane on = %v: a 6s claim poll warned %d times, want %d", planeOn, h.warns, want)
		}
	}
}

// runWeb takes its control from webSessionControl and nowhere else, and gives
// its own Manager a Planning Call runner only in all Mode.
func TestRunWeb_ControlComesFromWebSessionControl(t *testing.T) {
	body := funcBody(t, "runWeb")
	for _, want := range []string{
		// The recorder is what counts the offers the web tier gives up.
		"sessionCtl := webSessionControl(mgr, withVoice, store, log, os.Getenv, metrics)",
		"if withVoice {\n\t\tplanEngine := newPlanningChatEngine(",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("runWeb no longer contains %q", want)
		}
	}
	if strings.Contains(body, "NewIntentControl(") || strings.Contains(body, "NewPlanningIntentControl(") {
		t.Error("runWeb builds a claim-plane control itself, beside webSessionControl")
	}
}

// presenceStub is a sessionControl whose Voice Session and Planning Call reads
// are scripted; every other method is the nil embedded interface's.
type presenceStub struct {
	sessionControl
	sessionLive bool
	sessionErr  error
	call        session.PlanningCall
	hasCall     bool
}

func (s presenceStub) Active(context.Context, uuid.UUID) (storage.VoiceSession, bool, error) {
	return storage.VoiceSession{}, s.sessionLive, s.sessionErr
}

func (s presenceStub) PlanningCallStatus(uuid.UUID) (session.PlanningCall, bool) {
	return s.call, s.hasCall
}

// sessionOnlyStub runs no Planning Calls, like the claim-plane control.
type sessionOnlyStub struct {
	sessionControl
	live bool
}

func (s sessionOnlyStub) Active(context.Context, uuid.UUID) (storage.VoiceSession, bool, error) {
	return storage.VoiceSession{}, s.live, nil
}

func TestVoicePresence(t *testing.T) {
	readErr := errors.New("store down")
	tests := []struct {
		name     string
		ctl      sessionControl
		wantLive bool
		wantErr  error
	}{
		{"nothing running", presenceStub{}, false, nil},
		{"voice session live", presenceStub{sessionLive: true}, true, nil},
		{"planning call connecting", presenceStub{hasCall: true, call: session.PlanningCall{State: session.PlanningStateConnecting}}, true, nil},
		{"planning call live", presenceStub{hasCall: true, call: session.PlanningCall{State: session.PlanningStateLive}}, true, nil},
		{"ended planning call still readable", presenceStub{hasCall: true, call: session.PlanningCall{State: session.PlanningStateEnded}}, false, nil},
		{"session read error is passed on, the call is not consulted", presenceStub{sessionErr: readErr, hasCall: true, call: session.PlanningCall{State: session.PlanningStateLive}}, false, readErr},
		{"control without planning calls, idle", sessionOnlyStub{}, false, nil},
		{"control without planning calls, live", sessionOnlyStub{live: true}, true, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, live, err := newVoicePresence(tt.ctl).Active(context.Background(), uuid.New())
			if live != tt.wantLive || !errors.Is(err, tt.wantErr) {
				t.Errorf("Active = live %v, err %v; want live %v, err %v", live, err, tt.wantLive, tt.wantErr)
			}
		})
	}
}

// campaignsStub answers the runner's one store read.
type campaignsStub struct {
	gotTenant, gotCampaign uuid.UUID
	err                    error
}

func (c *campaignsStub) GetCampaignInTenant(_ context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	c.gotTenant, c.gotCampaign = tenantID, id
	return storage.Campaign{}, c.err
}

// A call whose Campaign cannot be read in its Tenant never reaches the voice
// loop: the runner returns the failure and the Manager ends the call "failed".
func TestPlanningRunner_CampaignOutsideTheTenantNeverRuns(t *testing.T) {
	campaigns := &campaignsStub{err: storage.ErrNotFound}
	run := newPlanningRunner(campaigns, nil, nil, nil, nil)
	spec := session.PlanningSpec{TenantID: uuid.New(), CampaignID: uuid.New(), ThreadID: uuid.New()}

	err := run(context.Background(), wirenpc.Config{}, spec)

	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("runner err = %v, want it to wrap storage.ErrNotFound", err)
	}
	if campaigns.gotTenant != spec.TenantID || campaigns.gotCampaign != spec.CampaignID {
		t.Errorf("campaign read for tenant %s campaign %s, want the call's own %s / %s",
			campaigns.gotTenant, campaigns.gotCampaign, spec.TenantID, spec.CampaignID)
	}
}

// planningGMPredicate is the Game Master of a Planning Call, who alone is heard
// when the call is not open to all: the verdict it is given, with the empty (unattributed) speaker refused before
// the verdict is asked. Dev mode admits everyone, as the Butler's gate does.
func TestPlanningGMPredicate(t *testing.T) {
	tenantA, tenantB := uuid.New(), uuid.New()
	asked := 0
	isOperator := func(tenantID uuid.UUID, id string) bool {
		asked++
		return tenantID == tenantA && id == "111"
	}

	gate := planningGMPredicate(false, isOperator)
	if !gate(tenantA, "111") {
		t.Error("the Tenant's operator is not admitted")
	}
	if gate(tenantB, "111") || gate(tenantA, "999") {
		t.Error("somebody the verdict refuses is admitted")
	}
	asked = 0
	permissive := planningGMPredicate(false, func(uuid.UUID, string) bool { asked++; return true })
	if permissive(tenantA, "") || asked != 0 {
		t.Errorf("the empty speaker: admitted or the verdict was asked %d time(s); want refused unasked", asked)
	}

	dev := planningGMPredicate(true, isOperator)
	if !dev(tenantB, "999") || !dev(tenantA, "glyphoxa-dev-operator") {
		t.Error("dev mode does not admit every speaker")
	}
}

// The composition root gives a Planning Call the bound-only verdict
// (IsOperatorOfTenant: the Tenant's operator, no Platform Admin override) and
// leaves the Butler's gate of a Voice Session and the slash-command Gate on the
// per-Tenant GM verdict they had (IsGMInTenant).
func TestBuildVoiceDeps_PlanningCallsGetTheBoundOnlyVerdict(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	s := string(src)
	body := s[strings.Index(s, "func buildVoiceDeps("):]
	body = body[:strings.Index(body, "\n}\n")]
	for _, want := range []string{
		"deps.PlanningSpeakerForTenant = planningGMPredicate(dev, gmID.IsOperatorOfTenant)",
		"return discordUserID != \"\" && gmID.IsGMInTenant(tenantID, discordUserID)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("buildVoiceDeps no longer contains %q", want)
		}
	}
	if n := strings.Count(s, "IsOperatorOfTenant"); n != 1 {
		t.Errorf("main.go mentions IsOperatorOfTenant %d times, want 1: only Planning Calls read the bound-only verdict", n)
	}
	if n := strings.Count(s, "presence.NewGate(gmID, "); n != 2 {
		t.Errorf("main.go builds the slash-command Gate over gmID %d times, want 2 (worker and web boot)", n)
	}
}

// The runner hands the Manager the reader behind the call's "thinking"
// activity as soon as it has built the Butler's brain, before the voice loop
// runs. Here the loop refuses to run (the config names no speaker predicate),
// which is all this test needs of it.
func TestPlanningRunner_HandsOverTheBrainsThinkingReader(t *testing.T) {
	run := newPlanningRunner(&campaignsStub{}, nil, nil, &planchat.Engine{}, nil)
	var readers []func() bool
	spec := session.PlanningSpec{
		TenantID: uuid.New(), CampaignID: uuid.New(), ThreadID: uuid.New(),
		SetThinking: func(thinking func() bool) { readers = append(readers, thinking) },
	}

	if err := run(context.Background(), wirenpc.Config{}, spec); err == nil {
		t.Fatal("the voice loop ran without a speaker predicate")
	}
	if len(readers) != 1 || readers[0] == nil {
		t.Fatalf("SetThinking calls = %d, want one with the brain's reader", len(readers))
	}
	if readers[0]() {
		t.Error("a brain that has heard nothing reports thinking")
	}
}

// The Brain is built from the Manager's spec field by field: the call's ids,
// whether it is open to all, the Game Master predicate (for an open call too:
// it decides which exchanges may use the Scene tools), the spend meter and the
// way to end the call.
func TestPlanningBrainConfig(t *testing.T) {
	ended := ""
	spec := session.PlanningSpec{
		TenantID: uuid.New(), CampaignID: uuid.New(), ThreadID: uuid.New(),
		OpenToAll: true,
		IsGM:      func(id string) bool { return id == "111" },
		End:       func(reason string) { ended = reason },
	}
	campaign := storage.Campaign{ID: spec.CampaignID, Language: "de"}
	engine := &planchat.Engine{}

	cfg := planningBrainConfig(spec, campaign, engine, nil)

	if cfg.Engine != planvoice.Exchanger(engine) || cfg.TenantID != spec.TenantID || cfg.ThreadID != spec.ThreadID ||
		cfg.Campaign.ID != campaign.ID || cfg.Campaign.Language != "de" || !cfg.OpenToAll {
		t.Errorf("brain config = %+v, want the spec's engine, ids, campaign and open flag", cfg)
	}
	if cfg.IsGM == nil || !cfg.IsGM("111") || cfg.IsGM("999") {
		t.Error("the brain's GM predicate is not the spec's")
	}
	if cfg.Usage != nil {
		t.Errorf("brain usage sink = %v, want a true nil for a call without a meter", cfg.Usage)
	}
	if cfg.End("allowance_exhausted"); ended != "allowance_exhausted" {
		t.Error("the brain's End is not the spec's")
	}

	spec.OpenToAll, spec.IsGM = false, nil
	if cfg := planningBrainConfig(spec, campaign, engine, nil); cfg.OpenToAll || cfg.IsGM != nil {
		t.Errorf("brain config of a call without a predicate = open %v, predicate set %v; want neither", cfg.OpenToAll, cfg.IsGM != nil)
	}
}

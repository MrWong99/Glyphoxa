//go:build integration

// Planning Call on a split deployment, end to end (ADR-0074 section 11,
// ADR-0057, #800): a web tier and Voice Instances as separate "processes" over
// ONE real Postgres (testcontainers), each with a connection pool and a Store
// of its own, talking to each other through the claim plane and nothing else.
//
// What is real: the migrated schema and every claim-plane statement; the web
// tier's control as runWeb builds it (splitControl: session.IntentControl and
// session.PlanningIntentControl); the Voice Instance's session.Manager with
// the dependency set buildVoiceDeps gives it, its plan-allowance gate and its
// Game Master predicate over the same database, and the session.ClaimLoop
// with SetPlanning, drained in drainVoiceWorker's order.
//
// What is a test double: Discord and the model. The Manager's PlanningRunner
// (in production the Butler's brain over the wirenpc loop) is callDriver,
// which lets a test move a call through connecting, waiting and live, set its
// activity and end it; the Voice Session runner just blocks. A Voice Instance
// here has no Discord clients, no presence election and no slash commands.
//
// Timings are shortened through the environment the composition root reads
// and the exported config of the two controls. The interval at which a host
// beats and mirrors its call (one second) has no exported knob, so "within the
// mirror interval" is asserted against that second plus slack.
//
// Tag-isolated behind `integration` so the default `go test ./...` stays
// Docker-free (ADR-0033).

package main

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

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

const (
	// splitWorkerPoll is the claim poll and the session heartbeat of a Voice
	// Instance here. It is also the bound of one claim-plane call inside a
	// tick, so it is not made shorter than a loaded test machine can serve.
	splitWorkerPoll = 500 * time.Millisecond
	// splitWebPoll is the web tier's poll while a start or a stop waits.
	splitWebPoll = 100 * time.Millisecond
	// splitSoon bounds a wait for something that happens on the next poll or
	// two. It is a failure bound, not an expectation.
	splitSoon = 15 * time.Second
	// splitMirrorBudget is how long a change of a hosted call may take to show
	// on the web tier: the host's one-second mirror interval, plus slack for
	// the read and a machine under -race.
	splitMirrorBudget = 3 * time.Second
	// splitShortExpiry is the heartbeat expiry of the tests that wait one out.
	// A host beats every second, so three seconds never misjudge a living one.
	splitShortExpiry = 3 * time.Second
)

// splitStartSentinels are the typed refusals of a start that the RPC layer
// maps onto a Connect code and reason. A refusal "is the same as in all Mode"
// when it matches the same ones.
var splitStartSentinels = []error{
	session.ErrSessionActive, session.ErrSessionLimit, session.ErrDiscordNotConfigured,
	session.ErrDiscordTokenMissing, session.ErrDiscordTokenUndecryptable, session.ErrVoiceUnavailable,
	session.ErrPlatformBudgetExhausted, session.ErrAllowanceExhausted, session.ErrManagerClosed,
	session.ErrPlanningCallActive, session.ErrIntentPending, session.ErrIntentCancelled,
}

// splitLogs collects what the processes under test log, and is printed when
// the test fails.
type splitLogs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *splitLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *splitLogs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// splitWorld is one database and the processes around it.
type splitWorld struct {
	t   *testing.T
	dsn string
	// pool and store are the TEST's view of the database. No process under
	// test uses them.
	pool  *pgxpool.Pool
	store *storage.Store
	logs  *splitLogs
	log   *slog.Logger
	seq   int
}

func newSplitWorld(t *testing.T) *splitWorld {
	t.Helper()
	// The Voice Instances run in `open` Admission Mode; the deployment default
	// of the Platform Spend Ceiling applies, whatever the developer's shell has.
	t.Setenv("GLYPHOXA_PLATFORM_SPEND_CEILING_USD", "")
	pool := bootMigratedPool(t)
	logs := &splitLogs{}
	w := &splitWorld{
		t: t, dsn: pool.Config().ConnString(), pool: pool, store: storage.New(pool), logs: logs,
		log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		t.Logf("claim-plane rows at the end:\n%s", w.dumpRows())
		t.Logf("process logs:\n%s", logs.String())
	})
	return w
}

// processPool opens a connection pool of its own: one per process under test.
func (w *splitWorld) processPool() *pgxpool.Pool {
	w.t.Helper()
	pool, err := pgxpool.New(context.Background(), w.dsn)
	if err != nil {
		w.t.Fatalf("pgxpool.New: %v", err)
	}
	w.t.Cleanup(pool.Close)
	return pool
}

// within polls cond until it holds and returns how long that took. It fails
// the test when d passes first.
func (w *splitWorld) within(d time.Duration, what string, cond func() bool) time.Duration {
	w.t.Helper()
	start := time.Now()
	for {
		if cond() {
			return time.Since(start)
		}
		if time.Since(start) > d {
			w.t.Fatalf("not within %s: %s", d, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// splitTenant is a Tenant with a Campaign, a planning thread and a linked
// Discord server with a Default Voice Channel.
type splitTenant struct {
	name                 string
	id, campaign, thread uuid.UUID
	channel              string
}

func (w *splitWorld) tenant(name string) splitTenant {
	w.t.Helper()
	tn := w.tenantWithoutDiscord(name)
	w.seq++
	guild := fmt.Sprintf("71000000000000%04d", w.seq)
	tn.channel = fmt.Sprintf("72000000000000%04d", w.seq)
	if _, err := w.store.SaveDiscordChannels(context.Background(), tn.id, guild, tn.channel); err != nil {
		w.t.Fatalf("link Discord server of %s: %v", name, err)
	}
	return tn
}

// tenantWithoutDiscord is a Tenant that never linked a Discord server.
func (w *splitWorld) tenantWithoutDiscord(name string) splitTenant {
	w.t.Helper()
	ctx := context.Background()
	id, err := w.store.CreateTenant(ctx, name)
	if err != nil {
		w.t.Fatalf("create tenant %s: %v", name, err)
	}
	campaign, err := w.store.CreateCampaign(ctx, storage.NewCampaign{TenantID: id, Name: name + " campaign", System: "dnd5e", Language: "en"})
	if err != nil {
		w.t.Fatalf("create campaign of %s: %v", name, err)
	}
	tn := splitTenant{name: name, id: id, campaign: campaign}
	tn.thread = w.newThread(tn)
	return tn
}

func (w *splitWorld) newThread(tn splitTenant) uuid.UUID {
	w.t.Helper()
	th, err := w.store.CreatePlanningThread(context.Background(), tn.campaign, tn.name+" prep")
	if err != nil {
		w.t.Fatalf("create planning thread of %s: %v", tn.name, err)
	}
	return th.ID
}

// intents returns every claim-plane row of the Tenant, oldest first.
func (w *splitWorld) intents(tenantID uuid.UUID) []storage.VoiceSessionIntent {
	w.t.Helper()
	ctx := context.Background()
	rows, err := w.pool.Query(ctx, `SELECT id FROM voice_session_intents WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
	if err != nil {
		w.t.Fatalf("list intents: %v", err)
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			w.t.Fatalf("scan intent id: %v", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		w.t.Fatalf("list intents: %v", err)
	}
	out := make([]storage.VoiceSessionIntent, 0, len(ids))
	for _, id := range ids {
		if v, ok := w.intent(id); ok {
			out = append(out, v)
		}
	}
	return out
}

// intent loads one row; ok is false when it is gone.
func (w *splitWorld) intent(id uuid.UUID) (storage.VoiceSessionIntent, bool) {
	w.t.Helper()
	v, err := w.store.GetVoiceSessionIntent(context.Background(), id)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.VoiceSessionIntent{}, false
	}
	if err != nil {
		w.t.Fatalf("load intent %s: %v", id, err)
	}
	return v, true
}

func (w *splitWorld) mustIntent(id uuid.UUID) storage.VoiceSessionIntent {
	w.t.Helper()
	v, ok := w.intent(id)
	if !ok {
		w.t.Fatalf("intent %s is gone", id)
	}
	return v
}

// offered waits for the Tenant's offer and returns it.
func (w *splitWorld) offered(tn splitTenant) storage.VoiceSessionIntent {
	w.t.Helper()
	var offer storage.VoiceSessionIntent
	w.within(splitSoon, tn.name+"'s start wrote its offer", func() bool {
		for _, v := range w.intents(tn.id) {
			if v.Status == storage.VoiceIntentOffered {
				offer = v
				return true
			}
		}
		return false
	})
	return offer
}

// presence is the row holding the Tenant's voice presence, if any.
func (w *splitWorld) presence(tenantID uuid.UUID) (storage.VoiceSessionIntent, bool) {
	w.t.Helper()
	v, err := w.store.GetLiveVoiceSessionIntentForTenant(context.Background(), tenantID)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.VoiceSessionIntent{}, false
	}
	if err != nil {
		w.t.Fatalf("load presence: %v", err)
	}
	return v, true
}

func (w *splitWorld) expectNoPresence(tn splitTenant) {
	w.t.Helper()
	if v, held := w.presence(tn.id); held {
		w.t.Fatalf("%s's voice presence is held by %s", tn.name, describeIntent(v))
	}
}

// expectRow checks the three columns that say what became of a start.
func (w *splitWorld) expectRow(v storage.VoiceSessionIntent, status storage.VoiceSessionIntentStatus, callState, lastError string) {
	w.t.Helper()
	if v.Kind != storage.VoiceIntentKindPlanning {
		w.t.Errorf("row %s has kind %q, want planning", v.ID, v.Kind)
	}
	if v.VoiceSessionID.Valid {
		w.t.Errorf("row %s is bound to voice session %s; a call has none", v.ID, v.VoiceSessionID.UUID)
	}
	if v.Status != status || v.CallState != callState || v.LastError != lastError {
		w.t.Errorf("row is %s\nwant status=%s call_state=%q last_error=%q", describeIntent(v), status, callState, lastError)
	}
	terminal := status == storage.VoiceIntentDone || status == storage.VoiceIntentFailed || status == storage.VoiceIntentDead
	if terminal != (v.EndedAt != nil) {
		w.t.Errorf("row %s: ended_at set = %v for status %s", v.ID, v.EndedAt != nil, v.Status)
	}
}

func describeIntent(v storage.VoiceSessionIntent) string {
	return fmt.Sprintf("{id=%s kind=%s status=%s instance=%q call_state=%q call_activity=%q stop_requested=%v last_error=%q}",
		v.ID, v.Kind, v.Status, v.InstanceID, v.CallState, v.CallActivity, v.StopRequested, v.LastError)
}

func (w *splitWorld) dumpRows() string {
	rows, err := w.pool.Query(context.Background(),
		`SELECT id::text, tenant_id::text, kind, status, instance_id, call_state, call_activity, stop_requested, last_error,
		        COALESCE(EXTRACT(EPOCH FROM now() - heartbeat_at), -1)::float8
		   FROM voice_session_intents ORDER BY created_at, id`)
	if err != nil {
		return "unreadable: " + err.Error()
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var id, tenant, kind, status, instance, state, activity, lastError string
		var stop bool
		var beatAge float64
		if err := rows.Scan(&id, &tenant, &kind, &status, &instance, &state, &activity, &stop, &lastError, &beatAge); err != nil {
			return "unreadable: " + err.Error()
		}
		fmt.Fprintf(&b, "  %s tenant=%s kind=%s status=%s instance=%q call=%q/%q stop=%v beat_age=%.1fs last_error=%q\n",
			id, tenant, kind, status, instance, state, activity, stop, beatAge, lastError)
	}
	return b.String()
}

// voiceSessionRows counts the voice_sessions rows of a Campaign. A Planning
// Call writes none.
func (w *splitWorld) voiceSessionRows(campaignID uuid.UUID) int {
	w.t.Helper()
	var n int
	if err := w.pool.QueryRow(context.Background(), `SELECT count(*) FROM voice_sessions WHERE campaign_id = $1`, campaignID).Scan(&n); err != nil {
		w.t.Fatalf("count voice sessions: %v", err)
	}
	return n
}

// ---------------------------------------------------------------------------
// The web tier.

// splitWeb is one web process: the control runWeb serves in a split
// deployment, over a pool of its own, counting on a recorder of its own.
type splitWeb struct {
	splitControl
	w       *splitWorld
	metrics *observe.PrometheusRecorder
}

func splitWebEnv(expiry time.Duration, plane string) func(string) string {
	env := map[string]string{
		"GLYPHOXA_VOICE_CLAIM_POLL":     splitWebPoll.String(),
		planningCallPlaneEnv:            plane,
		"GLYPHOXA_VOICE_CONTROL_BUDGET": "",
	}
	if expiry > 0 {
		env["GLYPHOXA_VOICE_HEARTBEAT_EXPIRY"] = expiry.String()
	}
	return envOf(env)
}

// web is a web process exactly as the composition root builds its control
// (newSplitControl), with the fleet's default heartbeat expiry.
func (w *splitWorld) web() splitWeb {
	w.t.Helper()
	return w.webEnv(splitWebEnv(0, ""))
}

func (w *splitWorld) webEnv(getenv func(string) string) splitWeb {
	w.t.Helper()
	store := storage.New(w.processPool())
	metrics := observe.NewPrometheusRecorder()
	return splitWeb{splitControl: newSplitControl(store, w.log.With("proc", "web"), getenv, metrics), w: w, metrics: metrics}
}

// webWith is a web process whose Planning Call control has its exported
// config changed by tune (budgets, expiry, tombstone) after the composition
// root's env was read into it.
func (w *splitWorld) webWith(expiry time.Duration, tune func(cfg *session.PlanningIntentControlConfig)) splitWeb {
	w.t.Helper()
	store := storage.New(w.processPool())
	log := w.log.With("proc", "web")
	getenv := splitWebEnv(expiry, "")
	metrics := observe.NewPrometheusRecorder()
	cfg := planningIntentControlConfig(getenv, metrics)
	cfg.Poll = splitWebPoll
	tune(&cfg)
	ic := session.NewIntentControl(store, log, voiceIntentControlConfig(getenv))
	ic.SetScenes(store)
	return splitWeb{
		splitControl: splitControl{IntentControl: ic, PlanningIntentControl: session.NewPlanningIntentControl(store, log, cfg)},
		w:            w,
		metrics:      metrics,
	}
}

// expectExpired checks how many offers this web process counted as expired:
// the ones nobody claimed before its own start budget ran out, which it
// settled itself. It counts no other outcome.
func (s splitWeb) expectExpired(want float64) {
	s.w.t.Helper()
	got := planningIntentOutcomes(s.w.t, s.metrics)
	if got["expired"] != want || len(got) > 1 {
		s.w.t.Errorf("the web process counted %v, want expired=%v and nothing else", got, want)
	}
}

// status is the web tier's context-aware status read: what GetPlanningCall
// and the typed-chat guard are served from.
func (s splitWeb) status(tn splitTenant) (session.PlanningCall, bool) {
	s.w.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	call, ok, err := s.PlanningCallStatusContext(ctx, tn.id)
	if err != nil {
		s.w.t.Fatalf("web status read for %s: %v", tn.name, err)
	}
	return call, ok
}

// guards reports whether the typed-chat and thread-delete guard of the RPC
// layer (rpc.ChatServer.refuseThreadInCall) would refuse thread: the same
// predicate over the same read.
func (s splitWeb) guards(tn splitTenant, thread uuid.UUID) bool {
	s.w.t.Helper()
	call, ok := s.status(tn)
	return ok && call.State != session.PlanningStateEnded && call.CampaignID == tn.campaign && call.ThreadID == thread
}

func (s splitWeb) expectNoCall(tn splitTenant) {
	s.w.t.Helper()
	if call, ok := s.status(tn); ok {
		s.w.t.Fatalf("the web tier reports a call for %s: %+v", tn.name, call)
	}
	if call, ok := s.PlanningCallStatus(tn.id); ok {
		s.w.t.Fatalf("the web tier's plain status read reports a call for %s: %+v", tn.name, call)
	}
}

// expectEnded checks that the web tier reports tn's call as ended with reason.
func (s splitWeb) expectEnded(tn splitTenant, id uuid.UUID, reason string) session.PlanningCall {
	s.w.t.Helper()
	call, ok := s.status(tn)
	if !ok || call.ID != id || call.State != session.PlanningStateEnded || call.EndReason != reason || call.EndedAt.IsZero() {
		s.w.t.Fatalf("web status for %s = %+v (ok=%v), want call %s ended with reason %q", tn.name, call, ok, id, reason)
	}
	if call.Activity != session.PlanningActivityIdle {
		s.w.t.Errorf("an ended call reports activity %q", call.Activity)
	}
	return call
}

// startResult is what a start running beside the test returned.
type startResult struct {
	call session.PlanningCall
	err  error
}

// startAsync runs a call start beside the test, for the cases that act while
// it waits.
func (s splitWeb) startAsync(ctx context.Context, tn splitTenant, opts session.PlanningOptions) <-chan startResult {
	out := make(chan startResult, 1)
	go func() {
		call, err := s.StartPlanningCall(ctx, tn.id, tn.campaign, "", opts)
		out <- startResult{call: call, err: err}
	}()
	return out
}

func (w *splitWorld) await(what string, ch <-chan startResult) startResult {
	w.t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(45 * time.Second):
		w.t.Fatalf("%s did not return", what)
		return startResult{}
	}
}

// startCall is a call start that must succeed.
func (s splitWeb) startCall(tn splitTenant, opts session.PlanningOptions) session.PlanningCall {
	s.w.t.Helper()
	if opts.ThreadID == uuid.Nil {
		opts.ThreadID = tn.thread
	}
	call, err := s.StartPlanningCall(context.Background(), tn.id, tn.campaign, "", opts)
	if err != nil {
		s.w.t.Fatalf("start %s's planning call: %v", tn.name, err)
	}
	if call.State == session.PlanningStateEnded {
		s.w.t.Fatalf("start %s's planning call returned an ended call: %+v", tn.name, call)
	}
	return call
}

// stopCall is a call stop that must answer the call as ended, stopped.
func (s splitWeb) stopCall(tn splitTenant, id uuid.UUID) session.PlanningCall {
	s.w.t.Helper()
	ended, err := s.StopPlanningCall(context.Background(), tn.id)
	if err != nil {
		s.w.t.Fatalf("stop %s's planning call: %v", tn.name, err)
	}
	if ended.ID != id || ended.State != session.PlanningStateEnded || ended.EndReason != session.PlanningEndStopped || ended.EndedAt.IsZero() {
		s.w.t.Fatalf("stop answered %+v, want call %s ended with reason %q", ended, id, session.PlanningEndStopped)
	}
	return ended
}

// mirrored waits until the web tier reports the call in state and activity,
// which must happen within the mirror budget, and checks the row says the
// same.
func (s splitWeb) mirrored(tn splitTenant, id uuid.UUID, state session.PlanningState, activity session.PlanningActivity) {
	s.w.t.Helper()
	took := s.w.within(splitMirrorBudget, fmt.Sprintf("the web tier reports %s's call as %s/%s", tn.name, state, activity), func() bool {
		call, ok := s.status(tn)
		return ok && call.ID == id && call.State == state && call.Activity == activity
	})
	row := s.w.mustIntent(id)
	if row.Status != storage.VoiceIntentClaimed || row.CallState != string(state) || row.CallActivity != string(activity) {
		s.w.t.Errorf("row is %s, want claimed with call %s/%s", describeIntent(row), state, activity)
	}
	if plain, ok := s.PlanningCallStatus(tn.id); !ok || plain.State != state {
		s.w.t.Errorf("plain status read = %+v (ok=%v), want state %s", plain, ok, state)
	}
	s.w.t.Logf("%s/%s reached the web tier after %s", state, activity, took.Round(10*time.Millisecond))
}

// ---------------------------------------------------------------------------
// The Voice Instance.

// drivenCall is one Planning Call as the test double runs it: the handle a
// test moves the call with.
type drivenCall struct {
	spec     session.PlanningSpec
	bus      *voiceevent.Bus
	thinking atomic.Bool
	exit     chan error
	// gone is closed when the runner has returned: the "Bot" has left.
	gone chan struct{}
}

// joined is the Bot arriving in the voice channel: connecting becomes waiting.
func (c *drivenCall) joined() {
	c.bus.Publish(voiceevent.ConnectionStateChanged{At: time.Now(), State: voiceevent.ConnectionConnected})
}

// speak opens a turn of the Butler: the call is live and answering.
func (c *drivenCall) speak(turn string) {
	c.bus.Publish(voiceevent.SpeakRequested{At: time.Now(), TurnID: turn, Text: "Good evening."})
}

// turnEnded closes a turn of the Butler.
func (c *drivenCall) turnEnded(turn string) {
	c.bus.Publish(voiceevent.TurnEnded{At: time.Now(), TurnID: turn})
}

func (c *drivenCall) left() bool {
	select {
	case <-c.gone:
		return true
	default:
		return false
	}
}

// callDriver is the PlanningRunner of the Voice Instances here: it joins no
// channel and asks no model. A call runs until its context ends, unless the
// test makes the runner fail.
type callDriver struct {
	mu    sync.Mutex
	calls map[uuid.UUID]*drivenCall // by the Manager's call id
	fail  map[uuid.UUID]error       // by Tenant: the next run returns this at once
	runs  int
}

func newCallDriver() *callDriver {
	return &callDriver{calls: map[uuid.UUID]*drivenCall{}, fail: map[uuid.UUID]error{}}
}

func (d *callDriver) run(ctx context.Context, cfg wirenpc.Config, spec session.PlanningSpec) error {
	c := &drivenCall{spec: spec, bus: cfg.Bus, exit: make(chan error, 1), gone: make(chan struct{})}
	defer close(c.gone)
	spec.SetThinking(c.thinking.Load)
	d.mu.Lock()
	d.calls[spec.CallID] = c
	d.runs++
	failure := d.fail[spec.TenantID]
	delete(d.fail, spec.TenantID)
	d.mu.Unlock()
	if failure != nil {
		return failure
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-c.exit:
		return err
	}
}

func (d *callDriver) byID(id uuid.UUID) *drivenCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls[id]
}

// all returns every call the driver has run.
func (d *callDriver) all() []*drivenCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*drivenCall, 0, len(d.calls))
	for _, c := range d.calls {
		out = append(out, c)
	}
	return out
}

func (d *callDriver) failNext(tenantID uuid.UUID, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fail[tenantID] = err
}

func (d *callDriver) started() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.runs
}

// admissionGate sits in front of the Manager's plan-allowance gate (the last
// admission read of a start) and can hold a start there: a Voice Instance
// that has claimed a call and is still admitting it.
type admissionGate struct {
	inner session.AllowanceChecker
	mu    sync.Mutex
	held  chan struct{}
	// entered receives the Tenant of a start that reached a held gate.
	entered chan uuid.UUID
}

func newAdmissionGate(inner session.AllowanceChecker) *admissionGate {
	return &admissionGate{inner: inner, entered: make(chan uuid.UUID, 16)}
}

// hold makes every start wait at the gate until release is called.
func (g *admissionGate) hold() (release func()) {
	held := make(chan struct{})
	g.mu.Lock()
	g.held = held
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.held = nil
			g.mu.Unlock()
			close(held)
		})
	}
}

func (g *admissionGate) AllowanceState(ctx context.Context, tenantID uuid.UUID) (spend.AllowanceState, error) {
	g.mu.Lock()
	held := g.held
	g.mu.Unlock()
	if held != nil {
		select {
		case g.entered <- tenantID:
		default:
		}
		select {
		case <-held:
		case <-ctx.Done():
			return spend.AllowanceState{}, ctx.Err()
		}
	}
	if g.inner == nil {
		return spend.AllowanceState{}, nil
	}
	return g.inner.AllowanceState(ctx, tenantID)
}

// splitWorker is one Voice Instance: a Manager and a claim loop over a pool of
// its own.
type splitWorker struct {
	w       *splitWorld
	id      string
	pool    *pgxpool.Pool
	mgr     *session.Manager
	calls   *callDriver
	gate    *admissionGate
	metrics *observe.PrometheusRecorder
	// admit releases the admission gate of an instance booted with
	// holdAdmission; a no-op otherwise.
	admit   func()
	cancel  context.CancelFunc
	drained chan struct{}
	once    sync.Once
}

type splitWorkerOpts struct {
	// expiry is GLYPHOXA_VOICE_HEARTBEAT_EXPIRY; zero keeps the default.
	expiry time.Duration
	// slots is GLYPHOXA_MAX_VOICE_SESSIONS; zero keeps the default of one.
	slots int
	// plane is GLYPHOXA_PLANNING_CALL_PLANE.
	plane string
	// holdAdmission starts the instance with its admission gate held.
	holdAdmission bool
}

// worker boots a Voice Instance the way runVoiceWorker does, minus Discord:
// the buildVoiceDeps set over its own Store, the Planning Call runner under
// the plane switch, the claim loop runVoiceWorker builds
// (newVoiceWorkerClaimLoop, its config read from the environment), and the
// drain in drainVoiceWorker's order.
func (w *splitWorld) worker(o splitWorkerOpts) *splitWorker {
	w.t.Helper()
	w.seq++
	pool := w.processPool()
	store := storage.New(pool)
	id := newVoiceInstanceID()
	log := w.log.With("proc", fmt.Sprintf("worker-%d", w.seq), "instance", id)
	metrics := observe.NewPrometheusRecorder()
	env := map[string]string{
		"GLYPHOXA_VOICE_CLAIM_POLL":         splitWorkerPoll.String(),
		"GLYPHOXA_VOICE_HEARTBEAT_INTERVAL": splitWorkerPoll.String(),
		planningCallPlaneEnv:                o.plane,
	}
	if o.expiry > 0 {
		env["GLYPHOXA_VOICE_HEARTBEAT_EXPIRY"] = o.expiry.String()
	}
	getenv := envOf(env)

	// The Game Master identity over the instance's own database, as in
	// runVoiceWorker. No Platform Admins.
	gmID := auth.NewGMIdentity(store, auth.ParseOperatorAllowlist(""), log)
	vd := buildVoiceDeps(store, nil, metrics, log, nil, auth.AdmissionOpen,
		voiceevent.NewBus(), session.NewRegistry(), nil, nil, gmID, false, llmbuild.DeploymentDefault{})
	deps := vd.deps
	if o.slots > 0 {
		deps.MaxSessions = o.slots
	}
	// buildVoiceDeps sets the call's Game Master predicate only when it is
	// given Discord clients, which this instance has none of. The line is the
	// one it has there.
	deps.PlanningSpeakerForTenant = planningGMPredicate(false, gmID.IsOperatorOfTenant)
	gate := newAdmissionGate(deps.Allowance)
	deps.Allowance = gate
	admit := func() {}
	if o.holdAdmission {
		admit = gate.hold()
	}

	calls := newCallDriver()
	planningPlane := planningCallPlaneEnabled(getenv)
	if planningPlane {
		deps.PlanningRun = calls.run
	}
	// The Voice Session loop: it holds the session until its context ends.
	sessions := func(ctx context.Context, _ wirenpc.Config) error {
		<-ctx.Done()
		return nil
	}
	mgr := vd.newManager(store, sessions, wirenpc.Config{Token: "test-token"}, nil, log, true, deps)

	loop := newVoiceWorkerClaimLoop(store, mgr, id, metrics, planningPlane, getenv, log)

	ctx, cancel := context.WithCancel(context.Background())
	k := &splitWorker{w: w, id: id, pool: pool, mgr: mgr, calls: calls, gate: gate, metrics: metrics, admit: admit, cancel: cancel, drained: make(chan struct{})}
	go func() {
		defer close(k.drained)
		drainVoiceWorker(func() { loop.Run(ctx) }, mgr.Shutdown, func() {}, func() {})
	}()
	w.t.Cleanup(k.shutdown)
	return k
}

// shutdown is SIGTERM: the claim loop stops claiming and drains its calls,
// then the Manager shuts down.
func (k *splitWorker) shutdown() {
	k.once.Do(func() {
		k.cancel()
		select {
		case <-k.drained:
		case <-time.After(60 * time.Second):
			k.w.t.Errorf("voice instance %s did not drain", k.id)
		}
	})
}

// kill is the instance dying, as the database sees it: from here on it writes
// nothing, so no beat and no terminal write of its shutdown path lands. Its
// goroutines are then let go.
func (k *splitWorker) kill() {
	k.pool.Close()
	k.shutdown()
}

// hosted is the instance's own status of the Tenant's call (its Manager's).
func (k *splitWorker) hosted(tn splitTenant) (session.PlanningCall, bool) {
	return k.mgr.PlanningCallStatus(tn.id)
}

// hosting reports whether the instance runs a call of the Tenant right now.
func (k *splitWorker) hosting(tn splitTenant) bool {
	call, ok := k.hosted(tn)
	return ok && call.State != session.PlanningStateEnded
}

// call returns the handle of the call the instance runs for the Tenant.
func (k *splitWorker) call(tn splitTenant) *drivenCall {
	k.w.t.Helper()
	var c *drivenCall
	k.w.within(splitSoon, "the runner of "+tn.name+"'s call is running", func() bool {
		hosted, ok := k.hosted(tn)
		if !ok || hosted.State == session.PlanningStateEnded {
			return false
		}
		c = k.calls.byID(hosted.ID)
		return c != nil
	})
	return c
}

func (k *splitWorker) expectHosted(tn splitTenant, state session.PlanningState, activity session.PlanningActivity) {
	k.w.t.Helper()
	call, ok := k.hosted(tn)
	if !ok || call.State != state || call.Activity != activity {
		k.w.t.Fatalf("the voice instance reports %+v (ok=%v) for %s, want %s/%s", call, ok, tn.name, state, activity)
	}
}

// outcomes reads glyphoxa_planning_call_intents_total by outcome.
func (k *splitWorker) outcomes() map[string]float64 {
	k.w.t.Helper()
	return planningIntentOutcomes(k.w.t, k.metrics)
}

// planningIntentOutcomes reads glyphoxa_planning_call_intents_total by
// outcome off one process's recorder.
func planningIntentOutcomes(t *testing.T, metrics *observe.PrometheusRecorder) map[string]float64 {
	t.Helper()
	families, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() != "glyphoxa_planning_call_intents_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "outcome" {
					out[l.GetValue()] = m.GetCounter().GetValue()
				}
			}
		}
	}
	return out
}

func (k *splitWorker) expectOutcomes(want map[string]float64) {
	k.w.t.Helper()
	got := k.outcomes()
	for _, o := range []string{"started", "refused", "aborted", "stopped", "ended", "failed", "superseded", "fenced", "expired"} {
		if got[o] != want[o] {
			k.w.t.Errorf("glyphoxa_planning_call_intents_total{outcome=%q} = %v, want %v (all: %v)", o, got[o], want[o], got)
		}
	}
}

// ---------------------------------------------------------------------------
// Case 1: the happy path.

// A call started on the web tier is hosted by a Voice Instance, its state and
// activity reach the web tier through the row, the web tier stops it, and the
// row it leaves is the tombstone the web tier reads for ten minutes. The next
// start purges what is past its retention and nothing else. A call still
// running when the instance shuts down is finished by its drain.
func TestPlanningSplit_HappyPath(t *testing.T) {
	w := newSplitWorld(t)
	web := w.web()
	worker := w.worker(splitWorkerOpts{})
	tn := w.tenant("Happy")
	ctx := context.Background()

	if !web.PlanningAvailable() {
		t.Fatal("the web tier of a split deployment reports Planning Calls unavailable")
	}
	web.expectNoCall(tn)

	// --- The web offers, the instance claims and starts, the start returns the call.
	started, err := web.StartPlanningCall(ctx, tn.id, tn.campaign, "", session.PlanningOptions{ThreadID: tn.thread})
	if err != nil {
		t.Fatalf("StartPlanningCall: %v", err)
	}
	if started.State != session.PlanningStateConnecting || started.Activity != session.PlanningActivityIdle || started.EndReason != "" || !started.EndedAt.IsZero() {
		t.Errorf("start returned %+v, want a connecting, idle, running call", started)
	}
	if started.TenantID != tn.id || started.CampaignID != tn.campaign || started.ThreadID != tn.thread || started.OpenToAll {
		t.Errorf("start returned %+v, want the Tenant's GM-only call on thread %s", started, tn.thread)
	}
	if started.ChannelID != tn.channel {
		t.Errorf("start returned channel %q, want the Default Voice Channel %q the instance resolved", started.ChannelID, tn.channel)
	}
	row := w.mustIntent(started.ID)
	w.expectRow(row, storage.VoiceIntentClaimed, "connecting", "")
	if row.InstanceID != worker.id || row.CallActivity != "idle" || row.StopRequested || !row.ThreadID.Valid || row.ThreadID.UUID != tn.thread ||
		row.VoiceChannelID != tn.channel || row.ClaimedAt == nil || row.HeartbeatAt == nil {
		t.Errorf("claimed row is %s (thread=%v channel=%q), want it held by %s, idle, on the thread and the resolved channel",
			describeIntent(row), row.ThreadID, row.VoiceChannelID, worker.id)
	}
	if held, ok := w.presence(tn.id); !ok || held.ID != started.ID {
		t.Errorf("the Tenant's voice presence is %v (held=%v), want the call's row", held.ID, ok)
	}
	worker.expectHosted(tn, session.PlanningStateConnecting, session.PlanningActivityIdle)
	call := worker.call(tn)
	if call.spec.TenantID != tn.id || call.spec.CampaignID != tn.campaign || call.spec.ThreadID != tn.thread || call.spec.OpenToAll || call.spec.IsGM == nil {
		t.Errorf("the runner was handed %+v, want the Tenant's GM-only call with a Game Master predicate", call.spec)
	}
	if got, ok := web.status(tn); !ok || got.ID != started.ID || got.State != session.PlanningStateConnecting {
		t.Errorf("web status right after the start = %+v (ok=%v), want the connecting call", got, ok)
	}

	// --- State and activity changes on the instance reach the web tier.
	call.joined()
	worker.expectHosted(tn, session.PlanningStateWaiting, session.PlanningActivityIdle)
	web.mirrored(tn, started.ID, session.PlanningStateWaiting, session.PlanningActivityIdle)

	call.speak("turn-1")
	worker.expectHosted(tn, session.PlanningStateLive, session.PlanningActivityAnswering)
	web.mirrored(tn, started.ID, session.PlanningStateLive, session.PlanningActivityAnswering)

	call.thinking.Store(true)
	worker.expectHosted(tn, session.PlanningStateLive, session.PlanningActivityThinking)
	web.mirrored(tn, started.ID, session.PlanningStateLive, session.PlanningActivityThinking)

	call.thinking.Store(false)
	call.turnEnded("turn-1")
	worker.expectHosted(tn, session.PlanningStateLive, session.PlanningActivityIdle)
	web.mirrored(tn, started.ID, session.PlanningStateLive, session.PlanningActivityIdle)

	// --- The web stops; the instance's call ends; the web reports it stopped.
	ended := web.stopCall(tn, started.ID)
	if !call.left() {
		t.Error("the stop returned while the instance's runner was still in the channel")
	}
	if hosted, ok := worker.hosted(tn); !ok || hosted.State != session.PlanningStateEnded || hosted.EndReason != session.PlanningEndStopped {
		t.Errorf("the voice instance reports %+v (ok=%v), want its call ended, stopped", hosted, ok)
	}
	row = w.mustIntent(started.ID)
	w.expectRow(row, storage.VoiceIntentDone, "live", session.PlanningEndStopped)
	if !row.StopRequested || row.InstanceID != worker.id {
		t.Errorf("terminal row is %s, want the stop flag set and the instance kept", describeIntent(row))
	}
	w.expectNoPresence(tn)

	// --- The tombstone: the ended call stays readable.
	tomb := web.expectEnded(tn, started.ID, session.PlanningEndStopped)
	if !tomb.EndedAt.Equal(ended.EndedAt) || !tomb.EndedAt.Equal(*row.EndedAt) {
		t.Errorf("tombstone ended_at = %s, stop answered %s, row has %s", tomb.EndedAt, ended.EndedAt, *row.EndedAt)
	}
	if web.guards(tn, tn.thread) {
		t.Error("the thread guard still holds for an ended call")
	}
	// It is the tombstone window that keeps it readable: a control whose window
	// has already passed reports nothing for the same row.
	impatient := w.webWith(0, func(cfg *session.PlanningIntentControlConfig) { cfg.Tombstone = time.Millisecond })
	impatient.expectNoCall(tn)
	if _, err := web.StopPlanningCall(ctx, tn.id); !errors.Is(err, session.ErrNoPlanningCall) {
		t.Errorf("a second stop = %v, want ErrNoPlanningCall", err)
	}

	// --- A new start works, with the choices of the start crossing the plane.
	second := web.startCall(tn, session.PlanningOptions{OpenToAll: true})
	if second.ID == started.ID || !second.OpenToAll {
		t.Errorf("second start returned %+v, want a new call that is open to all", second)
	}
	if got, ok := web.status(tn); !ok || got.ID != second.ID {
		t.Errorf("web status = %+v (ok=%v), want the running call %s, not the tombstone", got, ok, second.ID)
	}
	secondCall := worker.call(tn)
	if !secondCall.spec.OpenToAll || !w.mustIntent(second.ID).OpenToAll {
		t.Error("open_to_all did not reach the row and the runner")
	}
	if _, kept := w.intent(started.ID); !kept {
		t.Error("the new start purged the first call's row, which ended seconds ago")
	}
	web.stopCall(tn, second.ID)

	// --- The next start purges what is past its retention, and only that.
	// The second call's row is aged past the day a settled planning row is
	// kept, beside a Voice Session Intent that settled as long ago.
	if _, err := w.pool.Exec(ctx, `UPDATE voice_session_intents SET ended_at = now() - interval '25 hours' WHERE id = $1`, second.ID); err != nil {
		t.Fatalf("age the second row: %v", err)
	}
	var oldSession uuid.UUID
	if err := w.pool.QueryRow(ctx,
		`INSERT INTO voice_session_intents (tenant_id, campaign_id, voice_channel_id, status, ended_at)
		 VALUES ($1, $2, '', 'done', now() - interval '25 hours') RETURNING id`, tn.id, tn.campaign).Scan(&oldSession); err != nil {
		t.Fatalf("insert a long-settled session intent: %v", err)
	}
	third := web.startCall(tn, session.PlanningOptions{})
	if _, kept := w.intent(second.ID); kept {
		t.Error("a planning row settled for 25 hours survived the next start's purge")
	}
	if _, kept := w.intent(started.ID); !kept {
		t.Error("the purge deleted a planning row that settled moments ago")
	}
	if _, kept := w.intent(oldSession); !kept {
		t.Error("the purge deleted a Voice Session Intent")
	}

	// --- The instance shuts down under the running call: its drain finishes the row.
	thirdCall := worker.call(tn)
	thirdCall.joined()
	web.mirrored(tn, third.ID, session.PlanningStateWaiting, session.PlanningActivityIdle)
	worker.shutdown()
	if !thirdCall.left() {
		t.Error("the instance drained while its runner was still in the channel")
	}
	w.expectRow(w.mustIntent(third.ID), storage.VoiceIntentDone, "waiting", session.PlanningEndStopped)
	web.expectEnded(tn, third.ID, session.PlanningEndStopped)
	w.expectNoPresence(tn)

	worker.expectOutcomes(map[string]float64{"started": 3, "stopped": 3})
	if n := w.voiceSessionRows(tn.campaign); n != 0 {
		t.Errorf("%d voice_sessions rows were written; a Planning Call is no Voice Session", n)
	}
}

// ---------------------------------------------------------------------------
// Case 2: a refusal decided on the Voice Instance.

// What the hosting instance's Manager refuses crosses the plane as a fail
// code and reaches the web tier's caller as the sentinel the same Manager
// answers a start with directly, which is what all Mode serves. A call whose
// loop fails after the start, and one that ends by itself for a policy
// reason, are reported as ended calls with the Manager's reason. A full
// process cap is the one refusal that does not cross: the instance does not
// claim what it cannot run.
func TestPlanningSplit_WorkerRefusalsReachTheCaller(t *testing.T) {
	w := newSplitWorld(t)
	web := w.web()
	worker := w.worker(splitWorkerOpts{})
	ctx := context.Background()

	refused := func(tn splitTenant, want error, code string) {
		t.Helper()
		opts := session.PlanningOptions{ThreadID: tn.thread}
		// All Mode: the Manager is the control, and this is its answer.
		_, allMode := worker.mgr.StartPlanningCall(ctx, tn.id, tn.campaign, "", opts)
		if !errors.Is(allMode, want) {
			t.Fatalf("%s: the Manager's own start = %v, want %v (the fixture does not produce the refusal)", code, allMode, want)
		}
		_, split := web.StartPlanningCall(ctx, tn.id, tn.campaign, "", opts)
		if !errors.Is(split, want) {
			t.Fatalf("%s: the web tier's start = %v, want %v", code, split, want)
		}
		for _, sentinel := range splitStartSentinels {
			if errors.Is(split, sentinel) != errors.Is(allMode, sentinel) {
				t.Errorf("%s: the web tier's error matches %v = %v, the Manager's = %v", code, sentinel, errors.Is(split, sentinel), errors.Is(allMode, sentinel))
			}
		}
		rows := w.intents(tn.id)
		if len(rows) != 1 {
			t.Fatalf("%s: %d rows for the Tenant, want the one refused start", code, len(rows))
		}
		w.expectRow(rows[0], storage.VoiceIntentFailed, "", session.EncodeStartFailure(allMode))
		if !strings.HasPrefix(rows[0].LastError, "code="+code+":") || rows[0].InstanceID != worker.id {
			t.Errorf("%s: refused row is %s, want fail code %q written by %s", code, describeIntent(rows[0]), code, worker.id)
		}
		w.expectNoPresence(tn)
		web.expectNoCall(tn)
		if worker.hosting(tn) {
			t.Errorf("%s: the instance hosts a call it refused", code)
		}
	}

	// --- The Tenant never linked a Discord server.
	refused(w.tenantWithoutDiscord("Unlinked"), session.ErrDiscordNotConfigured, "discord_not_configured")

	// --- The Tenant's plan allowance is spent: read by the instance from the
	// plan and the Usage Ledger.
	spent := w.tenant("Spent")
	allowance := 5.0
	if _, err := w.store.SyncPlans(ctx, []storage.PlanSpec{{Slug: "trial", DisplayName: "Trial", KeySource: "platform", IncludedUsageUSD: &allowance}}, false); err != nil {
		t.Fatalf("sync plans: %v", err)
	}
	if _, err := w.store.SetTenantPlan(ctx, spent.id, "trial"); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if err := w.store.AddUsage(ctx, []storage.UsageRow{{
		TenantID: spent.id, Day: time.Now().UTC(), Component: storage.ComponentLLM, Provider: "anthropic", Model: "test", EstimatedUSD: 6,
	}}); err != nil {
		t.Fatalf("add usage: %v", err)
	}
	refused(spent, session.ErrAllowanceExhausted, "allowance_exhausted")
	if n := worker.calls.started(); n != 0 {
		t.Errorf("the runner ran %d times for refused starts", n)
	}

	// --- The call's loop fails right after the start. The start has returned
	// (or returns the call as already ended); the failure is the call's end.
	broken := w.tenant("Broken")
	worker.calls.failNext(broken.id, errors.New("the voice gateway closed the connection"))
	begun, err := web.StartPlanningCall(ctx, broken.id, broken.campaign, "", session.PlanningOptions{ThreadID: broken.thread})
	if err != nil {
		t.Fatalf("a call whose loop fails after the start: start = %v, want the call", err)
	}
	w.within(splitMirrorBudget+splitSoon, "the failed call's row is terminal", func() bool {
		return w.mustIntent(begun.ID).Status == storage.VoiceIntentFailed
	})
	hosted, ok := worker.hosted(broken)
	if !ok || hosted.State != session.PlanningStateEnded || !strings.HasPrefix(hosted.EndReason, "failed: ") {
		t.Fatalf("the voice instance reports %+v (ok=%v), want its call ended with a failed reason", hosted, ok)
	}
	web.expectEnded(broken, begun.ID, hosted.EndReason)
	w.expectRow(w.mustIntent(begun.ID), storage.VoiceIntentFailed, "connecting", hosted.EndReason)
	w.expectNoPresence(broken)

	// --- The call ends by itself for a policy reason (the shape Idle Close
	// records). The row is done, not failed, and carries the reason verbatim.
	quiet := w.tenant("Quiet")
	unattended := web.startCall(quiet, session.PlanningOptions{})
	quietCall := worker.call(quiet)
	quietCall.joined()
	web.mirrored(quiet, unattended.ID, session.PlanningStateWaiting, session.PlanningActivityIdle)
	const idleReason = "idle_no_audio: no audio was processed for 30m0s"
	quietCall.spec.End(idleReason)
	w.within(splitMirrorBudget, "the row of the call that ended by itself is terminal", func() bool {
		return w.mustIntent(unattended.ID).Status == storage.VoiceIntentDone
	})
	if hosted, ok := worker.hosted(quiet); !ok || hosted.State != session.PlanningStateEnded || hosted.EndReason != idleReason {
		t.Errorf("the voice instance reports %+v (ok=%v), want its call ended with %q", hosted, ok, idleReason)
	}
	w.expectRow(w.mustIntent(unattended.ID), storage.VoiceIntentDone, "waiting", idleReason)
	web.expectEnded(quiet, unattended.ID, idleReason)
	w.expectNoPresence(quiet)

	// --- The process cap is full. All Mode answers session_limit. On the plane
	// the instance checks its capacity before it claims, so the offer is not
	// taken and the start runs out as worker_pending; it works once a slot is
	// free.
	first, queued := w.tenant("First"), w.tenant("Queued")
	running := web.startCall(first, session.PlanningOptions{})
	if _, allMode := worker.mgr.StartPlanningCall(ctx, queued.id, queued.campaign, "", session.PlanningOptions{ThreadID: queued.thread}); !errors.Is(allMode, session.ErrSessionLimit) {
		t.Fatalf("the Manager's own start at its cap = %v, want ErrSessionLimit", allMode)
	}
	hurried := w.webWith(0, func(cfg *session.PlanningIntentControlConfig) { cfg.StartBudget = 2 * time.Second })
	if _, err := hurried.StartPlanningCall(ctx, queued.id, queued.campaign, "", session.PlanningOptions{ThreadID: queued.thread}); !errors.Is(err, session.ErrIntentPending) {
		t.Fatalf("a start while the only instance is at its cap = %v, want ErrIntentPending (worker_pending)", err)
	}
	rows := w.intents(queued.id)
	if len(rows) != 1 {
		t.Fatalf("%d rows for the queued Tenant, want one", len(rows))
	}
	w.expectRow(rows[0], storage.VoiceIntentFailed, "", session.EncodeStartFailure(session.ErrIntentPending))
	if rows[0].InstanceID != "" {
		t.Errorf("the instance claimed an offer it had no slot for: %s", describeIntent(rows[0]))
	}
	// The signal for "no instance had a slot" is counted where the start ran
	// out: on the web tier.
	hurried.expectExpired(1)
	web.stopCall(first, running.ID)
	later := web.startCall(queued, session.PlanningOptions{})
	web.stopCall(queued, later.ID)

	// --- The instance is shutting down: its Manager is closed while the loop
	// still polls.
	worker.mgr.Shutdown()
	refused(w.tenant("Late"), session.ErrManagerClosed, "manager_closed")

	// started: Broken, Quiet, First, Queued. refused: Unlinked, Spent, Late.
	worker.expectOutcomes(map[string]float64{"started": 4, "refused": 3, "failed": 1, "ended": 1, "stopped": 2})
}

// ---------------------------------------------------------------------------
// Case 3: no Voice Instance.

// With nobody to claim the offer the start answers worker_pending when its
// budget is spent, withdraws the offer, and leaves nothing that holds the
// Tenant's presence: a Voice Session start right after is taken. A start
// whose request goes away withdraws its offer too, and an offer for a
// Campaign that has been archived is claimed by nobody.
func TestPlanningSplit_NoWorker(t *testing.T) {
	w := newSplitWorld(t)
	const budget = 2 * time.Second
	web := w.webWith(0, func(cfg *session.PlanningIntentControlConfig) { cfg.StartBudget = budget })
	tn := w.tenant("Alone")
	ctx := context.Background()

	begin := time.Now()
	_, err := web.StartPlanningCall(ctx, tn.id, tn.campaign, "", session.PlanningOptions{ThreadID: tn.thread})
	took := time.Since(begin)
	if !errors.Is(err, session.ErrIntentPending) {
		t.Fatalf("start with no voice instance = %v, want ErrIntentPending (worker_pending)", err)
	}
	if took < budget || took > budget+3*time.Second {
		t.Errorf("the start answered after %s, want the %s budget", took, budget)
	}
	rows := w.intents(tn.id)
	if len(rows) != 1 {
		t.Fatalf("%d rows, want the one withdrawn offer", len(rows))
	}
	w.expectRow(rows[0], storage.VoiceIntentFailed, "", session.EncodeStartFailure(session.ErrIntentPending))
	if rows[0].InstanceID != "" || rows[0].ClaimedAt != nil {
		t.Errorf("the withdrawn offer was claimed: %s", describeIntent(rows[0]))
	}
	w.expectNoPresence(tn)
	web.expectNoCall(tn)
	if web.IsCampaignLive(tn.campaign) {
		t.Error("the Campaign guard still counts the withdrawn start")
	}
	// The web tier settled the offer, so the web tier counts it.
	web.expectExpired(1)

	// --- The request goes away while its offer waits (the browser closed, the
	// web process is shutting down): the start withdraws its offer on a context
	// of its own.
	gone := w.tenant("Gone")
	patient := w.web()
	reqCtx, cancelReq := context.WithCancel(ctx)
	abandoned := patient.startAsync(reqCtx, gone, session.PlanningOptions{ThreadID: gone.thread})
	offer := w.offered(gone)
	cancelReq()
	if res := w.await("the start whose request went away", abandoned); !errors.Is(res.err, context.Canceled) {
		t.Fatalf("the start whose request went away = %+v, %v; want context.Canceled", res.call, res.err)
	}
	w.expectRow(w.mustIntent(offer.ID), storage.VoiceIntentFailed, "", session.EncodeStartFailure(session.ErrIntentPending))
	patient.expectNoCall(gone)
	// A request that went away is not an offer nobody claimed in time.
	patient.expectExpired(0)

	// --- A Voice Session start right after: its intent is written, not
	// refused, and goes live as soon as an instance is there.
	type sessionResult struct {
		vs  storage.VoiceSession
		err error
	}
	sessionStart := make(chan sessionResult, 1)
	go func() {
		vs, err := web.Start(ctx, tn.id, tn.campaign, "")
		sessionStart <- sessionResult{vs, err}
	}()
	w.within(splitSoon, "the session start wrote its pending intent", func() bool {
		held, ok := w.presence(tn.id)
		return ok && held.Kind == storage.VoiceIntentKindSession && held.Status == storage.VoiceIntentPending
	})
	worker := w.worker(splitWorkerOpts{})
	var res sessionResult
	select {
	case res = <-sessionStart:
	case <-time.After(30 * time.Second):
		t.Fatal("the session start did not return")
	}
	if res.err != nil {
		t.Fatalf("session start right after a worker_pending call start: %v", res.err)
	}
	if res.vs.CampaignID != tn.campaign || res.vs.Status != storage.VoiceSessionRunning {
		t.Errorf("session start returned %+v, want the Campaign's running session", res.vs)
	}
	if _, live, err := worker.mgr.Active(ctx, tn.id); err != nil || !live {
		t.Errorf("the voice instance does not host the session (live=%v err=%v)", live, err)
	}
	if _, err := web.Stop(ctx, tn.id); err != nil {
		t.Errorf("stop the session: %v", err)
	}

	// --- An instance is there now, but the Campaign was archived after the web
	// tier checked it (its RPC does; an older web tier's guard does not count an
	// offer): the claim leaves the offer alone.
	shelved := w.tenant("Shelved")
	if _, err := w.store.ArchiveCampaign(ctx, shelved.id, shelved.campaign); err != nil {
		t.Fatalf("archive the campaign: %v", err)
	}
	if _, err := web.StartPlanningCall(ctx, shelved.id, shelved.campaign, "", session.PlanningOptions{ThreadID: shelved.thread}); !errors.Is(err, session.ErrIntentPending) {
		t.Fatalf("a start for an archived Campaign = %v, want ErrIntentPending: the instance must not claim it", err)
	}
	rows = w.intents(shelved.id)
	if len(rows) != 1 {
		t.Fatalf("%d rows for the archived Campaign's Tenant, want one", len(rows))
	}
	w.expectRow(rows[0], storage.VoiceIntentFailed, "", session.EncodeStartFailure(session.ErrIntentPending))
	if rows[0].InstanceID != "" {
		t.Errorf("an instance claimed the call of an archived Campaign: %s", describeIntent(rows[0]))
	}

	if n := worker.calls.started(); n != 0 {
		t.Errorf("the instance ran %d Planning Calls; none of these offers may ever start", n)
	}
	// Each of the two offers that ran out was counted once, by the side that
	// settled it: the web tier, whose budget ended before the instance's sweep
	// would have expired the offer.
	web.expectExpired(2)
	worker.expectOutcomes(nil)
}

// ---------------------------------------------------------------------------
// Case 4: a Tenant has one voice presence, across processes.

// A Voice Session start is refused planning_call_active while a call start is
// in flight and while a call runs; a call start is refused session_active
// while a Voice Session intent is live. The session's own controls do not see
// a call, and the call's do not see a session. Started in the same moment,
// exactly one of the two gets the presence and the other is told which.
func TestPlanningSplit_SessionAndCallExcludeEachOther(t *testing.T) {
	w := newSplitWorld(t)
	web := w.web()
	tn := w.tenant("Shared")
	ctx := context.Background()
	opts := session.PlanningOptions{ThreadID: tn.thread}

	// --- A call that is only offered (no instance yet).
	pendingStart := web.startAsync(ctx, tn, opts)
	offer := w.offered(tn)
	if _, err := web.Start(ctx, tn.id, tn.campaign, ""); !errors.Is(err, session.ErrPlanningCallActive) {
		t.Fatalf("session start while a call is only offered = %v, want ErrPlanningCallActive", err)
	}
	if rows := w.intents(tn.id); len(rows) != 1 || rows[0].ID != offer.ID || rows[0].Status != storage.VoiceIntentOffered {
		t.Fatalf("after the refused session start the rows are %v, want the untouched offer alone", rows)
	}
	w.expectNoPresence(tn) // an offer holds nothing

	// --- The call claimed and running.
	worker := w.worker(splitWorkerOpts{})
	res := w.await("the call start", pendingStart)
	if res.err != nil || res.call.ID != offer.ID {
		t.Fatalf("the call start = %+v, %v; want the offered call started", res.call, res.err)
	}
	if _, err := web.Start(ctx, tn.id, tn.campaign, ""); !errors.Is(err, session.ErrPlanningCallActive) {
		t.Fatalf("session start while a call runs = %v, want ErrPlanningCallActive", err)
	}
	if _, err := web.Stop(ctx, tn.id); !errors.Is(err, session.ErrNoActiveSession) {
		t.Errorf("session stop while a call runs = %v, want ErrNoActiveSession", err)
	}
	if _, live, err := web.Active(ctx, tn.id); err != nil || live {
		t.Errorf("the session read reports live=%v err=%v during a call, want no session", live, err)
	}
	if rows := w.intents(tn.id); len(rows) != 1 || rows[0].Status != storage.VoiceIntentClaimed || rows[0].StopRequested {
		t.Fatalf("after the refused session start and stop the rows are %v, want the running call alone and unflagged", rows)
	}
	if !worker.hosting(tn) {
		t.Fatal("the call did not survive the session's refused start and stop")
	}
	if n := w.voiceSessionRows(tn.campaign); n != 0 {
		t.Errorf("%d voice_sessions rows exist; no session was started", n)
	}
	web.stopCall(tn, offer.ID)

	// --- A Voice Session intent live.
	vs, err := web.Start(ctx, tn.id, tn.campaign, "")
	if err != nil {
		t.Fatalf("session start after the call ended: %v", err)
	}
	if _, err := web.StartPlanningCall(ctx, tn.id, tn.campaign, "", opts); !errors.Is(err, session.ErrSessionActive) {
		t.Fatalf("call start while a session is live = %v, want ErrSessionActive", err)
	}
	if _, err := web.StopPlanningCall(ctx, tn.id); !errors.Is(err, session.ErrNoPlanningCall) {
		t.Errorf("call stop while a session is live = %v, want ErrNoPlanningCall", err)
	}
	rows := w.intents(tn.id)
	if len(rows) != 2 || rows[1].Kind != storage.VoiceIntentKindSession || rows[1].Status != storage.VoiceIntentLive || rows[1].StopRequested {
		t.Fatalf("after the refused call start the rows are %v, want the ended call and the live session alone", rows)
	}
	if got, live, err := web.Active(ctx, tn.id); err != nil || !live || got.ID != vs.ID {
		t.Errorf("the session did not survive the call's refused start and stop (live=%v err=%v)", live, err)
	}
	if worker.hosting(tn) {
		t.Error("the instance hosts a call beside the Tenant's session")
	}
	if _, err := web.Stop(ctx, tn.id); err != nil {
		t.Fatalf("stop the session: %v", err)
	}

	// --- Both at once. Whatever the order of the two inserts and the claim,
	// one gets the presence and the other is refused with the winner's name.
	sessionWins, callWins := 0, 0
	for round := range 6 {
		type sessionResult struct {
			vs  storage.VoiceSession
			err error
		}
		sessionStart := make(chan sessionResult, 1)
		go func() {
			vs, err := web.Start(ctx, tn.id, tn.campaign, "")
			sessionStart <- sessionResult{vs, err}
		}()
		callStart := web.startAsync(ctx, tn, opts)
		var sess sessionResult
		select {
		case sess = <-sessionStart:
		case <-time.After(45 * time.Second):
			t.Fatalf("round %d: the session start did not return", round)
		}
		call := w.await("the racing call start", callStart)

		switch {
		case sess.err == nil && errors.Is(call.err, session.ErrSessionActive):
			sessionWins++
			if held, ok := w.presence(tn.id); !ok || held.Kind != storage.VoiceIntentKindSession {
				t.Fatalf("round %d: the session won but the presence is %v (held=%v)", round, held, ok)
			}
			if _, err := web.Stop(ctx, tn.id); err != nil {
				t.Fatalf("round %d: stop the winning session: %v", round, err)
			}
		case call.err == nil && errors.Is(sess.err, session.ErrPlanningCallActive):
			callWins++
			if held, ok := w.presence(tn.id); !ok || held.ID != call.call.ID {
				t.Fatalf("round %d: the call won but the presence is %v (held=%v)", round, held, ok)
			}
			web.stopCall(tn, call.call.ID)
		default:
			t.Fatalf("round %d: session start = %v, call start = %+v / %v; want exactly one winner and the other refused by its kind",
				round, sess.err, call.call, call.err)
		}
		w.expectNoPresence(tn)
		for _, v := range w.intents(tn.id) {
			if v.Status == storage.VoiceIntentOffered || v.Status == storage.VoiceIntentPending {
				t.Fatalf("round %d: a start was left open: %s", round, describeIntent(v))
			}
		}
	}
	t.Logf("started in the same moment: the session won %d rounds, the call %d", sessionWins, callWins)
}

// ---------------------------------------------------------------------------
// Case 5: the hosting Voice Instance dies.

// When the host stops beating, the web tier shows the call as ended with the
// worker-lost reason from the heartbeat expiry on, and writes nothing to do
// so. The row is reaped by the Tenant's next stop or start (of a call or of a
// Voice Session), also with no instance running, and the Tenant can start
// again.
func TestPlanningSplit_WorkerDeath(t *testing.T) {
	w := newSplitWorld(t)
	const expiry = splitShortExpiry
	web := w.webWith(expiry, func(*session.PlanningIntentControlConfig) {})
	doomed := w.worker(splitWorkerOpts{expiry: expiry, slots: 3})
	stopper, starter, switcher := w.tenant("Stopper"), w.tenant("Starter"), w.tenant("Switcher")
	all := []splitTenant{stopper, starter, switcher}
	ctx := context.Background()

	calls := map[uuid.UUID]session.PlanningCall{}
	for _, tn := range all {
		calls[tn.id] = web.startCall(tn, session.PlanningOptions{})
		c := doomed.call(tn)
		c.joined()
		c.speak("turn-1")
		web.mirrored(tn, calls[tn.id].ID, session.PlanningStateLive, session.PlanningActivityAnswering)
	}

	doomed.kill()
	atDeath := map[uuid.UUID]storage.VoiceSessionIntent{}
	for _, tn := range all {
		atDeath[tn.id] = w.mustIntent(calls[tn.id].ID)
		w.expectRow(atDeath[tn.id], storage.VoiceIntentClaimed, "live", "")
		// While the last beat is young nothing says the host is gone. (Checked
		// only when the test got here well inside the expiry.)
		got, ok := web.status(tn)
		if time.Since(*atDeath[tn.id].HeartbeatAt) < expiry-time.Second && (!ok || got.State != session.PlanningStateLive) {
			t.Errorf("right after the host died the web tier reports %+v (ok=%v) for %s, want the call still live", got, ok, tn.name)
		}
	}

	// --- From the expiry on: ended, worker lost, and not a write.
	for _, tn := range all {
		id := calls[tn.id].ID
		w.within(expiry+5*time.Second, "the web tier reports "+tn.name+"'s call as ended", func() bool {
			got, ok := web.status(tn)
			return ok && got.State == session.PlanningStateEnded
		})
		lost := web.expectEnded(tn, id, session.PlanningEndWorkerLost)
		if want := atDeath[tn.id].HeartbeatAt.Add(expiry); !lost.EndedAt.Equal(want) {
			t.Errorf("%s: ended_at = %s, want the last beat plus the expiry (%s)", tn.name, lost.EndedAt, want)
		}
		if plain, ok := web.PlanningCallStatus(tn.id); !ok || plain.State != session.PlanningStateEnded || plain.EndReason != session.PlanningEndWorkerLost {
			t.Errorf("%s: plain status read = %+v (ok=%v), want ended, worker lost", tn.name, plain, ok)
		}
		if web.guards(tn, tn.thread) {
			t.Errorf("%s: the thread guard still holds for a call whose host is lost", tn.name)
		}
		row := w.mustIntent(id)
		w.expectRow(row, storage.VoiceIntentClaimed, "live", "")
		if !row.HeartbeatAt.Equal(*atDeath[tn.id].HeartbeatAt) || row.StopRequested {
			t.Errorf("%s: the status reads changed the row: %s (beat %s, was %s)", tn.name, describeIntent(row), row.HeartbeatAt, atDeath[tn.id].HeartbeatAt)
		}
		if held, ok := w.presence(tn.id); !ok || held.ID != id {
			t.Errorf("%s: the dead host's row no longer holds the presence, though nobody reaped it", tn.name)
		}
	}

	// --- A stop reaps the row, with no instance running.
	stopped, err := web.StopPlanningCall(ctx, stopper.id)
	if err != nil {
		t.Fatalf("stop of a call whose host died: %v", err)
	}
	if stopped.ID != calls[stopper.id].ID || stopped.State != session.PlanningStateEnded || stopped.EndReason != session.PlanningEndWorkerLost {
		t.Errorf("stop answered %+v, want the call ended with the worker-lost reason", stopped)
	}
	w.expectRow(w.mustIntent(stopped.ID), storage.VoiceIntentDead, "live", "worker heartbeat expired")
	w.expectNoPresence(stopper)
	web.expectEnded(stopper, stopped.ID, session.PlanningEndWorkerLost)

	// --- A start reaps the row, with no instance running, and offers anew.
	restart := web.startAsync(ctx, starter, session.PlanningOptions{ThreadID: starter.thread})
	offer := w.offered(starter)
	w.expectRow(w.mustIntent(calls[starter.id].ID), storage.VoiceIntentDead, "live", "worker heartbeat expired")
	w.expectNoPresence(starter)

	// --- A Voice Session start reaps the row just the same: the dead host's
	// call does not keep the Tenant from playing.
	type sessionResult struct {
		vs  storage.VoiceSession
		err error
	}
	sessionStart := make(chan sessionResult, 1)
	go func() {
		vs, err := web.Start(ctx, switcher.id, switcher.campaign, "")
		sessionStart <- sessionResult{vs, err}
	}()
	w.within(splitSoon, "the session start reaped the dead host's call and wrote its intent", func() bool {
		held, ok := w.presence(switcher.id)
		return ok && held.Kind == storage.VoiceIntentKindSession
	})
	w.expectRow(w.mustIntent(calls[switcher.id].ID), storage.VoiceIntentDead, "live", "worker heartbeat expired")

	// --- A new instance: every Tenant has its presence back.
	fresh := w.worker(splitWorkerOpts{expiry: expiry, slots: 3})
	res := w.await("the start after the host died", restart)
	if res.err != nil || res.call.ID != offer.ID || res.call.State == session.PlanningStateEnded {
		t.Fatalf("the start after the host died = %+v, %v; want the new call", res.call, res.err)
	}
	if row := w.mustIntent(offer.ID); row.InstanceID != fresh.id || row.Status != storage.VoiceIntentClaimed {
		t.Errorf("the new call's row is %s, want it claimed by the new instance %s", describeIntent(row), fresh.id)
	}
	if got, ok := web.status(starter); !ok || got.ID != offer.ID || got.State == session.PlanningStateEnded {
		t.Errorf("web status = %+v (ok=%v), want the new running call, not the lost one", got, ok)
	}
	again := web.startCall(stopper, session.PlanningOptions{})
	if !fresh.hosting(stopper) || !fresh.hosting(starter) {
		t.Error("the new instance does not host both Tenants' calls")
	}
	var sess sessionResult
	select {
	case sess = <-sessionStart:
	case <-time.After(45 * time.Second):
		t.Fatal("the session start after the host died did not return")
	}
	if sess.err != nil || sess.vs.CampaignID != switcher.campaign {
		t.Fatalf("the session start after the host died = %+v, %v; want the running session", sess.vs, sess.err)
	}
	web.expectEnded(switcher, calls[switcher.id].ID, session.PlanningEndWorkerLost)
	web.stopCall(stopper, again.ID)
	web.stopCall(starter, offer.ID)
	if _, err := web.Stop(ctx, switcher.id); err != nil {
		t.Errorf("stop the session: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Case 6: a stop that lands before the call has started.

// A stop of an offer nobody claimed cancels it. A stop that lands while the
// claiming instance is still admitting the call makes the instance's
// started-report match nothing: the call is never reported, the stop answers
// stopped, the start answers cancelled, and no row is left claimed.
func TestPlanningSplit_StopBeforeTheCallStarted(t *testing.T) {
	w := newSplitWorld(t)
	web := w.web()
	ctx := context.Background()

	// --- Offered, never claimed.
	early := w.tenant("Early")
	pendingStart := web.startAsync(ctx, early, session.PlanningOptions{ThreadID: early.thread})
	offer := w.offered(early)
	web.stopCall(early, offer.ID)
	if res := w.await("the cancelled start", pendingStart); !errors.Is(res.err, session.ErrIntentCancelled) {
		t.Fatalf("the start of a stopped offer = %+v, %v; want ErrIntentCancelled", res.call, res.err)
	}
	w.expectRow(w.mustIntent(offer.ID), storage.VoiceIntentDone, "", session.PlanningEndStopped)
	web.expectNoCall(early)
	w.expectNoPresence(early)

	// --- Claimed, in admission.
	worker := w.worker(splitWorkerOpts{holdAdmission: true})
	defer worker.admit()
	tn := w.tenant("Admitting")
	pendingStart = web.startAsync(ctx, tn, session.PlanningOptions{ThreadID: tn.thread})
	select {
	case got := <-worker.gate.entered:
		if got != tn.id {
			t.Fatalf("the instance is admitting Tenant %s, want %s", got, tn.id)
		}
	case <-time.After(splitSoon):
		t.Fatal("the instance never began admitting the call")
	}
	rows := w.intents(tn.id)
	if len(rows) != 1 {
		t.Fatalf("%d rows, want the one claimed start", len(rows))
	}
	id := rows[0].ID
	w.expectRow(rows[0], storage.VoiceIntentClaimed, "", "")
	if got, ok := web.status(tn); !ok || got.ID != id || got.State != session.PlanningStateConnecting {
		t.Errorf("web status during admission = %+v (ok=%v), want the call as connecting", got, ok)
	}
	if worker.hosting(tn) {
		t.Fatal("the instance reports a call before it admitted it")
	}

	type stopResult struct {
		call session.PlanningCall
		err  error
	}
	pendingStop := make(chan stopResult, 1)
	go func() {
		call, err := web.StopPlanningCall(ctx, tn.id)
		pendingStop <- stopResult{call, err}
	}()
	w.within(splitSoon, "the stop flagged the claimed row", func() bool { return w.mustIntent(id).StopRequested })
	w.expectRow(w.mustIntent(id), storage.VoiceIntentClaimed, "", "")
	// From the flag on no call can come of the row, and none is reported.
	web.expectNoCall(tn)
	if web.guards(tn, tn.thread) {
		t.Error("the thread guard holds for a start that was stopped in admission")
	}

	worker.admit() // the instance finishes admitting, and finds the stop
	var stop stopResult
	select {
	case stop = <-pendingStop:
	case <-time.After(45 * time.Second):
		t.Fatal("the stop did not return")
	}
	if stop.err != nil || stop.call.ID != id || stop.call.State != session.PlanningStateEnded || stop.call.EndReason != session.PlanningEndStopped {
		t.Fatalf("the stop = %+v, %v; want the call ended, stopped", stop.call, stop.err)
	}
	if res := w.await("the start that was stopped in admission", pendingStart); !errors.Is(res.err, session.ErrIntentCancelled) {
		t.Fatalf("the start = %+v, %v; want ErrIntentCancelled", res.call, res.err)
	}
	w.expectRow(w.mustIntent(id), storage.VoiceIntentDone, "", session.PlanningEndStopped)
	w.expectNoPresence(tn)
	web.expectNoCall(tn)
	if worker.hosting(tn) {
		t.Error("the instance still hosts the call that was stopped before it started")
	}
	for _, c := range worker.calls.all() {
		if !c.left() {
			t.Errorf("the runner of call %s is still in the channel", c.spec.CallID)
		}
	}
	worker.expectOutcomes(map[string]float64{"aborted": 1})

	// The Tenant is not stuck.
	next := web.startCall(tn, session.PlanningOptions{})
	web.stopCall(tn, next.ID)
}

// The web tier's start budget runs out while the claiming instance is still
// admitting the call. The give-up and the instance's started-report are
// writes to the same row, and the give-up came first: the caller is told
// worker_pending, no call is ever reported for the row, and until the
// instance has noticed, the row answers the Tenant's next start honestly.
func TestPlanningSplit_StartGivenUpDuringAdmission(t *testing.T) {
	w := newSplitWorld(t)
	const budget = 2 * time.Second
	hurried := w.webWith(0, func(cfg *session.PlanningIntentControlConfig) { cfg.StartBudget = budget })
	web := w.web()
	worker := w.worker(splitWorkerOpts{holdAdmission: true})
	defer worker.admit()
	tn := w.tenant("Slow")
	ctx := context.Background()
	opts := session.PlanningOptions{ThreadID: tn.thread}

	if _, err := hurried.StartPlanningCall(ctx, tn.id, tn.campaign, "", opts); !errors.Is(err, session.ErrIntentPending) {
		t.Fatalf("a start whose budget ends during admission = %v, want ErrIntentPending (worker_pending)", err)
	}
	rows := w.intents(tn.id)
	if len(rows) != 1 {
		t.Fatalf("%d rows, want the one abandoned start", len(rows))
	}
	id := rows[0].ID
	w.expectRow(rows[0], storage.VoiceIntentClaimed, "", "")
	if !rows[0].StopRequested || rows[0].InstanceID != worker.id {
		t.Fatalf("the abandoned start's row is %s, want it claimed by %s and flagged", describeIntent(rows[0]), worker.id)
	}
	// The instance still holds the row, and so the Tenant's presence. No call
	// is reported, and each control says what it can.
	web.expectNoCall(tn)
	if web.guards(tn, tn.thread) {
		t.Error("the thread guard holds for a start that was given up")
	}
	if _, err := web.StartPlanningCall(ctx, tn.id, tn.campaign, "", opts); !errors.Is(err, session.ErrIntentPending) {
		t.Errorf("the next call start while the instance still holds the abandoned row = %v, want ErrIntentPending", err)
	}
	if _, err := web.Start(ctx, tn.id, tn.campaign, ""); !errors.Is(err, session.ErrPlanningCallActive) {
		t.Errorf("a session start while the instance still holds the abandoned row = %v, want ErrPlanningCallActive", err)
	}
	if _, err := web.StopPlanningCall(ctx, tn.id); !errors.Is(err, session.ErrNoPlanningCall) {
		t.Errorf("a stop of a start that was given up = %v, want ErrNoPlanningCall", err)
	}
	if rows := w.intents(tn.id); len(rows) != 1 {
		t.Fatalf("the refused starts wrote rows: %v", rows)
	}

	worker.admit() // admission ends; the started-report matches nothing
	w.within(splitSoon, "the instance settled the abandoned row", func() bool {
		return w.mustIntent(id).Status != storage.VoiceIntentClaimed
	})
	w.expectRow(w.mustIntent(id), storage.VoiceIntentDone, "", session.PlanningEndStopped)
	w.expectNoPresence(tn)
	web.expectNoCall(tn)
	if worker.hosting(tn) {
		t.Error("the instance hosts the call whose start was given up")
	}
	for _, c := range worker.calls.all() {
		if !c.left() {
			t.Errorf("the runner of call %s is still in the channel", c.spec.CallID)
		}
	}
	worker.expectOutcomes(map[string]float64{"aborted": 1})

	next := web.startCall(tn, session.PlanningOptions{})
	web.stopCall(tn, next.ID)
}

// ---------------------------------------------------------------------------
// Case 7: the call's thread is deleted.

// The row goes with its thread (the foreign key's cascade). Under an offer the
// start answers cancelled. Under a running call the host's next beat finds no
// row: it stops the call and writes nothing, and nothing is left on either
// side. The same holds when the whole Campaign is deleted.
func TestPlanningSplit_ThreadDeleted(t *testing.T) {
	w := newSplitWorld(t)
	web := w.web()
	tn := w.tenant("Tidy")
	ctx := context.Background()

	// --- Under an offer.
	pendingStart := web.startAsync(ctx, tn, session.PlanningOptions{ThreadID: tn.thread})
	w.offered(tn)
	if err := w.store.DeletePlanningThread(ctx, tn.campaign, tn.thread); err != nil {
		t.Fatalf("delete the thread: %v", err)
	}
	if res := w.await("the start whose thread was deleted", pendingStart); !errors.Is(res.err, session.ErrIntentCancelled) {
		t.Fatalf("the start = %+v, %v; want ErrIntentCancelled", res.call, res.err)
	}
	if rows := w.intents(tn.id); len(rows) != 0 {
		t.Fatalf("rows left after the thread was deleted under an offer: %v", rows)
	}
	web.expectNoCall(tn)

	// --- Under a running call.
	worker := w.worker(splitWorkerOpts{})
	thread := w.newThread(tn)
	running := web.startCall(tn, session.PlanningOptions{ThreadID: thread})
	call := worker.call(tn)
	call.joined()
	call.speak("turn-1")
	web.mirrored(tn, running.ID, session.PlanningStateLive, session.PlanningActivityAnswering)

	if err := w.store.DeletePlanningThread(ctx, tn.campaign, thread); err != nil {
		t.Fatalf("delete the running call's thread: %v", err)
	}
	if rows := w.intents(tn.id); len(rows) != 0 {
		t.Fatalf("rows left after the thread was deleted under a running call: %v", rows)
	}
	took := w.within(splitMirrorBudget, "the host stopped the call whose row is gone", func() bool { return call.left() && !worker.hosting(tn) })
	t.Logf("the host left %s after its row was deleted", took.Round(10*time.Millisecond))
	web.expectNoCall(tn)
	w.expectNoPresence(tn)
	// The host wrote nothing: there is still no row, and it counted the call as
	// superseded.
	time.Sleep(splitWorkerPoll)
	if rows := w.intents(tn.id); len(rows) != 0 {
		t.Fatalf("the host wrote a row after its own was deleted: %v", rows)
	}
	worker.expectOutcomes(map[string]float64{"started": 1, "superseded": 1})

	// The Tenant is not stuck, on this same instance.
	next := web.startCall(tn, session.PlanningOptions{ThreadID: w.newThread(tn)})
	web.stopCall(tn, next.ID)

	// --- The whole Campaign is deleted under a running call, beside the
	// tombstone of an earlier one (an older web tier's guard does not stop
	// that). The rows have two cascading paths to the Campaign, through the
	// thread and directly; both go, and the host leaves.
	razed := w.tenant("Razed")
	earlier := web.startCall(razed, session.PlanningOptions{})
	web.stopCall(razed, earlier.ID)
	current := web.startCall(razed, session.PlanningOptions{})
	razedCall := worker.call(razed)
	razedCall.joined()
	web.mirrored(razed, current.ID, session.PlanningStateWaiting, session.PlanningActivityIdle)
	if _, err := w.store.ArchiveCampaign(ctx, razed.id, razed.campaign); err != nil {
		t.Fatalf("archive the campaign: %v", err)
	}
	if err := w.store.DeleteCampaign(ctx, razed.id, razed.campaign); err != nil {
		t.Fatalf("delete the campaign under a running call: %v", err)
	}
	if rows := w.intents(razed.id); len(rows) != 0 {
		t.Fatalf("rows left after the Campaign was deleted: %v", rows)
	}
	w.within(splitMirrorBudget, "the host stopped the call whose Campaign is gone", func() bool { return razedCall.left() && !worker.hosting(razed) })
	web.expectNoCall(razed)
	// started: Tidy's two and Razed's two. Two rows vanished under their host.
	worker.expectOutcomes(map[string]float64{"started": 4, "superseded": 2, "stopped": 2})
}

// ---------------------------------------------------------------------------
// Case 8: the source of the typed-chat guard.

// The web tier's context-aware status read reports the call for its thread
// from the moment the offer is written: unclaimed, claimed and in admission,
// started, in every running state, and no longer once it has ended. The
// Campaign guard counts the same span.
func TestPlanningSplit_GuardSourceFromTheOfferOn(t *testing.T) {
	w := newSplitWorld(t)
	web := w.web()
	tn := w.tenant("Guarded")
	other := w.newThread(tn)
	ctx := context.Background()

	if web.guards(tn, tn.thread) || web.IsCampaignLive(tn.campaign) {
		t.Fatal("a guard holds before any call was started")
	}
	held := func(phase string, id uuid.UUID, state session.PlanningState) {
		t.Helper()
		call, ok := web.status(tn)
		if !ok || call.ID != id || call.State != state || call.ThreadID != tn.thread || call.CampaignID != tn.campaign {
			t.Fatalf("%s: web status = %+v (ok=%v), want call %s on its thread, %s", phase, call, ok, id, state)
		}
		if !web.guards(tn, tn.thread) {
			t.Errorf("%s: the thread guard does not hold for the call's thread", phase)
		}
		if web.guards(tn, other) {
			t.Errorf("%s: the thread guard holds for another thread of the Campaign", phase)
		}
		if !web.IsCampaignLive(tn.campaign) {
			t.Errorf("%s: the Campaign guard does not count the call", phase)
		}
		if plain, ok := web.PlanningCallStatus(tn.id); !ok || plain.ID != id || plain.State != state {
			t.Errorf("%s: plain status read = %+v (ok=%v), want the same call", phase, plain, ok)
		}
	}

	// --- Offered, no instance.
	pendingStart := web.startAsync(ctx, tn, session.PlanningOptions{ThreadID: tn.thread})
	offer := w.offered(tn)
	held("offered", offer.ID, session.PlanningStateConnecting)

	// --- Claimed, in admission.
	worker := w.worker(splitWorkerOpts{holdAdmission: true})
	defer worker.admit()
	select {
	case <-worker.gate.entered:
	case <-time.After(splitSoon):
		t.Fatal("the instance never began admitting the call")
	}
	w.expectRow(w.mustIntent(offer.ID), storage.VoiceIntentClaimed, "", "")
	held("in admission", offer.ID, session.PlanningStateConnecting)

	// --- Started.
	worker.admit()
	res := w.await("the call start", pendingStart)
	if res.err != nil || res.call.ID != offer.ID {
		t.Fatalf("the call start = %+v, %v; want the offered call", res.call, res.err)
	}
	held("connecting", offer.ID, session.PlanningStateConnecting)
	call := worker.call(tn)
	call.joined()
	web.mirrored(tn, offer.ID, session.PlanningStateWaiting, session.PlanningActivityIdle)
	held("waiting", offer.ID, session.PlanningStateWaiting)
	call.speak("turn-1")
	web.mirrored(tn, offer.ID, session.PlanningStateLive, session.PlanningActivityAnswering)
	held("live", offer.ID, session.PlanningStateLive)

	// --- Ended: the guards let go.
	web.stopCall(tn, offer.ID)
	if web.guards(tn, tn.thread) {
		t.Error("the thread guard holds after the call ended")
	}
	if web.IsCampaignLive(tn.campaign) {
		t.Error("the Campaign guard counts an ended call")
	}
	web.expectEnded(tn, offer.ID, session.PlanningEndStopped)
}

// ---------------------------------------------------------------------------
// The plane switch (GLYPHOXA_PLANNING_CALL_PLANE=off).

// On the web tier "off" refuses new calls and nothing else: a call another
// web process started is still reported, guarded and stopped. On a Voice
// Instance "off" claims no offer, and the instance still sweeps the plane: it
// expires an offer past its time to live and purges a planning row past its
// retention.
func TestPlanningSplit_PlaneSwitch(t *testing.T) {
	w := newSplitWorld(t)
	on := w.web()
	off := w.webEnv(splitWebEnv(0, "off"))
	tn := w.tenant("Switched")
	ctx := context.Background()
	opts := session.PlanningOptions{ThreadID: tn.thread}

	// What a sweep finds, on two Tenants of their own: a planning row that
	// settled 25 hours ago, and an offer nobody claimed for a minute.
	settled, stale := w.tenant("Settled"), w.tenant("Stale")
	old, err := w.store.CreatePlanningCallIntent(ctx, settled.id, settled.campaign, settled.thread, "", false)
	if err != nil {
		t.Fatalf("write the row to age: %v", err)
	}
	if _, err := w.pool.Exec(ctx,
		`UPDATE voice_session_intents SET status = 'done', ended_at = now() - interval '25 hours' WHERE id = $1`, old.ID); err != nil {
		t.Fatalf("settle and age the row: %v", err)
	}
	orphan, err := w.store.CreatePlanningCallIntent(ctx, stale.id, stale.campaign, stale.thread, "", false)
	if err != nil {
		t.Fatalf("write the offer to age: %v", err)
	}
	if _, err := w.pool.Exec(ctx,
		`UPDATE voice_session_intents SET created_at = now() - interval '1 minute' WHERE id = $1`, orphan.ID); err != nil {
		t.Fatalf("age the offer: %v", err)
	}

	// --- An instance with the plane off takes no offer.
	deaf := w.worker(splitWorkerOpts{plane: "off"})
	hurried := w.webWith(0, func(cfg *session.PlanningIntentControlConfig) { cfg.StartBudget = 2 * time.Second })
	if _, err := hurried.StartPlanningCall(ctx, tn.id, tn.campaign, "", opts); !errors.Is(err, session.ErrIntentPending) {
		t.Fatalf("a start with only a plane-off instance = %v, want ErrIntentPending", err)
	}
	if rows := w.intents(tn.id); len(rows) != 1 || rows[0].InstanceID != "" {
		t.Fatalf("the plane-off instance touched the offer: %v", rows)
	}

	// --- It sweeps all the same.
	w.within(5*time.Second, "the plane-off instance to purge the row settled 25 hours ago", func() bool {
		_, kept := w.intent(old.ID)
		return !kept
	})
	w.within(5*time.Second, "the plane-off instance to expire the stale offer", func() bool {
		return w.mustIntent(orphan.ID).Status == storage.VoiceIntentFailed
	})
	if row := w.mustIntent(orphan.ID); row.InstanceID != "" || row.LastError != session.EncodeStartFailure(session.ErrIntentPending) {
		t.Errorf("the expired offer = {instance %q, last_error %q}, want never claimed and the worker_pending fail code", row.InstanceID, row.LastError)
	}
	deaf.expectOutcomes(map[string]float64{"expired": 1})
	deaf.shutdown()

	// --- A web process with the plane off.
	if off.PlanningAvailable() {
		t.Fatal("a web process with the plane off reports Planning Calls available")
	}
	if _, err := off.StartPlanningCall(ctx, tn.id, tn.campaign, "", opts); !errors.Is(err, session.ErrVoiceUnavailable) {
		t.Fatalf("a start on a web process with the plane off = %v, want ErrVoiceUnavailable", err)
	}
	if rows := w.intents(tn.id); len(rows) != 1 {
		t.Fatalf("the refused start wrote a row: %v", rows)
	}

	worker := w.worker(splitWorkerOpts{})
	running := on.startCall(tn, session.PlanningOptions{})
	worker.call(tn).joined()
	off.mirrored(tn, running.ID, session.PlanningStateWaiting, session.PlanningActivityIdle)
	if !off.guards(tn, tn.thread) || !off.IsCampaignLive(tn.campaign) {
		t.Error("the guards of a web process with the plane off do not hold for a running call")
	}
	off.stopCall(tn, running.ID)
	on.expectEnded(tn, running.ID, session.PlanningEndStopped)
	w.expectRow(w.mustIntent(running.ID), storage.VoiceIntentDone, "waiting", session.PlanningEndStopped)
}

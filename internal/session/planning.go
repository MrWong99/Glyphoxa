package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/idleclose"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// This file is the Planning Call (ADR-0074) as the Manager's second kind of
// voice presence. A call shares the Manager's lock, its reservations and its
// process cap with the Voice Sessions, so the two exclude each other per Tenant
// and count against one cap; everything else it keeps apart. It lives in its own
// map (m.planning), so every reader of m.active — Active, Live, Lookup,
// BoundCampaign, the live-session ops, Stop — keeps reporting nothing for it
// without a kind check. It writes no voice_sessions row, its bus is never
// bridged onto the process bus, and none of the session finalizers run when it
// ends: by construction nothing a call hears or says reaches the Transcript,
// the Chunks, the Highlights, the Rollover Tape or a Session Journal.

// planningTombstoneTTL is how long an ended Planning Call stays readable through
// PlanningCallStatus, so the web can still say why it ended.
const planningTombstoneTTL = 10 * time.Minute

// planningSoftReason is the EndReason of a Planning Call that crossed the
// Tenant's soft spend cap (ADR-0046). A Voice Session survives its soft cap
// with the replies gated off; a call whose only participant can no longer
// answer is of no use to anyone, so the soft cap ends it.
const planningSoftReason = "spend_cap_soft: estimated spend crossed the soft cap"

// planningFailedCode is the EndReason code of a Planning Call that ended by a
// fault rather than a stop or a policy: its loop returned by itself.
const planningFailedCode = "failed"

// planningGateKick is the speaker id StartPlanningCall asks the call's GM
// predicate about once, for the side effect only. It is no snowflake a Discord
// user has.
const planningGateKick = "0"

// planningCall is the Manager's record of one running Planning Call: the twin of
// activeSession, holding only what a call has.
type planningCall struct {
	id         uuid.UUID
	tenantID   uuid.UUID
	campaignID uuid.UUID
	threadID   uuid.UUID
	channelID  string
	openToAll  bool
	startedAt  time.Time

	cancel context.CancelFunc
	// done is closed once the loop has returned, the usage is flushed and the
	// Tenant's slot is free again — what a stop and a shutdown wait for.
	done chan struct{}
	// bus is the call's OWN event bus. Unlike a Voice Session's it is never
	// forwarded onto the process bus: the transcript relay, the chunker and the
	// SSE bridge all hang off that one, and a call must reach none of them.
	bus *voiceevent.Bus
	// stopWatch detaches the state watcher from bus; the loop calls it on exit.
	stopWatch func()

	// meter, ledger and idle are what activeSession's fields of the same names
	// are: the spend meter (nil when uncapped), the Usage Ledger sink (nil
	// without a UsageWriter) and the Idle Close enrollment (nil when off).
	meter  *spend.Meter
	ledger *billing.Ledger
	idle   *idleclose.Session

	// The fields below are guarded by Manager.mu.

	// state only moves forward: connecting, waiting, live, ended.
	state PlanningState
	// endOverride is the reason the first stop or policy end recorded before it
	// cancelled the run ctx; "" until one did. The first one wins.
	endOverride string
	// endedAt and endReason are set together with state = ended.
	endedAt   time.Time
	endReason string
	// thinking is the reader the runner handed over ([PlanningSpec.SetThinking]);
	// nil until it did, and again once the call has ended.
	thinking func() bool
	// openTurns holds the TurnIDs of the Butler's turns that have begun and not
	// ended, as the state watcher sees them on bus.
	openTurns map[string]struct{}

	// panicReason is set atomically (first-panic-wins) by this call's
	// safego.Scope.OnPanic callback before cancelling runCtx (#828), so
	// runPlanningLoop marks the call ended with a 'failed: panic (...)' reason
	// without taking Manager.mu on the panicking goroutine.
	panicReason atomic.Pointer[string]
}

// snapshotLocked renders pc as the status the RPC layer reports. Caller holds
// Manager.mu.
func (pc *planningCall) snapshotLocked() PlanningCall {
	return PlanningCall{
		ID:         pc.id,
		TenantID:   pc.tenantID,
		CampaignID: pc.campaignID,
		ThreadID:   pc.threadID,
		ChannelID:  pc.channelID,
		OpenToAll:  pc.openToAll,
		State:      pc.state,
		Activity:   pc.activityLocked(),
		StartedAt:  pc.startedAt,
		EndedAt:    pc.endedAt,
		EndReason:  pc.endReason,
	}
}

// activityLocked is what the Butler is doing right now. Only a live call does
// anything. Thinking comes first: the brain says it has heard something it has
// not begun to answer, which stays true through the thinking cue although that
// is audio, and is true again when a follow-up arrives while the last answer
// is still being spoken. Otherwise an open turn is an answer under way (or the
// Butler's own opening line). Caller holds Manager.mu.
func (pc *planningCall) activityLocked() PlanningActivity {
	switch {
	case pc.state != PlanningStateLive:
		return PlanningActivityIdle
	case pc.thinking != nil && pc.thinking():
		return PlanningActivityThinking
	case len(pc.openTurns) > 0:
		return PlanningActivityAnswering
	default:
		return PlanningActivityIdle
	}
}

// PlanningAvailable reports whether this Manager can run Planning Calls at all:
// it drives voice and was given a runner. False in web-only mode and on a
// Manager wired without [Deps.PlanningRun].
func (m *Manager) PlanningAvailable() bool {
	return m.enabled && m.planningRun != nil
}

// StartPlanningCall has the Bot join a voice channel as the Campaign's Butler
// answering the planning thread opts.ThreadID, and returns the call's status.
// The channel is resolved exactly as [Manager.Start] resolves it. A Tenant has
// one voice presence: a running Planning Call refuses a second one with
// ErrPlanningCallActive, a Voice Session (or a start in flight) refuses with
// ErrSessionActive, and a call takes one slot of the process cap. No
// voice_sessions row is written. The loop runs on a background context the
// Manager cancels on StopPlanningCall / Shutdown.
func (m *Manager) StartPlanningCall(ctx context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string, opts PlanningOptions) (PlanningCall, error) {
	if !m.PlanningAvailable() {
		return PlanningCall{}, ErrVoiceUnavailable
	}

	// Who is heard is decided before anything is reserved, and it fails CLOSED:
	// a call that is not open to all needs the call's own GM predicate. Without
	// it the only honest answers are "nobody" or "everybody", and a Butler
	// holding the GM's notes must not fall back to everybody — nor to one of the
	// wider gates a Voice Session has.
	gm := m.planningGMGate(tenantID)
	allow := planningSpeakerGate(gm, opts.OpenToAll)
	if allow == nil {
		m.log.Warn("planning call refused: no Game Master predicate is wired for Planning Calls and the call is not open to all",
			"tenant", tenantID, "campaign", campaignID)
		return PlanningCall{}, ErrVoiceUnavailable
	}

	// The guards and the reservation, under the same lock and in the same order
	// as Start: a Planning Call is a voice presence like any other.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return PlanningCall{}, ErrManagerClosed
	}
	if _, call := m.planning[tenantID]; call {
		m.mu.Unlock()
		return PlanningCall{}, ErrPlanningCallActive
	}
	if m.externalPlanning != nil && m.externalPlanning(tenantID) {
		m.mu.Unlock()
		return PlanningCall{}, ErrPlanningCallActive
	}
	if _, live := m.active[tenantID]; live {
		m.mu.Unlock()
		return PlanningCall{}, ErrSessionActive
	}
	if _, reserving := m.reservations[tenantID]; reserving {
		m.mu.Unlock()
		return PlanningCall{}, ErrSessionActive
	}
	if len(m.active)+len(m.planning)+len(m.reservations) >= m.maxSessions {
		m.mu.Unlock()
		return PlanningCall{}, ErrSessionLimit
	}
	m.reservations[tenantID] = struct{}{}
	m.mu.Unlock()

	// Deferred like Start's (#483 M5): a panic in the unlocked I/O below must not
	// strand the reservation.
	committed := false
	defer func() {
		if !committed {
			m.mu.Lock()
			delete(m.reservations, tenantID)
			m.mu.Unlock()
		}
	}()

	// ADMISSION. The steps from here to the allowance gate are a copy of the ones
	// in Manager.Start (deployment config and channel, Bot token, spend caps, plan
	// allowance), in the same order and with the same errors, so a call is
	// admitted exactly when a Voice Session would be. They are copied, not
	// shared, so that adding the call left the Voice Session start path
	// untouched; a change to either one belongs in both. The reasoning behind
	// each step is written out at the twin.
	dep, err := m.store.GetDeploymentConfig(ctx, tenantID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return PlanningCall{}, fmt.Errorf("session: load deployment config: %w", err)
	}
	channelID := voiceChannelID
	if channelID == "" {
		channelID = dep.VoiceChannelID
	}
	if dep.GuildID == "" || channelID == "" {
		return PlanningCall{}, ErrDiscordNotConfigured
	}

	token, err := wirenpc.ResolveDiscordToken(m.cipher, dep.DiscordBotTokenLast4, dep.DiscordBotTokenCiphertext, m.base.Token)
	if err != nil {
		return PlanningCall{}, fmt.Errorf("%w: %w", ErrDiscordTokenUndecryptable, err)
	}
	if token == "" {
		return PlanningCall{}, ErrDiscordTokenMissing
	}

	storeCaps, err := m.store.GetTenantSpendCaps(ctx, tenantID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return PlanningCall{}, fmt.Errorf("session: load spend caps: %w", err)
	}

	var allowanceRemaining *float64
	var ceilingTighter bool
	if m.allowance != nil {
		state, err := m.allowance.AllowanceState(ctx, tenantID)
		if err != nil {
			return PlanningCall{}, fmt.Errorf("session: load plan allowance: %w", err)
		}
		if state.CeilingReached() {
			reportCeilingRefusal(m.allowance, state)
			return PlanningCall{}, ErrPlatformBudgetExhausted
		}
		if state.Exhausted() {
			return PlanningCall{}, ErrAllowanceExhausted
		}
		allowanceRemaining = state.RemainingUSD()
		ceilingTighter = state.CeilingTighter()
	}

	// The loop config: the base, minus everything that belongs to a Voice
	// Session. The Butler of a call answers from the planning thread through the
	// planning chat engine, so the per-turn recallers, the session-local views
	// this Manager serves (mutes, directives, Stand-ins, the Scene), the voice
	// Tools and everything that records the table have no part in it — and a
	// recorder that is absent cannot record.
	cfg := m.base
	cfg.Token = token
	cfg.Guild = dep.GuildID
	cfg.Channel = channelID
	cfg.CampaignID = campaignID
	cfg.Mutes = nil
	cfg.Directives = nil
	cfg.Memory = nil
	cfg.Facts = nil
	cfg.Location = nil
	cfg.StandIns = nil
	cfg.StandInMemory = nil
	cfg.StandInFacts = nil
	cfg.ToolDeps = tool.Deps{}
	cfg.WebSearchAvailable = nil
	cfg.SpeakerName = nil
	cfg.OnRosterLoaded = nil
	cfg.Highlights = nil
	cfg.Tape = nil
	cfg.TapeConsent = nil
	cfg.ClipReplayLoader = nil
	cfg.TableTalk = false
	cfg.ReplyCompleteMark = false
	// In a call this predicate is the whole answer to "who is heard", not only
	// the Butler's address gate.
	cfg.GMSpeaker = allow
	// The GM predicate reads a cached identity snapshot and reloads a stale one
	// in the background of a call to it. Asking once now starts that reload
	// before the Bot has even joined, so the Game Master's first words are judged
	// against a fresh snapshot: by the hearing of a GM-only call, and by the
	// Butler's brain in a call open to all, which asks it who the GM is. The
	// verdict itself is of no interest.
	if gm != nil {
		_ = gm(planningGateKick)
	}

	if m.clients != nil {
		clients := m.clients
		cfg.Client = func(cctx context.Context) (*bot.Client, error) {
			return clients.ClientForTenant(cctx, tenantID)
		}
	}

	// The call's own bus, and NO Forward bridge onto the process bus: that bridge
	// is what makes a Voice Session's events into Transcript Lines, Chunks and SSE
	// frames. The run context is equally bare — no session Identity, no recap
	// metering — because there is no session for either to name.
	callBus := voiceevent.NewBus()
	cfg.Bus = callBus
	runCtx, cancel := context.WithCancel(context.Background())

	pc := &planningCall{
		id:         uuid.New(),
		tenantID:   tenantID,
		campaignID: campaignID,
		threadID:   opts.ThreadID,
		channelID:  channelID,
		openToAll:  opts.OpenToAll,
		startedAt:  time.Now(),
		cancel:     cancel,
		done:       make(chan struct{}),
		bus:        callBus,
		state:      PlanningStateConnecting,
	}

	// Isolate panics in every goroutine spawned under runCtx to THIS Planning
	// Call (#828): record the panic reason atomically and cancel runCtx so
	// runPlanningLoop tears down only this call cleanly as failed, leaving
	// sibling calls and Voice Sessions untouched.
	panicCounter := safego.CounterFrom(cfg.Metrics)
	if panicCounter == nil {
		panicCounter = safego.CounterFrom(cfg.StageMetrics)
	}
	runCtx = safego.WithScope(runCtx, safego.Scope{
		Logger:     m.log,
		CountPanic: panicCounter,
		Attrs: []slog.Attr{
			slog.String("planning_call", pc.id.String()),
			slog.String("tenant", tenantID.String()),
			slog.String("campaign", campaignID.String()),
			slog.String("thread", opts.ThreadID.String()),
		},
		OnPanic: func(comp safego.Component, val any, _ []byte) {
			reason := fmt.Sprintf("%s: panic (%s): %v", planningFailedCode, comp, val)
			pc.panicReason.CompareAndSwap(nil, &reason)
			pc.cancel()
		},
	})
	spec := PlanningSpec{
		CallID:     pc.id,
		TenantID:   tenantID,
		CampaignID: campaignID,
		ThreadID:   opts.ThreadID,
		OpenToAll:  opts.OpenToAll,
		IsGM:       gm,
		End: func(reason string) {
			if reason == "" {
				reason = planningFailedCode
			}
			m.planningEnd(pc, reason)
		},
		SetThinking: func(thinking func() bool) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if pc.state != PlanningStateEnded {
				pc.thinking = thinking
			}
		},
	}

	// Idle Close (ADR-0061): a call is enrolled like a Voice Session, so one
	// nobody talks to ends by itself and gives the Tenant's presence back.
	if h := m.idleGuard.Enroll(pc.id.String(), func(reason string) { m.planningEnd(pc, reason) }); h != nil {
		pc.idle = h
		cfg.Activity = h.Mark
		cfg.ConnectCycle = h.CycleStarted
		cfg.MediaSuspect = h.MediaSuspect
	}

	// SPEND WIRING. A copy of the meter and ledger wiring in Manager.Start
	// (ADR-0046, ADR-0054, ADR-0055 gate (b)): the same caps, the plan allowance
	// tightening the hard cap, the meter as the turn gate, the ledger teed beside
	// it. Two things differ. The soft cap ENDS a call (see planningSoftReason),
	// and the meter is also handed to the runner, because a call's LLM usage is
	// recorded by the planning chat engine and not through cfg.StageMetrics.
	caps := spend.Caps{SoftUSD: storeCaps.SoftUSD, HardUSD: storeCaps.HardUSD}
	hardReason := spendHardReason
	if allowanceRemaining != nil && (caps.HardUSD == nil || *allowanceRemaining < *caps.HardUSD) {
		caps.HardUSD = allowanceRemaining
		hardReason = allowanceHardReason
		if ceilingTighter {
			hardReason = ceilingHardReason
		}
	}
	if caps.SoftUSD != nil || caps.HardUSD != nil {
		meter := spend.NewMeter(caps, m.log,
			func() { m.planningEnd(pc, planningSoftReason) },
			func() { m.planningEnd(pc, hardReason) })
		base := cfg.StageMetrics
		if base == nil {
			base = observe.Discard{}
		}
		cfg.StageMetrics = observe.TeeUsage(base, meter)
		cfg.Gate = meter
		pc.meter = meter
		// Assigned only here, inside the non-nil branch: a nil *spend.Meter stored
		// in the interface field would be a non-nil UsageSink that panics on use.
		spec.Usage = meter
	}
	if m.usage != nil {
		ledger := billing.NewLedger(tenantID, nil)
		base := cfg.StageMetrics
		if base == nil {
			base = observe.Discard{}
		}
		cfg.StageMetrics = observe.TeeUsage(base, ledger)
		pc.ledger = ledger
	}

	// Follow the call's state off its own bus. Subscribed before the loop
	// launches, so no event of the call can precede the watch.
	pc.stopWatch = m.watchPlanningState(pc)

	// COMMIT, as in Start: swap the reservation for the running call. Only a
	// Shutdown can have raced in.
	m.mu.Lock()
	delete(m.reservations, tenantID)
	committed = true
	if m.closed {
		m.mu.Unlock()
		// Never launch a loop nothing will cancel (#157), and leave no enrollment
		// behind for the watchdog to sweep forever (ADR-0061).
		pc.cancel()
		pc.stopWatch()
		pc.idle.Release()
		return PlanningCall{}, ErrManagerClosed
	}
	m.planning[tenantID] = pc
	// The running call replaces what was remembered of the Tenant's last one, and
	// every start is the moment the memory of other Tenants' calls is trimmed.
	delete(m.lastPlanning, tenantID)
	m.dropExpiredPlanningTombstonesLocked(pc.startedAt)
	pc.idle.Activate()
	snap := pc.snapshotLocked()
	go m.runPlanningLoop(runCtx, pc, cfg, spec)
	m.mu.Unlock()

	// open_to_all is in the log because it decides whose voice was processed, and
	// the audit trail (ADR-0068) records only the ids of the start request.
	m.log.Info("planning call started",
		"planning_call", pc.id, "tenant", tenantID, "campaign", campaignID, "thread", opts.ThreadID,
		"channel", channelID, "open_to_all", opts.OpenToAll)
	return snap, nil
}

// planningGMGate returns the Game Master predicate of a Planning Call pinned to
// the call's Tenant ([Deps.PlanningSpeakerForTenant]: the Tenant's own
// operator), or nil when none is wired.
func (m *Manager) planningGMGate(tenantID uuid.UUID) func(speakerID string) bool {
	gate := m.planningGM
	if gate == nil {
		return nil
	}
	return func(speakerID string) bool { return gate(tenantID, speakerID) }
}

// planningSpeakerGate returns the predicate deciding whose voice a Planning Call
// processes, or nil when a GM-only call has no predicate to ask. Open to all
// admits every attributed speaker. Otherwise it is gm, the call's own Game
// Master predicate, and nothing else: neither the Butler's per-Tenant gate of a
// Voice Session ([Deps.GMSpeakerForTenant], which admits the Platform Admins in
// every Tenant) nor the base config's deployment-wide one (any Tenant's
// operator) is a fallback, because either would hear people the call's notice
// and the Tenant's privacy text say are not heard.
func planningSpeakerGate(gm func(speakerID string) bool, openToAll bool) func(speakerID string) bool {
	if openToAll {
		return func(speakerID string) bool { return speakerID != "" }
	}
	return gm
}

// watchPlanningState advances pc's state from the events on its own bus: the
// Bot joining the channel makes a connecting call waiting, and the first thing
// said — by the Butler (its opening is a SpeakRequested) or to it (an
// AddressRouted) — makes it live. The returned func detaches the watch.
//
// It also keeps pc.openTurns, the Butler's turns that have begun and not ended,
// which is what "answering" is read from. Both events that make the call live
// begin a turn, and every such turn is ended by exactly one TurnEnded with its
// TurnID, whether it was spoken, cut, superseded or refused before it took the
// floor. Nothing here waits for audio: a FirstAudio can arrive after its turn
// ended. The watch is the bus's first subscriber (it is attached before the
// loop exists), so it sees a turn's opening event before the TurnEnded a
// reactor may publish from inside its own handling of that event.
func (m *Manager) watchPlanningState(pc *planningCall) (stop func()) {
	return pc.bus.Subscribe(func(e voiceevent.Event) {
		switch ev := e.(type) {
		case voiceevent.ConnectionStateChanged:
			// No turn spans a connection cycle: its conversation is torn down with
			// it. Forgetting them here means a turn that ever lost its TurnEnded
			// cannot leave the next cycle answering for good.
			m.planningTurns(pc, func(open map[string]struct{}) { clear(open) })
			if ev.State == voiceevent.ConnectionConnected {
				m.advancePlanning(pc, PlanningStateWaiting)
			}
		case voiceevent.SpeakRequested:
			m.advancePlanning(pc, PlanningStateLive)
			m.planningTurnBegan(pc, ev.TurnID)
		case voiceevent.AddressRouted:
			m.advancePlanning(pc, PlanningStateLive)
			m.planningTurnBegan(pc, ev.TurnID)
		case voiceevent.TurnEnded:
			m.planningTurns(pc, func(open map[string]struct{}) { delete(open, ev.TurnID) })
		}
	})
}

// planningTurnBegan records that the Butler's turn turnID has begun. A turn
// without an id is not recorded: no TurnEnded could be matched to it.
func (m *Manager) planningTurnBegan(pc *planningCall, turnID string) {
	if turnID == "" {
		return
	}
	m.planningTurns(pc, func(open map[string]struct{}) { open[turnID] = struct{}{} })
}

// planningTurns runs change on pc's open turns under Manager.mu. An ended call
// has none and keeps none. Like advancePlanning it runs on the goroutine that
// published the event, which never holds Manager.mu.
func (m *Manager) planningTurns(pc *planningCall, change func(open map[string]struct{})) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if pc.state == PlanningStateEnded {
		return
	}
	if pc.openTurns == nil {
		pc.openTurns = map[string]struct{}{}
	}
	change(pc.openTurns)
}

// planningStateRank orders the states for advancePlanning.
var planningStateRank = map[PlanningState]int{
	PlanningStateConnecting: 0,
	PlanningStateWaiting:    1,
	PlanningStateLive:       2,
	PlanningStateEnded:      3,
}

// advancePlanning moves pc to state to unless it is already there or past it: a
// reconnect republishes "connected" on a live call, and nothing leaves ended.
// It runs on the goroutine that published the event, which never holds
// Manager.mu.
func (m *Manager) advancePlanning(pc *planningCall, to PlanningState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if planningStateRank[to] > planningStateRank[pc.state] {
		pc.state = to
	}
}

// planningEnd ends a running Planning Call from inside or beside its loop with
// reason as its EndReason: the twin of [Manager.policyEnd], called by the spend
// meter, the Idle Close watchdog and the Butler's brain ([PlanningSpec.End]).
// It records the reason and cancels the run ctx; runPlanningLoop does the rest.
// The first reason recorded wins, and a call that is already over is left
// alone.
//
// Unlike the twin it needs no goroutine of its own. policyEnd has one because
// it publishes on the session's bus, into subscribers that take Manager.mu;
// this only takes Manager.mu for the two assignments and cancels a context, so
// none of its callers — which all run outside Manager.mu, the meter's callback
// and the watchdog's sweep outside their own locks too — can be held up by it.
func (m *Manager) planningEnd(pc *planningCall, reason string) {
	m.mu.Lock()
	if m.planning[pc.tenantID] != pc || pc.state == PlanningStateEnded || pc.endOverride != "" {
		m.mu.Unlock()
		return
	}
	pc.endOverride = reason
	m.mu.Unlock()
	pc.cancel()
}

// runPlanningLoop runs the call's voice loop to completion (cancel or
// self-exit), then ends the call: it flushes the usage, leaves a tombstone and
// frees the Tenant's slot. Next to [Manager.runLoop] it is short on purpose —
// there is no row to close and no transcript, highlight, appearance, journal,
// Stand-in or chunk finalizer to run, because a call produced none of them.
func (m *Manager) runPlanningLoop(ctx context.Context, pc *planningCall, cfg wirenpc.Config, spec PlanningSpec) {
	defer close(pc.done)
	defer pc.idle.Release()
	// Last-resort panic safety net for teardown/finalizers (#828): guarantees
	// the Tenant's planning slot is freed even if teardown itself panics.
	defer func() {
		if val := recover(); val != nil {
			safego.RecordPanicOnly(ctx, safego.ComponentPlanningCall, val)
			m.mu.Lock()
			if m.planning[pc.tenantID] == pc {
				delete(m.planning, pc.tenantID)
			}
			m.mu.Unlock()
		}
	}()

	stopUsageFlush := m.startPlanningUsageFlusher(ctx, pc)
	var runErr error
	safego.Call(ctx, safego.ComponentPlanningCall, func() {
		runErr = m.planningRun(ctx, cfg, spec)
	})
	stopUsageFlush()
	pc.stopWatch()

	// The loop only returns by itself when something broke: with the run ctx
	// still live there was no stop and no policy end, so the call failed, whatever
	// it returned.
	panicReason := pc.panicReason.Load()
	selfExit := panicReason == nil && ctx.Err() == nil
	if selfExit {
		m.log.Error("planning call loop exited by itself", "err", runErr, "planning_call", pc.id)
	}

	// Compute failureReason before locking m.mu so a panicking runErr.Error()
	// can never unwind while m.mu is held and deadlock the outer recover (#828).
	var selfExitReason string
	if selfExit {
		if runErr != nil {
			selfExitReason = planningFailedCode + ": " + failureReason(runErr)
		} else {
			selfExitReason = planningFailedCode + ": the voice loop exited by itself"
		}
	}

	var reason string
	func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		reason = pc.endOverride
		switch {
		case panicReason != nil:
			reason = *panicReason
		case selfExit:
			reason = selfExitReason
		case reason == "":
			// Cancelled with no reason on record: the Manager is shutting down.
			reason = PlanningEndStopped
		}
		pc.state = PlanningStateEnded
		pc.endedAt = time.Now()
		pc.endReason = reason
		// An ended call does nothing, and must not keep its brain reachable.
		pc.thinking = nil
		pc.openTurns = nil
	}()

	// The run ctx is cancelled by now, so the flush runs detached and bounded.
	m.flushPlanningUsage(context.WithoutCancel(ctx), pc, "flush usage ledger at planning call end")

	var snap PlanningCall
	func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		snap = pc.snapshotLocked()
		m.lastPlanning[pc.tenantID] = snap
		if m.planning[pc.tenantID] == pc {
			delete(m.planning, pc.tenantID)
		}
	}()

	attrs := []any{
		"planning_call", pc.id, "tenant", pc.tenantID, "campaign", pc.campaignID, "thread", pc.threadID,
		"open_to_all", pc.openToAll, "duration", snap.EndedAt.Sub(snap.StartedAt).Round(time.Second), "reason", reason,
	}
	if pc.meter != nil {
		attrs = append(attrs, "estimated_usd", pc.meter.Status().EstimatedUSD)
	}
	m.log.Info("planning call ended", attrs...)
}

// flushPlanningUsage is [Manager.flushUsage] for a Planning Call: it drains the
// call's Usage Ledger into the usage_ledger table on its own endTimeout budget,
// best-effort. A call with no ledger is a no-op.
func (m *Manager) flushPlanningUsage(base context.Context, pc *planningCall, what string) {
	if pc.ledger == nil {
		return
	}
	ctx, cancel := context.WithTimeout(base, m.endTimeout)
	defer cancel()
	if err := pc.ledger.Flush(ctx, m.usage.AddUsage); err != nil {
		m.log.Warn(what, "err", err, "planning_call", pc.id)
	}
}

// startPlanningUsageFlusher is [Manager.startUsageFlusher] for a Planning Call:
// it flushes the call's Usage Ledger every usageFlushEvery until the returned
// stop is called or ctx is cancelled, and stop waits for a flush in flight.
func (m *Manager) startPlanningUsageFlusher(ctx context.Context, pc *planningCall) (stop func()) {
	if pc.ledger == nil || m.usageFlushEvery <= 0 {
		return func() {}
	}
	quit := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer safego.Recover(ctx, safego.ComponentPlanningCall)
		t := time.NewTicker(m.usageFlushEvery)
		defer t.Stop()
		base := context.WithoutCancel(ctx)
		for {
			select {
			case <-quit:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				m.flushPlanningUsage(base, pc, "periodic planning call usage ledger flush")
			}
		}
	}()
	return func() {
		close(quit)
		<-done
	}
}

// StopPlanningCall ends tenantID's Planning Call and waits for it to be over,
// returning its final status (EndReason [PlanningEndStopped], unless a policy
// end got there first). ErrNoPlanningCall when the Tenant has none — a running
// Voice Session is not one, and is left alone. If ctx is cancelled while
// waiting it returns ctx.Err(); the call still unwinds in the background.
func (m *Manager) StopPlanningCall(ctx context.Context, tenantID uuid.UUID) (PlanningCall, error) {
	m.mu.Lock()
	pc := m.planning[tenantID]
	if pc != nil && pc.state != PlanningStateEnded && pc.endOverride == "" {
		pc.endOverride = PlanningEndStopped
	}
	m.mu.Unlock()
	if pc == nil {
		return PlanningCall{}, ErrNoPlanningCall
	}

	pc.cancel()
	select {
	case <-pc.done:
		m.mu.Lock()
		defer m.mu.Unlock()
		return pc.snapshotLocked(), nil
	case <-ctx.Done():
		return PlanningCall{}, ctx.Err()
	}
}

// PlanningCallStatus reports tenantID's Planning Call: the running one, else
// the last one if it ended less than planningTombstoneTTL ago. ok is false when
// there is neither. An older tombstone is dropped by the read that finds it.
func (m *Manager) PlanningCallStatus(tenantID uuid.UUID) (PlanningCall, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if pc := m.planning[tenantID]; pc != nil {
		return pc.snapshotLocked(), true
	}
	last, ok := m.lastPlanning[tenantID]
	if !ok {
		return PlanningCall{}, false
	}
	if planningTombstoneExpired(last, time.Now()) {
		delete(m.lastPlanning, tenantID)
		return PlanningCall{}, false
	}
	return last, true
}

// planningTombstoneExpired reports whether an ended call is too old to report.
func planningTombstoneExpired(last PlanningCall, now time.Time) bool {
	return now.Sub(last.EndedAt) >= planningTombstoneTTL
}

// dropExpiredPlanningTombstonesLocked forgets every Tenant's ended call that is
// past planningTombstoneTTL. A tombstone nobody reads again would otherwise
// stay for the life of the process. Caller holds Manager.mu.
func (m *Manager) dropExpiredPlanningTombstonesLocked(now time.Time) {
	for tenantID, last := range m.lastPlanning {
		if planningTombstoneExpired(last, now) {
			delete(m.lastPlanning, tenantID)
		}
	}
}

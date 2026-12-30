package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
)

// The -mode voice claim loop (#491, ADR-0057 (b)): a Voice Instance polls the
// voice_session_intents claim plane, claims the oldest pending intent with the
// FOR UPDATE SKIP LOCKED idiom (ADR-0049), runs it through the tenant-aware
// Manager (#488), heartbeats while live, and finishes the row on end. No
// mid-session takeover (ADR-0006/0057 (e)): a claim's heartbeat going stale is
// the OWNING worker's death — the reaper marks that row 'dead' and the Tenant
// restarts; this loop never re-claims another worker's claimed/live intent.

// intentEndTimeout bounds a detached terminal write (Finish) after the run ctx
// is cancelled, mirroring the Manager's endTimeout so a shutdown can't hang on a
// slow DB.
const intentEndTimeout = 5 * time.Second

// IntentStore is the claim-plane surface the ClaimLoop needs (#491). *storage.Store
// satisfies it; tests use a fake so the loop is exercised without Postgres.
type IntentStore interface {
	ClaimVoiceSessionIntent(ctx context.Context, instanceID string) (storage.VoiceSessionIntent, error)
	MarkVoiceSessionIntentLive(ctx context.Context, id uuid.UUID, instanceID string, voiceSessionID uuid.UUID) (storage.VoiceSessionIntent, error)
	HeartbeatVoiceSessionIntent(ctx context.Context, id uuid.UUID, instanceID string) (bool, error)
	FinishVoiceSessionIntent(ctx context.Context, id uuid.UUID, instanceID string, status storage.VoiceSessionIntentStatus, lastError string) (storage.VoiceSessionIntent, error)
	// ReleaseVoiceSessionIntent hands a claimed, never-live intent back to
	// 'pending' (S13): a claim interrupted by this worker's shutdown is not a
	// failed start, and another worker should pick it up.
	ReleaseVoiceSessionIntent(ctx context.Context, id uuid.UUID, instanceID string) error
	ReapDeadVoiceSessionIntents(ctx context.Context, expiry time.Duration) (int64, error)
	// ReconcileWorkerOrphanedVoiceSessions closes 'running' voice_sessions rows a
	// crashed worker left behind (#491): run every tick (#483 L2 — idempotent and
	// cheap) so a leftover row is closed the moment it becomes reconcilable, not
	// only at the next boot.
	ReconcileWorkerOrphanedVoiceSessions(ctx context.Context) (int64, error)
	// GetVoiceSession loads the row an intent bound — the self-exit outcome read
	// (#483 L4): a session that ended 'failed' on its own finishes its intent
	// 'failed' with the row's end_reason, not a clean-looking 'done'.
	GetVoiceSession(ctx context.Context, id uuid.UUID) (storage.VoiceSession, error)
	// The requested-control queue (#503): the HOSTING worker drains its live
	// intents' pending control rows each heartbeat tick — CLAIMING each
	// pending→executing before it runs the verb (so a transient finish failure
	// can never re-dispatch a non-idempotent say) — and finishes each with a
	// fenced terminal write; the tick sweep retires unfinished rows of terminal
	// intents and executing rows stranded past the stale cutoff.
	ListPendingVoiceSessionControls(ctx context.Context, intentID uuid.UUID) ([]storage.VoiceSessionControl, error)
	StartVoiceSessionControl(ctx context.Context, id uuid.UUID) (storage.VoiceSessionControl, error)
	FinishVoiceSessionControl(ctx context.Context, id uuid.UUID, status storage.VoiceSessionControlStatus, resultIDs []string, lastError string) (storage.VoiceSessionControl, error)
	SweepOrphanedVoiceSessionControls(ctx context.Context, executingStale time.Duration) (int64, error)
	// ScrubSettledVoiceSessionControlText blanks the text of settled control
	// rows that still hold it: the backstop of the relay's privacy rule for
	// rows the blanking terminal writes never touched (see [ClaimLoop.scrubSettledText]).
	ScrubSettledVoiceSessionControlText(ctx context.Context) (int64, error)
}

// settledTextScrubEvery is how often a worker re-runs the settled-control-text
// scrub after the one at its first tick. The scrub scans the whole control
// table (no index covers settled rows), so it must not run per tick; ten
// minutes bounds how long a row settled by a worker still on an older release
// keeps its text during a rolling upgrade.
const settledTextScrubEvery = 10 * time.Minute

// dbOpCap caps a single claim-plane DB call (#483 M1), mirroring the presence
// elector's per-op posture: a black-holed connection otherwise blocks the loop
// for the kernel TCP timeout (minutes) — the zombie window where a live session
// outlives its reaped intent.
const dbOpCap = 3 * time.Second

// dbOpTimeout is min(cadence, dbOpCap): one DB call may never eat more than its
// own tick, and never more than the 3s cap regardless of cadence.
func dbOpTimeout(cadence time.Duration) time.Duration {
	if cadence > 0 {
		return min(cadence, dbOpCap)
	}
	return dbOpCap
}

// ClaimLoopConfig carries the claim loop's three poll durations (#491), read
// from GLYPHOXA_VOICE_CLAIM_POLL / _HEARTBEAT_INTERVAL / _HEARTBEAT_EXPIRY. A
// non-positive value falls back to its default in NewClaimLoop.
type ClaimLoopConfig struct {
	// Poll is the claim-tick interval: each tick reaps stale claims then claims
	// pending intents while the Manager has capacity. Default 2s.
	Poll time.Duration
	// Heartbeat is how often a live session's goroutine stamps heartbeat_at (and
	// reads stop_requested). Default 5s. Must be well under Expiry.
	Heartbeat time.Duration
	// Expiry is how stale a heartbeat may get before the reaper marks the claim
	// dead (the owning worker is presumed crashed). Default 30s.
	Expiry time.Duration
	// DrainBeatCap bounds how long a wind-down's drain heartbeat keeps beating
	// (#509 review): past it the beats cease and the reaper reclaims the row
	// within Expiry, so a run loop wedged past ctx cancel (the only unbounded
	// step in Manager.Stop) can never pin a Tenant's voice plane forever.
	// Default 10x Expiry (300s at defaults) — far above every finalizer budget,
	// so no legitimate slow wind-down is ever cut off.
	DrainBeatCap time.Duration
}

// ClaimLoop drives the -mode voice worker's DB-driven session assignment (#491).
type ClaimLoop struct {
	store      IntentStore
	mgr        *Manager
	instanceID string
	log        *slog.Logger
	cfg        ClaimLoopConfig

	// now is the clock the per-tick control-drain budget and the settled-text
	// scrub cadence read; time.Now in production, a deterministic stub in tests
	// (#503 FIX2).
	now func() time.Time

	// lastTextScrub is when the settled-control-text scrub last ran (zero =
	// never: the first tick runs it). Only tick reads and writes it, and ticks
	// never overlap.
	lastTextScrub time.Time

	// The planning side of the loop (claimloop_planning.go), all set by
	// SetPlanning. planning is nil on a loop that was given no planning store,
	// and such a loop issues no planning query.
	planning        PlanningClaimStore
	planningMetrics PlanningClaimMetrics
	// planningMirror is how often a hosted call's row is beaten and its state
	// mirrored. planningFenceAfter is how long a host may go without a
	// successful beat before it stops its call itself.
	planningMirror, planningFenceAfter time.Duration
	// planningAdmission bounds the admission reads of a claimed call's start.
	planningAdmission time.Duration
	// lastPlanningPurge is when settled planning rows were last purged (zero =
	// never: the first tick runs it). Only tick reads and writes it.
	lastPlanningPurge time.Time

	wg sync.WaitGroup // tracks live per-session goroutines for the graceful drain
}

// NewClaimLoop builds a claim loop over the intent store and the tenant-aware
// Manager. instanceID is this Voice Instance's identity (hostname-uuid8, minted
// per boot in cmd/glyphoxa) — the fence for its heartbeat/finish writes. A
// non-positive config duration takes its default.
func NewClaimLoop(store IntentStore, mgr *Manager, instanceID string, log *slog.Logger, cfg ClaimLoopConfig) *ClaimLoop {
	if log == nil {
		log = slog.Default()
	}
	if cfg.Poll <= 0 {
		cfg.Poll = 2 * time.Second
	}
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = 5 * time.Second
	}
	if cfg.Expiry <= 0 {
		cfg.Expiry = 30 * time.Second
	}
	if cfg.DrainBeatCap <= 0 {
		cfg.DrainBeatCap = 10 * cfg.Expiry
	}
	return &ClaimLoop{store: store, mgr: mgr, instanceID: instanceID, log: log, cfg: cfg, now: time.Now}
}

// Run polls the claim plane until ctx is cancelled, then drains: SIGTERM stops
// claiming and waits for every live session's goroutine to end its session
// cleanly and finish its row within the drain window (AC5). Each tick reaps stale
// claims then claims-and-starts while the Manager has capacity.
func (l *ClaimLoop) Run(ctx context.Context) {
	ticker := time.NewTicker(l.cfg.Poll)
	defer ticker.Stop()
	// One immediate tick so a pending intent written just before boot is claimed
	// without waiting a full poll interval.
	l.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			// Stop claiming; the per-session goroutines observe the same ctx and each
			// ends its session cleanly + finishes its row. Wait for them (the drain).
			l.wg.Wait()
			return
		case <-ticker.C:
			l.tick(ctx)
		}
	}
}

// tick reaps stale claims, then claims and starts pending intents while the
// Manager has a free slot (#491). Capacity is checked BEFORE each claim so the
// loop never claims work it cannot run. A loop with a planning store
// (SetPlanning) then sweeps the planning rows and does the same for the
// offered calls.
func (l *ClaimLoop) tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	// Every claim-plane call below is bounded by a per-op timeout (#483 M1,
	// min(Poll, 3s)) so a black-holed connection can never pin the tick — the
	// heartbeat goroutines are independent, but a pinned tick would stop reaping
	// and claiming for the whole worker.
	reapCtx, cancelReap := context.WithTimeout(ctx, dbOpTimeout(l.cfg.Poll))
	n, err := l.store.ReapDeadVoiceSessionIntents(reapCtx, l.cfg.Expiry)
	cancelReap()
	if err != nil {
		l.log.Warn("claim loop: reap dead intents", "err", err)
	} else if n > 0 {
		l.log.Warn("claim loop: reaped dead voice session intents (worker heartbeats expired)", "count", n)
	}
	// Close 'running' voice_sessions rows behind a now-terminal intent EVERY tick
	// (#483 L2; idempotent and cheap): gating this on a reap left a row stranded
	// when its intent finished 'done'/'failed' normally but the Manager's own
	// CloseVoiceSession write failed — no reap would ever fire for that Tenant, so
	// only a worker boot would have repaired it.
	recCtx, cancelRec := context.WithTimeout(ctx, dbOpTimeout(l.cfg.Poll))
	if rn, err := l.store.ReconcileWorkerOrphanedVoiceSessions(recCtx); err != nil {
		l.log.Warn("claim loop: reconcile orphaned sessions", "err", err)
	} else if rn > 0 {
		l.log.Warn("claim loop: closed orphaned voice sessions behind terminal intents", "count", rn)
	}
	cancelRec()

	// Retire pending controls whose intent is already terminal (#503): controls
	// are never dispatched during a wind-down (dispatch is gated on live in the
	// heartbeat branch), so a stopping session's stragglers die here instead of
	// sitting pending forever.
	swCtx, cancelSw := context.WithTimeout(ctx, dbOpTimeout(l.cfg.Poll))
	// An 'executing' row stranded past Expiry (a finish-write blip with the
	// requester gone) is retired here: one execute is capped well under Expiry
	// (controlExecTimeout 5s vs the 30s default), so past Expiry it is definitively
	// stranded, not merely slow.
	if sn, err := l.store.SweepOrphanedVoiceSessionControls(swCtx, l.cfg.Expiry); err != nil {
		l.log.Warn("claim loop: sweep orphaned controls", "err", err)
	} else if sn > 0 {
		l.log.Warn("claim loop: failed orphaned voice session controls behind terminal intents", "count", sn)
	}
	cancelSw()

	l.scrubSettledText(ctx)

	// Voice Sessions are claimed before Planning Calls: when both wait for the
	// last free slot, the session gets it.
	l.claimSessions(ctx)
	l.tickPlanning(ctx)
}

// claimSessions claims and starts pending Voice Session Intents while the
// Manager has a free slot.
func (l *ClaimLoop) claimSessions(ctx context.Context) {
	// Stop claiming once shutdown begins: a claim made now could only be
	// released straight back (startClaimed), and claimed again.
	for ctx.Err() == nil && l.mgr.HasCapacity() {
		claimCtx, cancelClaim := context.WithTimeout(ctx, dbOpTimeout(l.cfg.Poll))
		intent, err := l.store.ClaimVoiceSessionIntent(claimCtx, l.instanceID)
		cancelClaim()
		if errors.Is(err, storage.ErrNotFound) {
			return // nothing pending to claim this tick
		}
		if err != nil {
			l.log.Warn("claim loop: claim intent", "err", err)
			return
		}
		l.startClaimed(ctx, intent)
	}
}

// scrubSettledText blanks the text of settled control rows that still hold it,
// on the first tick and then every settledTextScrubEvery. The relay's terminal
// writes blank say_text themselves (storage/voicecontrol.go PRIVACY), so on a
// fleet that is fully on this release the scrub finds nothing. It exists for
// the rows those writes never touched: every row settled before the rule, which
// the first upgraded worker blanks at boot, and a row an older worker settles
// while a rolling upgrade is still under way.
//
// A failed scrub waits for the next interval like a successful one: retrying a
// whole-table scan on every tick would hammer a struggling database. Only the
// count is logged, never the text.
func (l *ClaimLoop) scrubSettledText(ctx context.Context) {
	now := l.now()
	if !l.lastTextScrub.IsZero() && now.Sub(l.lastTextScrub) < settledTextScrubEvery {
		return
	}
	l.lastTextScrub = now
	scrubCtx, cancel := context.WithTimeout(ctx, dbOpTimeout(l.cfg.Poll))
	defer cancel()
	n, err := l.store.ScrubSettledVoiceSessionControlText(scrubCtx)
	if err != nil {
		l.log.Warn("claim loop: scrub settled control text", "err", err)
		return
	}
	if n > 0 {
		l.log.Info("claim loop: blanked the text of settled voice session controls", "count", n)
	}
}

// startClaimed drives a freshly-claimed intent to live: Manager.Start, MarkLive,
// then spawn the per-session heartbeat goroutine. A Start refusal finishes the
// intent 'failed' with the reason (so it is never stranded 'claimed'); a MarkLive
// that finds no row (the reaper already marked it dead) stops the session it just
// started (ADR-0006 — no running a session the plane believes dead).
//
// Only a Voice Session Intent is started here. A row of any other kind is
// finished 'failed' and never reaches Manager.Start, which would run it as a
// Voice Session with a Transcript: a Planning Call (ADR-0074) must never
// become one. The session claim does not return such a row (it filters on the
// kind, and a planning row is never 'pending'); this check is the worker's own
// refusal, independent of the query (ADR-0057). A row from before the kind
// column reads as "".
func (l *ClaimLoop) startClaimed(ctx context.Context, intent storage.VoiceSessionIntent) {
	if intent.Kind != "" && intent.Kind != storage.VoiceIntentKindSession {
		l.log.Error("claim loop: claimed an intent of a kind that is no Voice Session; refusing it",
			"intent", intent.ID, "kind", intent.Kind, "tenant", intent.TenantID)
		l.finish(intent.ID, storage.VoiceIntentFailed, unknownIntentKind(intent.Kind))
		return
	}
	vs, err := l.mgr.Start(ctx, intent.TenantID, intent.CampaignID, intent.VoiceChannelID)
	if err != nil && (ctx.Err() != nil || errors.Is(err, ErrManagerClosed)) {
		// Shutdown landed between the claim and the start (S13): the start never
		// had a chance, so the intent goes back to 'pending' for another worker
		// instead of telling the GM it failed.
		l.release(intent, err)
		return
	}
	if err != nil {
		// ErrSessionLimit should not occur (tick gates on HasCapacity), but finishing
		// 'failed' rather than leaving the row 'claimed' guarantees no strand either
		// way. ErrSessionActive means the Tenant is somehow already live in THIS
		// worker — also a failed duplicate. The refusal is recorded WITH its typed
		// fail code (#483 M4) so the web tier's IntentControl re-maps it to the same
		// sentinel — and the RPC to the same actionable connect code — the -mode all
		// path produces, instead of flattening it to CodeInternal.
		l.log.Warn("claim loop: manager start refused claimed intent", "intent", intent.ID, "err", err)
		l.finish(intent.ID, storage.VoiceIntentFailed, EncodeStartFailure(err))
		return
	}

	mlCtx, cancelML := context.WithTimeout(ctx, dbOpTimeout(l.cfg.Poll))
	live, err := l.store.MarkVoiceSessionIntentLive(mlCtx, intent.ID, l.instanceID, vs.ID)
	cancelML()
	if err != nil {
		// Stop the just-started session either way. NotFound means the row was
		// already reaped dead (a superseded claim) — the row is terminal, so no
		// finish. Any OTHER error (a DB blip, or a SIGTERM cancelling ctx between
		// Claim and MarkLive) left the row 'claimed' with no heartbeat goroutine, so
		// finish it 'failed' on a detached ctx (mirroring the Start-refusal path) —
		// otherwise it lingers 'claimed' until the reaper marks it the wrong state
		// (review item 5, AC5's claimed-not-yet-live SIGTERM case). The Stop blocks
		// through the finalizers with the row still 'claimed' and heartbeat_at from
		// claim time, so drain-beat it like endSession (#509 review; the store's
		// heartbeat fence accepts 'claimed') — un-heartbeated, a slow wind-down
		// crosses Expiry and the reaper records the TRUE failure below as a worker
		// death. On the NotFound arm the first beat NotFounds too and stops itself.
		stopBeat := l.startDrainHeartbeat(intent.ID)
		if _, serr := l.mgr.Stop(l.detached(), intent.TenantID); serr != nil && !errors.Is(serr, ErrNoActiveSession) {
			l.log.Warn("claim loop: stop after failed mark-live", "intent", intent.ID, "err", serr)
		}
		stopBeat()
		if errors.Is(err, storage.ErrNotFound) {
			l.log.Warn("claim loop: claim superseded before live (reaped); stopped the started session",
				"intent", intent.ID)
			return
		}
		l.log.Warn("claim loop: mark intent live; finishing failed", "intent", intent.ID, "err", err)
		l.finish(intent.ID, storage.VoiceIntentFailed, "mark-live failed: "+err.Error())
		return
	}

	l.wg.Go(func() { l.runSession(ctx, live) })
}

// unknownIntentKindCode is the fail code of a claimed row whose kind the
// claiming side of the loop does not run. No binary decodes it to a sentinel:
// the web tier reports it as the plain failure it is.
const unknownIntentKindCode = "unknown_intent_kind"

// unknownIntentKind renders the last_error of such a row.
func unknownIntentKind(kind storage.VoiceIntentKind) string {
	return fmt.Sprintf("%s%s: this voice worker does not run an intent of kind %q here", failCodePrefix, unknownIntentKindCode, kind)
}

// release hands a claimed intent whose start was cut short by shutdown back to
// 'pending', on a detached ctx (the run ctx is already cancelled). When the
// release cannot apply — the GM asked to stop meanwhile, or the row moved on —
// the intent is finished 'failed' with the cause as before, so it is never
// stranded 'claimed'.
func (l *ClaimLoop) release(intent storage.VoiceSessionIntent, cause error) {
	ctx, cancel := context.WithTimeout(l.detached(), dbOpTimeout(l.cfg.Poll))
	err := l.store.ReleaseVoiceSessionIntent(ctx, intent.ID, l.instanceID)
	cancel()
	if err == nil {
		l.log.Info("claim loop: shutting down before the claimed session started; released it for another worker",
			"intent", intent.ID, "cause", cause)
		return
	}
	l.log.Warn("claim loop: release interrupted claim; finishing failed", "intent", intent.ID, "err", err, "cause", cause)
	l.finish(intent.ID, storage.VoiceIntentFailed, EncodeStartFailure(cause))
}

// runSession owns a live intent's heartbeat lifecycle (#491): each Heartbeat tick
// it stamps the row and reads stop_requested, and detects the session ending on
// its own. It exits — finishing the intent — on a requested stop, a superseded
// claim (reaped: kill the local session, the row is already terminal), the loop
// self-exiting, or ctx cancellation (graceful shutdown).
func (l *ClaimLoop) runSession(ctx context.Context, intent storage.VoiceSessionIntent) {
	tenant := intent.TenantID
	defer func() {
		if val := recover(); val != nil {
			pctx := safego.WithScope(context.Background(), safego.Scope{
				Logger:     l.log,
				CountPanic: safego.CounterFrom(l.planningMetrics),
				Attrs: []slog.Attr{
					slog.String("intent", intent.ID.String()),
					slog.String("tenant", tenant.String()),
				},
			})
			safego.HandlePanic(pctx, safego.ComponentSession, val)
			if _, serr := l.mgr.Stop(l.detached(), tenant); serr != nil && !errors.Is(serr, ErrNoActiveSession) {
				l.log.Warn("claim loop: stop session after panic", "intent", intent.ID, "err", serr)
			}
			l.finish(intent.ID, storage.VoiceIntentFailed, fmt.Sprintf("panic (session): %v", val))
		}
	}()
	ticker := time.NewTicker(l.cfg.Heartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// Graceful shutdown (SIGTERM): end the session cleanly and finish the row
			// on a detached ctx (the run ctx is already cancelled).
			l.endSession(tenant, intent)
			return
		case <-ticker.C:
			_, live, _ := l.mgr.Active(ctx, tenant)
			// A self-exited session (Active false) that has ALSO cleared the Manager's
			// end window (Finalizing false) is fully wound down: finish the intent with
			// the session's own outcome (#483 L3/L4). Between as.ended (Active false)
			// and the active-entry clear, Manager.Start still collides ErrSessionActive,
			// so finishing here would let an instant Tenant restart misreport 'failed' —
			// hence the Finalizing gate.
			if !live && !l.mgr.Finalizing(tenant) {
				l.finishSelfExit(intent)
				return
			}
			// Otherwise the session is still live OR self-exited but still inside the
			// Manager's end window (finalizers + CloseVoiceSession running). EITHER WAY
			// keep heartbeating (#506 re-review of the #483 L3 fix): a finalizing session
			// is winding DOWN, not dead. The first cut `continue`d straight past the
			// heartbeat during that window, so a slow finalize (up to the endTimeout
			// budgets, several seconds) went unheartbeated — one transient heartbeat
			// error before it plus that gap could cross Expiry and let ANOTHER worker's
			// reaper mark a CLEAN self-exit 'dead' (finishSelfExit then NotFounds,
			// swallowed). Stamping the heartbeat keeps the plane's claim fresh until the
			// entry actually clears, when the branch above finishes it.
			hbCtx, cancelHB := context.WithTimeout(ctx, dbOpTimeout(l.cfg.Heartbeat))
			stop, err := l.store.HeartbeatVoiceSessionIntent(hbCtx, intent.ID, l.instanceID)
			cancelHB()
			if errors.Is(err, storage.ErrNotFound) {
				// Superseded — the reaper marked this claim dead (this worker was judged
				// stale). Kill the local session if one is still running; a finalizing
				// session already ended, so Stop is a no-op. The row is terminal either
				// way, so no finish (ADR-0006: never keep running a session the plane
				// calls dead).
				l.log.Warn("claim loop: heartbeat superseded (claim reaped dead); stopping local session",
					"intent", intent.ID)
				if _, serr := l.mgr.Stop(l.detached(), tenant); serr != nil && !errors.Is(serr, ErrNoActiveSession) {
					l.log.Warn("claim loop: stop after superseded heartbeat", "intent", intent.ID, "err", serr)
				}
				return
			}
			if err != nil {
				l.log.Warn("claim loop: heartbeat", "intent", intent.ID, "err", err)
				continue // a transient DB hiccup: retry next tick, don't kill a live session
			}
			// A stop_requested only winds down a LIVE session; a self-exited one is
			// already ending, so let the finalize complete and the finish-branch above
			// carry its outcome (an endSession here would be a redundant Stop and would
			// mislabel a failed self-exit 'done').
			if stop && live {
				l.endSession(tenant, intent)
				return
			}
			if live {
				l.dispatchControls(ctx, intent) // #503 — the ONLY #503 line in runSession
			}
		}
	}
}

// dispatchControls drains the intent's pending control rows (#503) in
// (created_at, id) order and executes each against the LOCAL Manager — this
// worker HOSTS the session, so the dispatch never moves it (ADR-0006/0057 (e)).
// Each execute and each terminal write is bounded by a dbOpTimeout-style cap so
// a hung roster read can never starve the heartbeat this runs after (the
// heartbeat ALWAYS lands first in the tick). A fenced Finish that NotFounds
// (the requester's budget cancel, or the sweep, won the race) is swallowed —
// the row is already settled and the requester was answered honestly.
func (l *ClaimLoop) dispatchControls(ctx context.Context, intent storage.VoiceSessionIntent) {
	listCtx, cancelList := context.WithTimeout(ctx, dbOpTimeout(l.cfg.Heartbeat))
	pending, err := l.store.ListPendingVoiceSessionControls(listCtx, intent.ID)
	cancelList()
	if err != nil {
		l.log.Warn("claim loop: list pending controls", "intent", intent.ID, "err", err)
		return
	}
	// Aggregate per-tick budget (#503 FIX2): each control's execute is capped
	// (controlExecTimeout), but N slow controls on one tick could still add up to a
	// heartbeat gap past Expiry and get a HEALTHY session reaped. Stop draining once
	// the batch has spent the heartbeat interval; the leftovers ride the next tick.
	// At least one control always runs, so the queue cannot stall.
	start := l.now()
	for i, c := range pending {
		if ctx.Err() != nil {
			return
		}
		if i > 0 && l.now().Sub(start) >= l.cfg.Heartbeat {
			return // budget spent; remaining controls next tick
		}
		// Fence a pending→executing CLAIM before running the verb (#503 FIX1): a row
		// another tick/requester already took (ErrNotFound) is skipped, and once
		// executing it can never be re-listed, so a transient finish failure below
		// cannot re-dispatch a non-idempotent say.
		claimCtx, cancelClaim := context.WithTimeout(ctx, dbOpCap)
		claimed, cerr := l.store.StartVoiceSessionControl(claimCtx, c.ID)
		cancelClaim()
		if errors.Is(cerr, storage.ErrNotFound) {
			continue
		}
		if cerr != nil {
			l.log.Warn("claim loop: claim control for dispatch", "control", c.ID, "err", cerr)
			continue
		}

		resultIDs, execErr := l.executeControl(ctx, intent.TenantID, claimed)
		status, lastError := storage.VoiceControlDone, ""
		if execErr != nil {
			status, lastError = storage.VoiceControlFailed, EncodeControlFailure(execErr)
		}
		finCtx, cancelFin := context.WithTimeout(ctx, dbOpCap)
		_, ferr := l.store.FinishVoiceSessionControl(finCtx, claimed.ID, status, resultIDs, lastError)
		cancelFin()
		if ferr != nil && !errors.Is(ferr, storage.ErrNotFound) {
			// The verb already ran; the terminal write blipped. The row stays
			// 'executing' (never re-dispatched) and the sweep retires it past the
			// stale cutoff — a bounded strand, never a double say (#503 FIX1).
			l.log.Warn("claim loop: finish control", "control", claimed.ID, "err", ferr)
		}
	}
}

// controlExecTimeout caps ONE control's Manager execute (a roster read plus an
// in-process write/publish) so a black-holed store call cannot pin the
// heartbeat goroutine (#503; mirrors dbOpCap's posture).
const controlExecTimeout = 5 * time.Second

// recordStopExecTimeout gives record_stop extra headroom (10s, below the
// default 15s ControlBudget and 30s Expiry) so final Ogg/Opus chunk encoding
// and persistence always complete cleanly inside the control call (ADR-0081).
const recordStopExecTimeout = 10 * time.Second

// executeControl runs one control verb against the local Manager.
func (l *ClaimLoop) executeControl(ctx context.Context, tenantID uuid.UUID, c storage.VoiceSessionControl) ([]string, error) {
	timeout := controlExecTimeout
	if c.Kind == storage.VoiceControlRecordStop {
		timeout = recordStopExecTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	switch c.Kind {
	case storage.VoiceControlMuteAgent:
		return l.mgr.SetAgentMute(execCtx, tenantID, c.AgentID, c.Muted)
	case storage.VoiceControlMuteAll:
		return l.mgr.SetAllMute(execCtx, tenantID, c.Muted)
	case storage.VoiceControlSay:
		return nil, l.mgr.SayAs(execCtx, tenantID, c.AgentID, c.SayText)
	case storage.VoiceControlButlerSay:
		return nil, l.mgr.SpeakAsButler(execCtx, tenantID, c.SayText)
	case storage.VoiceControlDirect:
		return nil, l.mgr.DirectAs(execCtx, tenantID, c.AgentID, c.SayText, c.DirectTurns)
	case storage.VoiceControlStandIn:
		// AgentID carries the Character id and Muted the wanted state. The execute
		// budget covers the checks and the notice; the writes after the notice run
		// detached from it (ADR-0066).
		return l.mgr.SetStandIn(execCtx, tenantID, c.AgentID, c.Muted)
	case storage.VoiceControlScene:
		// AgentID carries the Scene id ('' ends the Scene); the worker loads the
		// Scene itself and returns the off-scene ids (ADR-0072).
		st, err := l.mgr.SetScene(execCtx, tenantID, c.AgentID)
		return st.OffAgentIDs, err
	case storage.VoiceControlClip:
		// DirectTurns carries the requested clip duration in seconds (#694).
		res, err := l.mgr.ClipHighlight(execCtx, tenantID, c.DirectTurns)
		if err != nil {
			return nil, err
		}
		return []string{strconv.Itoa(res.Seconds)}, nil
	case storage.VoiceControlRecordStart:
		rec, err := l.mgr.StartRecording(execCtx, tenantID)
		if err != nil {
			return nil, err
		}
		return []string{rec.ID.String()}, nil
	case storage.VoiceControlRecordStop:
		rec, err := l.mgr.StopRecording(execCtx, tenantID)
		if err != nil {
			return nil, err
		}
		return []string{rec.ID.String()}, nil
	default:
		// A future verb this binary does not know: fail it honestly rather than
		// leave it pending forever (the requester surfaces the message verbatim).
		return nil, fmt.Errorf("unknown control kind %q", c.Kind)
	}
}

// finishSelfExit finishes an intent whose session ended on its own: the Manager
// already wrote the terminal voice_sessions row, so carry ITS outcome onto the
// intent (#483 L4) — a row closed 'failed' (a loop fault) finishes the intent
// 'failed' with the recorded end_reason instead of a clean-looking 'done' with an
// empty last_error, so the durable history never misreports a fault as a clean
// stop. A failed outcome read logs and degrades to 'done' (the pre-#483 record).
func (l *ClaimLoop) finishSelfExit(intent storage.VoiceSessionIntent) {
	status, lastError := storage.VoiceIntentDone, ""
	if intent.VoiceSessionID.Valid {
		ctx, cancel := context.WithTimeout(context.Background(), intentEndTimeout)
		vs, err := l.store.GetVoiceSession(ctx, intent.VoiceSessionID.UUID)
		cancel()
		switch {
		case err != nil:
			l.log.Warn("claim loop: read session outcome for self-exited intent", "intent", intent.ID, "err", err)
		case vs.Status == storage.VoiceSessionFailed:
			status = storage.VoiceIntentFailed
			if vs.EndReason != nil {
				lastError = *vs.EndReason
			}
		case vs.EndReason != nil:
			// A POLICY stop — a hard spend cap, an exhausted allowance, an Idle Close
			// (ADR-0046, ADR-0055, ADR-0061). The row is 'ended', not 'failed', because
			// the session did exactly what it was configured to do (ADR-0043), so the
			// intent stays VoiceIntentDone — but the reason must still reach the claim
			// plane. Without this the only durable record of an auto-close lives on the
			// voice_sessions row, and an operator reading voice_session_intents sees a
			// policy stop as indistinguishable from a GM pressing End.
			lastError = *vs.EndReason
		}
	}
	l.finish(intent.ID, status, lastError)
}

// endSession stops the Manager's session for the tenant (blocking until its loop
// ends and the voice_sessions row lands) and finishes the intent, both on a
// detached ctx so a cancelled run ctx cannot abort the clean wind-down. While
// Stop blocks — finalizers + CloseVoiceSession can take several seconds — a
// drain heartbeat keeps the claim fresh (#505): winding down is ALIVE, and
// without it a clean drain inside the budget could cross Expiry unheartbeated
// and be reaped 'dead' mid-drain. Beats end BEFORE the finish (stopBeat waits
// out the goroutine), so no beat is ever ordered after the terminal write.
//
// The OUTCOME is read from the voice_sessions row (finishSelfExit), never
// assumed: Stop has just waited for the terminal row to land, so a GM/SIGTERM
// stop of a live session still finishes 'done' with no error, while a SIGTERM
// that lands on a session already failing its self-exit carries that failure
// instead of mislabelling it 'done' with an empty last_error.
func (l *ClaimLoop) endSession(tenant uuid.UUID, intent storage.VoiceSessionIntent) {
	stopBeat := l.startDrainHeartbeat(intent.ID)
	if _, err := l.mgr.Stop(l.detached(), tenant); err != nil && !errors.Is(err, ErrNoActiveSession) {
		l.log.Warn("claim loop: stop session", "intent", intent.ID, "err", err)
	}
	stopBeat()
	l.finishSelfExit(intent)
}

// startDrainHeartbeat keeps the intent's heartbeat fresh while a wind-down
// blocks in Manager.Stop (#505: endSession; #509 review: the mark-live-failure
// stop, where the row is still 'claimed'): it beats every cfg.Heartbeat on
// detached bounded ctxs (the run ctx may already be cancelled — SIGTERM — and
// one beat may never eat more than dbOpTimeout(Heartbeat)). ErrNotFound means
// the claim was reaped anyway (a multi-beat DB outage crossed Expiry): log and
// stop beating — the wind-down itself continues, and this goroutine NEVER calls
// mgr.Stop (the session is already stopping; ADR-0006: superseded-mid-drain
// means stop stamping and let the wind-down finish, never re-claim).
// stop_requested is ignored — the session is already ending. Beats also cease
// after cfg.DrainBeatCap (#509 review residual 2): a run loop wedged past ctx
// cancel is the ONLY unbounded step in Manager.Stop, and uncapped beats would
// keep its intent 'live' forever — pinning the Tenant's voice plane, which
// pre-#505 the reaper freed within Expiry. Past the cap the heartbeat goes
// stale and the reaper reclaims. The returned func cancels the goroutine and
// waits for it to exit.
func (l *ClaimLoop) startDrainHeartbeat(intentID uuid.UUID) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer safego.Recover(safego.WithScope(context.Background(), safego.Scope{
			Logger:     l.log,
			CountPanic: safego.CounterFrom(l.planningMetrics),
			Attrs:      []slog.Attr{slog.String("intent", intentID.String())},
		}), safego.ComponentSession)
		ticker := time.NewTicker(l.cfg.Heartbeat)
		defer ticker.Stop()
		capTimer := time.NewTimer(l.cfg.DrainBeatCap)
		defer capTimer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-capTimer.C:
				l.log.Warn("claim loop: drain heartbeat cap reached (wind-down wedged?); ceasing beats so the reaper can reclaim",
					"intent", intentID, "cap", l.cfg.DrainBeatCap)
				return
			case <-ticker.C:
				hbCtx, cancelHB := context.WithTimeout(context.Background(), dbOpTimeout(l.cfg.Heartbeat))
				_, err := l.store.HeartbeatVoiceSessionIntent(hbCtx, intentID, l.instanceID)
				cancelHB()
				if errors.Is(err, storage.ErrNotFound) {
					l.log.Warn("claim loop: drain heartbeat superseded (claim reaped); letting wind-down finish",
						"intent", intentID)
					return
				}
				if err != nil {
					l.log.Warn("claim loop: drain heartbeat", "intent", intentID, "err", err)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// finish writes the intent's terminal state on a detached, bounded ctx. A
// superseded write (the reaper won the race) is expected and swallowed.
func (l *ClaimLoop) finish(intentID uuid.UUID, status storage.VoiceSessionIntentStatus, lastError string) {
	ctx, cancel := context.WithTimeout(context.Background(), intentEndTimeout)
	defer cancel()
	if _, err := l.store.FinishVoiceSessionIntent(ctx, intentID, l.instanceID, status, lastError); err != nil && !errors.Is(err, storage.ErrNotFound) {
		l.log.Warn("claim loop: finish intent", "intent", intentID, "status", status, "err", err)
	}
}

// detached returns a background context for the clean wind-down (Manager.Stop)
// that a cancelled run ctx must not abort — Stop blocks until the loop ends and
// the voice_sessions row lands, itself bounded by the Manager's endTimeout
// budget, so no timeout is needed here (mirrors the Manager's WithoutCancel
// end-write posture).
func (l *ClaimLoop) detached() context.Context {
	return context.Background()
}

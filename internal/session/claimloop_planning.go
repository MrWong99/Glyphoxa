package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
)

// The planning side of the claim loop (ADR-0074, ADR-0057): a Voice Instance
// claims the Planning Call offers the web tier wrote, hosts each call on its
// Manager, beats and mirrors the call's row while it runs and finishes the row
// when the call is over.
//
// A planning row is 'claimed' for as long as the call runs and is the Tenant's
// voice presence for that time. It never moves backwards: a claim this worker
// cannot run is finished, not released. The hosting worker is the only one
// that ends the call, and it does so whenever it can no longer hold the row:
// when the row is gone or reaped (the next beat finds nothing), and by itself
// when its beats have failed for planningFenceAfter, which is before any
// reaper may give the Tenant's presence away.

// planningMirrorEvery is how often the hosting worker beats a call's row and
// mirrors the call's state into it. It is fixed, not the session heartbeat
// interval: the web tier judges a call by the age of this beat, so it must not
// depend on a setting that can differ between pods.
const planningMirrorEvery = time.Second

// planningAdmissionTimeout bounds the admission reads of one claimed call
// (deployment config, spend caps, plan allowance). The start runs inside the
// tick, so a read on a black-holed connection must not hold up every other
// claim of this worker.
const planningAdmissionTimeout = 10 * time.Second

// planningSettledRetention is how long a finished planning row is kept. The
// web tier reports an ended call for ten minutes; the rest is for the
// operator reading the table.
const planningSettledRetention = 24 * time.Hour

// planningEndNoStatus is the end reason of a call the Manager remembers
// nothing of when its goroutine comes to finish the row.
const planningEndNoStatus = planningFailedCode + ": the call ended without a status"

// planningEndNotReported is the end reason of a call this worker stopped
// because the mark that reports it started returned an error. The mark may
// have landed all the same, and then the web tier shows this reason to the
// Game Master, so it says nothing of the storage error behind it.
const planningEndNotReported = planningFailedCode + ": the call could not be reported started"

// The outcomes counted on [PlanningClaimMetrics].
const (
	planningOutcomeStarted    = "started"
	planningOutcomeRefused    = "refused"
	planningOutcomeAborted    = "aborted"
	planningOutcomeStopped    = "stopped"
	planningOutcomeEnded      = "ended"
	planningOutcomeFailed     = "failed"
	planningOutcomeSuperseded = "superseded"
	planningOutcomeFenced     = "fenced"
	planningOutcomeExpired    = "expired"
)

// PlanningClaimStore is the claim-plane surface the planning side of the
// ClaimLoop needs beside [IntentStore] (whose drain heartbeat, finish and
// reaper serve planning rows as they are). *storage.Store satisfies it; tests
// use a fake.
type PlanningClaimStore interface {
	ClaimPlanningCallIntent(ctx context.Context, instanceID string) (storage.VoiceSessionIntent, error)
	MarkPlanningCallStarted(ctx context.Context, id uuid.UUID, instanceID, channelID, state string) (storage.VoiceSessionIntent, error)
	BeatPlanningCallIntent(ctx context.Context, id uuid.UUID, instanceID, state, activity string) (stopRequested bool, err error)
	ExpirePlanningCallOffers(ctx context.Context, tenantID uuid.NullUUID, lastError string) (int64, error)
	PurgeSettledPlanningCallIntents(ctx context.Context, tenantID uuid.NullUUID, olderThan time.Duration) (int64, error)
}

// noPlanningClaimMetrics is the PlanningClaimMetrics of a loop that was given
// none.
type noPlanningClaimMetrics struct{}

func (noPlanningClaimMetrics) PlanningCallIntent(string) {}

// SetPlanning gives the loop the planning side of the claim plane: through
// store it sweeps (expires the offers nobody claimed, purges settled rows)
// and, over a Manager that can run a Planning Call, claims and hosts the
// offered calls, counting their outcomes on metrics (nil counts nothing).
// Called once at boot, before Run. A loop it was never called on, or one given
// a nil store, issues no planning query at all.
//
// It also fixes the two cadences of a hosted call: the row is beaten every
// planningMirrorEvery, and a worker that has not landed a beat for two thirds
// of the heartbeat expiry stops its call. A reaper may only act at the full
// expiry, so the host has left before its row can be given away.
func (l *ClaimLoop) SetPlanning(store PlanningClaimStore, metrics PlanningClaimMetrics) {
	if metrics == nil {
		metrics = noPlanningClaimMetrics{}
	}
	l.planning = store
	l.planningMetrics = metrics
	l.planningMirror = planningMirrorEvery
	l.planningFenceAfter = l.cfg.Expiry * 2 / 3
	l.planningAdmission = planningAdmissionTimeout
	// Zero: the first tick runs the purge of settled planning rows.
	l.lastPlanningPurge = time.Time{}
}

// tickPlanning is the planning part of a tick: it expires the offers nobody
// claimed in time, purges old settled rows on a slow cadence, and claims and
// starts offered calls while the Manager has a free slot. It does nothing on a
// loop without a planning store.
//
// The sweep needs the store only, so it also runs over a Manager that cannot
// run a call (this worker's plane is switched off): the retention of settled
// rows must not depend on a worker that hosts calls being up. Such a worker
// claims nothing.
//
// It runs after the session claims, and a running call is counted by
// HasCapacity like a Voice Session, so a call takes one slot of this worker.
func (l *ClaimLoop) tickPlanning(ctx context.Context) {
	if l.planning == nil || ctx.Err() != nil {
		return
	}

	// An offer past its time to live was claimed by nobody: no worker had a
	// free slot, or none that hosts calls is running. Any worker's tick marks
	// it failed with the code the web tier turns into "try again".
	expCtx, cancelExp := context.WithTimeout(ctx, dbOpTimeout(l.cfg.Poll))
	n, err := l.planning.ExpirePlanningCallOffers(expCtx, uuid.NullUUID{}, EncodeStartFailure(ErrIntentPending))
	cancelExp()
	if err != nil {
		l.log.Warn("claim loop: expire planning call offers", "err", err)
	} else if n > 0 {
		l.log.Info("claim loop: planning call offers expired unclaimed", "count", n)
		for range n {
			l.planningMetrics.PlanningCallIntent(planningOutcomeExpired)
		}
	}

	l.purgeSettledPlanning(ctx)

	if !l.mgr.PlanningAvailable() {
		return
	}
	// As for sessions: no claim once shutdown has begun, and none without a
	// free slot.
	for ctx.Err() == nil && l.mgr.HasCapacity() {
		claimCtx, cancelClaim := context.WithTimeout(ctx, dbOpTimeout(l.cfg.Poll))
		intent, err := l.planning.ClaimPlanningCallIntent(claimCtx, l.instanceID)
		cancelClaim()
		if errors.Is(err, storage.ErrNotFound) {
			return // nothing offered that this tick may claim
		}
		if errors.Is(err, storage.ErrIntentActive) {
			// The Tenant's voice presence was taken in the same moment (a session
			// start won the race). The offer stays and the web tier answers its
			// start; the other Tenants' offers wait for the next tick.
			l.log.Debug("claim loop: planning claim lost to another voice presence of the tenant")
			return
		}
		if err != nil {
			l.log.Warn("claim loop: claim planning call", "err", err)
			return
		}
		l.startClaimedPlanning(ctx, intent)
	}
}

// purgeSettledPlanning deletes the planning rows that have been settled for
// longer than planningSettledRetention, on the first tick and then every
// settledTextScrubEvery. A failed purge waits for the next interval like a
// successful one.
func (l *ClaimLoop) purgeSettledPlanning(ctx context.Context) {
	now := l.now()
	if !l.lastPlanningPurge.IsZero() && now.Sub(l.lastPlanningPurge) < settledTextScrubEvery {
		return
	}
	l.lastPlanningPurge = now
	purgeCtx, cancel := context.WithTimeout(ctx, dbOpTimeout(l.cfg.Poll))
	defer cancel()
	n, err := l.planning.PurgeSettledPlanningCallIntents(purgeCtx, uuid.NullUUID{}, planningSettledRetention)
	if err != nil {
		l.log.Warn("claim loop: purge settled planning rows", "err", err)
		return
	}
	if n > 0 {
		l.log.Info("claim loop: settled planning rows purged", "count", n)
	}
}

// startClaimedPlanning drives a freshly claimed offer to a running Planning
// Call: Manager.StartPlanningCall, then the mark that reports the call
// started, then the call's goroutine. Every way out leaves the row terminal or
// owned by a goroutine that will make it so; it is never released.
func (l *ClaimLoop) startClaimedPlanning(ctx context.Context, intent storage.VoiceSessionIntent) {
	// The planning claim returns planning rows only. Checked all the same, as
	// the session side checks its own: a row of another kind, or one without a
	// thread, is not run as a call.
	if intent.Kind != storage.VoiceIntentKindPlanning || !intent.ThreadID.Valid {
		l.log.Error("claim loop: the planning claim returned a row that is no Planning Call; refusing it",
			"intent", intent.ID, "kind", intent.Kind, "tenant", intent.TenantID)
		l.planningMetrics.PlanningCallIntent(planningOutcomeRefused)
		l.finish(intent.ID, storage.VoiceIntentFailed, unknownIntentKind(intent.Kind))
		return
	}
	// A stop that reached the row before the start: nothing to stop, and
	// nothing to start.
	if intent.StopRequested {
		l.log.Info("claim loop: planning call stopped before it started", "intent", intent.ID, "tenant", intent.TenantID)
		l.planningMetrics.PlanningCallIntent(planningOutcomeStopped)
		l.finish(intent.ID, storage.VoiceIntentDone, PlanningEndStopped)
		return
	}
	// Shutdown landed between the claim and the start. The row is not handed
	// back the way a session intent is: no status a planning row may take can
	// be claimed again. The Game Master is told the worker is shutting down
	// and starts again.
	if ctx.Err() != nil {
		l.refusePlanningStart(intent, ErrManagerClosed)
		return
	}

	// The Manager uses this ctx for its admission reads only. The call's loop
	// runs on a context of the Manager's own, so the bound cannot cut a call
	// that has started.
	admCtx, cancelAdm := context.WithTimeout(ctx, l.planningAdmission)
	call, err := l.mgr.StartPlanningCall(admCtx, intent.TenantID, intent.CampaignID, intent.VoiceChannelID,
		PlanningOptions{ThreadID: intent.ThreadID.UUID, OpenToAll: intent.OpenToAll})
	cancelAdm()
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, ErrManagerClosed) {
			err = ErrManagerClosed
		}
		// A typed refusal crosses the plane with its fail code, so the web tier
		// answers the start as all Mode would. An admission timeout has none.
		l.refusePlanningStart(intent, err)
		return
	}

	// Reported on a detached ctx: a shutdown that lands here must not turn a
	// call that did start into a failed mark. Its goroutine ends it as stopped.
	// The mark stamps the row's heartbeat, and the database does so no earlier
	// than the mark is sent: that moment is where the call's goroutine starts
	// counting its silence from.
	markSentAt := l.now()
	msCtx, cancelMS := context.WithTimeout(l.detached(), dbOpTimeout(l.cfg.Poll))
	row, err := l.planning.MarkPlanningCallStarted(msCtx, intent.ID, l.instanceID, call.ChannelID, string(call.State))
	cancelMS()
	if err != nil {
		// The call runs but must not be reported. Stopping it waits for its
		// loop to leave the channel, which the tick must not wait for.
		l.wg.Add(1)
		go l.abortPlanningStart(intent, call.ID, err)
		return
	}

	l.planningMetrics.PlanningCallIntent(planningOutcomeStarted)
	l.wg.Add(1)
	go l.runPlanningCall(ctx, row, call.ID, markSentAt)
	l.log.Info("claim loop: planning call started",
		"intent", intent.ID, "planning_call", call.ID, "tenant", intent.TenantID, "campaign", intent.CampaignID,
		"thread", intent.ThreadID.UUID, "open_to_all", intent.OpenToAll, "instance", l.instanceID)
}

// refusePlanningStart finishes a claimed row whose call was not started.
func (l *ClaimLoop) refusePlanningStart(intent storage.VoiceSessionIntent, cause error) {
	l.log.Warn("claim loop: planning call not started", "intent", intent.ID, "tenant", intent.TenantID, "err", cause)
	l.planningMetrics.PlanningCallIntent(planningOutcomeRefused)
	l.finish(intent.ID, storage.VoiceIntentFailed, EncodeStartFailure(cause))
}

// abortPlanningStart ends a call whose row could not be reported started and
// finishes the row. cause is the mark's error. ErrNotFound means the row was
// no longer this worker's to start: a stop was requested or the web tier gave
// the start up, both of which read as stopped, or the row was reaped or is
// gone, in which case the finish matches nothing. Any other error is a failed
// start, finished with planningEndNotReported: the error itself is logged and
// kept out of the row. The row stays 'claimed' while the call winds down, so
// the drain heartbeat keeps it from being reaped as a dead worker's.
func (l *ClaimLoop) abortPlanningStart(intent storage.VoiceSessionIntent, callID uuid.UUID, cause error) {
	defer l.wg.Done()
	defer func() {
		if val := recover(); val != nil {
			pctx := safego.WithScope(context.Background(), safego.Scope{
				Logger:     l.log,
				CountPanic: safego.CounterFrom(l.planningMetrics),
				Attrs: []slog.Attr{
					slog.String("intent", intent.ID.String()),
					slog.String("planning_call", callID.String()),
					slog.String("tenant", intent.TenantID.String()),
				},
			})
			safego.HandlePanic(pctx, safego.ComponentPlanningCall, val)
			l.stopPlanningCall(intent, callID)
			l.planningMetrics.PlanningCallIntent(planningOutcomeFailed)
			l.finish(intent.ID, storage.VoiceIntentFailed, fmt.Sprintf("%s: panic (planning_call): %v", planningFailedCode, val))
		}
	}()
	stopBeat := l.startDrainHeartbeat(intent.ID)
	if _, err := l.mgr.StopPlanningCallID(l.detached(), intent.TenantID, callID); err != nil && !errors.Is(err, ErrNoPlanningCall) {
		l.log.Warn("claim loop: stop planning call after failed mark-started", "intent", intent.ID, "err", err)
	}
	stopBeat()
	l.planningMetrics.PlanningCallIntent(planningOutcomeAborted)
	if errors.Is(cause, storage.ErrNotFound) {
		l.log.Info("claim loop: planning call start was stopped or given up before it was reported; stopped the call",
			"intent", intent.ID, "planning_call", callID, "tenant", intent.TenantID)
		l.finish(intent.ID, storage.VoiceIntentDone, PlanningEndStopped)
	} else {
		l.log.Warn("claim loop: mark planning call started; stopped the call and finishing failed",
			"intent", intent.ID, "planning_call", callID, "tenant", intent.TenantID, "err", cause)
		l.finish(intent.ID, storage.VoiceIntentFailed, planningEndNotReported)
	}
}

// runPlanningCall owns the row of a running call. Every planningMirror it
// reads the call's status from the Manager (in memory), and beats the row with
// the call's state and activity. It ends the call and finishes the row when a
// stop is requested, when the call is over by itself, or on shutdown. It ends
// the call and writes nothing when the row is no longer its own. It ends the
// call by itself when no beat has landed for planningFenceAfter, counted from
// markSentAt (when the mark that reported the call started was sent) until a
// first beat lands.
//
// The call is always stopped by its id, never by its Tenant: this goroutine
// can outlive its call, and the Tenant's next call on this Manager is not its
// to end. A Planning Call has no live controls, so nothing is drained here.
func (l *ClaimLoop) runPlanningCall(ctx context.Context, intent storage.VoiceSessionIntent, callID uuid.UUID, markSentAt time.Time) {
	defer l.wg.Done()
	tenant := intent.TenantID
	defer func() {
		if val := recover(); val != nil {
			pctx := safego.WithScope(context.Background(), safego.Scope{
				Logger:     l.log,
				CountPanic: safego.CounterFrom(l.planningMetrics),
				Attrs: []slog.Attr{
					slog.String("intent", intent.ID.String()),
					slog.String("planning_call", callID.String()),
					slog.String("tenant", tenant.String()),
				},
			})
			safego.HandlePanic(pctx, safego.ComponentPlanningCall, val)
			l.stopPlanningCall(intent, callID)
			l.planningMetrics.PlanningCallIntent(planningOutcomeFailed)
			l.finish(intent.ID, storage.VoiceIntentFailed, fmt.Sprintf("%s: panic (planning_call): %v", planningFailedCode, val))
		}
	}()
	ticker := time.NewTicker(l.planningMirror)
	defer ticker.Stop()

	// When the last write that stamped the row's heartbeat was sent: the mark,
	// then every beat that landed.
	lastBeatOK := markSentAt
	failedBeats := 0
	for {
		select {
		case <-ctx.Done():
			// Graceful shutdown: the reason all Mode records for one.
			l.endPlanningCall(intent, callID)
			return
		case <-ticker.C:
		}

		snap, ok := l.mgr.PlanningCallStatus(tenant)
		if !ok || snap.ID != callID || snap.State == PlanningStateEnded {
			// Over by itself: Idle Close, a spend cap, the allowance, the Butler's
			// brain, a fault, or the Manager shutting down.
			l.endPlanningCall(intent, callID)
			return
		}

		// The send time, not the time the answer came back, is what a later
		// silence is measured from: the database stamped the row no earlier, so
		// this worker's count of the silence is never the shorter one.
		sendAt := l.now()
		beatCtx, cancelBeat := context.WithTimeout(ctx, l.planningBeatTimeout(sendAt.Sub(lastBeatOK)))
		stop, err := l.planning.BeatPlanningCallIntent(beatCtx, intent.ID, l.instanceID, string(snap.State), string(snap.Activity))
		cancelBeat()
		switch {
		case errors.Is(err, storage.ErrNotFound):
			// The row is not this worker's claimed row any more: a reaper marked it
			// dead, the thread or Campaign was deleted and took it along, or the
			// schema was migrated down. The Tenant's presence may already be someone
			// else's, so the Bot leaves now and nothing is written (ADR-0006).
			l.log.Warn("claim loop: planning heartbeat superseded, stopping the local call",
				"intent", intent.ID, "planning_call", callID, "tenant", tenant)
			l.stopPlanningCall(intent, callID)
			l.planningMetrics.PlanningCallIntent(planningOutcomeSuperseded)
			return
		case err != nil && ctx.Err() != nil:
			// The shutdown cut the beat.
			l.endPlanningCall(intent, callID)
			return
		case err != nil:
			// The call goes on and the beat is retried on the next tick, until the
			// silence is so long that a reaper is about to act.
			if silent := l.now().Sub(lastBeatOK); silent >= l.planningFenceAfter {
				l.log.Error("claim loop: lost contact with the claim plane, stopping the call",
					"intent", intent.ID, "planning_call", callID, "tenant", tenant, "silent_for", silent, "err", err)
				l.stopPlanningCall(intent, callID)
				// Record the outcome before settling the row so any observer
				// polling the database transition sees the counter updated.
				l.planningMetrics.PlanningCallIntent(planningOutcomeFenced)
				// Best effort: if this cannot land either, a reaper marks the row dead.
				l.finish(intent.ID, storage.VoiceIntentFailed, PlanningEndPlaneLost)
				return
			}
			if failedBeats%10 == 0 {
				l.log.Warn("claim loop: planning heartbeat", "intent", intent.ID, "err", err, "failed_in_a_row", failedBeats+1)
			}
			failedBeats++
		default:
			lastBeatOK, failedBeats = sendAt, 0
			if stop {
				l.log.Info("claim loop: planning call stopped on request",
					"intent", intent.ID, "planning_call", callID, "tenant", tenant)
				l.endPlanningCall(intent, callID)
				return
			}
		}
	}
}

// planningBeatTimeout bounds one beat of a hosted call, sent after silent
// without a beat that landed. It is the bound of every claim-plane call, cut
// to what is left until the fence so that a beat on a black-holed connection
// cannot carry the host past it, but never below one mirror interval: a beat
// always gets a real attempt.
func (l *ClaimLoop) planningBeatTimeout(silent time.Duration) time.Duration {
	return min(dbOpTimeout(l.cfg.Heartbeat), max(l.planningFenceAfter-silent, l.planningMirror))
}

// stopPlanningCall ends the call with id callID on a detached ctx and waits
// for it to be gone, for the paths that finish no row afterwards or finish it
// with a reason of their own. That the call is already over is not an error.
func (l *ClaimLoop) stopPlanningCall(intent storage.VoiceSessionIntent, callID uuid.UUID) {
	if _, err := l.mgr.StopPlanningCallID(l.detached(), intent.TenantID, callID); err != nil && !errors.Is(err, ErrNoPlanningCall) {
		l.log.Warn("claim loop: stop planning call", "intent", intent.ID, "planning_call", callID, "err", err)
	}
}

// endPlanningCall stops the call with id callID, waits until the Manager has
// given the Tenant's slot back, and then finishes the row with the call's end
// reason: 'failed' for a fault, 'done' for a stop and for a policy end. A call
// that already ended keeps its own reason; the stop only names one when none
// is on record.
//
// The finish comes last on purpose. The row leaving 'claimed' is what lets the
// Tenant start again, and a start claimed by this worker before the slot is
// free would be refused: the same order the Finalizing gate keeps for a Voice
// Session. Until then the drain heartbeat keeps the claim fresh, and its beats
// end before the finish is written.
func (l *ClaimLoop) endPlanningCall(intent storage.VoiceSessionIntent, callID uuid.UUID) {
	stopBeat := l.startDrainHeartbeat(intent.ID)
	snap, err := l.mgr.StopPlanningCallID(l.detached(), intent.TenantID, callID)
	stopBeat()

	reason := snap.EndReason
	if err != nil {
		// The Manager has neither this call nor a memory of it. Whatever the
		// Tenant runs there now is a different call and was not touched.
		l.log.Warn("claim loop: planning call ended without a status", "intent", intent.ID, "planning_call", callID, "err", err)
		reason = planningEndNoStatus
	}
	status, outcome := storage.VoiceIntentDone, planningOutcomeEnded
	switch code, _, _ := strings.Cut(reason, ":"); {
	case code == planningFailedCode:
		status, outcome = storage.VoiceIntentFailed, planningOutcomeFailed
	case reason == PlanningEndStopped:
		outcome = planningOutcomeStopped
	}
	if outcome != planningOutcomeStopped {
		l.log.Info("claim loop: planning call ended by itself",
			"intent", intent.ID, "planning_call", callID, "tenant", intent.TenantID, "reason", reason)
	}
	l.planningMetrics.PlanningCallIntent(outcome)
	l.finish(intent.ID, status, reason)
}

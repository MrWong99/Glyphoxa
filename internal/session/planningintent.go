package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// PlanningIntentControl is the web tier's control of Planning Calls
// (ADR-0074) in a split deployment (ADR-0057), the sibling of [IntentControl]:
// the web tier hosts no call itself. A start writes an offer on the claim
// plane and waits until a Voice Instance has claimed it and reported the call
// started; a stop flags the call's row and waits until that instance has wound
// the call down; the status is read from the row the hosting instance beats.
//
// Its methods are the ones the RPC layer asks of a Planning Call control, and
// none of them shares a name with a method of IntentControl: the composition
// root embeds both in one value.

// PlanningIntentStore is the claim-plane surface PlanningIntentControl needs.
// *storage.Store satisfies it; tests use a fake.
type PlanningIntentStore interface {
	CreatePlanningCallIntent(ctx context.Context, tenantID, campaignID, threadID uuid.UUID, voiceChannelID string, openToAll bool) (storage.VoiceSessionIntent, error)
	CancelPlanningCallOffer(ctx context.Context, id uuid.UUID, status storage.VoiceSessionIntentStatus, lastError string) (bool, error)
	AbandonPlanningCallStart(ctx context.Context, id uuid.UUID) (bool, error)
	ExpirePlanningCallOffers(ctx context.Context, tenantID uuid.NullUUID, lastError string) (int64, error)
	PurgeSettledPlanningCallIntents(ctx context.Context, tenantID uuid.NullUUID, olderThan time.Duration) (int64, error)
	GetPlanningCallIntentForTenant(ctx context.Context, tenantID uuid.UUID, tombstone time.Duration) (intent storage.VoiceSessionIntent, beatAge time.Duration, err error)
	// The ones a planning row shares with a Voice Session Intent.
	GetVoiceSessionIntent(ctx context.Context, id uuid.UUID) (storage.VoiceSessionIntent, error)
	GetLiveVoiceSessionIntentForTenant(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionIntent, error)
	RequestVoiceSessionStop(ctx context.Context, id uuid.UUID) (storage.VoiceSessionIntent, error)
	ReapVoiceSessionIntentIfExpired(ctx context.Context, id uuid.UUID, expiry time.Duration) (bool, error)
	ReconcileWorkerOrphanedVoiceSessions(ctx context.Context) (int64, error)
}

// *storage.Store serves both sides of the plane.
var (
	_ PlanningClaimStore  = (*storage.Store)(nil)
	_ PlanningIntentStore = (*storage.Store)(nil)
)

// PlanningIntentControlConfig carries PlanningIntentControl's switch, poll
// cadence and budgets. A non-positive duration takes its default.
type PlanningIntentControlConfig struct {
	// AcceptStarts is whether new calls may be started. False refuses a start
	// (ErrVoiceUnavailable) and nothing else: a call that is still running is
	// reported, can be stopped and keeps its guards.
	AcceptStarts bool
	// Poll is the tick between claim-plane reads while a start or a stop
	// waits. Default 500ms.
	Poll time.Duration
	// StartBudget bounds how long a start waits for a Voice Instance to report
	// the call started before it gives the start up (ErrIntentPending).
	// Default storage.PlanningCallOfferTTL.
	StartBudget time.Duration
	// StopBudget bounds how long a stop waits for the hosting instance to wind
	// the call down before ErrStopPending. Default 30s.
	StopBudget time.Duration
	// Expiry is the heartbeat-staleness horizon, the worker's
	// GLYPHOXA_VOICE_HEARTBEAT_EXPIRY: a claimed call whose beat is older is
	// reported as ended, and a start or a stop reaps it. Default 30s.
	Expiry time.Duration
	// Tombstone is how long an ended call stays readable. Default 10 minutes.
	Tombstone time.Duration
	// ActivityFresh is how young a call's beat must be for its mirrored
	// activity to be reported; an older one reads as idle. Default 5s.
	ActivityFresh time.Duration
	// Metrics counts the one outcome this side settles: an offer nobody
	// claimed ("expired"), withdrawn when the start budget ran out or found
	// left behind by the sweep of the Tenant's next start. Nil counts nothing.
	Metrics PlanningClaimMetrics
}

// PlanningIntentControl drives Planning Calls through the Postgres claim
// plane.
type PlanningIntentControl struct {
	store PlanningIntentStore
	log   *slog.Logger
	cfg   PlanningIntentControlConfig
}

// NewPlanningIntentControl builds the web tier's Planning Call control over
// the claim-plane store. A non-positive config duration takes its default.
func NewPlanningIntentControl(store PlanningIntentStore, log *slog.Logger, cfg PlanningIntentControlConfig) *PlanningIntentControl {
	if log == nil {
		log = slog.Default()
	}
	if cfg.Poll <= 0 {
		cfg.Poll = 500 * time.Millisecond
	}
	if cfg.StartBudget <= 0 {
		cfg.StartBudget = storage.PlanningCallOfferTTL
	}
	if cfg.StopBudget <= 0 {
		cfg.StopBudget = 30 * time.Second
	}
	if cfg.Expiry <= 0 {
		cfg.Expiry = 30 * time.Second
	}
	if cfg.Tombstone <= 0 {
		cfg.Tombstone = 10 * time.Minute
	}
	if cfg.ActivityFresh <= 0 {
		cfg.ActivityFresh = 5 * time.Second
	}
	if cfg.Metrics == nil {
		cfg.Metrics = noPlanningClaimMetrics{}
	}
	return &PlanningIntentControl{store: store, log: log, cfg: cfg}
}

// Fixed bounds of the control, beside the configured ones.
const (
	// planningGiveUpTimeout bounds the writes that withdraw a start nobody
	// waits for any more. They run on a context of their own: the request that
	// asked for the start may be gone.
	planningGiveUpTimeout = 3 * time.Second
	// planningStatusTimeout bounds the status read of a caller without a
	// context.
	planningStatusTimeout = 2 * time.Second
)

// PlanningAvailable reports whether a Planning Call can be started here: the
// AcceptStarts switch. Whether a Voice Instance will take the start is not
// known before it is offered.
func (c *PlanningIntentControl) PlanningAvailable() bool { return c.cfg.AcceptStarts }

// StartPlanningCall offers a call on opts.ThreadID to the Voice Instances and
// waits until one has claimed the offer and reported the call started, which
// is the moment the Manager's StartPlanningCall returns (state connecting).
//
// Its refusals are the sentinels the Manager's StartPlanningCall has: what
// holds the Tenant's voice presence refuses the start here, and a refusal of
// the claiming instance crosses the plane as a fail code. Two more belong to
// the plane: ErrIntentPending when no instance reported the call started
// within the start budget, and ErrIntentCancelled when the start was stopped
// before the call began. In both the start has been withdrawn, so no call
// appears later. If ctx ends first the start is withdrawn as well and ctx's
// error returned. A failed read of the plane withdraws the start too; if the
// call was reported started before the withdrawal, a caller that is still
// there gets the call and not the error.
func (c *PlanningIntentControl) StartPlanningCall(ctx context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string, opts PlanningOptions) (PlanningCall, error) {
	if !c.cfg.AcceptStarts {
		return PlanningCall{}, ErrVoiceUnavailable
	}
	c.sweepTenant(ctx, tenantID)
	if err := c.refuseTakenPresence(ctx, tenantID); err != nil {
		return PlanningCall{}, err
	}

	offer, err := c.store.CreatePlanningCallIntent(ctx, tenantID, campaignID, opts.ThreadID, voiceChannelID, opts.OpenToAll)
	switch {
	case errors.Is(err, storage.ErrIntentActive):
		// Another start of this Tenant's has an offer open.
		return PlanningCall{}, ErrPlanningCallActive
	case errors.Is(err, storage.ErrNotFound):
		// The thread was deleted after the caller checked it. The store's
		// sentinel is not passed on: nothing above expects it from a start.
		return PlanningCall{}, errors.New("session: offer planning call: the planning thread is gone")
	case err != nil:
		return PlanningCall{}, fmt.Errorf("session: offer planning call: %w", err)
	}

	deadline := time.Now().Add(c.cfg.StartBudget)
	ticker := time.NewTicker(c.cfg.Poll)
	defer ticker.Stop()
	for {
		cur, err := c.store.GetVoiceSessionIntent(ctx, offer.ID)
		switch {
		case errors.Is(err, storage.ErrNotFound):
			// The row is gone (its thread or Campaign was deleted).
			return PlanningCall{}, ErrIntentCancelled
		case err != nil:
			// Nobody watches the start from here on, so it must not go on.
			call, gaveUp := c.giveUp(offer.ID, false)
			switch {
			case ctx.Err() != nil:
				return PlanningCall{}, ctx.Err()
			case gaveUp == nil:
				// The Voice Instance reported the call started before the
				// withdrawal: it is running, and the caller is told so.
				return call, nil
			}
			return PlanningCall{}, fmt.Errorf("session: poll planning call offer: %w", err)
		}
		if call, settled, err := startOutcome(cur, c.cfg); settled {
			return call, err
		}
		if cur.Status == storage.VoiceIntentOffered {
			if refusal := c.yieldOffer(ctx, cur); refusal != nil {
				return PlanningCall{}, refusal
			}
		}
		if time.Now().After(deadline) {
			return c.giveUp(offer.ID, true)
		}
		select {
		case <-ctx.Done():
			_, _ = c.giveUp(offer.ID, false)
			return PlanningCall{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

// sweepTenant clears what earlier starts of the Tenant left behind: an offer
// past its lifetime (its web process died before withdrawing it) and settled
// rows past their retention. Best effort; a Voice Instance's tick does the
// same for every Tenant.
func (c *PlanningIntentControl) sweepTenant(ctx context.Context, tenantID uuid.UUID) {
	tenant := uuid.NullUUID{UUID: tenantID, Valid: true}
	// An offer this sweep settles was left behind by a web process that went
	// away; the UPDATE matches only offered rows, so no other side counts it.
	if n, err := c.store.ExpirePlanningCallOffers(ctx, tenant, EncodeStartFailure(ErrIntentPending)); err != nil {
		c.log.Warn("planning intent control: expire stale offers", "tenant", tenantID, "err", err)
	} else {
		for range n {
			c.cfg.Metrics.PlanningCallIntent(planningOutcomeExpired)
		}
	}
	if _, err := c.store.PurgeSettledPlanningCallIntents(ctx, tenant, planningSettledRetention); err != nil {
		c.log.Warn("planning intent control: purge settled rows", "tenant", tenantID, "err", err)
	}
}

// refuseTakenPresence refuses a start while a row holds the Tenant's voice
// presence, with the refusal that names the holder: nil when the presence is
// free. A holder whose Voice Instance stopped beating is reaped first and
// then no obstacle, which is the only way the Tenant gets its presence back
// when no instance is left to reap.
//
// The check saves an offer that could never be claimed. It decides nothing:
// the presence is given out by the claim, under the one-live-per-tenant index.
func (c *PlanningIntentControl) refuseTakenPresence(ctx context.Context, tenantID uuid.UUID) error {
	holder, err := c.store.GetLiveVoiceSessionIntentForTenant(ctx, tenantID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("session: load the tenant's voice presence: %w", err)
	}
	if holder.Status != storage.VoiceIntentPending && c.reapIfExpired(ctx, holder.ID) {
		return nil
	}
	return presenceRefusal(holder)
}

// presenceRefusal is the refusal of a Planning Call start that holder, the row
// holding the Tenant's voice presence, stands in the way of.
func presenceRefusal(holder storage.VoiceSessionIntent) error {
	switch {
	case holder.Kind != storage.VoiceIntentKindPlanning:
		return ErrSessionActive
	case holder.CallState == "" && holder.StopRequested:
		// A start that was given up while its Voice Instance was still in
		// admission. No call will come of it, and the row is gone as soon as
		// that instance notices or is reaped.
		return ErrIntentPending
	default:
		return ErrPlanningCallActive
	}
}

// reapIfExpired marks a claimed or live row dead when its heartbeat is older
// than the expiry, and reports whether it did. After a reap the voice_sessions
// row a session intent had bound is closed as well.
func (c *PlanningIntentControl) reapIfExpired(ctx context.Context, id uuid.UUID) bool {
	reaped, err := c.store.ReapVoiceSessionIntentIfExpired(ctx, id, c.cfg.Expiry)
	if err != nil {
		c.log.Warn("planning intent control: reap expired intent", "intent", id, "err", err)
		return false
	}
	if !reaped {
		return false
	}
	if _, err := c.store.ReconcileWorkerOrphanedVoiceSessions(ctx); err != nil {
		c.log.Warn("planning intent control: reconcile orphaned sessions after reap", "err", err)
	}
	return true
}

// startOutcome reads a start's result off its row. settled is false while the
// start is still open: the offer is unclaimed, or the claiming Voice Instance
// has not reported the call started.
func startOutcome(row storage.VoiceSessionIntent, cfg PlanningIntentControlConfig) (call PlanningCall, settled bool, err error) {
	terminal := isIntentTerminal(row.Status)
	switch {
	case row.CallState != "" && (terminal || row.Status == storage.VoiceIntentClaimed):
		// The call started. It may be over again already; a start reports it
		// either way, as it ended.
		call, _ = planningCallFromRow(row, 0, cfg)
		return call, true, nil
	case row.Status == storage.VoiceIntentDone:
		// Settled without a call and without a failure: stopped before it began.
		return PlanningCall{}, true, ErrIntentCancelled
	case terminal:
		if sentinel, ok := DecodeStartFailure(row.LastError); ok {
			return PlanningCall{}, true, fmt.Errorf("session: voice worker could not start the planning call: %w", sentinel)
		}
		return PlanningCall{}, true, fmt.Errorf("session: voice worker could not start the planning call: %s", intentReason(row))
	default:
		return PlanningCall{}, false, nil
	}
}

// yieldOffer withdraws a still unclaimed offer when something else has taken
// the Tenant's voice presence since the start checked (a Voice Session start
// that got in first), and returns the refusal that names it. nil means keep
// waiting: the presence is free, or the withdrawal did not apply because a
// Voice Instance claimed the offer in the meantime.
func (c *PlanningIntentControl) yieldOffer(ctx context.Context, offer storage.VoiceSessionIntent) error {
	holder, err := c.store.GetLiveVoiceSessionIntentForTenant(ctx, offer.TenantID)
	if err != nil || holder.ID == offer.ID {
		// Free, the offer's own claim, or unreadable: the claim decides.
		return nil
	}
	refusal := presenceRefusal(holder)
	withdrawn, err := c.store.CancelPlanningCallOffer(ctx, offer.ID, storage.VoiceIntentFailed, EncodeStartFailure(refusal))
	if err != nil || !withdrawn {
		return nil
	}
	return refusal
}

// giveUp withdraws a start nobody will wait for any longer and returns what
// became of it. The withdrawal is one of two writes, each atomic against the
// Voice Instance's own:
//
//   - an unclaimed offer is cancelled, so it can no longer be claimed;
//   - a claimed row whose call has not been reported started is abandoned,
//     after which the instance's started-report matches nothing and it ends
//     the call it was about to report.
//
// When either applied the answer is ErrIntentPending and no call is ever
// reported for the row. When neither did, the row is read again: the instance
// reported the call started first, and the start succeeded after all, or the
// row settled, or it is gone.
//
// It runs on a context of its own, so a caller that went away still withdraws
// its start. If the writes fail too, the offer stops being claimable by its
// age and the next start of the Tenant, or any Voice Instance, expires it.
//
// budgetSpent says the start budget ran out, as opposed to a caller that went
// away or a plane that could not be read. An offer cancelled then is one
// nobody claimed in time, and is counted as expired: the cancel applies to an
// offer at most once and shuts out a Voice Instance's expire sweep of it, so
// each such offer is counted once, by whichever side settled it.
func (c *PlanningIntentControl) giveUp(id uuid.UUID, budgetSpent bool) (PlanningCall, error) {
	ctx, cancel := context.WithTimeout(context.Background(), planningGiveUpTimeout)
	defer cancel()

	withdrawn, err := c.store.CancelPlanningCallOffer(ctx, id, storage.VoiceIntentFailed, EncodeStartFailure(ErrIntentPending))
	if err != nil {
		c.log.Warn("planning intent control: cancel offer on give-up", "intent", id, "err", err)
	}
	if withdrawn {
		if budgetSpent {
			c.cfg.Metrics.PlanningCallIntent(planningOutcomeExpired)
		}
		return PlanningCall{}, ErrIntentPending
	}
	abandoned, err := c.store.AbandonPlanningCallStart(ctx, id)
	if err != nil {
		c.log.Warn("planning intent control: abandon start on give-up", "intent", id, "err", err)
	}
	if abandoned {
		return PlanningCall{}, ErrIntentPending
	}

	cur, err := c.store.GetVoiceSessionIntent(ctx, id)
	if errors.Is(err, storage.ErrNotFound) {
		return PlanningCall{}, ErrIntentCancelled
	}
	if err != nil {
		c.log.Warn("planning intent control: a start was given up but could not be withdrawn", "intent", id, "err", err)
		return PlanningCall{}, ErrIntentPending
	}
	if call, settled, err := startOutcome(cur, c.cfg); settled {
		return call, err
	}
	if cur.Status == storage.VoiceIntentClaimed && cur.StopRequested {
		// A stop reached the row first. The Voice Instance settles it without
		// a call.
		return PlanningCall{}, ErrIntentCancelled
	}
	c.log.Warn("planning intent control: a start was given up but could not be withdrawn", "intent", id, "status", cur.Status)
	return PlanningCall{}, ErrIntentPending
}

// StopPlanningCall ends tenantID's call and returns it as ended. It works
// with AcceptStarts off. ErrNoPlanningCall when the Tenant has none;
// ErrStopPending when the hosting instance did not confirm within the stop
// budget, in which case the call is still flagged and ends when that instance
// next beats its row.
//
// An offer nobody claimed is cancelled outright. A call whose host stopped
// beating is reaped here, before the wait and again when the stop budget ends
// (the host may have died in between), which frees the Tenant's presence when
// no Voice Instance is left to do it.
func (c *PlanningIntentControl) StopPlanningCall(ctx context.Context, tenantID uuid.UUID) (PlanningCall, error) {
	row, _, err := c.store.GetPlanningCallIntentForTenant(ctx, tenantID, c.cfg.Tombstone)
	if errors.Is(err, storage.ErrNotFound) {
		return PlanningCall{}, ErrNoPlanningCall
	}
	if err != nil {
		return PlanningCall{}, fmt.Errorf("session: load planning call: %w", err)
	}
	if isIntentTerminal(row.Status) {
		return PlanningCall{}, ErrNoPlanningCall
	}

	if row.Status == storage.VoiceIntentOffered {
		cancelled, err := c.store.CancelPlanningCallOffer(ctx, row.ID, storage.VoiceIntentDone, PlanningEndStopped)
		if err != nil {
			return PlanningCall{}, fmt.Errorf("session: cancel planning call offer: %w", err)
		}
		if cancelled {
			return stoppedBeforeStart(row), nil
		}
		// A Voice Instance claimed the offer first, or it settled: go on with
		// the row as it is now.
		cur, done, err := c.stopRead(ctx, row)
		if done {
			return cur, err
		}
	}

	if c.reapIfExpired(ctx, row.ID) {
		// The host is gone; the reap settled the row.
		cur, done, err := c.stopRead(ctx, row)
		if done {
			return cur, err
		}
	}
	if _, err := c.store.RequestVoiceSessionStop(ctx, row.ID); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return PlanningCall{}, fmt.Errorf("session: request planning call stop: %w", err)
	}

	deadline := time.Now().Add(c.cfg.StopBudget)
	ticker := time.NewTicker(c.cfg.Poll)
	defer ticker.Stop()
	for {
		cur, done, err := c.stopRead(ctx, row)
		if done {
			return cur, err
		}
		if time.Now().After(deadline) {
			if c.reapIfExpired(ctx, row.ID) {
				// The host stopped beating during the wait; the reap settled
				// the row.
				if cur, done, err := c.stopRead(ctx, row); done {
					return cur, err
				}
			}
			// Not confirmed: the call may still be running, so it is not
			// reported as ended.
			return PlanningCall{}, ErrStopPending
		}
		select {
		case <-ctx.Done():
			return PlanningCall{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

// stopRead reads the row a stop acts on again. done is true when the stop has
// its answer: the row settled or is gone (the call as ended), or the read
// failed (the error). row is the stop's earlier read, which names the call
// when the row is gone.
func (c *PlanningIntentControl) stopRead(ctx context.Context, row storage.VoiceSessionIntent) (call PlanningCall, done bool, err error) {
	cur, err := c.store.GetVoiceSessionIntent(ctx, row.ID)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return stoppedBeforeStart(row), true, nil
	case err != nil:
		return PlanningCall{}, true, fmt.Errorf("session: poll planning call on stop: %w", err)
	case !isIntentTerminal(cur.Status):
		return PlanningCall{}, false, nil
	}
	if ended, ok := planningCallFromRow(cur, 0, c.cfg); ok {
		return ended, true, nil
	}
	// The row settled without its call ever having started: the start was
	// refused, cancelled or lost while the stop waited.
	return stoppedBeforeStart(cur), true, nil
}

// stoppedBeforeStart is the answer of a stop whose call never started, or
// whose row is gone: the call as ended, stopped. The row's last_error is not
// its end reason then (it holds a start refusal, if anything).
func stoppedBeforeStart(row storage.VoiceSessionIntent) PlanningCall {
	call := planningCallBase(row)
	call.State = PlanningStateEnded
	call.EndReason = PlanningEndStopped
	call.EndedAt = time.Now()
	if row.EndedAt != nil {
		call.EndedAt = *row.EndedAt
	}
	return call
}

// PlanningCallStatus reports tenantID's call, running or ended a short while
// ago. ok is false when there is neither, and when the read failed: a caller
// that must tell the two apart uses PlanningCallStatusContext.
func (c *PlanningIntentControl) PlanningCallStatus(tenantID uuid.UUID) (PlanningCall, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), planningStatusTimeout)
	defer cancel()
	call, ok, err := c.PlanningCallStatusContext(ctx, tenantID)
	if err != nil {
		c.log.Warn("planning intent control: status read", "tenant", tenantID, "err", err)
		return PlanningCall{}, false
	}
	return call, ok
}

// PlanningCallStatusContext is PlanningCallStatus under the caller's ctx and
// with the read's error. It never writes: a call whose host stopped beating
// is reported as ended and its row left to a reaper (a Voice Instance's tick,
// or the Tenant's next start or stop).
func (c *PlanningIntentControl) PlanningCallStatusContext(ctx context.Context, tenantID uuid.UUID) (PlanningCall, bool, error) {
	row, beatAge, err := c.store.GetPlanningCallIntentForTenant(ctx, tenantID, c.cfg.Tombstone)
	if errors.Is(err, storage.ErrNotFound) {
		return PlanningCall{}, false, nil
	}
	if err != nil {
		return PlanningCall{}, false, fmt.Errorf("session: load planning call: %w", err)
	}
	call, ok := planningCallFromRow(row, beatAge, c.cfg)
	return call, ok, nil
}

// planningCallBase is what every snapshot of a planning row carries: its ids,
// the channel, and the start time. The state is connecting, the one a row has
// before its host said otherwise.
func planningCallBase(row storage.VoiceSessionIntent) PlanningCall {
	call := PlanningCall{
		ID: row.ID, TenantID: row.TenantID, CampaignID: row.CampaignID, ThreadID: row.ThreadID.UUID,
		ChannelID: row.VoiceChannelID, OpenToAll: row.OpenToAll,
		State: PlanningStateConnecting, Activity: PlanningActivityIdle,
		StartedAt: row.CreatedAt,
	}
	if row.ClaimedAt != nil {
		call.StartedAt = *row.ClaimedAt
	}
	return call
}

// planningCallFromRow maps a claim-plane row onto the Planning Call a status
// read reports. beatAge is how old the row's heartbeat is by the database's
// clock. ok is false for a row that is no call to report:
//
//   - a row that is not a planning one;
//   - a claimed row whose start was given up or stopped before its host
//     reported the call started: no call can come of it;
//   - a settled row whose call never started (a refused or unclaimed start);
//   - a claimed row whose host stopped beating before the call started, or so
//     long ago that the call's tombstone has run out.
//
// A claimed row whose beat is older than the expiry is reported as ended at
// the moment the beat ran out, with [PlanningEndWorkerLost]: its host is gone
// or has stopped the call itself, and the row waits for a reaper. The host
// beats every second whatever the session heartbeat is set to, so an expiry
// here that differs from the host's changes only when that is shown.
func planningCallFromRow(row storage.VoiceSessionIntent, beatAge time.Duration, cfg PlanningIntentControlConfig) (PlanningCall, bool) {
	if row.Kind != storage.VoiceIntentKindPlanning {
		return PlanningCall{}, false
	}
	call := planningCallBase(row)
	switch row.Status {
	case storage.VoiceIntentOffered:
		return call, true

	case storage.VoiceIntentClaimed:
		if beatAge > cfg.Expiry {
			if row.CallState == "" || beatAge > cfg.Expiry+cfg.Tombstone {
				return PlanningCall{}, false
			}
			call.State = PlanningStateEnded
			call.EndReason = PlanningEndWorkerLost
			if row.HeartbeatAt != nil {
				call.EndedAt = row.HeartbeatAt.Add(cfg.Expiry)
			}
			return call, true
		}
		if row.CallState == "" {
			return call, !row.StopRequested
		}
		call.State = mirroredPlanningState(row.CallState)
		// The mirrored activity is at most as young as the beat, and a call
		// that is being stopped answers nothing any more.
		if call.State == PlanningStateLive && !row.StopRequested && beatAge < cfg.ActivityFresh {
			call.Activity = mirroredPlanningActivity(row.CallActivity)
		}
		return call, true

	case storage.VoiceIntentDone, storage.VoiceIntentFailed, storage.VoiceIntentDead:
		if row.CallState == "" {
			return PlanningCall{}, false
		}
		call.State = PlanningStateEnded
		if row.EndedAt != nil {
			call.EndedAt = *row.EndedAt
		}
		switch {
		case row.Status == storage.VoiceIntentDead:
			// A reaper wrote the row's last_error, not the call.
			call.EndReason = PlanningEndWorkerLost
		case row.LastError == "":
			call.EndReason = PlanningEndStopped
		default:
			call.EndReason = row.LastError
		}
		return call, true

	default:
		// pending and live are statuses of a session row only.
		return PlanningCall{}, false
	}
}

// mirroredPlanningState reads the state a host mirrored into its row. A value
// this binary does not know reads as connecting: the call exists, and nothing
// more can be said of it.
func mirroredPlanningState(s string) PlanningState {
	switch PlanningState(s) {
	case PlanningStateWaiting:
		return PlanningStateWaiting
	case PlanningStateLive:
		return PlanningStateLive
	default:
		return PlanningStateConnecting
	}
}

// mirroredPlanningActivity reads the activity a host mirrored into its row; a
// value this binary does not know reads as idle.
func mirroredPlanningActivity(s string) PlanningActivity {
	switch PlanningActivity(s) {
	case PlanningActivityThinking:
		return PlanningActivityThinking
	case PlanningActivityAnswering:
		return PlanningActivityAnswering
	default:
		return PlanningActivityIdle
	}
}

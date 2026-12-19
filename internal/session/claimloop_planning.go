package session

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The planning side of the claim loop (ADR-0074, ADR-0057): a Voice Instance
// claims the Planning Call offers the web tier wrote, hosts each call on its
// Manager, beats and mirrors the call's row while it runs and finishes the row
// when the call is over.

// planningMirrorEvery is how often the hosting worker beats a call's row and
// mirrors the call's state into it. It is fixed, not the session heartbeat
// interval: the web tier judges a call by the age of this beat, so it must not
// depend on a setting that can differ between pods.
const planningMirrorEvery = time.Second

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

// SetPlanning makes the loop claim and host Planning Calls through store,
// counting their outcomes on metrics (nil counts nothing). Called once at
// boot, before Run. A loop it was never called on, or one given a nil store,
// issues no planning query at all.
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
	// Zero: the first tick runs the purge of settled planning rows.
	l.lastPlanningPurge = time.Time{}
}

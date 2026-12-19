package session

import (
	"context"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Test hooks of the planning side of the claim loop (claimloop_planning.go).
// All of them are called after SetPlanning and before the first tick.

// SetPlanningMirrorForTest shrinks the interval at which a hosted Planning
// Call's row is beaten and mirrored from the production second, so a test sees
// beats in milliseconds. Test-only.
func (l *ClaimLoop) SetPlanningMirrorForTest(d time.Duration) { l.planningMirror = d }

// SetPlanningFenceForTest sets how long a host may go without a successful
// beat before it stops its call, in place of two thirds of the heartbeat
// expiry. It is measured on the loop's clock (SetClockForTest). Test-only.
func (l *ClaimLoop) SetPlanningFenceForTest(d time.Duration) { l.planningFenceAfter = d }

// SetPlanningAdmissionForTest shrinks the bound on a claimed call's admission
// reads from the production ten seconds. Test-only.
func (l *ClaimLoop) SetPlanningAdmissionForTest(d time.Duration) { l.planningAdmission = d }

// StartClaimedPlanningForTest drives one claimed planning row through the
// start, as a tick does after its claim, without the tick's capacity check:
// the way to reach the refusals a tick avoids by checking first. Test-only.
func (l *ClaimLoop) StartClaimedPlanningForTest(ctx context.Context, intent storage.VoiceSessionIntent) {
	l.startClaimedPlanning(ctx, intent)
}

// PlanningSettledRetention is how long a settled planning row is kept before
// the worker's purge deletes it. Test-only.
const PlanningSettledRetention = planningSettledRetention

// PlanningEndNoStatus is the end reason the loop records for a call the
// Manager remembers nothing of. Test-only.
const PlanningEndNoStatus = planningEndNoStatus

// PlanningEndNotReported is the end reason the loop records for a call it
// stopped because it could not report it started. Test-only.
const PlanningEndNotReported = planningEndNotReported

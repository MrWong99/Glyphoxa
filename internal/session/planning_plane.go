package session

import (
	"context"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/observe"
)

// This file holds what a Planning Call (ADR-0074) needs to be hosted on a
// Voice Instance through the claim plane (ADR-0057) and that both sides of the
// plane compile against: the end reasons only the plane can produce, the
// metric of the worker's planning claims, and the Manager's stop by call id.
// All Mode uses none of it.

// End reasons of a Planning Call that the claim plane produces, in the shape
// of every other EndReason (a code, ": ", a detail for people).
const (
	// PlanningEndWorkerLost: the Voice Instance hosting the call stopped
	// beating its row, so the call is taken to be over. The web tier reports it
	// for a row whose heartbeat is stale and for one a reaper marked dead.
	PlanningEndWorkerLost = "failed: the voice worker hosting the call stopped responding"
	// PlanningEndPlaneLost: the hosting Voice Instance could not beat its row
	// for so long that it stopped the call itself, before a reaper could give
	// the Tenant's presence to someone else.
	PlanningEndPlaneLost = "failed: lost contact with the claim plane"
)

// PlanningClaimMetrics counts what became of Planning Call offers, one
// increment per offer and path. outcome is one of started, refused, aborted,
// stopped, ended, failed, superseded, fenced and expired. A Voice Instance
// counts all of them; the web tier counts only expired: an offer it withdrew
// because nobody claimed it within the start budget, or one a web process
// left behind that the sweep of the Tenant's next start settled.
// *observe.PrometheusRecorder satisfies it.
type PlanningClaimMetrics interface {
	PlanningCallIntent(outcome string)
}

var _ PlanningClaimMetrics = (*observe.PrometheusRecorder)(nil)

// StopPlanningCallID is [Manager.StopPlanningCall] for one particular call: it
// ends tenantID's running Planning Call only if that call's id is callID, and
// waits for it to be over. If the call with that id has already ended it
// returns what is remembered of it, with its real EndReason. In every other
// case — the Tenant has no call, or has a different one and nothing is
// remembered of callID — it returns ErrNoPlanningCall and touches nothing.
//
// It is what a claim-plane goroutine stops its call with: such a goroutine can
// outlive its call, and the Tenant may have started the next one on this
// Manager by then, which a stop by Tenant would end.
//
// If ctx is cancelled while waiting it returns ctx.Err(); the call still
// unwinds in the background.
func (m *Manager) StopPlanningCallID(ctx context.Context, tenantID, callID uuid.UUID) (PlanningCall, error) {
	m.mu.Lock()
	pc := m.planning[tenantID]
	if pc == nil || pc.id != callID {
		last, ok := m.lastPlanning[tenantID]
		m.mu.Unlock()
		if ok && last.ID == callID {
			return last, nil
		}
		return PlanningCall{}, ErrNoPlanningCall
	}
	if pc.state != PlanningStateEnded && pc.endOverride == "" {
		pc.endOverride = PlanningEndStopped
	}
	m.mu.Unlock()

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

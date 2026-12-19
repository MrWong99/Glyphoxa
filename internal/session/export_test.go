package session

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// TickForTest runs one claim-loop tick synchronously (reap → claim-and-start
// while capacity), so a test can drive assignment deterministically without the
// poll timer (#491). Test-only.
func (l *ClaimLoop) TickForTest(ctx context.Context) { l.tick(ctx) }

// DrainForTest waits for every live per-session goroutine to finish — the same
// wait Run does on ctx cancellation (the graceful drain, #491). Test-only.
func (l *ClaimLoop) DrainForTest() { l.wg.Wait() }

// DrainBeatCapForTest returns the resolved drain-beat cap so a test can pin
// NewClaimLoop's defaulting (#509 review residual 2). Test-only.
func (l *ClaimLoop) DrainBeatCapForTest() time.Duration { return l.cfg.DrainBeatCap }

// SettledTextScrubEvery exposes the settled-control-text scrub cadence so a
// test steps the clock across it. Test-only.
const SettledTextScrubEvery = settledTextScrubEvery

// SetClockForTest swaps the clock the per-tick control-drain budget (#503 FIX2)
// and the settled-text scrub cadence read, so a test drives both
// deterministically without wall-clock sleeps. Test-only.
func (l *ClaimLoop) SetClockForTest(now func() time.Time) { l.now = now }

// DispatchControlsForTest runs one control-drain pass synchronously against the
// given live intent (#503 FIX2 budget test), without a live runSession
// goroutine racing it. Test-only.
func (l *ClaimLoop) DispatchControlsForTest(ctx context.Context, intent storage.VoiceSessionIntent) {
	l.dispatchControls(ctx, intent)
}

// SetEndTimeoutForTest shrinks the per-step end budget (Finalize / end-write)
// so the #143 budget-separation tests run in milliseconds instead of the
// production 5s. Test-only; called before any session starts.
func (m *Manager) SetEndTimeoutForTest(d time.Duration) {
	m.endTimeout = d
}

// SetUsageFlushIntervalForTest shrinks the in-session Usage Ledger flush
// interval (#660) from the production 60s so the periodic flush is observable in
// milliseconds. Test-only; called before any session starts.
func (m *Manager) SetUsageFlushIntervalForTest(d time.Duration) {
	m.usageFlushEvery = d
}

// BaseFactsForTest returns the FactsRecaller threaded onto the base voice config,
// so a test can assert Deps.Facts wired it (#126, #448). Test-only.
func (m *Manager) BaseFactsForTest() agent.FactsRecaller {
	return m.base.Facts
}

// AnyActive reports whether any Voice Session still holds its active slot —
// including one in its end window. The slot is released last, after the
// terminal row is written and the finalizers ran, so "not active" is the wait
// condition for "the session is over": the row is terminal and a new Start is
// accepted. ([Manager.AnyLive] flips earlier, at the start of the end window.)
// Test-only.
func (m *Manager) AnyActive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.active) > 0
}

// AnyLive reports whether ANY Voice Session is running in this Manager (a
// session in its end window, as.ended, no longer counts) — the tests' wait
// condition for a session to start or wind down. Test-only: production reads
// per-Tenant liveness (Active) instead.
func (m *Manager) AnyLive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, as := range m.active {
		if !as.ended {
			return true
		}
	}
	return false
}

// SetStandInReconcileIntervalForTest shrinks the Stand-in reconcile interval
// (ADR-0066) from the production 5s so a withdrawal is observable in
// milliseconds. Test-only; called before any session starts.
func (m *Manager) SetStandInReconcileIntervalForTest(d time.Duration) {
	m.standInReconcileEvery = d
}

// StandInsHeardForTest reports which of tenantID's active Stand-ins the final e
// would step back (ADR-0066) — the decision [Manager.standInHeard] makes on the
// publisher's goroutine, without acting on it. Test-only.
func (m *Manager) StandInsHeardForTest(tenantID uuid.UUID, e voiceevent.STTFinal) []string {
	m.mu.Lock()
	as := m.active[tenantID]
	m.mu.Unlock()
	if as == nil {
		return nil
	}
	ids, _ := m.standInsHeard(as, e)
	return ids
}

// LiveRosterNamesForTest returns the routing names tenantID's voice loop
// reported for its session-start roster. Test-only.
func (m *Manager) LiveRosterNamesForTest(tenantID uuid.UUID) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	as := m.active[tenantID]
	if as == nil {
		return nil
	}
	return append([]string(nil), as.rosterNames...)
}

// DeactivateStandInForTest runs one whole deactivation of characterID in
// tenantID's session, with the caller's still predicate — the seam through which
// [Manager.standInHeard] spares a Stand-in that was switched back on after the
// words that would have stepped it back. Test-only.
func (m *Manager) DeactivateStandInForTest(tenantID, characterID uuid.UUID, reason string, still func(wirenpc.StandIn) bool) {
	m.mu.Lock()
	as := m.active[tenantID]
	m.mu.Unlock()
	if as != nil {
		m.deactivateStandIn(as, characterID, reason, still)
	}
}

// PlanningTombstoneTTL is how long an ended Planning Call stays readable, so a
// test can age one past it. Test-only.
const PlanningTombstoneTTL = planningTombstoneTTL

// AgePlanningTombstoneForTest moves the end of tenantID's remembered Planning
// Call d further into the past, standing in for d of wall-clock time passing.
// Test-only.
func (m *Manager) AgePlanningTombstoneForTest(tenantID uuid.UUID, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if last, ok := m.lastPlanning[tenantID]; ok {
		last.EndedAt = last.EndedAt.Add(-d)
		m.lastPlanning[tenantID] = last
	}
}

// PlanningTombstonesForTest reports how many ended Planning Calls the Manager
// still remembers, across all Tenants. Test-only.
func (m *Manager) PlanningTombstonesForTest() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.lastPlanning)
}

// AnyPlanningCall reports whether any Planning Call still holds its slot —
// including one in its end window. The slot is released last, after the usage
// flush, so "no planning call" is the tests' wait condition for "the call is
// over". Test-only.
func (m *Manager) AnyPlanningCall() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.planning) > 0
}

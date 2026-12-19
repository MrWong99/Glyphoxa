package main

import (
	"log/slog"

	"github.com/MrWong99/Glyphoxa/internal/session"
)

// voiceClaimPlane is the claim plane as a Voice Instance's claim loop uses
// it: the Voice Session side and the Planning Call side. *storage.Store
// satisfies it.
type voiceClaimPlane interface {
	session.IntentStore
	session.PlanningClaimStore
}

// newVoiceWorkerClaimLoop builds the claim loop of a Voice Instance over mgr,
// with its cadence read from the environment.
//
// The loop is given the planning side of the plane whatever planningPlane
// says: every claim-plane worker expires the Planning Call offers nobody
// claimed and purges settled planning rows, so their retention does not
// depend on calls being switched on. The switch decides whether the instance
// claims and hosts calls, and that is decided where mgr is built: the loop
// claims an offer only over a Manager that was given a Planning Call runner.
// Here the switch only gates the cadence check, which is about claiming.
func newVoiceWorkerClaimLoop(store voiceClaimPlane, mgr *session.Manager, instanceID string, metrics session.PlanningClaimMetrics, planningPlane bool, getenv func(string) string, log *slog.Logger) *session.ClaimLoop {
	claimCfg := voiceClaimLoopConfig(getenv)
	warnClaimCadence(claimCfg, log)
	loop := session.NewClaimLoop(store, mgr, instanceID, log, claimCfg)
	if planningPlane {
		warnPlanningClaimCadence(claimCfg, log)
	}
	loop.SetPlanning(store, metrics)
	return loop
}

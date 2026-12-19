package session_test

import (
	"errors"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/session"
)

// The Planning Call sentinels are their own conditions: the RPC layer tells
// "a planning call is running" from "a voice session is running", and "no
// planning call" from "no voice session", by errors.Is on exactly these.
func TestPlanningSentinelsAreDistinct(t *testing.T) {
	t.Parallel()
	for _, pair := range []struct {
		name string
		a, b error
	}{
		{"ErrPlanningCallActive vs ErrSessionActive", session.ErrPlanningCallActive, session.ErrSessionActive},
		{"ErrNoPlanningCall vs ErrNoActiveSession", session.ErrNoPlanningCall, session.ErrNoActiveSession},
		{"ErrPlanningCallActive vs ErrNoPlanningCall", session.ErrPlanningCallActive, session.ErrNoPlanningCall},
	} {
		if errors.Is(pair.a, pair.b) || errors.Is(pair.b, pair.a) {
			t.Errorf("%s: the two match under errors.Is", pair.name)
		}
	}
}

// The state and end-reason strings leave the process (the RPC layer maps the
// states onto the wire enum, the web matches the end-reason code), so their
// spelling is pinned.
func TestPlanningStateValues(t *testing.T) {
	t.Parallel()
	for got, want := range map[session.PlanningState]string{
		session.PlanningStateConnecting: "connecting",
		session.PlanningStateWaiting:    "waiting",
		session.PlanningStateLive:       "live",
		session.PlanningStateEnded:      "ended",
	} {
		if string(got) != want {
			t.Errorf("state %q, want %q", got, want)
		}
	}
	if session.PlanningEndStopped != "stopped" {
		t.Errorf("PlanningEndStopped = %q, want stopped", session.PlanningEndStopped)
	}
}

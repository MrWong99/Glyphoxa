package main

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/browsercall"
	"github.com/MrWong99/Glyphoxa/internal/session"
)

type stubDiscordPlanningControl struct {
	available bool
}

func (s stubDiscordPlanningControl) StartPlanningCall(context.Context, uuid.UUID, uuid.UUID, string, session.PlanningOptions) (session.PlanningCall, error) {
	return session.PlanningCall{}, session.ErrVoiceUnavailable
}

func (s stubDiscordPlanningControl) StopPlanningCall(context.Context, uuid.UUID) (session.PlanningCall, error) {
	return session.PlanningCall{}, session.ErrNoPlanningCall
}

func (s stubDiscordPlanningControl) PlanningCallStatus(uuid.UUID) (session.PlanningCall, bool) {
	return session.PlanningCall{}, false
}

func (s stubDiscordPlanningControl) PlanningAvailable() bool { return s.available }

// TestCombinedPlanningControl_BrowserAvailableWithoutDiscord pins ADR-0079:
// PlanningAvailable is true whenever a Browser Planning Call Hub is wired even
// when Discord voice planning is unavailable, while Discord-only
// StartPlanningCall still fails cleanly with ErrVoiceUnavailable.
func TestCombinedPlanningControl_BrowserAvailableWithoutDiscord(t *testing.T) {
	t.Parallel()
	hub := browsercall.NewHub(browsercall.Config{})

	for _, tc := range []struct {
		name  string
		inner *stubDiscordPlanningControl
	}{
		{"nil inner control", nil},
		{"inner reporting unavailable", &stubDiscordPlanningControl{available: false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctl := &combinedPlanningControl{browser: hub}
			if tc.inner != nil {
				ctl.inner = tc.inner
			}
			if !ctl.PlanningAvailable() {
				t.Fatal("PlanningAvailable() = false, want true when browser Hub is wired")
			}
			_, err := ctl.StartPlanningCall(t.Context(), uuid.New(), uuid.New(), "", session.PlanningOptions{ThreadID: uuid.New()})
			if !errors.Is(err, session.ErrVoiceUnavailable) {
				t.Fatalf("StartPlanningCall = %v, want ErrVoiceUnavailable", err)
			}
		})
	}
}

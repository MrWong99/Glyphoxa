package session_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
)

// TestStart_HandsTheLoopTheWebSearchAvailability pins the one link between the
// boot wiring and the session hydration (ADR-0071): Deps.WebSearchAvailable must
// reach the Config the loop runner is started with, since RunFromDB asks it
// whether to offer the Butler web_search. If the Manager stopped copying it, web
// search would be silently off for every Voice Session of the process, in the
// voice worker and in web/all alike, with every other test green.
func TestStart_HandsTheLoopTheWebSearchAvailability(t *testing.T) {
	start := func(t *testing.T, deps session.Deps) (func(context.Context, uuid.UUID) bool, uuid.UUID) {
		t.Helper()
		runner := newBlockingRunner()
		mgr := newManagerDeps(t, newFakeStore(), runner.run, true, deps)
		tenantID := uuid.New()
		if _, err := mgr.Start(context.Background(), tenantID, uuid.New(), ""); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _, _ = mgr.Stop(context.Background(), tenantID) })
		select {
		case <-runner.started:
		case <-time.After(2 * time.Second):
			t.Fatal("loop runner never started")
		}
		return runner.cfg().WebSearchAvailable, tenantID
	}

	t.Run("wired", func(t *testing.T) {
		var asked []uuid.UUID
		entitled := uuid.New()
		available, tenantID := start(t, session.Deps{
			WebSearchAvailable: func(_ context.Context, id uuid.UUID) bool {
				asked = append(asked, id)
				return id == entitled
			},
		})
		if available == nil {
			t.Fatal("the loop's Config carries no WebSearchAvailable: no Butler of this process is offered web search")
		}
		// It is the Deps func itself, not a stand-in: it answers per Tenant.
		if available(context.Background(), tenantID) {
			t.Error("a Tenant the resolver refuses was reported available")
		}
		if !available(context.Background(), entitled) {
			t.Error("a Tenant the resolver accepts was reported unavailable")
		}
		if len(asked) != 2 || asked[0] != tenantID || asked[1] != entitled {
			t.Errorf("the Deps func was asked %v, want [%s %s]", asked, tenantID, entitled)
		}
	})

	t.Run("not wired", func(t *testing.T) {
		// Web search off for the deployment: the Manager must not invent one.
		if available, _ := start(t, session.Deps{}); available != nil {
			t.Error("a Manager built without WebSearchAvailable handed the loop one")
		}
	})
}

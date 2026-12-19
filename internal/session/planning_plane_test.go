package session_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
)

// TestStopPlanningCallID_StopsTheMatchingCall: asked for the id of the Tenant's
// running call, it ends that call like StopPlanningCall does and frees the
// slot.
func TestStopPlanningCallID_StopsTheMatchingCall(t *testing.T) {
	calls := newCallRunner()
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	tenantID := uuid.New()
	call := startCall(t, mgr, calls, tenantID, uuid.New())

	ended, err := mgr.StopPlanningCallID(context.Background(), tenantID, call.ID)
	if err != nil {
		t.Fatalf("StopPlanningCallID: %v", err)
	}
	if ended.ID != call.ID || ended.State != session.PlanningStateEnded || ended.EndReason != session.PlanningEndStopped {
		t.Errorf("stopped call = %+v, want call %s ended with reason %q", ended, call.ID, session.PlanningEndStopped)
	}
	if !calls.wasCancelled() {
		t.Error("the stop did not cancel the call's loop")
	}
	if mgr.AnyPlanningCall() {
		t.Error("the call still holds its slot after the stop returned")
	}
	if last, ok := mgr.PlanningCallStatus(tenantID); !ok || last != ended {
		t.Errorf("status after the stop = (%+v, %v), want the returned snapshot %+v", last, ok, ended)
	}
}

// TestStopPlanningCallID_KeepsAnEarlierEndReason: a call that a policy already
// ended and that is still unwinding is waited for and keeps the policy's
// reason, as with StopPlanningCall.
func TestStopPlanningCallID_KeepsAnEarlierEndReason(t *testing.T) {
	calls := newCallRunner()
	calls.unwind = make(chan struct{})
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	tenantID := uuid.New()
	call := startCall(t, mgr, calls, tenantID, uuid.New())

	const reason = "idle_no_audio: nobody spoke"
	calls.spec().End(reason)
	waitUntil(t, "the policy end to cancel the loop", calls.wasCancelled)

	stopped := make(chan session.PlanningCall, 1)
	go func() {
		ended, err := mgr.StopPlanningCallID(context.Background(), tenantID, call.ID)
		if err != nil {
			t.Errorf("StopPlanningCallID: %v", err)
		}
		stopped <- ended
	}()
	select {
	case ended := <-stopped:
		t.Fatalf("StopPlanningCallID returned %+v while the loop was still unwinding", ended)
	case <-time.After(30 * time.Millisecond):
	}
	close(calls.unwind)

	if ended := <-stopped; ended.State != session.PlanningStateEnded || ended.EndReason != reason {
		t.Errorf("call stopped after its policy end = %+v, want ended with the policy's reason %q", ended, reason)
	}
}

// TestStopPlanningCallID_ReturnsTheTombstoneOfAnEndedCall: asked for a call
// that is already over, it answers what is remembered of that call, with its
// real end reason, and no error.
func TestStopPlanningCallID_ReturnsTheTombstoneOfAnEndedCall(t *testing.T) {
	calls := newCallRunner()
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	tenantID := uuid.New()
	call := startCall(t, mgr, calls, tenantID, uuid.New())

	const reason = "spend_cap_hard: estimated spend crossed the hard cap"
	calls.spec().End(reason)
	tombstone := waitCallOver(t, mgr, tenantID)

	got, err := mgr.StopPlanningCallID(context.Background(), tenantID, call.ID)
	if err != nil {
		t.Fatalf("StopPlanningCallID for an ended call: %v, want its tombstone", err)
	}
	if got != tombstone || got.ID != call.ID || got.EndReason != reason {
		t.Errorf("StopPlanningCallID for an ended call = %+v, want the tombstone %+v", got, tombstone)
	}
}

// TestStopPlanningCallID_LeavesADifferentCallRunning: a caller that still holds
// the id of an earlier call must not stop the Tenant's next one.
func TestStopPlanningCallID_LeavesADifferentCallRunning(t *testing.T) {
	calls := newCallRunner()
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	tenantID := uuid.New()
	first := startCall(t, mgr, calls, tenantID, uuid.New())
	if _, err := mgr.StopPlanningCall(context.Background(), tenantID); err != nil {
		t.Fatalf("StopPlanningCall of the first call: %v", err)
	}

	second, err := mgr.StartPlanningCall(context.Background(), tenantID, uuid.New(), "", openCall())
	if err != nil {
		t.Fatalf("StartPlanningCall of the second call: %v", err)
	}
	waitUntil(t, "the second call's loop to run", func() bool { return calls.runCount() == 2 })

	for name, id := range map[string]uuid.UUID{"the earlier call's id": first.ID, "an unknown id": uuid.New()} {
		if _, err := mgr.StopPlanningCallID(context.Background(), tenantID, id); !errors.Is(err, session.ErrNoPlanningCall) {
			t.Errorf("StopPlanningCallID with %s = %v, want ErrNoPlanningCall", name, err)
		}
	}
	running, ok := mgr.PlanningCallStatus(tenantID)
	if !ok || running.ID != second.ID || running.State == session.PlanningStateEnded || running.EndReason != "" {
		t.Errorf("the second call after stops aimed at other ids = (%+v, %v), want call %s still running", running, ok, second.ID)
	}

	// The second call was not marked either: stopped now, by its own id, it ends
	// as stopped and nothing earlier is on record.
	ended, err := mgr.StopPlanningCallID(context.Background(), tenantID, second.ID)
	if err != nil || ended.ID != second.ID || ended.EndReason != session.PlanningEndStopped {
		t.Errorf("StopPlanningCallID of the second call = (%+v, %v), want it ended as stopped", ended, err)
	}
}

// TestStopPlanningCallID_OtherTenant: a call is found only under its own
// Tenant.
func TestStopPlanningCallID_OtherTenant(t *testing.T) {
	calls := newCallRunner()
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	tenantID := uuid.New()
	call := startCall(t, mgr, calls, tenantID, uuid.New())

	if _, err := mgr.StopPlanningCallID(context.Background(), uuid.New(), call.ID); !errors.Is(err, session.ErrNoPlanningCall) {
		t.Errorf("StopPlanningCallID under another Tenant = %v, want ErrNoPlanningCall", err)
	}
	if calls.wasCancelled() {
		t.Error("a stop under another Tenant cancelled the call")
	}
	if running, ok := mgr.PlanningCallStatus(tenantID); !ok || running.ID != call.ID || running.State == session.PlanningStateEnded {
		t.Errorf("the call after a stop under another Tenant = (%+v, %v), want it running", running, ok)
	}
}

// TestStopPlanningCallID_NoneRunning: with nothing running and nothing
// remembered it says so.
func TestStopPlanningCallID_NoneRunning(t *testing.T) {
	mgr := planningManager(t, newFakeStore(), newCallRunner(), session.Deps{})
	if _, err := mgr.StopPlanningCallID(context.Background(), uuid.New(), uuid.New()); !errors.Is(err, session.ErrNoPlanningCall) {
		t.Errorf("StopPlanningCallID with none running = %v, want ErrNoPlanningCall", err)
	}
}

// TestStopPlanningCallID_CallerGivesUp: a stop whose ctx ends first returns
// that error; the call still ends in the background, as stopped.
func TestStopPlanningCallID_CallerGivesUp(t *testing.T) {
	calls := newCallRunner()
	calls.unwind = make(chan struct{})
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	tenantID := uuid.New()
	call := startCall(t, mgr, calls, tenantID, uuid.New())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := mgr.StopPlanningCallID(ctx, tenantID, call.ID); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("StopPlanningCallID with an expiring ctx = %v, want context.DeadlineExceeded", err)
	}
	close(calls.unwind)
	if ended := waitCallOver(t, mgr, tenantID); ended.EndReason != session.PlanningEndStopped {
		t.Errorf("call after the abandoned stop = %+v, want ended with reason %q", ended, session.PlanningEndStopped)
	}
}

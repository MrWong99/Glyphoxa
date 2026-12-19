package session_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// activityCall is a running Planning Call with a scripted "thinking" reader
// handed over the way the runner hands the Brain's.
type activityCall struct {
	t        *testing.T
	mgr      *session.Manager
	tenantID uuid.UUID
	bus      *voiceevent.Bus
	spec     session.PlanningSpec
	thinking atomic.Bool
}

func newActivityCall(t *testing.T) *activityCall {
	t.Helper()
	calls := newCallRunner()
	a := &activityCall{t: t, mgr: planningManager(t, newFakeStore(), calls, session.Deps{}), tenantID: uuid.New()}
	startCall(t, a.mgr, calls, a.tenantID, uuid.New())
	a.bus = calls.cfg().Bus
	a.spec = calls.spec()
	if a.spec.SetThinking == nil {
		t.Fatal("spec.SetThinking is nil: the runner has nowhere to hand the Brain's reader")
	}
	a.spec.SetThinking(a.thinking.Load)
	return a
}

func (a *activityCall) connect() {
	a.bus.Publish(voiceevent.ConnectionStateChanged{At: time.Now(), State: voiceevent.ConnectionConnected})
}

func (a *activityCall) routed(turnID string) {
	a.bus.Publish(voiceevent.AddressRouted{At: time.Now(), TurnID: turnID, Text: "who guards the docks"})
}

func (a *activityCall) spoke(turnID string) {
	a.bus.Publish(voiceevent.SpeakRequested{At: time.Now(), TurnID: turnID, Text: "Hello."})
}

func (a *activityCall) ended(turnID string) {
	a.bus.Publish(voiceevent.TurnEnded{At: time.Now(), TurnID: turnID, Reason: voiceevent.TurnEndCompleted})
}

func (a *activityCall) want(when string, want session.PlanningActivity) {
	a.t.Helper()
	call, ok := a.mgr.PlanningCallStatus(a.tenantID)
	if !ok {
		a.t.Fatalf("%s: no call reported", when)
	}
	if call.Activity != want {
		a.t.Errorf("%s: activity = %q, want %q (state %q)", when, call.Activity, want, call.State)
	}
}

// TestPlanningCall_Activity: the status says what the Butler is doing. It is
// idle unless the call is live; thinking while the Brain's reader says so;
// answering while the Butler has an open turn and is not thinking; idle again
// when the turn ended.
func TestPlanningCall_Activity(t *testing.T) {
	a := newActivityCall(t)

	a.want("connecting", session.PlanningActivityIdle)
	a.thinking.Store(true)
	a.want("connecting, reader says thinking", session.PlanningActivityIdle)
	a.connect()
	a.want("waiting, reader says thinking", session.PlanningActivityIdle)

	// Somebody is heard: the turn opens, and the Brain thinks.
	a.routed("turn-1")
	a.want("heard, no answer text yet", session.PlanningActivityThinking)
	// The answer's first text: the Brain stops thinking, the turn is still open
	// while the answer is generated and spoken.
	a.thinking.Store(false)
	a.want("answer under way", session.PlanningActivityAnswering)
	a.ended("turn-1")
	a.want("turn ended", session.PlanningActivityIdle)

	// Thinking wins over an open turn: a follow-up was heard while the last
	// answer is still being spoken.
	a.routed("turn-2")
	a.thinking.Store(true)
	a.routed("turn-3")
	a.want("follow-up heard during an answer", session.PlanningActivityThinking)
	a.thinking.Store(false)
	a.ended("turn-2")
	a.want("one of two turns ended", session.PlanningActivityAnswering)
	a.ended("turn-3")
	a.want("both turns ended", session.PlanningActivityIdle)

	// An end nobody opened, and a second end of the same turn, change nothing.
	a.ended("turn-3")
	a.ended("never-opened")
	a.want("stray turn ends", session.PlanningActivityIdle)
}

// TestPlanningCall_ActivityOfTheButlersOwnSpeech: the opening line is a turn
// the Butler speaks unasked. It reads as answering, never as thinking.
func TestPlanningCall_ActivityOfTheButlersOwnSpeech(t *testing.T) {
	a := newActivityCall(t)
	a.connect()
	a.spoke("greeting")
	a.want("greeting", session.PlanningActivityAnswering)
	a.ended("greeting")
	a.want("greeting over", session.PlanningActivityIdle)
}

// TestPlanningCall_ActivityNeedsNoFirstAudio: a turn is open from its routing
// event to its TurnEnded, whatever else the bus carries and in whatever order.
// A FirstAudio that arrives after the turn ended does not reopen it, and a
// turn without an id (which no end could be matched to) is not tracked.
func TestPlanningCall_ActivityNeedsNoFirstAudio(t *testing.T) {
	a := newActivityCall(t)
	a.connect()
	a.routed("turn-1")
	a.want("routed, no audio yet", session.PlanningActivityAnswering)
	a.ended("turn-1")
	a.bus.Publish(voiceevent.FirstAudio{At: time.Now(), TurnID: "turn-1"})
	a.want("first audio after the end", session.PlanningActivityIdle)

	a.routed("")
	a.want("a turn without an id", session.PlanningActivityIdle)
}

// TestPlanningCall_ActivityClearsOnAReconnect: no turn survives a connection
// cycle. Should one ever lose its TurnEnded on the way, the next cycle does
// not start out answering.
func TestPlanningCall_ActivityClearsOnAReconnect(t *testing.T) {
	a := newActivityCall(t)
	a.connect()
	a.routed("turn-1")
	a.want("turn open", session.PlanningActivityAnswering)
	a.bus.Publish(voiceevent.ConnectionStateChanged{At: time.Now(), State: voiceevent.ConnectionConnecting})
	a.want("reconnecting", session.PlanningActivityIdle)
	a.connect()
	a.want("reconnected", session.PlanningActivityIdle)
}

// TestPlanningCall_ActivityIsIdleOnceEnded: an ended call is idle, in what the
// stop returns and in what is remembered of it, whatever its Brain and its
// turns were doing when it ended; and a reader handed over late is ignored.
func TestPlanningCall_ActivityIsIdleOnceEnded(t *testing.T) {
	a := newActivityCall(t)
	a.connect()
	a.routed("turn-1")
	a.thinking.Store(true)
	a.want("before the stop", session.PlanningActivityThinking)

	ended, err := a.mgr.StopPlanningCall(context.Background(), a.tenantID)
	if err != nil {
		t.Fatalf("StopPlanningCall: %v", err)
	}
	if ended.State != session.PlanningStateEnded || ended.Activity != session.PlanningActivityIdle {
		t.Errorf("stopped call = state %q activity %q, want ended and idle", ended.State, ended.Activity)
	}
	a.want("remembered after the end", session.PlanningActivityIdle)
	a.spec.SetThinking(func() bool { return true })
	a.want("after a reader handed over late", session.PlanningActivityIdle)
}

// TestPlanningCall_ActivityWithoutAReader: a runner that hands over no reader
// leaves the call answering or idle, never thinking.
func TestPlanningCall_ActivityWithoutAReader(t *testing.T) {
	calls := newCallRunner()
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{})
	tenantID := uuid.New()
	started := startCall(t, mgr, calls, tenantID, uuid.New())
	if started.Activity != session.PlanningActivityIdle {
		t.Errorf("activity of a call just started = %q, want idle", started.Activity)
	}
	bus := calls.cfg().Bus
	bus.Publish(voiceevent.AddressRouted{At: time.Now(), TurnID: "turn-1", Text: "hello"})
	if call, _ := mgr.PlanningCallStatus(tenantID); call.Activity != session.PlanningActivityAnswering {
		t.Errorf("activity with an open turn and no reader = %q, want answering", call.Activity)
	}
	// A nil reader is taken as none.
	calls.spec().SetThinking(nil)
	if call, _ := mgr.PlanningCallStatus(tenantID); call.Activity != session.PlanningActivityAnswering {
		t.Errorf("activity after a nil reader was handed over = %q, want answering", call.Activity)
	}
}

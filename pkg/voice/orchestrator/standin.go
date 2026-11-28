package orchestrator

import (
	"context"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// StandInCut is the [Reactor] that cuts a speaking Stand-in's turn the moment it
// is deactivated (ADR-0066) — the GM switched it off, its player spoke, or its
// consent was withdrawn. On a [voiceevent.StandInChanged] with Active=false it
// asks the [Floor] to yield ONLY if that Stand-in holds it ([Floor.YieldAgent]),
// and on an actual cut publishes [voiceevent.TurnEnded] with
// [voiceevent.TurnEndMute]. The mute reason is reused on purpose: the semantics
// are the same — a deliberate silence that commits the delivered sentences only
// (ADR-0012), never a [voiceevent.BargeDetected] — and it adds no new bounded
// metric value. An activation does nothing here.
//
// It is bound beside [MuteCut] (before the [Replier]) on the same barge-in
// floor; deactivating a Stand-in that is not the current holder is a no-op.
type StandInCut struct {
	floor *Floor
}

// NewStandInCut builds a stand-in-cut reactor over floor. floor must be non-nil.
func NewStandInCut(floor *Floor) *StandInCut {
	if floor == nil {
		panic("orchestrator.NewStandInCut: floor must not be nil")
	}
	return &StandInCut{floor: floor}
}

// Bind subscribes the reactor to [voiceevent.StandInChanged] on bus and returns
// the unsubscribe func. It implements [Reactor]; bus must be non-nil.
func (s *StandInCut) Bind(_ context.Context, bus *voiceevent.Bus) (cancel func()) {
	if bus == nil {
		panic("orchestrator.StandInCut.Bind: bus must not be nil")
	}
	return voiceevent.On(bus, func(e voiceevent.StandInChanged) {
		if e.Active {
			return // an activation never cuts a turn
		}
		if turnID, ok := s.floor.YieldAgent(e.CharacterID); ok {
			bus.Publish(voiceevent.TurnEnded{At: time.Now(), TurnID: turnID, Reason: voiceevent.TurnEndMute})
		}
	})
}

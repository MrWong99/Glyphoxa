package orchestrator_test

import (
	"context"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voicetest"
)

// TestStandInCut_DeactivationCutsHolder pins the Stand-in floor cut (ADR-0066): a
// StandInChanged{Active:false} for the Stand-in currently holding the floor
// cancels its turn and announces TurnEnded with the mute reason — whatever the
// deactivation reason — and never a BargeDetected.
func TestStandInCut_DeactivationCutsHolder(t *testing.T) {
	for _, reason := range []string{
		voiceevent.StandInReasonGM,
		voiceevent.StandInReasonPlayerSpoke,
		voiceevent.StandInReasonWithdrawn,
	} {
		t.Run(reason, func(t *testing.T) {
			h := voicetest.New(t)
			floor := orchestrator.NewFloor()
			parent := voiceevent.WithTurnID(context.Background(), "Ts")
			turnCtx, release, _ := floor.Take(parent, "pc-kira")
			defer release()

			t.Cleanup(orchestrator.NewStandInCut(floor).Bind(t.Context(), h.Bus))
			h.Bus.Publish(voiceevent.StandInChanged{CharacterID: "pc-kira", Name: "Kira", Active: false, Reason: reason})

			if turnCtx.Err() == nil {
				t.Fatal("deactivating the speaking Stand-in must cancel its turn ctx")
			}
			if floor.Active() {
				t.Fatal("deactivating the speaking Stand-in must free the floor")
			}
			voicetest.AssertEvent(t, h,
				func(e voiceevent.TurnEnded) bool { return e.TurnID == "Ts" && e.Reason == voiceevent.TurnEndMute },
				"turn.ended (mute) carrying the cut turn's TurnID",
			)
			voicetest.AssertNoEvent[voiceevent.BargeDetected](t, h)
		})
	}
}

// TestStandInCut_ActivationCutsNothing proves an activation never touches the
// floor, even when the activated Stand-in's id is the current holder's.
func TestStandInCut_ActivationCutsNothing(t *testing.T) {
	h := voicetest.New(t)
	floor := orchestrator.NewFloor()
	parent := voiceevent.WithTurnID(context.Background(), "Ta")
	turnCtx, release, _ := floor.Take(parent, "pc-kira")
	defer release()

	t.Cleanup(orchestrator.NewStandInCut(floor).Bind(t.Context(), h.Bus))
	h.Bus.Publish(voiceevent.StandInChanged{CharacterID: "pc-kira", Name: "Kira", Active: true, Reason: voiceevent.StandInReasonGM})

	if turnCtx.Err() != nil {
		t.Fatal("an activation must not cancel any turn")
	}
	if !floor.Active() {
		t.Fatal("an activation must leave the holder on the floor")
	}
	voicetest.AssertNoEvent[voiceevent.TurnEnded](t, h)
}

// TestStandInCut_IgnoresNonHolder proves deactivating a Stand-in that is not
// speaking never disturbs whoever holds the floor.
func TestStandInCut_IgnoresNonHolder(t *testing.T) {
	h := voicetest.New(t)
	floor := orchestrator.NewFloor()
	parent := voiceevent.WithTurnID(context.Background(), "Tb")
	turnCtx, release, _ := floor.Take(parent, "bart")
	defer release()

	t.Cleanup(orchestrator.NewStandInCut(floor).Bind(t.Context(), h.Bus))
	h.Bus.Publish(voiceevent.StandInChanged{CharacterID: "pc-kira", Name: "Kira", Active: false, Reason: voiceevent.StandInReasonGM})

	if turnCtx.Err() != nil {
		t.Fatal("deactivating a non-holder must not cancel the current holder's turn")
	}
	if !floor.Active() {
		t.Fatal("deactivating a non-holder must leave the current holder on the floor")
	}
	voicetest.AssertNoEvent[voiceevent.TurnEnded](t, h)
}

// TestNewStandInCut_Panics pins the wiring contract shared with the other floor
// reactors: a nil floor or bus is a programmer error.
func TestNewStandInCut_Panics(t *testing.T) {
	assertPanic := func(desc string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: expected panic, got none", desc)
			}
		}()
		fn()
	}
	assertPanic("nil floor", func() { orchestrator.NewStandInCut(nil) })
	assertPanic("nil bus", func() { orchestrator.NewStandInCut(orchestrator.NewFloor()).Bind(context.Background(), nil) })
}

// TestStandInCut_RegisterWiresOnBargeFloor pins the PRODUCTION wiring: the
// reactor is bound by Conversation.Register on the shared barge floor — with no
// mute view configured — so deactivating a Stand-in mid-turn cancels the turn the
// replier opened for it.
func TestStandInCut_RegisterWiresOnBargeFloor(t *testing.T) {
	h := voicetest.New(t)
	vadStage := orchestrator.NewVAD(h.Bus, &scriptedVAD{})
	sttStage := orchestrator.NewSTT(h.Bus, &recordingRecognizer{})
	ttsStage := orchestrator.NewTTS(h.Bus, &recordSynth{})

	cancelled := make(chan struct{})
	reply := func(ctx context.Context, _ voiceevent.AddressRouted, _ func(orchestrator.Reply) error) error {
		<-ctx.Done() // a turn still generating when the Stand-in is switched off
		close(cancelled)
		return ctx.Err()
	}
	conv := mustConversation(orchestrator.NewConversation(h.Bus, vadStage, sttStage, ttsStage,
		orchestrator.WithReply(orchestrator.ReplyStrategy{Stream: reply}),
		orchestrator.WithBargeIn(orchestrator.Barge{Confirm: 50 * time.Millisecond}),
	))
	t.Cleanup(conv.Register(t.Context()))

	h.Bus.Publish(voiceevent.AddressRouted{
		TurnID: "Tw", Text: "Kira, what do you think?",
		Target: voiceevent.AddressTarget{AgentID: "pc-kira", AgentRole: voiceevent.AgentRoleStandIn, Name: "Kira"},
	})
	waitFor(t, func() bool { return conv.Floor().Active() })

	h.Bus.Publish(voiceevent.StandInChanged{CharacterID: "pc-kira", Name: "Kira", Active: false, Reason: voiceevent.StandInReasonPlayerSpoke})

	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("deactivating the Stand-in did not cancel its turn — StandInCut is not bound by Register")
	}
	voicetest.AssertEvent(t, h,
		func(e voiceevent.TurnEnded) bool { return e.TurnID == "Tw" && e.Reason == voiceevent.TurnEndMute },
		"turn.ended (mute) for the cut Stand-in turn",
	)
}

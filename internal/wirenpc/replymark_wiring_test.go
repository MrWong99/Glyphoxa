package wirenpc

import (
	"io"
	"log/slog"
	"testing"

	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// TestCycleConversationDeps_CarriesReplyCompleteMark pins the hop from the
// session Config to one cycle's pipeline (#687): a switch the binary turns on
// but no cycle reads leaves every Voice Session on the pre-#687 follow-up
// round, with every parser test green.
func TestCycleConversationDeps_CarriesReplyCompleteMark(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	on := cycleConversationDeps(voiceevent.NewBus(), log, Config{ReplyCompleteMark: true}, nil, &fakeCyclePump{}, nil)
	if !on.replyCompleteMark {
		t.Error("Config{ReplyCompleteMark: true}: deps.replyCompleteMark = false, want true")
	}
	off := cycleConversationDeps(voiceevent.NewBus(), log, Config{}, nil, &fakeCyclePump{}, nil)
	if off.replyCompleteMark {
		t.Error("zero Config: deps.replyCompleteMark = true, want false (tests and rigs stay dark)")
	}
}

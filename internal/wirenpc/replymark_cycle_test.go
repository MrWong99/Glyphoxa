package wirenpc

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// TestBuildCycle_NPCEnginesFollowReplyCompleteMark pins the whole live hop of
// the #687 wiring, from the session Config through buildConversation to the
// request a Character NPC's turn sends: with Config.ReplyCompleteMark on, the
// granted remember_knowledge declares reply_complete; off, it does not. A
// buildConversation that builds its engines without the mark would leave the
// switch doing nothing in a live session while every helper test stays green.
func TestBuildCycle_NPCEnginesFollowReplyCompleteMark(t *testing.T) {
	for _, on := range []bool{true, false} {
		prov := &requestCapturingProvider{}
		orig := newLLM
		newLLM = func(string, string) (llm.Provider, error) { return prov, nil }

		flo := specFor("npc-flo", "Flo", "")
		flo.grants = []tool.Grant{{ToolName: "remember_knowledge"}}
		cfg := Config{
			Bus:               voiceevent.NewBus(),
			CampaignID:        uuid.New(),
			ReplyCompleteMark: on,
			npcs:              []npcSpec{flo},
		}
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		_, roster, release, err := buildCycle(cfg.Bus, log, cfg, &recordingSynth{}, &fakeCyclePump{}, nil)
		newLLM = orig
		if err != nil {
			t.Fatalf("buildCycle: %v", err)
		}
		route := voiceevent.AddressRouted{At: time.Now(), Text: "Flo, remember: I owe you two silver.", SpeakerID: "111",
			Target: voiceevent.AddressTarget{AgentID: "npc-flo", Name: "Flo"}}
		err = roster.replierFor(flo).ReplyStream()(context.Background(), route, func(orchestrator.Reply) error { return nil })
		release()
		if err != nil {
			t.Fatalf("ReplyStream: %v", err)
		}

		reqs := prov.requests()
		if len(reqs) == 0 {
			t.Fatalf("mark=%v: the provider was never called", on)
		}
		schema := ""
		for _, d := range reqs[0].Tools {
			if d.Name == "remember_knowledge" {
				schema = string(d.InputSchema)
			}
		}
		if schema == "" {
			t.Fatalf("mark=%v: request declared no remember_knowledge (tools: %+v)", on, reqs[0].Tools)
		}
		if declared := strings.Contains(schema, "reply_complete"); declared != on {
			t.Errorf("Config.ReplyCompleteMark=%v: reply_complete declared=%v (schema %s)", on, declared, schema)
		}
	}
}

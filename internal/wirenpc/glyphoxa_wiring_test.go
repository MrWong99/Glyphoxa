package wirenpc

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/retry"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

type captureGlyphoxaRunner struct {
	calls []tool.GlyphoxaCaller
}

func (c *captureGlyphoxaRunner) Execute(_ context.Context, caller tool.GlyphoxaCaller, _ string, _ json.RawMessage) (string, error) {
	c.calls = append(c.calls, caller)
	return "ok", nil
}

type scriptLLMProvider struct {
	step int
	tool string
}

func (p *scriptLLMProvider) Complete(_ context.Context, _ llm.Request) (<-chan llm.StreamEvent, error) {
	ch := make(chan llm.StreamEvent, 2)
	if p.step == 0 {
		ch <- llm.StreamEvent{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "tc1", Name: p.tool, Input: json.RawMessage(`{"target":"b","muted":true}`)}}
		ch <- llm.StreamEvent{Type: llm.EventDone, StopReason: "tool_use"}
	} else {
		ch <- llm.StreamEvent{Type: llm.EventText, Text: "Done."}
		ch <- llm.StreamEvent{Type: llm.EventDone, StopReason: "end_turn"}
	}
	p.step++
	close(ch)
	return ch, nil
}

func TestScopeGrants_DropsButlerOnlyFromNPCs(t *testing.T) {
	specs := []npcSpec{
		{
			agentID: "butler",
			role:    string(storage.AgentRoleButler),
			grants: []tool.Grant{
				{ToolName: "glyphoxa_help"},
				{ToolName: "list_proposals"},
				{ToolName: "create_npc"},
				{ToolName: "switch_scene"},
			},
		},
		{
			agentID: "npc",
			role:    string(storage.AgentRoleCharacter),
			grants: []tool.Grant{
				{ToolName: "glyphoxa_help"},
				{ToolName: "list_agents"},
				{ToolName: "list_proposals"},
				{ToolName: "create_npc"},
				{ToolName: "switch_scene"},
				{ToolName: "set_party_marker"},
			},
		},
	}

	scoped := scopeGrants(specs, false)
	if len(scoped[0].grants) != 4 {
		t.Errorf("butler grants = %+v, want all 4 preserved", scoped[0].grants)
	}
	if len(scoped[1].grants) != 2 {
		t.Errorf("npc grants = %+v, want only [glyphoxa_help list_agents]", scoped[1].grants)
	}
}

func TestEngineFactory_DirectWriteOnlyOnButler(t *testing.T) {
	run := func(role string) int {
		runner := &captureGlyphoxaRunner{}
		reg := tool.BuiltinRegistry(tool.Deps{GlyphoxaTools: runner})
		prov := &scriptLLMProvider{tool: "set_agent_mute"}
		eng := engineFactory(prov, reg, "en", observe.Discard{}, observe.ProviderGroq, retry.Policy{})(npcSpec{
			agentID: uuid.NewString(),
			role:    role,
			grants:  []tool.Grant{{ToolName: "set_agent_mute"}},
		})
		ctx := tool.WithGlyphoxaCaller(context.Background(), tool.GlyphoxaCaller{
			TenantID:   uuid.NewString(),
			CampaignID: uuid.NewString(),
			IsGM:       true,
			Surface:    tool.GlyphoxaSurfaceVoice,
		})
		if _, err := eng.Generate(ctx, []llm.Message{{Role: llm.RoleUser, Text: "mute"}}); err != nil {
			t.Fatalf("role=%s Generate: %v", role, err)
		}
		return len(runner.calls)
	}

	if got := run(string(storage.AgentRoleButler)); got != 1 {
		t.Errorf("butler direct-write calls = %d, want 1", got)
	}
	if got := run(string(storage.AgentRoleCharacter)); got != 0 {
		t.Errorf("character NPC direct-write calls = %d, want 0 (must stay refused)", got)
	}
	if got := run(voiceevent.AgentRoleStandIn); got != 0 {
		t.Errorf("stand-in direct-write calls = %d, want 0 (must stay refused)", got)
	}
}

type captureCallerEngine struct {
	got tool.GlyphoxaCaller
}

func (e *captureCallerEngine) Generate(ctx context.Context, _ []llm.Message) (string, error) {
	e.got = tool.GlyphoxaCallerFrom(ctx)
	return "ok", nil
}

func (e *captureCallerEngine) GenerateStream(ctx context.Context, _ []llm.Message, onText func(string) error) (string, error) {
	e.got = tool.GlyphoxaCallerFrom(ctx)
	if onText != nil {
		_ = onText("ok.")
	}
	return "ok.", nil
}

func TestRosterDepsForLive_TurnContextFailClosed(t *testing.T) {
	tenantID := uuid.New()
	campaignID := uuid.New()
	runTurn := func(role string, gmFn func(string) bool, speakerID string) tool.GlyphoxaCaller {
		d := conversationDeps{
			tenantID:   tenantID,
			campaignID: campaignID,
			gmSpeaker:  gmFn,
			log:        discard(),
		}
		capEng := &captureCallerEngine{}
		deps := rosterDepsForLive(d, func(npcSpec) agent.Engine { return capEng }, &muteSynth{}, 4)
		spec := npcSpec{agentID: uuid.NewString(), name: "TestAgent", role: role}
		replier := deps.replierFor(spec)
		err := replier.ReplyStream()(context.Background(), voiceevent.AddressRouted{
			TurnID:    "t1",
			SpeakerID: speakerID,
			Text:      "hi",
			Target:    voiceevent.AddressTarget{AgentID: spec.agentID, Name: spec.name},
		}, func(orchestrator.Reply) error { return nil })
		if err != nil {
			t.Fatalf("ReplyStream: %v", err)
		}
		return capEng.got
	}

	gmOnly := func(id string) bool { return id == "gm-1" }

	if c := runTurn(voiceevent.AgentRoleButler, gmOnly, "gm-1"); !c.IsGM || c.Surface != tool.GlyphoxaSurfaceVoice || c.TenantID != tenantID.String() || c.CampaignID != campaignID.String() {
		t.Errorf("butler GM turn caller = %+v, want IsGM=true Surface=voice tenant/campaign set", c)
	}
	if c := runTurn(voiceevent.AgentRoleButler, gmOnly, "player-1"); c.IsGM {
		t.Errorf("butler non-GM turn caller = %+v, want IsGM=false", c)
	}
	if c := runTurn(voiceevent.AgentRoleButler, nil, "gm-1"); c.IsGM {
		t.Errorf("butler nil gmSpeaker turn caller = %+v, want fail-closed IsGM=false", c)
	}
	if c := runTurn(voiceevent.AgentRoleCharacter, gmOnly, "gm-1"); c.IsGM {
		t.Errorf("character NPC turn caller = %+v, want IsGM=false even for GM speaker", c)
	}
	if c := runTurn(voiceevent.AgentRoleStandIn, gmOnly, "gm-1"); c.IsGM {
		t.Errorf("stand-in turn caller = %+v, want IsGM=false even for GM speaker", c)
	}
}

package planchat

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/glyphoxatools"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

type fakeSessionCtl struct{}

func (fakeSessionCtl) GetSessionState(context.Context, uuid.UUID, uuid.UUID) (glyphoxatools.SessionState, error) {
	return glyphoxatools.SessionState{Active: false}, nil
}

func (fakeSessionCtl) SwitchScene(context.Context, uuid.UUID, uuid.UUID, uuid.NullUUID) (glyphoxatools.SessionState, error) {
	return glyphoxatools.SessionState{Active: true}, nil
}

func (fakeSessionCtl) SetAgentMute(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) error {
	return nil
}

func (fakeSessionCtl) SetStandIn(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) error {
	return nil
}

func (fakeSessionCtl) SetRecording(_ context.Context, _, _ uuid.UUID, active bool) (glyphoxatools.RecordingState, error) {
	return glyphoxatools.RecordingState{RecordingID: uuid.NewString(), Active: active}, nil
}

func TestGlyphoxaTools_ChatGatingAndDirectWrite(t *testing.T) {
	tenantID, campaignID := uuid.New(), uuid.New()
	st := newFakeStore(campaignID)
	ms := newFakeManagementStore(tenantID, campaignID, st.butler)
	gxt := glyphoxatools.New(glyphoxatools.Deps{Session: fakeSessionCtl{}})
	eng, _, _ := newTestEngine(t, st, &scriptedProvider{},
		WithManagementStore(ms),
		WithGlyphoxaTools(gxt, true),
	)

	// GM greeting facts include all 9 newly added tools.
	gmFacts, err := eng.VoiceGreetingFacts(context.Background(), tenantID, ms.campaign)
	if err != nil {
		t.Fatalf("VoiceGreetingFacts GM: %v", err)
	}
	for _, want := range []string{
		"glyphoxa_help", "get_session_state", "list_highlights",
		"list_proposals", "switch_scene", "set_agent_mute", "set_standin", "set_party_marker", "set_recording",
	} {
		if !slices.Contains(gmFacts.Tools, want) {
			t.Errorf("GM greeting facts missing %q: %v", want, gmFacts.Tools)
		}
	}

	// Guest / non-GM ctx keeps glyphoxa_help (non-GM) and strictly withholds GM-only tools and get_session_state.
	guestFacts, err := eng.VoiceGreetingFacts(WithoutManagement(context.Background()), tenantID, ms.campaign)
	if err != nil {
		t.Fatalf("VoiceGreetingFacts guest: %v", err)
	}
	if !slices.Contains(guestFacts.Tools, "glyphoxa_help") {
		t.Errorf("guest greeting facts missing glyphoxa_help: %v", guestFacts.Tools)
	}
	for _, forbidden := range []string{
		"get_session_state", "list_proposals", "list_voices", "switch_scene", "set_agent_mute", "set_standin", "set_party_marker", "set_recording",
	} {
		if slices.Contains(guestFacts.Tools, forbidden) {
			t.Errorf("WithoutManagement leaked GM tool %q: %v", forbidden, guestFacts.Tools)
		}
	}

	// WithoutHighlights withholds list_highlights.
	noHLFacts, err := eng.VoiceGreetingFacts(WithoutHighlights(context.Background()), tenantID, ms.campaign)
	if err != nil {
		t.Fatalf("VoiceGreetingFacts no-highlights: %v", err)
	}
	if slices.Contains(noHLFacts.Tools, "list_highlights") {
		t.Errorf("WithoutHighlights leaked list_highlights: %v", noHLFacts.Tools)
	}

	// DirectWrite marker matches ReadOnly == false.
	svc := glyphoxatools.New(glyphoxatools.Deps{})
	caller := buildGlyphoxaCaller(tenantID, ms.campaign.ID, ms.agents[0].ID, true)
	helpTool := newGlyphoxaTool(svc, caller, glyphoxatools.ToolHelp)
	if !helpTool.ReadOnly() {
		t.Error("glyphoxa_help must be ReadOnly")
	}
	if _, ok := helpTool.(tool.DirectWrite); ok {
		t.Error("glyphoxa_help must not implement DirectWrite")
	}
	out, err := helpTool.Execute(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil || out == "" {
		t.Fatalf("glyphoxa_help execute: out=%q err=%v", out, err)
	}

	switchTool := newGlyphoxaTool(svc, caller, glyphoxatools.ToolSwitchScene)
	dw, ok := switchTool.(tool.DirectWrite)
	if !ok || !dw.DirectWrite() {
		t.Error("switch_scene wrapper must implement tool.DirectWrite")
	}
}

func TestOpenCall_PrepareSceneExecutesOnGMTurnAndWithholdsManagement(t *testing.T) {
	tenantID, campaignID := uuid.New(), uuid.New()
	st := newFakeStore(campaignID)
	st.grants = []storage.ToolGrant{
		{AgentID: st.butler.ID, ToolName: "prepare_scene", Surface: storage.GrantSurfaceChat},
	}
	ms := newFakeManagementStore(tenantID, campaignID, st.butler)
	prov := &scriptedProvider{scripts: [][]llm.StreamEvent{
		{
			{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "s1", Name: "prepare_scene", Input: json.RawMessage(`{"name":"Harbour"}`)}},
			{Type: llm.EventDone, StopReason: "tool_use"},
		},
		textDone("Saved the harbour scene."),
	}}
	gxt := glyphoxatools.New(glyphoxatools.Deps{Session: fakeSessionCtl{}})
	eng, _, _ := newTestEngine(t, st, prov,
		WithManagementStore(ms),
		WithGlyphoxaTools(gxt, true),
	)

	if _, err := eng.VoiceExchange(context.Background(), tenantID, ms.campaign, st.thread.ID,
		"Prepare the harbour scene.", &collectEvents{}, VoiceOptions{OpenToAll: true}); err != nil {
		t.Fatalf("VoiceExchange open GM turn: %v", err)
	}
	// First request must include prepare_scene and must NOT include GM management/session controls.
	req0Tools := make([]string, 0, len(prov.reqs[0].Tools))
	for _, d := range prov.reqs[0].Tools {
		req0Tools = append(req0Tools, d.Name)
	}
	if !slices.Contains(req0Tools, "prepare_scene") {
		t.Fatalf("GM open-call turn missing prepare_scene: %v", req0Tools)
	}
	for _, forbidden := range []string{
		"create_npc", "list_voices", "list_proposals", "get_session_state",
		"switch_scene", "set_agent_mute", "set_standin", "set_party_marker", "set_recording",
	} {
		if slices.Contains(req0Tools, forbidden) {
			t.Errorf("open call leaked GM-only tool %q: %v", forbidden, req0Tools)
		}
	}
	// prepare_scene actually executed (not refused by Loop.AllowButlerDirectWrite).
	if len(st.scenes) != 1 || st.scenes[0].Name != "Harbour" {
		t.Fatalf("prepare_scene did not execute on GM open-call turn: scenes=%+v", st.scenes)
	}

	// Non-GM open-call turn (WithoutScenes) withholds prepare_scene too.
	prov2 := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("Ask the GM.")}}
	eng2, _, _ := newTestEngine(t, st, prov2,
		WithManagementStore(ms),
		WithGlyphoxaTools(gxt, true),
	)
	if _, err := eng2.VoiceExchange(WithoutScenes(context.Background()), tenantID, ms.campaign, st.thread.ID,
		"Prepare a dragon scene.", &collectEvents{}, VoiceOptions{OpenToAll: true}); err != nil {
		t.Fatalf("VoiceExchange open non-GM turn: %v", err)
	}
	for _, d := range prov2.reqs[0].Tools {
		if d.Name == "prepare_scene" {
			t.Errorf("non-GM open-call turn must not declare prepare_scene")
		}
	}
}

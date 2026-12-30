package tool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// TestBuiltinRegistryRegistersKnowledgeTools pins that the built-in catalog is
// dice + the two read-only knowledge Tools (#296), regardless of whether their
// sources are wired — the grant editor's Tool list must be identical in every
// mode, so a GM toggling grants on the Campaign screen sees the same catalog the
// live session runs.
func TestBuiltinRegistryRegistersKnowledgeTools(t *testing.T) {
	reg := BuiltinRegistry(Deps{})
	want := []string{
		"create_character", "create_node", "create_npc",
		"dice",
		"get_campaign", "get_session_state", "glyphoxa_help",
		"kg_query",
		"list_agents", "list_characters", "list_highlights", "list_proposals", "list_scenes", "list_voices",
		"locate_entity",
		"manage_edge",
		"prepare_scene",
		"recap", "remember_knowledge",
		"set_agent_mute", "set_party_marker", "set_recording", "set_standin", "set_tool_grant", "switch_scene",
		"transcript_search",
		"update_agent", "update_campaign", "update_character", "update_node",
		"web_search", "whats_nearby",
	} // Tools() is Name-sorted
	got := reg.Tools()
	if len(got) != len(want) {
		names := make([]string, len(got))
		for i, tl := range got {
			names[i] = tl.Name()
		}
		t.Fatalf("registered %d tools (%v), want %d (%v)", len(got), names, len(want), want)
	}
	for i, name := range want {
		if got[i].Name() != name {
			t.Errorf("tool[%d] = %q, want %q", i, got[i].Name(), name)
		}
	}
	for _, forbidden := range []string{"delete_agent", "delete_character", "delete_scene", "delete_node"} {
		if _, ok := reg.Get(forbidden); ok {
			t.Errorf("destructive tool %q must never be registered in BuiltinRegistry (voice surface)", forbidden)
		}
	}
}

// TestKnowledgeToolsAreReadOnly pins ADR-0030: both knowledge Tools are read-only
// so the loop runs them inline (never the refused side-effecting path).
func TestKnowledgeToolsAreReadOnly(t *testing.T) {
	reg := BuiltinRegistry(Deps{})
	for _, name := range []string{"transcript_search", "kg_query", "recap", "locate_entity", "whats_nearby", "web_search"} {
		tl, ok := reg.Get(name)
		if !ok {
			t.Fatalf("%s not registered", name)
		}
		if !tl.ReadOnly() {
			t.Errorf("%s must be read-only (ADR-0030 inline execution)", name)
		}
	}
}

// TestKQQuerySupportsScope pins that kg_query exposes a scope editor (its NPC
// grant narrows to own_node vs the Butler's campaign) while transcript_search
// does not (campaign-scoped for everyone, no per-grant narrowing).
func TestKnowledgeToolsScopeDeclarations(t *testing.T) {
	reg := BuiltinRegistry(Deps{})
	kg, _ := reg.Get("kg_query")
	if !kg.SupportsScope() {
		t.Error("kg_query must support a scope (ADR-0029 own_node vs campaign)")
	}
	ts, _ := reg.Get("transcript_search")
	if ts.SupportsScope() {
		t.Error("transcript_search carries no per-grant scope")
	}
}

// TestNilSourceToolsReportUnavailable pins that with a zero Deps the Tools are
// still registered but their Execute returns an error result (fed back to the
// model, not a panic) — the standalone bench and grant-editor RPC path.
func TestNilSourceToolsReportUnavailable(t *testing.T) {
	reg := BuiltinRegistry(Deps{})
	args := json.RawMessage(`{"query":"anything"}`)
	for _, name := range []string{"transcript_search", "kg_query", "web_search"} {
		tl, _ := reg.Get(name)
		out, err := tl.Execute(context.Background(), args, nil)
		if err == nil {
			t.Errorf("%s with nil source should error, got %q", name, out)
			continue
		}
		if !strings.Contains(err.Error(), "unavailable") {
			t.Errorf("%s nil-source error = %q, want it to mention unavailable", name, err)
		}
	}
}

package wirenpc

import (
	"encoding/json"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// These pin the DB-rows → in-memory GrantSet hydration (#113) without a database:
// grantsFromRows is the pure mapping the live loop uses, so its output can be fed
// straight into a real GrantSet and its Declarations() (the grant-stripped list
// handed to the LLM) asserted.

// TestGrantsFromRows_DiceOnly: a single dice grant row hydrates into a GrantSet
// that declares exactly the dice Tool to the LLM.
func TestGrantsFromRows_DiceOnly(t *testing.T) {
	grants := grantsFromRows([]storage.ToolGrant{{ToolName: "dice"}})

	reg := tool.NewRegistry()
	reg.MustRegister(tool.NewDice())
	decls := tool.NewGrantSet(reg, grants...).Declarations()

	if len(decls) != 1 || decls[0].Name != "dice" {
		t.Fatalf("declared %+v, want exactly [dice]", decls)
	}
}

// TestGrantsFromRows_NoRowsDeclaresNothing is the AC2/AC3 core: an Agent with no
// grant rows is granted nothing, so the LLM is never shown a Tool. Removing the
// last grant row IS this case — the Tool is never declared to the model.
func TestGrantsFromRows_NoRowsDeclaresNothing(t *testing.T) {
	grants := grantsFromRows(nil)
	if len(grants) != 0 {
		t.Fatalf("no rows produced %d grants, want 0", len(grants))
	}

	reg := tool.NewRegistry()
	reg.MustRegister(tool.NewDice())
	if decls := tool.NewGrantSet(reg, grants...).Declarations(); len(decls) != 0 {
		t.Fatalf("agent with no grants declared %+v, want none (LLM shown no Tool)", decls)
	}
}

// TestGrantsFromRows_PreservesConfig: a grant's jsonb config becomes the
// in-memory Grant.Config (so scope can reach the Tool handler, ADR-0029), and a
// nil-config row maps to a nil Config (dice's shape).
func TestGrantsFromRows_PreservesConfig(t *testing.T) {
	cfg := json.RawMessage(`{"scope":"self"}`)
	grants := grantsFromRows([]storage.ToolGrant{
		{ToolName: "dice"},
		{ToolName: "remember_knowledge", Config: cfg},
	})
	if len(grants) != 2 {
		t.Fatalf("got %d grants, want 2", len(grants))
	}
	if grants[0].ToolName != "dice" || grants[0].Config != nil {
		t.Errorf("dice grant = %+v, want {dice <nil>}", grants[0])
	}
	got, ok := grants[1].Config.(json.RawMessage)
	if !ok {
		t.Fatalf("scoped Config type = %T, want json.RawMessage", grants[1].Config)
	}
	if string(got) != string(cfg) {
		t.Errorf("scoped Config = %q, want %q", got, cfg)
	}
}

// The scopeGrants tests pin the hard half of the Butler-only rule (ADR-0071):
// whatever rows sit in tool_agent_grant, a session's Roster only ever carries
// the grants its Agents may be offered.

func grantNames(spec npcSpec) []string {
	names := make([]string, 0, len(spec.grants))
	for _, g := range spec.grants {
		names = append(names, g.ToolName)
	}
	return names
}

func webSearchRoster() []npcSpec {
	return []npcSpec{
		{agentID: "bart", name: "Bart", role: "character", grants: []tool.Grant{
			{ToolName: "dice"}, {ToolName: tool.WebSearchName}, {ToolName: "kg_query", Config: json.RawMessage(`{"scope":"own_node"}`)},
		}},
		{agentID: "flo", name: "Flo", grants: []tool.Grant{{ToolName: tool.WebSearchName}}}, // role "" = character
		{agentID: "butler", name: "Glyphoxa", role: "butler", grants: []tool.Grant{
			{ToolName: "dice"}, {ToolName: "recap"}, {ToolName: tool.WebSearchName},
		}},
	}
}

// TestScopeGrants_CharacterKeepsWebSearchWhenOffered: ADR-0071 amendment
// allows Character NPCs to opt into web_search when a Search Backend resolves,
// and drops it for all agents (Characters and Butler) when offered=false.
func TestScopeGrants_CharacterKeepsWebSearchWhenOffered(t *testing.T) {
	offered := scopeGrants(webSearchRoster(), true)
	if names := grantNames(offered[0]); len(names) != 3 || names[0] != "dice" || names[1] != tool.WebSearchName || names[2] != "kg_query" {
		t.Errorf("offered=true: Character grants = %v, want [dice web_search kg_query]", names)
	}
	if string(offered[0].grants[2].Config.(json.RawMessage)) != `{"scope":"own_node"}` {
		t.Errorf("offered=true: a kept grant lost its config")
	}
	if names := grantNames(offered[1]); len(names) != 1 || names[0] != tool.WebSearchName {
		t.Errorf("offered=true: role-less Agent grants = %v, want [web_search]", names)
	}

	unoffered := scopeGrants(webSearchRoster(), false)
	if names := grantNames(unoffered[0]); len(names) != 2 || names[0] != "dice" || names[1] != "kg_query" {
		t.Errorf("offered=false: Character grants = %v, want [dice kg_query]", names)
	}
	if string(unoffered[0].grants[1].Config.(json.RawMessage)) != `{"scope":"own_node"}` {
		t.Errorf("offered=false: a kept grant lost its config")
	}
	if names := grantNames(unoffered[1]); len(names) != 0 {
		t.Errorf("offered=false: role-less Agent grants = %v, want none", names)
	}
}

// TestScopeGrants_StripsWebSearchWhenNotOffered: with no Search Backend for the
// Tenant the Butler's grant is dropped too, so the model is never shown a Tool
// that could only answer "isn't set up".
func TestScopeGrants_StripsWebSearchWhenNotOffered(t *testing.T) {
	got := scopeGrants(webSearchRoster(), false)
	if names := grantNames(got[2]); len(names) != 2 || names[0] != "dice" || names[1] != "recap" {
		t.Errorf("Butler grants = %v, want [dice recap]", names)
	}
}

// TestScopeGrants_KeepsButlerGrantWhenOffered: the Butler keeps web_search when
// a backend resolves, and the function never touches its input.
func TestScopeGrants_KeepsButlerGrantWhenOffered(t *testing.T) {
	in := webSearchRoster()
	got := scopeGrants(in, true)
	if names := grantNames(got[2]); len(names) != 3 || names[2] != tool.WebSearchName {
		t.Errorf("Butler grants = %v, want web_search kept", names)
	}
	if got[2].role != "butler" || got[2].agentID != "butler" || got[0].name != "Bart" {
		t.Error("scopeGrants changed something other than grants")
	}
	// Pure: the caller's specs still hold every original grant.
	if len(in[0].grants) != 3 || len(in[1].grants) != 1 || len(in[2].grants) != 3 {
		t.Errorf("scopeGrants modified its input: %v %v %v", grantNames(in[0]), grantNames(in[1]), grantNames(in[2]))
	}
	if again := scopeGrants(in, false); len(grantNames(again[2])) != 2 || len(in[2].grants) != 3 {
		t.Error("a second narrowing must not see or cause changes in the input")
	}
	if empty := scopeGrants(nil, true); len(empty) != 0 {
		t.Errorf("scopeGrants(nil) = %v", empty)
	}
}

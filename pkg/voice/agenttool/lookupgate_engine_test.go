package agenttool_test

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agenttool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

// countingSearcher is a tool.WebSearcher that counts its calls.
type countingSearcher struct {
	mu      sync.Mutex
	queries []string
}

func (s *countingSearcher) SearchWeb(_ context.Context, query string) (tool.WebSearchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries = append(s.queries, query)
	return tool.WebSearchResult{
		Answer:  "Grappling is part of the Unarmed Strike.",
		Sources: []tool.WebSearchSource{{Title: "Grapple 5e", URL: "https://arcaneeye.com/x"}},
	}, nil
}

func (s *countingSearcher) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queries)
}

// butlerGrants builds the Butler's GrantSet over a registry holding dice,
// web_search (over src) and a stand-in for a campaign read Tool. withSearch
// decides whether web_search is GRANTED; it is registered either way, as in the
// built-in registry.
func butlerGrants(t *testing.T, src tool.WebSearcher, withSearch bool) *tool.GrantSet {
	t.Helper()
	reg := tool.NewRegistry()
	reg.MustRegister(tool.NewDiceWithRand(rand.New(rand.NewPCG(1, 2))))
	reg.MustRegister(tool.NewWebSearch(src))
	reg.MustRegister(tool.NewRecap(nil))
	grants := []tool.Grant{{ToolName: "dice"}, {ToolName: "recap"}}
	if withSearch {
		grants = append(grants, tool.Grant{ToolName: tool.WebSearchName})
	}
	return tool.NewGrantSet(reg, grants...)
}

func toolNames(req llm.Request) []string {
	names := make([]string, 0, len(req.Tools))
	for _, d := range req.Tools {
		names = append(names, d.Name)
	}
	return names
}

// TestEngine_WebSearchDeclaredOnlyOnLookupIntent pins the lookup gate
// (ADR-0071): a Butler granted web_search has it declared ONLY on a turn whose
// latest utterance asks for a lookup. On a plain question the model is never
// shown the Tool, so it cannot send a campaign name to the Search Backend.
func TestEngine_WebSearchDeclaredOnlyOnLookupIntent(t *testing.T) {
	t.Run("plain question: not declared, not callable", func(t *testing.T) {
		src := &countingSearcher{}
		// The model tries to search anyway; the loop must refuse the call.
		prov := &scriptedProvider{steps: []step{
			{calls: []llm.ToolCall{{ID: "t1", Name: "web_search", Input: json.RawMessage(`{"query":"Lady Veyra"}`)}}, stop: "tool_use"},
			{text: "I have no record of her.", stop: "end_turn"},
		}}
		eng := agenttool.NewEngine(prov, butlerGrants(t, src, true), "butler", "m", 256, 0)
		if _, err := eng.Generate(context.Background(), []llm.Message{
			{Role: llm.RoleSystem, Text: "You are Glyphoxa."},
			{Role: llm.RoleUser, Text: "GM: Glyphoxa, who is Lady Veyra?"},
		}); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		reqs := prov.requests()
		if got := toolNames(reqs[0]); !reflect.DeepEqual(got, []string{"recap"}) {
			t.Errorf("declared tools = %v, want [recap] (no web_search, no dice)", got)
		}
		if src.count() != 0 {
			t.Errorf("an undeclared web_search ran %d time(s): a campaign name left the platform", src.count())
		}
	})

	t.Run("lookup ask: declared and runs", func(t *testing.T) {
		src := &countingSearcher{}
		prov := &scriptedProvider{steps: []step{
			{calls: []llm.ToolCall{{ID: "t1", Name: "web_search", Input: json.RawMessage(`{"query":"grappling rules 2024"}`)}}, stop: "tool_use"},
			{text: "Per arcaneeye.com, grappling is part of the Unarmed Strike.", stop: "end_turn"},
		}}
		eng := agenttool.NewEngine(prov, butlerGrants(t, src, true), "butler", "m", 256, 0)
		got, err := eng.Generate(context.Background(), []llm.Message{
			{Role: llm.RoleSystem, Text: "You are Glyphoxa."},
			{Role: llm.RoleUser, Text: "GM: Glyphoxa, look up how grappling works."},
		})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if !strings.Contains(got, "arcaneeye.com") {
			t.Errorf("reply = %q", got)
		}
		reqs := prov.requests()
		if got := toolNames(reqs[0]); !reflect.DeepEqual(got, []string{"recap", "web_search"}) {
			t.Errorf("declared tools = %v, want [recap web_search] (dice stays gated)", got)
		}
		if src.count() != 1 {
			t.Errorf("searches = %d, want 1", src.count())
		}
	})

	t.Run("streaming path is gated the same way", func(t *testing.T) {
		for utterance, want := range map[string][]string{
			"GM: who is Lady Veyra?":         {"recap"},
			"GM: search for the fall rules.": {"recap", "web_search"},
		} {
			prov := &scriptedProvider{steps: []step{{text: "Fine.", stop: "end_turn"}}}
			eng := agenttool.NewEngine(prov, butlerGrants(t, &countingSearcher{}, true), "butler", "m", 256, 0)
			if _, err := eng.GenerateStream(context.Background(), []llm.Message{{Role: llm.RoleUser, Text: utterance}}, func(string) error { return nil }); err != nil {
				t.Fatalf("GenerateStream: %v", err)
			}
			if got := toolNames(prov.requests()[0]); !reflect.DeepEqual(got, want) {
				t.Errorf("%q: declared tools = %v, want %v", utterance, got, want)
			}
		}
	})

	t.Run("an earlier lookup does not arm a later plain turn", func(t *testing.T) {
		prov := &scriptedProvider{steps: []step{{text: "She rules the city.", stop: "end_turn"}}}
		eng := agenttool.NewEngine(prov, butlerGrants(t, &countingSearcher{}, true), "butler", "m", 256, 0)
		if _, err := eng.Generate(context.Background(), []llm.Message{
			{Role: llm.RoleUser, Text: "GM: look up how grappling works."},
			{Role: llm.RoleAssistant, Text: "It is part of the Unarmed Strike."},
			{Role: llm.RoleUser, Text: "GM: and who is Lady Veyra?"},
		}); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if got := toolNames(prov.requests()[0]); !reflect.DeepEqual(got, []string{"recap"}) {
			t.Errorf("declared tools = %v, want [recap]", got)
		}
	})

	t.Run("campaign language selects the cue table", func(t *testing.T) {
		const de = "SL: Glyphoxa, schlag bitte nach, wie Ringen funktioniert."
		for lang, want := range map[string][]string{"de-DE": {"recap", "web_search"}, "en": {"recap"}} {
			prov := &scriptedProvider{steps: []step{{text: "Gern.", stop: "end_turn"}}}
			eng := agenttool.NewEngine(prov, butlerGrants(t, &countingSearcher{}, true), "butler", "m", 256, 0, agenttool.WithLanguage(lang))
			if _, err := eng.Generate(context.Background(), []llm.Message{{Role: llm.RoleUser, Text: de}}); err != nil {
				t.Fatalf("Generate: %v", err)
			}
			if got := toolNames(prov.requests()[0]); !reflect.DeepEqual(got, want) {
				t.Errorf("language %q: declared tools = %v, want %v", lang, got, want)
			}
		}
	})

	t.Run("lookup and dice intent together declare both", func(t *testing.T) {
		src := &countingSearcher{}
		prov := &scriptedProvider{steps: []step{
			{calls: []llm.ToolCall{
				{ID: "t1", Name: "web_search", Input: json.RawMessage(`{"query":"fall damage rules"}`)},
				{ID: "t2", Name: "dice", Input: json.RawMessage(`{"count":2,"sides":6}`)},
			}, stop: "tool_use"},
			{text: "Fall damage is a d6 per ten feet.", stop: "end_turn"},
		}}
		eng := agenttool.NewEngine(prov, butlerGrants(t, src, true), "butler", "m", 256, 0)
		if _, err := eng.Generate(context.Background(), []llm.Message{
			{Role: llm.RoleUser, Text: "GM: look up fall damage and roll 2d6."},
		}); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if got := toolNames(prov.requests()[0]); !reflect.DeepEqual(got, []string{"dice", "recap", "web_search"}) {
			t.Errorf("declared tools = %v, want all three", got)
		}
		if src.count() != 1 {
			t.Errorf("searches = %d, want 1", src.count())
		}
	})
}

// TestEngine_NoWebSearchGrantIsByteIdentical pins that the lookup gate changes
// NOTHING for an Agent without the web_search grant (every Character NPC, and a
// Butler whose GM unticked it): for the same script, the requests the provider
// receives are identical to those of an Engine built over a registry that has
// never heard of web_search, lookup wording or not.
func TestEngine_NoWebSearchGrantIsByteIdentical(t *testing.T) {
	legacyGrants := func() *tool.GrantSet {
		reg := tool.NewRegistry()
		reg.MustRegister(tool.NewDiceWithRand(rand.New(rand.NewPCG(1, 2))))
		reg.MustRegister(tool.NewRecap(nil))
		return tool.NewGrantSet(reg, tool.Grant{ToolName: "dice"}, tool.Grant{ToolName: "recap"})
	}
	script := func() *scriptedProvider {
		return &scriptedProvider{steps: []step{
			{calls: []llm.ToolCall{{ID: "t1", Name: "dice", Input: json.RawMessage(`{"count":1,"sides":20}`)}}, stop: "tool_use"},
			{text: "You rolled it.", stop: "end_turn"},
		}}
	}
	for _, utterance := range []string{
		"GM: look up how grappling works.",
		"GM: search the web and roll a d20.",
		"GM: who is Lady Veyra?",
		"GM: roll a d20.",
	} {
		msgs := []llm.Message{{Role: llm.RoleSystem, Text: "You are Glyphoxa."}, {Role: llm.RoleUser, Text: utterance}}

		legacy, gated := script(), script()
		src := &countingSearcher{}
		wantText, err := agenttool.NewEngine(legacy, legacyGrants(), "butler", "m", 256, 0).Generate(context.Background(), msgs)
		if err != nil {
			t.Fatalf("%q legacy: %v", utterance, err)
		}
		gotText, err := agenttool.NewEngine(gated, butlerGrants(t, src, false), "butler", "m", 256, 0).Generate(context.Background(), msgs)
		if err != nil {
			t.Fatalf("%q: %v", utterance, err)
		}
		if gotText != wantText {
			t.Errorf("%q: reply = %q, want %q", utterance, gotText, wantText)
		}
		want, err := json.Marshal(legacy.requests())
		if err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(gated.requests())
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("%q: provider requests differ without the web_search grant\n got: %s\nwant: %s", utterance, got, want)
		}
		if src.count() != 0 {
			t.Errorf("%q: an ungranted web_search ran", utterance)
		}
	}
}

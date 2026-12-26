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

// countingSearcher is a tool.WebSearcher that counts its calls. A non-nil
// result replaces the default grappling answer.
type countingSearcher struct {
	mu      sync.Mutex
	queries []string
	result  *tool.WebSearchResult
}

func (s *countingSearcher) SearchWeb(_ context.Context, query string) (tool.WebSearchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries = append(s.queries, query)
	if s.result != nil {
		return *s.result, nil
	}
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

	t.Run("ungated Character NPC: declared and callable on plain question", func(t *testing.T) {
		src := &countingSearcher{}
		prov := &scriptedProvider{steps: []step{
			{calls: []llm.ToolCall{{ID: "t1", Name: "web_search", Input: json.RawMessage(`{"query":"Core Keeper Azeos boss"}`)}}, stop: "tool_use"},
			{text: "Azeos is found in Azeos' Wilderness.", stop: "end_turn"},
		}}
		eng := agenttool.NewEngine(prov, butlerGrants(t, src, true), "npc-1", "m", 256, 0,
			agenttool.WithWebSearchLookupGate(false))
		if _, err := eng.Generate(context.Background(), []llm.Message{
			{Role: llm.RoleSystem, Text: "You are a Core Keeper guide."},
			{Role: llm.RoleUser, Text: "Player: Where do I find Azeos?"},
		}); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		reqs := prov.requests()
		if got := toolNames(reqs[0]); !reflect.DeepEqual(got, []string{"recap", "web_search"}) {
			t.Errorf("declared tools = %v, want [recap web_search]", got)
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

// TestEngine_SearchedAnswerSurvivesTheDiceGuard pins the turn on which BOTH
// gates arm (ADR-0071): a rules lookup about a roll ("look up how death saving
// throws work"). The searched answer names numbers, and the invented-roll guard
// counts a bare 1..100 integer as a narrated die. A number the web result itself
// holds is not an invented roll: the reply must reach the table unchanged, with
// no forced-dice regeneration throwing away a search the table waited and paid
// for.
func TestEngine_SearchedAnswerSurvivesTheDiceGuard(t *testing.T) {
	for _, tc := range []struct {
		name, lang, utterance, answer, reply string
	}{
		{
			"death saving throws", "en",
			"GM: Glyphoxa, look up how death saving throws work.",
			"You succeed on a 10 or higher. Three successes make you stable.",
			"Per dndbeyond.com, you succeed on a 10 or higher, and three successes make you stable.",
		},
		{
			"concentration DC", "en",
			"GM: Glyphoxa, look up the DC for a concentration saving throw.",
			"The DC is 10 or half the damage taken, whichever is higher.",
			"Per dndbeyond.com, the DC is 10 or half the damage taken.",
		},
		{
			// The page spells the number, the Butler says the digit.
			"spelled on the page, digit in the reply", "en",
			"GM: search what you roll for grappling.",
			"The target makes a saving throw against eight plus your Strength modifier.",
			"Per dndbeyond.com, the save DC is 8 plus your Strength modifier.",
		},
		{
			"german", "de",
			"SL: Glyphoxa, schlag nach, wie Initiative funktioniert.",
			"Jeder würfelt einen W20 und addiert seinen Geschicklichkeitsmodifikator; bei Gleichstand ab 15 entscheidet die SL.",
			"Laut dndbeyond.com würfelt jeder einen W20 plus Geschicklichkeit; ab 15 entscheidet bei Gleichstand die SL.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &countingSearcher{result: &tool.WebSearchResult{
				Answer:  tc.answer,
				Sources: []tool.WebSearchSource{{Title: "Rules", URL: "https://www.dndbeyond.com/x"}},
			}}
			prov := &scriptedProvider{steps: []step{
				{calls: []llm.ToolCall{{ID: "t1", Name: "web_search", Input: json.RawMessage(`{"query":"rules question"}`)}}, stop: "tool_use"},
				{text: tc.reply, stop: "end_turn"},
				// Only reached if the guard regenerates: the forced dice round.
				{calls: []llm.ToolCall{{ID: "t2", Name: "dice", Input: json.RawMessage(`{"count":1,"sides":20}`)}}, stop: "tool_use"},
				{text: "You rolled it.", stop: "end_turn"},
			}}
			eng := agenttool.NewEngine(prov, butlerGrants(t, src, true), "butler", "m", 256, 0, agenttool.WithLanguage(tc.lang))
			var streamed strings.Builder
			got, err := eng.GenerateStream(context.Background(), []llm.Message{
				{Role: llm.RoleSystem, Text: "You are Glyphoxa."},
				{Role: llm.RoleUser, Text: tc.utterance},
			}, func(d string) error { streamed.WriteString(d); return nil })
			if err != nil {
				t.Fatalf("GenerateStream: %v", err)
			}
			if strings.TrimSpace(got) != tc.reply {
				t.Errorf("reply = %q, want the searched answer %q", got, tc.reply)
			}
			if strings.TrimSpace(streamed.String()) != tc.reply {
				t.Errorf("spoken = %q, want the searched answer", streamed.String())
			}
			reqs := prov.requests()
			if len(reqs) != 2 {
				t.Fatalf("provider requests = %d, want 2 (search round, answer round): the guard regenerated", len(reqs))
			}
			// Both gates did arm: this is the turn the guard runs on.
			if names := toolNames(reqs[0]); !reflect.DeepEqual(names, []string{"dice", "recap", "web_search"}) {
				t.Fatalf("declared tools = %v, want dice, recap and web_search", names)
			}
			if src.count() != 1 {
				t.Errorf("searches = %d, want 1", src.count())
			}
		})
	}
}

// TestEngine_DiceGuardStillCatchesAnInventedRollAfterASearch pins the other
// side: a search does not switch the invented-roll guard off. Only numbers the
// web result holds are excused; a roll the model made up on a turn that also
// searched is still regenerated with the dice Tool forced.
func TestEngine_DiceGuardStillCatchesAnInventedRollAfterASearch(t *testing.T) {
	forcedDice := func(t *testing.T, reqs []llm.Request) {
		t.Helper()
		if len(reqs) != 4 {
			t.Fatalf("provider requests = %d, want 4 (search, invented answer, forced dice, narration)", len(reqs))
		}
		if tc := reqs[2].ToolChoice; tc.Mode != llm.ToolChoiceTool || tc.Tool != "dice" {
			t.Errorf("regeneration tool choice = %+v, want dice forced", tc)
		}
		// A retry about a die never searches (and bills) again.
		if names := toolNames(reqs[2]); !reflect.DeepEqual(names, []string{"dice", "recap"}) {
			t.Errorf("regeneration declared %v, want [dice recap]", names)
		}
	}
	// The seeded dice Tool's d20 result, so the regenerated narration can name it.
	rolled := func(t *testing.T) string {
		t.Helper()
		out, err := tool.NewDiceWithRand(rand.New(rand.NewPCG(1, 2))).Execute(context.Background(), json.RawMessage(`{"count":1,"sides":20}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	t.Run("a number the web result does not hold", func(t *testing.T) {
		src := &countingSearcher{result: &tool.WebSearchResult{
			Answer:  "Fall damage is 1d6 for every 10 feet fallen.",
			Sources: []tool.WebSearchSource{{Title: "Falling", URL: "https://www.dndbeyond.com/x"}},
		}}
		prov := &scriptedProvider{steps: []step{
			{calls: []llm.ToolCall{{ID: "t1", Name: "web_search", Input: json.RawMessage(`{"query":"fall damage rules"}`)}}, stop: "tool_use"},
			{text: "Fall damage is 1d6 for every 10 feet. You rolled a 4.", stop: "end_turn"},
			{calls: []llm.ToolCall{{ID: "t2", Name: "dice", Input: json.RawMessage(`{"count":1,"sides":20}`)}}, stop: "tool_use"},
			{text: "The dice say: " + rolled(t), stop: "end_turn"},
		}}
		eng := agenttool.NewEngine(prov, butlerGrants(t, src, true), "butler", "m", 256, 0)
		got, err := eng.Generate(context.Background(), []llm.Message{
			{Role: llm.RoleUser, Text: "GM: look up fall damage and roll a d20."},
		})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		forcedDice(t, prov.requests())
		if strings.Contains(got, "rolled a 4") {
			t.Errorf("the invented roll was spoken: %q", got)
		}
		if src.count() != 1 {
			t.Errorf("searches = %d, want 1", src.count())
		}
	})

	t.Run("a number the model put into its own query", func(t *testing.T) {
		// The query is echoed in the result's frame line. It is the model's own
		// text, not the web's, so it excuses nothing.
		src := &countingSearcher{result: &tool.WebSearchResult{
			Answer:  "Initiative is a Dexterity check.",
			Sources: []tool.WebSearchSource{{Title: "Initiative", URL: "https://www.dndbeyond.com/x"}},
		}}
		prov := &scriptedProvider{steps: []step{
			{calls: []llm.ToolCall{{ID: "t1", Name: "web_search", Input: json.RawMessage(`{"query":"initiative roll 17"}`)}}, stop: "tool_use"},
			{text: "Initiative is a Dexterity check. You got a 17.", stop: "end_turn"},
			{calls: []llm.ToolCall{{ID: "t2", Name: "dice", Input: json.RawMessage(`{"count":1,"sides":20}`)}}, stop: "tool_use"},
			{text: "The dice say: " + rolled(t), stop: "end_turn"},
		}}
		eng := agenttool.NewEngine(prov, butlerGrants(t, src, true), "butler", "m", 256, 0)
		if _, err := eng.Generate(context.Background(), []llm.Message{
			{Role: llm.RoleUser, Text: "GM: look up how initiative works."},
		}); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		forcedDice(t, prov.requests())
	})

	t.Run("a search that came back with a notice excuses nothing", func(t *testing.T) {
		src := &countingSearcher{result: &tool.WebSearchResult{Notice: "I've reached the web search limit for this session, after 30 searches."}}
		prov := &scriptedProvider{steps: []step{
			{calls: []llm.ToolCall{{ID: "t1", Name: "web_search", Input: json.RawMessage(`{"query":"initiative rules"}`)}}, stop: "tool_use"},
			{text: "I could not search, but your initiative is 30.", stop: "end_turn"},
			{calls: []llm.ToolCall{{ID: "t2", Name: "dice", Input: json.RawMessage(`{"count":1,"sides":20}`)}}, stop: "tool_use"},
			{text: "The dice say: " + rolled(t), stop: "end_turn"},
		}}
		eng := agenttool.NewEngine(prov, butlerGrants(t, src, true), "butler", "m", 256, 0)
		if _, err := eng.Generate(context.Background(), []llm.Message{
			{Role: llm.RoleUser, Text: "GM: look up how initiative works."},
		}); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		forcedDice(t, prov.requests())
	})
}

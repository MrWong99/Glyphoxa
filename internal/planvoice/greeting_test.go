package planvoice

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/planchat"
)

// fullBelt is every chat tool of the default grants.
var fullBelt = []string{"appearances_of", "find_node", "list_scenes", "prepare_scene", "propose_knowledge", "recap", "search_transcripts"}

// The opening line with the whole belt granted, spelled out in both languages:
// a greeting that names the Butler, what it can do, and what to say.
func TestGreeting_FullBelt(t *testing.T) {
	const en = "Hello, I am Glyphoxa, here to help you plan. " +
		"I can look up what was said in past sessions, search the campaign wiki, tell you when someone last came up, " +
		"summarise recent sessions, note things down for approval, and prepare scenes. " +
		"You could say: What happened last session? Or: Help me prepare a scene."
	const de = "Hallo, ich bin Glyphoxa und helfe dir bei der Vorbereitung. " +
		"Ich kann in vergangenen Sessions nachschlagen, im Kampagnen-Wiki suchen, das letzte Auftreten einer Figur finden, " +
		"die letzten Sessions zusammenfassen, Dinge zur Freigabe notieren und Szenen vorbereiten. " +
		"Sag zum Beispiel: Was ist in der letzten Session passiert? Oder: Hilf mir, eine Szene vorzubereiten."
	if got := Greeting("en", "Glyphoxa", fullBelt); got != en {
		t.Errorf("English greeting:\n got: %s\nwant: %s", got, en)
	}
	if got := Greeting("de", "Glyphoxa", fullBelt); got != de {
		t.Errorf("German greeting:\n got: %s\nwant: %s", got, de)
	}
}

// A campaign language starting with "de" is greeted in German, every other one
// in English.
func TestGreeting_LanguageFollowsTheCampaign(t *testing.T) {
	for _, lang := range []string{"de", "de-DE", "DE-at", " de "} {
		if got := Greeting(lang, "Glyphoxa", fullBelt); !strings.HasPrefix(got, "Hallo, ich bin Glyphoxa") {
			t.Errorf("language %q greeted with %q, want German", lang, got)
		}
	}
	for _, lang := range []string{"en", "en-GB", "", "fr", "nl"} {
		if got := Greeting(lang, "Glyphoxa", fullBelt); !strings.HasPrefix(got, "Hello, I am Glyphoxa") {
			t.Errorf("language %q greeted with %q, want English", lang, got)
		}
	}
}

// The Butler offers ONLY what its granted chat tools can do: a capability
// whose tool is not in the list is neither named nor suggested.
func TestGreeting_ListsOnlyGrantedCapabilities(t *testing.T) {
	for _, lang := range []string{"en", "de"} {
		german := isGerman(lang)
		for _, c := range capabilities {
			can, starter := c.canEN, c.starterEN
			if german {
				can, starter = c.canDE, c.starterDE
			}
			alone := Greeting(lang, "Glyphoxa", []string{c.tool})
			if !strings.Contains(alone, can) || !strings.Contains(alone, starter) {
				t.Errorf("%s: with only %s granted the greeting lacks its phrase or starter: %s", lang, c.tool, alone)
			}
			var others []string
			for _, o := range capabilities {
				// recap and search_transcripts share a starter; granting one
				// rightly offers it.
				if o.tool != c.tool && o.starterEN != c.starterEN {
					others = append(others, o.tool)
				}
			}
			without := Greeting(lang, "Glyphoxa", others)
			if strings.Contains(without, can) || strings.Contains(without, starter) {
				t.Errorf("%s: without %s the greeting still offers it: %s", lang, c.tool, without)
			}
		}
	}
}

// Reading the list of scenes is not preparing one, and a tool name the
// greeting does not know (a later addition to the belt) is ignored.
func TestGreeting_ListScenesAloneAndUnknownToolsOfferNothing(t *testing.T) {
	got := Greeting("en", "Glyphoxa", []string{"list_scenes", "some_future_tool"})
	if strings.Contains(got, "scene") {
		t.Errorf("greeting offers scenes without prepare_scene: %s", got)
	}
	if got != Greeting("en", "Glyphoxa", nil) {
		t.Errorf("greeting with only unknown tools differs from the one with none: %s", got)
	}
}

// A Butler with no tools at all still greets, says what it is there for and
// offers two things to say; a Butler whose name could not be read greets
// without one.
func TestGreeting_NoToolsAndNoName(t *testing.T) {
	const en = "Hello, I am Glyphoxa, here to help you plan. " +
		"Tell me what you are working on, and we will think it through together. " +
		"You could say: Give me three ideas for the next session. Or: Help me plan how the next session opens."
	if got := Greeting("en", "Glyphoxa", nil); got != en {
		t.Errorf("toolless greeting:\n got: %s\nwant: %s", got, en)
	}
	const de = "Hallo, ich bin Glyphoxa und helfe dir bei der Vorbereitung. " +
		"Erzähl mir, woran du arbeitest, und wir denken es gemeinsam durch. " +
		"Sag zum Beispiel: Gib mir drei Ideen für die nächste Session. Oder: Hilf mir, den Einstieg in die nächste Session zu planen."
	if got := Greeting("de", "Glyphoxa", nil); got != de {
		t.Errorf("toolless German greeting:\n got: %s\nwant: %s", got, de)
	}
	if got := Greeting("en", "  ", []string{"recap"}); !strings.HasPrefix(got, "Hello, I am here to help you plan. I can summarise recent sessions.") {
		t.Errorf("nameless greeting = %s", got)
	}
	if got := Greeting("de", "", []string{"recap"}); !strings.HasPrefix(got, "Hallo, ich helfe dir bei der Vorbereitung. Ich kann die letzten Sessions zusammenfassen.") {
		t.Errorf("nameless German greeting = %s", got)
	}
}

// One capability gets a filler so there are two things to say; a few get three
// starters; from four on the capability sentence is long and two follow it.
func TestGreeting_OffersTwoOrThreeStarters(t *testing.T) {
	cases := []struct {
		granted []string
		want    int
	}{
		{nil, 2},
		{[]string{"propose_knowledge"}, 2},
		{[]string{"recap", "search_transcripts"}, 2}, // they share a starter; a filler joins it
		{[]string{"recap", "find_node", "appearances_of"}, 3},
		{[]string{"recap", "find_node", "appearances_of", "prepare_scene"}, 2},
		{fullBelt, 2},
	}
	for _, tc := range cases {
		for lang, lead := range map[string]string{"en": "You could say: ", "de": "Sag zum Beispiel: "} {
			got := Greeting(lang, "Glyphoxa", tc.granted)
			_, starters, ok := strings.Cut(got, lead)
			if !ok {
				t.Fatalf("%s %v: greeting has no starters: %s", lang, tc.granted, got)
			}
			or := " Or: "
			if lang == "de" {
				or = " Oder: "
			}
			if n := len(strings.Split(starters, or)); n != tc.want {
				t.Errorf("%s %v: %d starters, want %d: %s", lang, tc.granted, n, tc.want, starters)
			}
		}
	}
}

// Whatever is granted, the opening line stays short enough to listen to: it
// is spoken before the caller has said a word.
func TestGreeting_StaysUnderSixtyWordsForEveryBelt(t *testing.T) {
	for mask := range 1 << len(capabilities) {
		var granted []string
		for i, c := range capabilities {
			if mask&(1<<i) != 0 {
				granted = append(granted, c.tool)
			}
		}
		for _, lang := range []string{"en", "de"} {
			got := Greeting(lang, "Glyphoxa", granted)
			if got == "" {
				t.Fatalf("%s %v: empty greeting", lang, granted)
			}
			if n := len(strings.Fields(got)); n > 60 {
				t.Errorf("%s %v: %d words, want at most 60: %s", lang, granted, n, got)
			}
		}
	}
}

// The Brain's opening line is worded from what the engine reports for this
// Butler: its name and its usable chat tools. Wording it asks no model, starts
// no exchange, and does not count as having greeted — that is the voice
// loop's to report once the line was heard.
func TestBrainGreeting_NamesTheButlerAndItsGrantedTools(t *testing.T) {
	eng := newFakeEngine()
	eng.facts = planchat.GreetingFacts{ButlerName: "Alfred", Tools: []string{"find_node", "recap"}}
	cfg := testConfig(eng)
	cfg.Campaign.Language = "de-DE"
	b := newTestBrain(cfg)

	want := Greeting("de", "Alfred", []string{"find_node", "recap"})
	if got := b.Greeting(context.Background()); got != want {
		t.Errorf("greeting:\n got: %s\nwant: %s", got, want)
	}
	if !strings.Contains(want, "Alfred") || strings.Contains(want, "Szenen") {
		t.Fatalf("the expected greeting itself is off: %s", want)
	}
	if n := len(eng.seen()); n != 0 {
		t.Errorf("wording the greeting started %d exchanges", n)
	}
	if b.greeted.Load() {
		t.Error("wording the greeting marked the call greeted")
	}
	if planchat.ScenesWithheld(eng.factsCtx[0]) {
		t.Error("a GM-only call read its greeting facts with the Scene tools withheld")
	}
}

// A call open to all reads its facts the way its exchanges run — without the
// Scene tools — so the Butler does not offer to prepare scenes there.
func TestBrainGreeting_OpenToAllReadsFactsWithoutScenes(t *testing.T) {
	eng := newFakeEngine()
	eng.facts = planchat.GreetingFacts{ButlerName: "Alfred", Tools: []string{"find_node"}}
	cfg := testConfig(eng)
	cfg.OpenToAll = true
	b := newTestBrain(cfg)

	b.Greeting(context.Background())
	if !planchat.ScenesWithheld(eng.factsCtx[0]) {
		t.Error("an open call read its greeting facts with the Scene tools available")
	}
}

// When the facts cannot be read the Butler still greets, with the generic line
// in the campaign's language — and without offering scenes in a call that
// withholds them.
func TestBrainGreeting_FallsBackToTheGenericLine(t *testing.T) {
	for _, tc := range []struct {
		language string
		want     string
	}{
		{"en", "Hello, I am here to help you plan. I can look up what happened in past sessions, find things in your campaign wiki, give you a recap, note things down for you to approve, and prepare scenes. You could ask: what happened last session? Or: when did a certain character last come up? Or just tell me what you want to prepare."},
		{"de", "Hallo, ich helfe dir bei der Vorbereitung. Ich kann nachschlagen, was in vergangenen Sessions passiert ist, Einträge in eurem Kampagnen-Wiki finden, eine Zusammenfassung geben, Dinge zur Freigabe notieren und Szenen vorbereiten. Frag mich zum Beispiel: Was ist in der letzten Session passiert? Oder: Wann kam eine bestimmte Figur zuletzt vor? Oder sag einfach, was du vorbereiten möchtest."},
	} {
		eng := newFakeEngine()
		eng.factsErr = errors.New("db down")
		cfg := testConfig(eng)
		cfg.Campaign.Language = tc.language
		if got := newTestBrain(cfg).Greeting(context.Background()); got != tc.want {
			t.Errorf("%s fallback:\n got: %s\nwant: %s", tc.language, got, tc.want)
		}
		if got := StaticGreeting(tc.language); got != tc.want {
			t.Errorf("StaticGreeting(%q) = %s", tc.language, got)
		}

		cfg.OpenToAll = true
		open := newTestBrain(cfg).Greeting(context.Background())
		if open == "" || strings.Contains(open, "scenes") || strings.Contains(open, "Szenen") {
			t.Errorf("%s fallback of an open call = %q, want a greeting that does not offer scenes", tc.language, open)
		}
	}
}

// A facts read that hangs does not keep the caller waiting: past its bound the
// generic line is spoken.
func TestBrainGreeting_ASlowReadFallsBack(t *testing.T) {
	eng := newFakeEngine()
	eng.factsHang = true
	b := newTestBrain(testConfig(eng))
	b.factsTimeout = 10 * time.Millisecond

	done := make(chan string, 1)
	go func() { done <- b.Greeting(context.Background()) }()
	select {
	case got := <-done:
		if got != StaticGreeting("en") {
			t.Errorf("greeting after a hung read = %s, want the generic line", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Greeting did not return while its facts read hung")
	}
}

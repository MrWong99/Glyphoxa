package sttterms_test

import (
	"slices"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/sttterms"
)

func TestCollect_PriorityDedupeAndCommonWords(t *testing.T) {
	t.Parallel()
	got := sttterms.Collect(sttterms.Input{
		Language: "en",
		Agents: []sttterms.AgentEntry{
			{Name: "Glyphoxa", Aliases: []string{"Butler"}, IsButler: true},
			{Name: "Bart", Aliases: []string{"Barkeep", "great"}},
			{Name: "Gesa", Aliases: []string{"bart", "Alchemist"}},
		},
		Characters: []sttterms.CharacterEntry{
			{Name: "Kaelen", Aliases: []string{"Kael"}, StandInReady: false},
			{Name: "Lyra", Aliases: []string{"Starweaver"}, StandInReady: true},
		},
		Nodes: []sttterms.NodeEntry{
			{Name: "Neverwinter"},
			{Name: "Bart"}, // duplicate of NPC
			{Name: "Shadowfell Cult", GMPrivate: true},
			{Name: "Sword Coast"}, // duplicate of Map
		},
		Scenes: []string{"Taverne", "great", "Bart"}, // "great" common word, "Bart" dup
		Maps: []sttterms.MapEntry{
			{Name: "Sword Coast"},
			{Name: "taverne"}, // duplicate of Scene
			{Name: "Schmiede", GMPrivate: true},
		},
		IncludePrivate: true,
	})

	want := []string{
		"Bart", "Gesa", "Glyphoxa", // 1: cast then butler
		"Lyra",                           // 2: stand-in ready PC
		"Barkeep", "Alchemist", "Butler", // 3: cast aliases then butler aliases ("great" common word, "bart" dup)
		"Kaelen",             // 4a: remaining PC names ("Lyra" dup)
		"Kael", "Starweaver", // 4b: PC aliases
		"Taverne",                 // 5: scenes ("great" common word, "Bart" dup)
		"Sword Coast", "Schmiede", // 6: maps ("taverne" dup)
		"Neverwinter", "Shadowfell Cult", // 7: KG nodes ("Sword Coast" dup)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Collect = %v\nwant    = %v", got, want)
	}
}

func TestCollect_ExcludesGMPrivateWhenGuest(t *testing.T) {
	t.Parallel()
	got := sttterms.Collect(sttterms.Input{
		Language: "en",
		Agents: []sttterms.AgentEntry{
			{Name: "Bart", Aliases: []string{"Barkeep"}},
			{Name: "Lord Malakor", Aliases: []string{"The Betrayer"}, GMPrivate: true},
			{Name: "Glyphoxa", IsButler: true},
		},
		Characters: []sttterms.CharacterEntry{
			{Name: "Lyra"},
		},
		Nodes: []sttterms.NodeEntry{
			{Name: "Prancing Pony", GMPrivate: false},
			{Name: "Secret Cult Lair", GMPrivate: true},
			{Name: "Traitor Plot", GMPrivate: true},
		},
		// Even if a caller accidentally supplies Scenes or GM-private Maps with
		// IncludePrivate=false, Collect must never emit them.
		Scenes: []string{"Secret Ambush", "Final Boss Room"},
		Maps: []sttterms.MapEntry{
			{Name: "Bree Region", GMPrivate: false},
			{Name: "Hidden Trap Dungeon", GMPrivate: true},
		},
		IncludePrivate: false,
	})

	for _, secret := range []string{"Lord Malakor", "The Betrayer", "Secret Cult Lair", "Traitor Plot", "Secret Ambush", "Final Boss Room", "Hidden Trap Dungeon"} {
		if slices.Contains(got, secret) {
			t.Errorf("guest keyterms leaked GM-private term %q in %v", secret, got)
		}
	}
	want := []string{"Bart", "Glyphoxa", "Barkeep", "Lyra", "Bree Region", "Prancing Pony"}
	if !slices.Equal(got, want) {
		t.Fatalf("guest Collect = %v, want %v", got, want)
	}
}

func TestLanguageCode(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"":      "",
		"  ":    "",
		"en":    "en",
		"de-DE": "de",
		"EN_US": "en",
		"fr-CA": "fr",
	}
	for in, want := range cases {
		if got := sttterms.LanguageCode(in); got != want {
			t.Errorf("LanguageCode(%q) = %q, want %q", in, got, want)
		}
	}
}

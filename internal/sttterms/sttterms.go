// Package sttterms collects prioritized Campaign recognition keyterms shared by
// live voice sessions (internal/wirenpc) and off-session web dictation
// (VoiceService.TranscribeAudio, ADR-0077, ADR-0078).
//
// Keeping one collector guarantees that NPC names, Player Character names,
// aliases, Scene names, Map names, and prominent Knowledge Graph Node names
// follow identical filtering (case-insensitive deduplication and common-word
// exclusion via [address.IsCommonWord]) and enforces the Campaign Guest secrecy
// boundary: when [Input.IncludePrivate] is false, GM-private KG Nodes, Agents
// linked to GM-private Nodes, and GM-only Scenes are never emitted.
package sttterms

import (
	"strings"

	"github.com/MrWong99/Glyphoxa/pkg/voice/address"
)

// AgentEntry describes one Campaign Agent (Character NPC or Butler) for
// keyterm collection.
type AgentEntry struct {
	Name      string
	Aliases   []string
	IsButler  bool
	GMPrivate bool
}

// CharacterEntry describes one Player Character for keyterm collection.
type CharacterEntry struct {
	Name         string
	Aliases      []string
	StandInReady bool
}

// NodeEntry describes one Knowledge Graph Node for keyterm collection.
type NodeEntry struct {
	Name      string
	GMPrivate bool
}

// MapEntry describes one Campaign Map for keyterm collection.
type MapEntry struct {
	Name      string
	GMPrivate bool
}

// Input carries the Campaign vocabulary sources for [Collect].
type Input struct {
	Agents     []AgentEntry
	Characters []CharacterEntry
	Nodes      []NodeEntry
	// Scenes lists prepared Campaign Scene names (GM-only prep, ADR-0072).
	// Skipped unconditionally when IncludePrivate is false (defense-in-depth
	// for the Campaign Guest secrecy invariant, ADR-0078).
	Scenes []string
	// Maps lists Campaign Maps for keyterm collection (ADR-0060). Any Map
	// marked GMPrivate is skipped unconditionally when IncludePrivate is false
	// (defense-in-depth for the Campaign Guest secrecy invariant, ADR-0078);
	// callers should also omit Maps entirely for guests lacking maps.read.
	Maps []MapEntry
	// Language is the Campaign Language (used to exclude everyday words via
	// address.IsCommonWord so the recognizer does not rewrite common words into
	// proper nouns).
	Language string
	// IncludePrivate controls whether GM-private KG Nodes, GM-private Agents,
	// GM-private Maps, and GM-only Scenes may appear in the collected keyterms.
	// MUST be false for Campaign Guests (security invariant, ADR-0077, ADR-0078).
	IncludePrivate bool
}

// Collect returns prioritized Campaign keyterms, most important first so any
// downstream provider cap keeps the highest-value names:
//
//  1. Cast NPC names, then the Butler's name;
//  2. Stand-in-ready Player Character names;
//  3. Cast NPC aliases, then the Butler's aliases;
//  4. Remaining Player Character names, then their aliases;
//  5. Prepared Campaign Scene names (only when [Input.IncludePrivate] is true);
//  6. Campaign Map names;
//  7. Prominent Knowledge Graph Node names.
//
// Placing Scenes and Maps ahead of the full Knowledge Graph list ensures small,
// curated GM Voice Desk targets ("Szene <Name>", "Party nach <Map>") fit inside
// provider keyterm caps even in large campaigns with hundreds of KG Nodes.
//
// Terms that are empty, duplicates (case-insensitive), or everyday words of
// [Input.Language] ([address.IsCommonWord]) are excluded. When
// [Input.IncludePrivate] is false, any entry marked GMPrivate and all Scenes
// are skipped.
func Collect(in Input) []string {
	var terms []string
	seen := make(map[string]struct{})
	add := func(candidates ...string) {
		for _, c := range candidates {
			c = strings.TrimSpace(c)
			key := strings.ToLower(c)
			if _, dup := seen[key]; dup || c == "" || address.IsCommonWord(in.Language, c) {
				continue
			}
			seen[key] = struct{}{}
			terms = append(terms, c)
		}
	}

	visitAgents := func(visit func(AgentEntry)) {
		for _, butlerPass := range []bool{false, true} {
			for _, a := range in.Agents {
				if a.IsButler != butlerPass {
					continue
				}
				if a.GMPrivate && !in.IncludePrivate {
					continue
				}
				visit(a)
			}
		}
	}

	// 1. Cast NPC names, then Butler name.
	visitAgents(func(a AgentEntry) { add(a.Name) })
	// 2. Stand-in-ready Character names.
	for _, c := range in.Characters {
		if c.StandInReady {
			add(c.Name)
		}
	}
	// 3. Cast NPC aliases, then Butler aliases.
	visitAgents(func(a AgentEntry) { add(a.Aliases...) })
	// 4. All Player Character names, then aliases.
	for _, c := range in.Characters {
		add(c.Name)
	}
	for _, c := range in.Characters {
		add(c.Aliases...)
	}
	// 5. Campaign Scene names (GM-only prep; never emitted for guests).
	if in.IncludePrivate {
		add(in.Scenes...)
	}
	// 6. Campaign Map names (strictly filtered when !IncludePrivate).
	for _, m := range in.Maps {
		if m.GMPrivate && !in.IncludePrivate {
			continue
		}
		add(m.Name)
	}
	// 7. Knowledge Graph Node names (strictly filtered when !IncludePrivate).
	for _, n := range in.Nodes {
		if n.GMPrivate && !in.IncludePrivate {
			continue
		}
		add(n.Name)
	}
	return terms
}

// LanguageCode reduces a BCP-47 language tag to its lowercase primary subtag
// ("de-DE" -> "de", "en_US" -> "en"). Empty stays empty (auto-detect).
func LanguageCode(language string) string {
	language = strings.ToLower(strings.TrimSpace(language))
	if i := strings.IndexAny(language, "-_"); i >= 0 {
		language = language[:i]
	}
	return language
}

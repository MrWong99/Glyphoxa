package wirenpc

import (
	"slices"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/sttterms"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	stteleven "github.com/MrWong99/Glyphoxa/pkg/voice/stt/elevenlabs"
)

// sttHints are one Voice Session's recognition hints (#701, ADR-0042 amendment
// 2026-11-22). They are resolved ONCE per session ([resolveSTTHints]) and handed
// to both STT transports — the batch client at construction and every realtime
// dial — so an utterance is transcribed with the same hints whichever path it
// takes. The zero value sends nothing: the pre-#701 requests.
type sttHints struct {
	// terms are the names at the table by priority ([sessionSTTTerms]), already
	// through the adapter's sanitiser and caps.
	terms []string
	// language pins recognition to the Campaign Language; "" is auto-detect.
	language string
}

// clientOptions are the hints as the batch client's construction options.
func (h sttHints) clientOptions() []stteleven.Option {
	var opts []stteleven.Option
	if len(h.terms) > 0 {
		opts = append(opts, stteleven.WithTerms(h.terms))
	}
	if h.language != "" {
		opts = append(opts, stteleven.WithLanguage(h.language))
	}
	return opts
}

// streamOptions are the same hints as a stream manager's options.
func (h sttHints) streamOptions() []orchestrator.StreamManagerOption {
	var opts []orchestrator.StreamManagerOption
	if len(h.terms) > 0 {
		opts = append(opts, orchestrator.WithStreamTerms(h.terms))
	}
	if h.language != "" {
		opts = append(opts, orchestrator.WithStreamLanguage(h.language))
	}
	return opts
}

// resolveSTTHints builds the session's hints from its Config: the term list when
// [Config.STTKeyterms] is on, the Campaign Language when
// [Config.STTLanguageHint] is. The terms are returned as the adapter will send
// them ([stteleven.Keyterms] — inside the provider's limits), and dropped is how
// many of the session's distinct names that left out: in practice the tail the
// 50-term cap cut.
func resolveSTTHints(cfg Config) (h sttHints, dropped int) {
	if cfg.STTKeyterms {
		offered := sessionSTTTerms(keytermSpecs(cfg), cfg.players, cfg.language)
		h.terms = stteleven.Keyterms(offered)
		dropped = len(offered) - len(h.terms)
	}
	if cfg.STTLanguageHint {
		h.language = sttLanguageCode(cfg.language)
	}
	return h, dropped
}

// keytermSpecs are the Agents whose names go into the keyterm list: the roster
// the loop voices, preceded by the ones it only hears about
// ([Config.sttExtraNPCs] — a Planning Call's Character NPCs). In a Voice Session
// that is the roster itself.
func keytermSpecs(cfg Config) []npcSpec {
	if len(cfg.sttExtraNPCs) == 0 {
		return cfg.npcs
	}
	return append(slices.Clone(cfg.sttExtraNPCs), cfg.npcs...)
}

// sttLanguageCode reduces a Campaign Language to the primary subtag the
// recognizer takes as language_code ("de-DE" → "de"); "" stays "" (auto-detect).
func sttLanguageCode(language string) string {
	return sttterms.LanguageCode(language)
}

// sessionSTTTerms lists the names the recognizer should expect in one Voice
// Session, most important first — delegating to the shared [sttterms.Collect]
// builder (ADR-0077) so live voice sessions and web dictation apply identical
// priority, deduplication, and common-word filtering.
func sessionSTTTerms(npcs []npcSpec, players []storage.Character, language string) []string {
	agents := make([]sttterms.AgentEntry, len(npcs))
	for i, spec := range npcs {
		agents[i] = sttterms.AgentEntry{
			Name:     spec.name,
			Aliases:  spec.aliases,
			IsButler: spec.role == string(storage.AgentRoleButler),
		}
	}
	chars := make([]sttterms.CharacterEntry, len(players))
	for i, c := range players {
		chars[i] = sttterms.CharacterEntry{
			Name:         c.Name,
			Aliases:      c.Aliases,
			StandInReady: standInReady(c),
		}
	}
	return sttterms.Collect(sttterms.Input{
		Agents:         agents,
		Characters:     chars,
		Language:       language,
		IncludePrivate: true,
	})
}

// standInReady reports whether the GM could switch a Stand-in on for c as far as
// the Character row tells: the consent rule holds and a Stand-in voice is set.
func standInReady(c storage.Character) bool {
	if !c.StandInAllowed() {
		return false
	}
	voice, err := storage.VoiceFromJSON(c.StandInVoice)
	return err == nil && voice.VoiceID != ""
}

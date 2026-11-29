package standin

import (
	"errors"

	"github.com/MrWong99/Glyphoxa/internal/textnorm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/address"
)

// ErrNameCollision refuses an activation: the Character's name cannot serve as
// the address a Stand-in is spoken to by.
var ErrNameCollision = errors.New("standin: character name cannot be used as an address")

// MatchNames is the activation rail (handler-side, never LLM-side). A Stand-in
// is routed to by its name alone, so the name must be one Address Detection can
// tell apart: it is refused with [ErrNameCollision] when it is an everyday word
// of the Campaign language (every spoken "wolf" would summon the Stand-in), when
// it has no letter or digit to match on, or when it compares equal to a taken
// name — the names and aliases of the Campaign's Agents and of the other active
// Stand-ins.
//
// Aliases are held to the same rule but are only DROPPED: a Character with one
// unusable nickname can still be stood in for under its name. kept is the
// aliases that survive, in order, without repeats of the name or of each other.
//
// Names are compared in their [textnorm.Normalize] form, which is deliberately
// independent of the matcher's internals: this rail refuses exact clashes, and
// leaves near-misses to the matcher's own margins.
func MatchNames(name string, aliases []string, taken []string, language string) (kept []string, err error) {
	seen := make(map[string]struct{}, len(taken)+len(aliases)+1)
	for _, t := range taken {
		seen[textnorm.Normalize(t)] = struct{}{}
	}
	usable := func(s string) bool {
		norm := textnorm.Normalize(s)
		if norm == "" || address.IsCommonWord(language, s) {
			return false
		}
		if _, clash := seen[norm]; clash {
			return false
		}
		seen[norm] = struct{}{}
		return true
	}

	if !usable(name) {
		return nil, ErrNameCollision
	}
	for _, a := range aliases {
		if usable(a) {
			kept = append(kept, a)
		}
	}
	return kept, nil
}

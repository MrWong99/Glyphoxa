package standin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
)

const (
	// factsBudget is the hard budget for the whole Facts call inside the turn
	// ctx — the same ceiling internal/kgfacts gives its read. The three reads
	// are indexed and sub-millisecond; it fires only on a wedged DB.
	factsBudget = 50 * time.Millisecond
	// maxJournalFacts is how many Journal Entries a Stand-in is shown.
	maxJournalFacts = 3
	// maxNotesRunes caps the GM's public notes (the entry's public Aspects).
	// They have a share of their own, so a long profile cannot crowd them out.
	maxNotesRunes = 1200
)

// FactsStore is the read seam [Facts] needs. CharacterNode is the prompt-facing
// own-entry read ([storage.PromptKGView.CharacterNode]: never a gm_private
// entry, public Aspects only); the other two are *storage.Store's.
type FactsStore interface {
	CharacterNode(ctx context.Context, campaignID, characterID uuid.UUID) (storage.KGNode, bool, error)
	GetCharacter(ctx context.Context, campaignID, id uuid.UUID) (storage.Character, error)
	ListCharacterJournal(ctx context.Context, campaignID, characterID uuid.UUID, discordUserID string, limit int) ([]storage.CharacterJournalEntry, error)
}

// Facts is the Stand-in's [agent.FactsRecaller]: what the Character is like and
// where its player left off. It reads inline every turn — no cache — so a
// profile edit, a GM hiding the entry or a deleted Journal Entry takes effect on
// the next turn. Safe for concurrent use.
type Facts struct {
	store      FactsStore
	campaignOf func(characterID uuid.UUID) (uuid.UUID, bool)
	log        *slog.Logger
}

// NewFacts builds the recaller. campaignOf resolves the Campaign a LIVE
// Stand-in's Character belongs to, and is what scopes every read: an id that is
// not an active Stand-in gets nothing. A nil log uses slog.Default.
func NewFacts(store FactsStore, campaignOf func(characterID uuid.UUID) (uuid.UUID, bool), log *slog.Logger) *Facts {
	if log == nil {
		log = slog.Default()
	}
	return &Facts{store: store, campaignOf: campaignOf, log: log}
}

// Facts implements [agent.FactsRecaller] for a Stand-in, whose agentID is its
// Character's id. It returns, already rendered:
//
//   - the Character's own wiki entry — the Player Profile and the GM's public
//     notes on it — unless the GM made the entry private;
//   - the latest Journal Entries written from the speech of the player the
//     Character is bound to NOW. An entry from a previous player of a rebound
//     Character is that player's, and is never shown.
//
// It never errors and never stalls the turn: a failed read or the budget
// elapsing yields nil — a Stand-in that knows nothing stays vague, which is what
// its persona tells it to do.
func (f *Facts) Facts(ctx context.Context, agentID string) []string {
	characterID, err := uuid.Parse(agentID)
	if err != nil || characterID == uuid.Nil {
		return nil
	}
	campaignID, ok := f.campaignOf(characterID)
	if !ok {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, factsBudget)
	defer cancel()

	char, err := f.store.GetCharacter(ctx, campaignID, characterID)
	if err != nil {
		return f.degrade(ctx, characterID, fmt.Errorf("character: %w", err))
	}
	node, hasNode, err := f.store.CharacterNode(ctx, campaignID, characterID)
	if err != nil {
		return f.degrade(ctx, characterID, fmt.Errorf("character node: %w", err))
	}
	var journal []storage.CharacterJournalEntry
	// An empty snowflake asks the store for EVERY player's entries, so an
	// unbound Character reads none at all.
	if char.DiscordUserID != "" {
		journal, err = f.store.ListCharacterJournal(ctx, campaignID, characterID, char.DiscordUserID, maxJournalFacts)
		if err != nil {
			return f.degrade(ctx, characterID, fmt.Errorf("journal: %w", err))
		}
	}

	var facts []string
	if hasNode {
		if fact := profileFact(node); fact != "" {
			facts = append(facts, fact)
		}
	}
	shown := 0
	for _, e := range journal {
		if shown == maxJournalFacts {
			break
		}
		// The store already filtered both; repeated here because this is the
		// point where another player's words would reach a prompt.
		if e.DiscordUserID != char.DiscordUserID {
			continue
		}
		if fact := journalFact(e); fact != "" {
			facts = append(facts, fact)
			shown++
		}
	}
	return facts
}

// degrade yields nil. A cancelled turn ctx is a barge: the turn is gone and
// there is nothing to report. Anything else is logged.
func (f *Facts) degrade(ctx context.Context, characterID uuid.UUID, cause error) []string {
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil
	}
	f.log.Warn("stand-in facts degraded to no-facts", "character_id", characterID, "err", cause)
	return nil
}

// profileFact renders the Character's own entry: the Player Profile, then the
// GM's public notes. An entry with neither renders as "" — a bare header tells
// the model nothing.
func profileFact(n storage.KGNode) string {
	body := truncateRunes(strings.TrimSpace(n.Body), MaxProfileRunes)

	var notes strings.Builder
	for _, a := range n.Aspects {
		// Already public-only by the read's SQL; the skip keeps the guarantee
		// readable where it matters.
		if a.GMPrivate {
			continue
		}
		key, value := strings.TrimSpace(a.Key), strings.TrimSpace(a.Value)
		if key == "" && value == "" {
			continue
		}
		if notes.Len() > 0 {
			notes.WriteByte('\n')
		}
		notes.WriteString("- ")
		switch {
		case key == "":
			notes.WriteString(value)
		case value == "":
			notes.WriteString(key)
		default:
			notes.WriteString(key + ": " + value)
		}
	}
	noted := truncateRunes(notes.String(), maxNotesRunes)

	if body == "" && noted == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("### Who you are: " + oneLine(n.Name) + " (character profile)")
	if body != "" {
		b.WriteString("\n" + body)
	}
	if noted != "" {
		if body != "" {
			b.WriteByte('\n')
		}
		b.WriteString("\nNoted by the GM:\n" + noted)
	}
	return b.String()
}

// journalFact renders one Journal Entry, leaving out the fields it has nothing
// for; an entry with no text at all renders as "". The header says what the
// note is worth: a model wrote it from a transcript, and it may be wrong.
func journalFact(e storage.CharacterJournalEntry) string {
	var b strings.Builder
	head := "### Where you left off (session of " + e.SessionStartedAt.UTC().Format(time.DateOnly) +
		"; auto-written notes, may be wrong)"
	for _, line := range []struct{ label, text string }{
		{"Where you were: ", e.WasAt},
		{"What you wanted: ", e.Wanted},
		{"What you last did: ", e.LastDid},
	} {
		if text := strings.TrimSpace(line.text); text != "" {
			b.WriteString("\n" + line.label + text)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return head + b.String()
}

// truncateRunes trims s to at most max runes, appending an ellipsis when it cut.
func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// Static assertion that Facts is a FactsRecaller.
var _ agent.FactsRecaller = (*Facts)(nil)

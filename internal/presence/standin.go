package presence

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// StandInControl is the live Voice Session control surface the /standin command
// drives (ADR-0066): the active-session snapshot (guard + the Campaign the
// Characters are listed against) and the Stand-in switch. *session.Manager
// satisfies it structurally, mirroring the say seam (SayControl).
type StandInControl interface {
	// Active reports THIS Tenant's live Voice Session (S3, #488).
	Active(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error)
	// SetStandIn activates or deactivates the Stand-in of the Character with
	// characterID in the Tenant's live Voice Session and returns the resulting
	// active Character ids. Every rail (consent, voice, wiki entry, name, the
	// channel notice) is enforced behind it; a refusal is one of the session
	// package's Stand-in sentinels.
	SetStandIn(ctx context.Context, tenantID uuid.UUID, characterID string, active bool) ([]string, error)
}

// CharacterLister is the Campaign's Player Character read the /standin
// autocomplete and resolver need. *storage.Store satisfies it.
type CharacterLister interface {
	ListCharacters(ctx context.Context, campaignID uuid.UUID) ([]storage.Character, error)
}

// StandInLister reads the Characters with a live Stand-in in a Campaign's
// running Voice Session. *storage.Store satisfies it.
type StandInLister interface {
	ActiveStandInCharacters(ctx context.Context, campaignID uuid.UUID) ([]storage.Character, error)
}

// StandInCommand builds the FLAT /standin character:<character> [off] command
// (ADR-0066, on the ADR-0010 GM-only surface): it switches the AI Stand-in for
// an absent Player's Character on, or with off:true off again, in the running
// Voice Session. The `character` option autocompletes the Campaign's Characters
// (name shown, Character id as the value); the handler takes a picked id or a
// typed exact name. The command only resolves the Character and relays the
// switch: whether a Stand-in may start is decided behind SetStandIn.
//
// Unlike /say it Defers FIRST on BOTH paths: an activation reads, posts the
// channel notice over Discord REST and writes, which can pass Discord's 3s
// deadline even on the hosting worker.
//
// pool is the claim-plane control relay for the replicas>1 fleet (#503, nil in
// -mode all) — see MuteCommand.
func StandInCommand(mgr StandInControl, chars CharacterLister, pool PoolControl) Command {
	return Command{
		Path:        "standin",
		Description: "Let an AI stand-in speak for an absent player's character, or switch it off.",
		GMOnly:      true,
		Options: []discord.ApplicationCommandOption{
			discord.ApplicationCommandOptionString{
				Name:         "character",
				Description:  "The character to stand in for.",
				Required:     true,
				Autocomplete: true,
			},
			discord.ApplicationCommandOptionBool{
				Name:        "off",
				Description: "Switch the character's stand-in off instead of on.",
			},
		},
		Autocomplete: characterAutocomplete(mgr, chars, pool),
		Handle: func(ctx context.Context, ic *Interaction) error {
			if err := ic.Defer(true); err != nil {
				return fmt.Errorf("presence: defer standin: %w", err)
			}
			vs, local, err := mgr.Active(ctx, ic.TenantID())
			local = local && err == nil
			if !local {
				var live bool
				if vs, live = poolActive(ctx, pool, ic.TenantID()); !live {
					return ic.ReplyEphemeral(noSessionReply)
				}
			}
			character, ok, err := targetCharacter(ctx, ic, chars, vs.CampaignID)
			if !ok {
				return err
			}
			off, _ := ic.Bool("off")
			if !local {
				_, err = pool.SetStandIn(ctx, ic.TenantID(), character.ID.String(), !off)
				return replyControlOutcome(ic, err, standInConfirmation(character.Name, !off))
			}
			if _, err := mgr.SetStandIn(ctx, ic.TenantID(), character.ID.String(), !off); err != nil {
				return replyLocalControlError(ic, "standin", err)
			}
			return ic.ReplyEphemeral(standInConfirmation(character.Name, !off))
		},
	}
}

// standInConfirmation words the GM-only acknowledgement of a Stand-in switch.
// The table reads the channel notice; this only tells the GM it took.
func standInConfirmation(name string, active bool) string {
	if active {
		return fmt.Sprintf("%s's stand-in is on. Switch it off with /standin off:True, or on the Session screen in the web app.", name)
	}
	return fmt.Sprintf("%s's stand-in is off.", name)
}

// characterAutocomplete offers the running session's Campaign Characters whose
// name starts with what the GM typed (name shown, Character id as the value).
// It offers every Character, not only the ones a Stand-in could start for: the
// refusal names what is missing, a missing choice would not.
func characterAutocomplete(local activeReader, chars CharacterLister, pool PoolControl) AutocompleteHandler {
	return func(ctx context.Context, ac *Autocomplete) ([]discord.AutocompleteChoice, error) {
		vs, active := liveSession(ctx, local, pool, ac.TenantID())
		if !active {
			return nil, nil
		}
		roster, err := chars.ListCharacters(ctx, vs.CampaignID)
		if err != nil {
			return nil, err
		}
		_, focused := ac.Focused()
		prefix := strings.ToLower(strings.TrimSpace(focused))
		choices := make([]discord.AutocompleteChoice, 0, len(roster))
		for _, c := range roster {
			if prefix != "" && !strings.HasPrefix(strings.ToLower(c.Name), prefix) {
				continue
			}
			choices = append(choices, discord.AutocompleteChoiceString{Name: c.Name, Value: c.ID.String()})
			if len(choices) >= maxAutocompleteChoices {
				break
			}
		}
		return choices, nil
	}
}

// targetCharacter resolves the `character` option of ic against campaignID's
// Characters: a Character id (the autocomplete-picked value), else a whole name,
// case-insensitive. On no match or a name two Characters share it has already
// replied to the GM and reports ok=false; a read failure is returned for the
// Registry's generic reply + log.
func targetCharacter(ctx context.Context, ic *Interaction, chars CharacterLister, campaignID uuid.UUID) (character storage.Character, ok bool, err error) {
	input, _ := ic.String("character")
	input = strings.TrimSpace(input)
	roster, err := chars.ListCharacters(ctx, campaignID)
	if err != nil {
		return storage.Character{}, false, fmt.Errorf("presence: list characters for standin: %w", err)
	}
	var matches []storage.Character
	id, idErr := uuid.Parse(input)
	for _, c := range roster {
		if (idErr == nil && c.ID == id) || (idErr != nil && strings.EqualFold(c.Name, input)) {
			matches = append(matches, c)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], true, nil
	case 0:
		return storage.Character{}, false, ic.ReplyEphemeral(fmt.Sprintf("No character named %q in the running session's campaign.", input))
	default:
		return storage.Character{}, false, ic.ReplyEphemeral(fmt.Sprintf("%q matches more than one character. Pick one from the list.", input))
	}
}

// standInRefusalReply words a refused Stand-in switch as the GM's next step. ok
// is false for any other error. The wording follows the web Session screen's.
func standInRefusalReply(err error) (reply string, ok bool) {
	switch {
	case errors.Is(err, session.ErrCharacterNotInCampaign):
		return "That character isn't part of the running session's campaign any more.", true
	case errors.Is(err, session.ErrStandInNoConsent):
		return "That character's player hasn't allowed a stand-in. They decide that under \"My character\" in the web app.", true
	case errors.Is(err, session.ErrStandInVoiceless):
		return "That character has no stand-in voice yet. Pick one in Players in the web app, then try again.", true
	case errors.Is(err, session.ErrStandInNoEntry):
		return "That character has no wiki entry a stand-in can read. Link or create one in Players in the web app, and make sure it isn't GM-private.", true
	case errors.Is(err, session.ErrStandInNameCollision):
		// Renaming the NPC is NOT the remedy to offer: the running session keeps the
		// names its NPCs started with, so that only helps from the next session on.
		return "That character's name can't be used to call a stand-in: it is an everyday word, or an NPC or another stand-in already answers to it. Rename the character under Players in the web app, then try again. Renaming the NPC instead only takes effect in the next session.", true
	case errors.Is(err, session.ErrStandInNoticeFailed):
		return "The notice couldn't be posted in the voice channel's chat, so the stand-in stays off. Check that the bot may write there, then try again.", true
	}
	return "", false
}

// WithStandIns extends an Agent roster with the Campaign's ACTIVE Stand-ins, so
// /say and /direct can target one. A Stand-in is no Agent row (ADR-0066): each
// is presented as a Character NPC carrying the Character's id — the id the voice
// plane knows it by — and its Stand-in voice, which /say checks before it
// speaks. Never hand the result to the mute commands: a Stand-in is not muted,
// it is switched off.
func WithStandIns(agents AgentLister, standins StandInLister) AgentLister {
	return standInRoster{agents: agents, standins: standins}
}

type standInRoster struct {
	agents   AgentLister
	standins StandInLister
}

func (r standInRoster) ListAgents(ctx context.Context, campaignID uuid.UUID) ([]storage.Agent, error) {
	roster, err := r.agents.ListAgents(ctx, campaignID)
	if err != nil {
		return nil, err
	}
	chars, err := r.standins.ActiveStandInCharacters(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("presence: list active stand-ins: %w", err)
	}
	out := make([]storage.Agent, 0, len(roster)+len(chars))
	out = append(out, roster...)
	for _, c := range chars {
		out = append(out, storage.Agent{
			ID:         c.ID,
			CampaignID: c.CampaignID,
			Name:       c.Name,
			Aliases:    c.Aliases,
			Voice:      c.StandInVoice,
			Role:       storage.AgentRoleCharacter,
		})
	}
	return out, nil
}

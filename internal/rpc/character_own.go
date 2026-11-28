package rpc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/standin"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The own-character surface (ADR-0066): what a player may read and change
// about the Character bound to their own Discord account. A Campaign Guest
// reaches these four procedures with no rights at all, so the rail is in the
// resolution, not in a right: the Character is ALWAYS the one whose
// discord_user_id is the caller's, in the Campaign the request acts in. No
// request carries a Character id.

// ownJournalLimit is how many of their own Journal Entries a player sees.
const ownJournalLimit = 10

// The own-character and Players-panel refusals the web translates. It matches
// on them: do not reword.
const (
	reasonCharacterNameTaken          = "character_name_taken"
	reasonCharacterNoEntry            = "character_no_entry"
	reasonCharacterSaveTooSoon        = "character_save_too_soon"
	reasonStandInConsentPlayerOwned   = "standin_consent_player_owned"
	reasonCharacterProfilePlayerOwned = "character_profile_player_owned"
	reasonCharacterNodeUnlinkable     = "character_node_unlinkable"
	reasonCharacterNodePrivateText    = "character_node_private_text"
	reasonCharacterEntryNameTaken     = "character_entry_name_taken"
)

// errNoOwnCharacter is the answer to a write by a caller with no Character in
// the Campaign.
func errNoOwnCharacter() *connect.Error {
	return connect.NewError(connect.CodeNotFound, errors.New("you have no character in this campaign"))
}

// callerSnowflake is the calling user's Discord id, "" when the request
// carries no signed-in user.
func callerSnowflake(ctx context.Context) string {
	u, ok := auth.CurrentUser(ctx)
	if !ok {
		return ""
	}
	return u.DiscordUserID
}

// ownCharacter resolves the caller's own Character in the Campaign the request
// acts in. found is false when the caller plays none there.
func (s *characterRoster) ownCharacter(ctx context.Context, op string) (campaign storage.Campaign, c storage.Character, found bool, err error) {
	campaign, err = s.active.campaignFor(ctx, op)
	if err != nil {
		return storage.Campaign{}, storage.Character{}, false, err
	}
	snowflake := callerSnowflake(ctx)
	if snowflake == "" {
		return campaign, storage.Character{}, false, nil
	}
	c, err = s.store.GetCharacterByDiscordUser(ctx, campaign.ID, snowflake)
	if errors.Is(err, storage.ErrNotFound) {
		return campaign, storage.Character{}, false, nil
	}
	if err != nil {
		return storage.Campaign{}, storage.Character{}, false,
			internalErr(s.active.logger(), op+": load own character failed", err, "campaign_id", campaign.ID)
	}
	return campaign, c, true, nil
}

// myCharacter builds the player's view of their own Character: the Character,
// its Profile, and the journal written from THEIR speech. The Profile is the
// linked entry's body and nothing else of that entry — it is the player's own
// text, so it is returned even when the GM made the entry private. The journal
// is keyed on the caller's snowflake, so entries written for a previous player
// of the same Character stay out.
func (s *characterRoster) myCharacter(ctx context.Context, op string, campaignID uuid.UUID, c storage.Character) (*managementv1.MyCharacter, error) {
	profile, linked, err := s.store.CharacterProfileBody(ctx, campaignID, c.ID)
	if err != nil {
		return nil, internalErr(s.active.logger(), op+": load profile failed", err, "character_id", c.ID)
	}
	journal, err := s.store.ListCharacterJournal(ctx, campaignID, c.ID, c.DiscordUserID, ownJournalLimit)
	if err != nil {
		return nil, internalErr(s.active.logger(), op+": load journal failed", err, "character_id", c.ID)
	}
	return &managementv1.MyCharacter{
		Id:               c.ID.String(),
		Name:             c.Name,
		Aliases:          c.Aliases,
		Profile:          profile,
		HasEntry:         linked,
		StandinConsent:   c.StandInConsent,
		StandinConsentBy: c.StandInConsentBy,
		StandinVoiceSet:  unmarshalVoice(c.StandInVoice) != "",
		Journal:          mapSlice(journal, toProtoJournalEntry),
	}, nil
}

// GetMyCharacter returns the caller's own Character in the Campaign, or an
// empty response when they play none there.
func (s *characterRoster) GetMyCharacter(
	ctx context.Context,
	_ *connect.Request[managementv1.GetMyCharacterRequest],
) (*connect.Response[managementv1.GetMyCharacterResponse], error) {
	campaign, c, found, err := s.ownCharacter(ctx, "GetMyCharacter")
	if err != nil {
		return nil, err
	}
	if !found {
		return connect.NewResponse(&managementv1.GetMyCharacterResponse{}), nil
	}
	mine, err := s.myCharacter(ctx, "GetMyCharacter", campaign.ID, c)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&managementv1.GetMyCharacterResponse{Character: mine}), nil
}

// UpdateMyCharacter saves the caller's own name, aliases and Profile. A name
// that differs from the stored one, and every alias not already stored, must
// pass [validatePlayerWrittenName] — text the GM chose survives a save that
// leaves it alone. A Profile over the cap is CodeInvalidArgument; a name the
// Campaign already uses is CodeAlreadyExists; a Profile with no entry to hold
// it is CodeFailedPrecondition; a save too soon after the last is
// CodeResourceExhausted. Consent is never touched here.
func (s *characterRoster) UpdateMyCharacter(
	ctx context.Context,
	req *connect.Request[managementv1.UpdateMyCharacterRequest],
) (*connect.Response[managementv1.UpdateMyCharacterResponse], error) {
	m := req.Msg
	campaign, existing, found, err := s.ownCharacter(ctx, "UpdateMyCharacter")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errNoOwnCharacter()
	}

	name := strings.TrimSpace(m.GetName())
	if name != existing.Name {
		if err := validatePlayerWrittenName(name, maxCharacterNameRunes); err != nil {
			return nil, err
		}
	}
	aliases, err := ownAliases(m.GetAliases(), existing.Aliases)
	if err != nil {
		return nil, err
	}
	if utf8.RuneCountInString(m.GetProfile()) > standin.MaxProfileRunes {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("profile must be at most %d characters", standin.MaxProfileRunes))
	}

	updated, err := s.store.UpdateOwnCharacter(ctx, storage.OwnCharacterUpdate{
		CampaignID:    campaign.ID,
		DiscordUserID: existing.DiscordUserID,
		Name:          name,
		Aliases:       aliases,
		Profile:       m.GetProfile(),
	})
	switch {
	case err == nil:
	case errors.Is(err, storage.ErrNotFound):
		return nil, errNoOwnCharacter()
	case errors.Is(err, storage.ErrCharacterNameTaken):
		return nil, reasonErr(connect.CodeAlreadyExists, reasonCharacterNameTaken,
			"that name or alias is already used in this campaign")
	case errors.Is(err, storage.ErrCharacterNoEntry):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonCharacterNoEntry,
			"this character has no wiki entry yet — ask the GM to link one before writing a profile")
	case errors.Is(err, storage.ErrTooSoon):
		return nil, reasonErr(connect.CodeResourceExhausted, reasonCharacterSaveTooSoon,
			"you saved a moment ago — try again in a few seconds")
	default:
		return nil, internalErr(s.active.logger(), "UpdateMyCharacter: store update failed", err, "character_id", existing.ID)
	}
	// A rename changes how this Discord User's lines are labelled (#281).
	s.invalidateSpeakers(campaign.ID)

	mine, err := s.myCharacter(ctx, "UpdateMyCharacter", campaign.ID, updated)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&managementv1.UpdateMyCharacterResponse{Character: mine}), nil
}

// ownAliases trims the aliases a player sent, drops blank rows, and holds every
// alias that is not already stored to the player's rules; the count cap applies
// as soon as the list carries a new one.
func ownAliases(sent, stored []string) ([]string, error) {
	out := make([]string, 0, len(sent))
	added := false
	for _, a := range sent {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if !slices.Contains(stored, a) {
			if err := validatePlayerWrittenName(a, maxAliasRunes); err != nil {
				return nil, err
			}
			added = true
		}
		out = append(out, a)
	}
	if added && len(out) > maxCharacterAliases {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("a character can have at most %d aliases", maxCharacterAliases))
	}
	return out, nil
}

// SetMyStandInConsent records the caller's own decision on whether an AI
// Stand-in may voice their Character while they are away. Switching it off
// withdraws a Stand-in that is live right now (storage deletes the session
// row; the worker reconciles).
func (s *characterRoster) SetMyStandInConsent(
	ctx context.Context,
	req *connect.Request[managementv1.SetMyStandInConsentRequest],
) (*connect.Response[managementv1.SetMyStandInConsentResponse], error) {
	campaign, existing, found, err := s.ownCharacter(ctx, "SetMyStandInConsent")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errNoOwnCharacter()
	}
	updated, err := s.store.SetOwnStandInConsent(ctx, campaign.ID, existing.DiscordUserID, req.Msg.GetConsent())
	if errors.Is(err, storage.ErrNotFound) {
		return nil, errNoOwnCharacter()
	}
	if err != nil {
		return nil, internalErr(s.active.logger(), "SetMyStandInConsent: store update failed", err, "character_id", existing.ID)
	}
	mine, err := s.myCharacter(ctx, "SetMyStandInConsent", campaign.ID, updated)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&managementv1.SetMyStandInConsentResponse{Character: mine}), nil
}

// DeleteMyJournalEntry removes one of the caller's own Journal Entries. An
// entry of another Character, or one written for a previous player of the
// caller's Character, is CodeNotFound — exactly like one that does not exist.
func (s *characterRoster) DeleteMyJournalEntry(
	ctx context.Context,
	req *connect.Request[managementv1.DeleteMyJournalEntryRequest],
) (*connect.Response[managementv1.DeleteMyJournalEntryResponse], error) {
	id, err := uuid.Parse(req.Msg.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid journal entry id"))
	}
	c, err := s.active.campaignFor(ctx, "DeleteMyJournalEntry", "journal_entry_id", id)
	if err != nil {
		return nil, err
	}
	notFound := connect.NewError(connect.CodeNotFound, errors.New("journal entry not found"))
	snowflake := callerSnowflake(ctx)
	if snowflake == "" {
		return nil, notFound
	}
	switch err := s.store.DeleteOwnJournalEntry(ctx, c.ID, snowflake, id); {
	case err == nil:
		return connect.NewResponse(&managementv1.DeleteMyJournalEntryResponse{}), nil
	case errors.Is(err, storage.ErrNotFound):
		return nil, notFound
	default:
		return nil, internalErr(s.active.logger(), "DeleteMyJournalEntry: store delete failed", err, "journal_entry_id", id)
	}
}

// toProtoJournalEntry maps a Journal Entry onto the wire. The snowflake it was
// written from stays server-side.
func toProtoJournalEntry(e storage.CharacterJournalEntry) *managementv1.CharacterJournalEntry {
	return &managementv1.CharacterJournalEntry{
		Id:               e.ID.String(),
		VoiceSessionId:   e.VoiceSessionID.String(),
		SessionStartedAt: timestamppb.New(e.SessionStartedAt),
		WasAt:            e.WasAt,
		Wanted:           e.Wanted,
		LastDid:          e.LastDid,
	}
}

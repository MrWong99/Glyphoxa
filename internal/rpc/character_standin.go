package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/standin"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The GM side of the Players panel for ADR-0066: the Stand-in's voice and
// consent, the proxy Profile write, the entry link and the journal review. All
// five are GM-only in the guest gate (auth/guest_gate.go); requireGMCaller
// repeats that in the handler so a gate regression cannot hand a guest another
// player's consent.
//
// One ownership rule runs through consent and Profile: what belongs to a player
// with an account is that player's to give. The GM decides only for a player
// with no account, or for the Character the GM plays themselves. The rule is
// STORAGE's, judged under the Character's row lock on the binding the write
// lands on; the handlers pass who is calling and translate the refusal. A
// handler-side check on a Character read beforehand would be judging a
// snapshot a concurrent rebind can make stale.

// journalReviewLimit caps the GM's journal read for one Character.
const journalReviewLimit = 50

// requireGMCaller refuses a Campaign Guest.
func requireGMCaller(ctx context.Context) error {
	if _, guest := auth.Guest(ctx); guest {
		return connect.NewError(connect.CodePermissionDenied, errors.New("only the GM manages the players' characters"))
	}
	return nil
}

// gmCharacter parses the request's Character id, resolves the Campaign and
// loads the Character from it. An unparsable id is CodeInvalidArgument; a
// Character that is not in the Campaign is CodeNotFound.
func (s *characterRoster) gmCharacter(ctx context.Context, op, rawID string) (storage.Campaign, storage.Character, error) {
	if err := requireGMCaller(ctx); err != nil {
		return storage.Campaign{}, storage.Character{}, err
	}
	id, err := uuid.Parse(rawID)
	if err != nil {
		return storage.Campaign{}, storage.Character{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid character id"))
	}
	campaign, err := s.active.campaignFor(ctx, op, "character_id", id)
	if err != nil {
		return storage.Campaign{}, storage.Character{}, err
	}
	c, err := s.store.GetCharacter(ctx, campaign.ID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.Campaign{}, storage.Character{}, errCharacterNotFound()
	}
	if err != nil {
		return storage.Campaign{}, storage.Character{}, internalErr(s.active.logger(), op+": load character failed", err, "character_id", id)
	}
	return campaign, c, nil
}

func errCharacterNotFound() *connect.Error {
	return connect.NewError(connect.CodeNotFound, errors.New("character not found"))
}

// isOwnCharacter reports whether c is bound to the calling user's own Discord
// account — the GM playing a Character at their own table. It labels a
// Character for display (is_own); it decides nothing — storage re-derives it
// under the row lock for every write that depends on it.
func isOwnCharacter(ctx context.Context, c storage.Character) bool {
	snowflake := callerSnowflake(ctx)
	return snowflake != "" && c.DiscordUserID == snowflake
}

// SetCharacterStandIn saves the Stand-in's voice and/or consent for one
// Character; a field the request leaves out is left as it is. The voice is the
// GM's to pick. Consent ON is allowed only for a player with no account
// (recorded as the GM's) or for the GM's own Character (recorded as the
// player's); otherwise CodeFailedPrecondition and nothing is saved. Consent OFF
// is always allowed. Storage applies that rule ([storage.Store.SetCharacterStandIn]).
func (s *characterRoster) SetCharacterStandIn(
	ctx context.Context,
	req *connect.Request[managementv1.SetCharacterStandInRequest],
) (*connect.Response[managementv1.SetCharacterStandInResponse], error) {
	m := req.Msg
	campaign, existing, err := s.gmCharacter(ctx, "SetCharacterStandIn", m.GetId())
	if err != nil {
		return nil, err
	}

	u := storage.CharacterStandInUpdate{CampaignID: campaign.ID, ID: existing.ID, CallerDiscordUserID: callerSnowflake(ctx)}
	if m.Voice != nil {
		voice := json.RawMessage(applyVoiceSelection(existing.StandInVoice, strings.TrimSpace(m.GetVoice()), campaign.Language))
		u.Voice = &voice
	}
	if m.Consent != nil {
		consent := m.GetConsent()
		u.Consent = &consent
	}

	updated, err := s.store.SetCharacterStandIn(ctx, u)
	switch {
	case err == nil:
	case errors.Is(err, storage.ErrNotFound):
		return nil, errCharacterNotFound()
	case errors.Is(err, storage.ErrStandInConsentPlayerOwned):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonStandInConsentPlayerOwned,
			"this player has an account — only they can allow a stand-in for their character")
	default:
		return nil, internalErr(s.active.logger(), "SetCharacterStandIn: store update failed", err, "character_id", existing.ID)
	}
	return connect.NewResponse(&managementv1.SetCharacterStandInResponse{Character: toProtoCharacter(ctx, updated)}), nil
}

// SetCharacterProfile is the GM's proxy write of a Player Profile. A non-empty
// Profile is allowed only for a player with no account or for the GM's own
// Character (CodeFailedPrecondition otherwise); clearing it is always allowed.
// The cap is the player's own (CodeInvalidArgument); a Character with no entry
// to hold the text is CodeFailedPrecondition.
func (s *characterRoster) SetCharacterProfile(
	ctx context.Context,
	req *connect.Request[managementv1.SetCharacterProfileRequest],
) (*connect.Response[managementv1.SetCharacterProfileResponse], error) {
	m := req.Msg
	profile := m.GetProfile()
	if utf8.RuneCountInString(profile) > standin.MaxProfileRunes {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("profile must be at most %d characters", standin.MaxProfileRunes))
	}
	campaign, existing, err := s.gmCharacter(ctx, "SetCharacterProfile", m.GetId())
	if err != nil {
		return nil, err
	}

	updated, err := s.store.SetCharacterProfile(ctx, campaign.ID, existing.ID, profile, callerSnowflake(ctx))
	switch {
	case err == nil:
	case errors.Is(err, storage.ErrNotFound):
		return nil, errCharacterNotFound()
	case errors.Is(err, storage.ErrCharacterProfilePlayerOwned):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonCharacterProfilePlayerOwned,
			"this player has an account — the profile is theirs to write")
	case errors.Is(err, storage.ErrCharacterNoEntry):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonCharacterNoEntry,
			"this character has no wiki entry yet — link one before writing a profile")
	default:
		return nil, internalErr(s.active.logger(), "SetCharacterProfile: store update failed", err, "character_id", existing.ID)
	}
	return connect.NewResponse(&managementv1.SetCharacterProfileResponse{Character: toProtoCharacter(ctx, updated)}), nil
}

// SetCharacterNode links a Character to a wiki entry: an empty node_id creates
// (or adopts) the entry of the Character's name, an id links exactly that
// entry. An entry that cannot be linked — it is not an unused character entry,
// or it is a private entry that already has text — or a name another entry
// already holds, is CodeFailedPrecondition; a missing Character or entry is
// CodeNotFound.
func (s *characterRoster) SetCharacterNode(
	ctx context.Context,
	req *connect.Request[managementv1.SetCharacterNodeRequest],
) (*connect.Response[managementv1.SetCharacterNodeResponse], error) {
	m := req.Msg
	if err := requireGMCaller(ctx); err != nil {
		return nil, err
	}
	id, err := uuid.Parse(m.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid character id"))
	}
	var nodeID uuid.NullUUID
	if m.GetNodeId() != "" {
		parsed, err := uuid.Parse(m.GetNodeId())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid node id"))
		}
		nodeID = uuid.NullUUID{UUID: parsed, Valid: true}
	}
	campaign, err := s.active.campaignFor(ctx, "SetCharacterNode", "character_id", id)
	if err != nil {
		return nil, err
	}

	updated, err := s.store.SetCharacterNode(ctx, campaign.ID, id, nodeID)
	switch {
	case err == nil:
	case errors.Is(err, storage.ErrNotFound):
		return nil, connect.NewError(connect.CodeNotFound, errors.New("character or entry not found"))
	case errors.Is(err, storage.ErrCharacterNodeUnlinkable):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonCharacterNodeUnlinkable,
			"that entry cannot be linked — it must be a character entry that no other character uses")
	case errors.Is(err, storage.ErrCharacterNodePrivateText):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonCharacterNodePrivateText,
			"that entry is private and already has text, which would become the player's profile — make it public, or move the text into a private aspect first")
	case errors.Is(err, storage.ErrCharacterEntryNameTaken):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonCharacterEntryNameTaken,
			"another wiki entry already has this character's name — link that entry or rename one of them")
	default:
		return nil, internalErr(s.active.logger(), "SetCharacterNode: store update failed", err, "character_id", id)
	}
	return connect.NewResponse(&managementv1.SetCharacterNodeResponse{Character: toProtoCharacter(ctx, updated)}), nil
}

// ListCharacterJournal returns one Character's Journal Entries for the GM's
// review, newest session first: every player's snapshot, non-empty rows only.
func (s *characterRoster) ListCharacterJournal(
	ctx context.Context,
	req *connect.Request[managementv1.ListCharacterJournalRequest],
) (*connect.Response[managementv1.ListCharacterJournalResponse], error) {
	if err := requireGMCaller(ctx); err != nil {
		return nil, err
	}
	id, err := uuid.Parse(req.Msg.GetCharacterId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid character id"))
	}
	campaign, err := s.active.campaignFor(ctx, "ListCharacterJournal", "character_id", id)
	if err != nil {
		return nil, err
	}
	entries, err := s.store.ListCharacterJournal(ctx, campaign.ID, id, "", journalReviewLimit)
	if err != nil {
		return nil, internalErr(s.active.logger(), "ListCharacterJournal: store list failed", err, "character_id", id)
	}
	return connect.NewResponse(&managementv1.ListCharacterJournalResponse{
		Entries: mapSlice(entries, toProtoJournalEntry),
	}), nil
}

// DeleteCharacterJournalEntry removes one Journal Entry of the Campaign. An
// unparsable id is CodeInvalidArgument; a missing one is CodeNotFound.
func (s *characterRoster) DeleteCharacterJournalEntry(
	ctx context.Context,
	req *connect.Request[managementv1.DeleteCharacterJournalEntryRequest],
) (*connect.Response[managementv1.DeleteCharacterJournalEntryResponse], error) {
	if err := requireGMCaller(ctx); err != nil {
		return nil, err
	}
	id, err := uuid.Parse(req.Msg.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid journal entry id"))
	}
	campaign, err := s.active.campaignFor(ctx, "DeleteCharacterJournalEntry", "journal_entry_id", id)
	if err != nil {
		return nil, err
	}
	switch err := s.store.DeleteCharacterJournalEntry(ctx, campaign.ID, id); {
	case err == nil:
		return connect.NewResponse(&managementv1.DeleteCharacterJournalEntryResponse{}), nil
	case errors.Is(err, storage.ErrNotFound):
		return nil, connect.NewError(connect.CodeNotFound, errors.New("journal entry not found"))
	default:
		return nil, internalErr(s.active.logger(), "DeleteCharacterJournalEntry: store delete failed", err, "journal_entry_id", id)
	}
}

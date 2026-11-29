package rpc

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// characterRoster is the Player Character (PC) feature module (#276, E4): the
// PC CRUD plus the Players panel's voice-member picker (#279). Like the Agent
// CRUD the PC handlers resolve the single operator's active campaign server-side
// (ADR-0039), so another campaign's Characters are never returned nor mutable.
// discord_user_id is mandatory (ADR-0003) and must be a Discord snowflake; a
// Discord User plays at most one Character per campaign, so a duplicate is
// CodeAlreadyExists and a rebind is an ordinary update of that column.
type characterRoster struct {
	store  characterStore
	active *activeCampaignSource
	// speakerInv drops a campaign's cached speaker→name resolutions after a Character
	// mutation (#281, ADR-0039 in-proc direct-method invalidation), so the live relay
	// re-resolves future lines with the new mapping. Nil disables (feature off / no
	// live resolver); set once at boot before serving.
	speakerInv SpeakerInvalidator
	// memberLister lists the Discord Users currently in the operator's voice
	// channel for the Players panel picker (#279). Nil until SetMemberLister wires
	// it (a keyless / bot-offline deployment leaves it nil); the handler then
	// returns an empty list so the UI falls back to free-text snowflake entry. Set
	// once at boot before serving, so no lock is needed.
	memberLister voiceMemberLister
}

// characterStore is the narrow Player Character surface the module needs
// (#276); *storage.Store satisfies it. All writes are campaign-scoped (#342),
// so another campaign's Characters are never mutable.
type characterStore interface {
	ListCharacters(ctx context.Context, campaignID uuid.UUID) ([]storage.Character, error)
	CreateCharacter(ctx context.Context, c storage.NewCharacter) (uuid.UUID, error)
	UpdateCharacter(ctx context.Context, c storage.CharacterUpdate) (storage.Character, error)
	DeleteCharacter(ctx context.Context, campaignID, id uuid.UUID) error

	// The Player Profile / Stand-in / Session Journal surface (ADR-0066).
	// GetCharacterByDiscordUser is the ONLY way the own-character handlers find
	// a Character: by the caller's own snowflake, never by an id from the wire.
	GetCharacter(ctx context.Context, campaignID, id uuid.UUID) (storage.Character, error)
	GetCharacterByDiscordUser(ctx context.Context, campaignID uuid.UUID, discordUserID string) (storage.Character, error)
	UpdateOwnCharacter(ctx context.Context, u storage.OwnCharacterUpdate) (storage.Character, error)
	SetOwnStandInConsent(ctx context.Context, campaignID uuid.UUID, discordUserID string, consent bool) (storage.Character, error)
	SetCharacterStandIn(ctx context.Context, u storage.CharacterStandInUpdate) (storage.Character, error)
	SetCharacterProfile(ctx context.Context, campaignID, characterID uuid.UUID, profile, callerDiscordUserID string) (storage.Character, error)
	SetCharacterNode(ctx context.Context, campaignID, characterID uuid.UUID, nodeID uuid.NullUUID) (storage.Character, error)
	// CharacterProfileBody reads the linked entry's body and nothing else of
	// it, whatever the entry's visibility.
	CharacterProfileBody(ctx context.Context, campaignID, characterID uuid.UUID) (body string, linked bool, err error)
	ListCharacterJournal(ctx context.Context, campaignID, characterID uuid.UUID, discordUserID string, limit int) ([]storage.CharacterJournalEntry, error)
	DeleteCharacterJournalEntry(ctx context.Context, campaignID, id uuid.UUID) error
	DeleteOwnJournalEntry(ctx context.Context, campaignID uuid.UUID, discordUserID string, id uuid.UUID) error
}

// SpeakerInvalidator drops a campaign's cached speaker→name resolutions. The live
// *speaker.Resolver satisfies it; the Character CRUD handlers call it on
// create/update/delete so a rebind takes effect on the next projected line (#281).
type SpeakerInvalidator interface {
	InvalidateCampaign(campaignID uuid.UUID)
}

// invalidateSpeakers drops a campaign's cached speaker resolutions after a
// Character mutation, if a resolver is wired (#281). Nil-safe.
func (s *characterRoster) invalidateSpeakers(campaignID uuid.UUID) {
	if s.speakerInv != nil {
		s.speakerInv.InvalidateCampaign(campaignID)
	}
}

// ListCharacters returns the active campaign's Player Characters in storage
// display order. No campaign is CodeNotFound; a storage failure is CodeInternal.
func (s *characterRoster) ListCharacters(
	ctx context.Context,
	_ *connect.Request[managementv1.ListCharactersRequest],
) (*connect.Response[managementv1.ListCharactersResponse], error) {
	c, err := s.active.campaignFor(ctx, "ListCharacters")
	if err != nil {
		return nil, err
	}

	chars, err := s.store.ListCharacters(ctx, c.ID)
	if err != nil {
		return nil, internalErr(s.active.logger(), "ListCharacters: store list failed", err, "campaign_id", c.ID)
	}

	out := mapSlice(chars, func(c storage.Character) *managementv1.Character { return toProtoCharacter(ctx, c) })
	return connect.NewResponse(&managementv1.ListCharactersResponse{Characters: out}), nil
}

// CreateCharacter adds a Player Character to the active campaign and returns it. An
// empty name or a non-snowflake discord_user_id is CodeInvalidArgument; a Discord
// User already playing a Character in the campaign is CodeAlreadyExists; no
// campaign is CodeNotFound.
func (s *characterRoster) CreateCharacter(
	ctx context.Context,
	req *connect.Request[managementv1.CreateCharacterRequest],
) (*connect.Response[managementv1.CreateCharacterResponse], error) {
	m := req.Msg
	name := strings.TrimSpace(m.GetName())
	discordUserID, err := validateCharacterFields(name, m.GetDiscordUserId())
	if err != nil {
		return nil, err
	}

	c, err := s.active.campaignFor(ctx, "CreateCharacter")
	if err != nil {
		return nil, err
	}

	id, err := s.store.CreateCharacter(ctx, storage.NewCharacter{
		CampaignID:    c.ID,
		Name:          name,
		Aliases:       m.GetAliases(),
		DiscordUserID: discordUserID,
	})
	if err != nil {
		if errors.Is(err, storage.ErrConflict) {
			return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("a character for that discord user already exists in this campaign"))
		}
		return nil, internalErr(s.active.logger(), "CreateCharacter: store create failed", err)
	}
	// A new speaker→Character mapping: drop the campaign's cached resolutions so the
	// live relay attributes this Discord User's next line to the new Character (#281).
	s.invalidateSpeakers(c.ID)
	// Read the row back rather than echoing the input: storage linked (or
	// adopted) the Character's wiki entry in the same transaction, and the
	// Players panel shows that link at once (ADR-0066).
	created, err := s.store.GetCharacter(ctx, c.ID, id)
	if err != nil {
		return nil, internalErr(s.active.logger(), "CreateCharacter: read back failed", err, "character_id", id)
	}
	return connect.NewResponse(&managementv1.CreateCharacterResponse{Character: toProtoCharacter(ctx, created)}), nil
}

// UpdateCharacter saves a Character's editor fields and returns the updated
// Character. Rebinding discord_user_id to a different Discord User is a normal
// update (it stays required). An unparsable id, empty name, or non-snowflake
// discord_user_id is CodeInvalidArgument; an unknown id is CodeNotFound; a
// collision with another Character's Discord User is CodeAlreadyExists.
func (s *characterRoster) UpdateCharacter(
	ctx context.Context,
	req *connect.Request[managementv1.UpdateCharacterRequest],
) (*connect.Response[managementv1.UpdateCharacterResponse], error) {
	m := req.Msg
	id, err := uuid.Parse(m.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid character id"))
	}
	name := strings.TrimSpace(m.GetName())
	discordUserID, err := validateCharacterFields(name, m.GetDiscordUserId())
	if err != nil {
		return nil, err
	}

	// Resolve the active campaign and scope the write to it (#342): the store's
	// UPDATE matches (id, campaign_id), so a Character in another campaign is never
	// mutable through this operator's session — it reads back as CodeNotFound.
	c, err := s.active.campaignFor(ctx, "UpdateCharacter", "character_id", id)
	if err != nil {
		return nil, err
	}

	updated, err := s.store.UpdateCharacter(ctx, storage.CharacterUpdate{
		ID:            id,
		CampaignID:    c.ID,
		Name:          name,
		Aliases:       m.GetAliases(),
		DiscordUserID: discordUserID,
	})
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrNotFound):
			return nil, connect.NewError(connect.CodeNotFound, errors.New("character not found"))
		case errors.Is(err, storage.ErrConflict):
			return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("a character for that discord user already exists in this campaign"))
		default:
			return nil, internalErr(s.active.logger(), "UpdateCharacter: store update failed", err, "character_id", id)
		}
	}
	// A rebind or rename changes how this Discord User resolves: drop the campaign's
	// cached resolutions so the next projected line reflects it (#281).
	s.invalidateSpeakers(updated.CampaignID)
	return connect.NewResponse(&managementv1.UpdateCharacterResponse{Character: toProtoCharacter(ctx, updated)}), nil
}

// DeleteCharacter removes a Player Character by id. An unparsable id is
// CodeInvalidArgument; a missing id is CodeNotFound; a storage failure is
// CodeInternal.
func (s *characterRoster) DeleteCharacter(
	ctx context.Context,
	req *connect.Request[managementv1.DeleteCharacterRequest],
) (*connect.Response[managementv1.DeleteCharacterResponse], error) {
	id, err := uuid.Parse(req.Msg.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid character id"))
	}

	// Resolve the active campaign and scope the delete to it (#342): the store's
	// DELETE matches (id, campaign_id), so another campaign's Character is never
	// removable through this session — it reads back as CodeNotFound.
	c, err := s.active.campaignFor(ctx, "DeleteCharacter", "character_id", id)
	if err != nil {
		return nil, err
	}

	switch err := s.store.DeleteCharacter(ctx, c.ID, id); {
	case err == nil:
		// The deleted mapping's Discord User now falls back to guild name / generic
		// label: drop the active campaign's cached resolutions (#281).
		s.invalidateSpeakers(c.ID)
		return connect.NewResponse(&managementv1.DeleteCharacterResponse{}), nil
	case errors.Is(err, storage.ErrNotFound):
		return nil, connect.NewError(connect.CodeNotFound, errors.New("character not found"))
	default:
		return nil, internalErr(s.active.logger(), "DeleteCharacter: store delete failed", err, "character_id", id)
	}
}

// validateCharacterFields enforces the shared create/update input rules: a
// non-empty (trimmed) name and a discord_user_id that is a Discord snowflake —
// decimal digits only (ADR-0003: the Discord User ID is the mandatory identity).
// It returns the validated discord_user_id or a CodeInvalidArgument error.
func validateCharacterFields(trimmedName, discordUserID string) (string, error) {
	if trimmedName == "" {
		return "", connect.NewError(connect.CodeInvalidArgument, errors.New("name must not be empty"))
	}
	if !isSnowflake(discordUserID) {
		return "", connect.NewError(connect.CodeInvalidArgument, errors.New("discord_user_id must be a discord snowflake (digits only)"))
	}
	return discordUserID, nil
}

// toProtoCharacter maps a storage.Character onto its wire representation. The
// nullable linked_user_id becomes "" when dormant (unset until Discord OAuth,
// ADR-0003), and node_id is "" while no wiki entry is linked. standin_allowed
// is the ONE consent rule (storage.Character.StandInAllowed), computed here so
// the web never re-derives it; is_own marks the Character bound to the calling
// user's own Discord account, for which the GM decides as its player (ADR-0066).
func toProtoCharacter(ctx context.Context, c storage.Character) *managementv1.Character {
	pc := &managementv1.Character{
		Id:               c.ID.String(),
		Name:             c.Name,
		Aliases:          c.Aliases,
		DiscordUserId:    c.DiscordUserID,
		StandinConsent:   c.StandInConsent,
		StandinConsentBy: c.StandInConsentBy,
		StandinVoice:     unmarshalVoice(c.StandInVoice),
		PlayerHasAccount: c.PlayerHasAccount,
		PlayerIsGuest:    c.PlayerIsGuest,
		EntryReadable:    c.EntryReadable,
		StandinAllowed:   c.StandInAllowed(),
		IsOwn:            isOwnCharacter(ctx, c),
	}
	if c.LinkedUserID != nil {
		pc.LinkedUserId = *c.LinkedUserID
	}
	if c.NodeID.Valid {
		pc.NodeId = c.NodeID.UUID.String()
	}
	return pc
}

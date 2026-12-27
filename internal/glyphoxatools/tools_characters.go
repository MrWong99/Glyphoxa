package glyphoxatools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

func (s *Service) resolveCharacter(ctx context.Context, campaignID uuid.UUID, target string) (storage.Character, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return storage.Character{}, fmt.Errorf("%w: target character name or id must not be empty", ErrInvalidArgs)
	}
	chars, err := s.store.ListCharacters(ctx, campaignID)
	if err != nil {
		return storage.Character{}, err
	}
	if id, err := uuid.Parse(target); err == nil {
		for _, c := range chars {
			if c.ID == id {
				return c, nil
			}
		}
		return storage.Character{}, fmt.Errorf("%w: no player character found with id %q", ErrNotFound, target)
	}
	var hits []storage.Character
	for _, c := range chars {
		if strings.EqualFold(c.Name, target) {
			hits = append(hits, c)
		}
	}
	if len(hits) == 0 {
		return storage.Character{}, fmt.Errorf("%w: no player character named %q in this campaign", ErrNotFound, target)
	}
	if len(hits) > 1 {
		return storage.Character{}, fmt.Errorf("%w: multiple player characters named %q; specify the UUID instead", ErrConflict, target)
	}
	return hits[0], nil
}

// --- create_character (GM-only) ---------------------------------------------

func (s *Service) execCreateCharacter(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Name          string   `json:"name"`
		DiscordUserID string   `json:"discord_user_id"`
		Aliases       []string `json:"aliases"`
		StandInVoice  string   `json:"standin_voice"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	name := strings.TrimSpace(a.Name)
	if name == "" {
		return Result{}, fmt.Errorf("%w: name must not be empty", ErrInvalidArgs)
	}
	uid := strings.TrimSpace(a.DiscordUserID)
	if !isDiscordSnowflake(uid) {
		return Result{}, fmt.Errorf("%w: discord_user_id must be a valid Discord snowflake (digits only)", ErrInvalidArgs)
	}

	id, err := s.store.CreateCharacter(ctx, storage.NewCharacter{
		CampaignID:    caller.CampaignID,
		Name:          name,
		Aliases:       cleanStrings(a.Aliases),
		DiscordUserID: uid,
		StandInVoice:  applyVoiceSelection(nil, a.StandInVoice, s.campaignLanguage(ctx, caller)),
	})
	if err != nil {
		if errors.Is(err, storage.ErrConflict) {
			return Result{}, fmt.Errorf("%w: a character for Discord user %s already exists in this campaign", ErrConflict, uid)
		}
		return Result{}, mapStoreErr("create_character", err)
	}
	if s.speakers != nil {
		s.speakers.InvalidateCampaign(caller.CampaignID)
	}
	return Result{
		Data: map[string]any{
			"id":              id.String(),
			"name":            name,
			"discord_user_id": uid,
		},
		Text:    fmt.Sprintf("Created Player Character %q (id: %s, discord_user_id: %s).", name, id, uid),
		Targets: map[string]string{"character_id": id.String()},
	}, nil
}

// --- update_character (GM-only, never alters Stand-in consent) --------------

func (s *Service) execUpdateCharacter(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Target        string    `json:"target"`
		Name          *string   `json:"name"`
		DiscordUserID *string   `json:"discord_user_id"`
		Aliases       *[]string `json:"aliases"`
		StandInVoice  *string   `json:"standin_voice"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	existing, err := s.resolveCharacter(ctx, caller.CampaignID, a.Target)
	if err != nil {
		return Result{}, fmt.Errorf("update_character: %w", err)
	}

	upd := storage.CharacterUpdate{
		ID:            existing.ID,
		CampaignID:    caller.CampaignID,
		Name:          existing.Name,
		Aliases:       existing.Aliases,
		DiscordUserID: existing.DiscordUserID,
	}
	if a.Name != nil {
		n := strings.TrimSpace(*a.Name)
		if n == "" {
			return Result{}, fmt.Errorf("%w: name must not be empty", ErrInvalidArgs)
		}
		upd.Name = n
	}
	if a.DiscordUserID != nil {
		uid := strings.TrimSpace(*a.DiscordUserID)
		if !isDiscordSnowflake(uid) {
			return Result{}, fmt.Errorf("%w: discord_user_id must be a valid Discord snowflake (digits only)", ErrInvalidArgs)
		}
		upd.DiscordUserID = uid
	}
	if a.Aliases != nil {
		upd.Aliases = cleanStrings(*a.Aliases)
	}

	updated, err := s.store.UpdateCharacter(ctx, upd)
	if err != nil {
		if errors.Is(err, storage.ErrConflict) {
			return Result{}, fmt.Errorf("%w: another character is already bound to Discord user %s", ErrConflict, upd.DiscordUserID)
		}
		return Result{}, mapStoreErr("update_character", err)
	}
	if a.StandInVoice != nil {
		voiceBlob := json.RawMessage(applyVoiceSelection(existing.StandInVoice, *a.StandInVoice, s.campaignLanguage(ctx, caller)))
		// Consent MUST be nil — this tool never alters Stand-in Consent.
		updated, err = s.store.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{
			ID:         existing.ID,
			CampaignID: caller.CampaignID,
			Voice:      &voiceBlob,
		})
		if err != nil {
			return Result{}, mapStoreErr("update_character (standin_voice)", err)
		}
	}
	if s.speakers != nil {
		s.speakers.InvalidateCampaign(caller.CampaignID)
	}
	voiceID := unmarshalVoice(updated.StandInVoice)
	displayVoice := voiceID
	if displayVoice == "" {
		displayVoice = "unset"
	}
	return Result{
		Data: map[string]any{
			"id":              updated.ID.String(),
			"name":            updated.Name,
			"discord_user_id": updated.DiscordUserID,
			"standin_voice":   voiceID,
		},
		Text: fmt.Sprintf("Updated Player Character %q (id: %s, discord_user_id: %s, standin_voice: %s).",
			updated.Name, updated.ID, updated.DiscordUserID, displayVoice),
		Targets: map[string]string{"character_id": updated.ID.String()},
	}, nil
}

// --- delete_character (GM-only, blocked on SurfaceVoice) --------------------

func (s *Service) execDeleteCharacter(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Target string `json:"target"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	existing, err := s.resolveCharacter(ctx, caller.CampaignID, a.Target)
	if err != nil {
		return Result{}, fmt.Errorf("delete_character: %w", err)
	}
	if err := s.store.DeleteCharacter(ctx, caller.CampaignID, existing.ID); err != nil {
		return Result{}, mapStoreErr("delete_character", err)
	}
	if s.speakers != nil {
		s.speakers.InvalidateCampaign(caller.CampaignID)
	}
	return Result{
		Data: map[string]any{
			"id":      existing.ID.String(),
			"name":    existing.Name,
			"deleted": true,
		},
		Text:    fmt.Sprintf("Deleted Player Character %q (id: %s).", existing.Name, existing.ID),
		Targets: map[string]string{"character_id": existing.ID.String()},
	}, nil
}

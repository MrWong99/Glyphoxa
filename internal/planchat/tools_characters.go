package planchat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Player Character (PC) management tools for the GM planning chat:
// list_characters, create_character, update_character, delete_character.
// Stand-in Consent is deliberately never mutated here (ADR-0066: consent
// belongs to the player / explicit consent surface).

func isDiscordSnowflake(s string) bool {
	if len(s) < 15 || len(s) > 22 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func resolveCharacter(ctx context.Context, store ManagementStore, campaignID uuid.UUID, target string) (storage.Character, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return storage.Character{}, errors.New("target character name or id must not be empty")
	}
	chars, err := store.ListCharacters(ctx, campaignID)
	if err != nil {
		return storage.Character{}, err
	}
	if id, err := uuid.Parse(target); err == nil {
		for _, c := range chars {
			if c.ID == id {
				return c, nil
			}
		}
		return storage.Character{}, fmt.Errorf("no player character found with id %q", target)
	}
	var hits []storage.Character
	for _, c := range chars {
		if strings.EqualFold(c.Name, target) {
			hits = append(hits, c)
		}
	}
	if len(hits) == 0 {
		return storage.Character{}, fmt.Errorf("no player character named %q in this campaign", target)
	}
	if len(hits) > 1 {
		return storage.Character{}, fmt.Errorf("multiple player characters named %q; specify the UUID instead", target)
	}
	return hits[0], nil
}

// --- list_characters --------------------------------------------------------

type listCharactersTool struct {
	store      ManagementStore
	campaignID uuid.UUID
}

func (listCharactersTool) Name() string { return "list_characters" }

func (listCharactersTool) Description() string {
	return "List this campaign's Player Characters (PCs) with their IDs, names, aliases, Discord user IDs, " +
		"stand-in voice IDs, and stand-in consent status."
}

func (listCharactersTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type": "object", "properties": {}}`)
}

func (listCharactersTool) ReadOnly() bool      { return true }
func (listCharactersTool) SupportsScope() bool { return false }

func (t listCharactersTool) Execute(ctx context.Context, _ json.RawMessage, _ any) (string, error) {
	chars, err := t.store.ListCharacters(ctx, t.campaignID)
	if err != nil {
		return "", fmt.Errorf("list_characters: %w", err)
	}
	if len(chars) == 0 {
		return "No player characters are registered in this campaign yet.", nil
	}
	var b strings.Builder
	b.WriteString("Player characters:\n")
	for _, c := range chars {
		voiceID := unmarshalVoice(c.StandInVoice)
		if voiceID == "" {
			voiceID = "unset"
		}
		fmt.Fprintf(&b, "- %s (id: %s, discord_user_id: %s, standin_voice: %s, standin_allowed: %t)",
			c.Name, c.ID, c.DiscordUserID, voiceID, c.StandInAllowed())
		if len(c.Aliases) > 0 {
			fmt.Fprintf(&b, ", aliases: [%s]", strings.Join(c.Aliases, ", "))
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// --- create_character -------------------------------------------------------

type createCharacterTool struct {
	store      ManagementStore
	speakers   SpeakerInvalidator
	campaignID uuid.UUID
	language   string
}

func (createCharacterTool) Name() string { return "create_character" }

func (createCharacterTool) Description() string {
	return "Create a new Player Character (PC) bound to a Discord user snowflake ID, with optional aliases " +
		"and stand-in TTS voice_id."
}

func (createCharacterTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "Character name (required)."},
    "discord_user_id": {"type": "string", "description": "Player's Discord user ID snowflake (digits only, required)."},
    "aliases": {"type": "array", "items": {"type": "string"}, "description": "Optional nicknames or alternate spellings."},
    "standin_voice": {"type": "string", "description": "Optional TTS voice_id for Stand-in mode."}
  },
  "required": ["name", "discord_user_id"]
}`)
}

func (createCharacterTool) ReadOnly() bool      { return false }
func (createCharacterTool) DirectWrite() bool   { return true }
func (createCharacterTool) SupportsScope() bool { return false }

func (t createCharacterTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Name          string   `json:"name"`
		DiscordUserID string   `json:"discord_user_id"`
		Aliases       []string `json:"aliases"`
		StandInVoice  string   `json:"standin_voice"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("create_character: invalid arguments: %w", err)
	}
	name := strings.TrimSpace(a.Name)
	if name == "" {
		return "", errors.New("create_character: name must not be empty")
	}
	uid := strings.TrimSpace(a.DiscordUserID)
	if !isDiscordSnowflake(uid) {
		return "", errors.New("create_character: discord_user_id must be a valid Discord snowflake (digits only)")
	}
	id, err := t.store.CreateCharacter(ctx, storage.NewCharacter{
		CampaignID:    t.campaignID,
		Name:          name,
		Aliases:       cleanStrings(a.Aliases),
		DiscordUserID: uid,
		StandInVoice:  applyVoiceSelection(nil, a.StandInVoice, t.language),
	})
	if err != nil {
		if errors.Is(err, storage.ErrConflict) {
			return "", fmt.Errorf("create_character: a character for Discord user %s already exists in this campaign", uid)
		}
		return "", fmt.Errorf("create_character: %w", err)
	}
	if t.speakers != nil {
		t.speakers.InvalidateCampaign(t.campaignID)
	}
	return fmt.Sprintf("Created Player Character %q (id: %s, discord_user_id: %s).", name, id, uid), nil
}

// --- update_character -------------------------------------------------------

type updateCharacterTool struct {
	store      ManagementStore
	speakers   SpeakerInvalidator
	campaignID uuid.UUID
	language   string
}

func (updateCharacterTool) Name() string { return "update_character" }

func (updateCharacterTool) Description() string {
	return "Update an existing Player Character's name, aliases, Discord user ID, or stand-in voice_id. " +
		"Omitted fields remain unchanged. Never alters Stand-in consent."
}

func (updateCharacterTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Current name or UUID of the Player Character."},
    "name": {"type": "string", "description": "New character name."},
    "discord_user_id": {"type": "string", "description": "New Discord user ID snowflake."},
    "aliases": {"type": "array", "items": {"type": "string"}, "description": "Replacement alias list ([] clears)."},
    "standin_voice": {"type": "string", "description": "New Stand-in TTS voice_id (\"\" clears)."}
  },
  "required": ["target"]
}`)
}

func (updateCharacterTool) ReadOnly() bool      { return false }
func (updateCharacterTool) DirectWrite() bool   { return true }
func (updateCharacterTool) SupportsScope() bool { return false }

func (t updateCharacterTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Target        string    `json:"target"`
		Name          *string   `json:"name"`
		DiscordUserID *string   `json:"discord_user_id"`
		Aliases       *[]string `json:"aliases"`
		StandInVoice  *string   `json:"standin_voice"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("update_character: invalid arguments: %w", err)
	}
	existing, err := resolveCharacter(ctx, t.store, t.campaignID, a.Target)
	if err != nil {
		return "", fmt.Errorf("update_character: %w", err)
	}

	upd := storage.CharacterUpdate{
		ID:            existing.ID,
		CampaignID:    t.campaignID,
		Name:          existing.Name,
		Aliases:       existing.Aliases,
		DiscordUserID: existing.DiscordUserID,
	}
	if a.Name != nil {
		n := strings.TrimSpace(*a.Name)
		if n == "" {
			return "", errors.New("update_character: name must not be empty")
		}
		upd.Name = n
	}
	if a.DiscordUserID != nil {
		uid := strings.TrimSpace(*a.DiscordUserID)
		if !isDiscordSnowflake(uid) {
			return "", errors.New("update_character: discord_user_id must be a valid Discord snowflake (digits only)")
		}
		upd.DiscordUserID = uid
	}
	if a.Aliases != nil {
		upd.Aliases = cleanStrings(*a.Aliases)
	}

	updated, err := t.store.UpdateCharacter(ctx, upd)
	if err != nil {
		if errors.Is(err, storage.ErrConflict) {
			return "", fmt.Errorf("update_character: another character is already bound to Discord user %s", upd.DiscordUserID)
		}
		return "", fmt.Errorf("update_character: %w", err)
	}
	if a.StandInVoice != nil {
		voiceBlob := json.RawMessage(applyVoiceSelection(existing.StandInVoice, *a.StandInVoice, t.language))
		updated, err = t.store.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{
			ID:         existing.ID,
			CampaignID: t.campaignID,
			Voice:      &voiceBlob,
		})
		if err != nil {
			return "", fmt.Errorf("update_character (standin_voice): %w", err)
		}
	}
	if t.speakers != nil {
		t.speakers.InvalidateCampaign(t.campaignID)
	}
	voiceID := unmarshalVoice(updated.StandInVoice)
	if voiceID == "" {
		voiceID = "unset"
	}
	return fmt.Sprintf("Updated Player Character %q (id: %s, discord_user_id: %s, standin_voice: %s).",
		updated.Name, updated.ID, updated.DiscordUserID, voiceID), nil
}

// --- delete_character -------------------------------------------------------

type deleteCharacterTool struct {
	store      ManagementStore
	speakers   SpeakerInvalidator
	campaignID uuid.UUID
}

func (deleteCharacterTool) Name() string { return "delete_character" }

func (deleteCharacterTool) Description() string {
	return "Delete a Player Character (PC) from this campaign."
}

func (deleteCharacterTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Name or UUID of the Player Character to delete."}
  },
  "required": ["target"]
}`)
}

func (deleteCharacterTool) ReadOnly() bool      { return false }
func (deleteCharacterTool) DirectWrite() bool   { return true }
func (deleteCharacterTool) SupportsScope() bool { return false }

func (t deleteCharacterTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Target string `json:"target"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("delete_character: invalid arguments: %w", err)
	}
	existing, err := resolveCharacter(ctx, t.store, t.campaignID, a.Target)
	if err != nil {
		return "", fmt.Errorf("delete_character: %w", err)
	}
	if err := t.store.DeleteCharacter(ctx, t.campaignID, existing.ID); err != nil {
		return "", fmt.Errorf("delete_character: %w", err)
	}
	if t.speakers != nil {
		t.speakers.InvalidateCampaign(t.campaignID)
	}
	return fmt.Sprintf("Deleted Player Character %q (id: %s).", existing.Name, existing.ID), nil
}

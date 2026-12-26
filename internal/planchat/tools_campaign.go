package planchat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Campaign-settings tools for the GM planning chat: read and update
// non-critical campaign metadata (name, system, language, recap_style,
// highlight detector thresholds). Critical or privacy-sensitive settings
// (archiving, deleting, recording consent tape_armed, provider keys, spend
// caps, Discord guild links, guest access) are intentionally excluded.

// --- get_campaign -----------------------------------------------------------

type getCampaignTool struct {
	store      ManagementStore
	tenantID   uuid.UUID
	campaignID uuid.UUID
}

func (getCampaignTool) Name() string { return "get_campaign" }

func (getCampaignTool) Description() string {
	return "Read this campaign's current settings: name, game system, spoken language, recap style, " +
		"recording status (read-only), and session highlight detector thresholds."
}

func (getCampaignTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type": "object", "properties": {}}`)
}

func (getCampaignTool) ReadOnly() bool      { return true }
func (getCampaignTool) SupportsScope() bool { return false }

func (t getCampaignTool) Execute(ctx context.Context, _ json.RawMessage, _ any) (string, error) {
	c, err := t.store.GetCampaignInTenant(ctx, t.tenantID, t.campaignID)
	if err != nil {
		return "", fmt.Errorf("get_campaign: %w", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Campaign: %s (id: %s)\n", c.Name, c.ID)
	fmt.Fprintf(&b, "- System: %s\n", orUnset(c.System))
	fmt.Fprintf(&b, "- Language: %s\n", orUnset(c.Language))
	fmt.Fprintf(&b, "- Recap style: %s\n", orUnset(c.RecapStyle))
	fmt.Fprintf(&b, "- Highlight bar: %.1f (0 = default 8.0)\n", c.HighlightBar)
	fmt.Fprintf(&b, "- Highlight confirm windows: %d (0 = default 2)\n", c.HighlightConfirmWindows)
	fmt.Fprintf(&b, "- Rollover tape armed (read-only): %t", c.TapeArmed)
	return b.String(), nil
}

func orUnset(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(unset)"
	}
	return s
}

// --- update_campaign --------------------------------------------------------

type updateCampaignTool struct {
	store      ManagementStore
	tenantID   uuid.UUID
	campaignID uuid.UUID
}

func (updateCampaignTool) Name() string { return "update_campaign" }

func (updateCampaignTool) Description() string {
	return "Update non-critical settings of this campaign: name, game system, spoken language (e.g. \"de\", \"en\"), " +
		"recap style, or session highlight thresholds (0–10, 0 resets to default). Omitted fields stay unchanged."
}

func (updateCampaignTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "New campaign name."},
    "system": {"type": "string", "description": "TTRPG system or setting name (e.g. \"D&D 5e\", \"Core Keeper\", \"DSA 5\")."},
    "language": {"type": "string", "description": "Spoken campaign language code (e.g. \"de\", \"en\")."},
    "recap_style": {"type": "string", "description": "Free-text tone/format instructions for session recaps (\"\" clears to default)."},
    "highlight_bar": {"type": "number", "minimum": 0, "maximum": 10, "description": "Highlight detector score threshold 0–10 (0 restores default 8.0)."},
    "highlight_confirm_windows": {"type": "integer", "minimum": 0, "maximum": 10, "description": "Consecutive highlight confirm windows 0–10 (0 restores default 2)."}
  }
}`)
}

func (updateCampaignTool) ReadOnly() bool      { return false }
func (updateCampaignTool) DirectWrite() bool   { return true }
func (updateCampaignTool) SupportsScope() bool { return false }

func (t updateCampaignTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Name                    *string  `json:"name"`
		System                  *string  `json:"system"`
		Language                *string  `json:"language"`
		RecapStyle              *string  `json:"recap_style"`
		HighlightBar            *float64 `json:"highlight_bar"`
		HighlightConfirmWindows *int     `json:"highlight_confirm_windows"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("update_campaign: invalid arguments: %w", err)
	}
	if a.HighlightBar != nil {
		if math.IsNaN(*a.HighlightBar) || math.IsInf(*a.HighlightBar, 0) || *a.HighlightBar < 0 || *a.HighlightBar > 10 {
			return "", errors.New("update_campaign: highlight_bar must be between 0 and 10")
		}
	}
	if a.HighlightConfirmWindows != nil {
		if *a.HighlightConfirmWindows < 0 || *a.HighlightConfirmWindows > 10 {
			return "", errors.New("update_campaign: highlight_confirm_windows must be between 0 and 10")
		}
	}

	cur, err := t.store.GetCampaignInTenant(ctx, t.tenantID, t.campaignID)
	if err != nil {
		return "", fmt.Errorf("update_campaign: load campaign: %w", err)
	}
	upd := storage.CampaignUpdate{
		TenantID:                t.tenantID,
		ID:                      t.campaignID,
		Name:                    cur.Name,
		System:                  cur.System,
		Language:                cur.Language,
		HighlightBar:            a.HighlightBar,
		HighlightConfirmWindows: a.HighlightConfirmWindows,
	}
	if a.Name != nil {
		n := strings.TrimSpace(*a.Name)
		if n == "" {
			return "", errors.New("update_campaign: name must not be empty")
		}
		upd.Name = n
	}
	if a.System != nil {
		upd.System = strings.TrimSpace(*a.System)
	}
	if a.Language != nil {
		upd.Language = strings.TrimSpace(*a.Language)
	}
	if a.RecapStyle != nil {
		trimmed := strings.TrimSpace(*a.RecapStyle)
		upd.RecapStyle = &trimmed
	}

	updated, err := t.store.UpdateCampaign(ctx, upd)
	if err != nil {
		return "", fmt.Errorf("update_campaign: %w", err)
	}
	return fmt.Sprintf("Updated campaign %q (system: %s, language: %s, recap_style: %s).",
		updated.Name, orUnset(updated.System), orUnset(updated.Language), orUnset(updated.RecapStyle)), nil
}

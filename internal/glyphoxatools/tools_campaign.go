package glyphoxatools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// --- update_campaign (GM-only, non-critical fields only) --------------------

func (s *Service) execUpdateCampaign(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Name                    *string  `json:"name"`
		System                  *string  `json:"system"`
		Language                *string  `json:"language"`
		RecapStyle              *string  `json:"recap_style"`
		HighlightBar            *float64 `json:"highlight_bar"`
		HighlightConfirmWindows *int     `json:"highlight_confirm_windows"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	if a.HighlightBar != nil {
		if math.IsNaN(*a.HighlightBar) || math.IsInf(*a.HighlightBar, 0) || *a.HighlightBar < 0 || *a.HighlightBar > 10 {
			return Result{}, fmt.Errorf("%w: highlight_bar must be between 0 and 10", ErrInvalidArgs)
		}
	}
	if a.HighlightConfirmWindows != nil {
		if *a.HighlightConfirmWindows < 0 || *a.HighlightConfirmWindows > 10 {
			return Result{}, fmt.Errorf("%w: highlight_confirm_windows must be between 0 and 10", ErrInvalidArgs)
		}
	}

	cur, err := s.store.GetCampaignInTenant(ctx, caller.TenantID, caller.CampaignID)
	if err != nil {
		return Result{}, mapStoreErr("update_campaign", err)
	}
	upd := storage.CampaignUpdate{
		TenantID:                caller.TenantID,
		ID:                      caller.CampaignID,
		Name:                    cur.Name,
		System:                  cur.System,
		Language:                cur.Language,
		HighlightBar:            a.HighlightBar,
		HighlightConfirmWindows: a.HighlightConfirmWindows,
		// TapeArmed is intentionally left nil so this tool can never change recording consent.
	}
	if a.Name != nil {
		n := strings.TrimSpace(*a.Name)
		if n == "" {
			return Result{}, fmt.Errorf("%w: name must not be empty", ErrInvalidArgs)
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

	updated, err := s.store.UpdateCampaign(ctx, upd)
	if err != nil {
		return Result{}, mapStoreErr("update_campaign", err)
	}
	return Result{
		Data: map[string]any{
			"id":                        updated.ID.String(),
			"name":                      updated.Name,
			"system":                    updated.System,
			"language":                  updated.Language,
			"recap_style":               updated.RecapStyle,
			"highlight_bar":             updated.HighlightBar,
			"highlight_confirm_windows": updated.HighlightConfirmWindows,
		},
		Text: fmt.Sprintf("Updated campaign %q (system: %s, language: %s, recap_style: %s).",
			updated.Name, orUnset(updated.System), orUnset(updated.Language), orUnset(updated.RecapStyle)),
		Targets: map[string]string{"campaign_id": updated.ID.String()},
	}, nil
}

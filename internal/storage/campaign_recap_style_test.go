//go:build integration

package storage_test

import (
	"context"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestUpdateCampaignRecapStyle pins the per-campaign recap_style column against
// a real Postgres: defaults to "", persists on create and update, leaves the
// stored value untouched when nil (COALESCE semantics), and clears back to ""
// when an explicit empty string is written.
func TestUpdateCampaignRecapStyle(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	// Default "": untouched campaign uses the default Butler recap style.
	c, err := st.GetCampaign(ctx, campaignID)
	if err != nil {
		t.Fatalf("GetCampaign: %v", err)
	}
	if c.RecapStyle != "" {
		t.Fatalf("RecapStyle default = %q, want empty", c.RecapStyle)
	}

	// Set a style.
	style := "Tell the recap as a series of rhyming riddles."
	updated, err := st.UpdateCampaign(ctx, storage.CampaignUpdate{
		TenantID: tenantID, ID: campaignID, Name: c.Name, System: c.System, Language: c.Language,
		RecapStyle: &style,
	})
	if err != nil {
		t.Fatalf("UpdateCampaign (set recap_style): %v", err)
	}
	if updated.RecapStyle != style {
		t.Fatalf("RecapStyle after set = %q, want %q", updated.RecapStyle, style)
	}

	// Omitting RecapStyle (nil) must preserve the stored value.
	updated, err = st.UpdateCampaign(ctx, storage.CampaignUpdate{
		TenantID: tenantID, ID: campaignID, Name: "Renamed", System: c.System, Language: c.Language,
	})
	if err != nil {
		t.Fatalf("UpdateCampaign (rename): %v", err)
	}
	if updated.RecapStyle != style {
		t.Fatalf("RecapStyle after nil update = %q, want %q (COALESCE must not reset)", updated.RecapStyle, style)
	}

	// Explicit "" clears back to the default style.
	empty := ""
	updated, err = st.UpdateCampaign(ctx, storage.CampaignUpdate{
		TenantID: tenantID, ID: campaignID, Name: updated.Name, System: c.System, Language: c.Language,
		RecapStyle: &empty,
	})
	if err != nil {
		t.Fatalf("UpdateCampaign (clear recap_style): %v", err)
	}
	if updated.RecapStyle != "" {
		t.Fatalf("RecapStyle after explicit empty = %q, want empty", updated.RecapStyle)
	}

	// CreateCampaign also persists RecapStyle (used by bundle import).
	createdID, err := st.CreateCampaign(ctx, storage.NewCampaign{
		TenantID:   tenantID,
		Name:       "Grim Tales",
		System:     "Call of Cthulhu",
		Language:   "de",
		RecapStyle: "Düster, ernst und wie ein vergilbter Tagebucheintrag.",
	})
	if err != nil {
		t.Fatalf("CreateCampaign with RecapStyle: %v", err)
	}
	created, err := st.GetCampaign(ctx, createdID)
	if err != nil {
		t.Fatalf("GetCampaign(created): %v", err)
	}
	if created.RecapStyle != "Düster, ernst und wie ein vergilbter Tagebucheintrag." {
		t.Fatalf("created RecapStyle = %q, want persisted value", created.RecapStyle)
	}
}

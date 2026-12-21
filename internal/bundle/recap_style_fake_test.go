package bundle_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

func TestExportImport_RecapStyleRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tenantID := uuid.New()
	const wantStyle = "Tell the recap as a playful rhyming riddle."

	src := newFakeStore()
	campID, err := src.CreateCampaign(ctx, storage.NewCampaign{
		TenantID:   tenantID,
		Name:       "Riddle Quest",
		System:     "D&D 5e",
		Language:   "en",
		RecapStyle: wantStyle,
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}

	exported, err := bundle.Export(ctx, src, campID, bundle.ExportOptions{})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if exported.Campaign.RecapStyle != wantStyle {
		t.Fatalf("exported RecapStyle = %q, want %q", exported.Campaign.RecapStyle, wantStyle)
	}

	var wire bytes.Buffer
	if err := bundle.Encode(&wire, exported); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	decoded, err := bundle.Decode(&wire)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	dst := newFakeStore()
	res, err := bundle.Import(ctx, dst, uuid.New(), decoded)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	got, err := dst.GetCampaign(ctx, res.CampaignID)
	if err != nil {
		t.Fatalf("GetCampaign(imported): %v", err)
	}
	if got.RecapStyle != wantStyle {
		t.Fatalf("imported RecapStyle = %q, want %q", got.RecapStyle, wantStyle)
	}
}

func TestImport_V6BundleWithoutRecapStyleDefaultsEmpty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	raw := []byte(`{"format_version":6,"exported_at":"2026-12-01T12:00:00Z","campaign":{"name":"Legacy","system":"dnd5e","language":"en","agents":[]}}`)
	decoded, err := bundle.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("Decode v6: %v", err)
	}
	dst := newFakeStore()
	res, err := bundle.Import(ctx, dst, uuid.New(), decoded)
	if err != nil {
		t.Fatalf("Import v6: %v", err)
	}
	got, err := dst.GetCampaign(ctx, res.CampaignID)
	if err != nil {
		t.Fatalf("GetCampaign: %v", err)
	}
	if got.RecapStyle != "" {
		t.Fatalf("imported v6 RecapStyle = %q, want empty", got.RecapStyle)
	}
}

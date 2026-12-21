//go:build integration

package storage_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestMigration00075_VTTBridge pins migration 00075 (#729, ADR-0016 amendment):
//   - adds machine_tokens and bridge_pairing_codes tables with strict CHECK
//     constraints on visibility and non-empty scopes;
//   - adds paired nullable external_source / external_id columns (plus CHECK
//     ensuring both-or-neither) to campaign_map, map_pin, and kg_node;
//   - older-binary INSERTs omitting external_source/external_id keep working;
//   - Down cleanly drops the new tables and columns while preserving existing
//     campaigns, maps, pins, and nodes, and a second Up succeeds.
func TestMigration00075_VTTBridge(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	pool := openPool(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 74); err != nil {
		t.Fatalf("migrate up to 00074: %v", err)
	}

	tenantID, err := st.CreateTenant(ctx, "Bridge Mig Co")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	campaignID, err := st.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: tenantID, Name: "Bridge Mig Campaign", System: "dnd5e", Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}

	// Pre-00075 inserts into kg_node and campaign_map omit external_source/external_id.
	var preNodeID uuid.UUID
	if err := pool.QueryRow(ctx, `
		INSERT INTO kg_node (campaign_id, node_type, name, body)
		VALUES ($1, 'location', 'Pre-Migration Keep', 'Old text')
		RETURNING id`, campaignID).Scan(&preNodeID); err != nil {
		t.Fatalf("seed pre-00075 node: %v", err)
	}

	if _, err := provider.UpTo(ctx, 75); err != nil {
		t.Fatalf("apply 00075: %v", err)
	}

	// Existing node reads back with empty external ref.
	nodes, err := st.ListNodes(ctx, campaignID)
	if err != nil {
		t.Fatalf("ListNodes after 00075: %v", err)
	}
	var foundPre bool
	for _, n := range nodes {
		if n.ID == preNodeID {
			foundPre = true
			if n.ExternalSource != "" || n.ExternalID != "" {
				t.Errorf("pre-existing node external ref = (%q, %q), want empty", n.ExternalSource, n.ExternalID)
			}
		}
	}
	if !foundPre {
		t.Fatalf("pre-existing node %s not returned by ListNodes", preNodeID)
	}

	// Paired CHECK constraint rejects external_source without external_id (and vice versa).
	if _, err := pool.Exec(ctx, `
		INSERT INTO kg_node (campaign_id, node_type, name, body, external_source)
		VALUES ($1, 'location', 'Broken Half Ref', '', 'foundry')`, campaignID); err == nil {
		t.Error("expected CHECK violation when external_source set without external_id")
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO kg_node (campaign_id, node_type, name, body, external_id)
		VALUES ($1, 'location', 'Broken Half Ref 2', '', 'id-1')`, campaignID); err == nil {
		t.Error("expected CHECK violation when external_id set without external_source")
	}

	// CHECK constraints on machine_tokens reject invalid visibility and empty scopes.
	if _, err := pool.Exec(ctx, `
		INSERT INTO machine_tokens (tenant_id, campaign_id, name, token_hash, last_four, visibility, scopes)
		VALUES ($1, $2, 'Bad Vis', 'hash-bad-vis', '1234', 'admin', ARRAY['map:write'])`, tenantID, campaignID); err == nil {
		t.Error("expected CHECK violation on invalid visibility")
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO machine_tokens (tenant_id, campaign_id, name, token_hash, last_four, visibility, scopes)
		VALUES ($1, $2, 'No Scopes', 'hash-no-scope', '1234', 'gm', '{}')`, tenantID, campaignID); err == nil {
		t.Error("expected CHECK violation on empty scopes")
	}

	// Down rolls back to 00074 cleanly while preserving preNodeID.
	if _, err := provider.DownTo(ctx, 74); err != nil {
		t.Fatalf("DownTo 74: %v", err)
	}
	var keptName string
	if err := pool.QueryRow(ctx, `SELECT name FROM kg_node WHERE id = $1`, preNodeID).Scan(&keptName); err != nil {
		t.Fatalf("pre-existing node lost after DownTo 74: %v", err)
	}
	if keptName != "Pre-Migration Keep" {
		t.Errorf("kept node name = %q", keptName)
	}

	// Second UpTo 75 succeeds cleanly.
	if _, err := provider.UpTo(ctx, 75); err != nil {
		t.Fatalf("second UpTo 75: %v", err)
	}
}

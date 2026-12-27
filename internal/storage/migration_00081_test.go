//go:build integration

package storage_test

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestMigration00081_GlyphoxaToolsAndScopes pins migration 00081 Up and Down:
//   - widens machine_tokens.scopes and bridge_pairing_codes.scopes CHECKs to
//     accept glyphoxa:read, cast:write, campaign:write, and session:write;
//   - backfills the 23 new voice grants on existing Butlers without touching
//     chat grants or Character NPCs, and extends create_campaign_butler() so
//     new campaigns receive all 28 voice grants + 7 chat grants;
//   - Down cleanly restores the 00068 trigger body, removes only the 23 new
//     voice grants, safely narrows/drops rows carrying the new scopes, and
//     re-applies the stricter pre-00081 CHECK constraints.
func TestMigration00081_GlyphoxaToolsAndScopes(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	pool := openPool(t, dsn)
	ctx := context.Background()

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 80); err != nil {
		t.Fatalf("migrate up to 00080: %v", err)
	}

	var tenantID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO tenant (name) VALUES ('Tools Co') RETURNING id`).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	newCampaign := func(name string) (campaignID, butlerID uuid.UUID) {
		t.Helper()
		if err := pool.QueryRow(ctx,
			`INSERT INTO campaign (tenant_id, name) VALUES ($1, $2) RETURNING id`, tenantID, name).Scan(&campaignID); err != nil {
			t.Fatalf("create campaign %q: %v", name, err)
		}
		if err := pool.QueryRow(ctx,
			`SELECT id FROM agents WHERE campaign_id = $1 AND agent_role = 'butler'`, campaignID).Scan(&butlerID); err != nil {
			t.Fatalf("read butler of %q: %v", name, err)
		}
		return campaignID, butlerID
	}
	grantsOf := func(agentID uuid.UUID, surface string) []string {
		t.Helper()
		rows, err := pool.Query(ctx,
			`SELECT tool_name, config FROM tool_agent_grant WHERE agent_id = $1 AND surface = $2 ORDER BY tool_name`, agentID, surface)
		if err != nil {
			t.Fatalf("list grants: %v", err)
		}
		grants, err := scanNameConfigRows(rows)
		if err != nil {
			t.Fatalf("scan grants: %v", err)
		}
		names := make([]string, 0, len(grants))
		for _, g := range grants {
			names = append(names, g.name)
		}
		return names
	}

	oldCampaign, oldButler := newCampaign("Old Campaign")
	var character uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO agents (campaign_id, agent_role, name) VALUES ($1, 'character', 'Bart') RETURNING id`, oldCampaign).Scan(&character); err != nil {
		t.Fatalf("create character: %v", err)
	}
	voiceBefore := []string{"dice", "kg_query", "recap", "transcript_search", "web_search"}
	chatBefore := []string{"appearances_of", "find_node", "list_scenes", "prepare_scene", "propose_knowledge", "recap", "search_transcripts"}
	if got := grantsOf(oldButler, "voice"); !reflect.DeepEqual(got, voiceBefore) {
		t.Fatalf("Butler voice grants at v80 = %v, want %v", got, voiceBefore)
	}
	if got := grantsOf(oldButler, "chat"); !reflect.DeepEqual(got, chatBefore) {
		t.Fatalf("Butler chat grants at v80 = %v, want %v", got, chatBefore)
	}

	// Pre-00081 CHECK rejects the new scopes.
	if _, err := pool.Exec(ctx, `
		INSERT INTO machine_tokens (tenant_id, campaign_id, name, token_hash, last_four, visibility, scopes)
		VALUES ($1, $2, 'Too Early', 'h-early', '0000', 'gm', ARRAY['glyphoxa:read'])`, tenantID, oldCampaign); err == nil {
		t.Fatal("expected v80 CHECK violation for glyphoxa:read")
	}

	// --- Up.
	if _, err := provider.UpTo(ctx, 81); err != nil {
		t.Fatalf("migrate up to 00081: %v", err)
	}

	voiceAfter := []string{
		"create_character", "create_node", "create_npc", "dice",
		"get_campaign", "get_session_state", "glyphoxa_help", "kg_query",
		"list_agents", "list_characters", "list_highlights", "list_proposals",
		"list_scenes", "list_voices", "manage_edge", "prepare_scene",
		"recap", "set_agent_mute", "set_party_marker", "set_standin",
		"set_tool_grant", "switch_scene", "transcript_search", "update_agent",
		"update_campaign", "update_character", "update_node", "web_search",
	}
	_, newButler := newCampaign("New Campaign")
	for name, id := range map[string]uuid.UUID{"old Butler": oldButler, "new Butler": newButler} {
		if got := grantsOf(id, "voice"); !reflect.DeepEqual(got, voiceAfter) {
			t.Errorf("%s voice grants after 00081 = %v, want %v", name, got, voiceAfter)
		}
		if got := grantsOf(id, "chat"); !reflect.DeepEqual(got, chatBefore) {
			t.Errorf("%s chat grants after 00081 = %v, want %v (untouched)", name, got, chatBefore)
		}
	}
	if got := grantsOf(character, "voice"); len(got) != 0 {
		t.Errorf("Character NPC voice grants after 00081 = %v, want none", got)
	}

	// New scopes accepted on both machine_tokens and bridge_pairing_codes; unknown scopes still rejected.
	if _, err := pool.Exec(ctx, `
		INSERT INTO machine_tokens (tenant_id, campaign_id, name, token_hash, last_four, visibility, scopes)
		VALUES
			($1, $2, 'Mixed', 'h-mixed', '0001', 'gm', ARRAY['kg:read', 'glyphoxa:read', 'session:write']),
			($1, $2, 'New Only', 'h-new-only', '0002', 'gm', ARRAY['cast:write', 'campaign:write'])`,
		tenantID, oldCampaign); err != nil {
		t.Fatalf("insert machine_tokens with new scopes: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO bridge_pairing_codes (tenant_id, campaign_id, name, code_hash, visibility, scopes, expires_at)
		VALUES
			($1, $2, 'Mixed Pair', 'c-mixed', 'gm', ARRAY['recap:read', 'glyphoxa:read'], now() + interval '10 minutes'),
			($1, $2, 'New Pair', 'c-new', 'gm', ARRAY['session:write'], now() + interval '10 minutes')`,
		tenantID, oldCampaign); err != nil {
		t.Fatalf("insert bridge_pairing_codes with new scopes: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO machine_tokens (tenant_id, campaign_id, name, token_hash, last_four, visibility, scopes)
		VALUES ($1, $2, 'Unknown', 'h-bad', '0003', 'gm', ARRAY['bogus:scope'])`, tenantID, oldCampaign); err == nil {
		t.Error("expected CHECK violation for unknown scope")
	}

	// --- Down.
	if _, err := provider.DownTo(ctx, 80); err != nil {
		t.Fatalf("migrate down to 00080: %v", err)
	}
	_, restored := newCampaign("Rolled-back Campaign")
	for name, id := range map[string]uuid.UUID{"old Butler": oldButler, "new Butler": newButler, "restored Butler": restored} {
		if got := grantsOf(id, "voice"); !reflect.DeepEqual(got, voiceBefore) {
			t.Errorf("%s voice grants after Down = %v, want %v", name, got, voiceBefore)
		}
		if got := grantsOf(id, "chat"); !reflect.DeepEqual(got, chatBefore) {
			t.Errorf("%s chat grants after Down = %v, want %v", name, got, chatBefore)
		}
	}

	// Mixed token stripped to old scopes; new-only token deleted.
	var mixedScopes []string
	if err := pool.QueryRow(ctx, `SELECT scopes FROM machine_tokens WHERE token_hash = 'h-mixed'`).Scan(&mixedScopes); err != nil {
		t.Fatalf("read mixed token after Down: %v", err)
	}
	if !slices.Equal(mixedScopes, []string{"kg:read"}) {
		t.Errorf("mixed token scopes after Down = %v, want [kg:read]", mixedScopes)
	}
	var newOnlyCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM machine_tokens WHERE token_hash = 'h-new-only'`).Scan(&newOnlyCount); err != nil {
		t.Fatalf("count new-only token after Down: %v", err)
	}
	if newOnlyCount != 0 {
		t.Errorf("new-only token survived Down: count=%d", newOnlyCount)
	}
	var mixedPairScopes []string
	if err := pool.QueryRow(ctx, `SELECT scopes FROM bridge_pairing_codes WHERE code_hash = 'c-mixed'`).Scan(&mixedPairScopes); err != nil {
		t.Fatalf("read mixed pairing code after Down: %v", err)
	}
	if !slices.Equal(mixedPairScopes, []string{"recap:read"}) {
		t.Errorf("mixed pairing code scopes after Down = %v, want [recap:read]", mixedPairScopes)
	}
	var newPairCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM bridge_pairing_codes WHERE code_hash = 'c-new'`).Scan(&newPairCount); err != nil {
		t.Fatalf("count new-only pairing code after Down: %v", err)
	}
	if newPairCount != 0 {
		t.Errorf("new-only pairing code survived Down: count=%d", newPairCount)
	}
	// Restored CHECK rejects new scopes again.
	if _, err := pool.Exec(ctx, `
		INSERT INTO machine_tokens (tenant_id, campaign_id, name, token_hash, last_four, visibility, scopes)
		VALUES ($1, $2, 'After Down', 'h-down', '0004', 'gm', ARRAY['session:write'])`, tenantID, oldCampaign); err == nil {
		t.Error("expected CHECK violation for session:write after Down")
	}

	// Re-applying 00081 works cleanly.
	if _, err := provider.UpTo(ctx, 81); err != nil {
		t.Fatalf("re-apply 00081: %v", err)
	}
	if got := grantsOf(restored, "voice"); !reflect.DeepEqual(got, voiceAfter) {
		t.Errorf("restored Butler voice grants after re-apply = %v, want %v", got, voiceAfter)
	}
}

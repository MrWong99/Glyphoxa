//go:build integration

package storage_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// seedLimitRows puts one row of every counted kind into campaignID, with the
// given body and History text, and returns the Node it made.
func seedLimitRows(t *testing.T, pool *pgxpool.Pool, st *storage.Store, tenantID, campaignID uuid.UUID, body, line, chunk string) {
	t.Helper()
	ctx := context.Background()
	exec := func(what, sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	var a, b, mapID, threadID, vsID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO kg_node (campaign_id, node_type, name, body) VALUES ($1, 'npc', 'A', $2) RETURNING id`, campaignID, body).Scan(&a); err != nil {
		t.Fatalf("node a: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO kg_node (campaign_id, node_type, name) VALUES ($1, 'npc', 'B') RETURNING id`, campaignID).Scan(&b); err != nil {
		t.Fatalf("node b: %v", err)
	}
	exec("aspect", `INSERT INTO kg_node_aspect (node_id, campaign_id, key, value, position) VALUES ($1, $2, 'mood', 'grim', 0)`, a, campaignID)
	exec("edge", `INSERT INTO kg_edge (campaign_id, from_node_id, to_node_id, edge_type) VALUES ($1, $2, $3, 'resides_in')`, campaignID, a, b)
	exec("agent", `INSERT INTO agents (campaign_id, agent_role, name, address_only) VALUES ($1, 'character', 'Bart', false)`, campaignID)
	if err := pool.QueryRow(ctx, `INSERT INTO campaign_map (campaign_id, name, blob_key, width_px, height_px) VALUES ($1, 'M', 'k', 10, 10) RETURNING id`, campaignID).Scan(&mapID); err != nil {
		t.Fatalf("map: %v", err)
	}
	exec("pin", `INSERT INTO map_pin (map_id, campaign_id, node_id, x, y) VALUES ($1, $2, $3, 0.5, 0.5)`, mapID, campaignID, a)
	exec("board", `INSERT INTO kg_board (campaign_id, name) VALUES ($1, 'Board')`, campaignID)
	if err := pool.QueryRow(ctx, `INSERT INTO planning_thread (campaign_id, title) VALUES ($1, 'T') RETURNING id`, campaignID).Scan(&threadID); err != nil {
		t.Fatalf("thread: %v", err)
	}
	exec("message", `INSERT INTO planning_message (thread_id, campaign_id, seq, role, content) VALUES ($1, $2, 1, 'user', 'hey')`, threadID, campaignID)
	var charID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO character (campaign_id, name, discord_user_id) VALUES ($1, 'Pc', $2) RETURNING id`, campaignID, "4"+strings.Repeat("0", 17)).Scan(&charID); err != nil {
		t.Fatalf("character: %v", err)
	}
	guest, err := st.UpsertUser(ctx, storage.UpsertUserParams{DiscordUserID: uuid.NewString()[:18], Name: "G"})
	if err != nil {
		t.Fatal(err)
	}
	exec("guest", `INSERT INTO campaign_guest (campaign_id, user_id) VALUES ($1, $2)`, campaignID, guest.ID)
	exec("invitation live", `INSERT INTO invitation (kind, token_hash, campaign_id) VALUES ('campaign', $1, $2)`, uuid.NewString(), campaignID)
	exec("invitation revoked", `INSERT INTO invitation (kind, token_hash, campaign_id, revoked_at) VALUES ('campaign', $1, $2, now())`, uuid.NewString(), campaignID)
	exec("invitation expired", `INSERT INTO invitation (kind, token_hash, campaign_id, expires_at) VALUES ('campaign', $1, $2, now() - interval '1 hour')`, uuid.NewString(), campaignID)
	exec("blob", `INSERT INTO blob (key, tenant_id, content_type, size, bytes) VALUES ($1, $2, 'image/png', 1000, '\x00')`, uuid.NewString(), tenantID)
	exec("theme", `INSERT INTO themes (tenant_id, name, mode, manifest_json) VALUES ($1, 'Quota Theme', 'dark', '{"schema_version":1}')`, tenantID)
	if err := pool.QueryRow(ctx, `INSERT INTO voice_sessions (campaign_id, status) VALUES ($1, 'ended') RETURNING id`, campaignID).Scan(&vsID); err != nil {
		t.Fatalf("session: %v", err)
	}
	exec("line", `INSERT INTO transcript_line (voice_session_id, campaign_id, line_id, seq, who, kind, ts, text) VALUES ($1, $2, 'u:1', 1, 'P', 'player', now(), $3)`, vsID, campaignID, line)
	exec("chunk", `INSERT INTO transcript_chunk (campaign_id, voice_session_id, content) VALUES ($1, $2, $3)`, campaignID, vsID, chunk)
	// History rows weigh too (ADR-0069): an Appearance 256, a Journal Entry its text + 256.
	exec("appearance", `INSERT INTO node_appearance (node_id, campaign_id, voice_session_id, line_id, at) VALUES ($1, $2, $3, 'u:1', now())`, a, campaignID, vsID)
	exec("journal", `INSERT INTO character_journal (campaign_id, character_id, voice_session_id, discord_user_id, was_at) VALUES ($1, $2, $3, '4', 'ab')`, campaignID, charID, vsID)
}

func TestTenantResourceUsage_AllCountersTenantScoped(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	other, err := st.CreateTenant(ctx, "Other")
	if err != nil {
		t.Fatal(err)
	}
	otherCampaign := insertCampaign(t, st, other, "Other campaign")
	before, err := st.TenantResourceUsage(ctx, tenantID, true)
	if err != nil {
		t.Fatal(err)
	}
	seedLimitRows(t, pool, st, other, otherCampaign, "x", "y", "z")
	seedLimitRows(t, pool, st, tenantID, campaignID, "", "", "")
	got, err := st.TenantResourceUsage(ctx, tenantID, true)
	if err != nil {
		t.Fatal(err)
	}
	want := limits.Usage{
		Campaigns: before.Campaigns, Agents: before.Agents + 1, Nodes: before.Nodes + 2,
		Maps: 1, Edges: 1, Pins: 1, Boards: 1, PlanningThreads: 1, Characters: 1,
		Guests: 1, Invitations: 1, Themes: 1, BlobBytes: 1000,
		TextBytes:    before.TextBytes + int64(len("grim")) + int64(len("hey")) + 256,
		HistoryBytes: 256 + 4096 + 256 + 2 + 256,
	}
	if got != want {
		t.Fatalf("usage =\n %+v\nwant\n %+v", got, want)
	}
	if before.Campaigns != 1 {
		t.Fatalf("campaigns = %d, want 1", before.Campaigns)
	}
}

func TestTenantResourceUsage_TextBytesFormula(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	before, err := st.TenantResourceUsage(ctx, tenantID, false)
	if err != nil {
		t.Fatal(err)
	}
	body := "Grüße" // 7 bytes, 5 runes: octet length, not characters
	seedLimitRows(t, pool, st, tenantID, campaignID, body, "", "")
	got, err := st.TenantResourceUsage(ctx, tenantID, false)
	if err != nil {
		t.Fatal(err)
	}
	if d := got.TextBytes - before.TextBytes; d != 7+4+3+256 {
		t.Fatalf("text bytes delta = %d, want %d", d, 7+4+3+256)
	}
}

func TestTenantResourceUsage_HistoryBytesOnlyWhenAsked(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	seedLimitRows(t, pool, st, tenantID, campaignID, "", "hello", "chunk!")
	without, err := st.TenantResourceUsage(ctx, tenantID, false)
	if err != nil {
		t.Fatal(err)
	}
	if without.HistoryBytes != 0 {
		t.Fatalf("history counted without asking: %d", without.HistoryBytes)
	}
	with, err := st.TenantResourceUsage(ctx, tenantID, true)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(5 + 256 + 6 + 4096 + 256 + 2 + 256); with.HistoryBytes != want {
		t.Fatalf("history bytes = %d, want %d", with.HistoryBytes, want)
	}
}

func TestTenantPlanLimits_EndedSubscriptionHasNoPlan(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	if _, err := st.SyncPlans(ctx, billingSpecs(), false); err != nil {
		t.Fatal(err)
	}
	if _, has, err := st.TenantPlanLimits(ctx, tenantID); err != nil || has {
		t.Fatalf("no subscription: has=%v err=%v", has, err)
	}
	if _, err := st.SetTenantPlan(ctx, tenantID, "all-inclusive"); err != nil {
		t.Fatal(err)
	}
	raw, has, err := st.TenantPlanLimits(ctx, tenantID)
	if err != nil || !has {
		t.Fatalf("active: has=%v err=%v", has, err)
	}
	var bag map[string]int
	if err := json.Unmarshal(raw, &bag); err != nil || bag["max_campaigns"] != 10 {
		t.Fatalf("bag = %s (%v)", raw, err)
	}
	if err := st.EndTenantPlan(ctx, tenantID); err != nil {
		t.Fatal(err)
	}
	if _, has, err := st.TenantPlanLimits(ctx, tenantID); err != nil || has {
		t.Fatalf("ended: has=%v err=%v", has, err)
	}
}

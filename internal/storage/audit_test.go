//go:build integration

package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The Audit Trail round trip (ADR-0068): what a caller knows only by Discord
// id is resolved in the insert, the actor's Active Campaign is filled in, ids
// survive the deletion of what they name, and retention purges by age.
func TestAuditEvents_RoundTrip(t *testing.T) {
	dsn := startPostgres(t)
	if err := storage.MigrateUp(context.Background(), openSQL(t, dsn)); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	pool := openPool(t, dsn)
	st := storage.New(pool)
	ctx := context.Background()

	u, err := st.UpsertUser(ctx, storage.UpsertUserParams{DiscordUserID: "31337", Name: "Ada Quill"})
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	tenant, err := st.ResolveOperatorTenant(ctx, u.ID)
	if err != nil {
		t.Fatalf("ResolveOperatorTenant: %v", err)
	}
	campaign, err := st.CreateCampaign(ctx, storage.NewCampaign{TenantID: tenant.ID, Name: "Saltmarsh", System: "dnd5e", Language: "en"})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if err := st.SetActiveCampaign(ctx, "31337", campaign); err != nil {
		t.Fatalf("SetActiveCampaign: %v", err)
	}

	// A slash command: only the Discord id is known.
	if err := st.AppendAuditEvent(ctx, storage.AuditEvent{
		Source: storage.AuditSourceDiscord, Action: "/glyphoxa start", Outcome: storage.AuditOutcomeOK,
		ActorDiscordID: "31337", TenantID: &tenant.ID, Targets: map[string]string{"guild_id": "9"},
		Duration: 1500 * time.Millisecond,
	}); err != nil {
		t.Fatalf("AppendAuditEvent (discord): %v", err)
	}
	// An old web event by someone with no users row, and an explicit guest Campaign.
	guestCampaign := uuid.New()
	if err := st.AppendAuditEvent(ctx, storage.AuditEvent{
		At: time.Now().Add(-400 * 24 * time.Hour), Source: storage.AuditSourceWeb, Action: "/x/Delete", Outcome: "not_found",
		ActorDiscordID: "404", ActorName: "Ghost", CampaignID: &guestCampaign, Guest: true, IP: "203.0.113.1", UA: "test",
	}); err != nil {
		t.Fatalf("AppendAuditEvent (web): %v", err)
	}

	got, err := st.ListAuditEvents(ctx, storage.AuditFilter{})
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("events = %d, want 2", len(got))
	}
	cmd, old := got[0], got[1] // newest first
	if cmd.ActorUserID == nil || *cmd.ActorUserID != u.ID || cmd.ActorName != "Ada Quill" {
		t.Errorf("discord event actor = %v/%q, want the users row resolved from the snowflake", cmd.ActorUserID, cmd.ActorName)
	}
	if cmd.CampaignID == nil || *cmd.CampaignID != campaign {
		t.Errorf("discord event campaign = %v, want the actor's Active Campaign %v", cmd.CampaignID, campaign)
	}
	if cmd.Targets["guild_id"] != "9" || cmd.Duration != 1500*time.Millisecond || cmd.IP != "" {
		t.Errorf("discord event = %+v", cmd)
	}
	if old.ActorUserID != nil || old.ActorName != "Ghost" || old.CampaignID == nil || *old.CampaignID != guestCampaign ||
		!old.Guest || old.IP != "203.0.113.1" || old.Outcome != "not_found" {
		t.Errorf("web event = %+v", old)
	}

	// Filters.
	if byActor, err := st.ListAuditEvents(ctx, storage.AuditFilter{ActorDiscordID: "404"}); err != nil || len(byActor) != 1 {
		t.Errorf("filter by actor = %d rows, %v; want 1", len(byActor), err)
	}
	if recent, err := st.ListAuditEvents(ctx, storage.AuditFilter{Since: time.Now().Add(-time.Hour)}); err != nil || len(recent) != 1 {
		t.Errorf("filter since = %d rows, %v; want 1", len(recent), err)
	}

	// No foreign keys: deleting the campaign leaves the trail intact.
	if _, err := pool.Exec(ctx, `DELETE FROM campaign WHERE id = $1`, campaign); err != nil {
		t.Fatalf("delete campaign: %v", err)
	}
	purged, err := st.PurgeAuditEventsBefore(ctx, time.Now().Add(-180*24*time.Hour))
	if err != nil || purged != 1 {
		t.Fatalf("PurgeAuditEventsBefore = %d, %v; want the one old row", purged, err)
	}
	left, err := st.ListAuditEvents(ctx, storage.AuditFilter{})
	if err != nil || len(left) != 1 || left[0].CampaignID == nil || *left[0].CampaignID != campaign {
		t.Fatalf("after purge = %+v, %v; want the recent event still naming the deleted campaign", left, err)
	}
}

// Hostile target values that survive sanitising still insert: the trail
// must never be skippable by what a caller puts in a request.
func TestAuditEvents_UnusualTargetValues(t *testing.T) {
	st := migrated(t)
	if err := st.AppendAuditEvent(context.Background(), storage.AuditEvent{
		Source: storage.AuditSourceWeb, Action: "/x/Update", Outcome: storage.AuditOutcomeOK,
		Targets: map[string]string{"id": `"quoted" \ back ünïcode 🐉`},
	}); err != nil {
		t.Fatalf("AppendAuditEvent: %v", err)
	}
}

// A request that named a Campaign Scope records exactly the Campaign it
// resolved, or none (#692): NoCampaignFallback keeps a nil CampaignID NULL
// instead of filling in the actor's Active Campaign, which the request did
// not act on. Without the flag the fallback is unchanged.
func TestAppendAuditEvent_NoCampaignFallback(t *testing.T) {
	dsn := startPostgres(t)
	if err := storage.MigrateUp(context.Background(), openSQL(t, dsn)); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	st := storage.New(openPool(t, dsn))
	ctx := context.Background()

	u, err := st.UpsertUser(ctx, storage.UpsertUserParams{DiscordUserID: "4242", Name: "Bo Fenn"})
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	tenant, err := st.ResolveOperatorTenant(ctx, u.ID)
	if err != nil {
		t.Fatalf("ResolveOperatorTenant: %v", err)
	}
	campaign, err := st.CreateCampaign(ctx, storage.NewCampaign{TenantID: tenant.ID, Name: "Saltmarsh", System: "dnd5e", Language: "en"})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if err := st.SetActiveCampaign(ctx, "4242", campaign); err != nil {
		t.Fatalf("SetActiveCampaign: %v", err)
	}

	for _, noFallback := range []bool{true, false} {
		if err := st.AppendAuditEvent(ctx, storage.AuditEvent{
			Source: storage.AuditSourceWeb, Action: "/scoped", Outcome: "not_found",
			ActorUserID: &u.ID, TenantID: &tenant.ID, NoCampaignFallback: noFallback,
			Targets: map[string]string{"campaign_id": uuid.NewString()},
		}); err != nil {
			t.Fatalf("AppendAuditEvent (noFallback %v): %v", noFallback, err)
		}
	}
	got, err := st.ListAuditEvents(ctx, storage.AuditFilter{})
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("rows = %d, want 2", len(got))
	}
	// Newest first: the fallback row, then the scoped one.
	if got[0].CampaignID == nil || *got[0].CampaignID != campaign {
		t.Errorf("fallback row campaign = %v, want the actor's Active Campaign %s", got[0].CampaignID, campaign)
	}
	if got[1].CampaignID != nil {
		t.Errorf("scoped row campaign = %v, want NULL", *got[1].CampaignID)
	}
}

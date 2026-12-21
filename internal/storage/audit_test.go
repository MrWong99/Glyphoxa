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

// TestListAuditEvents_FiltersAndPagination covers the GDPR-minimal UI query
// surface (ADR-0068 amendment, #751): tenant isolation, campaign / action /
// actor / outcome-category / time-range filters, LIKE wildcard escaping,
// joined display names, and keyset pagination with timestamp ties.
func TestListAuditEvents_FiltersAndPagination(t *testing.T) {
	dsn := startPostgres(t)
	if err := storage.MigrateUp(context.Background(), openSQL(t, dsn)); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	st := storage.New(openPool(t, dsn))
	ctx := context.Background()

	uA, err := st.UpsertUser(ctx, storage.UpsertUserParams{DiscordUserID: "7001", Name: "Ada Quill"})
	if err != nil {
		t.Fatalf("UpsertUser A: %v", err)
	}
	tenantA, err := st.ResolveOperatorTenant(ctx, uA.ID)
	if err != nil {
		t.Fatalf("ResolveOperatorTenant A: %v", err)
	}
	campA, err := st.CreateCampaign(ctx, storage.NewCampaign{TenantID: tenantA.ID, Name: "Saltmarsh", System: "dnd5e", Language: "en"})
	if err != nil {
		t.Fatalf("CreateCampaign A: %v", err)
	}

	uB, err := st.UpsertUser(ctx, storage.UpsertUserParams{DiscordUserID: "7002", Name: "Bram Stone"})
	if err != nil {
		t.Fatalf("UpsertUser B: %v", err)
	}
	tenantB, err := st.ResolveOperatorTenant(ctx, uB.ID)
	if err != nil {
		t.Fatalf("ResolveOperatorTenant B: %v", err)
	}
	campB, err := st.CreateCampaign(ctx, storage.NewCampaign{TenantID: tenantB.ID, Name: "Barovia", System: "dnd5e", Language: "en"})
	if err != nil {
		t.Fatalf("CreateCampaign B: %v", err)
	}

	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	seed := []storage.AuditEvent{
		{At: base.Add(-4 * time.Hour), Source: storage.AuditSourceWeb, Action: "/glyphoxa.management.v1.CampaignService/CreateNode", Outcome: storage.AuditOutcomeOK, ActorUserID: &uA.ID, ActorDiscordID: "7001", ActorName: "Ada Quill", TenantID: &tenantA.ID, CampaignID: &campA, IP: "203.0.113.10", UA: "ua-1"},
		{At: base.Add(-3 * time.Hour), Source: storage.AuditSourceWeb, Action: "/glyphoxa.management.v1.CampaignService/DeleteNode", Outcome: "denied_guest", ActorDiscordID: "7009", ActorName: "Guest Gil", TenantID: &tenantA.ID, CampaignID: &campA, Guest: true},
		// Identical timestamp tie with the next row to verify (at DESC, id DESC) keyset paging.
		{At: base.Add(-2 * time.Hour), Source: storage.AuditSourceHTTP, Action: "POST /api/import_100%", Outcome: "403", ActorUserID: &uA.ID, ActorDiscordID: "7001", ActorName: "Ada Quill", TenantID: &tenantA.ID, CampaignID: &campA},
		{At: base.Add(-2 * time.Hour), Source: storage.AuditSourceDiscord, Action: "/glyphoxa start", Outcome: "denied_unavailable", ActorUserID: &uA.ID, ActorDiscordID: "7001", ActorName: "Ada Quill", TenantID: &tenantA.ID, CampaignID: &campA},
		{At: base.Add(-1 * time.Hour), Source: storage.AuditSourceWeb, Action: "/glyphoxa.management.v1.CampaignService/UpdateNode", Outcome: "not_found", ActorUserID: &uB.ID, ActorDiscordID: "7002", ActorName: "Bram Stone", TenantID: &tenantB.ID, CampaignID: &campB},
	}
	for i, ev := range seed {
		if err := st.AppendAuditEvent(ctx, ev); err != nil {
			t.Fatalf("seed[%d]: %v", i, err)
		}
	}

	// Tenant isolation + cross-tenant campaign filter yields zero rows.
	tenantARows, err := st.ListAuditEvents(ctx, storage.AuditFilter{TenantID: &tenantA.ID})
	if err != nil || len(tenantARows) != 4 {
		t.Fatalf("tenantA rows = %d, %v; want 4", len(tenantARows), err)
	}
	if tenantARows[0].CampaignName != "Saltmarsh" || tenantARows[0].TenantName != tenantA.Name {
		t.Errorf("joined names = (%q, %q), want (Saltmarsh, %q)", tenantARows[0].CampaignName, tenantARows[0].TenantName, tenantA.Name)
	}
	crossRows, err := st.ListAuditEvents(ctx, storage.AuditFilter{TenantID: &tenantB.ID, CampaignID: &campA})
	if err != nil || len(crossRows) != 0 {
		t.Fatalf("cross-tenant campaign query = %d rows, %v; want 0", len(crossRows), err)
	}

	// Outcome categories match ClassifyAuditOutcome.
	for cat, wantCount := range map[string]int{
		storage.AuditOutcomeCategoryOK:     1,
		storage.AuditOutcomeCategoryDenied: 2, // denied_guest + 403
		storage.AuditOutcomeCategoryError:  2, // denied_unavailable + not_found
	} {
		rows, err := st.ListAuditEvents(ctx, storage.AuditFilter{OutcomeCategory: cat})
		if err != nil || len(rows) != wantCount {
			t.Errorf("outcome %q = %d rows, %v; want %d", cat, len(rows), err, wantCount)
		}
		for _, r := range rows {
			if got := storage.ClassifyAuditOutcome(r.Outcome); got != cat {
				t.Errorf("row outcome %q classified as %q, want %q", r.Outcome, got, cat)
			}
		}
	}

	// Action filter escapes % and _ literally.
	litRows, err := st.ListAuditEvents(ctx, storage.AuditFilter{ActionQuery: "_100%"})
	if err != nil || len(litRows) != 1 || litRows[0].Action != "POST /api/import_100%" {
		t.Errorf("literal LIKE escape = %+v, %v; want only import_100%% row", litRows, err)
	}

	// Actor filter matches name and Discord ID case-insensitively.
	byName, err := st.ListAuditEvents(ctx, storage.AuditFilter{ActorQuery: "bram"})
	if err != nil || len(byName) != 1 || byName[0].ActorDiscordID != "7002" {
		t.Errorf("actor name filter = %+v, %v", byName, err)
	}
	byID, err := st.ListAuditEvents(ctx, storage.AuditFilter{ActorQuery: "7009"})
	if err != nil || len(byID) != 1 || !byID[0].Guest {
		t.Errorf("actor id filter = %+v, %v", byID, err)
	}

	// Time window (Since + Until).
	windowRows, err := st.ListAuditEvents(ctx, storage.AuditFilter{
		Since: base.Add(-3*time.Hour - time.Minute),
		Until: base.Add(-2 * time.Hour),
	})
	if err != nil || len(windowRows) != 3 {
		t.Errorf("window rows = %d, %v; want 3", len(windowRows), err)
	}

	// Keyset pagination walks all 5 rows (page size 2) cleanly across the timestamp tie.
	all, err := st.ListAuditEvents(ctx, storage.AuditFilter{})
	if err != nil || len(all) != 5 {
		t.Fatalf("all = %d, %v", len(all), err)
	}
	var walked []int64
	var cursorAt time.Time
	var cursorID int64
	for {
		page, err := st.ListAuditEvents(ctx, storage.AuditFilter{
			BeforeAt: cursorAt,
			BeforeID: cursorID,
			Limit:    2,
		})
		if err != nil {
			t.Fatalf("page: %v", err)
		}
		if len(page) == 0 {
			break
		}
		for _, r := range page {
			walked = append(walked, r.ID)
		}
		last := page[len(page)-1]
		cursorAt, cursorID = last.At, last.ID
	}
	if len(walked) != len(all) {
		t.Fatalf("walked %d ids (%v), want %d", len(walked), walked, len(all))
	}
	for i := range all {
		if walked[i] != all[i].ID {
			t.Errorf("walked[%d] = %d, want %d", i, walked[i], all[i].ID)
		}
	}
}

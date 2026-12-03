//go:build integration

package storage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// billingSpecs is a small two-tier catalog used across the billing tests.
func billingSpecs() []storage.PlanSpec {
	allowance := 15.0
	return []storage.PlanSpec{
		{Slug: "byok-free", DisplayName: "BYOK Free", KeySource: "byok"},
		{Slug: "all-inclusive", DisplayName: "All Inclusive", Description: "usage included",
			MonthlyPriceUSD: 20, KeySource: "platform", IncludedUsageUSD: &allowance,
			Limits: []byte(`{"max_campaigns":10}`)},
	}
}

// TestSyncPlansUpsertArchiveRevive proves the catalog sync lifecycle (ADR-0054):
// insert, update-by-slug, archive-missing, and revival of an archived slug.
func TestSyncPlansUpsertArchiveRevive(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	res, err := st.SyncPlans(ctx, billingSpecs(), false)
	if err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	if res.Upserted != 2 || res.Archived != 0 {
		t.Fatalf("initial sync = %+v, want 2 upserted, 0 archived", res)
	}

	// Re-sync with an edited price and one plan missing + archiveMissing: the
	// edit lands, the missing plan archives, nothing is deleted.
	edited := billingSpecs()[1:]
	edited[0].MonthlyPriceUSD = 25
	res, err = st.SyncPlans(ctx, edited, true)
	if err != nil {
		t.Fatalf("re-sync: %v", err)
	}
	if res.Upserted != 1 || res.Archived != 1 {
		t.Fatalf("re-sync = %+v, want 1 upserted, 1 archived", res)
	}

	plans, err := st.ListPlans(ctx)
	if err != nil {
		t.Fatalf("list plans: %v", err)
	}
	if len(plans) != 2 {
		t.Fatalf("plans = %d, want 2 (archived kept)", len(plans))
	}
	bykSlug := map[string]storage.Plan{}
	for _, p := range plans {
		bykSlug[p.Slug] = p
	}
	if !bykSlug["byok-free"].Archived {
		t.Errorf("byok-free should be archived after archive-missing sync")
	}
	if got := bykSlug["all-inclusive"]; got.Archived || got.MonthlyPriceUSD != 25 {
		t.Errorf("all-inclusive = archived=%v price=%v, want active price 25", got.Archived, got.MonthlyPriceUSD)
	}
	if got := bykSlug["all-inclusive"]; got.IncludedUsageUSD == nil || *got.IncludedUsageUSD != 15 {
		t.Errorf("all-inclusive allowance = %v, want 15", got.IncludedUsageUSD)
	}

	// Syncing the full catalog again revives the archived slug.
	if _, err := st.SyncPlans(ctx, billingSpecs(), false); err != nil {
		t.Fatalf("revive sync: %v", err)
	}
	plans, _ = st.ListPlans(ctx)
	for _, p := range plans {
		if p.Archived {
			t.Errorf("plan %q still archived after revive sync", p.Slug)
		}
	}
}

// TestSubscriptionLifecycle proves subscribe → snapshot → switch → cancel, the
// one-active-subscription invariant, and the archived-plan refusal.
func TestSubscriptionLifecycle(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	if _, err := st.SyncPlans(ctx, billingSpecs(), false); err != nil {
		t.Fatalf("sync: %v", err)
	}

	// Unsubscribed tenant: ErrNotFound.
	if _, err := st.ActiveSubscription(ctx, tenantID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("active subscription before subscribe err = %v, want ErrNotFound", err)
	}

	sub, err := st.SetTenantPlan(ctx, tenantID, "all-inclusive")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if sub.PlanSlug != "all-inclusive" || sub.MonthlyPriceUSD != 20 || sub.EndedAt != nil {
		t.Fatalf("subscription = %+v, want active all-inclusive @ 20", sub)
	}

	// A price edit after subscribing must NOT rewrite the snapshot.
	edited := billingSpecs()
	edited[1].MonthlyPriceUSD = 99
	if _, err := st.SyncPlans(ctx, edited, false); err != nil {
		t.Fatalf("price edit sync: %v", err)
	}
	got, err := st.ActiveSubscription(ctx, tenantID)
	if err != nil {
		t.Fatalf("active subscription: %v", err)
	}
	if got.MonthlyPriceUSD != 20 {
		t.Fatalf("snapshot price after catalog edit = %v, want 20", got.MonthlyPriceUSD)
	}

	// Switching plans ends the old subscription and starts a new one.
	if _, err := st.SetTenantPlan(ctx, tenantID, "byok-free"); err != nil {
		t.Fatalf("switch plan: %v", err)
	}
	got, err = st.ActiveSubscription(ctx, tenantID)
	if err != nil {
		t.Fatalf("active after switch: %v", err)
	}
	if got.PlanSlug != "byok-free" {
		t.Fatalf("active plan after switch = %q, want byok-free", got.PlanSlug)
	}

	// Archived plans accept no new subscriptions.
	if _, err := st.SyncPlans(ctx, billingSpecs()[1:], true); err != nil { // archives byok-free
		t.Fatalf("archive sync: %v", err)
	}
	if _, err := st.SetTenantPlan(ctx, uuid.New(), "byok-free"); !errors.Is(err, storage.ErrPlanArchived) {
		t.Fatalf("subscribe to archived err = %v, want ErrPlanArchived", err)
	}

	// Unknown slug and unknown tenant.
	if _, err := st.SetTenantPlan(ctx, tenantID, "no-such-plan"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("unknown slug err = %v, want ErrNotFound", err)
	}
	// An unknown TENANT (a valid, non-archived plan) trips the subscription's
	// tenant FK; the doc promises ErrNotFound, not a raw wrapped error (#473).
	if _, err := st.SetTenantPlan(ctx, uuid.New(), "all-inclusive"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("unknown tenant err = %v, want ErrNotFound", err)
	}

	// Cancel.
	if err := st.EndTenantPlan(ctx, tenantID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := st.ActiveSubscription(ctx, tenantID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("active after cancel err = %v, want ErrNotFound", err)
	}
	if err := st.EndTenantPlan(ctx, tenantID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("double cancel err = %v, want ErrNotFound", err)
	}
}

// TestAddUsageAccumulatesAndReports proves the upsert-accumulate ledger write
// and the per-tenant billing report window.
func TestAddUsageAccumulatesAndReports(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	if _, err := st.SyncPlans(ctx, billingSpecs(), false); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if _, err := st.SetTenantPlan(ctx, tenantID, "all-inclusive"); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	// The report window has to contain BOTH the usage bucket AND the
	// subscription's started_at — and started_at is stamped by the DB's now(),
	// not by the test (00033_billing_plans.sql: DEFAULT now()). BillingReport's
	// subs CTE requires `started_at < to`, so a window hardcoded to a past month
	// silently stops matching the subscription once that month is over: the plan
	// join drops and the line comes back with an empty PlanSlug at price 0 while
	// the usage sums still look right. Anchor everything to the CURRENT UTC month
	// so the test does not expire (it did, on 2026-08-01).
	now := time.Now().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	day := monthStart.AddDate(0, 0, 9)
	row := storage.UsageRow{
		TenantID: tenantID, Day: day,
		Component: storage.ComponentLLM, Provider: "groq", Model: "openai/gpt-oss-120b",
		LLMInputTokens: 1000, LLMOutputTokens: 500, EstimatedUSD: 0.10,
	}
	if err := st.AddUsage(ctx, []storage.UsageRow{row}); err != nil {
		t.Fatalf("first AddUsage: %v", err)
	}
	// Same bucket again: must accumulate, not duplicate or overwrite.
	if err := st.AddUsage(ctx, []storage.UsageRow{row}); err != nil {
		t.Fatalf("second AddUsage: %v", err)
	}
	// A different day, outside the report window below.
	outside := row
	outside.Day = day.AddDate(0, 2, 0)
	if err := st.AddUsage(ctx, []storage.UsageRow{outside}); err != nil {
		t.Fatalf("outside AddUsage: %v", err)
	}

	// A month of slack on each side of the current month, so a run that ticks over
	// a month boundary between this line and the DB's now() still brackets
	// started_at. `outside` (day + 2 months) stays past `to` either way.
	from := monthStart.AddDate(0, -1, 0)
	to := monthStart.AddDate(0, 1, 0)
	lines, err := st.BillingReport(ctx, from, to)
	if err != nil {
		t.Fatalf("BillingReport: %v", err)
	}
	// Filter to THIS test's tenant: on a shared GLYPHOXA_TEST_DSN database the
	// report legitimately includes other tests' tenants.
	var mine []storage.TenantBillingLine
	for _, line := range lines {
		if line.TenantID == tenantID {
			mine = append(mine, line)
		}
	}
	if len(mine) != 1 {
		t.Fatalf("report lines for tenant = %d, want 1", len(mine))
	}
	l := mine[0]
	if l.PlanSlug != "all-inclusive" || l.MonthlyPriceUSD != 20 {
		t.Fatalf("line = %+v, want all-inclusive @ 20", l)
	}
	if l.LLMInputTokens != 2000 || l.LLMOutputTokens != 1000 {
		t.Fatalf("tokens = %d/%d, want 2000/1000 (accumulated, window-scoped)", l.LLMInputTokens, l.LLMOutputTokens)
	}
	if l.EstimatedUSD < 0.199 || l.EstimatedUSD > 0.201 {
		t.Fatalf("estimated USD = %v, want ~0.20", l.EstimatedUSD)
	}

	// Tenant listing shows the active plan.
	tenants, err := st.ListTenantsWithPlan(ctx)
	if err != nil {
		t.Fatalf("ListTenantsWithPlan: %v", err)
	}
	found := false
	for _, tr := range tenants {
		if tr.ID == tenantID {
			found = true
			if tr.PlanSlug != "all-inclusive" {
				t.Fatalf("tenant plan = %q, want all-inclusive", tr.PlanSlug)
			}
		}
	}
	if !found {
		t.Fatalf("tenant %s missing from ListTenantsWithPlan", tenantID)
	}

	// Empty AddUsage is a no-op, never an error.
	if err := st.AddUsage(ctx, nil); err != nil {
		t.Fatalf("empty AddUsage: %v", err)
	}
}

// TestTenantHasPlatformKeySource is the ADR-0054 entitlement-seam read (ADR-0055
// gate (a)): true only while an ACTIVE subscription on a key_source='platform'
// Plan backs the tenant — a BYOK plan, an ended platform subscription, no
// subscription at all, and an unknown tenant are all false (never an error).
func TestTenantHasPlatformKeySource(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	if _, err := st.SyncPlans(ctx, billingSpecs(), false); err != nil {
		t.Fatalf("sync: %v", err)
	}

	// No subscription at all, and a tenant that does not exist: false, no error.
	if ok, err := st.TenantHasPlatformKeySource(ctx, tenantID); err != nil || ok {
		t.Fatalf("unsubscribed = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := st.TenantHasPlatformKeySource(ctx, uuid.New()); err != nil || ok {
		t.Fatalf("unknown tenant = (%v, %v), want (false, nil)", ok, err)
	}

	// A BYOK plan grants nothing.
	if _, err := st.SetTenantPlan(ctx, tenantID, "byok-free"); err != nil {
		t.Fatalf("subscribe byok: %v", err)
	}
	if ok, err := st.TenantHasPlatformKeySource(ctx, tenantID); err != nil || ok {
		t.Fatalf("byok plan = (%v, %v), want (false, nil)", ok, err)
	}

	// Switching to the platform plan grants (SetTenantPlan ends the byok row).
	if _, err := st.SetTenantPlan(ctx, tenantID, "all-inclusive"); err != nil {
		t.Fatalf("subscribe platform: %v", err)
	}
	if ok, err := st.TenantHasPlatformKeySource(ctx, tenantID); err != nil || !ok {
		t.Fatalf("platform plan = (%v, %v), want (true, nil)", ok, err)
	}

	// Cancelling ends the entitlement.
	if err := st.EndTenantPlan(ctx, tenantID); err != nil {
		t.Fatalf("end plan: %v", err)
	}
	if ok, err := st.TenantHasPlatformKeySource(ctx, tenantID); err != nil || ok {
		t.Fatalf("ended platform plan = (%v, %v), want (false, nil)", ok, err)
	}
}

// usageNow writes one ledger row for tenant on day with usd.
func usageNow(t *testing.T, st *storage.Store, tenant uuid.UUID, day time.Time, usd float64) {
	t.Helper()
	if err := st.AddUsage(context.Background(), []storage.UsageRow{{
		TenantID: tenant, Day: day, Component: storage.ComponentLLM, Provider: "groq",
		Model: "openai/gpt-oss-120b", LLMInputTokens: 10, LLMOutputTokens: 10, EstimatedUSD: usd,
	}}); err != nil {
		t.Fatalf("add usage: %v", err)
	}
}

// ceilingMonth is a fixed past month the Platform Spend Ceiling tests sum
// over, so subscription intervals can be laid out day by day.
var ceilingMonth = time.Date(2001, time.March, 1, 0, 0, 0, 0, time.UTC)

// setPlanInterval moves the tenant's subscription to slug onto [start, end)
// (end nil = still active): SetTenantPlan always stamps now().
func setPlanInterval(t *testing.T, pool *pgxpool.Pool, tenant uuid.UUID, slug string, start time.Time, end *time.Time) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE tenant_subscription SET started_at = $3, ended_at = $4 WHERE tenant_id = $1 AND plan_slug = $2`,
		tenant, slug, start, end); err != nil {
		t.Fatalf("set %s interval: %v", slug, err)
	}
}

// platformSum reads the ceiling sum over ceilingMonth.
func platformSum(t *testing.T, st *storage.Store) float64 {
	t.Helper()
	got, err := st.PlatformMonthUsageUSD(context.Background(), ceilingMonth, ceilingMonth.AddDate(0, 1, 0))
	if err != nil {
		t.Fatalf("PlatformMonthUsageUSD: %v", err)
	}
	return got
}

// The Platform Spend Ceiling (#685) keeps counting a Tenant's trial spend
// after it moved to BYOK mid-month, but not what it spends on its own key
// afterwards: a ledger row counts only on a day inside a platform
// subscription. Asserted as a delta so a shared GLYPHOXA_TEST_DSN database
// does not break it.
func TestPlatformMonthUsageUSD_CountsOnlyPlatformDaysOfTenantMovedToBYOK(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	if _, err := st.SyncPlans(ctx, billingSpecs(), false); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if _, err := st.SetTenantPlan(ctx, tenantID, "all-inclusive"); err != nil {
		t.Fatalf("subscribe platform: %v", err)
	}
	if _, err := st.SetTenantPlan(ctx, tenantID, "byok-free"); err != nil {
		t.Fatalf("move to byok: %v", err)
	}
	switchAt := ceilingMonth.AddDate(0, 0, 9).Add(12 * time.Hour) // the 10th, noon
	setPlanInterval(t, pool, tenantID, "all-inclusive", ceilingMonth, &switchAt)
	setPlanInterval(t, pool, tenantID, "byok-free", switchAt, nil)
	before := platformSum(t, st)

	usageNow(t, st, tenantID, ceilingMonth.AddDate(0, 0, 4), 1.25) // trial day: counted
	usageNow(t, st, tenantID, ceilingMonth.AddDate(0, 0, 9), 0.5)  // switch day: counted whole
	usageNow(t, st, tenantID, ceilingMonth.AddDate(0, 0, 10), 7)   // day after: own key, not counted
	usageNow(t, st, tenantID, ceilingMonth.AddDate(0, 0, 19), 60)  // own key: not counted
	usageNow(t, st, tenantID, ceilingMonth.AddDate(0, -1, 0), 99)  // last month: outside

	if got := platformSum(t, st) - before; got != 1.75 {
		t.Fatalf("ceiling sum grew by %v, want 1.75 (trial days and the switch day only)", got)
	}
}

// A BYOK Tenant that joins a platform Plan late in the month is counted from
// that day on, not for the days it paid its own provider.
func TestPlatformMonthUsageUSD_CountsTenantJoiningPlatformFromItsStartDay(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	if _, err := st.SyncPlans(ctx, billingSpecs(), false); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if _, err := st.SetTenantPlan(ctx, tenantID, "byok-free"); err != nil {
		t.Fatalf("subscribe byok: %v", err)
	}
	if _, err := st.SetTenantPlan(ctx, tenantID, "all-inclusive"); err != nil {
		t.Fatalf("join platform: %v", err)
	}
	joinAt := ceilingMonth.AddDate(0, 0, 24).Add(9 * time.Hour) // the 25th
	setPlanInterval(t, pool, tenantID, "byok-free", ceilingMonth.AddDate(0, -2, 0), &joinAt)
	setPlanInterval(t, pool, tenantID, "all-inclusive", joinAt, nil)
	before := platformSum(t, st)

	usageNow(t, st, tenantID, ceilingMonth.AddDate(0, 0, 4), 3)    // own key: not counted
	usageNow(t, st, tenantID, ceilingMonth.AddDate(0, 0, 23), 5)   // day before joining: not counted
	usageNow(t, st, tenantID, ceilingMonth.AddDate(0, 0, 24), 0.5) // join day: counted whole
	usageNow(t, st, tenantID, ceilingMonth.AddDate(0, 0, 25), 2)   // platform: counted

	if got := platformSum(t, st) - before; got != 2.5 {
		t.Fatalf("ceiling sum grew by %v, want 2.5 (join day on, platform Plan only)", got)
	}
}

// A trial Tenant that subscribes and spends the same UTC day is counted that
// day: the case the ceiling exists for (a same-day farming run), and no
// backdating of started_at is needed for it.
func TestPlatformMonthUsageUSD_CountsSpendOnTheSubscriptionDay(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	if _, err := st.SyncPlans(ctx, billingSpecs(), false); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if _, err := st.SetTenantPlan(ctx, tenantID, "all-inclusive"); err != nil {
		t.Fatalf("subscribe platform: %v", err)
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	month := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	sum := func() float64 {
		t.Helper()
		got, err := st.PlatformMonthUsageUSD(ctx, month, month.AddDate(0, 1, 0))
		if err != nil {
			t.Fatalf("PlatformMonthUsageUSD: %v", err)
		}
		return got
	}
	before := sum()
	usageNow(t, st, tenantID, today, 0.75)
	if got := sum() - before; got != 0.75 {
		t.Fatalf("ceiling sum grew by %v, want 0.75 (the subscription day counts)", got)
	}
}

// A Tenant that only ever had a BYOK Plan pays its own provider: not counted.
func TestPlatformMonthUsageUSD_IgnoresPureBYOKTenant(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	if _, err := st.SyncPlans(ctx, billingSpecs(), false); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if _, err := st.SetTenantPlan(ctx, tenantID, "byok-free"); err != nil {
		t.Fatalf("subscribe byok: %v", err)
	}
	setPlanInterval(t, pool, tenantID, "byok-free", ceilingMonth.AddDate(0, -1, 0), nil)
	before := platformSum(t, st)
	usageNow(t, st, tenantID, ceilingMonth, 3)
	if got := platformSum(t, st) - before; got != 0 {
		t.Fatalf("ceiling sum grew by %v, want 0", got)
	}
}

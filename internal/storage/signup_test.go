//go:build integration

package storage_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// signupParams returns a valid open-mode signup input for the given snowflake,
// bound to the billingSpecs BYOK tier (the ADR-0055 default-plan shape). The
// AUP acceptance time is stamped the way the OAuth callback does (#518).
func signupParams(discordID, token string) storage.SignupParams {
	return storage.SignupParams{
		User: storage.UpsertUserParams{
			DiscordUserID: discordID, Name: "Rin Okabe", Avatar: "https://cdn/a.png",
		},
		TenantName: "Rin's Table",
		PlanSlug:   "byok-free",
		Session: storage.NewSession{
			Token:     token,
			ExpiresAt: time.Now().Add(time.Hour),
			IP:        "203.0.113.7",
			UA:        "test-agent",
		},
		AUPAcceptedAt: time.Now(),
	}
}

func TestAdmissionPostureRecordAndGet(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()

	if _, err := st.GetAdmissionPosture(ctx); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("GetAdmissionPosture on fresh DB = %v, want ErrNotFound", err)
	}

	if err := st.RecordAdmissionPosture(ctx, "open"); err != nil {
		t.Fatalf("RecordAdmissionPosture(open): %v", err)
	}
	mode, err := st.GetAdmissionPosture(ctx)
	if err != nil || mode != "open" {
		t.Fatalf("GetAdmissionPosture = %q, %v, want open", mode, err)
	}

	// Recording again upserts the singleton row rather than inserting a second.
	if err := st.RecordAdmissionPosture(ctx, "allowlist"); err != nil {
		t.Fatalf("RecordAdmissionPosture(allowlist): %v", err)
	}
	mode, err = st.GetAdmissionPosture(ctx)
	if err != nil || mode != "allowlist" {
		t.Fatalf("GetAdmissionPosture after flip = %q, %v, want allowlist", mode, err)
	}
}

// TestAuthenticateSessionRefusesSuspended pins the ADR-0055 per-request
// re-check: suspension takes effect on the very next request, with no session
// deletion, and unsuspending restores access with the same token.
func TestAuthenticateSessionRefusesSuspended(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()

	u, err := st.UpsertUser(ctx, storage.UpsertUserParams{DiscordUserID: "555001", Name: "Mo"})
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	_, err = st.CreateSession(ctx, storage.NewSession{
		UserID: u.ID, Token: "tok-suspend", ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.AuthenticateSession(ctx, "tok-suspend"); err != nil {
		t.Fatalf("AuthenticateSession before suspension: %v", err)
	}

	if err := st.SetUserSuspended(ctx, "555001", true); err != nil {
		t.Fatalf("SetUserSuspended(true): %v", err)
	}
	if _, err := st.AuthenticateSession(ctx, "tok-suspend"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("AuthenticateSession while suspended = %v, want ErrNotFound", err)
	}

	if err := st.SetUserSuspended(ctx, "555001", false); err != nil {
		t.Fatalf("SetUserSuspended(false): %v", err)
	}
	if _, err := st.AuthenticateSession(ctx, "tok-suspend"); err != nil {
		t.Fatalf("AuthenticateSession after unsuspend: %v", err)
	}
}

func TestSetUserSuspendedUnknownUser(t *testing.T) {
	st := migrated(t)
	if err := st.SetUserSuspended(context.Background(), "999999", true); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("SetUserSuspended(unknown) = %v, want ErrNotFound", err)
	}
}

// TestProvisionSignupFoundsTenantOnce pins the ADR-0055 open-mode provisioning
// contract: the first signup founds a fresh Tenant bound to the user, binds the
// default Plan, and mints a working session — and a returning signup reuses the
// bound Tenant instead of founding another.
func TestProvisionSignupFoundsTenantOnce(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()
	if _, err := st.SyncPlans(ctx, billingSpecs(), false); err != nil {
		t.Fatalf("SyncPlans: %v", err)
	}

	res, err := st.ProvisionSignup(ctx, signupParams("777001", "tok-first"))
	if err != nil {
		t.Fatalf("ProvisionSignup: %v", err)
	}
	if !res.Created {
		t.Fatalf("first signup Created = false, want true")
	}
	if res.Tenant.Name != "Rin's Table" {
		t.Fatalf("tenant name = %q, want Rin's Table", res.Tenant.Name)
	}
	sub, err := st.ActiveSubscription(ctx, res.Tenant.ID)
	if err != nil || sub.PlanSlug != "byok-free" {
		t.Fatalf("ActiveSubscription = %+v, %v, want byok-free", sub, err)
	}
	if got, err := st.AuthenticateSession(ctx, "tok-first"); err != nil || got.ID != res.User.ID {
		t.Fatalf("AuthenticateSession(minted) = %+v, %v, want signup user", got, err)
	} else if got.AUPAcceptedAt == nil {
		t.Fatal("aup_accepted_at not persisted on the signup user row (#518)")
	}
	if res.User.AUPAcceptedAt == nil {
		t.Fatal("SignupResult.User.AUPAcceptedAt = nil, want the stamped acceptance")
	}
	if tid, err := st.TenantForUser(ctx, res.User.ID); err != nil || tid != res.Tenant.ID {
		t.Fatalf("TenantForUser = %s, %v, want bound tenant %s", tid, err, res.Tenant.ID)
	}

	// A returning login provisions nothing new: same tenant, no second
	// subscription bind, a fresh session.
	again, err := st.ProvisionSignup(ctx, signupParams("777001", "tok-second"))
	if err != nil {
		t.Fatalf("ProvisionSignup returning: %v", err)
	}
	if again.Created {
		t.Fatalf("returning signup Created = true, want false")
	}
	if again.Tenant.ID != res.Tenant.ID {
		t.Fatalf("returning tenant = %s, want %s", again.Tenant.ID, res.Tenant.ID)
	}
	sub2, err := st.ActiveSubscription(ctx, res.Tenant.ID)
	if err != nil || sub2.ID != sub.ID {
		t.Fatalf("returning login rebound the plan: %+v vs %+v (%v)", sub2, sub, err)
	}
	if _, err := st.AuthenticateSession(ctx, "tok-second"); err != nil {
		t.Fatalf("AuthenticateSession(returning) : %v", err)
	}
}

// TestProvisionSignupNeverClaimsUnboundTenant pins the create-only rule: an
// existing unbound Tenant (the operator's seed) is NOT claimable by a signup —
// ADR-0041's no-TOFU rejection carried into ADR-0055.
func TestProvisionSignupNeverClaimsUnboundTenant(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()
	if _, err := st.SyncPlans(ctx, billingSpecs(), false); err != nil {
		t.Fatalf("SyncPlans: %v", err)
	}
	seedID, err := st.CreateTenant(ctx, "Seeded")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}

	res, err := st.ProvisionSignup(ctx, signupParams("777002", "tok-seed"))
	if err != nil {
		t.Fatalf("ProvisionSignup: %v", err)
	}
	if res.Tenant.ID == seedID {
		t.Fatalf("signup claimed the seeded unbound tenant — create-only violated")
	}
	// The seed stays unbound: ResolveOperatorTenant for a real operator can
	// still claim it later.
	if tid, err := st.TenantForUser(ctx, res.User.ID); err != nil || tid == seedID {
		t.Fatalf("TenantForUser = %s, %v; must be the fresh tenant", tid, err)
	}
}

// TestProvisionSignupAtomicOnBadPlan pins all-or-nothing provisioning
// (ADR-0055): a failing default-plan bind leaves no user, tenant, or session
// behind — no ownerless half-provisioned Tenants on retry.
func TestProvisionSignupAtomicOnBadPlan(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()
	// No plans synced: the bind must fail with ErrNotFound.
	p := signupParams("777003", "tok-atomic")
	if _, err := st.ProvisionSignup(ctx, p); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("ProvisionSignup with unknown slug = %v, want ErrNotFound", err)
	}
	if _, err := st.GetUserByDiscordID(ctx, "777003"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("user row survived the rolled-back signup: %v", err)
	}
	if _, err := st.AuthenticateSession(ctx, "tok-atomic"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("session survived the rolled-back signup: %v", err)
	}
	if _, err := st.FindTenantByName(ctx, p.TenantName); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("tenant row survived the rolled-back signup: %v", err)
	}
}

// TestProvisionSignupRefusesSuspendedUser: a suspended user completing OAuth
// again must not mint a session that the per-request re-check would refuse
// anyway — the callback needs a crisp signal to bounce them at the door.
func TestProvisionSignupRefusesSuspendedUser(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()
	if _, err := st.SyncPlans(ctx, billingSpecs(), false); err != nil {
		t.Fatalf("SyncPlans: %v", err)
	}
	if _, err := st.ProvisionSignup(ctx, signupParams("777004", "tok-a")); err != nil {
		t.Fatalf("first signup: %v", err)
	}
	if err := st.SetUserSuspended(ctx, "777004", true); err != nil {
		t.Fatalf("SetUserSuspended: %v", err)
	}
	if _, err := st.ProvisionSignup(ctx, signupParams("777004", "tok-b")); !errors.Is(err, storage.ErrUserSuspended) {
		t.Fatalf("ProvisionSignup(suspended) = %v, want ErrUserSuspended", err)
	}
	if _, err := st.AuthenticateSession(ctx, "tok-b"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("suspended signup minted a session anyway")
	}
}

func TestGetPlanBySlug(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()
	if _, err := st.SyncPlans(ctx, billingSpecs(), false); err != nil {
		t.Fatalf("SyncPlans: %v", err)
	}

	p, err := st.GetPlanBySlug(ctx, "all-inclusive")
	if err != nil {
		t.Fatalf("GetPlanBySlug: %v", err)
	}
	if p.Slug != "all-inclusive" || p.KeySource != "platform" || p.Archived {
		t.Fatalf("plan = %+v, want live all-inclusive platform plan", p)
	}
	if p.IncludedUsageUSD == nil || *p.IncludedUsageUSD != 15.0 {
		t.Fatalf("IncludedUsageUSD = %v, want 15", p.IncludedUsageUSD)
	}

	if _, err := st.GetPlanBySlug(ctx, "nope"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("GetPlanBySlug(unknown) = %v, want ErrNotFound", err)
	}

	// Archived plans are returned with the flag set — the caller (the boot
	// preflight) decides archived is a refusal; the read stays faithful.
	if _, err := st.SyncPlans(ctx, billingSpecs()[1:], true); err != nil {
		t.Fatalf("archive sync: %v", err)
	}
	p, err = st.GetPlanBySlug(ctx, "byok-free")
	if err != nil || !p.Archived {
		t.Fatalf("archived plan = %+v, %v, want Archived=true", p, err)
	}
}

func TestRenameTenant(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()
	id, err := st.CreateTenant(ctx, "Before")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}

	ten, err := st.RenameTenant(ctx, id, "After")
	if err != nil || ten.Name != "After" || ten.ID != id {
		t.Fatalf("RenameTenant = %+v, %v, want renamed tenant", ten, err)
	}
	got, err := st.GetTenant(ctx, id)
	if err != nil || got.Name != "After" {
		t.Fatalf("GetTenant after rename = %+v, %v", got, err)
	}

	if _, err := st.RenameTenant(ctx, uuid.New(), "X"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("RenameTenant(unknown) = %v, want ErrNotFound", err)
	}
}

// TestTenantAllowanceReads pins the two reads behind the ADR-0055 monthly
// allowance gate (b): the live plan-joined allowance and the month-window
// ledger sum. The gate itself lives outside storage — the Usage Ledger never
// gates (ADR-0054).
func TestTenantAllowanceReads(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()
	if _, err := st.SyncPlans(ctx, billingSpecs(), false); err != nil {
		t.Fatalf("SyncPlans: %v", err)
	}
	tenantID, err := st.CreateTenant(ctx, "Metered")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}

	// No subscription: no allowance.
	inc, err := st.TenantIncludedUsageUSD(ctx, tenantID)
	if err != nil || inc != nil {
		t.Fatalf("no-sub allowance = %v, %v, want nil", inc, err)
	}
	// BYOK plan: NULL allowance.
	if _, err := st.SetTenantPlan(ctx, tenantID, "byok-free"); err != nil {
		t.Fatalf("SetTenantPlan byok: %v", err)
	}
	inc, err = st.TenantIncludedUsageUSD(ctx, tenantID)
	if err != nil || inc != nil {
		t.Fatalf("byok allowance = %v, %v, want nil", inc, err)
	}
	// Platform plan: the live plan row's allowance.
	if _, err := st.SetTenantPlan(ctx, tenantID, "all-inclusive"); err != nil {
		t.Fatalf("SetTenantPlan platform: %v", err)
	}
	inc, err = st.TenantIncludedUsageUSD(ctx, tenantID)
	if err != nil || inc == nil || *inc != 15.0 {
		t.Fatalf("platform allowance = %v, %v, want 15", inc, err)
	}

	// Month-window sum: rows inside [from, to) count, rows outside don't.
	juneDay := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
	julyDay := time.Date(2026, 7, 3, 0, 0, 0, 0, time.UTC)
	rows := []storage.UsageRow{
		{TenantID: tenantID, Day: juneDay, Component: storage.ComponentLLM,
			Provider: "groq", Model: "m", EstimatedUSD: 4.5},
		{TenantID: tenantID, Day: julyDay, Component: storage.ComponentLLM,
			Provider: "groq", Model: "m", EstimatedUSD: 1.25},
		{TenantID: tenantID, Day: julyDay, Component: storage.ComponentTTS,
			Provider: "elevenlabs", EstimatedUSD: 0.75},
	}
	if err := st.AddUsage(ctx, rows); err != nil {
		t.Fatalf("AddUsage: %v", err)
	}
	from := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	sum, err := st.TenantMonthUsageUSD(ctx, tenantID, from, to)
	if err != nil || sum != 2.0 {
		t.Fatalf("July sum = %v, %v, want 2.0", sum, err)
	}
	// A tenant with no ledger rows sums to zero, not an error.
	otherID, err := st.CreateTenant(ctx, "Quiet")
	if err != nil {
		t.Fatalf("CreateTenant quiet: %v", err)
	}
	sum, err = st.TenantMonthUsageUSD(ctx, otherID, from, to)
	if err != nil || sum != 0 {
		t.Fatalf("quiet sum = %v, %v, want 0", sum, err)
	}
}

// --- Signup Throttle (ADR-0069, #685 S5) ---

// agedSnowflake and youngSnowflake build Discord ids whose embedded creation
// time is a year ago and an hour ago, so the storage-side Young Account count
// sees the same age the auth tier computed.
func agedSnowflake(n int) string  { return snowflakeAt(time.Now().Add(-365*24*time.Hour), n) }
func youngSnowflake(n int) string { return snowflakeAt(time.Now().Add(-time.Hour), n) }

func snowflakeAt(at time.Time, n int) string {
	ms := uint64(at.UnixMilli() - 1420070400000)
	return fmt.Sprintf("%d", ms<<22|uint64(n&0x3fffff))
}

// throttled is a signup input under the given guards. The signup Plan is the
// billingSpecs platform tier (a Trial Grant), the fallback its BYOK tier.
func throttled(discordID string, g storage.SignupGuards) storage.SignupParams {
	p := signupParams(discordID, "tok-"+discordID)
	p.PlanSlug = "all-inclusive"
	if g.FallbackPlanSlug == "" {
		g.FallbackPlanSlug = "byok-free"
	}
	p.Guards = &g
	return p
}

func syncedStore(t *testing.T) (*storage.Store, *pgxpool.Pool) {
	t.Helper()
	st, pool := migratedWithPool(t)
	if _, err := st.SyncPlans(context.Background(), billingSpecs(), false); err != nil {
		t.Fatalf("SyncPlans: %v", err)
	}
	return st, pool
}

// assertNothingWritten proves a refused founding left no user, Tenant or
// session behind.
func assertNothingWritten(t *testing.T, st *storage.Store, p storage.SignupParams) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.GetUserByDiscordID(ctx, p.User.DiscordUserID); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("user row written by a refused founding: %v", err)
	}
	if _, err := st.AuthenticateSession(ctx, p.Session.Token); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("session written by a refused founding: %v", err)
	}
}

func wantPaused(t *testing.T, err error, reason string) {
	t.Helper()
	var pe *storage.SignupsPausedError
	if !errors.Is(err, storage.ErrSignupsPaused) || !errors.As(err, &pe) || pe.Reason != reason {
		t.Fatalf("err = %v, want ErrSignupsPaused with reason %q", err, reason)
	}
}

func TestProvisionSignup_MaxTenantsRefusesFounding(t *testing.T) {
	st, _ := syncedStore(t)
	ctx := context.Background()
	g := storage.SignupGuards{MaxTenants: 2}
	for i := range 2 {
		if _, err := st.ProvisionSignup(ctx, throttled(agedSnowflake(i), g)); err != nil {
			t.Fatalf("founding %d: %v", i, err)
		}
	}
	p := throttled(agedSnowflake(9), g)
	_, err := st.ProvisionSignup(ctx, p)
	wantPaused(t, err, "max_tenants")
	assertNothingWritten(t, st, p)
}

func TestProvisionSignup_PerDayThrottle(t *testing.T) {
	st, pool := syncedStore(t)
	ctx := context.Background()
	// A Tenant founded before the window does not count toward today.
	if _, err := st.CreateTenant(ctx, "Old Table"); err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tenant SET created_at = now() - interval '25 hours'`); err != nil {
		t.Fatalf("age tenant: %v", err)
	}
	g := storage.SignupGuards{MaxTenants: 10, MaxFoundingsPerDay: 2}
	for i := range 2 {
		if _, err := st.ProvisionSignup(ctx, throttled(agedSnowflake(i), g)); err != nil {
			t.Fatalf("founding %d: %v", i, err)
		}
	}
	p := throttled(agedSnowflake(9), g)
	_, err := st.ProvisionSignup(ctx, p)
	wantPaused(t, err, "per_day")
	assertNothingWritten(t, st, p)
}

// youngGuards is the production shape: a 30-day floor, a 5/day young budget
// inside a 25/day budget.
func youngGuards(young bool) storage.SignupGuards {
	return storage.SignupGuards{
		MaxTenants: 150, MaxFoundingsPerDay: 25, MaxYoungFoundingsPerDay: 5,
		MaxTrialGrantsPerDay: 10, YoungerThan: 720 * time.Hour, Young: young,
	}
}

func TestProvisionSignup_YoungBudgetExhaustedStillAdmitsAgedAccount(t *testing.T) {
	st, _ := syncedStore(t)
	ctx := context.Background()
	for i := range 5 {
		if _, err := st.ProvisionSignup(ctx, throttled(youngSnowflake(i), youngGuards(true))); err != nil {
			t.Fatalf("young founding %d: %v", i, err)
		}
	}
	p := throttled(youngSnowflake(9), youngGuards(true))
	_, err := st.ProvisionSignup(ctx, p)
	wantPaused(t, err, "young_per_day")
	assertNothingWritten(t, st, p)

	res, err := st.ProvisionSignup(ctx, throttled(agedSnowflake(10), youngGuards(false)))
	if err != nil || !res.Created {
		t.Fatalf("aged founding after the young budget ran out = %+v, %v; want founded", res, err)
	}
}

// The young count reads the age back from each founder's snowflake: an aged
// founder never counts, a non-snowflake id counts (unknown age), and a 19-digit
// id past the bigint range neither errors nor escapes the count.
func TestProvisionSignup_YoungCountUsesSnowflakeAndHandlesNonNumericID(t *testing.T) {
	st, _ := syncedStore(t)
	ctx := context.Background()
	g := func(young bool) storage.SignupGuards {
		return storage.SignupGuards{MaxYoungFoundingsPerDay: 3, YoungerThan: 720 * time.Hour, Young: young}
	}
	for _, id := range []string{agedSnowflake(1), agedSnowflake(2)} {
		if _, err := st.ProvisionSignup(ctx, throttled(id, g(false))); err != nil {
			t.Fatalf("aged founding %s: %v", id, err)
		}
	}
	for _, id := range []string{"not-a-snowflake", "9999999999999999999", youngSnowflake(3)} {
		if _, err := st.ProvisionSignup(ctx, throttled(id, g(true))); err != nil {
			t.Fatalf("young founding %s: %v (aged founders must not count)", id, err)
		}
	}
	_, err := st.ProvisionSignup(ctx, throttled(youngSnowflake(4), g(true)))
	wantPaused(t, err, "young_per_day")
}

// wantPlan asserts the founded Tenant's active subscription.
func wantPlan(t *testing.T, st *storage.Store, res storage.SignupResult, slug string, denied bool) {
	t.Helper()
	sub, err := st.ActiveSubscription(context.Background(), res.Tenant.ID)
	if err != nil || sub.PlanSlug != slug || res.PlanSlug != slug || res.TrialDenied != denied {
		t.Fatalf("bound %q (%v), result PlanSlug %q TrialDenied %v; want %q, TrialDenied %v",
			sub.PlanSlug, err, res.PlanSlug, res.TrialDenied, slug, denied)
	}
}

func TestProvisionSignup_YoungGetsFallbackPlan(t *testing.T) {
	st, _ := syncedStore(t)
	ctx := context.Background()
	res, err := st.ProvisionSignup(ctx, throttled(youngSnowflake(1), youngGuards(true)))
	if err != nil {
		t.Fatalf("young founding: %v", err)
	}
	wantPlan(t, st, res, "byok-free", true)

	res, err = st.ProvisionSignup(ctx, throttled(agedSnowflake(2), youngGuards(false)))
	if err != nil {
		t.Fatalf("aged founding: %v", err)
	}
	wantPlan(t, st, res, "all-inclusive", false)
}

func TestProvisionSignup_TrialBudgetDowngradesToFallback(t *testing.T) {
	st, _ := syncedStore(t)
	ctx := context.Background()
	g := youngGuards(false)
	g.MaxTrialGrantsPerDay = 2
	for i := range 2 {
		res, err := st.ProvisionSignup(ctx, throttled(agedSnowflake(i), g))
		if err != nil {
			t.Fatalf("founding %d: %v", i, err)
		}
		wantPlan(t, st, res, "all-inclusive", false)
	}
	res, err := st.ProvisionSignup(ctx, throttled(agedSnowflake(9), g))
	if err != nil {
		t.Fatalf("founding past the trial budget: %v", err)
	}
	wantPlan(t, st, res, "byok-free", true)
}

// Without a fallback Plan, a founding that may not have a trial is refused
// rather than granted one. A BYOK signup Plan is no trial at all, so it needs
// no fallback.
func TestProvisionSignup_NoFallbackMeansPaused(t *testing.T) {
	st, _ := syncedStore(t)
	ctx := context.Background()
	p := throttled(youngSnowflake(1), youngGuards(true))
	p.Guards.FallbackPlanSlug = ""
	_, err := st.ProvisionSignup(ctx, p)
	wantPaused(t, err, "no_fallback")
	assertNothingWritten(t, st, p)

	p.PlanSlug = "byok-free"
	res, err := st.ProvisionSignup(ctx, p)
	if err != nil {
		t.Fatalf("young founding on a BYOK signup Plan: %v", err)
	}
	wantPlan(t, st, res, "byok-free", false)
}

func TestProvisionSignup_ReturningUserIgnoresGuards(t *testing.T) {
	st, _ := syncedStore(t)
	ctx := context.Background()
	id := youngSnowflake(1)
	if _, err := st.ProvisionSignup(ctx, throttled(id, youngGuards(true))); err != nil {
		t.Fatalf("first founding: %v", err)
	}
	full := storage.SignupGuards{MaxTenants: 1, MaxFoundingsPerDay: 1, MaxYoungFoundingsPerDay: 1,
		YoungerThan: 720 * time.Hour, Young: true}
	p := throttled(id, full)
	p.Session.Token = "tok-again"
	res, err := st.ProvisionSignup(ctx, p)
	if err != nil || res.Created || res.TrialDenied {
		t.Fatalf("returning signup = %+v, %v; want admitted, nothing founded", res, err)
	}
	if _, err := st.AuthenticateSession(ctx, "tok-again"); err != nil {
		t.Fatalf("returning signup minted no session: %v", err)
	}
}

// A Platform Admin or Access Grant route passes nil Guards and founds
// unthrottled, whatever the counts are.
func TestProvisionSignup_NilGuardsUnchanged(t *testing.T) {
	st, _ := syncedStore(t)
	ctx := context.Background()
	if _, err := st.ProvisionSignup(ctx, throttled(agedSnowflake(1), storage.SignupGuards{})); err != nil {
		t.Fatalf("first founding: %v", err)
	}
	p := signupParams(youngSnowflake(2), "tok-nil")
	p.PlanSlug = "all-inclusive"
	res, err := st.ProvisionSignup(ctx, p)
	if err != nil || !res.Created {
		t.Fatalf("unguarded founding = %+v, %v; want founded", res, err)
	}
	wantPlan(t, st, res, "all-inclusive", false)
}

// Concurrent foundings serialise on the throttle's advisory lock, so a cap is
// exact: no two signups pass the same count.
func TestProvisionSignup_ConcurrentFoundingsRespectCap(t *testing.T) {
	st, _ := syncedStore(t)
	ctx := context.Background()
	g := storage.SignupGuards{MaxTenants: 3}
	errs := make(chan error, 10)
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			_, err := st.ProvisionSignup(ctx, throttled(agedSnowflake(i), g))
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	var ok, paused int
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, storage.ErrSignupsPaused):
			paused++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 3 || paused != 7 {
		t.Fatalf("founded %d, paused %d; want 3 and 7", ok, paused)
	}
}

// SignupStats reads the same counts the throttle checks, for the operator's
// `glyphoxa billing signups`.
func TestSignupStats(t *testing.T) {
	st, pool := syncedStore(t)
	ctx := context.Background()
	if _, err := st.CreateTenant(ctx, "Old Table"); err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tenant SET created_at = now() - interval '25 hours'`); err != nil {
		t.Fatalf("age tenant: %v", err)
	}
	for i, id := range []string{agedSnowflake(1), agedSnowflake(2), youngSnowflake(3)} {
		if _, err := st.ProvisionSignup(ctx, throttled(id, youngGuards(i == 2))); err != nil {
			t.Fatalf("founding %s: %v", id, err)
		}
	}
	got, err := st.SignupStats(ctx, 720*time.Hour, "all-inclusive")
	if err != nil {
		t.Fatalf("SignupStats: %v", err)
	}
	want := storage.SignupStats{Tenants: 4, Foundings24h: 3, YoungFoundings24h: 1, TrialGrants24h: 2}
	if got != want {
		t.Fatalf("SignupStats = %+v, want %+v", got, want)
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/idleclose"
	"github.com/MrWong99/Glyphoxa/internal/imagegen"
	"github.com/MrWong99/Glyphoxa/internal/mapgen"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/billing/billingtest"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/presence"
	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	soundelevenlabs "github.com/MrWong99/Glyphoxa/pkg/voice/soundgen/elevenlabs"
	ttseleven "github.com/MrWong99/Glyphoxa/pkg/voice/tts/elevenlabs"
)

// fakeOAuthStore is an in-memory auth.OAuthStore recording what seedDevSession
// wrote, so the dev-mode auto-auth boot is testable without Postgres.
type fakeOAuthStore struct {
	upsertedDiscordID string
	tenantForUser     uuid.UUID
	sessions          []storage.NewSession
	userID            uuid.UUID
}

func (f *fakeOAuthStore) UpsertUser(_ context.Context, p storage.UpsertUserParams) (storage.User, error) {
	f.upsertedDiscordID = p.DiscordUserID
	if f.userID == uuid.Nil {
		f.userID = uuid.New()
	}
	return storage.User{ID: f.userID, DiscordUserID: p.DiscordUserID, Name: p.Name, Role: "operator"}, nil
}

func (f *fakeOAuthStore) ResolveOperatorTenant(_ context.Context, userID uuid.UUID) (storage.Tenant, error) {
	f.tenantForUser = userID
	return storage.Tenant{ID: uuid.New()}, nil
}

func (f *fakeOAuthStore) CreateSession(_ context.Context, n storage.NewSession) (storage.Session, error) {
	f.sessions = append(f.sessions, n)
	return storage.Session{ID: uuid.New(), UserID: n.UserID, ExpiresAt: n.ExpiresAt}, nil
}

// anyTokenAuth accepts any non-empty session token as the seeded dev operator, so
// devAuthMiddleware can be exercised through the REAL auth.RequireSession guard
// without a DB.
type anyTokenAuth struct{ id uuid.UUID }

func (a anyTokenAuth) AuthenticateSession(_ context.Context, token string) (storage.User, error) {
	if token == "" {
		return storage.User{}, storage.ErrNotFound
	}
	return storage.User{ID: a.id, Name: "Dev Operator"}, nil
}

// envMap adapts a map into a getenv func for the boot-preflight helpers, so the
// tests never mutate the real process environment (which would race t.Parallel
// and leak between cases).
func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// TestRequireWebEnv is the ADR-0041 boot preflight: web/all Mode must refuse to
// boot unless all three DISCORD_OAUTH_* vars AND a non-empty GLYPHOXA_OPERATOR_IDS
// are present, and the fatal error must NAME every missing variable so the
// operator can fix the deploy in one pass.
func TestRequireWebEnv(t *testing.T) {
	all := map[string]string{
		"DISCORD_OAUTH_CLIENT_ID":     "cid",
		"DISCORD_OAUTH_CLIENT_SECRET": "secret",
		"DISCORD_OAUTH_REDIRECT_URL":  "https://x/cb",
		"GLYPHOXA_OPERATOR_IDS":       "123",
	}

	// Fully configured → boots cleanly (AC3).
	if err := requireWebEnv(envMap(all), false); err != nil {
		t.Fatalf("requireWebEnv with a full config returned %v, want nil", err)
	}

	// Each required var, when missing, must be named in the fatal error.
	for _, missing := range []string{
		"DISCORD_OAUTH_CLIENT_ID",
		"DISCORD_OAUTH_CLIENT_SECRET",
		"DISCORD_OAUTH_REDIRECT_URL",
		"GLYPHOXA_OPERATOR_IDS",
	} {
		env := map[string]string{}
		for k, v := range all {
			env[k] = v
		}
		delete(env, missing)
		err := requireWebEnv(envMap(env), false)
		if err == nil {
			t.Fatalf("requireWebEnv missing %s returned nil, want a fatal error", missing)
		}
		if !strings.Contains(err.Error(), missing) {
			t.Errorf("requireWebEnv missing %s: error %q does not name the variable", missing, err)
		}
	}

	// A blank/whitespace value counts as missing (an empty allowlist is not a gate).
	blank := map[string]string{
		"DISCORD_OAUTH_CLIENT_ID":     "cid",
		"DISCORD_OAUTH_CLIENT_SECRET": "secret",
		"DISCORD_OAUTH_REDIRECT_URL":  "https://x/cb",
		"GLYPHOXA_OPERATOR_IDS":       "   ",
	}
	if err := requireWebEnv(envMap(blank), false); err == nil || !strings.Contains(err.Error(), "GLYPHOXA_OPERATOR_IDS") {
		t.Errorf("requireWebEnv with a whitespace allowlist returned %v, want an error naming GLYPHOXA_OPERATOR_IDS", err)
	}

	// Present but useless allowlists fail the parse-based check (the same parser
	// as the #103 runtime gate): separators only parses to zero entries, and a
	// non-snowflake entry can never match a login — either way the deploy would
	// look healthy while nobody can log in, the exact state #112 prevents.
	sepOnly := map[string]string{}
	for k, v := range all {
		sepOnly[k] = v
	}
	sepOnly["GLYPHOXA_OPERATOR_IDS"] = " , ,, "
	if err := requireWebEnv(envMap(sepOnly), false); err == nil || !strings.Contains(err.Error(), "GLYPHOXA_OPERATOR_IDS") {
		t.Errorf("requireWebEnv with a separators-only allowlist returned %v, want an error naming GLYPHOXA_OPERATOR_IDS", err)
	}
	malformed := map[string]string{}
	for k, v := range all {
		malformed[k] = v
	}
	malformed["GLYPHOXA_OPERATOR_IDS"] = "MrWong99, 770000000000000000"
	if err := requireWebEnv(envMap(malformed), false); err == nil || !strings.Contains(err.Error(), "MrWong99") {
		t.Errorf("requireWebEnv with a non-snowflake entry returned %v, want an error naming the bad entry", err)
	}

	// Nothing set → every variable is named.
	err := requireWebEnv(envMap(map[string]string{}), false)
	if err == nil {
		t.Fatal("requireWebEnv with an empty env returned nil, want a fatal error")
	}
	for _, want := range []string{
		"DISCORD_OAUTH_CLIENT_ID",
		"DISCORD_OAUTH_CLIENT_SECRET",
		"DISCORD_OAUTH_REDIRECT_URL",
		"GLYPHOXA_OPERATOR_IDS",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("empty-env error %q does not name %s", err, want)
		}
	}
}

// TestRequireWebEnv_OpenMode pins the ADR-0055 relaxation: `open` Admission
// Mode drops ONLY the allowlist presence/non-emptiness branches — DISCORD_OAUTH_*
// stays mandatory (OAuth is the signup mechanism) and a malformed non-empty
// allowlist still refuses (a broken platform-admin list is the same
// silent-lock-out trap in both modes).
func TestRequireWebEnv_OpenMode(t *testing.T) {
	oauthOnly := map[string]string{
		"DISCORD_OAUTH_CLIENT_ID":     "cid",
		"DISCORD_OAUTH_CLIENT_SECRET": "secret",
		"DISCORD_OAUTH_REDIRECT_URL":  "https://x/cb",
	}

	// No allowlist at all: fine in open mode (warned at boot, not refused).
	if err := requireWebEnv(envMap(oauthOnly), true); err != nil {
		t.Fatalf("open mode with no allowlist returned %v, want nil", err)
	}
	// Separators-only: also fine in open mode (parses to zero entries).
	sep := map[string]string{}
	for k, v := range oauthOnly {
		sep[k] = v
	}
	sep["GLYPHOXA_OPERATOR_IDS"] = " , ,, "
	if err := requireWebEnv(envMap(sep), true); err != nil {
		t.Fatalf("open mode with a separators-only allowlist returned %v, want nil", err)
	}

	// OAuth stays mandatory in open mode.
	for _, missing := range []string{"DISCORD_OAUTH_CLIENT_ID", "DISCORD_OAUTH_CLIENT_SECRET", "DISCORD_OAUTH_REDIRECT_URL"} {
		env := map[string]string{}
		for k, v := range oauthOnly {
			env[k] = v
		}
		delete(env, missing)
		if err := requireWebEnv(envMap(env), true); err == nil || !strings.Contains(err.Error(), missing) {
			t.Errorf("open mode missing %s returned %v, want an error naming it", missing, err)
		}
	}

	// A malformed NON-EMPTY platform-admin list still refuses in open mode.
	bad := map[string]string{}
	for k, v := range oauthOnly {
		bad[k] = v
	}
	bad["GLYPHOXA_OPERATOR_IDS"] = "MrWong99"
	if err := requireWebEnv(envMap(bad), true); err == nil || !strings.Contains(err.Error(), "MrWong99") {
		t.Errorf("open mode with a malformed allowlist returned %v, want an error naming the bad entry", err)
	}
}

// TestAdmissionModeEnv pins the env half of the ADR-0055 posture switch: unset
// is NOT an error (the DB record then carries), but an unparsable value is a
// loud refusal — never a silent default.
func TestAdmissionModeEnv(t *testing.T) {
	cases := []struct {
		raw      string
		wantMode auth.AdmissionMode
		wantSet  bool
		wantErr  bool
	}{
		{"", "", false, false},
		{"  ", "", false, false},
		{"allowlist", auth.AdmissionAllowlist, true, false},
		{"open", auth.AdmissionOpen, true, false},
		{" OPEN ", auth.AdmissionOpen, true, false},
		{"opne", "", true, true},
		{"1", "", true, true},
	}
	for _, c := range cases {
		mode, set, err := admissionModeEnv(envMap(map[string]string{"GLYPHOXA_ADMISSION_MODE": c.raw}))
		if (err != nil) != c.wantErr || set != c.wantSet || mode != c.wantMode {
			t.Errorf("admissionModeEnv(%q) = (%q, %v, %v), want (%q, %v, err=%v)",
				c.raw, mode, set, err, c.wantMode, c.wantSet, c.wantErr)
		}
	}
}

// fakeSettings is an in-memory admissionSettings recording posture writes.
type fakeSettings struct {
	posture string
	getErr  error
	recErr  error
	records []string
}

func (f *fakeSettings) GetAdmissionPosture(context.Context) (string, error) {
	if f.getErr != nil {
		return "", f.getErr
	}
	if f.posture == "" {
		return "", storage.ErrNotFound
	}
	return f.posture, nil
}

func (f *fakeSettings) RecordAdmissionPosture(_ context.Context, mode string) error {
	if f.recErr != nil {
		return f.recErr
	}
	f.records = append(f.records, mode)
	f.posture = mode
	return nil
}

// TestResolveAdmissionMode pins the effective-posture RESOLUTION (ADR-0055) —
// a pure read: env wins when set; an unset env falls back to the DB record
// (the rollback-trap mitigation); neither defaults to allowlist; an unknown
// persisted posture with no env override refuses to boot. Recording is a
// separate step ([admissionResolution.record], tested below) so a flip that
// fails its preflights is never persisted.
func TestResolveAdmissionMode(t *testing.T) {
	ctx := context.Background()

	t.Run("fresh deploy defaults to allowlist without recording", func(t *testing.T) {
		st := &fakeSettings{}
		res, err := resolveAdmissionMode(ctx, st, envMap(nil))
		if err != nil || res.Effective != auth.AdmissionAllowlist {
			t.Fatalf("= (%q, %v), want allowlist", res.Effective, err)
		}
		if len(st.records) != 0 {
			t.Fatalf("records = %v, want none from resolution (record is a separate step)", st.records)
		}
	})

	t.Run("env open wins over a persisted allowlist", func(t *testing.T) {
		st := &fakeSettings{posture: "allowlist"}
		res, err := resolveAdmissionMode(ctx, st, envMap(map[string]string{"GLYPHOXA_ADMISSION_MODE": "open"}))
		if err != nil || res.Effective != auth.AdmissionOpen {
			t.Fatalf("= (%q, %v), want open", res.Effective, err)
		}
	})

	t.Run("unset env falls back to the persisted open posture", func(t *testing.T) {
		// The rollback-trap mitigation: a config change that LOSES the env var
		// must not flip an open deployment back to allowlist (and mass-revoke
		// every signup at the sweep).
		st := &fakeSettings{posture: "open"}
		res, err := resolveAdmissionMode(ctx, st, envMap(nil))
		if err != nil || res.Effective != auth.AdmissionOpen {
			t.Fatalf("= (%q, %v), want the persisted open posture", res.Effective, err)
		}
	})

	t.Run("explicit env allowlist over persisted open is the lock-down", func(t *testing.T) {
		st := &fakeSettings{posture: "open"}
		res, err := resolveAdmissionMode(ctx, st, envMap(map[string]string{"GLYPHOXA_ADMISSION_MODE": "allowlist"}))
		if err != nil || res.Effective != auth.AdmissionAllowlist {
			t.Fatalf("= (%q, %v), want allowlist (lock-down)", res.Effective, err)
		}
	})

	t.Run("unknown persisted posture with no env refuses to boot", func(t *testing.T) {
		st := &fakeSettings{posture: "invite-only"}
		if _, err := resolveAdmissionMode(ctx, st, envMap(nil)); err == nil ||
			!strings.Contains(err.Error(), "invite-only") {
			t.Fatalf("= %v, want a refusal naming the unknown posture", err)
		}
	})

	t.Run("invalid env value refuses to boot", func(t *testing.T) {
		st := &fakeSettings{}
		if _, err := resolveAdmissionMode(ctx, st, envMap(map[string]string{"GLYPHOXA_ADMISSION_MODE": "opne"})); err == nil {
			t.Fatal("want a refusal on an unparsable env posture")
		}
	})

	t.Run("posture read failure is fatal", func(t *testing.T) {
		if _, err := resolveAdmissionMode(ctx, &fakeSettings{getErr: errors.New("db down")}, envMap(nil)); err == nil {
			t.Fatal("want a fatal error on a posture read failure")
		}
	})
}

// TestAdmissionResolutionRecord pins the record step: the effective posture is
// upserted only when it differs from (or has no) DB record, and a record
// failure is fatal. Recording runs after the open-mode preflights in runWeb —
// a flip that refuses to boot is never persisted (pinned by ordering in
// TestRunWebAdmissionPreflightWiring's open-mode path plus this unit).
func TestAdmissionResolutionRecord(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	ctx := context.Background()

	t.Run("first boot records the default", func(t *testing.T) {
		st := &fakeSettings{}
		res := admissionResolution{Effective: auth.AdmissionAllowlist}
		if err := res.record(ctx, st, log); err != nil {
			t.Fatalf("record: %v", err)
		}
		if len(st.records) != 1 || st.records[0] != "allowlist" {
			t.Fatalf("records = %v, want the default posture recorded", st.records)
		}
	})

	t.Run("posture change is recorded", func(t *testing.T) {
		st := &fakeSettings{posture: "allowlist"}
		res := admissionResolution{Effective: auth.AdmissionOpen, persisted: "allowlist", havePersisted: true}
		if err := res.record(ctx, st, log); err != nil {
			t.Fatalf("record: %v", err)
		}
		if st.posture != "open" {
			t.Fatalf("persisted posture = %q, want open", st.posture)
		}
	})

	t.Run("unchanged posture writes nothing", func(t *testing.T) {
		st := &fakeSettings{posture: "open"}
		res := admissionResolution{Effective: auth.AdmissionOpen, persisted: "open", havePersisted: true}
		if err := res.record(ctx, st, log); err != nil {
			t.Fatalf("record: %v", err)
		}
		if len(st.records) != 0 {
			t.Fatalf("records = %v, want none (posture unchanged)", st.records)
		}
	})

	t.Run("record failure is fatal", func(t *testing.T) {
		st := &fakeSettings{recErr: errors.New("db down")}
		res := admissionResolution{Effective: auth.AdmissionAllowlist}
		if err := res.record(ctx, st, log); err == nil {
			t.Fatal("want a fatal error on a posture record failure")
		}
	})
}

// fakeSweeper records RevokeSessionsOutsideAllowlist calls.
type fakeSweeper struct {
	calls  int
	gotIDs []string
	err    error
}

func (f *fakeSweeper) RevokeSessionsOutsideAllowlist(_ context.Context, ids []string) (int64, error) {
	f.calls++
	f.gotIDs = ids
	return 3, f.err
}

// TestSweepAllowlistSessions pins the mode-split sweep decision (ADR-0041
// #184 / ADR-0055): allowlist-mode non-dev boots sweep with the parsed ids;
// open-mode and dev boots must NOT sweep (open would log out every signup on
// every restart); a sweep failure stays fatal.
func TestSweepAllowlistSessions(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	ctx := context.Background()
	allow := auth.ParseOperatorAllowlist("42, 77")

	t.Run("allowlist mode sweeps", func(t *testing.T) {
		sw := &fakeSweeper{}
		if err := sweepAllowlistSessions(ctx, sw, false, auth.AdmissionAllowlist, allow, log); err != nil {
			t.Fatalf("sweep: %v", err)
		}
		if sw.calls != 1 || len(sw.gotIDs) != 2 {
			t.Fatalf("calls=%d ids=%v, want one sweep with both ids", sw.calls, sw.gotIDs)
		}
	})

	t.Run("open mode must not sweep", func(t *testing.T) {
		sw := &fakeSweeper{}
		if err := sweepAllowlistSessions(ctx, sw, false, auth.AdmissionOpen, allow, log); err != nil {
			t.Fatalf("sweep: %v", err)
		}
		if sw.calls != 0 {
			t.Fatal("open-mode boot swept — it would log out every signup on every restart")
		}
	})

	t.Run("dev mode skips", func(t *testing.T) {
		sw := &fakeSweeper{}
		if err := sweepAllowlistSessions(ctx, sw, true, auth.AdmissionAllowlist, allow, log); err != nil {
			t.Fatalf("sweep: %v", err)
		}
		if sw.calls != 0 {
			t.Fatal("dev boot swept")
		}
	})

	t.Run("sweep failure is fatal", func(t *testing.T) {
		sw := &fakeSweeper{err: errors.New("db down")}
		if err := sweepAllowlistSessions(ctx, sw, false, auth.AdmissionAllowlist, allow, log); err == nil {
			t.Fatal("want a fatal error on a sweep failure")
		}
	})
}

// scriptedKeyStore is a keyEntitlementStore whose two reads are scripted
// independently, so a test can tell which one a posture consulted.
type scriptedKeyStore struct {
	flag, sub       bool
	flagErr, subErr error
	flagCalls       []uuid.UUID
	subCalls        []uuid.UUID
}

func (s *scriptedKeyStore) TenantPlatformKeys(_ context.Context, id uuid.UUID) (bool, error) {
	s.flagCalls = append(s.flagCalls, id)
	return s.flag, s.flagErr
}

func (s *scriptedKeyStore) TenantHasPlatformKeySource(_ context.Context, id uuid.UUID) (bool, error) {
	s.subCalls = append(s.subCalls, id)
	return s.sub, s.subErr
}

// TestEntitlementForMode_PlatformKeysGate pins the ADR-0065 Platform Keys
// gate end to end through the resolver every consumer uses: on an allowlist
// deployment the env fallback follows tenant.platform_keys — and ONLY that —
// and a read error fails closed.
// Open mode keeps consulting the subscription and never the flag.
func TestEntitlementForMode_PlatformKeysGate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tenant := uuid.New()
	// A nil config resolves to the env fallback — the path the gate protects.
	resolve := func(ent llmbuild.PlatformKeyEntitlement) error {
		_, err := llmbuild.ResolveKeyGated(ctx, ent, tenant, nil, nil, storage.ComponentLLM)
		return err
	}

	t.Run("allowlist: switch on grants", func(t *testing.T) {
		st := &scriptedKeyStore{flag: true}
		if err := resolve(entitlementForMode(auth.AdmissionAllowlist, st)); err != nil {
			t.Fatalf("resolve = %v, want the env fallback granted", err)
		}
		if len(st.flagCalls) != 1 || st.flagCalls[0] != tenant || len(st.subCalls) != 0 {
			t.Errorf("flag reads = %v, subscription reads = %v; want one flag read for the tenant and no subscription read", st.flagCalls, st.subCalls)
		}
	})
	t.Run("allowlist: switch off refuses", func(t *testing.T) {
		// A subscription must not rescue it: allowlist deployments have none,
		// and a stale row from an earlier `open` period must not reopen the wallet.
		st := &scriptedKeyStore{flag: false, sub: true}
		if err := resolve(entitlementForMode(auth.AdmissionAllowlist, st)); !errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement) {
			t.Fatalf("resolve = %v, want ErrNoPlatformKeyEntitlement", err)
		}
	})
	t.Run("allowlist: a read error fails closed", func(t *testing.T) {
		st := &scriptedKeyStore{flag: true, flagErr: errors.New("db down")}
		err := resolve(entitlementForMode(auth.AdmissionAllowlist, st))
		if err == nil {
			t.Fatal("resolve = nil on a failed flag read, want the gate closed")
		}
		if errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement) {
			t.Errorf("a read failure must not masquerade as a refusal: %v", err)
		}
	})
	t.Run("open: the subscription decides, the switch is ignored", func(t *testing.T) {
		st := &scriptedKeyStore{flag: true, sub: false}
		if err := resolve(entitlementForMode(auth.AdmissionOpen, st)); !errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement) {
			t.Fatalf("resolve = %v, want ErrNoPlatformKeyEntitlement (no platform subscription)", err)
		}
		st = &scriptedKeyStore{flag: false, sub: true}
		if err := resolve(entitlementForMode(auth.AdmissionOpen, st)); err != nil {
			t.Fatalf("resolve = %v, want granted by the subscription", err)
		}
		if len(st.flagCalls) != 0 {
			t.Errorf("open mode read tenant.platform_keys %d times, want 0", len(st.flagCalls))
		}
	})
}

// TestPostureWiringHelpers pins the two posture-driven constructions the
// composition root uses (ADR-0054 seam (a) / ADR-0055 gate (b) / ADR-0065):
// allowlist = TenantFlagKeyGate over the store (the per-Tenant Platform Keys
// switch — NOT a blanket grant any more) + nil allowance; open =
// SubscriptionKeyGate + PlanAllowance over the store.
func TestPostureWiringHelpers(t *testing.T) {
	t.Parallel()
	st := &storage.Store{}

	flag, ok := entitlementForMode(auth.AdmissionAllowlist, st).(llmbuild.TenantFlagKeyGate)
	if !ok || flag.Flags != llmbuild.PlatformKeysFlagReader(st) {
		t.Error("allowlist mode must gate the env fallback on the store-backed tenant.platform_keys switch (ADR-0065)")
	}
	gate, ok := entitlementForMode(auth.AdmissionOpen, st).(llmbuild.SubscriptionKeyGate)
	if !ok || gate.Subs != llmbuild.PlatformSubscriptionChecker(st) {
		t.Error("open mode must gate the env fallback on the store-backed subscription check")
	}

	ceiling := &spend.Ceiling{USD: 50, Reader: st}
	if got := allowanceForMode(auth.AdmissionAllowlist, st, ceiling); got != nil {
		t.Errorf("allowlist mode allowance = %v, want nil (no gate)", got)
	}
	pa, ok := allowanceForMode(auth.AdmissionOpen, st, ceiling).(spend.PlanAllowance)
	if !ok || pa.Reader != spend.AllowanceReader(st) || pa.Ceiling != ceiling {
		t.Error("open mode must wire the store-backed PlanAllowance with the shared ceiling")
	}
}

// offSessionFake is the storage the off-session metering seam reads and
// writes: a plan allowance, a month-to-date total, and the ledger.
type offSessionFake struct {
	included    *float64
	monthUSD    float64
	platform    bool
	platformUSD float64
	rows        []storage.UsageRow
}

func (f *offSessionFake) TenantIncludedUsageUSD(context.Context, uuid.UUID) (*float64, error) {
	return f.included, nil
}

func (f *offSessionFake) TenantMonthUsageUSD(context.Context, uuid.UUID, time.Time, time.Time) (float64, error) {
	return f.monthUSD, nil
}

func (f *offSessionFake) AddUsage(_ context.Context, rows []storage.UsageRow) error {
	f.rows = append(f.rows, rows...)
	return nil
}

func (f *offSessionFake) PlatformMonthUsageUSD(context.Context, time.Time, time.Time) (float64, error) {
	return f.platformUSD, nil
}

func (f *offSessionFake) TenantHasPlatformKeySource(context.Context, uuid.UUID) (bool, error) {
	return f.platform, nil
}

// TestOffSessionMeteringPosture pins the seam every off-session paid call runs
// through (#658) per Admission Mode: `open` refuses a platform-plan Tenant
// whose allowance is spent and passes a Tenant whose plan carries none (BYOK);
// `allowlist` (self-host) never gates. Usage is ledgered in every posture.
func TestOffSessionMeteringPosture(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	five := 5.0
	spent := func() *offSessionFake { return &offSessionFake{included: &five, monthUSD: 5} }

	if _, err := newOffSessionMetering(auth.AdmissionOpen, spent(), nil).Begin(ctx, uuid.New(), nil); !errors.Is(err, billing.ErrAllowanceExhausted) {
		t.Errorf("open mode, spent allowance: Begin = %v, want ErrAllowanceExhausted", err)
	}
	if _, err := newOffSessionMetering(auth.AdmissionOpen, &offSessionFake{monthUSD: 500}, nil).Begin(ctx, uuid.New(), nil); err != nil {
		t.Errorf("open mode, plan without an allowance (BYOK): Begin = %v, want nil", err)
	}

	st := spent()
	call, err := newOffSessionMetering(auth.AdmissionAllowlist, st, nil).Begin(ctx, uuid.New(), nil)
	if err != nil {
		t.Fatalf("allowlist mode must never gate: Begin = %v", err)
	}
	call.Recorder().TTSCharacters(observe.ProviderElevenLabs, "eleven_v4_turbo", 10)
	if err := call.Close(ctx); err != nil || len(st.rows) != 1 {
		t.Errorf("allowlist mode: Close = %v, ledger rows = %d; want the usage ledgered", err, len(st.rows))
	}
}

// fakePlanGetter scripts GetPlanBySlug for the signup-plan preflight.
type fakePlanGetter struct {
	plans map[string]storage.Plan
	err   error
}

func (f *fakePlanGetter) GetPlanBySlug(_ context.Context, slug string) (storage.Plan, error) {
	if f.err != nil {
		return storage.Plan{}, f.err
	}
	p, ok := f.plans[slug]
	if !ok {
		return storage.Plan{}, storage.ErrNotFound
	}
	return p, nil
}

// TestSignupPlanPreflight pins the ADR-0055 open-mode boot gate: an empty,
// unknown, or archived signup plan slug refuses the boot with an actionable
// message — never a runtime signup failure after OAuth.
func TestSignupPlanPreflight(t *testing.T) {
	ctx := context.Background()
	plans := &fakePlanGetter{plans: map[string]storage.Plan{
		"byok-free": {Slug: "byok-free"},
		"legacy":    {Slug: "legacy", Archived: true},
	}}

	if err := signupPlanPreflight(ctx, plans, "byok-free"); err != nil {
		t.Fatalf("live plan: %v, want nil", err)
	}
	if err := signupPlanPreflight(ctx, plans, ""); err == nil || !strings.Contains(err.Error(), "GLYPHOXA_SIGNUP_PLAN_SLUG") {
		t.Errorf("empty slug: %v, want an error naming the env var", err)
	}
	if err := signupPlanPreflight(ctx, plans, "nope"); err == nil || !strings.Contains(err.Error(), "plans-sync") {
		t.Errorf("unknown slug: %v, want an error pointing at plans-sync", err)
	}
	if err := signupPlanPreflight(ctx, plans, "legacy"); err == nil || !strings.Contains(err.Error(), "archived") {
		t.Errorf("archived slug: %v, want an archived refusal", err)
	}
	if err := signupPlanPreflight(ctx, &fakePlanGetter{err: errors.New("db down")}, "byok-free"); err == nil {
		t.Error("store failure: want a fatal error")
	}
}

// TestDefaultMode pins ADR-0005 / ADR-0034: `glyphoxa` with no -mode flag boots
// `all` (the self-host default), while an explicit -mode still wins. The default
// flows through flag parsing exactly as main() registers it, so a regression of
// the constant back to `voice` fails here (issue #282, AC3 first half).
func TestDefaultMode(t *testing.T) {
	if defaultMode != "all" {
		t.Fatalf("defaultMode = %q, want %q (ADR-0005/0034 self-host default)", defaultMode, "all")
	}
}

// TestVoiceEntryRequiresTarget drives the REAL voice entry path (runVoice) to
// pin AC3's second half: the default flip to `all` must not relax voice mode's
// -guild/-channel requirement. With a token present but a missing guild/channel,
// runVoice returns the target error before any DB/network work; with both
// present it proceeds PAST that gate and fails later for a different reason (no
// DB configured) — proving the gate itself passed, not the whole boot.
func TestVoiceEntryRequiresTarget(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	metrics := observe.NewPrometheusRecorder()
	t.Setenv("DISCORD_BOT_TOKEN", "test-token")
	// Force the no-DB early return for the both-present case so runVoice never
	// dials Postgres or the network from this unit test.
	t.Setenv("GLYPHOXA_DATABASE_URL", "")
	t.Setenv("DATABASE_URL", "")

	const targetMsg = "-guild and -channel are required"
	cases := []struct {
		name           string
		guild, channel string
		wantTargetErr  bool
	}{
		{"missing both", "", "", true},
		{"missing channel", "g", "", true},
		{"missing guild", "", "c", true},
		{"both present", "g", "c", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// metricsAddr "" keeps runVoice off any listener; the target gate is
			// reached before that anyway.
			err := runVoice(log, wirenpc.Config{Guild: c.guild, Channel: c.channel}, false, metrics, "")
			targetErr := err != nil && strings.Contains(err.Error(), targetMsg)
			if c.wantTargetErr && !targetErr {
				t.Errorf("runVoice(guild=%q, channel=%q) err = %v, want the %q target error", c.guild, c.channel, err, targetMsg)
			}
			if !c.wantTargetErr && targetErr {
				t.Errorf("runVoice(guild=%q, channel=%q) returned the target error despite both flags set: %v", c.guild, c.channel, err)
			}
		})
	}
}

// TestRequireVoiceTarget pins the target-flag predicate directly: voice mode
// demands BOTH -guild and -channel. Each missing half is an error; both present
// passes.
func TestRequireVoiceTarget(t *testing.T) {
	cases := []struct {
		guild, channel string
		wantErr        bool
	}{
		{"g", "c", false},
		{"", "c", true},
		{"g", "", true},
		{"", "", true},
	}
	for _, c := range cases {
		err := requireVoiceTarget(wirenpc.Config{Guild: c.guild, Channel: c.channel})
		if c.wantErr && err == nil {
			t.Errorf("requireVoiceTarget(guild=%q, channel=%q) = nil, want an error", c.guild, c.channel)
		}
		if !c.wantErr && err != nil {
			t.Errorf("requireVoiceTarget(guild=%q, channel=%q) = %v, want nil", c.guild, c.channel, err)
		}
	}
}

// TestDevMode: the opt-out is on only when GLYPHOXA_DEV_MODE holds a non-blank
// value that is not an explicit falsy spelling — an operator writing
// GLYPHOXA_DEV_MODE=false to disable the auth bypass must get it disabled.
func TestDevMode(t *testing.T) {
	cases := []struct {
		val  string
		want bool
	}{
		{"", false},
		{"   ", false},
		{"0", false},
		{"false", false},
		{"FALSE", false},
		{" no ", false},
		{"off", false},
		{"1", true},
		{"true", true},
		{"yes", true},
	}
	for _, c := range cases {
		if got := devMode(envMap(map[string]string{"GLYPHOXA_DEV_MODE": c.val})); got != c.want {
			t.Errorf("devMode(%q) = %v, want %v", c.val, got, c.want)
		}
	}
}

// TestGMSpeakerGate pins the Butler GM-address gate predicate wiring (#280,
// ADR-0024; GM identity per ADR-0055): dev mode auto-authorizes every speaker
// as GM (mirroring the dev auto-auth operator), and otherwise the gate is the
// GM-identity checker's verdict — fail-closed on an empty SpeakerID and on a
// speaker it does not recognize.
func TestGMSpeakerGate(t *testing.T) {
	isGM := func(id string) bool { return id == "111" || id == "222" }

	// Dev mode: every speaker is the operator, so the gate admits all — including
	// an empty SpeakerID and an id no checker would recognize.
	dev := gmSpeakerGate(true, isGM)
	for _, id := range []string{"111", "999", ""} {
		if !dev(id) {
			t.Errorf("dev gmSpeakerGate(%q) = false, want true (dev auto-authorizes every speaker)", id)
		}
	}

	// Non-dev: the checker's verdict, fail closed on unknown and on empty.
	prod := gmSpeakerGate(false, isGM)
	if !prod("111") {
		t.Error("gmSpeakerGate(false).(\"111\") = false, want true (a GM)")
	}
	if prod("999") {
		t.Error("gmSpeakerGate(false).(\"999\") = true, want false (not a GM)")
	}
	if prod("") {
		t.Error("gmSpeakerGate(false).(\"\") = true, want false (empty SpeakerID never a GM)")
	}

	// The empty-SpeakerID drop is the GATE's own guard, not the checker's: even
	// a checker that admits everything must not make "" a GM.
	permissive := gmSpeakerGate(false, func(string) bool { return true })
	if permissive("") {
		t.Error("gmSpeakerGate(false, admit-all).(\"\") = true, want false (the gate itself fails closed on empty)")
	}
	if !permissive("999") {
		t.Error("gmSpeakerGate(false, admit-all).(\"999\") = false, want the checker's verdict for non-empty ids")
	}
}

// TestSTTStreaming: streaming STT is the default (ADR-0042 amendment 2026-11-22,
// #702). GLYPHOXA_STT_STREAMING is the off-switch — only an explicit falsy value
// ("0"/"false"/"no"/"off", any case, trimmed) keeps a deployment on batch STT; an
// unset or blank variable streams.
func TestSTTStreaming(t *testing.T) {
	cases := []struct {
		val  string
		want bool
	}{
		{"", true},
		{"   ", true},
		{"0", false},
		{"false", false},
		{"False", false},
		{"OFF", false},
		{" no ", false},
		{"1", true},
		{"true", true},
		{"yes", true},
	}
	for _, c := range cases {
		if got := sttStreaming(envMap(map[string]string{"GLYPHOXA_STT_STREAMING": c.val})); got != c.want {
			t.Errorf("sttStreaming(%q) = %v, want %v", c.val, got, c.want)
		}
	}
}

// TestPrivacyPolicyURL: the #519 disclosure link is whatever the operator
// published, trimmed — and blank when unset, so the Bot posts the transcription
// notice without a link instead of a broken one.
func TestPrivacyPolicyURL(t *testing.T) {
	cases := []struct{ val, want string }{
		{"", ""},
		{"   ", ""},
		{"https://glyphoxa.example/privacy", "https://glyphoxa.example/privacy"},
		{"  https://glyphoxa.example/privacy \n", "https://glyphoxa.example/privacy"},
	}
	for _, c := range cases {
		if got := privacyPolicyURL(envMap(map[string]string{"GLYPHOXA_PRIVACY_POLICY_URL": c.val})); got != c.want {
			t.Errorf("privacyPolicyURL(%q) = %q, want %q", c.val, got, c.want)
		}
	}
}

// TestGatewayIdentifyWarnThreshold: the IDENTIFY-budget warning threshold (#486)
// defaults to 500 (well below Discord's 1000/token/24h reset limit) and accepts a
// positive integer override; blank, non-numeric, zero and negative values fall
// back to the default so a fat-fingered env var never disables the alarm.
func TestGatewayIdentifyWarnThreshold(t *testing.T) {
	const def = 500
	cases := []struct {
		val  string
		want int
	}{
		{"", def},
		{"   ", def},
		{"abc", def},
		{"0", def},
		{"-5", def},
		{"1", 1},
		{"250", 250},
		{" 900 ", 900},
	}
	for _, c := range cases {
		if got := gatewayIdentifyWarnThreshold(envMap(map[string]string{"GLYPHOXA_GATEWAY_IDENTIFY_WARN_THRESHOLD": c.val})); got != c.want {
			t.Errorf("gatewayIdentifyWarnThreshold(%q) = %d, want %d", c.val, got, c.want)
		}
	}
}

// TestMaxVoiceSessions pins the GLYPHOXA_MAX_VOICE_SESSIONS parse (#488): a valid
// positive integer caps concurrent Voice Sessions; blank, non-numeric, zero and
// negative values fall back to the default of 1 (today's single-session behaviour),
// so a fat-fingered env var never uncaps the process nor wedges it at zero.
func TestMaxVoiceSessions(t *testing.T) {
	const def = 1
	cases := []struct {
		val  string
		want int
	}{
		{"", def},
		{"   ", def},
		{"abc", def},
		{"0", def},
		{"-5", def},
		{"1", 1},
		{"2", 2},
		{" 8 ", 8},
	}
	for _, c := range cases {
		if got := maxVoiceSessions(envMap(map[string]string{"GLYPHOXA_MAX_VOICE_SESSIONS": c.val})); got != c.want {
			t.Errorf("maxVoiceSessions(%q) = %d, want %d", c.val, got, c.want)
		}
	}
}

// TestForceLoopback pins the listen host to 127.0.0.1 while preserving the port,
// so a GLYPHOXA_DEV_MODE instance is structurally unreachable from a container
// port-mapping (ADR-0041) regardless of the configured -web-addr.
func TestForceLoopback(t *testing.T) {
	cases := []struct{ in, want string }{
		{":8080", "127.0.0.1:8080"},
		{"0.0.0.0:8080", "127.0.0.1:8080"},
		{"0.0.0.0:0", "127.0.0.1:0"},
		{"[::]:9000", "127.0.0.1:9000"},
		{"example:1234", "127.0.0.1:1234"},
	}
	for _, c := range cases {
		if got := forceLoopback(c.in); got != c.want {
			t.Errorf("forceLoopback(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestSeedDevSession: the dev-mode boot upserts the fixed synthetic operator,
// binds its tenant, and mints a real session — the same row the OAuth callback
// creates — so the injected cookies flow through the existing gate.
func TestSeedDevSession(t *testing.T) {
	store := &fakeOAuthStore{}
	fixed := time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)

	sess, csrf, err := seedDevSession(context.Background(), store, func() time.Time { return fixed })
	if err != nil {
		t.Fatalf("seedDevSession: %v", err)
	}
	if sess == "" || csrf == "" || sess == csrf {
		t.Fatalf("tokens must be non-empty and distinct: session=%q csrf=%q", sess, csrf)
	}
	if store.upsertedDiscordID != storage.DevOperatorDiscordID {
		t.Errorf("upserted discord id = %q, want %q", store.upsertedDiscordID, storage.DevOperatorDiscordID)
	}
	if store.tenantForUser != store.userID {
		t.Errorf("ResolveOperatorTenant called with %v, want the upserted user %v", store.tenantForUser, store.userID)
	}
	if len(store.sessions) != 1 {
		t.Fatalf("created %d sessions, want 1", len(store.sessions))
	}
	got := store.sessions[0]
	if got.Token != sess {
		t.Errorf("session row token = %q, want the returned session token %q", got.Token, sess)
	}
	if got.UserID != store.userID {
		t.Errorf("session row user = %v, want the seeded operator %v", got.UserID, store.userID)
	}
	if want := fixed.Add(devSessionTTL); !got.ExpiresAt.Equal(want) {
		t.Errorf("session expiry = %v, want now+TTL %v", got.ExpiresAt, want)
	}
}

// TestDevAuthMiddleware: every request reaches the inner handler stamped with the
// session cookie AND a CSRF cookie whose value matches the X-CSRF-Token header
// (the double-submit pair), regardless of what the client sent.
func TestDevAuthMiddleware(t *testing.T) {
	var gotSess, gotCSRFCookie, gotCSRFHeader string
	inner := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(auth.SessionCookieName); err == nil {
			gotSess = c.Value
		}
		if c, err := r.Cookie(auth.CSRFCookieName); err == nil {
			gotCSRFCookie = c.Value
		}
		gotCSRFHeader = r.Header.Get("X-CSRF-Token")
	})
	// A cached, still-valid pair (anyTokenAuth accepts it) is injected as-is.
	d := &devSessions{
		store: &fakeOAuthStore{}, authn: anyTokenAuth{}, now: time.Now,
		session: "sess-tok", csrf: "csrf-tok",
	}
	h := devAuthMiddleware(d, slog.New(slog.DiscardHandler), inner)

	// A request carrying a STALE session cookie must be overwritten, not merged.
	req := httptest.NewRequest(http.MethodPost, devURL+"/api/anything", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "stale"})
	h.ServeHTTP(httptest.NewRecorder(), req)

	if gotSess != "sess-tok" {
		t.Errorf("injected session cookie = %q, want %q (stale cookie must be replaced)", gotSess, "sess-tok")
	}
	if gotCSRFCookie != "csrf-tok" {
		t.Errorf("injected csrf cookie = %q, want %q", gotCSRFCookie, "csrf-tok")
	}
	if gotCSRFHeader != gotCSRFCookie {
		t.Errorf("X-CSRF-Token header %q must match the csrf cookie %q (double-submit)", gotCSRFHeader, gotCSRFCookie)
	}
}

// deadTokenAuth rejects every session token, standing in for a session row that
// a Logout deleted or a TTL expired.
type deadTokenAuth struct{}

func (deadTokenAuth) AuthenticateSession(_ context.Context, _ string) (storage.User, error) {
	return storage.User{}, storage.ErrNotFound
}

// TestDevAuthMiddleware_ReseedsDeadSession: when the cached dev session no
// longer authenticates (the SPA's Logout deleted the row, or the 24h TTL
// expired), the middleware re-seeds a fresh session instead of 401ing every
// request until a process restart, and injects the NEW token.
func TestDevAuthMiddleware_ReseedsDeadSession(t *testing.T) {
	store := &fakeOAuthStore{}
	d := &devSessions{
		store: store, authn: deadTokenAuth{}, now: time.Now,
		session: "logged-out-tok", csrf: "old-csrf",
	}
	var gotSess string
	inner := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(auth.SessionCookieName); err == nil {
			gotSess = c.Value
		}
	})
	h := devAuthMiddleware(d, slog.New(slog.DiscardHandler), inner)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, devURL+"/api/anything", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if len(store.sessions) != 1 {
		t.Fatalf("re-seed created %d sessions, want 1", len(store.sessions))
	}
	if gotSess == "logged-out-tok" || gotSess != store.sessions[0].Token {
		t.Errorf("injected session = %q, want the freshly minted %q (not the dead token)", gotSess, store.sessions[0].Token)
	}
}

// TestDevAuthMiddleware_RefusesProxiedRequests: a request carrying reverse-proxy
// evidence is 403'd BEFORE any session is stamped — the loopback bind stops
// container port-mappings, but a same-host proxy still dials 127.0.0.1, and
// auto-authenticating proxied traffic would hand every visitor the operator
// console (ADR-0041).
func TestDevAuthMiddleware_RefusesProxiedRequests(t *testing.T) {
	for _, header := range []string{"X-Forwarded-For", "X-Forwarded-Proto", "Forwarded"} {
		t.Run(header, func(t *testing.T) {
			reached := false
			inner := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { reached = true })
			d := &devSessions{
				store: &fakeOAuthStore{}, authn: anyTokenAuth{}, now: time.Now,
				session: "sess-tok", csrf: "csrf-tok",
			}
			h := devAuthMiddleware(d, slog.New(slog.DiscardHandler), inner)

			req := httptest.NewRequest(http.MethodGet, devURL+"/api/anything", nil)
			req.Header.Set(header, "203.0.113.7")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Errorf("status = %d, want 403 for a request carrying %s", rec.Code, header)
			}
			if reached {
				t.Errorf("inner handler reached despite proxy evidence (%s)", header)
			}
		})
	}
}

// TestEnableDevMode ties the opt-out together: it forces the loopback bind, logs a
// loud insecure-mode Warn, and returns a wrapper that auto-authenticates a
// cookieless request through the REAL auth.RequireSession guard (AC2).
func TestEnableDevMode(t *testing.T) {
	store := &fakeOAuthStore{}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	addr, wrap, err := enableDevMode(context.Background(), store, anyTokenAuth{}, "0.0.0.0:8080", log, time.Now)
	if err != nil {
		t.Fatalf("enableDevMode: %v", err)
	}
	if addr != "127.0.0.1:8080" {
		t.Errorf("dev-mode addr = %q, want the forced loopback bind 127.0.0.1:8080", addr)
	}

	logged := buf.String()
	if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "INSECURE") {
		t.Errorf("dev-mode must log a loud WARN insecure-mode warning; got %q", logged)
	}
	if !strings.Contains(logged, "127.0.0.1:8080") {
		t.Errorf("dev-mode warning should name the loopback bind; got %q", logged)
	}

	// The wrapper auto-authenticates: a request with NO cookies passes the real
	// RequireSession guard and reaches the protected handler.
	reached := false
	protected := auth.RequireSession(anyTokenAuth{id: store.userID}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	wrap(protected).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, devURL+"/api/v1/sessions/x/events", nil))
	if !reached || rec.Code != http.StatusOK {
		t.Errorf("cookieless request was not auto-authenticated: reached=%v code=%d", reached, rec.Code)
	}
}

// listerFunc adapts a func returning bound Discord snowflakes to
// auth.TenantOperatorLister for gate-arming tests. Each snowflake is attributed to a
// fixed synthetic Tenant — the standalone voice node's gate reads the deployment-wide
// IsGM verdict, so the per-Tenant attribution is immaterial here.
type listerFunc func(context.Context) ([]string, error)

var boottestTenant = uuid.MustParse("99999999-9999-9999-9999-999999999999")

func (f listerFunc) ListTenantOperatorBindings(ctx context.Context) ([]storage.TenantOperatorBinding, error) {
	ids, err := f(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]storage.TenantOperatorBinding, 0, len(ids))
	for _, id := range ids {
		out = append(out, storage.TenantOperatorBinding{TenantID: boottestTenant, DiscordUserID: id})
	}
	return out, nil
}

// TestArmVoiceGMGate pins the standalone voice node's Butler GM-gate arming
// (ADR-0055): the fail-open this closes was runVoice leaving cfg.GMSpeaker nil,
// so the armed gate must NEVER be nil, must admit the tenant-bound operator and
// the env-allowlisted snowflake (the union), and must fail closed on strangers,
// empty SpeakerIDs, an empty identity union, and a failed binding load (which
// degrades to the allowlist, never to fail-open). Dev mode admits every speaker.
func TestArmVoiceGMGate(t *testing.T) {
	ctx := context.Background()
	bound := listerFunc(func(context.Context) ([]string, error) { return []string{"111"}, nil })
	env := envMap(map[string]string{"GLYPHOXA_OPERATOR_IDS": "222"})

	gate := armVoiceGMGate(ctx, bound, env, nil)
	if gate == nil {
		t.Fatal("armVoiceGMGate = nil — the fail-open ADR-0055 closes")
	}
	if !gate("111") {
		t.Error("tenant-bound operator denied, want admitted")
	}
	if !gate("222") {
		t.Error("env-allowlisted snowflake denied, want admitted (union)")
	}
	if gate("999") || gate("") {
		t.Error("stranger or empty SpeakerID admitted, want fail-closed")
	}

	// No identity source at all: armed and closed, not nil/fail-open.
	empty := listerFunc(func(context.Context) ([]string, error) { return nil, nil })
	gate = armVoiceGMGate(ctx, empty, envMap(map[string]string{}), nil)
	if gate == nil || gate("111") {
		t.Error("empty-union gate must be armed and deny everyone")
	}

	// A failed binding load degrades to the allowlist alone — never fail-open.
	broken := listerFunc(func(context.Context) ([]string, error) { return nil, errors.New("db down") })
	gate = armVoiceGMGate(ctx, broken, env, nil)
	if !gate("222") {
		t.Error("allowlisted snowflake denied after a failed binding load, want the allowlist fallback")
	}
	if gate("111") {
		t.Error("bound-only snowflake admitted though the binding load failed, want denied")
	}

	// Dev mode admits every speaker (mirrors the web tier's dev auto-auth).
	gate = armVoiceGMGate(ctx, bound, envMap(map[string]string{"GLYPHOXA_DEV_MODE": "1"}), nil)
	for _, id := range []string{"111", "999", ""} {
		if !gate(id) {
			t.Errorf("dev gate(%q) = false, want admit-all", id)
		}
	}
}

// TestEnvDuration pins the claim-plane duration parse (#491): a valid Go duration
// wins; blank, unparsable, zero and negative values fall back to the default —
// a mis-set knob must never wedge the claim loop at zero or flip it negative.
func TestEnvDuration(t *testing.T) {
	const def = 7 * time.Second
	cases := []struct {
		val  string
		want time.Duration
	}{
		{"", def},
		{"   ", def},
		{"nope", def},
		{"0s", def},
		{"-3s", def},
		{"2s", 2 * time.Second},
		{"500ms", 500 * time.Millisecond},
	}
	for _, c := range cases {
		if got := envDuration(envMap(map[string]string{"K": c.val}), "K", def); got != c.want {
			t.Errorf("envDuration(%q) = %v, want %v", c.val, got, c.want)
		}
	}
}

// TestVoiceClaimLoopConfig pins the claim-loop cadence knobs (#491): unset
// yields the 2s/5s/30s defaults, and each env var overrides its field. The
// drain-beat cap (#509 review) is left 0 when unset so NewClaimLoop derives
// 10x Expiry — a fixed boot default would not scale with an overridden Expiry.
func TestVoiceClaimLoopConfig(t *testing.T) {
	def := voiceClaimLoopConfig(envMap(nil))
	if def.Poll != defaultVoiceClaimPoll || def.Heartbeat != defaultVoiceHeartbeatInterval || def.Expiry != defaultVoiceHeartbeatExpiry {
		t.Fatalf("defaults = %+v, want 2s/5s/30s", def)
	}
	if def.DrainBeatCap != 0 {
		t.Fatalf("default DrainBeatCap = %v, want 0 (derived from Expiry in NewClaimLoop)", def.DrainBeatCap)
	}
	got := voiceClaimLoopConfig(envMap(map[string]string{
		"GLYPHOXA_VOICE_CLAIM_POLL":         "1s",
		"GLYPHOXA_VOICE_HEARTBEAT_INTERVAL": "3s",
		"GLYPHOXA_VOICE_HEARTBEAT_EXPIRY":   "20s",
		"GLYPHOXA_VOICE_DRAIN_BEAT_CAP":     "2m",
	}))
	if got.Poll != time.Second || got.Heartbeat != 3*time.Second || got.Expiry != 20*time.Second {
		t.Fatalf("overridden = %+v, want 1s/3s/20s", got)
	}
	if got.DrainBeatCap != 2*time.Minute {
		t.Fatalf("overridden DrainBeatCap = %v, want 2m", got.DrainBeatCap)
	}
}

// TestEnvDurationOff pins the Idle Close disable switch (ADR-0061). envDuration's
// contract — blank/unparsable/zero/negative all take the default — is right for a
// cadence but wrong for a protection an operator may genuinely want off, so the
// off switch is a word nobody types by accident. A typo must still take the
// default: silently disabling a resource protection because someone wrote "15"
// instead of "15m" is the exact failure this feature exists to prevent.
func TestEnvDurationOff(t *testing.T) {
	const def = 15 * time.Minute
	for _, c := range []struct {
		val  string
		want time.Duration
	}{
		{"", def},
		{"   ", def},
		{"nope", def},
		{"15", def}, // a duration without a unit is a typo, not a disable
		{"0s", def},
		{"0", def},
		{"-3s", def},
		{"off", 0},
		{"OFF", 0},
		{"  Off  ", 0},
		{"20m", 20 * time.Minute},
	} {
		if got := envDurationOff(envMap(map[string]string{"K": c.val}), "K", def); got != c.want {
			t.Errorf("envDurationOff(%q) = %v, want %v", c.val, got, c.want)
		}
	}
}

// TestEnvCeiling pins the integer-ceiling parse (ADR-0061): unlike a duration, an
// explicit 0 IS honoured here — it is how the two process ceilings are switched
// off, and it is their default — while a blank, unparsable or negative value
// falls back. Same convention as GLYPHOXA_STT_STREAM_MAX_LANES.
func TestEnvCeiling(t *testing.T) {
	const def = 200
	for _, c := range []struct {
		val  string
		want int
	}{
		{"", def},
		{"  ", def},
		{"nope", def},
		{"-1", def},
		{"0", 0}, // explicitly disabled
		{"1", 1},
		{"5000", 5000},
	} {
		if got := envCeiling(envMap(map[string]string{"K": c.val}), "K", def); got != c.want {
			t.Errorf("envCeiling(%q) = %d, want %d", c.val, got, c.want)
		}
	}
}

// TestMibToBytes pins the clamp on the MiB→bytes conversion (ADR-0061). Without
// it a fat-fingered value — a byte count pasted into a MiB field, say — shifts
// past 64 bits and WRAPS to a tiny ceiling, which would flip an off-by-default
// load-shedding valve into the most aggressive setting there is: the instance
// would shed its quietest Voice Session on every single sweep. That is the exact
// inverse of the rule the rest of this file follows, so it gets its own test.
func TestMibToBytes(t *testing.T) {
	for _, c := range []struct {
		mib  int
		want uint64
	}{
		{0, 0},
		{-1, 0},
		{1, 1 << 20},
		{1536, 1536 << 20},
		{maxCeilingMiB, maxCeilingMiB << 20},
		{maxCeilingMiB + 1, maxCeilingMiB << 20},
		{1 << 44, maxCeilingMiB << 20}, // the wrap case
		{17592186044417, uint64(maxCeilingMiB) << 20}, // a pasted byte count
	} {
		got := mibToBytes(c.mib)
		if got != c.want {
			t.Errorf("mibToBytes(%d) = %d, want %d", c.mib, got, c.want)
		}
		// The property that actually matters: a bigger input can never yield a
		// SMALLER — i.e. more aggressive — ceiling.
		if c.mib > 0 && got == 0 {
			t.Errorf("mibToBytes(%d) = 0, which reads as 'disabled' for a positive ceiling", c.mib)
		}
	}
}

// TestVoiceIdleClosePolicy pins the Idle Close policy a stock deployment gets and
// each knob's override (ADR-0061).
//
// The defaults are the contract: the idle window and the churn ceiling are ON, so
// the day-long unattended session that motivated this feature cannot recur in a
// deployment that configures nothing; the two PROCESS ceilings are OFF, because
// they shed a session for pressure the process as a whole is under and a guessed
// default would evict sessions nobody asked it to.
func TestVoiceIdleClosePolicy(t *testing.T) {
	def := voiceIdleClosePolicy(envMap(nil))
	if def.Window != defaultVoiceIdleCloseWindow {
		t.Errorf("default Window = %v, want %v", def.Window, defaultVoiceIdleCloseWindow)
	}
	if def.Sweep != defaultVoiceIdleCloseSweep {
		t.Errorf("default Sweep = %v, want %v", def.Sweep, defaultVoiceIdleCloseSweep)
	}
	if def.MaxCycles != defaultVoiceMaxConnectCycles {
		t.Errorf("default MaxCycles = %d, want %d", def.MaxCycles, defaultVoiceMaxConnectCycles)
	}
	if def.HeapCeiling != 0 || def.GoroutineCeiling != 0 {
		t.Errorf("default ceilings = %d bytes / %d goroutines, want 0/0: a process ceiling sheds a session for process-wide pressure, so it must be opt-in",
			def.HeapCeiling, def.GoroutineCeiling)
	}
	if !def.Enabled() {
		t.Error("the default policy arms no check: a stock deployment would be exactly as exposed as the one that leaked")
	}

	got := voiceIdleClosePolicy(envMap(map[string]string{
		"GLYPHOXA_VOICE_IDLE_CLOSE_WINDOW":  "30m",
		"GLYPHOXA_VOICE_IDLE_CLOSE_SWEEP":   "10s",
		"GLYPHOXA_VOICE_MAX_CONNECT_CYCLES": "50",
		"GLYPHOXA_VOICE_HEAP_CEILING_MIB":   "1536",
		"GLYPHOXA_VOICE_GOROUTINE_CEILING":  "8000",
	}))
	want := idleclose.Policy{
		Window:           30 * time.Minute,
		Sweep:            10 * time.Second,
		MaxCycles:        50,
		HeapCeiling:      1536 << 20,
		GoroutineCeiling: 8000,
	}
	if got != want {
		t.Errorf("overridden policy = %+v, want %+v", got, want)
	}

	// Every check off is a legal, reachable state — and the only way to reach it.
	off := voiceIdleClosePolicy(envMap(map[string]string{
		"GLYPHOXA_VOICE_IDLE_CLOSE_WINDOW":  "off",
		"GLYPHOXA_VOICE_MAX_CONNECT_CYCLES": "0",
	}))
	if off.Enabled() {
		t.Errorf("policy with the window off and no cycle ceiling still arms a check: %+v", off)
	}
}

// TestNewVoiceInstanceID pins the instance-id shape (#491): hostname + "-" +
// 8 hex, distinct per call (the uuid suffix), never empty.
func TestNewVoiceInstanceID(t *testing.T) {
	a, b := newVoiceInstanceID(), newVoiceInstanceID()
	if a == "" || b == "" {
		t.Fatal("instance id is empty")
	}
	if a == b {
		t.Fatalf("instance ids not distinct: %q == %q", a, b)
	}
	var host, suffix string
	if i := strings.LastIndex(a, "-"); i >= 0 {
		host = a[:i]
		suffix = a[i+1:]
	}
	if host == "" || len(suffix) != 8 {
		t.Fatalf("instance id %q is not <host>-<8hex>", a)
	}
}

// TestWarnClaimCadence pins the headroom guard (#491 item 9): healthy defaults
// stay quiet; expiry at/below the heartbeat interval, or under 10s headroom, warns.
func TestWarnClaimCadence(t *testing.T) {
	countWarns := func(cfg session.ClaimLoopConfig) int {
		h := &countingHandler{}
		warnClaimCadence(cfg, slog.New(h))
		return h.warns
	}
	if n := countWarns(session.ClaimLoopConfig{Poll: 2 * time.Second, Heartbeat: 5 * time.Second, Expiry: 30 * time.Second}); n != 0 {
		t.Errorf("healthy defaults warned %d times, want 0", n)
	}
	if n := countWarns(session.ClaimLoopConfig{Heartbeat: 5 * time.Second, Expiry: 3 * time.Second}); n != 1 {
		t.Errorf("expiry below interval warned %d times, want 1", n)
	}
	if n := countWarns(session.ClaimLoopConfig{Heartbeat: 5 * time.Second, Expiry: 12 * time.Second}); n != 1 {
		t.Errorf("thin headroom warned %d times, want 1", n)
	}
}

// TestWarnElectorCadence pins the presence-owner headroom guard (#492): healthy
// defaults (5s/15s) stay quiet; interval at/above expiry warns (flap), and expiry
// under two intervals warns (a single missed renew self-demotes).
func TestWarnElectorCadence(t *testing.T) {
	countWarns := func(cfg presence.OwnerElectorConfig) int {
		h := &countingHandler{}
		warnElectorCadence(cfg, slog.New(h))
		return h.warns
	}
	if n := countWarns(presence.OwnerElectorConfig{Interval: 5 * time.Second, Expiry: 15 * time.Second}); n != 0 {
		t.Errorf("healthy defaults warned %d times, want 0", n)
	}
	if n := countWarns(presence.OwnerElectorConfig{Interval: 15 * time.Second, Expiry: 15 * time.Second}); n != 1 {
		t.Errorf("interval >= expiry warned %d times, want 1", n)
	}
	if n := countWarns(presence.OwnerElectorConfig{Interval: 5 * time.Second, Expiry: 8 * time.Second}); n != 1 {
		t.Errorf("thin headroom (expiry < 2*interval) warned %d times, want 1", n)
	}
}

// countingHandler is a minimal slog.Handler that counts WARN records.
type countingHandler struct{ warns int }

func (h *countingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *countingHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelWarn {
		h.warns++
	}
	return nil
}
func (h *countingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *countingHandler) WithGroup(string) slog.Handler      { return h }

// fakeMixedGuardStore scripts the two mixed-deployment signals (#483 M3).
type fakeMixedGuardStore struct {
	liveIntent bool
	owner      bool
	err        error
}

func (f fakeMixedGuardStore) AnyLiveVoiceSessionIntent(context.Context) (bool, error) {
	return f.liveIntent, f.err
}
func (f fakeMixedGuardStore) HasPresenceOwner(context.Context) (bool, error) {
	return f.owner, f.err
}

// TestGuardAllModeMixedDeployment covers #483 M3: -mode all boot must refuse a
// database a claim-plane deployment is driving (a live intent OR a
// presence_owner row) — the prohibition was doc-only, so an operator pointing
// -mode all at the fleet's DB silently closed live workers' sessions on boot.
// A clean DB (or one with only terminal intent history) boots.
func TestGuardAllModeMixedDeployment(t *testing.T) {
	ctx := context.Background()

	if err := guardAllModeMixedDeployment(ctx, fakeMixedGuardStore{}); err != nil {
		t.Fatalf("clean DB refused: %v", err)
	}
	if err := guardAllModeMixedDeployment(ctx, fakeMixedGuardStore{liveIntent: true}); err == nil ||
		!strings.Contains(err.Error(), "voice_session_intents") {
		t.Fatalf("live intent err = %v, want a refusal naming voice_session_intents", err)
	}
	if err := guardAllModeMixedDeployment(ctx, fakeMixedGuardStore{owner: true}); err == nil ||
		!strings.Contains(err.Error(), "presence_owner") {
		t.Fatalf("presence owner err = %v, want a refusal naming presence_owner", err)
	}
	// A broken read fails the boot loudly, never silently proceeds.
	if err := guardAllModeMixedDeployment(ctx, fakeMixedGuardStore{err: errors.New("db down")}); err == nil {
		t.Fatal("guard swallowed a read error")
	}
}

// TestNewImageFactory_NoKeyIsTheSharedSentinel is the test the #541 review showed
// was missing.
//
// The factory is shared by Highlight enrichment and generated Maps, and each
// consumer branches on "no key configured" to give an actionable message. Both
// branches were unit-tested by INJECTING each consumer's own sentinel through a
// fake factory — so both passed while the production factory returned a third,
// unequal value and neither actionable branch was reachable at all.
//
// This asserts the real factory's real return value against both consumers'
// errors.Is checks, which is the only place the mismatch could show.
func TestNewImageFactory_NoKeyIsTheSharedSentinel(t *testing.T) {
	t.Setenv(imagegen.APIKeyEnv, "")
	factory := newImageFactory(noProviderConfig{}, nil, nil)

	_, _, err := factory(context.Background(), uuid.New())
	if !errors.Is(err, highlight.ErrImageNotConfigured) {
		t.Errorf("Highlight's no-key branch is unreachable: err = %v", err)
	}
	if !errors.Is(err, mapgen.ErrNotConfigured) {
		t.Errorf("the map generator's no-key branch is unreachable: err = %v", err)
	}
}

// noProviderConfig is a tenant with no saved image key.
type noProviderConfig struct{}

func (noProviderConfig) GetProviderConfigByComponent(context.Context, uuid.UUID, storage.Component) (storage.ProviderConfig, error) {
	return storage.ProviderConfig{}, storage.ErrNotFound
}

// TestVoiceMediaStallWindow pins the media watchdog knob's translation (#633,
// ADR-0064) onto wirenpc.Config.MediaStallWindow's contract: a positive
// duration arms the verdict, "off" disables it (negative), and a blank or
// unparsable value takes the 45s default — a typo must never switch the
// protection off.
func TestVoiceMediaStallWindow(t *testing.T) {
	for _, c := range []struct {
		val  string
		want time.Duration
	}{
		{"", defaultVoiceMediaStallWindow},
		{"garbage", defaultVoiceMediaStallWindow},
		{"45", defaultVoiceMediaStallWindow}, // unitless = typo, not a disable
		{"0s", defaultVoiceMediaStallWindow},
		{"-10s", defaultVoiceMediaStallWindow},
		{"off", -1},
		{"OFF", -1},
		{"30s", 30 * time.Second},
		{"2m", 2 * time.Minute},
	} {
		if got := voiceMediaStallWindow(envMap(map[string]string{"GLYPHOXA_VOICE_MEDIA_STALL_WINDOW": c.val})); got != c.want {
			t.Errorf("voiceMediaStallWindow(%q) = %v, want %v", c.val, got, c.want)
		}
	}
}

// TestSTTKeyterms: biasing the recognizer towards the names at the table is the
// default (#701). GLYPHOXA_STT_KEYTERMS is the off-switch, parsed like
// GLYPHOXA_STT_STREAMING: only an explicit falsy value turns it off.
func TestSTTKeyterms(t *testing.T) {
	cases := []struct {
		val  string
		want bool
	}{
		{"", true}, {"   ", true}, {"1", true}, {"true", true}, {"yes", true}, {"banana", true},
		{"0", false}, {"false", false}, {"False", false}, {"OFF", false}, {" no ", false},
	}
	for _, c := range cases {
		if got := sttKeyterms(envMap(map[string]string{"GLYPHOXA_STT_KEYTERMS": c.val})); got != c.want {
			t.Errorf("sttKeyterms(%q) = %v, want %v", c.val, got, c.want)
		}
	}
}

// TestTableTalkEnv_OffSwitchSpellings: Table Talk (#696) is ON by default.
// GLYPHOXA_TABLE_TALK is the no-deploy rollback, parsed like
// GLYPHOXA_STT_KEYTERMS: only an explicit falsy value turns it off.
func TestTableTalkEnv_OffSwitchSpellings(t *testing.T) {
	cases := []struct {
		val  string
		want bool
	}{
		{"", true}, {"   ", true}, {"1", true}, {"true", true}, {"on", true}, {"banana", true},
		{"0", false}, {"false", false}, {"False", false}, {"OFF", false}, {" no ", false},
	}
	for _, c := range cases {
		if got := tableTalk(envMap(map[string]string{"GLYPHOXA_TABLE_TALK": c.val})); got != c.want {
			t.Errorf("tableTalk(%q) = %v, want %v", c.val, got, c.want)
		}
	}
}

// TestReplyCompleteMark: ending a proposal Turn on the model's reply_complete
// mark (#687) is OPT-IN: the live bench of 2026-12-03 saw no double answer to
// remove on the prod voice model, so only an explicit truthy
// GLYPHOXA_REPLY_COMPLETE_MARK ("1"/"true"/"yes"/"on", any case, trimmed)
// turns it on, parsed like GLYPHOXA_STT_LANGUAGE_HINT.
func TestReplyCompleteMark(t *testing.T) {
	cases := []struct {
		val  string
		want bool
	}{
		{"", false}, {"   ", false}, {"0", false}, {"false", false}, {"off", false}, {"banana", false},
		{"1", true}, {"true", true}, {"TRUE", true}, {" yes ", true}, {"on", true},
	}
	for _, c := range cases {
		if got := replyCompleteMark(envMap(map[string]string{"GLYPHOXA_REPLY_COMPLETE_MARK": c.val})); got != c.want {
			t.Errorf("replyCompleteMark(%q) = %v, want %v", c.val, got, c.want)
		}
	}
}

// TestTTSTransport pins the GLYPHOXA_TTS_TRANSPORT parse (#702): unset or "http"
// keeps the HTTP synthesis path, "ws" opts into the pooled Text-to-Dialogue
// websocket, and a typo keeps HTTP while reporting itself.
func TestTTSTransport(t *testing.T) {
	cases := []struct {
		val     string
		want    ttseleven.Transport
		wantErr bool
	}{
		{"", ttseleven.TransportHTTP, false},
		{"http", ttseleven.TransportHTTP, false},
		{" WS ", ttseleven.TransportWS, false},
		{"ws", ttseleven.TransportWS, false},
		{"websocket", ttseleven.TransportHTTP, true},
	}
	for _, c := range cases {
		got, err := ttsTransport(envMap(map[string]string{"GLYPHOXA_TTS_TRANSPORT": c.val}))
		if got != c.want || (err != nil) != c.wantErr {
			t.Errorf("ttsTransport(%q) = %q, %v; want %q, error=%v", c.val, got, err, c.want, c.wantErr)
		}
	}
}

// TestSTTLanguageHint: pinning the recognizer to the Campaign Language is OPT-IN
// (#701) — a table may mix languages, so only an explicit truthy value
// ("1"/"true"/"yes"/"on", any case, trimmed) turns it on.
func TestSTTLanguageHint(t *testing.T) {
	cases := []struct {
		val  string
		want bool
	}{
		{"", false}, {"   ", false}, {"0", false}, {"false", false}, {"off", false}, {"banana", false},
		{"1", true}, {"true", true}, {"TRUE", true}, {" yes ", true}, {"on", true},
	}
	for _, c := range cases {
		if got := sttLanguageHint(envMap(map[string]string{"GLYPHOXA_STT_LANGUAGE_HINT": c.val})); got != c.want {
			t.Errorf("sttLanguageHint(%q) = %v, want %v", c.val, got, c.want)
		}
	}
}

// TestApplyVoiceEnv pins the hop from the environment onto the session Config
// the voice loop is started with (#701, #702): the parsed value has to LAND on
// the wirenpc.Config every Voice Session is copied from. A parser nobody assigns
// leaves the Config's zero value in charge — streaming and keyterms off in
// production, with every parser test green.
func TestApplyVoiceEnv(t *testing.T) {
	var cfg wirenpc.Config
	applyVoiceEnv(&cfg, envMap(map[string]string{"GLYPHOXA_TTS_TRANSPORT": "ws", "GLYPHOXA_STT_STREAMING": "0"}), slog.New(slog.DiscardHandler))
	if cfg.TTSTransport != ttseleven.TransportWS || cfg.STTStreaming {
		t.Errorf("Config = {TTSTransport: %q, STTStreaming: %v}, want ws and batch STT", cfg.TTSTransport, cfg.STTStreaming)
	}

	var buf bytes.Buffer
	cfg = wirenpc.Config{}
	applyVoiceEnv(&cfg, envMap(map[string]string{"GLYPHOXA_TTS_TRANSPORT": "websocket"}), slog.New(slog.NewTextHandler(&buf, nil)))
	if cfg.TTSTransport == ttseleven.TransportWS || !cfg.STTStreaming {
		t.Errorf("Config = {TTSTransport: %q, STTStreaming: %v}, want HTTP synthesis and streaming STT by default", cfg.TTSTransport, cfg.STTStreaming)
	}
	if !strings.Contains(buf.String(), "GLYPHOXA_TTS_TRANSPORT") {
		t.Errorf("log = %q, want a warning naming the ignored variable", buf.String())
	}

	// The three STT switches (#701): an unset environment is streaming on,
	// keyterms on, language hint off ...
	var defaults wirenpc.Config
	applyVoiceEnv(&defaults, envMap(nil), slog.New(slog.DiscardHandler))
	if !defaults.STTStreaming || !defaults.STTKeyterms || defaults.STTLanguageHint {
		t.Errorf("unset env: streaming=%v keyterms=%v languageHint=%v, want on, on, off",
			defaults.STTStreaming, defaults.STTKeyterms, defaults.STTLanguageHint)
	}
	if !defaults.TableTalk {
		t.Error("unset env: TableTalk = false, want on by default (#696)")
	}
	if defaults.ReplyCompleteMark {
		t.Error("unset env: ReplyCompleteMark = true, want off by default (#687, opt-in)")
	}

	// ... and each one flips when its variable says so.
	flipped := wirenpc.Config{STTStreaming: true, STTKeyterms: true, TableTalk: true}
	applyVoiceEnv(&flipped, envMap(map[string]string{
		"GLYPHOXA_REPLY_COMPLETE_MARK": "1",
		"GLYPHOXA_TABLE_TALK":          "off",
		"GLYPHOXA_STT_STREAMING":       "0",
		"GLYPHOXA_STT_KEYTERMS":        "0",
		"GLYPHOXA_STT_LANGUAGE_HINT":   "1",
	}), slog.New(slog.DiscardHandler))
	if flipped.STTStreaming || flipped.STTKeyterms || !flipped.STTLanguageHint {
		t.Errorf("all three set: streaming=%v keyterms=%v languageHint=%v, want off, off, on",
			flipped.STTStreaming, flipped.STTKeyterms, flipped.STTLanguageHint)
	}
	if flipped.TableTalk {
		t.Error("GLYPHOXA_TABLE_TALK=off: TableTalk = true, want off")
	}
	if !flipped.ReplyCompleteMark {
		t.Error("GLYPHOXA_REPLY_COMPLETE_MARK=1: ReplyCompleteMark = false, want on")
	}
}

// TestApplyLLMDefault pins the same hop for the deployment-default LLM (#712
// item 4): the parsed default has to LAND on the wirenpc.Config every Voice
// Session is copied from. Without the assignment the parser tests stay green
// and every Voice Session of a row-less Tenant runs Groq.
func TestApplyLLMDefault(t *testing.T) {
	discard := slog.New(slog.DiscardHandler)

	var cfg wirenpc.Config
	if err := applyLLMDefault(&cfg, envMap(map[string]string{
		llmbuild.EnvDefaultProvider: "anthropic",
		llmbuild.EnvDefaultModel:    "claude-haiku-4-5",
		"ANTHROPIC_API_KEY":         "x",
	}), discard); err != nil {
		t.Fatalf("anthropic default: %v", err)
	}
	if p, m := cfg.LLMDefault.Select(nil); p != "anthropic" || m != "claude-haiku-4-5" {
		t.Errorf("Config.LLMDefault resolves to (%q, %q), want (anthropic, claude-haiku-4-5)", p, m)
	}

	// An unset environment is the code default.
	cfg = wirenpc.Config{}
	if err := applyLLMDefault(&cfg, envMap(nil), discard); err != nil {
		t.Fatalf("unset envs: %v", err)
	}
	wantP, wantM := llmbuild.DeploymentDefault{}.Select(nil)
	if p, m := cfg.LLMDefault.Select(nil); p != wantP || m != wantM {
		t.Errorf("unset envs: Config.LLMDefault resolves to (%q, %q), want the code default (%q, %q)", p, m, wantP, wantM)
	}

	// A bad value is the boot's to report, and leaves the Config alone.
	cfg = wirenpc.Config{}
	err := applyLLMDefault(&cfg, envMap(map[string]string{llmbuild.EnvDefaultProvider: "openai"}), discard)
	if err == nil || !strings.Contains(err.Error(), llmbuild.EnvDefaultProvider) {
		t.Errorf("applyLLMDefault(openai) = %v, want an error naming %s", err, llmbuild.EnvDefaultProvider)
	}
	if cfg.LLMDefault != (llmbuild.DeploymentDefault{}) {
		t.Errorf("Config.LLMDefault = %+v after a rejected value, want it untouched", cfg.LLMDefault)
	}
}

// TestDeploymentLLMDefault pins the boot read of the deployment-default LLM
// (#702): unset is the code default, a named provider is validated, and a bad
// value stops the boot with a message naming the variable to fix.
func TestDeploymentLLMDefault(t *testing.T) {
	discard := slog.New(slog.DiscardHandler)

	d, err := deploymentLLMDefault(envMap(nil), discard)
	if err != nil {
		t.Fatalf("unset envs: %v", err)
	}
	if p, m := d.Select(nil); p != "gemini" || m != "gemini-3.5-flash-lite" {
		t.Errorf("unset envs resolve to (%q, %q), want (gemini, gemini-3.5-flash-lite)", p, m)
	}

	d, err = deploymentLLMDefault(envMap(map[string]string{
		"GLYPHOXA_LLM_DEFAULT_PROVIDER": "anthropic",
		"GLYPHOXA_LLM_DEFAULT_MODEL":    "claude-haiku-4-5",
		"ANTHROPIC_API_KEY":             "k",
	}), discard)
	if err != nil {
		t.Fatalf("anthropic default: %v", err)
	}
	if p, m := d.Select(nil); p != "anthropic" || m != "claude-haiku-4-5" {
		t.Errorf("resolved (%q, %q), want (anthropic, claude-haiku-4-5)", p, m)
	}

	for _, bad := range []map[string]string{
		{"GLYPHOXA_LLM_DEFAULT_PROVIDER": "openai"},
		{"GLYPHOXA_LLM_DEFAULT_PROVIDER": "anthropic"}, // no ANTHROPIC_API_KEY
	} {
		if _, err := deploymentLLMDefault(envMap(bad), discard); err == nil || !strings.Contains(err.Error(), "GLYPHOXA_LLM_DEFAULT_PROVIDER") {
			t.Errorf("deploymentLLMDefault(%v) = %v, want an error naming GLYPHOXA_LLM_DEFAULT_PROVIDER", bad, err)
		}
	}
}

// An unpriced default model is charged at the conservative fallback rate, which
// drains a trial allowance in a handful of turns: the boot says so, loudly.
func TestDeploymentLLMDefault_WarnsOnUnpricedModel(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	if _, err := deploymentLLMDefault(envMap(map[string]string{
		"GLYPHOXA_LLM_DEFAULT_PROVIDER": "anthropic",
		"GLYPHOXA_LLM_DEFAULT_MODEL":    "claude-nonexistent-9",
		"ANTHROPIC_API_KEY":             "k",
	}), log); err != nil {
		t.Fatalf("an unpriced model must not stop the boot: %v", err)
	}
	if !strings.Contains(buf.String(), "claude-nonexistent-9") || !strings.Contains(buf.String(), "no price") {
		t.Errorf("log = %q, want a warning naming the unpriced model", buf.String())
	}

	buf.Reset()
	if _, err := deploymentLLMDefault(envMap(map[string]string{
		"GLYPHOXA_LLM_DEFAULT_PROVIDER": "anthropic",
		"GLYPHOXA_LLM_DEFAULT_MODEL":    "claude-haiku-4-5",
		"ANTHROPIC_API_KEY":             "k",
	}), log); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "no price") {
		t.Errorf("priced model warned: %q", buf.String())
	}
}

// TestAccessPolicies pins the operator-standing rule each process hands its
// store (ADR-0065). Web: only an allowlist deployment requires a Tenant's
// operator to be admitted, and dev mode preempts the Admission Mode. Worker:
// no Admission Mode at all — it always asks the store to read the recorded
// posture and Platform Admin list live.
func TestAccessPolicies(t *testing.T) {
	t.Parallel()
	allow := auth.ParseOperatorAllowlist("111,222")
	for _, tc := range []struct {
		name      string
		dev       bool
		admission auth.AdmissionMode
		wantNeed  bool
	}{
		{"allowlist", false, auth.AdmissionAllowlist, true},
		{"open", false, auth.AdmissionOpen, false},
		{"dev mode preempts the admission mode", true, auth.AdmissionAllowlist, false},
		// An unknown posture is treated as allowlist: it fails closed.
		{"unset mode", false, auth.AdmissionMode(""), true},
	} {
		got := webAccessPolicy(tc.dev, tc.admission, allow)
		if got.OperatorsNeedGrant != tc.wantNeed || got.RecordedAdmins {
			t.Errorf("web, %s: policy = %+v, want OperatorsNeedGrant=%v and no recorded state", tc.name, got, tc.wantNeed)
		}
		if !slices.Equal(got.PlatformAdmins, []string{"111", "222"}) {
			t.Errorf("web, %s: PlatformAdmins = %v, want the env list", tc.name, got.PlatformAdmins)
		}
	}
	for _, dev := range []bool{false, true} {
		got := workerAccessPolicy(dev, allow)
		if got.OperatorsNeedGrant == dev || !got.RecordedAdmins || !slices.Equal(got.PlatformAdmins, []string{"111", "222"}) {
			t.Errorf("worker, dev=%v: policy = %+v, want OperatorsNeedGrant=%v, RecordedAdmins and the env list", dev, got, !dev)
		}
	}
}

// TestPlatformSpendCeilingFromEnv pins GLYPHOXA_PLATFORM_SPEND_CEILING_USD
// (#685): open mode defaults to $50, an explicit 0 switches it off, a bad
// value keeps the default, and allowlist mode has no ceiling at all.
func TestPlatformSpendCeilingFromEnv(t *testing.T) {
	t.Parallel()
	st := &storage.Store{}
	cases := []struct {
		name      string
		admission auth.AdmissionMode
		val       string
		want      float64 // 0 = no ceiling
	}{
		{"open, unset", auth.AdmissionOpen, "", 50},
		{"open, explicit", auth.AdmissionOpen, "120.5", 120.5},
		{"open, zero switches it off", auth.AdmissionOpen, "0", 0},
		{"open, garbage keeps the default", auth.AdmissionOpen, "lots", 50},
		{"open, negative keeps the default", auth.AdmissionOpen, "-3", 50},
		{"allowlist ignores it", auth.AdmissionAllowlist, "120", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := platformSpendCeiling(c.admission, envMap(map[string]string{"GLYPHOXA_PLATFORM_SPEND_CEILING_USD": c.val}), st, nil)
			switch {
			case c.want == 0 && got != nil:
				t.Fatalf("ceiling = %+v, want none", got)
			case c.want != 0 && (got == nil || got.USD != c.want || got.Reader != spend.CeilingReader(st)):
				t.Fatalf("ceiling = %+v, want $%v over the store", got, c.want)
			}
		})
	}
}

// The off-session seam and every other reader of the allowance share ONE
// ceiling (#685): its 10 s cache is one per process, and the seam refuses a
// platform-key Tenant once the deployment-wide month sum reaches it.
func TestOffSessionMetering_SharesOneCeiling(t *testing.T) {
	t.Parallel()
	five := 5.0
	st := &offSessionFake{included: &five, platformUSD: 50}
	seam := newOffSessionMeteringEnv(auth.AdmissionOpen, st, envMap(nil), nil)
	pa, ok := seam.Allowance().(spend.PlanAllowance)
	if !ok || pa.Ceiling == nil || pa.Ceiling.USD != 50 {
		t.Fatalf("seam allowance = %#v, want PlanAllowance with the $50 default ceiling", seam.Allowance())
	}
	_, err := seam.Begin(context.Background(), uuid.New(), nil)
	if !errors.Is(err, spend.ErrPlatformCeiling) {
		t.Fatalf("Begin at the ceiling = %v, want spend.ErrPlatformCeiling", err)
	}
	if newOffSessionMeteringEnv(auth.AdmissionAllowlist, st, envMap(nil), nil).Allowance() != nil {
		t.Error("allowlist mode: the seam must carry no allowance gate")
	}
}

// Every job handler runs under billing.Background (#685): a job is exempt from
// the per-Tenant in-flight cap that interactive requests fill.
func TestBackgroundJobs_MarksHandlerContext(t *testing.T) {
	t.Parallel()
	seam := billingtest.Gated(&billingtest.Usage{})
	tenant := uuid.New()
	billingtest.HoldSlots(t, seam, tenant, 3)

	got := recordingRegistrar{}
	backgroundJobs{got}.Register("k", func(ctx context.Context, _ json.RawMessage) error {
		call, err := seam.Begin(ctx, tenant, nil)
		if err != nil {
			return err
		}
		return call.Close(ctx)
	})
	if err := got["k"](context.Background(), nil); err != nil {
		t.Fatalf("job handler = %v, want it exempt from the in-flight cap", err)
	}
}

// beginOnDelete is a blob store whose Delete opens a paid call on the ctx the
// handler hands it: a probe for what a real job handler's paid call meets.
type beginOnDelete struct {
	blob.Store
	seam   *billing.OffSession
	tenant uuid.UUID
}

func (b beginOnDelete) Delete(ctx context.Context, _ string) error {
	call, err := b.seam.Begin(ctx, b.tenant, nil)
	if err != nil {
		return err
	}
	return call.Close(ctx)
}

// The production registration marks every handler Background, not just the
// wrapper type: a job registered by registerWebJobHandlers still gets a paid
// call while the Tenant's interactive slots are all held.
func TestWebJobHandlers_RunUnderBackground(t *testing.T) {
	t.Parallel()
	seam := billingtest.Gated(&billingtest.Usage{})
	tenant := uuid.New()
	billingtest.HoldSlots(t, seam, tenant, 3)
	store := storage.New(nil)
	log := slog.New(slog.DiscardHandler)
	metrics := observe.NewPrometheusRecorder()
	assistEngine := newAssistEngine(store, nil, seam, metrics, log, nil, llmbuild.DeploymentDefault{})

	got := recordingRegistrar{}
	registerWebJobHandlers(got, store, beginOnDelete{seam: seam, tenant: tenant}, nil, nil, seam, metrics, assistEngine, log)
	payload, _ := json.Marshal(map[string][]string{"clip_keys": {"k"}})
	if err := got[highlight.JobKindSweepCampaignClips](context.Background(), payload); err != nil {
		t.Fatalf("job handler = %v, want it exempt from the in-flight cap", err)
	}
}

type staticProviderConfig struct {
	cfg storage.ProviderConfig
	err error
}

func (s staticProviderConfig) GetProviderConfigByComponent(context.Context, uuid.UUID, storage.Component) (storage.ProviderConfig, error) {
	return s.cfg, s.err
}

type staticKeyEntitlement struct{ allowed bool }

func (e staticKeyEntitlement) PlatformKeyAllowed(context.Context, uuid.UUID) (bool, error) {
	return e.allowed, nil
}

// TestNewSoundFactory_PlatformAndBYOKResolution pins the ADR-0004 amendment:
// an entitled Tenant without a saved tts row (or with a keyless "env" row)
// rides ELEVENLABS_API_KEY, an unentitled BYOK Tenant is refused with
// ErrNoPlatformKeyEntitlement, a non-ElevenLabs tts provider is not configured,
// and a saved ElevenLabs BYOK key works regardless of platform entitlement.
func TestNewSoundFactory_PlatformAndBYOKResolution(t *testing.T) {
	tenantID := uuid.New()

	t.Run("no tts row with platform entitlement uses env key", func(t *testing.T) {
		t.Setenv(soundelevenlabs.APIKeyEnv, "el-platform-key")
		factory := newSoundFactory(noProviderConfig{}, nil, staticKeyEntitlement{allowed: true})
		gen, err := factory(context.Background(), tenantID)
		if err != nil {
			t.Fatalf("factory error = %v, want nil", err)
		}
		if gen == nil {
			t.Fatal("factory returned nil generator")
		}
	})

	t.Run("keyless env placeholder tts row with platform entitlement uses env key", func(t *testing.T) {
		t.Setenv(soundelevenlabs.APIKeyEnv, "el-platform-key")
		store := staticProviderConfig{cfg: storage.ProviderConfig{
			Component:        storage.ComponentTTS,
			Provider:         soundelevenlabs.ProviderID,
			CredentialsLast4: llmbuild.EnvPlaceholderLast4,
		}}
		factory := newSoundFactory(store, nil, staticKeyEntitlement{allowed: true})
		if _, err := factory(context.Background(), tenantID); err != nil {
			t.Fatalf("factory error = %v, want nil", err)
		}
	})

	t.Run("no tts row without platform entitlement returns ErrNoPlatformKeyEntitlement", func(t *testing.T) {
		t.Setenv(soundelevenlabs.APIKeyEnv, "el-platform-key")
		factory := newSoundFactory(noProviderConfig{}, nil, staticKeyEntitlement{allowed: false})
		_, err := factory(context.Background(), tenantID)
		if !errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement) {
			t.Fatalf("factory error = %v, want ErrNoPlatformKeyEntitlement", err)
		}
	})

	t.Run("no tts row and no env key returns ErrSoundNotConfigured", func(t *testing.T) {
		t.Setenv(soundelevenlabs.APIKeyEnv, "")
		factory := newSoundFactory(noProviderConfig{}, nil, staticKeyEntitlement{allowed: true})
		_, err := factory(context.Background(), tenantID)
		if !errors.Is(err, highlight.ErrSoundNotConfigured) {
			t.Fatalf("factory error = %v, want ErrSoundNotConfigured", err)
		}
	})

	t.Run("non-elevenlabs tts provider returns ErrSoundNotConfigured", func(t *testing.T) {
		t.Setenv(soundelevenlabs.APIKeyEnv, "el-platform-key")
		store := staticProviderConfig{cfg: storage.ProviderConfig{
			Component:        storage.ComponentTTS,
			Provider:         "coqui",
			CredentialsLast4: "1234",
		}}
		factory := newSoundFactory(store, nil, staticKeyEntitlement{allowed: true})
		_, err := factory(context.Background(), tenantID)
		if !errors.Is(err, highlight.ErrSoundNotConfigured) {
			t.Fatalf("factory error = %v, want ErrSoundNotConfigured", err)
		}
	})

	t.Run("saved BYOK elevenlabs key works without platform entitlement", func(t *testing.T) {
		t.Setenv(soundelevenlabs.APIKeyEnv, "")
		cipher, err := crypto.New(bytes.Repeat([]byte("s"), 32))
		if err != nil {
			t.Fatalf("crypto.New: %v", err)
		}
		ct, err := cipher.Seal([]byte("el-byok-key"))
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		store := staticProviderConfig{cfg: storage.ProviderConfig{
			Component:             storage.ComponentTTS,
			Provider:              soundelevenlabs.ProviderID,
			CredentialsCiphertext: ct,
			CredentialsLast4:      "-key",
		}}
		factory := newSoundFactory(store, cipher, staticKeyEntitlement{allowed: false})
		if _, err := factory(context.Background(), tenantID); err != nil {
			t.Fatalf("factory error = %v, want nil", err)
		}
	})
}

func TestRecordingTTLFromEnv(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		val  string
		want time.Duration
	}{
		{"default when unset", "", recording.DefaultTTL},
		{"default when whitespace", "   ", recording.DefaultTTL},
		{"valid duration", "72h", 72 * time.Hour},
		{"valid duration with whitespace", " 336h ", 336 * time.Hour},
		{"zero falls back to default", "0s", recording.DefaultTTL},
		{"negative falls back to default", "-24h", recording.DefaultTTL},
		{"malformed falls back to default", "7days", recording.DefaultTTL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := recordingTTLFromEnv(envMap(map[string]string{"GLYPHOXA_RECORDING_TTL": tc.val}))
			if got != tc.want {
				t.Errorf("recordingTTLFromEnv(%q) = %v, want %v", tc.val, got, tc.want)
			}
		})
	}
}

func TestPublicBaseURL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "explicit GLYPHOXA_PUBLIC_URL wins and trims trailing slashes",
			env: map[string]string{
				"GLYPHOXA_PUBLIC_URL":         " https://glyphoxa.com/// ",
				"DISCORD_OAUTH_REDIRECT_URL":  "https://oauth.example/auth/discord/callback",
				"GLYPHOXA_PRIVACY_POLICY_URL": "https://privacy.example/privacy",
			},
			want: "https://glyphoxa.com",
		},
		{
			name: "explicit GLYPHOXA_PUBLIC_URL preserves subpath",
			env: map[string]string{
				"GLYPHOXA_PUBLIC_URL": "https://example.com:8443/app/",
			},
			want: "https://example.com:8443/app",
		},
		{
			name: "falls back to origin of DISCORD_OAUTH_REDIRECT_URL",
			env: map[string]string{
				"DISCORD_OAUTH_REDIRECT_URL":  "https://glyphoxa.com/auth/discord/callback?foo=bar",
				"GLYPHOXA_PRIVACY_POLICY_URL": "https://privacy.example/privacy",
			},
			want: "https://glyphoxa.com",
		},
		{
			name: "falls back to origin of GLYPHOXA_PRIVACY_POLICY_URL",
			env: map[string]string{
				"GLYPHOXA_PRIVACY_POLICY_URL": "https://glyphoxa.com/legal/privacy",
			},
			want: "https://glyphoxa.com",
		},
		{
			name: "invalid GLYPHOXA_PUBLIC_URL falls back to OAuth origin",
			env: map[string]string{
				"GLYPHOXA_PUBLIC_URL":        "ftp://bad.example",
				"DISCORD_OAUTH_REDIRECT_URL": "http://localhost:8080/auth/discord/callback",
			},
			want: "http://localhost:8080",
		},
		{
			name: "empty when none set",
			env:  map[string]string{},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := publicBaseURL(envMap(tc.env)); got != tc.want {
				t.Errorf("publicBaseURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

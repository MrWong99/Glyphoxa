package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/idleclose"
	"github.com/MrWong99/Glyphoxa/internal/imagegen"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/presence"
	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/websearch"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	llmanthropic "github.com/MrWong99/Glyphoxa/pkg/voice/llm/anthropic"
	"github.com/MrWong99/Glyphoxa/pkg/voice/soundgen"
	soundelevenlabs "github.com/MrWong99/Glyphoxa/pkg/voice/soundgen/elevenlabs"
	ttseleven "github.com/MrWong99/Glyphoxa/pkg/voice/tts/elevenlabs"
)

// webEnvVars are the environment variables a web/all-Mode Web Instance must have
// to boot with a usable login (ADR-0041): the three Discord OAuth credentials AND
// a non-empty operator allowlist. The allowlist is mandatory in `allowlist`
// Admission Mode — a login that authenticates but authorizes nobody is not a
// login. In `open` Admission Mode (ADR-0055) OAuth IS the signup mechanism and
// stays required, but the allowlist-nonempty requirement is relaxed: an empty
// list is a deployment with no platform admins, warned loudly at boot rather
// than refused.
var webEnvVars = []string{
	"DISCORD_OAUTH_CLIENT_ID",
	"DISCORD_OAUTH_CLIENT_SECRET",
	"DISCORD_OAUTH_REDIRECT_URL",
	"GLYPHOXA_OPERATOR_IDS",
}

// requireWebEnv is the boot preflight for web/all Mode (ADR-0041, issue #112):
// unless GLYPHOXA_DEV_MODE is set (checked by the caller), every var in
// [webEnvVars] must be present and non-blank, else the Web Instance refuses to
// boot. The returned error NAMES every missing variable so a mis-configured
// deploy is fixable in one pass instead of failing one var at a time. This is an
// operability gate: without OAuth nobody can obtain a session, so a login-less
// Web Instance is a deploy that looks healthy but cannot be logged into — it must
// fail loud. getenv is injected so the helper is table-testable.
//
// open relaxes ONLY the allowlist branches (ADR-0055): presence and
// non-emptiness of GLYPHOXA_OPERATOR_IDS stop being required (the list is then
// the platform-admin list, not the admission gate) while a malformed non-empty
// value still refuses — a broken platform-admin list silently locking the
// operator out is the same trap in both modes. Callers pass the ENV-resolved
// posture: requireWebEnv runs before any DB, so a persisted-only `open`
// posture (env var lost) still demands the allowlist — conservative by design.
func requireWebEnv(getenv func(string) string, open bool) error {
	var missing []string
	for _, k := range webEnvVars {
		if open && k == "GLYPHOXA_OPERATOR_IDS" {
			continue
		}
		if strings.TrimSpace(getenv(k)) == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		hint := ""
		if slices.Contains(missing, "GLYPHOXA_OPERATOR_IDS") {
			// The allowlist refusal must name the open-mode escape: on a
			// deployment whose PERSISTED posture is open, losing the env pair
			// lands exactly here, and "invent an allowlist" is the wrong fix.
			hint = "; if this deployment runs open admission (ADR-0055), set GLYPHOXA_ADMISSION_MODE=open instead of an allowlist"
		}
		return fmt.Errorf("web/all mode refuses to boot without a usable login (ADR-0041): "+
			"missing or empty %s — set them, or set GLYPHOXA_DEV_MODE=1 for an insecure "+
			"loopback-only dev instance%s", strings.Join(missing, ", "), hint)
	}

	// Present is not enough for the allowlist: parse it exactly like the runtime
	// gate (#103) does, so a separators-only value or a pasted username fails
	// HERE instead of booting the deploy nobody can log into that this preflight
	// exists to prevent.
	allow := auth.ParseOperatorAllowlist(getenv("GLYPHOXA_OPERATOR_IDS"))
	if !open && allow.Len() == 0 {
		return fmt.Errorf("web/all mode refuses to boot without a usable login (ADR-0041): " +
			"GLYPHOXA_OPERATOR_IDS contains no operator IDs (separators only) — set at " +
			"least one Discord User snowflake, set GLYPHOXA_DEV_MODE=1 for an " +
			"insecure loopback-only dev instance, or — if this deployment runs open " +
			"admission (ADR-0055) — set GLYPHOXA_ADMISSION_MODE=open")
	}
	if bad := allow.Malformed(); len(bad) > 0 {
		return fmt.Errorf("web/all mode refuses to boot without a usable login (ADR-0041): "+
			"GLYPHOXA_OPERATOR_IDS entries are not Discord User snowflakes (digits only): "+
			"%s — such an entry can never match a login, which would silently lock the "+
			"operator out", strings.Join(bad, ", "))
	}
	return nil
}

// admissionModeEnv reads the operator-facing Admission Mode switch,
// GLYPHOXA_ADMISSION_MODE (ADR-0055). Unset is NOT an error — the resolved
// posture then falls back to the DB record ([resolveAdmissionMode]) — but an
// unparsable value is a loud boot refusal, never a silent default: a typo'd
// posture must not run allowlist-locked (mass-revoking signups) or open by
// accident.
func admissionModeEnv(getenv func(string) string) (mode auth.AdmissionMode, set bool, err error) {
	raw := strings.TrimSpace(getenv("GLYPHOXA_ADMISSION_MODE"))
	if raw == "" {
		return "", false, nil
	}
	m, err := auth.ParseAdmissionMode(raw)
	if err != nil {
		return "", true, fmt.Errorf("web/all mode refuses to boot on an ambiguous admission posture (ADR-0055): GLYPHOXA_ADMISSION_MODE: %w", err)
	}
	return m, true, nil
}

// admissionSettings is the persisted-posture surface [resolveAdmissionMode]
// needs. *storage.Store satisfies it.
type admissionSettings interface {
	GetAdmissionPosture(ctx context.Context) (string, error)
	RecordAdmissionPosture(ctx context.Context, mode string) error
}

// admissionResolution is the outcome of [resolveAdmissionMode]: the effective
// posture plus what the DB currently records, so [record] can persist the
// posture AFTER the open-mode preflights pass — a flip to `open` that never
// survives its own preflight must not become the deployment's recorded state
// (it would make the failed flip sticky across a config revert).
type admissionResolution struct {
	Effective     auth.AdmissionMode
	persisted     string
	havePersisted bool
}

// resolveAdmissionMode resolves the deployment's EFFECTIVE Admission Mode
// (ADR-0055) — a pure read, no DB write: the env var is the operator-facing
// switch and wins when set; when unset the DB-persisted posture carries — so a
// config change that silently drops the env var cannot flip an open deployment
// back to allowlist posture and mass-revoke every signup's session at the boot
// sweep. With neither, the default is allowlist (exactly ADR-0041). An
// unparsable PERSISTED posture with no env override refuses to boot: it means
// a newer binary recorded a vocabulary this one does not know, and guessing
// between "sweep everyone" and "admit everyone" is not a rollback strategy —
// the operator breaks the tie by setting GLYPHOXA_ADMISSION_MODE explicitly.
func resolveAdmissionMode(ctx context.Context, settings admissionSettings, getenv func(string) string) (admissionResolution, error) {
	envMode, envSet, err := admissionModeEnv(getenv)
	if err != nil {
		return admissionResolution{}, err
	}
	persisted, err := settings.GetAdmissionPosture(ctx)
	havePersisted := err == nil
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return admissionResolution{}, fmt.Errorf("web: read admission posture: %w", err)
	}

	effective := auth.AdmissionAllowlist
	switch {
	case envSet:
		effective = envMode
	case havePersisted:
		m, err := auth.ParseAdmissionMode(persisted)
		if err != nil {
			return admissionResolution{}, fmt.Errorf("web/all mode refuses to boot on an ambiguous admission posture (ADR-0055): "+
				"the recorded posture %q is unknown to this binary (a newer binary wrote it?) and "+
				"GLYPHOXA_ADMISSION_MODE is unset — set it explicitly to break the tie", persisted)
		}
		effective = m
	}
	return admissionResolution{Effective: effective, persisted: persisted, havePersisted: havePersisted}, nil
}

// record persists the effective posture (versioned and visible, ADR-0055) and
// logs transitions loudly — especially open → allowlist, the deliberate
// lock-down (the sweep then evicts every signup, as ADR-0041's amendment
// intends). Called AFTER the boot's open-mode preflights so a flip that
// refuses to boot is never recorded.
func (r admissionResolution) record(ctx context.Context, settings admissionSettings, log *slog.Logger) error {
	if !r.havePersisted || r.persisted != string(r.Effective) {
		if err := settings.RecordAdmissionPosture(ctx, string(r.Effective)); err != nil {
			return fmt.Errorf("web: record admission posture: %w", err)
		}
	}
	switch {
	case r.havePersisted && r.persisted == string(auth.AdmissionOpen) && r.Effective == auth.AdmissionAllowlist:
		log.Warn("admission posture flipped open -> allowlist: LOCK-DOWN — the boot sweep will now revoke every non-allowlisted session (ADR-0055)")
	case r.havePersisted && r.persisted == string(auth.AdmissionAllowlist) && r.Effective == auth.AdmissionOpen:
		log.Info("admission posture flipped allowlist -> open: self-signup is live (ADR-0055)")
	}
	return nil
}

// webAccessPolicy builds the web tier's operator-standing rule (ADR-0065,
// [storage.AccessPolicy]) from the same facts the boot sweep is given: on an
// `allowlist` deployment a Tenant's operator must be a Platform Admin or hold
// an Access Grant to keep GM standing on Discord and to keep their Campaigns
// reachable for guests. `open` mode requires nothing (suspension revokes
// there), and neither does GLYPHOXA_DEV_MODE, which preempts Admission Mode
// entirely. An unknown mode is treated as allowlist: it fails closed.
func webAccessPolicy(dev bool, admission auth.AdmissionMode, allow auth.OperatorAllowlist) storage.AccessPolicy {
	return storage.AccessPolicy{
		OperatorsNeedGrant: !dev && admission != auth.AdmissionOpen,
		PlatformAdmins:     allow.IDs(),
	}
}

// workerAccessPolicy is the same rule for a voice worker or a standalone voice
// node. Even though the chart now passes GLYPHOXA_ADMISSION_MODE and rolls
// workers on an Admission Mode flip (#779), workers still usually lack
// GLYPHOXA_OPERATOR_IDS and standalone/unmanaged nodes may not receive either
// variable. So this policy deliberately takes NO Admission Mode and instead
// reads the recorded posture and Platform Admin list live
// ([storage.AccessPolicy] RecordedAdmins) — requiring nothing while the web
// tier has recorded neither. Any GLYPHOXA_OPERATOR_IDS the process does have
// count on top.
func workerAccessPolicy(dev bool, allow auth.OperatorAllowlist) storage.AccessPolicy {
	return storage.AccessPolicy{
		OperatorsNeedGrant: !dev,
		PlatformAdmins:     allow.IDs(),
		RecordedAdmins:     true,
	}
}

// accessPolicyStore is where the boot installs the [storage.AccessPolicy].
// *storage.Store satisfies it.
type accessPolicyStore interface {
	SetAccessPolicy(p storage.AccessPolicy)
}

// installWebAccessPolicy hands the web tier's store its operator-standing
// rule. Extracted from runWeb (like [armVoiceGMGate]) so the wiring itself is
// under test: the zero policy requires nothing, so a boot that forgot this
// call would fail open — revoked operators stay GM, their guests stay in —
// with every storage test still green.
func installWebAccessPolicy(store accessPolicyStore, dev bool, admission auth.AdmissionMode, allow auth.OperatorAllowlist) {
	store.SetAccessPolicy(webAccessPolicy(dev, admission, allow))
}

// installWorkerAccessPolicy does the same for a voice worker / standalone
// voice node, and returns the process's own GLYPHOXA_OPERATOR_IDS (usually
// empty there) for the GM identity built next.
func installWorkerAccessPolicy(store accessPolicyStore, dev bool, getenv func(string) string) auth.OperatorAllowlist {
	allow := auth.ParseOperatorAllowlist(getenv("GLYPHOXA_OPERATOR_IDS"))
	store.SetAccessPolicy(workerAccessPolicy(dev, allow))
	return allow
}

// accessPostureRecorder is the write surface [recordWebAccessPosture] needs.
// *storage.Store satisfies it.
type accessPostureRecorder interface {
	admissionSettings
	RecordPlatformAdmins(ctx context.Context, mode string, discordUserIDs []string) error
}

// recordWebAccessPosture persists what the web tier booted with for the
// processes that are not configured with it ([workerAccessPolicy]): the
// effective Admission Mode ([admissionResolution.record]) and a copy of the
// Platform Admin list. Called AFTER the open-mode preflights, so a flip that
// refuses to boot is never recorded. A dev instance records nothing —
// GLYPHOXA_DEV_MODE preempts Admission Mode and has no Platform Admin list.
func recordWebAccessPosture(ctx context.Context, store accessPostureRecorder, dev bool, res admissionResolution, allow auth.OperatorAllowlist, log *slog.Logger) error {
	if dev {
		return nil
	}
	if err := res.record(ctx, store, log); err != nil {
		return err
	}
	if err := store.RecordPlatformAdmins(ctx, string(res.Effective), allow.IDs()); err != nil {
		return fmt.Errorf("web: %w", err)
	}
	return nil
}

// sessionSweeper is the revocation write [sweepAllowlistSessions] needs.
// *storage.Store satisfies it.
type sessionSweeper interface {
	RevokeSessionsOutsideAllowlist(ctx context.Context, discordUserIDs []string) (int64, error)
}

// sweepAllowlistSessions is the boot-time session sweep DECISION (ADR-0041
// amendment #184, split by Admission Mode per ADR-0055), extracted so the
// posture logic is unit-testable: the sweep runs only on a non-dev
// `allowlist`-posture boot. It evicts everyone who is no longer admitted —
// not a Platform Admin, no Access Grant, not a Campaign Guest (ADR-0065; the
// store applies the last two, since they live in the database). In `open`
// mode it must not run — it would log out every signup on every restart;
// revocation there is suspension-based. Dev mode has no allowlist and skips
// it. A sweep failure is a FATAL boot error (unchanged); revocations log a
// Warn.
func sweepAllowlistSessions(ctx context.Context, store sessionSweeper, dev bool, admission auth.AdmissionMode, allow auth.OperatorAllowlist, log *slog.Logger) error {
	if dev || admission != auth.AdmissionAllowlist {
		return nil
	}
	revoked, err := store.RevokeSessionsOutsideAllowlist(ctx, allow.IDs())
	if err != nil {
		return fmt.Errorf("web: revoke sessions of users who are no longer admitted: %w", err)
	}
	if revoked > 0 {
		log.Warn("revoked sessions of users who are neither a Platform Admin, an Access Grant holder nor a Campaign Guest (ADR-0041 / ADR-0065)", "count", revoked)
	}
	return nil
}

// keyEntitlementStore is what [entitlementForMode] reads the entitlement from:
// the subscription check (`open`) and the per-Tenant Platform Keys switch
// (`allowlist`). *storage.Store satisfies it.
type keyEntitlementStore interface {
	llmbuild.PlatformSubscriptionChecker
	llmbuild.PlatformKeysFlagReader
}

// entitlementForMode picks the platform-key entitlement for the posture
// (ADR-0054 seam (a), ADR-0055, ADR-0065): allowlist gates the env fallback on
// the Tenant's Platform Keys switch (tenant.platform_keys — on for every
// Tenant that predates it, the grant's choice for one founded through an
// Access Grant); open gates it on an active platform-key-source subscription.
// Neither mode grants every Tenant any more: with web-managed access an
// allowlist deployment is no longer one operator alone with their own keys.
func entitlementForMode(admission auth.AdmissionMode, store keyEntitlementStore) llmbuild.PlatformKeyEntitlement {
	if admission == auth.AdmissionOpen {
		return llmbuild.SubscriptionKeyGate{Subs: store}
	}
	return llmbuild.TenantFlagKeyGate{Flags: store}
}

// allowanceForMode picks the monthly plan-allowance gate for the posture
// (ADR-0055 gate (b)): nil in allowlist mode (a no-op for self-hosts),
// store-backed in open mode, carrying the deployment's Platform Spend Ceiling
// (#685; nil = off).
func allowanceForMode(admission auth.AdmissionMode, reader spend.AllowanceReader, ceiling *spend.Ceiling) session.AllowanceChecker {
	if admission == auth.AdmissionOpen {
		return spend.PlanAllowance{Reader: reader, Ceiling: ceiling}
	}
	return nil
}

// defaultPlatformSpendCeilingUSD is the Platform Spend Ceiling (#685) of an
// `open` deployment that does not set GLYPHOXA_PLATFORM_SPEND_CEILING_USD: the
// operator's monthly Platform Key spend across every Tenant together.
const defaultPlatformSpendCeilingUSD = 50.0

// platformSpendCeiling reads GLYPHOXA_PLATFORM_SPEND_CEILING_USD (#685). In
// `open` mode: unset (or unparsable, or negative) = the $50 default, an
// explicit 0 = no ceiling (logged at WARN: nothing bounds the operator's
// total Platform Key spend then). In `allowlist` mode there is no allowance
// gate at all, so no ceiling either (nil). Parsed HERE in the composition
// root; build it ONCE per process so its cached month sum is shared.
func platformSpendCeiling(admission auth.AdmissionMode, getenv func(string) string, reader spend.CeilingReader, log *slog.Logger) *spend.Ceiling {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if admission != auth.AdmissionOpen {
		return nil
	}
	usd := defaultPlatformSpendCeilingUSD
	if v := strings.TrimSpace(getenv("GLYPHOXA_PLATFORM_SPEND_CEILING_USD")); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		switch {
		case err != nil || f < 0 || math.IsNaN(f) || math.IsInf(f, 0):
			log.Warn("GLYPHOXA_PLATFORM_SPEND_CEILING_USD is not a non-negative number; using the default",
				"value", v, "default_usd", defaultPlatformSpendCeilingUSD)
		case f == 0:
			log.Warn("Platform Spend Ceiling is OFF (GLYPHOXA_PLATFORM_SPEND_CEILING_USD=0): " +
				"nothing bounds the deployment's total monthly Platform Key spend")
			return nil
		default:
			usd = f
		}
	}
	log.Info("Platform Spend Ceiling", "monthly_usd", usd)
	return &spend.Ceiling{USD: usd, Reader: reader, Log: log}
}

var _ spend.CeilingMetrics = (*observe.PrometheusRecorder)(nil)

// offSessionStore is what the off-session metering seam needs from storage:
// the Usage Ledger write, the two allowance reads and the two Platform Spend
// Ceiling reads. *storage.Store satisfies it.
type offSessionStore interface {
	billing.UsageWriter
	spend.AllowanceReader
	spend.CeilingReader
}

// newOffSessionMetering builds the ONE seam every off-session paid provider
// call runs through (#658, ADR-0054 amendment 2026-11-20): usage always
// reaches the Usage Ledger, and in `open` Admission Mode the monthly
// plan-allowance gate ([allowanceForMode]) refuses a Tenant whose allowance is
// spent, or once the deployment's Platform Spend Ceiling is reached (#685),
// before the provider is reached. In `allowlist` mode there is no gate — the
// same posture the live session start has.
//
// The seam owns the process's ONE gate: the session Manager and the usage
// card read it back through [billing.OffSession.Allowance], so the ceiling's
// cache is shared.
func newOffSessionMetering(admission auth.AdmissionMode, store offSessionStore, log *slog.Logger) *billing.OffSession {
	return newOffSessionMeteringEnv(admission, store, os.Getenv, log)
}

// newOffSessionMeteringEnv is [newOffSessionMetering] over an injected env.
func newOffSessionMeteringEnv(admission auth.AdmissionMode, store offSessionStore, getenv func(string) string, log *slog.Logger) *billing.OffSession {
	var gate billing.AllowanceChecker
	if a := allowanceForMode(admission, store, platformSpendCeiling(admission, getenv, store, log)); a != nil {
		gate = a
	}
	return billing.NewOffSession(store, gate, log)
}

// signupPlanGetter is the plan read [signupPlanPreflight] needs.
// *storage.Store satisfies it.
type signupPlanGetter interface {
	GetPlanBySlug(ctx context.Context, slug string) (storage.Plan, error)
}

// signupPlanPreflight is the `open`-Admission-Mode boot gate on the signup
// default plan (ADR-0055): GLYPHOXA_SIGNUP_PLAN_SLUG must name a synced,
// non-archived Plan, else the Web Instance refuses to boot — otherwise every
// signup would fail at runtime, AFTER the user completed OAuth, forever. In the
// FATAL boot-error class deliberately (the ADR says "refuse to boot").
func signupPlanPreflight(ctx context.Context, plans signupPlanGetter, slug string) error {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return errors.New("open admission mode refuses to boot without a signup plan (ADR-0055): " +
			"GLYPHOXA_SIGNUP_PLAN_SLUG is empty — name the free BYOK plan every signup binds to")
	}
	p, err := plans.GetPlanBySlug(ctx, slug)
	if errors.Is(err, storage.ErrNotFound) {
		return fmt.Errorf("open admission mode refuses to boot (ADR-0055): GLYPHOXA_SIGNUP_PLAN_SLUG "+
			"%q matches no synced plan — run `glyphoxa billing plans-sync` (or enable the chart's "+
			"plans hook) with a catalog containing it", slug)
	}
	if err != nil {
		return fmt.Errorf("web: signup-plan preflight: %w", err)
	}
	if p.Archived {
		return fmt.Errorf("open admission mode refuses to boot (ADR-0055): signup plan %q is archived — "+
			"revive it in the catalog or point GLYPHOXA_SIGNUP_PLAN_SLUG at a live plan", slug)
	}
	return nil
}

// devMode reports whether the GLYPHOXA_DEV_MODE opt-out is enabled: a non-blank
// value that is not an explicit falsy spelling. "0", "false", "no" and "off"
// (any case) count as OFF — an operator writing GLYPHOXA_DEV_MODE=false to
// disable the auth bypass must get it disabled, not enabled; ADR-0041 intends an
// explicit dev opt-IN. When on, the Web Instance boots without OAuth,
// auto-authenticates every request as the dev operator, and binds to loopback
// only (see [enableDevMode]). Since the Butler GM gate armed in standalone
// voice mode (ADR-0055), the flag ALSO means "every voice speaker is GM" on a
// `-mode voice` node — the same admit-all posture the web tier's dev gate has
// always had, now consistently applied.
func devMode(getenv func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv("GLYPHOXA_DEV_MODE"))) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

// gmSpeakerGate builds the SpeakerID→GM predicate arming the Butler GM-only
// voice-address gate (#280, ADR-0024). In dev mode every speaker is the
// synthetic operator, so the gate admits all — mirroring the dev auto-auth that
// treats every request as the seeded operator ([enableDevMode]). Otherwise the
// GM identity is the checker's verdict — auth.GMIdentity's tenant-operator
// binding union the env allowlist (ADR-0055, amending ADR-0050's
// allowlist-membership clause) — fail-closed on an empty SpeakerID and on any
// snowflake it does not recognize. A checker with no identity source admits
// nobody (Butler unaddressable by voice); the callers warn on that.
func gmSpeakerGate(dev bool, isGM func(string) bool) func(string) bool {
	if dev {
		return func(string) bool { return true }
	}
	return func(speakerID string) bool {
		return speakerID != "" && isGM(speakerID)
	}
}

// armVoiceGMGate builds the standalone voice node's Butler GM-address gate
// (#280, ADR-0024; extracted from runVoice so the arming is testable, like
// [resolveStandaloneCampaign]). The node used to leave the gate nil — absent,
// every speaker able to address the Butler as GM (the fail-open the
// self-signup design note flagged; ADR-0055). It arms from the same GM
// identity the web tier uses: the tenant-operator binding union
// GLYPHOXA_OPERATOR_IDS (a voice node often has no allowlist env — the DB
// binding from the operator's web login carries it). Dev mode admits every
// speaker, mirroring the web tier; otherwise the returned gate is NEVER nil
// and fails closed on unknown or empty SpeakerIDs — including when no GM
// identity source exists at all (warned: the Butler is then unaddressable).
// A failed binding load degrades to the allowlist alone, never to fail-open.
func armVoiceGMGate(ctx context.Context, bindings auth.TenantOperatorLister, getenv func(string) string, log *slog.Logger) func(string) bool {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	dev := devMode(getenv)
	gmID := auth.NewGMIdentity(bindings, auth.ParseOperatorAllowlist(getenv("GLYPHOXA_OPERATOR_IDS")), log)
	if err := gmID.Refresh(ctx); err != nil {
		log.Warn("voice: loading tenant-operator GM bindings failed; Butler GM addressing falls back to GLYPHOXA_OPERATOR_IDS alone until the next refresh", "err", err)
	}
	if !dev && gmID.Empty() {
		log.Warn("butler voice-address gate armed with no GM identity source: the Butler is unaddressable by voice — log into the web UI once (binds the tenant operator) or set GLYPHOXA_OPERATOR_IDS on this node")
	}
	return gmSpeakerGate(dev, gmID.IsGM)
}

// sttStreaming reports whether the streaming-STT transport is enabled (ADR-0042).
// It is ON by default since the 2026-11-22 amendment (#702):
// GLYPHOXA_STT_STREAMING is the off-switch, and only an explicit falsy spelling
// ("0"/"false"/"no"/"off", any case, trimmed) turns it off. Unset, blank, or
// anything else streams. Off reproduces the batch STT path byte-for-byte; on, the
// batch adapter remains the automatic per-utterance fallback.
func sttStreaming(getenv func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv("GLYPHOXA_STT_STREAMING"))) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// sttKeyterms reports whether the recognizer is biased towards the names at the
// table (#701, ADR-0042 amendment 2026-11-22): the Voice Session's Cast, Butler
// and player-character names are sent to the STT provider as keyterms on both
// transports. ON by default; GLYPHOXA_STT_KEYTERMS is the off-switch, parsed like
// GLYPHOXA_STT_STREAMING — only an explicit falsy spelling turns it off. Off
// sends the pre-#701 requests and drops the provider's keyterm surcharge.
func sttKeyterms(getenv func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv("GLYPHOXA_STT_KEYTERMS"))) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// tableTalk reports whether Character NPCs and Stand-ins hear Table Talk (#696,
// ADR-0059 amendment 2026-12-03): the last few minutes of what the room heard,
// in the volatile Hot Context tail. ON by default; GLYPHOXA_TABLE_TALK is the
// no-deploy rollback, parsed like GLYPHOXA_STT_KEYTERMS — only an explicit falsy
// spelling turns it off.
func tableTalk(getenv func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv("GLYPHOXA_TABLE_TALK"))) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// sttLanguageHint reports whether the recognizer is pinned to the Campaign
// Language (language_code on both STT transports) instead of detecting the
// language per utterance. OFF by default — a table may mix languages — and only
// an explicit truthy GLYPHOXA_STT_LANGUAGE_HINT ("1"/"true"/"yes"/"on", any case,
// trimmed) turns it on: a typo must not silently stop a bilingual table being
// understood.
func sttLanguageHint(getenv func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv("GLYPHOXA_STT_LANGUAGE_HINT"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// replyCompleteMark reports whether a Voice Session's Agents may end a Turn on
// the round that spoke the answer and filed a Knowledge Proposal (#687, ADR-0028
// amendment 2026-12-03): their tool loops declare the optional reply_complete
// mark on proposal-mediated Tools and honor it. OFF by default — the live bench
// of 2026-12-03 found no double answer to remove on the prod voice model — and
// only an explicit truthy GLYPHOXA_REPLY_COMPLETE_MARK ("1"/"true"/"yes"/"on",
// any case, trimmed) turns it on, parsed like GLYPHOXA_STT_LANGUAGE_HINT. Off
// is the pre-#687 loop: a follow-up generation after every proposal round.
func replyCompleteMark(getenv func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv("GLYPHOXA_REPLY_COMPLETE_MARK"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// ttsTransport reads GLYPHOXA_TTS_TRANSPORT (#702): how the ElevenLabs adapter
// synthesizes. Blank or "http" is the per-sentence HTTP stream (the default);
// "ws" opts sentences of the v3/v4 model families into pooled Text-to-Dialogue
// websockets, for comparison against HTTP. Any other value keeps HTTP and comes
// back as an error for the caller to log — a typo must not switch the transport,
// and must not stop the process either.
func ttsTransport(getenv func(string) string) (ttseleven.Transport, error) {
	return ttseleven.ParseTransport(getenv("GLYPHOXA_TTS_TRANSPORT"))
}

// applyVoiceEnv puts the voice loop's env knobs, shared by voice and all mode,
// onto the session Config the process starts its Voice Sessions from:
//   - Streaming STT (ADR-0042) is on by default; GLYPHOXA_STT_STREAMING=0 is the
//     off-switch back to the batch STT path ([sttStreaming]).
//   - STT keyterms (#701) are on by default; GLYPHOXA_STT_KEYTERMS=0 stops
//     sending the names at the table to the recognizer ([sttKeyterms]).
//   - GLYPHOXA_STT_LANGUAGE_HINT=1 opts into pinning the recognizer to the
//     Campaign Language ([sttLanguageHint]).
//   - Table Talk (#696) is on by default; GLYPHOXA_TABLE_TALK=0 takes it out of
//     every Character NPC's and Stand-in's prompt ([tableTalk]).
//   - GLYPHOXA_REPLY_COMPLETE_MARK=1 opts into the reply_complete mark (#687):
//     a marked proposal round ends the Turn ([replyCompleteMark]).
//   - The synthesis transport (#702) is an opt-in; the default is the HTTP path,
//     byte-for-byte. An unknown value is logged and ignored.
func applyVoiceEnv(cfg *wirenpc.Config, getenv func(string) string, log *slog.Logger) {
	cfg.STTStreaming = sttStreaming(getenv)
	cfg.STTKeyterms = sttKeyterms(getenv)
	cfg.STTLanguageHint = sttLanguageHint(getenv)
	cfg.TableTalk = tableTalk(getenv)
	cfg.ReplyCompleteMark = replyCompleteMark(getenv)
	transport, err := ttsTransport(getenv)
	if err != nil {
		log.Warn("ignoring GLYPHOXA_TTS_TRANSPORT, synthesizing over HTTP", "err", err)
	}
	cfg.TTSTransport = transport
}

// applyLLMDefault puts the deployment-default LLM (#702) onto the session
// Config the process starts its Voice Sessions from, and from which runWeb
// hands it to the off-session engines and the Configuration RPCs. A bad value
// is [deploymentLLMDefault]'s error, unchanged, and leaves the Config alone.
func applyLLMDefault(cfg *wirenpc.Config, getenv func(string) string, log *slog.Logger) error {
	d, err := deploymentLLMDefault(getenv, log)
	if err != nil {
		return err
	}
	cfg.LLMDefault = d
	return nil
}

// deploymentLLMDefault reads the deployment-default LLM (#702, ADR-0036
// amendment 2026-11-22) from GLYPHOXA_LLM_DEFAULT_PROVIDER and
// GLYPHOXA_LLM_DEFAULT_MODEL, once, for every Mode: the provider and model a
// Tenant with no LLM Provider Config of its own runs on. Both unset is the code
// default (Groq, openai/gpt-oss-120b) and needs no key. An unknown provider, or
// a named provider whose platform key env is empty, is an error the caller
// treats as fatal — better a boot that says which variable is wrong than a
// deployment where every keyless Tenant's session fails at its first turn.
//
// A model with no price row does not stop the boot (a new model id may be
// perfectly valid) but is logged at WARN: it would be metered at the
// conservative fallback rate, far above its real price.
func deploymentLLMDefault(getenv func(string) string, log *slog.Logger) (llmbuild.DeploymentDefault, error) {
	d, err := llmbuild.DeploymentDefaultFromEnv(getenv)
	if err != nil {
		return llmbuild.DeploymentDefault{}, err
	}
	provider := d.Provider()
	model := d.VoiceModel(provider, "")
	if !d.Priced() {
		log.Warn("deployment-default LLM model has no price row: its usage is metered at the conservative fallback rate and can exhaust a plan allowance quickly; add it to internal/spend/prices.go or pick a priced model",
			"provider", provider, "model", model, "env", llmbuild.EnvDefaultModel)
	}
	if getenv(llmbuild.EnvDefaultProvider) != "" || getenv(llmbuild.EnvDefaultModel) != "" {
		log.Info("deployment-default LLM", "provider", provider, "model", model)
	}
	return d, nil
}

// privacyPolicyURL reads GLYPHOXA_PRIVACY_POLICY_URL — the deployment's published
// privacy-policy page, which the Bot links from the transcription disclosure it
// posts at Voice Session start (#519). Trimmed; blank means "not published", and
// the disclosure then carries no link rather than a broken one. It is deliberately
// NOT validated as a URL: an operator's reverse-proxied path is theirs to get
// right, and a typo must never keep the disclosure itself off the channel.
func privacyPolicyURL(getenv func(string) string) string {
	return strings.TrimSpace(getenv("GLYPHOXA_PRIVACY_POLICY_URL"))
}

// recordingTTLFromEnv parses GLYPHOXA_RECORDING_TTL (ADR-0081), defaulting to
// [recording.DefaultTTL] (7 days) on a blank, malformed, or non-positive value.
func recordingTTLFromEnv(getenv func(string) string) time.Duration {
	return envDuration(getenv, "GLYPHOXA_RECORDING_TTL", recording.DefaultTTL)
}

// urlOrigin extracts "scheme://host" from an http(s) URL, or "" if invalid.
func urlOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return scheme + "://" + u.Host
}

// publicBaseURL resolves the deployment's public web origin for Discord links
// (such as /record stop listen/download URLs, ADR-0081). Resolution order:
//  1. GLYPHOXA_PUBLIC_URL (trailing slashes trimmed)
//  2. origin of DISCORD_OAUTH_REDIRECT_URL
//  3. origin of GLYPHOXA_PRIVACY_POLICY_URL
//  4. "" (Discord falls back to directing the GM to Session -> Recordings)
func publicBaseURL(getenv func(string) string) string {
	if raw := strings.TrimSpace(getenv("GLYPHOXA_PUBLIC_URL")); raw != "" {
		if u, err := url.Parse(raw); err == nil && u.Host != "" &&
			(strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) {
			return strings.TrimRight(raw, "/")
		}
	}
	if origin := urlOrigin(getenv("DISCORD_OAUTH_REDIRECT_URL")); origin != "" {
		return origin
	}
	if origin := urlOrigin(getenv("GLYPHOXA_PRIVACY_POLICY_URL")); origin != "" {
		return origin
	}
	return ""
}

// defaultGatewayIdentifyWarn is the per-application 24h IDENTIFY count above which
// the gateway-budget observer warns (#486). It sits well below Discord's
// 1000/token/24h hard limit — exhausting that budget resets the token and drops
// every session (a central-token outage) — so an operator sees the trend with
// head-room to react.
const defaultGatewayIdentifyWarn = 500

// gatewayIdentifyWarnThreshold reads the GLYPHOXA_GATEWAY_IDENTIFY_WARN_THRESHOLD
// override for the IDENTIFY-budget alarm (#486). A blank, non-numeric, zero or
// negative value falls back to [defaultGatewayIdentifyWarn], so a mis-set env var
// never silently disables the alarm.
func gatewayIdentifyWarnThreshold(getenv func(string) string) int {
	v := strings.TrimSpace(getenv("GLYPHOXA_GATEWAY_IDENTIFY_WARN_THRESHOLD"))
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return defaultGatewayIdentifyWarn
	}
	return n
}

// defaultMaxVoiceSessions is the process-wide concurrent-Voice-Session cap when
// GLYPHOXA_MAX_VOICE_SESSIONS is unset (#488, ADR-0057's per-process K). It is 1 —
// today's single-session default — so a stock deployment behaves byte-identically
// until an operator deliberately raises the cap (a change soak-gated for DAVE, #493).
const defaultMaxVoiceSessions = 1

// maxVoiceSessions reads the GLYPHOXA_MAX_VOICE_SESSIONS cap (#488): the process
// refuses a session Start beyond this many concurrent live sessions with the
// distinct, user-visible session.ErrSessionLimit. A blank, non-numeric, zero, or
// negative value falls back to [defaultMaxVoiceSessions] (1) — a mis-set env var
// must never silently uncap the process or wedge it at zero. Parsed HERE in the
// composition root (never in internal/session), so the cap is a deployment knob.
func maxVoiceSessions(getenv func(string) string) int {
	v := strings.TrimSpace(getenv("GLYPHOXA_MAX_VOICE_SESSIONS"))
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return defaultMaxVoiceSessions
	}
	return n
}

// Claim-plane cadence defaults (#491, ADR-0057 (b)): the -mode voice worker polls
// every 2s, heartbeats a live claim every 5s, and a claim goes stale (worker
// presumed dead) after 30s. Heartbeat must sit well under Expiry so a healthy
// worker never trips the reaper. The web tier's IntentControl reuses the same
// env knobs for its Start/Stop poll cadence.
const (
	defaultVoiceClaimPoll         = 2 * time.Second
	defaultVoiceHeartbeatInterval = 5 * time.Second
	defaultVoiceHeartbeatExpiry   = 30 * time.Second
)

// envDuration parses a Go duration env var, falling back to def on a blank,
// unparsable or non-positive value — a mis-set knob must never wedge the claim
// loop at zero or flip it negative.
func envDuration(getenv func(string) string, key string, def time.Duration) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(getenv(key)))
	if err != nil || d <= 0 {
		return def
	}
	return d
}

// voiceClaimLoopConfig reads the -mode voice worker's claim-loop cadence from the
// GLYPHOXA_VOICE_CLAIM_POLL / _HEARTBEAT_INTERVAL / _HEARTBEAT_EXPIRY /
// _DRAIN_BEAT_CAP env vars (#491, #509 review). Parsed HERE in the composition
// root, never in internal/session, so the cadence stays a deployment knob. The
// drain-beat cap's zero fallback is deliberate: NewClaimLoop derives 10x Expiry
// from it, so the default scales with an overridden Expiry instead of pinning a
// fixed duration here.
func voiceClaimLoopConfig(getenv func(string) string) session.ClaimLoopConfig {
	return session.ClaimLoopConfig{
		Poll:         envDuration(getenv, "GLYPHOXA_VOICE_CLAIM_POLL", defaultVoiceClaimPoll),
		Heartbeat:    envDuration(getenv, "GLYPHOXA_VOICE_HEARTBEAT_INTERVAL", defaultVoiceHeartbeatInterval),
		Expiry:       envDuration(getenv, "GLYPHOXA_VOICE_HEARTBEAT_EXPIRY", defaultVoiceHeartbeatExpiry),
		DrainBeatCap: envDuration(getenv, "GLYPHOXA_VOICE_DRAIN_BEAT_CAP", 0),
	}
}

// voiceIntentControlConfig reads the web tier's IntentControl poll cadence from
// the same claim-poll env var (#491): its Start/Stop poll the claim plane at the
// claim-poll interval, with fixed 20s/30s budgets for the queue-until-live and
// wind-down waits. The budgets are internal defaults (IntentControl clamps them),
// so a blank cadence env still yields sane behaviour.
func voiceIntentControlConfig(getenv func(string) string) session.IntentControlConfig {
	return session.IntentControlConfig{
		Poll: envDuration(getenv, "GLYPHOXA_VOICE_CLAIM_POLL", defaultVoiceClaimPoll),
		// Matches the worker's reaper horizon so Start's zero-worker escape (review
		// item 4) judges a blocking claim stale on the same clock the worker would.
		Expiry: envDuration(getenv, "GLYPHOXA_VOICE_HEARTBEAT_EXPIRY", defaultVoiceHeartbeatExpiry),
		// How long a relayed live control (mute/say/butler-say, #503) waits for the
		// hosting worker's confirmation. Dispatch rides the worker's heartbeat tick
		// (default 5s), so this knob must stay comfortably above heartbeat + one
		// control execute + margin — the 15s default gives ~3 beats of headroom.
		ControlBudget: envDuration(getenv, "GLYPHOXA_VOICE_CONTROL_BUDGET", defaultVoiceControlBudget),
	}
}

// defaultVoiceControlBudget is the relayed-control confirmation budget (#503):
// 15s = worker heartbeat (5s) + execute + generous margin.
const defaultVoiceControlBudget = 15 * time.Second

// Presence-owner election defaults (#492, ADR-0057 (c)): the -mode voice worker
// renews the singleton presence_owner claim every 5s and an owner's silence past
// 15s marks its row dead so a challenger takes over. Interval must sit well under
// Expiry so a healthy owner never loses the row between renewals (three renew
// attempts fit inside one expiry).
const (
	defaultPresenceOwnerInterval = 5 * time.Second
	defaultPresenceOwnerExpiry   = 15 * time.Second
)

// voicePresenceElectorConfig reads the presence-owner election cadence from
// GLYPHOXA_PRESENCE_OWNER_INTERVAL / _EXPIRY (#492). Parsed here in the composition
// root so the cadence stays a deployment knob, never baked into internal/presence.
func voicePresenceElectorConfig(getenv func(string) string) presence.OwnerElectorConfig {
	return presence.OwnerElectorConfig{
		Interval: envDuration(getenv, "GLYPHOXA_PRESENCE_OWNER_INTERVAL", defaultPresenceOwnerInterval),
		Expiry:   envDuration(getenv, "GLYPHOXA_PRESENCE_OWNER_EXPIRY", defaultPresenceOwnerExpiry),
	}
}

// Idle Close defaults (ADR-0061). A Voice Session that has processed no audio for
// 15 minutes is closed by its Voice Instance, and one that has run through 200
// Discord connect cycles is closed as churning — both ON by default, because both
// protect a resource the deployment pays for and neither can fire on a table that
// is actually playing. The two process ceilings are OFF by default: they are a
// load-shedding valve an operator sizes against their own pod limits, and a
// wrongly-guessed default would shed sessions nobody asked it to.
const (
	defaultVoiceIdleCloseWindow  = 15 * time.Minute
	defaultVoiceIdleCloseSweep   = 30 * time.Second
	defaultVoiceMaxConnectCycles = 200
	// defaultVoiceMediaStallWindow is the media watchdog's stall window (#633):
	// how long inbound RTP may be absent — while remote Speaking announcements
	// keep arriving — before the cycle is rebuilt. Bounded 30-60s by the incident
	// asks; 45s keeps an utterance-length jitter gap from ever tripping it.
	defaultVoiceMediaStallWindow = 45 * time.Second
)

// idleCloseOffToken is the literal that disables a duration knob whose zero value
// would otherwise be indistinguishable from a typo. [envDuration]'s contract is
// that a mis-set knob falls back to the default rather than to zero — right for a
// cadence, wrong for a protection an operator may genuinely want off — so the
// off switch is a word nobody types by accident.
const idleCloseOffToken = "off"

// envDurationOff is [envDuration] with an explicit disable: the literal "off"
// (case-insensitive) yields 0. Every other blank, unparsable or non-positive value
// still falls back to def, so a typo can never silently switch a resource
// protection off — it can only be switched off on purpose.
func envDurationOff(getenv func(string) string, key string, def time.Duration) time.Duration {
	if strings.EqualFold(strings.TrimSpace(getenv(key)), idleCloseOffToken) {
		return 0
	}
	return envDuration(getenv, key, def)
}

// envCeiling reads a non-negative integer ceiling, where an explicit 0 IS honoured
// as "disabled" (the GLYPHOXA_STT_STREAM_MAX_LANES convention) while a blank,
// unparsable or negative value falls back to def.
func envCeiling(getenv func(string) string, key string, def int) int {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return def
	}
	return n // 0 = explicitly disabled
}

// maxCeilingMiB caps the heap ceiling at 4 TiB expressed in MiB. Above it the
// ceiling already exceeds any machine this runs on, so clamping costs nothing
// real — and it is what keeps the MiB→bytes shift from WRAPPING.
const maxCeilingMiB = 1 << 42 >> 20

// mibToBytes converts a MiB heap ceiling to bytes, clamping first. Without the
// clamp a fat-fingered value (a pasted byte count, say) shifts past 64 bits and
// wraps to a tiny ceiling — flipping an off-by-default valve into the most
// aggressive setting there is, which is the exact inverse of the rule every other
// knob here follows: a typo must never weaken a resource protection, and it
// certainly must never arm one nobody asked for.
func mibToBytes(mib int) uint64 {
	if mib <= 0 {
		return 0
	}
	if mib > maxCeilingMiB {
		mib = maxCeilingMiB
	}
	return uint64(mib) << 20
}

// voiceIdleClosePolicy reads the Voice Instance's Idle Close policy (ADR-0061)
// from the GLYPHOXA_VOICE_IDLE_CLOSE_WINDOW / _SWEEP, _MAX_CONNECT_CYCLES,
// _HEAP_CEILING_MIB and _GOROUTINE_CEILING env vars. Parsed HERE in the
// composition root, never in internal/session or internal/idleclose, so the
// policy stays a deployment knob.
//
// The heap ceiling is taken in MiB rather than bytes because an operator sizes it
// against a container memory limit, which kubernetes also states in MiB — a raw
// byte count is a number nobody can read back.
func voiceIdleClosePolicy(getenv func(string) string) idleclose.Policy {
	return idleclose.Policy{
		Window:           envDurationOff(getenv, "GLYPHOXA_VOICE_IDLE_CLOSE_WINDOW", defaultVoiceIdleCloseWindow),
		Sweep:            envDuration(getenv, "GLYPHOXA_VOICE_IDLE_CLOSE_SWEEP", defaultVoiceIdleCloseSweep),
		MaxCycles:        envCeiling(getenv, "GLYPHOXA_VOICE_MAX_CONNECT_CYCLES", defaultVoiceMaxConnectCycles),
		HeapCeiling:      mibToBytes(envCeiling(getenv, "GLYPHOXA_VOICE_HEAP_CEILING_MIB", 0)),
		GoroutineCeiling: envCeiling(getenv, "GLYPHOXA_VOICE_GOROUTINE_CEILING", 0),
	}
}

// voiceMediaStallWindow reads the media watchdog's stall window (#633) from
// GLYPHOXA_VOICE_MEDIA_STALL_WINDOW — parsed HERE in the composition root, like
// the Idle Close knobs. It translates to wirenpc.Config.MediaStallWindow's
// contract: a positive duration arms the verdict at that window, and the literal
// "off" returns a negative value that disables the verdict (the liveness log
// keeps running). A blank or unparsable value takes the default — a typo must
// never switch a protection off.
func voiceMediaStallWindow(getenv func(string) string) time.Duration {
	d := envDurationOff(getenv, "GLYPHOXA_VOICE_MEDIA_STALL_WINDOW", defaultVoiceMediaStallWindow)
	if d <= 0 {
		return -1
	}
	return d
}

// warnIdleClosePolicy flags an Idle Close policy that will surprise its operator.
// It warns (never clamps — an operator may know their timing, the warnClaimCadence
// doctrine) on a window short enough that an ordinary lull at the table trips it,
// and on the feature being off entirely, since "no session ever closes itself" is
// exactly the state the production incident this exists for was in.
func warnIdleClosePolicy(p idleclose.Policy, log *slog.Logger) {
	if !p.Enabled() {
		log.Warn("Idle Close is disabled: a Voice Session with nobody in the channel will run until it is stopped by hand")
		return
	}
	if p.Window > 0 && p.Window < 2*time.Minute {
		log.Warn("very short GLYPHOXA_VOICE_IDLE_CLOSE_WINDOW: an ordinary pause at the table will end the Voice Session",
			"window", p.Window)
	}
	if p.Window > 0 && p.Sweep > p.Window {
		log.Warn("GLYPHOXA_VOICE_IDLE_CLOSE_SWEEP exceeds the window: the close will land late, at the next sweep",
			"sweep", p.Sweep, "window", p.Window)
	}
}

// warnElectorCadence checks the presence-owner election cadence has sane headroom
// (#492), mirroring warnClaimCadence: the renew Interval must sit well under Expiry
// or a healthy owner risks losing its own lease between renewals (a flapping
// active/inactive Registry — duplicate or dropped interaction dispatch). It warns
// (never clamps — an operator may know their timing) when Interval >= Expiry, and on
// thin headroom (Expiry under two Intervals, so a single missed renew expires the
// lease).
func warnElectorCadence(cfg presence.OwnerElectorConfig, log *slog.Logger) {
	if cfg.Interval >= cfg.Expiry {
		log.Warn("GLYPHOXA_PRESENCE_OWNER_INTERVAL >= _EXPIRY: the owner will flap — its lease expires before it can renew",
			"interval", cfg.Interval, "expiry", cfg.Expiry)
		return
	}
	if cfg.Expiry < 2*cfg.Interval {
		log.Warn("thin presence-owner headroom: EXPIRY under two INTERVALs; a single missed renew self-demotes the owner",
			"interval", cfg.Interval, "expiry", cfg.Expiry)
	}
}

// warnClaimCadence checks the claim-plane cadence has sane headroom (#491 review
// item 9): the heartbeat expiry must sit comfortably above one heartbeat interval
// plus a session's wind-down, or a healthy-but-slow worker risks being reaped
// mid-drain. It warns (never clamps — an operator may know their timing) when the
// margin above one heartbeat interval is under 10s.
func warnClaimCadence(cfg session.ClaimLoopConfig, log *slog.Logger) {
	if cfg.Expiry <= cfg.Heartbeat {
		log.Warn("GLYPHOXA_VOICE_HEARTBEAT_EXPIRY <= _HEARTBEAT_INTERVAL: a live worker will be reaped between beats",
			"expiry", cfg.Expiry, "interval", cfg.Heartbeat)
		return
	}
	if cfg.Expiry-cfg.Heartbeat < 10*time.Second {
		log.Warn("thin claim-plane headroom: HEARTBEAT_EXPIRY minus HEARTBEAT_INTERVAL is under 10s; a slow drain may trip the reaper",
			"expiry", cfg.Expiry, "interval", cfg.Heartbeat)
	}
}

// planningCallPlaneEnv switches Planning Calls on the claim plane (ADR-0074,
// ADR-0057) off for the process that reads it. "off" is the only value that
// does; unset and everything else leave them on.
const planningCallPlaneEnv = "GLYPHOXA_PLANNING_CALL_PLANE"

// planningCallPlaneEnabled reports whether this process of a split deployment
// takes part in new Planning Calls. Off means "no new calls", not "no calls":
// a web tier still reports, guards and stops a call that is running, and
// refuses only a start; a Voice Instance claims no offer and is given no
// runner. All Mode does not read it.
func planningCallPlaneEnabled(getenv func(string) string) bool {
	return !strings.EqualFold(strings.TrimSpace(getenv(planningCallPlaneEnv)), "off")
}

// logPlanningCallPlane logs, once at boot, what planningCallPlaneEnabled
// decided for this process of a split deployment: the switch is set per
// process, and an operator who flips it reads here that it took. A value that
// is set and is not "off" leaves the plane on (the rule above) and is warned
// about: "false" or "0" was most likely meant to switch the plane off.
func logPlanningCallPlane(log *slog.Logger, getenv func(string) string) {
	if log == nil {
		log = slog.Default()
	}
	if !planningCallPlaneEnabled(getenv) {
		log.Info("planning call plane", "state", "off")
		return
	}
	log.Info("planning call plane", "state", "on")
	if value := strings.TrimSpace(getenv(planningCallPlaneEnv)); value != "" {
		log.Warn(planningCallPlaneEnv+` is set to something other than "off", the only value that switches the plane off: it stays on`,
			"value", value)
	}
}

// planningIntentControlConfig reads the web tier's Planning Call control
// config. The expiry is the Voice Instances' GLYPHOXA_VOICE_HEARTBEAT_EXPIRY,
// so this side calls a call's host lost on the horizon a reaper uses. The
// poll and the budgets stay the control's own defaults on purpose: a call's
// row is beaten every second whatever the session cadence is set to, and the
// start budget is the lifetime of an offer. metrics counts the offers this
// side gives up unclaimed (nil counts nothing).
func planningIntentControlConfig(getenv func(string) string, metrics session.PlanningClaimMetrics) session.PlanningIntentControlConfig {
	return session.PlanningIntentControlConfig{
		AcceptStarts: planningCallPlaneEnabled(getenv),
		Expiry:       envDuration(getenv, "GLYPHOXA_VOICE_HEARTBEAT_EXPIRY", defaultVoiceHeartbeatExpiry),
		Metrics:      metrics,
	}
}

// warnPlanningClaimCadence checks that a Voice Instance looks for Planning
// Call offers often enough: an offer can be claimed for
// storage.PlanningCallOfferClaimWindow only, and the web tier gives the start
// up soon after. Below three polls inside that window a start can run out
// with a free instance standing by. It warns and never clamps, like
// warnClaimCadence. Called only with the plane on.
func warnPlanningClaimCadence(cfg session.ClaimLoopConfig, log *slog.Logger) {
	if cfg.Poll*3 > storage.PlanningCallOfferClaimWindow {
		log.Warn("GLYPHOXA_VOICE_CLAIM_POLL is long for Planning Calls: an offer may expire unclaimed (worker_pending)",
			"poll", cfg.Poll, "claim_window", time.Duration(storage.PlanningCallOfferClaimWindow))
	}
}

// newVoiceInstanceID mints this Voice Instance's identity for the claim plane
// (#491): hostname + "-" + the first 8 hex of a fresh uuid, minted once per boot.
// It fences the worker's claim/heartbeat/finish writes and is the natural handle
// the presence-owner election (#492) will reuse. A hostname read failure falls
// back to "voice".
func newVoiceInstanceID() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "voice"
	}
	return host + "-" + uuid.NewString()[:8]
}

// forceLoopback rewrites a listen address to bind 127.0.0.1, preserving the port
// (":8080" → "127.0.0.1:8080", "0.0.0.0:9000" → "127.0.0.1:9000"). GLYPHOXA_DEV_MODE
// pins the host to loopback so a mis-set flag in production is blunted: a
// container port-mapping cannot reach a loopback bind (ADR-0041). Same-host
// processes still can — which is why [devAuthMiddleware] additionally refuses
// requests carrying proxy evidence. An address with no parseable host:port falls
// back to a bare loopback bind.
func forceLoopback(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "127.0.0.1"
	}
	return net.JoinHostPort("127.0.0.1", port)
}

// devSessionTTL bounds the auto-authenticated dev session; [devSessions] re-mints
// an expired (or logged-out) one on the next request, so the TTL is a freshness
// bound, not a lifetime limit for the dev instance.
const devSessionTTL = 24 * time.Hour

// proxyHeaders is the request-header evidence that a reverse proxy forwarded the
// request — the same headers the auth tier itself reads to detect a proxy
// (X-Forwarded-Proto for cookie security, X-Forwarded-For for session audit).
// Dev mode refuses requests carrying any of them: the loopback bind stops
// container port-mappings, but a same-host reverse proxy (or a port-forward)
// still dials 127.0.0.1, and auto-authenticating traffic that provably crossed
// a proxy would hand every proxied visitor the operator console.
var proxyHeaders = []string{"X-Forwarded-For", "X-Forwarded-Proto", "Forwarded"}

// loopbackHost reports whether an HTTP Host header (or the host of an Origin)
// names this machine's loopback interface: localhost, any *.localhost name
// (which browsers resolve to loopback without DNS), or a loopback IP literal.
// The port, if any, is ignored.
func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// loopbackOrigin reports whether an Origin header value names a page served
// from this machine's loopback interface — the dev instance itself, or the
// Vite dev server proxying to it (http://localhost:5173). The opaque origin
// "null" (a sandboxed frame, a file:// page) and anything unparsable are not.
func loopbackOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return loopbackHost(u.Host)
}

// seedDevSession synthesizes the dev operator and issues a real session for it
// (ADR-0041 GLYPHOXA_DEV_MODE). It upserts the fixed synthetic operator
// ([storage.DevOperatorDiscordID]), binds/creates its tenant, and mints a
// session + CSRF token — the same row shape the OAuth callback produces — so the
// existing policy gate (the Connect stack and the guarded mount table, #446)
// accepts the injected
// cookies unchanged (see [devAuthMiddleware]). The store is the same
// auth.OAuthStore the OAuth callback uses; now is injected for tests.
func seedDevSession(ctx context.Context, store auth.OAuthStore, now func() time.Time) (sessionToken, csrfToken string, err error) {
	user, err := store.UpsertUser(ctx, storage.UpsertUserParams{
		DiscordUserID: storage.DevOperatorDiscordID,
		Name:          "Dev Operator",
	})
	if err != nil {
		return "", "", fmt.Errorf("seed dev operator: %w", err)
	}
	if _, err := store.ResolveOperatorTenant(ctx, user.ID); err != nil {
		return "", "", fmt.Errorf("bind dev operator tenant: %w", err)
	}
	sessionToken, err = auth.NewToken()
	if err != nil {
		return "", "", fmt.Errorf("mint dev session token: %w", err)
	}
	csrfToken, err = auth.NewToken()
	if err != nil {
		return "", "", fmt.Errorf("mint dev csrf token: %w", err)
	}
	if _, err := store.CreateSession(ctx, storage.NewSession{
		UserID:    user.ID,
		Token:     sessionToken,
		ExpiresAt: now().Add(devSessionTTL),
		IP:        "127.0.0.1",
		UA:        "glyphoxa-dev-mode",
	}); err != nil {
		return "", "", fmt.Errorf("create dev session: %w", err)
	}
	return sessionToken, csrfToken, nil
}

// devSessions holds the auto-auth dev session and re-mints it when it dies
// (ADR-0041 GLYPHOXA_DEV_MODE). The session is a real DB row, so the SPA's
// Logout button deletes it and the TTL expires it — without re-seeding, either
// would 401 every subsequent request until a process restart. tokens revalidates
// the cached pair per request (one indexed read) and seeds a fresh session when
// it is gone.
type devSessions struct {
	store auth.OAuthStore
	authn auth.Authenticator
	now   func() time.Time

	mu      sync.Mutex
	session string
	csrf    string
}

// tokens returns a currently-valid session/CSRF pair, minting one if the cached
// pair is absent, expired, or logged out.
func (d *devSessions) tokens(ctx context.Context) (session, csrf string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session != "" {
		if _, err := d.authn.AuthenticateSession(ctx, d.session); err == nil {
			return d.session, d.csrf, nil
		}
	}
	session, csrf, err = seedDevSession(ctx, d.store, d.now)
	if err != nil {
		return "", "", err
	}
	d.session, d.csrf = session, csrf
	return session, csrf, nil
}

// devAuthMiddleware makes every request arrive already authenticated as the
// dev operator (ADR-0041 GLYPHOXA_DEV_MODE). It stamps the glyphoxa_session
// cookie (satisfying the session check on both the Connect stack and the
// guarded plain mounts, #446) and BOTH the glyphoxa_csrf cookie AND a matching
// X-CSRF-Token header (satisfying the double-submit CSRF interceptor) onto every
// inbound request, replacing any cookies the client sent. This reuses the whole
// existing gate unchanged — nothing is special-cased downstream. Requests
// carrying proxy evidence ([proxyHeaders]) are refused with 403: they crossed a
// reverse proxy, which the loopback bind alone cannot rule out on the same host.
//
// Two more refusals close the BROWSER as a way in. Because this middleware
// overwrites the cookies and supplies the CSRF header itself, the two defences
// the real gate relies on against a hostile web page — SameSite cookies and
// the double-submit token — do nothing here: any page the developer visits can
// make their browser send requests to 127.0.0.1, and every one arrives
// authenticated.
//
//   - The Host header must name loopback ([loopbackHost]). A DNS-rebinding page
//     (evil.example re-resolved to 127.0.0.1) is same-origin with the dev
//     instance as far as the browser is concerned and could read every
//     response — but its requests still say `Host: evil.example`.
//   - An Origin header, when present, must be a loopback origin
//     ([loopbackOrigin]). Browsers attach Origin to every cross-origin
//     state-changing request, so a cross-site form POST (e.g. to the campaign
//     import) is refused even though it needs no response.
//
// INSECURE for anything but local dev; it is only ever wired behind the loopback
// bind [forceLoopback] forces.
func devAuthMiddleware(d *devSessions, log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range proxyHeaders {
			if r.Header.Get(h) != "" {
				log.Error("GLYPHOXA_DEV_MODE refused a proxied request — dev mode must never sit behind a reverse proxy (ADR-0041)",
					"header", h, "remote", r.RemoteAddr)
				http.Error(w, "GLYPHOXA_DEV_MODE refuses proxied requests (ADR-0041): "+
					"dev mode auto-authenticates every caller and must never be exposed "+
					"through a reverse proxy or port-forward", http.StatusForbidden)
				return
			}
		}
		if !loopbackHost(r.Host) {
			log.Error("GLYPHOXA_DEV_MODE refused a request for a non-loopback Host — possible DNS rebinding (ADR-0041)",
				"host", r.Host, "remote", r.RemoteAddr)
			http.Error(w, "GLYPHOXA_DEV_MODE only answers requests addressed to localhost / 127.0.0.1 (ADR-0041)",
				http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !loopbackOrigin(origin) {
			log.Error("GLYPHOXA_DEV_MODE refused a cross-origin request (ADR-0041)",
				"origin", origin, "remote", r.RemoteAddr)
			http.Error(w, "GLYPHOXA_DEV_MODE refuses cross-origin requests (ADR-0041): "+
				"dev mode auto-authenticates every caller, so only pages served from localhost may call it",
				http.StatusForbidden)
			return
		}
		session, csrf, err := d.tokens(r.Context())
		if err != nil {
			log.Error("GLYPHOXA_DEV_MODE could not (re-)seed the dev session", "error", err)
			http.Error(w, "dev session unavailable", http.StatusInternalServerError)
			return
		}
		r.Header.Del("Cookie")
		r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
		r.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: csrf})
		r.Header.Set("X-CSRF-Token", csrf)
		next.ServeHTTP(w, r)
	})
}

// enableDevMode applies the GLYPHOXA_DEV_MODE opt-out end to end (ADR-0041): it
// forces the listen address to loopback, seeds an auto-auth session for the
// synthetic operator (failing the boot, not the first request, on a broken DB),
// logs a loud insecure-mode warning, and returns the forced address plus a
// wrapper that injects a valid session on every request — re-minting it after a
// logout or TTL expiry. The caller wraps its mounts + SPA root with wrap and
// listens on loopbackAddr. This REPLACES the manual DB-session-insert dev flow.
// INSECURE — never enable in production.
func enableDevMode(ctx context.Context, store auth.OAuthStore, authn auth.Authenticator, addr string, log *slog.Logger, now func() time.Time) (loopbackAddr string, wrap func(http.Handler) http.Handler, err error) {
	loopbackAddr = forceLoopback(addr)
	d := &devSessions{store: store, authn: authn, now: now}
	if _, _, err := d.tokens(ctx); err != nil {
		return "", nil, err
	}
	log.Warn("GLYPHOXA_DEV_MODE ENABLED — INSECURE: every request is auto-authenticated "+
		"as the dev operator and the web API is bound to loopback only; this bypasses "+
		"Discord OAuth and the operator allowlist and MUST NOT be used in production. "+
		"The dev operator claims the seeded Tenant — point dev mode at a throwaway "+
		"database (a later real login takes the Tenant over)",
		"addr", loopbackAddr)
	wrap = func(h http.Handler) http.Handler {
		return devAuthMiddleware(d, log, h)
	}
	return loopbackAddr, wrap, nil
}

// expiredSessionPurger is the housekeeping write [purgeExpiredSessions] needs.
// *storage.Store satisfies it.
type expiredSessionPurger interface {
	PurgeExpiredSessions(ctx context.Context) (int64, error)
}

// sessionPurgeInterval is how often the web tier sweeps expired session rows.
// Sessions live 30 days and are purged a day after they expire, so a daily
// pass keeps the table at "live sessions plus one day".
const sessionPurgeInterval = 24 * time.Hour

// purgeExpiredSessions deletes expired session rows now and then once per
// interval until ctx is cancelled (#643). Nothing else ever removes an expired
// session, and each row carries the IP address and user agent captured at
// login. It runs in every web/all boot — both Admission Modes and dev mode —
// and from every replica: the delete is idempotent. A failure is logged and
// retried on the next tick; it never fails the boot, because an unpurged
// expired row is inert (AuthenticateSession already refuses it).
func purgeExpiredSessions(ctx context.Context, store expiredSessionPurger, interval time.Duration, log *slog.Logger) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		switch purged, err := store.PurgeExpiredSessions(ctx); {
		case err != nil && ctx.Err() == nil:
			log.Warn("purge of expired sessions failed; retrying on the next pass", "err", err)
		case err == nil && purged > 0:
			log.Info("purged expired sessions", "count", purged)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// expiredPairingCodePurger is the housekeeping write [purgeExpiredPairingCodes]
// needs. *storage.Store satisfies it.
type expiredPairingCodePurger interface {
	PurgeExpiredPairingCodes(ctx context.Context) (int64, error)
}

// purgeExpiredPairingCodes deletes expired or redeemed VTT bridge pairing codes
// now and then once per interval until ctx is cancelled (#729). Idempotent
// across replicas and never fails boot.
func purgeExpiredPairingCodes(ctx context.Context, store expiredPairingCodePurger, interval time.Duration, log *slog.Logger) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		switch purged, err := store.PurgeExpiredPairingCodes(ctx); {
		case err != nil && ctx.Err() == nil:
			log.Warn("purge of expired bridge pairing codes failed; retrying on the next pass", "err", err)
		case err == nil && purged > 0:
			log.Info("purged expired bridge pairing codes", "count", purged)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// auditPurger is the housekeeping write [purgeAuditEvents] needs.
// *storage.Store satisfies it.
type auditPurger interface {
	PurgeAuditEventsBefore(ctx context.Context, cutoff time.Time) (int64, error)
}

// defaultAuditRetention is how long an Audit Trail row is kept (ADR-0068):
// 180 days, long enough to answer "who deleted this last season", short
// enough that the client addresses it carries are not kept indefinitely.
// GLYPHOXA_AUDIT_RETENTION (a Go duration, e.g. 2160h) overrides it.
const defaultAuditRetention = 180 * 24 * time.Hour

// purgeAuditEvents deletes Audit Trail rows older than retention now and then
// once per interval until ctx is cancelled. Like the session purge it never
// fails the boot and is idempotent across replicas.
func purgeAuditEvents(ctx context.Context, store auditPurger, retention, interval time.Duration, log *slog.Logger) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		switch purged, err := store.PurgeAuditEventsBefore(ctx, time.Now().Add(-retention)); {
		case err != nil && ctx.Err() == nil:
			log.Warn("purge of old audit events failed; retrying on the next pass", "err", err)
		case err == nil && purged > 0:
			log.Info("purged audit events past retention", "count", purged, "retention", retention.String())
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// terminalJobPruner is the housekeeping write [pruneTerminalJobs] needs (#827).
// *storage.Store satisfies it.
type terminalJobPruner interface {
	PruneTerminalJobsBefore(ctx context.Context, cutoff time.Time) (int64, error)
}

// defaultJobRetention is how long terminal ('done' and 'dead') background job
// rows are kept before periodic housekeeping prunes them (#827): 30 days, long
// enough for dead-letter inspection without letting the job table grow forever.
// GLYPHOXA_JOB_RETENTION (a Go duration, e.g. 720h) overrides it.
const defaultJobRetention = 30 * 24 * time.Hour

// pruneTerminalJobs deletes terminal ('done' and 'dead') job rows older than
// retention now and then once per interval until ctx is cancelled (#827). Like
// the session and audit purgers it never fails boot and is idempotent across
// replicas.
func pruneTerminalJobs(ctx context.Context, store terminalJobPruner, retention, interval time.Duration, log *slog.Logger) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		switch pruned, err := store.PruneTerminalJobsBefore(ctx, time.Now().Add(-retention)); {
		case err != nil && ctx.Err() == nil:
			log.Warn("prune of terminal jobs failed; retrying on the next pass", "err", err)
		case err == nil && pruned > 0:
			log.Info("pruned terminal jobs past retention", "count", pruned, "retention", retention.String())
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// mixedModeGuardStore is the read surface the -mode all mixed-deployment guard
// needs (#483 M3). *storage.Store satisfies it.
type mixedModeGuardStore interface {
	// AnyLiveVoiceSessionIntent reports whether any NON-TERMINAL
	// (pending/claimed/live) claim-plane intent exists.
	AnyLiveVoiceSessionIntent(ctx context.Context) (bool, error)
	// HasPresenceOwner reports whether any presence_owner claim row exists.
	HasPresenceOwner(ctx context.Context) (bool, error)
}

// guardAllModeMixedDeployment enforces the mixed-mode prohibition at -mode all
// boot (#483 M3; previously doc-only in the claim-plane rollout note): an
// all-mode process pointed at a database a split (-mode web + -mode voice)
// deployment is driving would (a) run the BROAD boot reconcile, closing live
// Voice Instances' 'running' rows, and (b) start intent-less sessions that break
// the one-live-per-tenant claim invariant. Signals checked (READ-ONLY, no
// write): any non-terminal voice_session_intents row, or any presence_owner row
// (even a stale one — proof a claim-plane fleet has driven this DB). Either →
// refuse the boot with an actionable message. Terminal-only intent history does
// NOT block: a deployment properly converted from split to all keeps its old
// done/dead/failed rows.
func guardAllModeMixedDeployment(ctx context.Context, s mixedModeGuardStore) error {
	live, err := s.AnyLiveVoiceSessionIntent(ctx)
	if err != nil {
		return fmt.Errorf("all mode: mixed-deployment guard (voice_session_intents): %w", err)
	}
	if live {
		return errors.New("all mode: refusing to start — non-terminal voice_session_intents rows exist, " +
			"so a split (-mode web + -mode voice) deployment is driving this database; -mode all must never " +
			"share a claim-plane database (its broad reconcile closes live workers' sessions and its " +
			"intent-less sessions break the one-live-per-tenant invariant). Stop the split deployment first, " +
			"or point this process at its own database (see docs/devs/2026-07-19-voice-claim-plane-rollout.md)")
	}
	owner, err := s.HasPresenceOwner(ctx)
	if err != nil {
		return fmt.Errorf("all mode: mixed-deployment guard (presence_owner): %w", err)
	}
	if owner {
		return errors.New("all mode: refusing to start — a presence_owner row exists, so a claim-plane voice " +
			"fleet has been driving this database; -mode all must never share it. Stop the -mode voice workers " +
			"and clear the presence_owner row (DELETE FROM presence_owner) if the fleet is truly retired " +
			"(see docs/devs/2026-07-19-voice-claim-plane-rollout.md)")
	}
	return nil
}

// providerConfigReader is the one read the image factory needs. It is an
// interface rather than *storage.Store so the factory's own behaviour — in
// particular WHICH sentinel it returns when no key is configured — is testable
// without a database. That sentinel being untestable is precisely how it came to
// be a value neither consumer recognised (#541 review).
type providerConfigReader interface {
	GetProviderConfigByComponent(ctx context.Context, tenantID uuid.UUID, component storage.Component) (storage.ProviderConfig, error)
}

// newImageFactory builds the image-generator factory both image consumers share:
// Session Highlight enrichment (#311) and generated Maps (#541).
//
// It is ONE closure deliberately. It encodes the ADR-0039 hybrid key policy — a
// saved key needs the cipher (else a loud error, never a silent env fallback), no
// row falls back to GEMINI_API_KEY, neither present is "not configured" — plus
// the ADR-0054 gated resolve that refuses an unentitled tenant BEFORE the env
// fallback can spend the deployment's key. A second copy for the second consumer
// would be a second place for all of that to drift.
//
// The returned sentinel is highlight.ErrImageNotConfigured; mapgen.ErrNotConfigured
// wraps nothing and is matched separately by its own caller, so the two packages
// stay independent while sharing the resolution.
func newImageFactory(store providerConfigReader, cipher *crypto.Cipher, keyEnt llmbuild.PlatformKeyEntitlement) func(context.Context, uuid.UUID) (imagegen.Generator, string, error) {
	return func(fctx context.Context, tenantID uuid.UUID) (imagegen.Generator, string, error) {
		var cfgPtr *storage.ProviderConfig
		cfg, cerr := store.GetProviderConfigByComponent(fctx, tenantID, storage.ComponentImage)
		if cerr == nil {
			cfgPtr = &cfg
		} else if !errors.Is(cerr, storage.ErrNotFound) {
			return nil, "", cerr
		}
		// Gated resolve (ADR-0054 seam (a)): an entitlement refusal errors HERE,
		// before the env fallback below can spend the deployment's GEMINI key.
		key, kerr := llmbuild.ResolveKeyGated(fctx, keyEnt, tenantID, cipher, cfgPtr, storage.ComponentImage)
		if kerr != nil {
			return nil, "", kerr // saved key without cipher = loud error (ADR-0039)
		}
		if key == "" {
			key = os.Getenv(imagegen.APIKeyEnv)
		}
		if key == "" {
			return nil, "", highlight.ErrImageNotConfigured
		}
		model := imagegen.DefaultModel
		if cfgPtr != nil && cfgPtr.Model != "" {
			model = cfgPtr.Model
		}
		return imagegen.NewGemini(key, imagegen.WithModel(model)), model, nil
	}
}

// webSearchBackend reads GLYPHOXA_WEB_SEARCH_BACKEND (ADR-0071): which Search
// Backend serves the Butler's web_search Tool. Blank or "auto" tries Gemini
// first and falls back to Anthropic; "gemini" or "anthropic" pin one backend;
// "off" disables web search for the whole deployment. Any other value is OFF
// and comes back as an error for the caller to log — a typo must not switch a
// paid feature on, and must not stop the process either (the [ttsTransport]
// posture).
func webSearchBackend(getenv func(string) string) (websearch.Backend, error) {
	return websearch.ParseBackend(getenv("GLYPHOXA_WEB_SEARCH_BACKEND"))
}

// newWebSearchKeys builds the per-Tenant Anthropic key resolver for Butler web
// search (ADR-0071). Kept as a wrapper over [newWebSearchKeysFor] so callers
// and tests keep a concise helper.
func newWebSearchKeys(store providerConfigReader, cipher *crypto.Cipher, keyEnt llmbuild.PlatformKeyEntitlement) websearch.KeyResolver {
	return newWebSearchKeysFor(llmanthropic.ProviderID, llmanthropic.APIKeyEnv, store, cipher, keyEnt)
}

// newWebSearchKeysFor builds the per-Tenant key resolver for one Search Backend
// (Gemini or Anthropic, ADR-0071). Web search is NOT a Component: it rides the
// provider's key the deployment or the Tenant already has on the `llm` slot,
// whatever LLM the session speaks with.
//
//  1. The Tenant's active `llm` Provider Config counts only when its provider
//     matches providerID; another provider's row is treated as no row (its key
//     must never be sent to a different vendor).
//  2. The ADR-0039 hybrid key policy and the ADR-0054 gated resolve apply
//     exactly as in [newImageFactory]: a saved key passes ungated (the Tenant's
//     own bill) and needs the cipher (else a loud error, never a silent env
//     fallback); no usable row consults the platform-key entitlement and an
//     unentitled Tenant is refused BEFORE the env fallback can spend the
//     deployment's key.
//  3. An entitled Tenant falls back to apiKeyEnv; neither present is
//     websearch.ErrNotConfigured, the one sentinel for "no search backend".
func newWebSearchKeysFor(providerID, apiKeyEnv string, store providerConfigReader, cipher *crypto.Cipher, keyEnt llmbuild.PlatformKeyEntitlement) websearch.KeyResolver {
	return func(ctx context.Context, tenantID uuid.UUID) (string, error) {
		var cfgPtr *storage.ProviderConfig
		cfg, cerr := store.GetProviderConfigByComponent(ctx, tenantID, storage.ComponentLLM)
		switch {
		case cerr == nil:
			if cfg.Provider == providerID {
				cfgPtr = &cfg
			}
		case !errors.Is(cerr, storage.ErrNotFound):
			return "", cerr
		}
		key, kerr := llmbuild.ResolveKeyGated(ctx, keyEnt, tenantID, cipher, cfgPtr, storage.ComponentLLM)
		if kerr != nil {
			return "", kerr
		}
		if key == "" {
			key = strings.TrimSpace(os.Getenv(apiKeyEnv))
		}
		if key == "" {
			return "", websearch.ErrNotConfigured
		}
		return key, nil
	}
}

// newSoundFactory builds the sound-generator factory Highlight sound
// enrichment uses (#312, ADR-0004 amendment): sound generation rides the
// Tenant's existing `tts` Provider Config when one is saved and uses its key
// iff the configured provider is ElevenLabs — deliberately NOT a new
// Component. A Tenant with no `tts` row (or a keyless "env" placeholder row)
// rides the deployment's Platform Key (ELEVENLABS_API_KEY) behind the
// ADR-0054/0055 entitlement gate, matching live voice TTS, TTS preview,
// newImageFactory, and newWebSearchKeysFor. An explicit non-ElevenLabs `tts`
// provider or no resolvable key is highlight.ErrSoundNotConfigured — the clean
// no-op, no retry, no spend. A saved key needs the cipher (loud error, never a
// silent env fallback); an unentitled Tenant fails with
// llmbuild.ErrNoPlatformKeyEntitlement before the env fallback can spend the
// deployment's ELEVENLABS key.
func newSoundFactory(store providerConfigReader, cipher *crypto.Cipher, keyEnt llmbuild.PlatformKeyEntitlement) highlight.SoundGeneratorFactory {
	return func(fctx context.Context, tenantID uuid.UUID) (soundgen.Generator, error) {
		var cfgPtr *storage.ProviderConfig
		cfg, cerr := store.GetProviderConfigByComponent(fctx, tenantID, storage.ComponentTTS)
		switch {
		case cerr == nil:
			if cfg.Provider != soundelevenlabs.ProviderID {
				return nil, highlight.ErrSoundNotConfigured
			}
			if cfg.CredentialsLast4 != "" && cfg.CredentialsLast4 != llmbuild.EnvPlaceholderLast4 {
				cfgPtr = &cfg
			}
		case !errors.Is(cerr, storage.ErrNotFound):
			return nil, cerr
		}
		key, kerr := llmbuild.ResolveKeyGated(fctx, keyEnt, tenantID, cipher, cfgPtr, storage.ComponentTTS)
		if kerr != nil {
			return nil, kerr // saved key without cipher (ADR-0039) or unentitled platform fallback (ADR-0054)
		}
		if key == "" {
			key = strings.TrimSpace(os.Getenv(soundelevenlabs.APIKeyEnv))
		}
		if key == "" {
			return nil, highlight.ErrSoundNotConfigured
		}
		return soundelevenlabs.New(key), nil
	}
}

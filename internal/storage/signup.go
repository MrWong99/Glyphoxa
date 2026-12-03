package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Signup provisioning (ADR-0055, extended by ADR-0065): one transactional
// write composing the existing auth/billing pieces. Open-mode self-signup and
// an `allowlist` deployment admitting an Access Grant holder both run it. It deliberately never touches
// ResolveOperatorTenant — the claim-earliest-unbound path is exactly what
// ADR-0041's no-TOFU rejection forbids for strangers, so signups are
// CREATE-ONLY: an existing unbound (seed) Tenant stays claimable by an
// allowlisted operator and by no one else.

// ErrUserSuspended reports a signup/login attempt by a suspended user
// (users.suspended_at set, ADR-0055 open-mode revocation). The OAuth callback
// bounces these at the door instead of minting a session the per-request
// re-check would refuse anyway.
var ErrUserSuspended = errors.New("storage: user is suspended")

// SignupParams is the input to ProvisionSignup. Session.UserID is ignored — the
// provision fills it with the upserted user's id.
type SignupParams struct {
	User       UpsertUserParams
	TenantName string
	// PlanSlug is the Plan a freshly founded Tenant is bound to. Empty binds
	// none: an Access Grant holder on an `allowlist` deployment (ADR-0065),
	// which runs with zero Plan rows. Open-mode signup always sets it.
	PlanSlug string
	// PlatformKeys, when non-nil, is the founded Tenant's platform_keys — an
	// Access Grant's choice (ADR-0065). nil leaves the column default, which is
	// what open-mode signup wants: there the Plan decides, not this flag. It
	// never touches a Tenant that already exists.
	PlatformKeys *bool
	Session      NewSession
	// AUPAcceptedAt is when this signup acknowledged the Nutzungsbedingungen +
	// Datenschutzerklärung (#518): the OAuth start carried the acknowledgment
	// and the callback stamps its time here, so users.aup_accepted_at always
	// holds the LATEST acceptance (a returning open-mode login re-acknowledges
	// — the login screen requires the tick every time). The zero value writes
	// nothing; the auth tier refuses ack-less open-mode signups before calling.
	AUPAcceptedAt time.Time
	// Guards, when non-nil, is the Signup Throttle (ADR-0069) a FOUNDING must
	// pass: an open-mode self-signup sets it. nil — a Platform Admin, an Access
	// Grant holder — founds unthrottled. A returning user is never affected.
	Guards *SignupGuards
}

// ErrSignupsPaused reports a founding the Signup Throttle refused (ADR-0069).
// The error is a *SignupsPausedError naming which bound was hit.
var ErrSignupsPaused = errors.New("storage: signups paused")

// Signup Throttle refusal reasons ([SignupsPausedError.Reason]).
const (
	SignupsPausedMaxTenants  = "max_tenants"
	SignupsPausedPerDay      = "per_day"
	SignupsPausedYoungPerDay = "young_per_day"
	SignupsPausedNoFallback  = "no_fallback"
)

// SignupsPausedError is a founding the Signup Throttle refused, and why. It
// matches [ErrSignupsPaused] under errors.Is.
type SignupsPausedError struct {
	// Reason is one of max_tenants, per_day, young_per_day, no_fallback.
	Reason string
}

func (e *SignupsPausedError) Error() string { return "storage: signups paused: " + e.Reason }

// Is makes errors.Is(err, ErrSignupsPaused) hold.
func (e *SignupsPausedError) Is(target error) bool { return target == ErrSignupsPaused }

// SignupGuards is the Signup Throttle (ADR-0069) one founding is checked
// against, inside the signup transaction under one advisory lock. A zero int
// disables that bound.
type SignupGuards struct {
	// MaxTenants bounds the Tenants of the deployment, all of them.
	MaxTenants int
	// MaxFoundingsPerDay bounds foundings in the last 24 hours.
	MaxFoundingsPerDay int
	// MaxYoungFoundingsPerDay bounds foundings by Young Accounts in the last
	// 24 hours. Checked before MaxFoundingsPerDay, so throwaway accounts
	// exhaust their own small budget and cannot close signup for aged ones.
	MaxYoungFoundingsPerDay int
	// MaxTrialGrantsPerDay bounds foundings bound to the signup Plan in the
	// last 24 hours; past it a founding gets the fallback Plan.
	MaxTrialGrantsPerDay int
	// YoungerThan is the trial age floor: an operator account created less
	// than this before its Tenant was founded counts as a Young Account.
	YoungerThan time.Duration
	// Young says the account signing up now is a Young Account.
	Young bool
	// FallbackPlanSlug is the BYOK Plan a Young Account or a signup past the
	// Trial Grant budget is bound to instead. Empty refuses those foundings
	// (no_fallback) rather than granting a trial.
	FallbackPlanSlug string
}

// SignupResult reports what ProvisionSignup did. Created is true when a fresh
// Tenant was founded (a first signup) — the callback uses it to route the user
// into onboarding rather than straight to the app.
type SignupResult struct {
	User    User
	Tenant  Tenant
	Session Session
	Created bool
	// PlanSlug is the Plan a founded Tenant was bound to: the signup Plan, or
	// the Signup Throttle's fallback when TrialDenied.
	PlanSlug string
	// TrialDenied says the Signup Throttle bound the founded Tenant to the
	// fallback Plan instead of granting a trial.
	TrialDenied bool
}

// ProvisionSignup admits a signup in ONE transaction: Discord user upsert →
// bound-tenant lookup → (when none) create-only Tenant founding + Plan bind
// (skipped for an empty PlanSlug) → session mint. All-or-nothing per ADR-0055: a failure at
// any step (most plausibly an unknown or archived default plan slug) leaves no
// user, tenant, subscription, or session behind. A returning signup — the user
// already bound to a Tenant — founds nothing and just refreshes identity +
// mints the session. A suspended user is refused with ErrUserSuspended.
func (s *Store) ProvisionSignup(ctx context.Context, p SignupParams) (SignupResult, error) {
	var res SignupResult
	err := s.InTx(ctx, func(tx *Store) error {
		u, err := tx.UpsertUser(ctx, p.User)
		if err != nil {
			return err
		}
		if u.SuspendedAt != nil {
			return ErrUserSuspended
		}
		if !p.AUPAcceptedAt.IsZero() {
			if _, err := tx.db.Exec(ctx,
				`UPDATE users SET aup_accepted_at = $2, updated_at = now() WHERE id = $1`,
				u.ID, p.AUPAcceptedAt); err != nil {
				return fmt.Errorf("storage: record AUP acceptance: %w", err)
			}
			u.AUPAcceptedAt = &p.AUPAcceptedAt
		}
		res.User = u

		// Already bound? Same lookup as ResolveOperatorTenant's first step —
		// and deliberately ONLY that step (create-only, never claim).
		row := tx.db.QueryRow(ctx,
			`SELECT id, name, created_at, updated_at FROM tenant
			  WHERE operator_user_id = $1 ORDER BY created_at, id LIMIT 1`, u.ID)
		switch err := row.Scan(&res.Tenant.ID, &res.Tenant.Name,
			&res.Tenant.CreatedAt, &res.Tenant.UpdatedAt); {
		case err == nil:
			// Returning signup: nothing to found or bind.
		case errors.Is(err, pgx.ErrNoRows):
			planSlug := p.PlanSlug
			if p.Guards != nil {
				planSlug, err = tx.checkSignupGuards(ctx, *p.Guards, p.PlanSlug)
				if err != nil {
					return err
				}
				res.TrialDenied = planSlug != p.PlanSlug
			}
			row := tx.db.QueryRow(ctx,
				`INSERT INTO tenant (name, operator_user_id) VALUES ($1, $2)
				 RETURNING id, name, created_at, updated_at`, p.TenantName, u.ID)
			if err := row.Scan(&res.Tenant.ID, &res.Tenant.Name,
				&res.Tenant.CreatedAt, &res.Tenant.UpdatedAt); err != nil {
				return fmt.Errorf("storage: found signup tenant: %w", err)
			}
			if p.PlatformKeys != nil {
				if _, err := tx.db.Exec(ctx,
					`UPDATE tenant SET platform_keys = $2 WHERE id = $1`,
					res.Tenant.ID, *p.PlatformKeys); err != nil {
					return fmt.Errorf("storage: set signup tenant platform keys: %w", err)
				}
			}
			// SetTenantPlan's internal InTx flattens into this transaction, so
			// its failure rolls back the founding above too.
			if planSlug != "" {
				if _, err := tx.SetTenantPlan(ctx, res.Tenant.ID, planSlug); err != nil {
					return fmt.Errorf("storage: bind signup plan %q: %w", planSlug, err)
				}
			}
			res.PlanSlug = planSlug
			res.Created = true
		default:
			return fmt.Errorf("storage: signup bound-tenant lookup: %w", err)
		}

		sess := p.Session
		sess.UserID = u.ID
		res.Session, err = tx.CreateSession(ctx, sess)
		return err
	})
	if err != nil {
		return SignupResult{}, err
	}
	return res, nil
}

// Signup Throttle counts (ADR-0069). Each window is the last 24 hours.
const (
	tenantsSQL     = `SELECT count(*) FROM tenant`
	foundingsSQL   = `SELECT count(*) FROM tenant WHERE created_at > now() - interval '24 hours'`
	trialGrantsSQL = `SELECT count(*) FROM tenant_subscription
 WHERE plan_slug = $1 AND started_at > now() - interval '24 hours'`
	// youngFoundingsSQL counts foundings by Young Accounts: an operator whose
	// Discord snowflake says the account was created less than $1 seconds
	// before the Tenant was, or whose id is no snowflake (unknown age). No
	// column records youth, so the count reads it back from the id the same way
	// auth.DiscordAccountCreatedAt does; numeric arithmetic keeps a 19-digit id
	// clear of bigint overflow.
	youngFoundingsSQL = `SELECT count(*) FROM tenant t JOIN users u ON u.id = t.operator_user_id
 WHERE t.created_at > now() - interval '24 hours'
   AND CASE WHEN u.discord_user_id ~ '^[0-9]{1,19}$'
            THEN to_timestamp((floor(u.discord_user_id::numeric / 4194304) + 1420070400000) / 1000.0)
                 > t.created_at - make_interval(secs => $1::double precision)
            ELSE true END`
)

// SignupStats is what the Signup Throttle counts right now: total Tenants,
// and the last 24 hours' foundings, Young Account foundings and Trial Grants.
type SignupStats struct {
	Tenants           int
	Foundings24h      int
	YoungFoundings24h int
	TrialGrants24h    int
}

// SignupStats reads the Signup Throttle's counts (ADR-0069) for the operator,
// with youngerThan as the trial age floor and trialPlanSlug as the signup
// Plan whose new subscriptions are Trial Grants.
func (s *Store) SignupStats(ctx context.Context, youngerThan time.Duration, trialPlanSlug string) (SignupStats, error) {
	var st SignupStats
	var err error
	if st.Tenants, err = s.count(ctx, tenantsSQL); err != nil {
		return SignupStats{}, err
	}
	if st.Foundings24h, err = s.count(ctx, foundingsSQL); err != nil {
		return SignupStats{}, err
	}
	if st.YoungFoundings24h, err = s.count(ctx, youngFoundingsSQL, youngerThan.Seconds()); err != nil {
		return SignupStats{}, err
	}
	if st.TrialGrants24h, err = s.count(ctx, trialGrantsSQL, trialPlanSlug); err != nil {
		return SignupStats{}, err
	}
	return st, nil
}

func (s *Store) count(ctx context.Context, sql string, args ...any) (int, error) {
	var n int
	if err := s.db.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("storage: signup throttle count: %w", err)
	}
	return n, nil
}

// isTrialPlan reports whether binding slug is a Trial Grant: the Plan runs on
// Platform Keys. Only such a founding can be moved to the fallback; a BYOK
// signup Plan costs the deployment nothing and is never downgraded. An unknown
// slug is no trial here — the bind after it reports ErrNotFound.
func (s *Store) isTrialPlan(ctx context.Context, slug string) (bool, error) {
	var keySource string
	err := s.db.QueryRow(ctx, `SELECT key_source FROM plan WHERE slug = $1`, slug).Scan(&keySource)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("storage: signup plan key source: %w", err)
	}
	return keySource == "platform", nil
}

// signupThrottleLock is the advisory-lock key serialising every throttled
// founding, so concurrent signups cannot all pass the same count (ADR-0069).
const signupThrottleLock = 685001

// checkSignupGuards runs the Signup Throttle for one founding inside the
// signup transaction and returns the Plan slug to bind: the signup Plan, or
// the fallback. It refuses with a *SignupsPausedError. Order matters: the
// Young Account budget is checked before the general one, so throwaway
// accounts exhaust only their own.
func (s *Store) checkSignupGuards(ctx context.Context, g SignupGuards, planSlug string) (string, error) {
	if _, err := s.db.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, signupThrottleLock); err != nil {
		return "", fmt.Errorf("storage: signup throttle lock: %w", err)
	}
	type bound struct {
		on     bool
		max    int
		reason string
		sql    string
		args   []any
	}
	for _, b := range []bound{
		{g.MaxTenants > 0, g.MaxTenants, SignupsPausedMaxTenants, tenantsSQL, nil},
		{g.Young && g.MaxYoungFoundingsPerDay > 0, g.MaxYoungFoundingsPerDay, SignupsPausedYoungPerDay,
			youngFoundingsSQL, []any{g.YoungerThan.Seconds()}},
		{g.MaxFoundingsPerDay > 0, g.MaxFoundingsPerDay, SignupsPausedPerDay, foundingsSQL, nil},
	} {
		if !b.on {
			continue
		}
		n, err := s.count(ctx, b.sql, b.args...)
		if err != nil {
			return "", err
		}
		if n >= b.max {
			return "", &SignupsPausedError{Reason: b.reason}
		}
	}

	trial, err := s.isTrialPlan(ctx, planSlug)
	if err != nil || !trial {
		return planSlug, err
	}
	deny := g.Young
	if !deny && g.MaxTrialGrantsPerDay > 0 {
		n, err := s.count(ctx, trialGrantsSQL, planSlug)
		if err != nil {
			return "", err
		}
		deny = n >= g.MaxTrialGrantsPerDay
	}
	if !deny {
		return planSlug, nil
	}
	if g.FallbackPlanSlug == "" {
		return "", &SignupsPausedError{Reason: SignupsPausedNoFallback}
	}
	return g.FallbackPlanSlug, nil
}

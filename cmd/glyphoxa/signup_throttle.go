package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Signup Throttle defaults (ADR-0069): the bounds on open-mode Tenant
// foundings a deployment gets unless the operator sets the env.
const (
	defaultMaxTenants         = 150
	defaultSignupsPerDay      = 25
	defaultYoungSignupsPerDay = 5
	defaultTrialGrantsPerDay  = 10
	defaultTrialMinAccountAge = 30 * 24 * time.Hour
)

// signupPolicyFromEnv reads the Signup Throttle (ADR-0069). An explicit 0
// disables a bound; a blank, unparsable or negative value keeps the default.
// The fallback Plan has no default: the chart and install.sh set the BYOK
// launch Plan. TrialGuarded is filled by [signupThrottlePreflight].
func signupPolicyFromEnv(getenv func(string) string) auth.SignupPolicy {
	return auth.SignupPolicy{
		MaxTenants:         envCeiling(getenv, "GLYPHOXA_MAX_TENANTS", defaultMaxTenants),
		PerDay:             envCeiling(getenv, "GLYPHOXA_SIGNUPS_PER_DAY", defaultSignupsPerDay),
		YoungPerDay:        envCeiling(getenv, "GLYPHOXA_YOUNG_SIGNUPS_PER_DAY", defaultYoungSignupsPerDay),
		TrialGrantsPerDay:  envCeiling(getenv, "GLYPHOXA_TRIAL_GRANTS_PER_DAY", defaultTrialGrantsPerDay),
		TrialMinAccountAge: envDurationOrZero(getenv, "GLYPHOXA_TRIAL_MIN_ACCOUNT_AGE", defaultTrialMinAccountAge),
		FallbackPlanSlug:   strings.TrimSpace(getenv("GLYPHOXA_SIGNUP_FALLBACK_PLAN_SLUG")),
	}
}

// envDurationOrZero is envDuration where an explicit zero is honoured as
// "off" rather than replaced by the default.
func envDurationOrZero(getenv func(string) string, key string, def time.Duration) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(getenv(key)))
	if err != nil || d < 0 {
		return def
	}
	return d
}

// signupThrottlePreflight is the `open`-mode boot gate on the Signup
// Throttle's fallback Plan (ADR-0069), run after [signupPlanPreflight]. A set
// GLYPHOXA_SIGNUP_FALLBACK_PLAN_SLUG must name a live BYOK Plan, else the boot
// refuses: a founding moved to it must cost the deployment nothing, and a bad
// slug would fail every downgraded signup after OAuth. It marks the policy
// trial-guarded when the signup Plan runs on Platform Keys; such a deployment
// without a fallback refuses every founding that may not have a trial, which
// is allowed but warned about.
func signupThrottlePreflight(ctx context.Context, plans signupPlanGetter, signupSlug string, pol *auth.SignupPolicy, log *slog.Logger) error {
	signup, err := plans.GetPlanBySlug(ctx, strings.TrimSpace(signupSlug))
	if err != nil {
		return fmt.Errorf("web: signup-throttle preflight: signup plan %q: %w", signupSlug, err)
	}
	pol.TrialGuarded = signup.KeySource == "platform"

	if pol.FallbackPlanSlug == "" {
		if pol.TrialGuarded {
			log.Warn("signup plan runs on Platform Keys but GLYPHOXA_SIGNUP_FALLBACK_PLAN_SLUG is unset: "+
				"Young Accounts and signups past the daily Trial Grant budget will be refused, not moved to BYOK (ADR-0069)",
				"signup_plan", signup.Slug)
		}
		return nil
	}
	fb, err := plans.GetPlanBySlug(ctx, pol.FallbackPlanSlug)
	if errors.Is(err, storage.ErrNotFound) {
		return fmt.Errorf("open admission mode refuses to boot (ADR-0069): GLYPHOXA_SIGNUP_FALLBACK_PLAN_SLUG "+
			"%q matches no synced plan — run `glyphoxa billing plans-sync` with a catalog containing it", pol.FallbackPlanSlug)
	}
	if err != nil {
		return fmt.Errorf("web: signup-throttle preflight: %w", err)
	}
	if fb.Archived {
		return fmt.Errorf("open admission mode refuses to boot (ADR-0069): fallback plan %q is archived — "+
			"revive it or point GLYPHOXA_SIGNUP_FALLBACK_PLAN_SLUG at a live BYOK plan", fb.Slug)
	}
	if fb.KeySource != "byok" {
		return fmt.Errorf("open admission mode refuses to boot (ADR-0069): fallback plan %q has key_source %q — "+
			"GLYPHOXA_SIGNUP_FALLBACK_PLAN_SLUG must name a byok plan", fb.Slug, fb.KeySource)
	}
	return nil
}

// managementMounts finds the Signup Throttle counters by asserting the
// recorder; this keeps that assertion from silently failing.
var _ auth.SignupMetrics = (*observe.PrometheusRecorder)(nil)

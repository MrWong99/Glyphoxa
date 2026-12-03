package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestSignupPolicyFromEnv pins the Signup Throttle defaults (ADR-0069) and
// that an explicit 0 disables a bound while garbage falls back to the default.
func TestSignupPolicyFromEnv(t *testing.T) {
	env := func(kv map[string]string) func(string) string {
		return func(k string) string { return kv[k] }
	}
	got := signupPolicyFromEnv(env(nil))
	want := auth.SignupPolicy{
		MaxTenants: 150, PerDay: 25, YoungPerDay: 5, TrialGrantsPerDay: 10,
		TrialMinAccountAge: 720 * time.Hour,
	}
	if got != want {
		t.Fatalf("defaults = %+v, want %+v", got, want)
	}

	got = signupPolicyFromEnv(env(map[string]string{
		"GLYPHOXA_MAX_TENANTS":               "0",
		"GLYPHOXA_SIGNUPS_PER_DAY":           "40",
		"GLYPHOXA_YOUNG_SIGNUPS_PER_DAY":     "nope",
		"GLYPHOXA_TRIAL_GRANTS_PER_DAY":      "-3",
		"GLYPHOXA_TRIAL_MIN_ACCOUNT_AGE":     "0",
		"GLYPHOXA_SIGNUP_FALLBACK_PLAN_SLUG": " byok-free ",
	}))
	want = auth.SignupPolicy{
		MaxTenants: 0, PerDay: 40, YoungPerDay: 5, TrialGrantsPerDay: 10,
		TrialMinAccountAge: 0, FallbackPlanSlug: "byok-free",
	}
	if got != want {
		t.Fatalf("overrides = %+v, want %+v", got, want)
	}
}

// TestSignupThrottlePreflight pins the open-mode boot gate on the fallback
// Plan: behind a platform-keyed signup Plan a set fallback must be a live BYOK
// Plan, else the boot refuses; without a fallback that is only a warning
// (those signups will be refused). Behind a BYOK signup Plan the fallback is
// never used, so a bad one is only warned about and dropped — an upgrade that
// carries the chart's default never refuses the boot over it.
func TestSignupThrottlePreflight(t *testing.T) {
	ctx := context.Background()
	plans := &fakePlanGetter{plans: map[string]storage.Plan{
		"byok-free":  {Slug: "byok-free", KeySource: "byok"},
		"trial":      {Slug: "trial", KeySource: "platform"},
		"old-byok":   {Slug: "old-byok", KeySource: "byok", Archived: true},
		"also-trial": {Slug: "also-trial", KeySource: "platform"},
	}}
	run := func(signup, fallback string) (auth.SignupPolicy, string, error) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		p := auth.SignupPolicy{FallbackPlanSlug: fallback}
		err := signupThrottlePreflight(ctx, plans, signup, &p, log)
		return p, buf.String(), err
	}

	if p, _, err := run("trial", "byok-free"); err != nil || p.FallbackPlanSlug != "byok-free" {
		t.Fatalf("platform signup + BYOK fallback = %+v, %v; want the fallback kept, nil", p, err)
	}
	if _, logs, err := run("byok-free", ""); err != nil || strings.Contains(logs, "WARN") {
		t.Fatalf("BYOK signup, no fallback = %v, logs %q; want nil and no warning", err, logs)
	}
	for _, fallback := range []string{"nope", "old-byok", "also-trial"} {
		p, logs, err := run("byok-free", fallback)
		if err != nil || p.FallbackPlanSlug != "" || !strings.Contains(logs, "WARN") {
			t.Errorf("BYOK signup, fallback %q = %+v, %v, logs %q; want nil, the fallback dropped and a WARN", fallback, p, err, logs)
		}
	}
	if _, logs, err := run("trial", ""); err != nil || !strings.Contains(logs, "WARN") ||
		!strings.Contains(logs, "GLYPHOXA_SIGNUP_FALLBACK_PLAN_SLUG") {
		t.Fatalf("platform signup, no fallback = %v, logs %q; want nil and a WARN naming the env var", err, logs)
	}
	for fallback, want := range map[string]string{
		"nope":       "plans-sync",
		"old-byok":   "archived",
		"also-trial": "byok",
	} {
		if _, _, err := run("trial", fallback); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("fallback %q = %v, want a refusal mentioning %q", fallback, err, want)
		}
	}
}

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// runBillingSignups is `glyphoxa billing signups` (ADR-0069): the Signup
// Throttle's counts right now against the caps this environment configures,
// so the operator can see a pause and which env value lifts it.
func runBillingSignups(ctx context.Context, st *storage.Store) error {
	pol := signupPolicyFromEnv(os.Getenv)
	stats, err := st.SignupStats(ctx, pol.TrialMinAccountAge, strings.TrimSpace(os.Getenv("GLYPHOXA_SIGNUP_PLAN_SLUG")))
	if err != nil {
		return err
	}
	writeSignupStats(os.Stdout, stats, pol)
	return nil
}

// writeSignupStats prints one line per Signup Throttle bound: the count, the
// cap ("off" when 0), the env var that sets it, and a flag when the bound is
// reached — PAUSED for a bound that refuses foundings, FALLBACK for the Trial
// Grant budget, past which signups land on the fallback Plan.
func writeSignupStats(w io.Writer, s storage.SignupStats, p auth.SignupPolicy) {
	line := func(name string, n, limit int, env, flag string) {
		capText := "off"
		if limit > 0 {
			capText = fmt.Sprintf("/ %d", limit)
		}
		mark := ""
		if limit > 0 && n >= limit {
			mark = "  " + flag
		}
		fmt.Fprintf(w, "%-24s %6d %-8s (%s)%s\n", name, n, capText, env, mark)
	}
	line("tenants", s.Tenants, p.MaxTenants, "GLYPHOXA_MAX_TENANTS", "PAUSED")
	line("foundings 24h", s.Foundings24h, p.PerDay, "GLYPHOXA_SIGNUPS_PER_DAY", "PAUSED")
	line("young foundings 24h", s.YoungFoundings24h, p.YoungPerDay, "GLYPHOXA_YOUNG_SIGNUPS_PER_DAY", "PAUSED")
	line("trial grants 24h", s.TrialGrants24h, p.TrialGrantsPerDay, "GLYPHOXA_TRIAL_GRANTS_PER_DAY", "FALLBACK")
}

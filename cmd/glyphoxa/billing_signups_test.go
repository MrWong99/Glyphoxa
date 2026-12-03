package main

import (
	"bytes"
	"regexp"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestWriteSignupStats pins `glyphoxa billing signups`: one line per Signup
// Throttle bound with today's count against the cap, "off" for a disabled
// bound, and the bound that is pausing signups flagged.
func TestWriteSignupStats(t *testing.T) {
	var buf bytes.Buffer
	writeSignupStats(&buf,
		storage.SignupStats{Tenants: 150, Foundings24h: 3, YoungFoundings24h: 1, TrialGrants24h: 2},
		auth.SignupPolicy{MaxTenants: 150, PerDay: 25, YoungPerDay: 0, TrialGrantsPerDay: 10, FallbackPlanSlug: "byok-free"}, true)
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("output = %q, want 5 lines", buf.String())
	}
	for i, want := range [][]string{
		{"tenants", "150", "/ 150", "PAUSED", "GLYPHOXA_MAX_TENANTS"},
		{"foundings", "3", "/ 25", "GLYPHOXA_SIGNUPS_PER_DAY"},
		{"young", "1", "off", "GLYPHOXA_YOUNG_SIGNUPS_PER_DAY"},
		{"trial grants", "2", "/ 10", "GLYPHOXA_TRIAL_GRANTS_PER_DAY"},
	} {
		for _, w := range want {
			if !strings.Contains(lines[i], w) {
				t.Errorf("line %d = %q, want it to contain %q", i, lines[i], w)
			}
		}
	}
	if strings.Count(buf.String(), "PAUSED") != 1 {
		t.Errorf("output = %q, want exactly the tenants bound flagged", buf.String())
	}
}

// TestWriteSignupStats_TrialRowFollowsSignupPlan pins the Trial Grant and
// fallback lines: behind a BYOK signup Plan nothing is a Trial Grant and
// nothing falls back, so neither row reads as a budget or flags FALLBACK;
// behind a platform-keyed one the fallback Plan is named, or its absence is
// called out as refusing signups.
func TestWriteSignupStats_TrialRowFollowsSignupPlan(t *testing.T) {
	stats := storage.SignupStats{TrialGrants24h: 10}
	run := func(p auth.SignupPolicy, trial bool) string {
		var buf bytes.Buffer
		writeSignupStats(&buf, stats, p, trial)
		return buf.String()
	}

	byok := run(auth.SignupPolicy{TrialGrantsPerDay: 10, FallbackPlanSlug: "byok-free"}, false)
	if strings.Contains(byok, "FALLBACK") || !strings.Contains(byok, "n/a (signup plan is byok)") {
		t.Errorf("BYOK signup plan output = %q, want the trial row n/a and no FALLBACK flag", byok)
	}

	trial := run(auth.SignupPolicy{TrialGrantsPerDay: 10, FallbackPlanSlug: "byok-free"}, true)
	if !strings.Contains(trial, "FALLBACK") || !regexp.MustCompile(`fallback plan\s+byok-free`).MatchString(trial) {
		t.Errorf("trial signup plan output = %q, want FALLBACK flagged and the fallback plan named", trial)
	}

	none := run(auth.SignupPolicy{TrialGrantsPerDay: 10}, true)
	if !strings.Contains(none, "none: REFUSING") {
		t.Errorf("trial signup plan without a fallback output = %q, want it called out as refusing", none)
	}
}

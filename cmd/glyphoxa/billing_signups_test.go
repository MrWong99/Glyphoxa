package main

import (
	"bytes"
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
		auth.SignupPolicy{MaxTenants: 150, PerDay: 25, YoungPerDay: 0, TrialGrantsPerDay: 10})
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("output = %q, want 4 lines", buf.String())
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

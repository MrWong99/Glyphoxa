package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestRateLimitConfigFromEnv(t *testing.T) {
	t.Parallel()
	def := limits.DefaultConfig()
	cases := []struct {
		name      string
		env       map[string]string
		wantOn    bool
		wantWrite limits.Rate
		wantWarn  bool
	}{
		{"default on", nil, true, def.Actor[limits.ClassWrite], false},
		{"off", map[string]string{"GLYPHOXA_RATE_LIMIT": "off"}, false, def.Actor[limits.ClassWrite], false},
		{"explicit on", map[string]string{"GLYPHOXA_RATE_LIMIT": "on"}, true, def.Actor[limits.ClassWrite], false},
		{"dev mode forces off", map[string]string{"GLYPHOXA_DEV_MODE": "1", "GLYPHOXA_RATE_LIMIT": "on"}, false, def.Actor[limits.ClassWrite], false},
		{"scale", map[string]string{"GLYPHOXA_RATE_LIMIT_SCALE": "2"}, true, limits.Rate{PerMinute: 120, Burst: 240}, false},
		{"bad switch stays on", map[string]string{"GLYPHOXA_RATE_LIMIT": "maybe"}, true, def.Actor[limits.ClassWrite], true},
		{"bad scale is 1", map[string]string{"GLYPHOXA_RATE_LIMIT_SCALE": "-3"}, true, def.Actor[limits.ClassWrite], true},
		{"garbage scale is 1", map[string]string{"GLYPHOXA_RATE_LIMIT_SCALE": "lots"}, true, def.Actor[limits.ClassWrite], true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, on, warns := rateLimitConfigFromEnv(envOf(tc.env))
			if on != tc.wantOn {
				t.Errorf("on = %v, want %v", on, tc.wantOn)
			}
			if got := cfg.Actor[limits.ClassWrite]; got != tc.wantWrite {
				t.Errorf("write rate = %+v, want %+v", got, tc.wantWrite)
			}
			if (len(warns) > 0) != tc.wantWarn {
				t.Errorf("warnings = %v, want any=%v", warns, tc.wantWarn)
			}
		})
	}
}

// TestPlainMountClass pins the Rate Limit Class of the plain mounts
// (ADR-0069) on the rows handed to the guard: the two imports are import, the
// export heavy, the rest by method (zero). The three named patterns must be
// real mounts, so a renamed route cannot silently fall back to zero on both
// sides.
func TestPlainMountClass(t *testing.T) {
	t.Parallel()
	want := map[string]limits.Class{
		importMountPattern:        limits.ClassImport,
		foundryImportMountPattern: limits.ClassImport,
		exportMountPattern:        limits.ClassHeavy,
	}
	for pattern := range want {
		if _, ok := plainMountPolicy[pattern]; !ok {
			t.Errorf("%s is not a plain mount", pattern)
		}
	}
	handlers := make(map[string]http.Handler, len(plainMountPolicy))
	for pattern := range plainMountPolicy {
		handlers[pattern] = http.NotFoundHandler()
	}
	rows := plainMountRows(handlers)
	if len(rows) != len(plainMountPolicy) {
		t.Fatalf("%d rows, want %d", len(rows), len(plainMountPolicy))
	}
	for _, row := range rows {
		if row.Class != want[row.Pattern] {
			t.Errorf("%s: class %v, want %v", row.Pattern, row.Class, want[row.Pattern])
		}
	}
}

// TestManagementMounts_EveryMountIsIPGuarded: every mount the web tier
// serves — the seven Connect services, every guarded plain mount and both
// OAuth redirects — refuses a client past its per-address budget BEFORE
// anything else runs, and the OAuth callback also has a process-wide budget.
func TestManagementMounts_EveryMountIsIPGuarded(t *testing.T) {
	// A tiny scale makes every burst 1. Not parallel: t.Setenv.
	t.Setenv("GLYPHOXA_RATE_LIMIT", "on")
	t.Setenv("GLYPHOXA_DEV_MODE", "")
	t.Setenv("GLYPHOXA_RATE_LIMIT_SCALE", "0.0001")
	store, log := storage.New(nil), slog.New(slog.DiscardHandler)
	sessions := session.NewIntentControl(store, log, session.IntentControlConfig{})
	mounts := managementMounts(t.Context(), store, nil, nil, nil, log,
		sessions, nil, nil, nil, nil, nil, nil, nil, nil, "", auth.AdmissionAllowlist, auth.PlatformAdmins{}, "", auth.SignupPolicy{}, nil,
		newOffSessionMetering(auth.AdmissionAllowlist, store, log), llmbuild.DeploymentDefault{})

	if len(mounts) < 7+len(plainMountPolicy)+2 {
		t.Fatalf("only %d mounts", len(mounts))
	}
	for i, m := range mounts {
		method, path, ok := strings.Cut(m.Path, " ")
		if !ok {
			method, path = http.MethodPost, m.Path
		}
		path = strings.ReplaceAll(path, "{id}", "00000000-0000-0000-0000-000000000001")
		if strings.HasSuffix(path, "/") {
			path += "Anything"
		}
		peer := fmt.Sprintf("203.0.113.%d:4000", i+1)
		send := func() int {
			req := httptest.NewRequest(method, path, strings.NewReader("{}"))
			req.RemoteAddr = peer
			rec := httptest.NewRecorder()
			m.Handler.ServeHTTP(rec, req)
			return rec.Code
		}
		if code := send(); code == http.StatusTooManyRequests {
			t.Errorf("%s: the first request was already refused", m.Path)
			continue
		}
		if code := send(); code != http.StatusTooManyRequests {
			t.Errorf("%s: a second request from one address past a burst of 1 = %d, want 429", m.Path, code)
		}
	}

	// The callback's process-wide budget: a fresh address is refused too.
	for _, m := range mounts {
		if m.Path != "/auth/discord/callback" {
			continue
		}
		req := httptest.NewRequest(http.MethodGet, m.Path, nil)
		req.RemoteAddr = "198.51.100.200:1"
		rec := httptest.NewRecorder()
		m.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			t.Errorf("callback from a fresh address after the global burst = %d, want 429", rec.Code)
		}
	}
}

func TestManagementMounts_RateLimitOffIsUnguarded(t *testing.T) {
	t.Setenv("GLYPHOXA_RATE_LIMIT", "off")
	t.Setenv("GLYPHOXA_RATE_LIMIT_SCALE", "0.0001")
	store, log := storage.New(nil), slog.New(slog.DiscardHandler)
	sessions := session.NewIntentControl(store, log, session.IntentControlConfig{})
	mounts := managementMounts(t.Context(), store, nil, nil, nil, log,
		sessions, nil, nil, nil, nil, nil, nil, nil, nil, "", auth.AdmissionAllowlist, auth.PlatformAdmins{}, "", auth.SignupPolicy{}, nil,
		newOffSessionMetering(auth.AdmissionAllowlist, store, log), llmbuild.DeploymentDefault{})
	for _, m := range mounts {
		if m.Path != "/auth/discord/login" {
			continue
		}
		for range 3 {
			req := httptest.NewRequest(http.MethodGet, m.Path, nil)
			rec := httptest.NewRecorder()
			m.Handler.ServeHTTP(rec, req)
			if rec.Code == http.StatusTooManyRequests {
				t.Fatal("GLYPHOXA_RATE_LIMIT=off still limited the login mount")
			}
		}
	}
}

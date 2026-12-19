package session_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
)

// TestControlFailureRoundtrip covers sequence (4): the three typed control
// refusals cross the plane as coded last_error strings and decode back to the
// SAME sentinel, so both deployment shapes surface identical errors.
func TestControlFailureRoundtrip(t *testing.T) {
	for _, sentinel := range []error{
		session.ErrNoActiveSession,
		session.ErrAgentNotInCampaign,
		session.ErrButlerVoiceless,
	} {
		encoded := session.EncodeControlFailure(fmt.Errorf("wrap: %w", sentinel))
		got, ok := session.DecodeControlFailure(encoded)
		if !ok || !errors.Is(got, sentinel) {
			t.Errorf("roundtrip(%v) = (%v, %v), want the sentinel back", sentinel, got, ok)
		}
	}
}

// TestControlFailureUnknown: an untyped error encodes as its raw message (no
// code) and decodes to ok=false — the requester surfaces it verbatim.
func TestControlFailureUnknown(t *testing.T) {
	encoded := session.EncodeControlFailure(errors.New("tts provider exploded"))
	if encoded != "tts provider exploded" {
		t.Fatalf("encoded unknown = %q, want the raw message", encoded)
	}
	if got, ok := session.DecodeControlFailure(encoded); ok || got != nil {
		t.Fatalf("decode unknown = (%v, %v), want (nil, false)", got, ok)
	}
}

// TestStartFailure_PlatformBudget (#685): the ceiling refusal crosses the
// claim plane under its own code, and the decoded value is still an exhausted
// allowance AND the ceiling, so split mode maps it like all mode.
func TestStartFailure_PlatformBudget(t *testing.T) {
	encoded := session.EncodeStartFailure(session.ErrPlatformBudgetExhausted)
	if !strings.HasPrefix(encoded, "code=platform_budget_exhausted:") {
		t.Fatalf("encoded = %q, want the platform_budget_exhausted code", encoded)
	}
	got, ok := session.DecodeStartFailure(encoded)
	if !ok || !errors.Is(got, session.ErrAllowanceExhausted) || !errors.Is(got, spend.ErrPlatformCeiling) {
		t.Fatalf("decoded = (%v, %v), want both sentinels", got, ok)
	}
	if plain := session.EncodeStartFailure(session.ErrAllowanceExhausted); !strings.HasPrefix(plain, "code=allowance_exhausted:") {
		t.Fatalf("plain allowance encoded = %q, want allowance_exhausted", plain)
	}
}

// TestStartFailure_PlanningCodes: the two refusals a Planning Call adds to the
// claim plane cross it under their own codes and decode to the same sentinel:
// a worker that already hosts the Tenant's call, and a start no worker took in
// time.
func TestStartFailure_PlanningCodes(t *testing.T) {
	for code, sentinel := range map[string]error{
		"planning_call_active": session.ErrPlanningCallActive,
		"worker_pending":       session.ErrIntentPending,
	} {
		encoded := session.EncodeStartFailure(fmt.Errorf("wrap: %w", sentinel))
		if !strings.HasPrefix(encoded, "code="+code+":") {
			t.Errorf("encoded %v = %q, want the %s code", sentinel, encoded, code)
		}
		got, ok := session.DecodeStartFailure(encoded)
		if !ok || !errors.Is(got, sentinel) {
			t.Errorf("roundtrip(%v) = (%v, %v), want the sentinel back", sentinel, got, ok)
		}
	}
}

// TestStartFailure_EarlierCodesKeepTheirSentinel: adding codes moved none of
// the ones a released binary writes.
func TestStartFailure_EarlierCodesKeepTheirSentinel(t *testing.T) {
	for code, sentinel := range map[string]error{
		"session_active":              session.ErrSessionActive,
		"session_limit":               session.ErrSessionLimit,
		"discord_not_configured":      session.ErrDiscordNotConfigured,
		"discord_token_missing":       session.ErrDiscordTokenMissing,
		"discord_token_undecryptable": session.ErrDiscordTokenUndecryptable,
		"voice_unavailable":           session.ErrVoiceUnavailable,
		"platform_budget_exhausted":   session.ErrPlatformBudgetExhausted,
		"allowance_exhausted":         session.ErrAllowanceExhausted,
		"manager_closed":              session.ErrManagerClosed,
	} {
		if encoded := session.EncodeStartFailure(sentinel); !strings.HasPrefix(encoded, "code="+code+":") {
			t.Errorf("encoded %v = %q, want the %s code", sentinel, encoded, code)
		}
		if got, ok := session.DecodeStartFailure("code=" + code + ": x"); !ok || !errors.Is(got, sentinel) {
			t.Errorf("decode %s = (%v, %v), want %v", code, got, ok, sentinel)
		}
	}
}

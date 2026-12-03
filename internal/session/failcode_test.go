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

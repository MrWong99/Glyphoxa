package session

import (
	"errors"
	"strings"

	"github.com/MrWong99/Glyphoxa/internal/recording"
)

// Start-precondition fail codes (#483 M4). In a split deployment a worker's
// Manager.Start refusal crosses the claim plane as intent.last_error — a plain
// string — so the typed sentinels (ErrDiscordNotConfigured, allowance exhausted,
// …) used to flatten into IntentControl's generic fmt.Errorf and the RPC's
// default CodeInternal "internal error", losing the actionable guidance the
// -mode all path gives. EncodeStartFailure stamps a stable machine-parseable
// prefix ("code=<code>: <message>") onto the recorded last_error, and
// DecodeStartFailure re-maps it to the same sentinel so both deployment shapes
// produce identical connect codes and messages. The codes are part of the
// claim-plane record: rename only with a migration story.
const failCodePrefix = "code="

// startFailCodes pairs each typed Start refusal with its durable code. Ordered
// list (not a map) so encode/decode are deterministic.
var startFailCodes = []struct {
	code string
	err  error
}{
	{"session_active", ErrSessionActive},
	{"session_limit", ErrSessionLimit},
	{"discord_not_configured", ErrDiscordNotConfigured},
	{"discord_token_missing", ErrDiscordTokenMissing},
	{"discord_token_undecryptable", ErrDiscordTokenUndecryptable},
	{"voice_unavailable", ErrVoiceUnavailable},
	// Above allowance_exhausted: Encode is first-match errors.Is, and the
	// ceiling value also matches the allowance sentinel (#685).
	{"platform_budget_exhausted", ErrPlatformBudgetExhausted},
	{"allowance_exhausted", ErrAllowanceExhausted},
	{"manager_closed", ErrManagerClosed},
	// The two a Planning Call on the claim plane adds (ADR-0074): the worker
	// already hosts the Tenant's call, and no worker took the start in time.
	// Appended last: a binary that does not know them reads the row's
	// last_error as an uncoded message.
	{"planning_call_active", ErrPlanningCallActive},
	{"worker_pending", ErrIntentPending},
}

// EncodeStartFailure renders a Manager.Start refusal for intent.last_error:
// "code=<code>: <message>" when err matches a typed precondition sentinel, else
// the plain message (no code — DecodeStartFailure then reports no match and the
// caller keeps its generic path).
func EncodeStartFailure(err error) string {
	for _, fc := range startFailCodes {
		if errors.Is(err, fc.err) {
			return failCodePrefix + fc.code + ": " + err.Error()
		}
	}
	return err.Error()
}

// controlFailCodes pairs each typed live-control refusal with its durable code
// (#503): a hosting worker's Manager control error crosses the plane as
// voice_session_controls.last_error, and the requester re-maps it to the same
// sentinel the -mode all path returns. Same encoding rules as startFailCodes.
var controlFailCodes = []struct {
	code string
	err  error
}{
	{"no_active_session", ErrNoActiveSession},
	{"agent_not_in_campaign", ErrAgentNotInCampaign},
	{"butler_voiceless", ErrButlerVoiceless},
	// The Stand-in refusals (ADR-0066).
	{"character_not_in_campaign", ErrCharacterNotInCampaign},
	{"standin_no_consent", ErrStandInNoConsent},
	{"standin_voiceless", ErrStandInVoiceless},
	{"standin_no_entry", ErrStandInNoEntry},
	{"standin_name_collision", ErrStandInNameCollision},
	{"standin_notice_failed", ErrStandInNoticeFailed},
	// The Scene switch (ADR-0072).
	{"scene_not_found", ErrSceneNotFound},
	// Manual Highlight clipping (#694).
	{"tape_disabled", ErrTapeDisabled},
	{"no_consented_audio", ErrNoConsentedAudio},
	// Voice Session audio recordings (ADR-0081).
	{"recording_already_active", recording.ErrAlreadyActive},
	{"no_active_recording", recording.ErrNotActive},
	{"recording_unavailable", recording.ErrCodecUnavailable},
	{"recording_quota_exceeded", recording.ErrQuotaExceeded},
}

// EncodeControlFailure renders a Manager live-control refusal for
// voice_session_controls.last_error: "code=<code>: <message>" for a typed
// sentinel, else the plain message (the requester then surfaces it verbatim).
func EncodeControlFailure(err error) string {
	for _, fc := range controlFailCodes {
		if errors.Is(err, fc.err) {
			return failCodePrefix + fc.code + ": " + err.Error()
		}
	}
	return err.Error()
}

// DecodeControlFailure maps an encoded control last_error back to its typed
// sentinel; ok is false for an uncoded (or unknown-coded) string.
func DecodeControlFailure(lastError string) (error, bool) {
	rest, found := strings.CutPrefix(lastError, failCodePrefix)
	if !found {
		return nil, false
	}
	code, _, _ := strings.Cut(rest, ":")
	for _, fc := range controlFailCodes {
		if fc.code == code {
			return fc.err, true
		}
	}
	return nil, false
}

// DecodeStartFailure maps an encoded last_error back to its typed sentinel. ok
// is false for a last_error without a (known) code — older rows, plain loop
// errors, or a future code this binary does not know.
func DecodeStartFailure(lastError string) (error, bool) {
	rest, found := strings.CutPrefix(lastError, failCodePrefix)
	if !found {
		return nil, false
	}
	code, _, _ := strings.Cut(rest, ":")
	for _, fc := range startFailCodes {
		if fc.code == code {
			return fc.err, true
		}
	}
	return nil, false
}

package rpc

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
)

// The plan-allowance refusal, said once.
//
// Every off-session paid call goes through one metering seam
// (billing.OffSession, #658), and every RPC in front of one — content
// drafting, map and portrait generation, pin suggestions, recaps, voice
// previews, Highlight sound, the planning chat — can therefore refuse for the
// same reason: the Tenant's monthly plan allowance is spent (ADR-0055 gate
// (b)). They all return THIS error, so the web renders one translated
// sentence instead of each surface inventing its own.
//
// The code is ResourceExhausted, which upstream_error.go and session.go also
// use for different conditions (a provider's own 429, the concurrent-session
// cap). The code alone therefore cannot tell the web WHICH sentence to show,
// and matching on the English message would break the moment it is reworded.
// So the refusal carries a machine-readable reason in error metadata, which
// Connect delivers as a response header (unary) or end-of-stream metadata
// (streaming); web/src/lib/connectError.ts reads it. The message stays a
// complete English sentence for any client that does not.

const (
	// errorReasonHeader names the error-metadata key carrying a stable,
	// machine-readable refusal reason.
	errorReasonHeader = "Glyphoxa-Error-Reason"
	// reasonAllowanceExhausted is the [errorReasonHeader] value for a spent
	// monthly plan allowance. The web matches on it: do not reword.
	reasonAllowanceExhausted = "allowance_exhausted"
	// reasonPlatformBudgetExhausted is the [errorReasonHeader] value for the
	// deployment's monthly Platform Spend Ceiling (#685). Do not reword.
	reasonPlatformBudgetExhausted = "platform_budget_exhausted"
	// reasonPaidCallsBusy is the [errorReasonHeader] value for a Tenant that
	// already has its maximum of paid calls in flight (#685): retryable.
	// Do not reword.
	reasonPaidCallsBusy = "paid_calls_busy"
	// paidCallsBusyRetryAfter is the Retry-After (seconds) on a busy refusal.
	paidCallsBusyRetryAfter = "5"

	// The StartSession / StopSession refusals (session.go, #695). Their
	// messages are English sentences, so the Session screen translates on
	// these instead (web/src/screens/session/startStopError.ts). The web
	// matches on them: do not reword.
	reasonSessionActive         = "session_active"
	reasonDiscordNotConfigured  = "discord_not_configured"
	reasonBotTokenMissing       = "bot_token_missing"
	reasonBotTokenUndecryptable = "bot_token_undecryptable"
	reasonVoiceUnavailable      = "voice_unavailable"
	reasonSessionLimit          = "session_limit"
	reasonShuttingDown          = "shutting_down"
	reasonWorkerPending         = "worker_pending"
	reasonStartCancelled        = "start_cancelled"
	reasonNoActiveSession       = "no_active_session"
	reasonStopPending           = "stop_pending"

	// The Planning Call refusals (chat_planning_call.go, ADR-0074), beside the
	// start refusals above, which a Planning Call start shares with a Voice
	// Session start. reasonPlanningCallActive is also what StartSession answers
	// while the Tenant's Planning Call runs; reasonPlanningCallLive is what a
	// typed exchange and a thread delete answer for the thread a running call
	// is bound to. The web matches on them (web/src/screens/campaign,
	// web/src/screens/session/startStopError.ts): do not reword.
	reasonPlanningCallActive = "planning_call_active"
	reasonPlanningCallLive   = "planning_call_live"
	reasonNoPlanningCall     = "no_planning_call"
	reasonThreadGuestOwned   = "thread_guest_owned"

	// The SetStandIn refusals (session.go, ADR-0066): each names the one thing
	// the GM has to fix before a Stand-in can start. The web matches on them
	// (web/src/screens/session): do not reword.
	reasonStandInNoConsent     = "standin_no_consent"
	reasonStandInVoiceless     = "standin_voiceless"
	reasonStandInNoEntry       = "standin_no_entry"
	reasonStandInNameCollision = "standin_name_collision"
	reasonStandInNoticeFailed  = "standin_notice_failed"

	// The Table Action refusals (session_actions.go, ADR-0070): the dice roll,
	// the relayed live controls (Say, Direct, SpeakRecap) and the posted Recap.
	// reasonControlPending is not a failure: the voice worker has not confirmed
	// in time and the control may still happen, so the web shows it once and
	// never retries. The web matches on them (web/src/actions): do not reword.
	reasonDiceInvalid        = "dice_invalid"
	reasonDiceOutOfRange     = "dice_out_of_range"
	reasonAgentVoiceless     = "agent_voiceless"
	reasonButlerVoiceless    = "butler_voiceless"
	reasonControlPending     = "control_pending"
	reasonChannelNotLinked   = "channel_not_linked"
	reasonDiscordPostFailed  = "discord_post_failed"
	reasonDiscordPostPartial = "discord_post_partial"
	// reasonNotGuildMember refuses a Recap post by a caller whose Discord
	// account is not a member of the linked server right now (or who has no
	// Discord account to check). It is CodePermissionDenied.
	reasonNotGuildMember = "not_guild_member"

	// reasonCampaignArchived refuses a request whose explicit Campaign Scope
	// names an archived Campaign (#692, active_campaign.go). The web matches
	// on it: do not reword.
	reasonCampaignArchived = "campaign_archived"
)

// reasonErr builds a refusal that carries reason in [errorReasonHeader] next
// to its code and English message.
func reasonErr(code connect.Code, reason, msg string) *connect.Error {
	err := connect.NewError(code, errors.New(msg))
	err.Meta().Set(errorReasonHeader, reason)
	return err
}

// paidRefusal maps the paid-call refusals every off-session seam and the
// session start can return onto their one wire shape (#685), all
// ResourceExhausted with a reason: the Platform Spend Ceiling first (it ALSO
// matches the exhausted sentinels), then busy, then an exhausted allowance.
// ok is false for any other error, which the caller maps as before.
func paidRefusal(err error) (*connect.Error, bool) {
	switch {
	case errors.Is(err, spend.ErrPlatformCeiling):
		return reasonErr(connect.CodeResourceExhausted, reasonPlatformBudgetExhausted,
			"this deployment's AI budget for the month is used up — AI features are paused until next month"), true
	case errors.Is(err, billing.ErrPaidCallsBusy):
		ce := reasonErr(connect.CodeResourceExhausted, reasonPaidCallsBusy,
			"another AI request is still running, try again in a moment")
		ce.Meta().Set("Retry-After", paidCallsBusyRetryAfter)
		return ce, true
	case errors.Is(err, billing.ErrAllowanceExhausted), errors.Is(err, session.ErrAllowanceExhausted):
		return allowanceExhaustedErr(), true
	}
	return nil, false
}

// paidCtx marks a Campaign Guest's request for the off-session seam
// ([billing.AsGuest]), so all guests of a Tenant together hold at most the
// guest share of its in-flight paid calls (#685). billing never imports
// auth; this is where the two meet.
func paidCtx(ctx context.Context) context.Context {
	if _, guest := auth.Guest(ctx); guest {
		return billing.AsGuest(ctx)
	}
	return ctx
}

// limitReachedErr is the refusal for a Plan Limit (ADR-0069): the blob seam's
// max_blob_bytes check, and any other [limits.ExceededError]. It names the
// limit in [limits.LimitHeader]. nil when err is not a Plan Limit refusal.
func limitReachedErr(err error) *connect.Error {
	var ex *limits.ExceededError
	if !errors.As(err, &ex) {
		return nil
	}
	ce := reasonErr(connect.CodeResourceExhausted, limits.ReasonPlanLimitReached, ex.Error())
	ce.Meta().Set(limits.LimitHeader, string(ex.Resource))
	return ce
}

// allowanceExhaustedErr is the refusal for billing.ErrAllowanceExhausted.
func allowanceExhaustedErr() *connect.Error {
	return reasonErr(connect.CodeResourceExhausted, reasonAllowanceExhausted,
		"this month's included usage is used up — AI features are paused until next month or a plan change")
}

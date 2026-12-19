import type { MessageKey, TFunc } from "@/i18n";
import { errorMessage, errorReason } from "@/lib/connectError";

// Why a Start or Stop was refused, in the GM's language (#695).
//
// The server's message is an English sentence, so every refusal it classifies
// also carries a stable reason in the error metadata (internal/rpc/session.go,
// the constants in allowance_error.go). The reason is the contract: the known
// ones render our translated sentence, and anything else — an unclassified
// failure, a reason this build does not know yet — is shown exactly as the
// server wrote it, so an unknown cause stays readable.

/**
 * The refusal reasons with a translated sentence. Exported for the Table
 * Actions, whose Start and End say the same thing the buttons do.
 */
export const REASON_KEYS: ReadonlyMap<string, MessageKey> = new Map<string, MessageKey>([
  // StartSession.
  ["session_active", "session.errSessionActive"],
  ["discord_not_configured", "session.errDiscordNotConfigured"],
  ["bot_token_missing", "session.errBotTokenMissing"],
  ["bot_token_undecryptable", "session.errBotTokenUndecryptable"],
  ["voice_unavailable", "session.errVoiceUnavailable"],
  // The plan-allowance refusal: the one sentence every paid surface shows.
  ["allowance_exhausted", "common.errAllowance"],
  // The deployment's Platform Spend Ceiling (#685).
  ["platform_budget_exhausted", "common.errPlatformBudget"],
  ["session_limit", "session.errSessionLimit"],
  ["shutting_down", "session.errShuttingDown"],
  ["worker_pending", "session.errWorkerPending"],
  ["start_cancelled", "session.errStartCancelled"],
  // StopSession.
  ["no_active_session", "session.errNoActiveSession"],
  ["stop_pending", "session.errStopPending"],
  // A Planning Call (ADR-0074) holds the Tenant's one voice presence: it
  // refuses StartSession and a second StartPlanningCall alike.
  ["planning_call_active", "session.errPlanningCallActive"],
  // StartPlanningCall / StopPlanningCall, and the typed exchange or delete a
  // running call refuses on its conversation.
  ["planning_call_live", "chat.errPlanningCallLive"],
  ["no_planning_call", "chat.errNoPlanningCall"],
  ["thread_guest_owned", "chat.errThreadGuestOwned"],
]);

/**
 * A failed Start/Stop as a sentence for the GM: localized for the reasons the
 * server marks, the server's own message for everything else.
 */
export function sessionActionErrorMessage(err: unknown, t: TFunc): string {
  const key = REASON_KEYS.get(errorReason(err));
  return key ? t(key) : errorMessage(err);
}

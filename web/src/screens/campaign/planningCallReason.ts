import type { MessageKey, TFunc } from "@/i18n";
import { failureText } from "@/screens/session/failureText";

// Why a Planning Call ended, in the GM's language (ADR-0074).
//
// The server reports the cause as a stable code, optionally followed by ": "
// and a detail for people (PlanningCall.end_reason). The code is the contract:
// the known ones render our sentence. Anything else is a failure this build
// has no sentence for, so it is shown as one, with what the server wrote as
// the detail: an unknown cause stays readable instead of becoming "something
// went wrong".

const END_KEYS: Record<string, MessageKey> = {
  // The GM pressed End call.
  stopped: "chat.callEndedStopped",
  // Idle Close (ADR-0061): nobody who is heard spoke for the idle window.
  idle_no_audio: "chat.callEndedIdle",
  // The Tenant's spend caps (ADR-0046). A call ends on the soft cap too: a
  // Butler that has gone silent is of no use in a call.
  spend_cap: "chat.callEndedSpend",
  spend_cap_soft: "chat.callEndedSpend",
  spend_cap_hard: "chat.callEndedSpend",
  allowance_exhausted: "chat.callEndedAllowance",
  platform_budget_exhausted: "chat.callEndedPlatform",
  planning_model_unavailable: "chat.callEndedModel",
  // The voice connection gave out.
  reconnect_churn: "chat.callEndedConnection",
  media_path_dead: "chat.callEndedConnection",
  resource_ceiling: "chat.callEndedCapacity",
};

/** The code an end reason starts with: the text before the first colon. */
export function planningCallEndCode(reason: string): string {
  return reason.split(":", 1)[0].trim();
}

/**
 * A call's end reason as one line for the GM. An empty reason (an ended call
 * always carries one; this is the shape for a server that sent none) reads as
 * a plain end.
 */
export function planningCallEndMessage(reason: string, t: TFunc): string {
  const trimmed = reason.trim();
  if (trimmed === "") return t("chat.callEndedStopped");
  const code = planningCallEndCode(trimmed);
  const key = END_KEYS[code];
  if (key) return t(key);
  if (code === "failed") {
    // "failed: <what went wrong>". The detail is the voice loop's own failure
    // reason, the one a Voice Session ends with: "<code>: <sentence>". The
    // codes the Session screen has a sentence for (the Bot cannot join the
    // channel, a rejected token) read the same here; anything else is shown
    // as the server wrote it.
    const detail = failureText(trimmed.slice(trimmed.indexOf(":") + 1).trim(), t);
    return trimmed.includes(":") && detail !== ""
      ? t("chat.callEndedFailed", { detail })
      : t("chat.callEndedFailedBare");
  }
  // A code this build does not know: the whole reason is the detail.
  return t("chat.callEndedFailed", { detail: trimmed });
}

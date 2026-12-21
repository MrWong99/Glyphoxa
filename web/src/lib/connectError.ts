import { Code, ConnectError } from "@connectrpc/connect";

import type { TFunc } from "@/i18n";

// Connect error-code predicates — the one home for `ConnectError.from(...).code`
// checks so screens don't scatter ad-hoc comparisons. ConnectError.from
// normalizes any thrown value; a non-Connect error resolves to Code.Unknown, so
// neither predicate can fire on a plain Error.

// isUnauthenticated reports the server's CodeUnauthenticated — the SPA's
// "no/expired session" signal that drives the boot redirect to /login
// (ADR-0016).
export function isUnauthenticated(error: unknown): boolean {
  return ConnectError.from(error).code === Code.Unauthenticated;
}

// failedPreconditionMessage returns the server's message when the error is a
// CodeFailedPrecondition, else null. The Knowledge Proposal review surface (#300)
// uses it to show a rejected-approval's actionable reason ("no wiki entry named
// …") inline on the card, distinct from an unexpected failure. ConnectError.from
// strips the "[failed_precondition] " prefix into .rawMessage, the verbatim
// server reason.
export function failedPreconditionMessage(error: unknown): string | null {
  const ce = ConnectError.from(error);
  return ce.code === Code.FailedPrecondition ? ce.rawMessage : null;
}

// planLimitT is the active language's translator, kept current by the
// I18nProvider, so a Plan Limit refusal reads in the GM's language on EVERY
// surface that renders errorMessage — the creates, uploads, guest and
// invitation surfaces that actually hit a limit — not only those in front of
// a paid call. null (no provider mounted) shows the server's sentence.
let planLimitT: TFunc | null = null;

// setPlanLimitTranslator is called by the I18nProvider on every language
// change; nothing else should call it.
export function setPlanLimitTranslator(t: TFunc | null): void {
  planLimitT = t;
}

// errorMessage renders any thrown value as a display string: a Plan Limit
// refusal as its translated sentence (ADR-0069), any other ConnectError as its
// rawMessage (the server's reason WITHOUT the "[failed_precondition] " wire
// prefix — gRPC code slugs are internal vocabulary, not user copy), a plain
// Error's message, anything else via String(). The one home for the
// `instanceof Error` narrowing the mutation error handlers used to each
// hand-roll.
export function errorMessage(err: unknown): string {
  if (err instanceof ConnectError) {
    const limit = planLimitT ? planLimitMessage(err, planLimitT) : null;
    return limit ?? err.rawMessage;
  }
  return err instanceof Error ? err.message : String(err);
}

// ERROR_REASON_HEADER carries a stable, machine-readable refusal reason in a
// Connect error's metadata (internal/rpc/allowance_error.go). It exists for
// refusals whose code alone is ambiguous: ResourceExhausted is the plan
// allowance, a provider's own 429 AND the concurrent-session cap, and each
// needs a different sentence.
const ERROR_REASON_HEADER = "Glyphoxa-Error-Reason";

// errorReason returns the refusal's machine-readable reason, or "" when the
// error carries none (an unclassified failure, a non-Connect error). Match on
// it, never on the English message, so the server can reword freely.
export function errorReason(error: unknown): string {
  return ConnectError.from(error).metadata.get(ERROR_REASON_HEADER) ?? "";
}

// isAllowanceExhausted reports the server's "this month's plan allowance is
// spent" refusal (ADR-0055 gate (b)), which every AI feature that spends
// provider money can return (#658). It matches the reason, never the English
// message, so the server can reword without breaking this.
export function isAllowanceExhausted(error: unknown): boolean {
  const ce = ConnectError.from(error);
  return (
    ce.code === Code.ResourceExhausted &&
    errorReason(ce) === "allowance_exhausted"
  );
}

// isRateLimited reports a Rate Limit refusal (ADR-0069): the caller sent too
// many requests of one kind and should wait (the error's Retry-After metadata
// says how long). Retrying at once only spends the bucket again.
export function isRateLimited(error: unknown): boolean {
  const ce = ConnectError.from(error);
  return (
    ce.code === Code.ResourceExhausted && errorReason(ce) === "rate_limited"
  );
}

// FieldCapRefusal is a request refused at the RPC edge because one field broke
// its Field Cap (ADR-0069, internal/fieldcap): a value too long, or a list with
// too many entries. field is the dotted path ("aspects[3].value").
export type FieldCapRefusal = {
  reason: "field_too_long" | "too_many_items";
  field: string;
};

// fieldCapRefusal returns the Field Cap refusal's reason and field, or null for
// any other error. The server's message already names the field and the cap;
// this lets a form mark the offending input.
export function fieldCapRefusal(error: unknown): FieldCapRefusal | null {
  const ce = ConnectError.from(error);
  if (ce.code !== Code.InvalidArgument) return null;
  const reason = errorReason(ce);
  if (reason !== "field_too_long" && reason !== "too_many_items") return null;
  return { reason, field: ce.metadata.get("Glyphoxa-Error-Field") ?? "" };
}

// PLAN_LIMIT_SUFFIX maps each Plan Limit key (ADR-0069, the server's
// Glyphoxa-Limit metadata) to its translated sentence's key suffix.
const PLAN_LIMIT_SUFFIX = {
  max_campaigns: "campaigns",
  max_agents: "agents",
  max_nodes: "nodes",
  max_maps: "maps",
  max_edges: "edges",
  max_pins: "pins",
  max_boards: "boards",
  max_planning_threads: "planningThreads",
  max_characters: "characters",
  max_guests: "guests",
  max_blob_bytes: "blobBytes",
  max_text_bytes: "textBytes",
  max_history_bytes: "historyBytes",
  max_themes: "themes",
} as const;

// limitReached returns the Plan Limit a refusal names (its Glyphoxa-Limit
// metadata, e.g. "max_maps"), or null when the error is not a Plan Limit
// refusal (ADR-0069): the Tenant already holds what its Plan allows.
export function limitReached(error: unknown): string | null {
  const ce = ConnectError.from(error);
  if (
    ce.code !== Code.ResourceExhausted ||
    errorReason(ce) !== "plan_limit_reached"
  )
    return null;
  return ce.metadata.get("Glyphoxa-Limit") ?? "";
}

// planLimitMessage renders a Plan Limit refusal as one translated sentence per
// limit; an unknown limit falls back to the server's English sentence. null
// for any other error.
export function planLimitMessage(error: unknown, t: TFunc): string | null {
  const limit = limitReached(error);
  if (limit === null) return null;
  const suffix = PLAN_LIMIT_SUFFIX[limit as keyof typeof PLAN_LIMIT_SUFFIX];
  return suffix
    ? t(`common.errPlanLimit.${suffix}`)
    : ConnectError.from(error).rawMessage;
}

// apiErrorMessage is errorMessage for the surfaces in front of a paid AI call:
// a refusal the server marks with a known reason (the allowance, the Platform
// Spend Ceiling, too many paid calls in flight, a Field Cap)
// is shown as OUR translated sentence (the server's message is English only),
// anything else as the server's own reason. Use it wherever a generate / recap / preview failure is
// rendered, so every one of them says the same thing in the GM's language.
export function apiErrorMessage(err: unknown, t: TFunc): string {
  if (isAllowanceExhausted(err)) return t("common.errAllowance");
  if (isPlatformBudgetExhausted(err)) return t("common.errPlatformBudget");
  if (isPaidCallsBusy(err)) return t("common.errPaidCallsBusy");
  const limit = planLimitMessage(err, t);
  if (limit !== null) return limit;
  const cap = fieldCapRefusal(err);
  if (cap)
    return t(
      cap.reason === "field_too_long"
        ? "common.errFieldTooLong"
        : "common.errTooManyItems",
    );
  return errorMessage(err);
}

// isPlatformBudgetExhausted reports the deployment's Platform Spend Ceiling
// refusal (#685): the operator's monthly budget for its own provider keys is
// spent for every Tenant on them, not just this one. Matched on the reason.
export function isPlatformBudgetExhausted(error: unknown): boolean {
  const ce = ConnectError.from(error);
  return (
    ce.code === Code.ResourceExhausted &&
    errorReason(ce) === "platform_budget_exhausted"
  );
}

// isPaidCallsBusy reports the "too many AI requests of this Tenant are still
// running" refusal (#685). Unlike the two budget refusals it is retryable in a
// moment. Matched on the reason.
export function isPaidCallsBusy(error: unknown): boolean {
  const ce = ConnectError.from(error);
  return (
    ce.code === Code.ResourceExhausted && errorReason(ce) === "paid_calls_busy"
  );
}

// isNotFound reports the server's CodeNotFound. The campaign surfaces use it as
// the "no campaign exists yet" signal (#267): GetActiveCampaign fails with
// CodeNotFound exactly when the Tenant has zero campaigns (resolution otherwise
// falls back to the most-recently-created one), which the web turns into a
// create-first-campaign flow rather than an error card.
/**
 * isPermissionDenied is true when the server refused the call for THIS
 * principal (CodePermissionDenied) — for a Campaign Guest, a procedure their
 * Guest Rights do not cover (ADR-0065).
 */
export function isPermissionDenied(error: unknown): boolean {
  return ConnectError.from(error).code === Code.PermissionDenied;
}

export function isNotFound(error: unknown): boolean {
  return ConnectError.from(error).code === Code.NotFound;
}

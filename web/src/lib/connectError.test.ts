import { Code, ConnectError } from "@connectrpc/connect";
import { describe, expect, it } from "vitest";

import {
  apiErrorMessage,
  errorMessage,
  fieldCapRefusal,
  isAllowanceExhausted,
  isPaidCallsBusy,
  isRateLimited,
  limitReached,
  planLimitMessage,
  setPlanLimitTranslator,
} from "./connectError";
import type { MessageKey, TFunc } from "@/i18n";
import { de as commonDe, en as commonEn } from "@/i18n/messages/common";

// The allowance refusal as the server sends it (internal/rpc/allowance_error.go):
// ResourceExhausted plus a machine-readable reason in the error metadata.
function allowanceRefusal(): ConnectError {
  return new ConnectError(
    "this month's included usage is used up — AI features are paused until next month or a plan change",
    Code.ResourceExhausted,
    { "Glyphoxa-Error-Reason": "allowance_exhausted" },
  );
}

const t: TFunc = (key: MessageKey) => `«${key}»`;

describe("isAllowanceExhausted", () => {
  it("recognises the server's allowance refusal by its reason, not its wording", () => {
    expect(isAllowanceExhausted(allowanceRefusal())).toBe(true);
  });

  it("does not fire on other ResourceExhausted errors", () => {
    // A provider's own 429 and the concurrent-session cap share the code.
    const providerQuota = new ConnectError(
      "your LLM provider is out of quota or rate-limited — check your plan, or try again shortly",
      Code.ResourceExhausted,
    );
    expect(isAllowanceExhausted(providerQuota)).toBe(false);
  });

  it("does not fire on the reason under a different code, or on a plain Error", () => {
    const wrongCode = new ConnectError("nope", Code.Unavailable, {
      "Glyphoxa-Error-Reason": "allowance_exhausted",
    });
    expect(isAllowanceExhausted(wrongCode)).toBe(false);
    expect(isAllowanceExhausted(new Error("boom"))).toBe(false);
  });
});

describe("apiErrorMessage", () => {
  it("shows the translated allowance sentence instead of the server's English one", () => {
    expect(apiErrorMessage(allowanceRefusal(), t)).toBe("«common.errAllowance»");
  });

  it("shows a translated sentence for a Field Cap refusal, keyed on the reason", () => {
    const tooLong = new ConnectError("prompt is too long (max 4096 characters)", Code.InvalidArgument, {
      "Glyphoxa-Error-Reason": "field_too_long",
      "Glyphoxa-Error-Field": "prompt",
    });
    const tooMany = new ConnectError("session_ids has too many entries (max 32)", Code.InvalidArgument, {
      "Glyphoxa-Error-Reason": "too_many_items",
      "Glyphoxa-Error-Field": "session_ids",
    });
    expect(apiErrorMessage(tooLong, t)).toBe("«common.errFieldTooLong»");
    expect(apiErrorMessage(tooMany, t)).toBe("«common.errTooManyItems»");
  });

  it("falls back to the server's reason, without the wire code prefix", () => {
    const err = new ConnectError("the image provider is having trouble right now", Code.Unavailable);
    expect(apiErrorMessage(err, t)).toBe("the image provider is having trouble right now");
    expect(apiErrorMessage(err, t)).toBe(errorMessage(err));
    expect(apiErrorMessage(err, t)).not.toContain("[unavailable]");
  });
});

// The two other paid-call refusals (#685), told apart by their reason.
function refusal(reason: string, message: string): ConnectError {
  return new ConnectError(message, Code.ResourceExhausted, { "Glyphoxa-Error-Reason": reason });
}

describe("apiErrorMessage — Platform Spend Ceiling and busy", () => {
  it("shows the translated deployment-budget sentence for the ceiling", () => {
    const err = refusal("platform_budget_exhausted", "this deployment's AI budget for the month is used up");
    expect(apiErrorMessage(err, t)).toBe("«common.errPlatformBudget»");
    expect(isAllowanceExhausted(err)).toBe(false);
  });

  it("shows the translated try-again sentence when other AI requests are still running", () => {
    const err = refusal("paid_calls_busy", "another AI request is still running, try again in a moment");
    expect(apiErrorMessage(err, t)).toBe("«common.errPaidCallsBusy»");
    expect(isPaidCallsBusy(err)).toBe(true);
    expect(isPaidCallsBusy(allowanceRefusal())).toBe(false);
  });
});

describe("fieldCapRefusal", () => {
  // The Field Cap refusal as internal/fieldcap sends it (ADR-0069).
  function capRefusal(reason: string, field: string): ConnectError {
    return new ConnectError(`${field} is too long (max 8000 characters)`, Code.InvalidArgument, {
      "Glyphoxa-Error-Reason": reason,
      "Glyphoxa-Error-Field": field,
    });
  }

  it("returns the reason and the field path of a Field Cap refusal", () => {
    expect(fieldCapRefusal(capRefusal("field_too_long", "persona"))).toEqual({
      reason: "field_too_long",
      field: "persona",
    });
    expect(fieldCapRefusal(capRefusal("too_many_items", "aliases"))).toEqual({
      reason: "too_many_items",
      field: "aliases",
    });
  });

  it("is null for other InvalidArgument errors, other reasons and plain errors", () => {
    expect(fieldCapRefusal(new ConnectError("name is required", Code.InvalidArgument))).toBeNull();
    expect(fieldCapRefusal(capRefusal("allowance_exhausted", "persona"))).toBeNull();
    expect(fieldCapRefusal(new Error("boom"))).toBeNull();
  });

  it("is null for the reason under a different code", () => {
    const wrongCode = new ConnectError("x", Code.ResourceExhausted, {
      "Glyphoxa-Error-Reason": "field_too_long",
    });
    expect(fieldCapRefusal(wrongCode)).toBeNull();
  });
});

describe("isRateLimited", () => {
  it("recognises the server's Rate Limit refusal by its reason (ADR-0069)", () => {
    const limited = new ConnectError("too many requests, slow down", Code.ResourceExhausted, {
      "Glyphoxa-Error-Reason": "rate_limited",
      "Retry-After": "2",
    });
    expect(isRateLimited(limited)).toBe(true);
  });

  it("does not fire on other ResourceExhausted errors, other codes or plain errors", () => {
    expect(isRateLimited(allowanceRefusal())).toBe(false);
    expect(isRateLimited(new ConnectError("quota", Code.ResourceExhausted))).toBe(false);
    expect(
      isRateLimited(new ConnectError("x", Code.Unavailable, { "Glyphoxa-Error-Reason": "rate_limited" })),
    ).toBe(false);
    expect(isRateLimited(new Error("boom"))).toBe(false);
  });
});

// A Plan Limit refusal as the server sends it (internal/auth/quota.go,
// internal/rpc/allowance_error.go).
function planLimitRefusal(limit: string): ConnectError {
  return new ConnectError("your plan allows 40 maps", Code.ResourceExhausted, {
    "Glyphoxa-Error-Reason": "plan_limit_reached",
    "Glyphoxa-Limit": limit,
  });
}

describe("limitReached", () => {
  it("returns the refused Plan Limit's key", () => {
    expect(limitReached(planLimitRefusal("max_maps"))).toBe("max_maps");
  });

  it("is null for a rate limit, another code, or a plain Error", () => {
    const rate = new ConnectError("slow down", Code.ResourceExhausted, { "Glyphoxa-Error-Reason": "rate_limited" });
    expect(limitReached(rate)).toBeNull();
    const wrongCode = new ConnectError("x", Code.Unavailable, {
      "Glyphoxa-Error-Reason": "plan_limit_reached",
      "Glyphoxa-Limit": "max_maps",
    });
    expect(limitReached(wrongCode)).toBeNull();
    expect(limitReached(new Error("boom"))).toBeNull();
  });
});

describe("planLimitMessage", () => {
  it("has one translated sentence per Plan Limit", () => {
    for (const key of [
      "max_campaigns", "max_agents", "max_nodes", "max_maps", "max_edges", "max_pins", "max_boards",
      "max_planning_threads", "max_characters", "max_guests", "max_blob_bytes", "max_text_bytes",
      "max_history_bytes", "max_themes",
    ]) {
      expect(planLimitMessage(planLimitRefusal(key), t)).toMatch(/^«common\.errPlanLimit\./);
    }
  });

  it("falls back to the server's sentence for an unknown key, and is null for other errors", () => {
    expect(planLimitMessage(planLimitRefusal("max_dragons"), t)).toBe("your plan allows 40 maps");
    expect(planLimitMessage(new Error("boom"), t)).toBeNull();
  });

  it("is what apiErrorMessage shows", () => {
    expect(apiErrorMessage(planLimitRefusal("max_maps"), t)).toBe("«common.errPlanLimit.maps»");
  });

  it("is what errorMessage shows once the provider set a translator", () => {
    expect(errorMessage(planLimitRefusal("max_maps"))).toBe("your plan allows 40 maps");
    setPlanLimitTranslator(t);
    try {
      expect(errorMessage(planLimitRefusal("max_maps"))).toBe("«common.errPlanLimit.maps»");
      expect(errorMessage(new ConnectError("other", Code.Internal))).toBe("other");
    } finally {
      setPlanLimitTranslator(null);
    }
  });
});

describe("the max_text_bytes sentence", () => {
  // At the text cap an edit is refused even when it shortens an entry (the
  // check adds the request's size, docs/configuration.md): the sentence must
  // send the GM to delete, never to shorten.
  it("tells the GM to delete, not to shorten", () => {
    expect(commonEn["common.errPlanLimit.textBytes"]).not.toMatch(/shorten/i);
    expect(commonEn["common.errPlanLimit.textBytes"]).toMatch(/delete/i);
    expect(commonDe["common.errPlanLimit.textBytes"]).not.toMatch(/kürze/i);
    expect(commonDe["common.errPlanLimit.textBytes"]).toMatch(/lösche/i);
  });
});

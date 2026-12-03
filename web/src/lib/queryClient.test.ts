import { Code, ConnectError } from "@connectrpc/connect";
import { describe, expect, it } from "vitest";

import { makeQueryClient } from "./queryClient";

type RetryFn = (failureCount: number, error: unknown) => boolean;

function defaultRetry(): RetryFn {
  const retry = makeQueryClient().getDefaultOptions().queries?.retry;
  if (typeof retry !== "function") throw new Error("default query retry is not a predicate");
  return retry as RetryFn;
}

describe("makeQueryClient default retry", () => {
  it("does not retry a rate-limit refusal: retrying only spends the bucket again", () => {
    const limited = new ConnectError("too many requests, slow down", Code.ResourceExhausted, {
      "Glyphoxa-Error-Reason": "rate_limited",
      "Retry-After": "3",
    });
    expect(defaultRetry()(0, limited)).toBe(false);
  });

  it("does not retry a permission refusal", () => {
    expect(defaultRetry()(0, new ConnectError("no", Code.PermissionDenied))).toBe(false);
  });

  it("retries other failures up to three times", () => {
    const blip = new ConnectError("unavailable", Code.Unavailable);
    expect(defaultRetry()(0, blip)).toBe(true);
    expect(defaultRetry()(2, blip)).toBe(true);
    expect(defaultRetry()(3, blip)).toBe(false);
  });
});

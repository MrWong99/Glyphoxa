import { describe, it, expect } from "vitest";
import { act, renderHook } from "@testing-library/react";

import { dedupeById, useMorePages } from "./useMorePages";

describe("useMorePages", () => {
  it("walks multiple pages, resets on resetKey change, and recovers from errors", async () => {
    let failNext = false;
    const calls: string[] = [];

    const { result, rerender } = renderHook(
      ({ firstToken, resetKey }: { firstToken: string; resetKey: string }) =>
        useMorePages<string[]>({
          firstToken,
          resetKey,
          fetchPage: async (tok) => {
            calls.push(tok);
            if (failNext) {
              failNext = false;
              throw new Error("blip");
            }
            if (tok === "t2") return { page: ["c", "d"], nextPageToken: "t3" };
            return { page: ["e"], nextPageToken: "" };
          },
        }),
      { initialProps: { firstToken: "t2", resetKey: "k1" } },
    );

    expect(result.current.hasMore).toBe(true);
    expect(result.current.extraPages).toEqual([]);

    // Page 2 loads and advances cursor to t3.
    await act(async () => {
      await result.current.loadMore();
    });
    expect(result.current.extraPages).toEqual([["c", "d"]]);
    expect(result.current.hasMore).toBe(true);

    // Transient error preserves loaded pages and keeps cursor retryable.
    failNext = true;
    await act(async () => {
      await result.current.loadMore();
    });
    expect(result.current.extraPages).toEqual([["c", "d"]]);
    expect(result.current.loadMoreError).toBeInstanceOf(Error);
    expect(result.current.hasMore).toBe(true);

    // Retry succeeds and clears hasMore.
    await act(async () => {
      await result.current.loadMore();
    });
    expect(result.current.extraPages).toEqual([["c", "d"], ["e"]]);
    expect(result.current.hasMore).toBe(false);
    expect(result.current.loadMoreError).toBeNull();
    expect(calls).toEqual(["t2", "t3", "t3"]);

    // Changing resetKey synchronously drops extra pages.
    rerender({ firstToken: "fresh", resetKey: "k2" });
    expect(result.current.extraPages).toEqual([]);
    expect(result.current.hasMore).toBe(true);
  });

  it("dedupeById preserves first occurrence order", () => {
    const out = dedupeById([
      { id: "1", v: "first" },
      { id: "2", v: "two" },
      { id: "1", v: "dup" },
      { id: "3", v: "three" },
    ]);
    expect(out).toEqual([
      { id: "1", v: "first" },
      { id: "2", v: "two" },
      { id: "3", v: "three" },
    ]);
  });
});

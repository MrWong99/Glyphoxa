import { afterEach, describe, it, expect, vi } from "vitest";
import { renderHook } from "@testing-library/react";

import { PENDING_TTL_MS, requestUi, resetUiRequests, useUiRequest } from "./assistantEvents";

// The assistant ↔ screen UI-request seam (ADR-0080).

afterEach(() => {
  resetUiRequests();
  vi.restoreAllMocks();
});

describe("requestUi / useUiRequest", () => {
  it("runs a mounted screen's handler at once", () => {
    const open = vi.fn();
    renderHook(() => useUiRequest("new_npc", open));
    expect(requestUi("new_npc")).toBe(true);
    expect(open).toHaveBeenCalledTimes(1);
    expect(requestUi("new_npc")).toBe(true);
    expect(open).toHaveBeenCalledTimes(2);
  });

  it("holds a request made before the screen mounted, and hands it over once", () => {
    expect(requestUi("new_npc")).toBe(false);
    const first = vi.fn();
    renderHook(() => useUiRequest("new_npc", first));
    expect(first).toHaveBeenCalledTimes(1);
    // Taken: a second screen mounting later does not get it again.
    const second = vi.fn();
    renderHook(() => useUiRequest("new_npc", second));
    expect(second).not.toHaveBeenCalled();
    expect(first).toHaveBeenCalledTimes(1);
  });

  it("drops a pending request once its TTL has passed", () => {
    let now = 1_000_000;
    vi.spyOn(Date, "now").mockImplementation(() => now);
    expect(requestUi("new_npc")).toBe(false);
    now += PENDING_TTL_MS + 1;
    const open = vi.fn();
    renderHook(() => useUiRequest("new_npc", open));
    expect(open).not.toHaveBeenCalled();
  });

  it("still hands over a pending request right at its TTL", () => {
    let now = 1_000_000;
    vi.spyOn(Date, "now").mockImplementation(() => now);
    requestUi("new_npc");
    now += PENDING_TTL_MS;
    const open = vi.fn();
    renderHook(() => useUiRequest("new_npc", open));
    expect(open).toHaveBeenCalledTimes(1);
  });

  it("ignores requests while disabled (a Guest) and leaves the pending one alone", () => {
    const open = vi.fn();
    const { rerender } = renderHook(({ enabled }) => useUiRequest("new_npc", open, enabled), {
      initialProps: { enabled: false },
    });
    expect(requestUi("new_npc")).toBe(false);
    expect(open).not.toHaveBeenCalled();
    // Pending, not consumed by the disabled listener: enabling picks it up.
    rerender({ enabled: true });
    expect(open).toHaveBeenCalledTimes(1);
    rerender({ enabled: false });
    expect(requestUi("new_npc")).toBe(false);
    expect(open).toHaveBeenCalledTimes(1);
  });

  it("stops listening on unmount", () => {
    const open = vi.fn();
    const { unmount } = renderHook(() => useUiRequest("new_npc", open));
    unmount();
    expect(requestUi("new_npc")).toBe(false);
    expect(open).not.toHaveBeenCalled();
  });

  it("calls the latest handler without re-subscribing", () => {
    const a = vi.fn();
    const b = vi.fn();
    const { rerender } = renderHook(({ h }) => useUiRequest("new_npc", h), { initialProps: { h: a } });
    rerender({ h: b });
    requestUi("new_npc");
    expect(a).not.toHaveBeenCalled();
    expect(b).toHaveBeenCalledTimes(1);
  });

  it("forgets listeners and pending requests on reset", () => {
    const open = vi.fn();
    renderHook(() => useUiRequest("new_npc", open));
    resetUiRequests();
    expect(requestUi("new_npc")).toBe(false);
    expect(open).not.toHaveBeenCalled();
    resetUiRequests();
    const later = vi.fn();
    renderHook(() => useUiRequest("new_npc", later));
    expect(later).not.toHaveBeenCalled();
  });
});

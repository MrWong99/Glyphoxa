import { afterEach, describe, expect, it, vi } from "vitest";

vi.mock("sonner", () => ({
  toast: Object.assign(vi.fn(), {
    error: vi.fn(),
    success: vi.fn(),
    warning: vi.fn(),
    info: vi.fn(),
    loading: vi.fn(() => "toast-7"),
    dismiss: vi.fn(),
  }),
  Toaster: () => null,
}));

import { toast } from "sonner";
import { inlineReporter, toastReporter, type InlineStatus } from "./reporters";

afterEach(() => {
  vi.clearAllMocks();
});

describe("toastReporter", () => {
  it("says each outcome once, in its own tone", () => {
    toastReporter().settle({ kind: "done", message: "Bart is muted." });
    expect(toast.success).toHaveBeenCalledExactlyOnceWith("Bart is muted.", { id: undefined });

    toastReporter().settle({ kind: "unconfirmed", message: "Not confirmed." });
    expect(toast.warning).toHaveBeenCalledExactlyOnceWith("Not confirmed.", { id: undefined });

    toastReporter().settle({ kind: "cancelled", message: "Still working on that." });
    expect(toast.info).toHaveBeenCalledExactlyOnceWith("Still working on that.", { id: undefined });

    toastReporter().settle({ kind: "handoff" });
    toastReporter().settle({ kind: "cancelled" });
    expect(toast.dismiss).not.toHaveBeenCalled();
    expect(vi.mocked(toast.success).mock.calls).toHaveLength(1);
  });

  it("offers a refusal's remedy as the toast's action", () => {
    const go = vi.fn();
    toastReporter().settle({ kind: "refused", message: "Needs a live session.", remedy: { label: "Start session", run: go } });
    const [message, options] = vi.mocked(toast.error).mock.calls[0];
    expect(message).toBe("Needs a live session.");
    const action = (options as { action: { label: string; onClick: () => void } }).action;
    expect(action.label).toBe("Start session");
    action.onClick();
    expect(go).toHaveBeenCalledOnce();

    toastReporter().settle({ kind: "refused", message: "No." });
    expect(vi.mocked(toast.error).mock.calls[1][1]).toEqual({ id: undefined, action: undefined });
  });

  it("turns the progress toast into the result: one toast for one run", () => {
    const reporter = toastReporter();
    reporter.pending("Writing the recap.");
    reporter.pending("Posting the recap…");
    expect(vi.mocked(toast.loading).mock.calls).toEqual([
      ["Writing the recap.", { id: undefined }],
      ["Posting the recap…", { id: "toast-7" }],
    ]);
    reporter.settle({ kind: "done", message: "Recap posted to #general." });
    expect(toast.success).toHaveBeenCalledExactlyOnceWith("Recap posted to #general.", { id: "toast-7" });
  });

  it("takes the progress toast away when a dialog or a screen took over", () => {
    const handed = toastReporter();
    handed.pending("Working on it…");
    handed.settle({ kind: "handoff" });
    const cancelled = toastReporter();
    cancelled.pending("Working on it…");
    cancelled.settle({ kind: "cancelled" });
    expect(vi.mocked(toast.dismiss).mock.calls).toEqual([["toast-7"], ["toast-7"]]);
  });
});

describe("inlineReporter", () => {
  it("reports into the surface while it is there", () => {
    const seen: (InlineStatus | null)[] = [];
    const reporter = inlineReporter((s) => seen.push(s), { current: true });
    reporter.pending("Writing the recap.");
    reporter.settle({ kind: "done", message: "Recap ready." });
    reporter.settle({ kind: "refused", message: "No." });
    reporter.settle({ kind: "cancelled", message: "Still working on that." });
    expect(seen).toEqual([
      { kind: "pending", message: "Writing the recap." },
      { kind: "done", message: "Recap ready." },
      { kind: "refused", message: "No." },
      { kind: "cancelled", message: "Still working on that." },
    ]);
    expect(toast.success).not.toHaveBeenCalled();
    expect(toast.error).not.toHaveBeenCalled();
  });

  it("clears the region when something else took over", () => {
    const seen: (InlineStatus | null)[] = [];
    const reporter = inlineReporter((s) => seen.push(s), { current: true });
    reporter.settle({ kind: "handoff" });
    reporter.settle({ kind: "cancelled" });
    expect(seen).toEqual([null, null]);
  });

  it("falls back to a toast once the surface is gone", () => {
    const setStatus = vi.fn();
    const mounted = { current: true };
    const reporter = inlineReporter(setStatus, mounted);
    reporter.pending("Writing the recap.");
    mounted.current = false;
    reporter.settle({ kind: "done", message: "Recap ready." });
    expect(setStatus).toHaveBeenCalledExactlyOnceWith({ kind: "pending", message: "Writing the recap." });
    expect(toast.success).toHaveBeenCalledExactlyOnceWith("Recap ready.", { id: undefined });
  });
});

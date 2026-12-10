import { toast } from "sonner";

import type { Outcome, Reporter } from "./types";

// How a Table Action's outcome reaches the GM. The feedback rule (ADR-0017):
// one run is reported once, where the GM asked for it — inline on the surface
// that stays open (the Action bar, a form, the palette's own status region),
// as a toast when the surface has gone (the palette closes before most runs).
//
// Privacy: a reporter only ever receives the sentences executors.ts builds, so
// neither what an NPC was made to say nor a GM Directive's note can reach a
// toast or a status region through here.

/** What a surface that reports inline shows: a run in flight, or how it ended. */
export type InlineStatus = { kind: "pending"; message: string } | Outcome;

/**
 * Reports as toasts. A slow run (a recap being written) shows one loading
 * toast that then BECOMES the result — the same toast id — so one run never
 * leaves two toasts behind.
 */
export function toastReporter(): Reporter {
  let id: string | number | undefined;
  return {
    pending(message) {
      id = toast.loading(message, { id });
    },
    settle(outcome) {
      switch (outcome.kind) {
        case "done":
          toast.success(outcome.message, { id });
          break;
        case "refused":
          toast.error(outcome.message, {
            id,
            action: outcome.remedy ? { label: outcome.remedy.label, onClick: outcome.remedy.run } : undefined,
          });
          break;
        case "unconfirmed":
          // A warning, and deliberately no retry: it may still take effect.
          toast.warning(outcome.message, { id });
          break;
        case "cancelled":
          if (outcome.message) toast.info(outcome.message, { id });
          else if (id !== undefined) toast.dismiss(id);
          break;
        case "handoff":
          if (id !== undefined) toast.dismiss(id);
          break;
      }
      id = undefined;
    },
  };
}

/**
 * Reports into a surface's own status region through `setStatus`. A handoff
 * (a form, a dialog or another screen took over) clears the region.
 *
 * `mountedRef` says whether that surface is still there: a run can outlive it
 * (a recap takes up to two minutes; the GM closes the sheet). What it has to
 * say then is said as a toast instead of being dropped.
 */
export function inlineReporter(
  setStatus: (status: InlineStatus | null) => void,
  mountedRef: { readonly current: boolean },
): Reporter {
  const fallback = toastReporter();
  return {
    pending(message) {
      if (mountedRef.current) setStatus({ kind: "pending", message });
      else fallback.pending(message);
    },
    settle(outcome) {
      if (!mountedRef.current) {
        fallback.settle(outcome);
        return;
      }
      if (outcome.kind === "handoff" || (outcome.kind === "cancelled" && !outcome.message)) setStatus(null);
      else setStatus(outcome);
    },
  };
}

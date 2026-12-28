import { useEffect, useRef } from "react";

// The App Assistant's UI-request seam (ADR-0080).
//
// The assistant lives in the shell, but some of what it can open lives in a
// screen: the New NPC dialog is the Cast view's. The shell cannot reach into a
// screen, and a screen must not import the assistant, so the two meet here:
//
//   - the assistant calls requestUi("new_npc") — after navigating to the
//     screen that owns it when needed;
//   - the owning screen calls useUiRequest("new_npc", open) and opens its
//     dialog when asked.
//
// A request made while no screen is listening yet (the navigation is still in
// flight) is held as PENDING and handed to the first listener that mounts
// within PENDING_TTL_MS — so "go to Cast and open New NPC" is one step for the
// GM, not two. Nothing here talks to the server.

/** The screen-owned UI an assistant request can open. */
export type ScreenUiRequest = "new_npc";

type Listener = () => void;

const listeners = new Map<ScreenUiRequest, Set<Listener>>();
const pending = new Map<ScreenUiRequest, number>();

/** How long a request waits for its screen to mount before it is dropped. */
export const PENDING_TTL_MS = 5_000;

/**
 * Asks the screen that owns `request` to open it. Returns true when a mounted
 * screen took it at once, false when it is now pending for the next one.
 */
export function requestUi(request: ScreenUiRequest): boolean {
  const set = listeners.get(request);
  if (set && set.size > 0) {
    pending.delete(request);
    for (const l of set) l();
    return true;
  }
  pending.set(request, Date.now() + PENDING_TTL_MS);
  return false;
}

/** Takes a pending request (if one is still fresh), so it fires exactly once. */
function takePending(request: ScreenUiRequest): boolean {
  const until = pending.get(request);
  if (until === undefined) return false;
  pending.delete(request);
  return Date.now() <= until;
}

/**
 * Called by the screen that owns `request`: `handler` runs whenever the
 * assistant asks for it, including once on mount for a request made while the
 * screen was still on its way. Pass enabled=false where the viewer may not
 * open it (a Campaign Guest), so a request is never honoured there.
 */
export function useUiRequest(request: ScreenUiRequest, handler: () => void, enabled = true): void {
  const ref = useRef(handler);
  ref.current = handler;
  useEffect(() => {
    if (!enabled) return;
    const listener = () => ref.current();
    let set = listeners.get(request);
    if (!set) {
      set = new Set();
      listeners.set(request, set);
    }
    set.add(listener);
    if (takePending(request)) listener();
    return () => {
      set.delete(listener);
    };
  }, [request, enabled]);
}

/** Test seam: forgets every listener and pending request. */
export function resetUiRequests(): void {
  listeners.clear();
  pending.clear();
}

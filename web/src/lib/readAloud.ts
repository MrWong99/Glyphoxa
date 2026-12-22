import { useSyncExternalStore } from "react";
import { Code, ConnectError } from "@connectrpc/connect";

import { playAudioBlob } from "@/lib/audio";
import {
  errorMessage,
  isAllowanceExhausted,
  isPaidCallsBusy,
  isPlatformBudgetExhausted,
} from "@/lib/connectError";
import { readAloud, type ReadAloudRequest } from "@/lib/voiceApi";
import type { TFunc } from "@/i18n";

// Singleton browser read-aloud manager (ADR-0077).
//
// Only one read-aloud clip may load or play at a time across the entire SPA:
// starting a new clip cleanly aborts any in-flight request or active playback
// and releases its object URL / <audio> element. Long prose (Wiki entries,
// Recaps, Butler replies > 4,000 runes) is split client-side into sequential
// segments well within the 4,000-rune server Field Cap so playback starts
// quickly and never trips InvalidArgument.

/** Segment rune cap per ReadAloud RPC (safely below the 4,000-rune Field Cap). */
export const MAX_READ_ALOUD_SEGMENT_RUNES = 1800;

export type ReadAloudPhase = "idle" | "loading" | "playing";

export interface ReadAloudSnapshot {
  ownerId: string | null;
  phase: ReadAloudPhase;
}

const IDLE: ReadAloudSnapshot = { ownerId: null, phase: "idle" };

let snapshot: ReadAloudSnapshot = IDLE;
let activeController: AbortController | null = null;
const listeners = new Set<() => void>();

function emit(next: ReadAloudSnapshot) {
  snapshot = next;
  for (const listener of listeners) listener();
}

function subscribe(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

export function getReadAloudSnapshot(): ReadAloudSnapshot {
  return snapshot;
}

/** Subscribes to the current read-aloud playback state for one button/owner. */
export function useReadAloudPhase(ownerId: string): ReadAloudPhase {
  const snap = useSyncExternalStore(subscribe, getReadAloudSnapshot, getReadAloudSnapshot);
  return snap.ownerId === ownerId ? snap.phase : "idle";
}

/** Stops any active or loading read-aloud clip immediately. */
export function stopReadAloud(): void {
  const ctrl = activeController;
  activeController = null;
  if (ctrl) ctrl.abort();
  if (snapshot.phase !== "idle" || snapshot.ownerId !== null) {
    emit(IDLE);
  }
}

/** Stops playback only if `ownerId` is currently the active owner (for unmount cleanup). */
export function stopReadAloudIfOwner(ownerId: string): void {
  if (snapshot.ownerId === ownerId) {
    stopReadAloud();
  }
}

/**
 * Splits prose into sequential segments of at most `maxRunes` Unicode code
 * points (matching Go's `utf8.RuneCountInString`), preferring paragraph,
 * newline, sentence-ending punctuation, and whitespace boundaries.
 */
export function splitReadAloudSegments(
  text: string,
  maxRunes: number = MAX_READ_ALOUD_SEGMENT_RUNES,
): string[] {
  const trimmed = text.trim();
  if (!trimmed) return [];
  const runes = Array.from(trimmed);
  if (maxRunes <= 0 || runes.length <= maxRunes) {
    return [trimmed];
  }

  const segments: string[] = [];
  let start = 0;
  while (start < runes.length) {
    while (start < runes.length && /\s/.test(runes[start])) start++;
    if (start >= runes.length) break;

    const remaining = runes.length - start;
    if (remaining <= maxRunes) {
      const part = runes.slice(start).join("").trim();
      if (part) segments.push(part);
      break;
    }

    const end = start + maxRunes;
    const minCut = start + Math.floor(maxRunes / 3);
    let cut = -1;

    // 1. Prefer paragraph break (\n\n).
    for (let i = end - 1; i > minCut; i--) {
      if (runes[i] === "\n" && runes[i - 1] === "\n") {
        cut = i + 1;
        break;
      }
    }
    // 2. Prefer single newline.
    if (cut === -1) {
      for (let i = end - 1; i >= minCut; i--) {
        if (runes[i] === "\n") {
          cut = i + 1;
          break;
        }
      }
    }
    // 3. Prefer sentence-ending punctuation followed by whitespace.
    if (cut === -1) {
      for (let i = end - 1; i >= minCut; i--) {
        const ch = runes[i];
        if ((ch === "." || ch === "!" || ch === "?" || ch === ";") && (i + 1 === end || /\s/.test(runes[i + 1]))) {
          cut = i + 1;
          break;
        }
      }
    }
    // 4. Fall back to whitespace boundary.
    if (cut === -1) {
      for (let i = end - 1; i >= minCut; i--) {
        if (/\s/.test(runes[i])) {
          cut = i + 1;
          break;
        }
      }
    }
    if (cut === -1) cut = end;

    const part = runes.slice(start, cut).join("").trim();
    if (part) segments.push(part);
    start = cut;
  }

  return segments;
}

export function formatReadAloudError(err: unknown, t: TFunc): string {
  const name = (err as { name?: string } | null)?.name;
  if (name === "NotAllowedError") {
    return t("voice.errAutoplayBlocked");
  }
  const ce = ConnectError.from(err);
  if (isAllowanceExhausted(ce) || isPlatformBudgetExhausted(ce)) {
    return t("voice.errSpendCap");
  }
  if (isPaidCallsBusy(ce) || ce.code === Code.ResourceExhausted) {
    return t("voice.errRateLimited");
  }
  if (ce.code === Code.FailedPrecondition) {
    return t("voice.errReadAloudNotConfigured");
  }
  return t("voice.errReadAloudFailed", { message: errorMessage(ce) });
}

function playSingleBlob(
  audio: Uint8Array,
  contentType: string,
  signal: AbortSignal,
): Promise<boolean> {
  return new Promise<boolean>((resolve, reject) => {
    let settled = false;
    const finish = (completed: boolean) => {
      if (settled) return;
      settled = true;
      signal.removeEventListener("abort", onAbort);
      resolve(completed);
    };

    const onAbort = () => finish(false);
    signal.addEventListener("abort", onAbort, { once: true });

    playAudioBlob(audio, contentType, {
      signal,
      onEnded: () => finish(true),
    }).catch((playErr: unknown) => {
      signal.removeEventListener("abort", onAbort);
      if (settled) return;
      settled = true;
      if (signal.aborted) {
        resolve(false);
      } else {
        reject(playErr);
      }
    });
  });
}

/**
 * Starts reading `req.text` aloud in the browser for `ownerId`.
 * Stops any previously loading/playing clip first. Long text is segmented and
 * played back-to-back under one AbortController. Returns `true` when playback
 * completed naturally, `false` if aborted/superseded. Throws on error so the
 * caller can surface a toast.
 */
export async function playReadAloud(
  ownerId: string,
  req: ReadAloudRequest,
): Promise<boolean> {
  const segments = splitReadAloudSegments(req.text);
  if (segments.length === 0) return false;

  // Cancel any earlier clip before starting the new one.
  if (activeController) {
    activeController.abort();
    activeController = null;
  }

  const controller = new AbortController();
  activeController = controller;
  const isCurrent = () => activeController === controller && !controller.signal.aborted;

  emit({ ownerId, phase: "loading" });

  try {
    for (let i = 0; i < segments.length; i++) {
      if (!isCurrent()) return false;
      if (i === 0) {
        emit({ ownerId, phase: "loading" });
      }
      const res = await readAloud({ ...req, text: segments[i] }, { signal: controller.signal });
      if (!isCurrent()) return false;

      emit({ ownerId, phase: "playing" });
      const completed = await playSingleBlob(res.audio, res.contentType, controller.signal);
      if (!completed || !isCurrent()) {
        return false;
      }
    }

    if (activeController === controller) {
      activeController = null;
      emit(IDLE);
    }
    return true;
  } catch (err) {
    if (activeController === controller) {
      activeController = null;
      emit(IDLE);
    }
    if (controller.signal.aborted || (err as { name?: string } | null)?.name === "AbortError") {
      return false;
    }
    throw err;
  }
}

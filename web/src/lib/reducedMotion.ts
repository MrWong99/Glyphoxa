import { useEffect, useSyncExternalStore } from "react";

// Reduced-motion preference (ADR-0017 / #833).
//
// Two sources can enable reduced motion:
//   1. The OS / browser media query `(prefers-reduced-motion: reduce)`, honored
//      automatically by every stylesheet's `@media (prefers-reduced-motion: reduce)`
//      rules.
//   2. The explicit in-app toggle, persisted in localStorage under
//      `gx-reduce-motion` and reflected onto the document root as
//      `data-reduce-motion="true"`, which flips the same motion tokens and rules
//      via `:root[data-reduce-motion="true"]` selectors.
//
// No React Context provider is needed (ADR-0017: "no theme-context plumbing"):
// consumers subscribe via `useSyncExternalStore`, and `initReduceMotion()` sets
// the root attribute before the first paint in `main.tsx`.

const STORAGE_KEY = "gx-reduce-motion";
const ROOT_ATTR = "data-reduce-motion";
const MEDIA_QUERY = "(prefers-reduced-motion: reduce)";

const listeners = new Set<() => void>();

function notify() {
  for (const fn of listeners) fn();
}

/** Reads the user's explicit in-app reduced-motion toggle from localStorage. */
export function readReduceMotionPref(): boolean {
  try {
    return localStorage.getItem(STORAGE_KEY) === "1";
  } catch {
    // Storage unavailable (privacy mode) — fall back to OS preference only.
    return false;
  }
}

/** Reports whether the OS / browser currently asks for reduced motion. */
export function systemPrefersReducedMotion(): boolean {
  if (typeof window === "undefined" || typeof window.matchMedia !== "function") return false;
  return window.matchMedia(MEDIA_QUERY).matches;
}

/**
 * Reports whether reduced motion is currently in effect from either the user's
 * in-app toggle or the OS `(prefers-reduced-motion: reduce)` preference.
 */
export function prefersReducedMotion(): boolean {
  return readReduceMotionPref() || systemPrefersReducedMotion();
}

/** Returns `"auto"` when reduced motion is active, otherwise `"smooth"`. */
export function scrollBehavior(): ScrollBehavior {
  return prefersReducedMotion() ? "auto" : "smooth";
}

/** Syncs the `data-reduce-motion` attribute on `document.documentElement`. */
export function applyReduceMotionAttr(reduced: boolean): void {
  if (typeof document === "undefined") return;
  if (reduced) {
    document.documentElement.setAttribute(ROOT_ATTR, "true");
  } else {
    document.documentElement.removeAttribute(ROOT_ATTR);
  }
}

/** Applies any stored reduced-motion preference to `<html>` before first paint. */
export function initReduceMotion(): boolean {
  const reduced = readReduceMotionPref();
  applyReduceMotionAttr(reduced);
  return reduced;
}

/** Persists the explicit in-app reduced-motion toggle and updates `<html data-reduce-motion>`. */
export function setReduceMotionPref(reduced: boolean): void {
  try {
    if (reduced) localStorage.setItem(STORAGE_KEY, "1");
    else localStorage.removeItem(STORAGE_KEY);
  } catch {
    // Storage unavailable — still apply for this visit.
  }
  applyReduceMotionAttr(reduced);
  notify();
}

function subscribePref(onStoreChange: () => void): () => void {
  listeners.add(onStoreChange);
  const onStorage = (e: StorageEvent) => {
    if (e.key === null || e.key === STORAGE_KEY) {
      applyReduceMotionAttr(readReduceMotionPref());
      onStoreChange();
    }
  };
  if (typeof window !== "undefined") {
    window.addEventListener("storage", onStorage);
  }
  return () => {
    listeners.delete(onStoreChange);
    if (typeof window !== "undefined") {
      window.removeEventListener("storage", onStorage);
    }
  };
}

function subscribeSystem(onStoreChange: () => void): () => void {
  if (typeof window === "undefined" || typeof window.matchMedia !== "function") return () => {};
  const mql = window.matchMedia(MEDIA_QUERY);
  if (typeof mql.addEventListener !== "function") return () => {};
  mql.addEventListener("change", onStoreChange);
  return () => mql.removeEventListener("change", onStoreChange);
}

/**
 * React hook for reading and toggling the reduced-motion preference.
 *
 * - `reduced`: the explicit in-app toggle (`localStorage` + `data-reduce-motion="true"`)
 * - `systemReduced`: live `(prefers-reduced-motion: reduce)` match
 * - `effectiveReduced`: true when either `reduced` or `systemReduced` is true
 */
export function useReduceMotion() {
  const reduced = useSyncExternalStore(subscribePref, readReduceMotionPref, () => false);
  const systemReduced = useSyncExternalStore(subscribeSystem, systemPrefersReducedMotion, () => false);

  useEffect(() => {
    applyReduceMotionAttr(reduced);
  }, [reduced]);

  return {
    reduced,
    systemReduced,
    effectiveReduced: reduced || systemReduced,
    setReduced: setReduceMotionPref,
    toggle: () => setReduceMotionPref(!readReduceMotionPref()),
  };
}

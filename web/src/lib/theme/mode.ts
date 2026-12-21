import { useSyncExternalStore } from "react";

// Document theme mode synchronization (ADR-0017 / ADR-0076, #872).
//
// Keeps the four browser/UI colour-mode signals aligned with a single source of
// truth — without React Context plumbing:
//   1. `document.documentElement.dataset.themeMode` (`data-theme-mode="dark"|"light"`)
//   2. `<meta name="color-scheme">`
//   3. `<meta name="theme-color">`
//   4. Sonner `<Toaster theme={mode} />` via `useThemeMode()`
//
// Arcane Dark (`"dark"`) is the default built-in mode. Slice #873 extends this
// directory with full declarative Theme Package application and paint caching.

export type ThemeMode = "dark" | "light";

export const DEFAULT_THEME_MODE: ThemeMode = "dark";

/** Canonical `--surface-base` hex colours for the two built-in reference themes. */
export const BUILTIN_THEME_COLORS: Record<ThemeMode, string> = {
  dark: "#1d1133",
  light: "#f7f5fc",
};

const listeners = new Set<() => void>();

function notify(): void {
  for (const fn of listeners) fn();
}

function isThemeMode(value: string | undefined): value is ThemeMode {
  return value === "dark" || value === "light";
}

/**
 * Reads the active theme mode from `document.documentElement.dataset.themeMode`,
 * defaulting to `"dark"` (Arcane Dark) when unset or outside a browser DOM.
 */
export function getThemeMode(): ThemeMode {
  if (typeof document === "undefined") return DEFAULT_THEME_MODE;
  const current = document.documentElement.dataset.themeMode;
  return isThemeMode(current) ? current : DEFAULT_THEME_MODE;
}

function upsertMeta(name: string, content: string): void {
  if (typeof document === "undefined" || !document.head) return;
  let meta = document.head.querySelector<HTMLMetaElement>(`meta[name="${name}"]`);
  if (!meta) {
    meta = document.createElement("meta");
    meta.setAttribute("name", name);
    document.head.appendChild(meta);
  }
  meta.setAttribute("content", content);
}

function resolveThemeColor(mode: ThemeMode, explicit?: string): string {
  if (explicit && explicit.trim() !== "") return explicit.trim();
  if (typeof window !== "undefined" && typeof window.getComputedStyle === "function") {
    const computed = window.getComputedStyle(document.documentElement).getPropertyValue("--surface-base").trim();
    if (computed !== "") return computed;
  }
  return BUILTIN_THEME_COLORS[mode];
}

export interface ApplyThemeModeOptions {
  /**
   * Optional explicit `<meta name="theme-color">` value (e.g. a custom theme's
   * resolved `--surface-base`). When omitted, reads computed `--surface-base`
   * and falls back to the built-in colour for `mode`.
   */
  themeColor?: string;
}

/**
 * Synchronizes `document.documentElement.dataset.themeMode`,
 * `<meta name="color-scheme">`, `<meta name="theme-color">`, and notifies
 * subscribed React consumers (such as Sonner `<Toaster theme={mode} />`).
 */
export function applyThemeMode(mode: ThemeMode, options?: ApplyThemeModeOptions): void {
  if (typeof document !== "undefined") {
    document.documentElement.dataset.themeMode = mode;
    upsertMeta("color-scheme", mode);
    upsertMeta("theme-color", resolveThemeColor(mode, options?.themeColor));
  }
  notify();
}

/**
 * Initializes document theme mode metadata before the first React render,
 * preserving Arcane Dark as default unless `data-theme-mode` was already set.
 */
export function initThemeMode(): ThemeMode {
  const mode = getThemeMode();
  applyThemeMode(mode);
  return mode;
}

/** Subscribes to theme mode changes (both programmatic and root attribute mutations). */
export function subscribeThemeMode(onStoreChange: () => void): () => void {
  listeners.add(onStoreChange);
  let observer: MutationObserver | undefined;
  if (typeof document !== "undefined" && typeof MutationObserver !== "undefined") {
    observer = new MutationObserver(() => {
      onStoreChange();
    });
    observer.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ["data-theme-mode"],
    });
  }
  return () => {
    listeners.delete(onStoreChange);
    observer?.disconnect();
  };
}

/** React hook returning the active `"dark" | "light"` theme mode. */
export function useThemeMode(): ThemeMode {
  return useSyncExternalStore(subscribeThemeMode, getThemeMode, () => DEFAULT_THEME_MODE);
}

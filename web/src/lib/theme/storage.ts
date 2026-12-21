import { normalizeHex } from "./contrast";
import { MANAGED_THEME_VARS, deriveThemeTokens } from "./derive";
import { BUILTIN_THEME_COLORS, DEFAULT_THEME_MODE, applyThemeMode, type ThemeMode } from "./mode";
import type { ThemeDefinition, WallpaperVeil } from "./schema";

// Browser-local theme preferences, no-flash paint cache, and DOM application
// (ADR-0076 §§4–5, #873).

export const FORCE_PERSONAL_KEY = "gx-theme-force-personal";
export const STRONG_VEIL_KEY = "gx-theme-strong-veil";
export const PAINT_CACHE_KEY = "gx-theme-paint-cache";

const MANAGED_VAR_SET = new Set<string>(MANAGED_THEME_VARS);

export interface PaintCacheSnapshot {
  mode: ThemeMode;
  themeColor: string;
  tokens?: Record<string, string>;
}

function readBoolPref(key: string): boolean {
  try {
    return localStorage.getItem(key) === "1";
  } catch {
    return false;
  }
}

function writeBoolPref(key: string, enabled: boolean): void {
  try {
    if (enabled) localStorage.setItem(key, "1");
    else localStorage.removeItem(key);
  } catch {
    // Storage unavailable (private browsing); in-memory state still works.
  }
}

export function readForcePersonalPref(): boolean {
  return readBoolPref(FORCE_PERSONAL_KEY);
}

export function writeForcePersonalPref(enabled: boolean): void {
  writeBoolPref(FORCE_PERSONAL_KEY, enabled);
}

export function readStrongVeilPref(): boolean {
  return readBoolPref(STRONG_VEIL_KEY);
}

export function writeStrongVeilPref(enabled: boolean): void {
  writeBoolPref(STRONG_VEIL_KEY, enabled);
}

/**
 * Returns `true` only for authenticated app shell paths (`/c/...` and `/t/...`).
 * All unauthenticated / public routes (`/`, `/login`, `/landing`, `/imprint`,
 * `/impressum`, `/privacy`, `/datenschutz`, `/terms`, `/nutzungsbedingungen`,
 * `/join/...`, `/onboarding/...`) stay Arcane Dark per ADR-0076 §3.
 */
export function isAuthenticatedThemePath(pathname: string): boolean {
  return /^\/(c|t)(\/|$)/.test(pathname);
}

/**
 * Removes every inline theme custom property managed by the runtime Theme
 * Engine from `document.documentElement`, leaving zero residual state.
 */
export function clearManagedThemeVars(): void {
  if (typeof document === "undefined") return;
  const style = document.documentElement.style;
  for (const prop of MANAGED_THEME_VARS) {
    style.removeProperty(prop);
  }
}

/**
 * Synchronizes wallpaper root attributes (`data-has-wallpaper`,
 * `data-wallpaper-veil`, `data-strong-veil`) on `document.documentElement`.
 */
export function syncWallpaperRootAttrs(opts: {
  hasWallpaper: boolean;
  veil?: WallpaperVeil;
  strongVeil?: boolean;
}): void {
  if (typeof document === "undefined") return;
  const el = document.documentElement;
  if (opts.hasWallpaper) {
    el.setAttribute("data-has-wallpaper", "true");
    el.setAttribute("data-wallpaper-veil", opts.veil ?? "medium");
    if (opts.strongVeil) el.setAttribute("data-strong-veil", "true");
    else el.removeAttribute("data-strong-veil");
  } else {
    el.removeAttribute("data-has-wallpaper");
    el.removeAttribute("data-wallpaper-veil");
    el.removeAttribute("data-strong-veil");
  }
}

/**
 * Applies a resolved `ThemeDefinition` (built-in or custom) to
 * `document.documentElement`, synchronizing `data-theme-mode`, `<meta>` tags,
 * and React subscribers. Built-in themes clear all inline custom property
 * overrides with zero residual state.
 */
export function applyThemeToDocument(theme: ThemeDefinition): PaintCacheSnapshot {
  if (theme.kind === "builtin") {
    clearManagedThemeVars();
    applyThemeMode(theme.mode, { themeColor: BUILTIN_THEME_COLORS[theme.mode] });
    return {
      mode: theme.mode,
      themeColor: BUILTIN_THEME_COLORS[theme.mode],
    };
  }

  const derived = deriveThemeTokens(theme.manifest);
  if (typeof document !== "undefined") {
    const style = document.documentElement.style;
    for (const prop of MANAGED_THEME_VARS) {
      const value = derived.tokens[prop];
      if (value !== undefined) style.setProperty(prop, value);
      else style.removeProperty(prop);
    }
  }
  applyThemeMode(derived.mode, { themeColor: derived.themeColor });
  return {
    mode: derived.mode,
    themeColor: derived.themeColor,
    tokens: derived.tokens,
  };
}

/**
 * Resets the document cleanly to the built-in Arcane Dark default with no
 * inline overrides and no wallpaper state.
 */
export function resetDocumentTheme(): void {
  clearManagedThemeVars();
  syncWallpaperRootAttrs({ hasWallpaper: false });
  applyThemeMode(DEFAULT_THEME_MODE, { themeColor: BUILTIN_THEME_COLORS[DEFAULT_THEME_MODE] });
}

export function writePaintCache(snapshot: PaintCacheSnapshot): void {
  try {
    localStorage.setItem(PAINT_CACHE_KEY, JSON.stringify(snapshot));
  } catch {
    // Ignore storage quota / privacy mode errors.
  }
}

export function clearPaintCache(): void {
  try {
    localStorage.removeItem(PAINT_CACHE_KEY);
  } catch {
    // Ignore storage errors.
  }
}

function isSafeCssTokenValue(value: string): boolean {
  // Reject braces, semicolons, `url(`, or CSS escapes in cached token values.
  return value.length > 0 && value.length <= 200 && !/[{};\\]|url\s*\(/i.test(value);
}

export function readPaintCache(): PaintCacheSnapshot | null {
  try {
    const raw = localStorage.getItem(PAINT_CACHE_KEY);
    if (!raw) return null;
    const parsed: unknown = JSON.parse(raw);
    if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) return null;
    const rec = parsed as Record<string, unknown>;
    if (rec.mode !== "dark" && rec.mode !== "light") return null;
    const themeColor =
      typeof rec.themeColor === "string"
        ? normalizeHex(rec.themeColor) ?? BUILTIN_THEME_COLORS[rec.mode]
        : BUILTIN_THEME_COLORS[rec.mode];

    let tokens: Record<string, string> | undefined;
    if (rec.tokens !== undefined) {
      if (typeof rec.tokens !== "object" || rec.tokens === null || Array.isArray(rec.tokens)) {
        return null;
      }
      tokens = {};
      for (const [k, v] of Object.entries(rec.tokens as Record<string, unknown>)) {
        if (!MANAGED_VAR_SET.has(k) || typeof v !== "string" || !isSafeCssTokenValue(v)) {
          continue;
        }
        tokens[k] = v;
      }
    }

    return {
      mode: rec.mode,
      themeColor,
      ...(tokens && Object.keys(tokens).length > 0 ? { tokens } : {}),
    };
  } catch {
    return null;
  }
}

/**
 * Synchronous no-flash boot helper invoked at the top of `web/src/main.tsx`
 * before `createRoot(...)` (CSP `script-src 'self'` disallows inline scripts in
 * `index.html`).
 *
 * Skips applying any cached custom/light theme on unauthenticated routes so
 * `/login`, `/landing`, `/imprint`, `/privacy`, `/terms`, and `/join` always
 * paint Arcane Dark on the very first frame.
 */
export function hydrateThemeFromPaintCache(
  pathname: string = typeof window !== "undefined" ? window.location.pathname : "/",
): ThemeMode {
  if (!isAuthenticatedThemePath(pathname)) {
    resetDocumentTheme();
    return DEFAULT_THEME_MODE;
  }

  const cached = readPaintCache();
  if (!cached) {
    resetDocumentTheme();
    return DEFAULT_THEME_MODE;
  }

  clearManagedThemeVars();
  if (typeof document !== "undefined" && cached.tokens) {
    const style = document.documentElement.style;
    for (const [prop, value] of Object.entries(cached.tokens)) {
      style.setProperty(prop, value);
    }
  }
  applyThemeMode(cached.mode, { themeColor: cached.themeColor });
  return cached.mode;
}

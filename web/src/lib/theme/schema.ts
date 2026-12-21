import { normalizeHex, normalizeHexWithAlpha } from "./contrast";
import type { ThemeMode } from "./mode";

// Declarative Theme Package manifest schema & validation (ADR-0076 §§2–3).

export const THEME_SCHEMA_VERSION = 1 as const;
export const MAX_MANIFEST_BYTES = 64 * 1024;

export const BUILTIN_THEME_IDS = ["arcane-dark", "arcane-light"] as const;
export type BuiltinThemeId = (typeof BUILTIN_THEME_IDS)[number];

export const BUILTIN_THEME_NAMES = ["Arcane Dark", "Arcane Light"] as const;

export const WALLPAPER_SURFACES = ["app", "session", "planning"] as const;
export type WallpaperSurface = (typeof WALLPAPER_SURFACES)[number];

export const WALLPAPER_RENDERINGS = ["auto", "pixelated"] as const;
export type WallpaperRendering = (typeof WALLPAPER_RENDERINGS)[number];

export const WALLPAPER_VEILS = ["subtle", "medium", "strong"] as const;
export type WallpaperVeil = (typeof WALLPAPER_VEILS)[number];

export interface ThemeSeeds {
  background: string;
  foreground: string;
  primary: string;
  primaryForeground: string;
  accent: string;
}

export interface ThemeOverrides {
  sidebar?: string;
  card?: string;
  overlay?: string;
  inset?: string;
  border?: string;
  borderStrong?: string;
  link?: string;
  success?: string;
  warning?: string;
  danger?: string;
  speakerPalette?: [string, string, string, string, string, string];
  nodePalette?: [string, string, string, string, string, string, string];
}

export interface WallpaperConfig {
  src: string;
  rendering?: WallpaperRendering;
  opacity?: number;
  veil?: WallpaperVeil;
}

export interface ThemeManifest {
  schema_version: typeof THEME_SCHEMA_VERSION;
  name: string;
  description?: string;
  mode: ThemeMode;
  seeds: ThemeSeeds;
  overrides?: ThemeOverrides;
  wallpapers?: Partial<Record<WallpaperSurface, WallpaperConfig>>;
}

export interface BuiltinThemeDefinition {
  kind: "builtin";
  id: BuiltinThemeId;
  name: string;
  mode: ThemeMode;
}

export interface CustomThemeDefinition {
  kind: "custom";
  id: string;
  manifest: ThemeManifest;
  /**
   * Runtime-resolved `<img src>` URLs per wallpaper surface (e.g.
   * `/api/v1/themes/{id}/assets/{surface}` or `blob:...` during preview).
   */
  assetUrls?: Partial<Record<WallpaperSurface, string>>;
  /** Optional hint flagging animated surfaces (e.g. animated WebP / SVG). */
  animatedSurfaces?: Partial<Record<WallpaperSurface, boolean>>;
  /** True when this theme is an unsaved in-memory draft (Theme Studio / Butler). */
  isDraft?: boolean;
}

export type ThemeDefinition = BuiltinThemeDefinition | CustomThemeDefinition;

/** Reports whether a runtime ThemeDefinition is an unsaved in-memory draft. */
export function isDraftTheme(theme: ThemeDefinition): boolean {
  return theme.kind === "custom" && theme.isDraft === true;
}

export const BUILTIN_THEMES: Record<BuiltinThemeId, BuiltinThemeDefinition> = {
  "arcane-dark": {
    kind: "builtin",
    id: "arcane-dark",
    name: "Arcane Dark",
    mode: "dark",
  },
  "arcane-light": {
    kind: "builtin",
    id: "arcane-light",
    name: "Arcane Light",
    mode: "light",
  },
};

export function isBuiltinThemeId(id: string): id is BuiltinThemeId {
  return id === "arcane-dark" || id === "arcane-light";
}

export function isReservedThemeName(name: string): boolean {
  const normalized = name.trim().toLowerCase();
  return (
    BUILTIN_THEME_NAMES.some((reserved) => reserved.toLowerCase() === normalized) ||
    BUILTIN_THEME_IDS.some((reserved) => reserved.toLowerCase() === normalized)
  );
}

export interface ValidationFailure {
  ok: false;
  errors: string[];
}

export interface ValidationSuccess<T> {
  ok: true;
  value: T;
}

export type ValidationResult<T> = ValidationSuccess<T> | ValidationFailure;

const ROOT_KEYS = new Set(["schema_version", "name", "description", "mode", "seeds", "overrides", "wallpapers"]);
const SEED_KEYS = new Set(["background", "foreground", "primary", "primaryForeground", "accent"]);
const SOLID_OVERRIDE_KEYS = new Set([
  "sidebar",
  "card",
  "overlay",
  "inset",
  "link",
  "success",
  "warning",
  "danger",
]);
const ALPHA_OVERRIDE_KEYS = new Set(["border", "borderStrong"]);
const ALL_OVERRIDE_KEYS = new Set([
  ...SOLID_OVERRIDE_KEYS,
  ...ALPHA_OVERRIDE_KEYS,
  "speakerPalette",
  "nodePalette",
]);
const SURFACE_KEYS = new Set<string>(WALLPAPER_SURFACES);
const WALLPAPER_KEYS = new Set(["src", "rendering", "opacity", "veil"]);

// Allowed package-relative asset paths (ADR-0076 §3): `assets/<filename>.<ext>`
// with no traversal, no leading slash, no URL scheme, and no `.gif`.
const RELATIVE_ASSET_SRC = /^assets\/[A-Za-z0-9._-]+\.(svg|webp|png|jpe?g)$/i;

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function validatePaletteArray(
  raw: unknown,
  field: string,
  expectedLength: number,
  errors: string[],
): string[] | undefined {
  if (!Array.isArray(raw) || raw.length !== expectedLength) {
    errors.push(`overrides.${field} must be an array of exactly ${expectedLength} solid hex colours`);
    return undefined;
  }
  const out: string[] = [];
  for (let i = 0; i < raw.length; i++) {
    const item = raw[i];
    const hex = typeof item === "string" ? normalizeHex(item) : null;
    if (!hex) {
      errors.push(`overrides.${field}[${i}] must be a solid #rgb or #rrggbb hex colour`);
      return undefined;
    }
    out.push(hex);
  }
  return out;
}

/**
 * Validates and normalizes an untrusted Theme Package `theme.json` object
 * strictly per ADR-0076 §3 (rejecting unknown keys, unsupported schema
 * versions, alpha on solid seeds, non-whitelisted wallpaper surfaces, and
 * unsafe asset paths).
 */
export function validateThemeManifest(input: unknown): ValidationResult<ThemeManifest> {
  const errors: string[] = [];
  if (!isRecord(input)) {
    return { ok: false, errors: ["manifest must be a JSON object"] };
  }

  for (const key of Object.keys(input)) {
    if (!ROOT_KEYS.has(key)) errors.push(`unknown manifest field "${key}"`);
  }

  if (typeof input.schema_version !== "number" || !Number.isInteger(input.schema_version)) {
    errors.push("schema_version must be an integer");
  } else if (input.schema_version !== THEME_SCHEMA_VERSION) {
    errors.push(`unsupported schema_version ${input.schema_version} (expected ${THEME_SCHEMA_VERSION})`);
  }

  const name = typeof input.name === "string" ? input.name.trim() : "";
  if (name === "") {
    errors.push("name is required");
  } else if (isReservedThemeName(name)) {
    errors.push(`name "${name}" is reserved for a built-in theme`);
  }

  let description: string | undefined;
  if (input.description !== undefined) {
    if (typeof input.description !== "string") {
      errors.push("description must be a string");
    } else {
      description = input.description.trim();
    }
  }

  const rawMode = typeof input.mode === "string" ? input.mode.trim().toLowerCase() : "";
  let mode: ThemeMode = "dark";
  if (rawMode === "dark" || rawMode === "light") {
    mode = rawMode;
  } else {
    errors.push('mode must be "dark" or "light"');
  }

  const seeds: Partial<ThemeSeeds> = {};
  if (!isRecord(input.seeds)) {
    errors.push("seeds is required and must be an object");
  } else {
    for (const key of Object.keys(input.seeds)) {
      if (!SEED_KEYS.has(key)) errors.push(`unknown seeds field "${key}"`);
    }
    for (const key of SEED_KEYS) {
      const val = input.seeds[key];
      const hex = typeof val === "string" ? normalizeHex(val) : null;
      if (!hex) {
        errors.push(`seeds.${key} must be an opaque #rgb or #rrggbb hex colour`);
      } else {
        seeds[key as keyof ThemeSeeds] = hex;
      }
    }
  }

  let overrides: ThemeOverrides | undefined;
  if (input.overrides !== undefined) {
    if (!isRecord(input.overrides)) {
      errors.push("overrides must be an object");
    } else {
      overrides = {};
      for (const key of Object.keys(input.overrides)) {
        if (!ALL_OVERRIDE_KEYS.has(key)) {
          errors.push(`unknown overrides field "${key}"`);
          continue;
        }
        const val = input.overrides[key];
        if (val === undefined) continue;
        if (SOLID_OVERRIDE_KEYS.has(key)) {
          const hex = typeof val === "string" ? normalizeHex(val) : null;
          if (!hex) {
            errors.push(`overrides.${key} must be an opaque #rgb or #rrggbb hex colour`);
          } else {
            (overrides as Record<string, string>)[key] = hex;
          }
        } else if (ALPHA_OVERRIDE_KEYS.has(key)) {
          const hex = typeof val === "string" ? normalizeHexWithAlpha(val) : null;
          if (!hex) {
            errors.push(`overrides.${key} must be a #rgb, #rrggbb, or #rrggbbaa hex colour`);
          } else {
            (overrides as Record<string, string>)[key] = hex;
          }
        } else if (key === "speakerPalette") {
          const arr = validatePaletteArray(val, "speakerPalette", 6, errors);
          if (arr) overrides.speakerPalette = arr as ThemeOverrides["speakerPalette"];
        } else if (key === "nodePalette") {
          const arr = validatePaletteArray(val, "nodePalette", 7, errors);
          if (arr) overrides.nodePalette = arr as ThemeOverrides["nodePalette"];
        }
      }
    }
  }

  let wallpapers: Partial<Record<WallpaperSurface, WallpaperConfig>> | undefined;
  if (input.wallpapers !== undefined) {
    if (!isRecord(input.wallpapers)) {
      errors.push("wallpapers must be an object");
    } else {
      wallpapers = {};
      for (const surface of Object.keys(input.wallpapers)) {
        if (!SURFACE_KEYS.has(surface)) {
          errors.push(`unknown wallpaper surface "${surface}" (allowed: app, session, planning)`);
          continue;
        }
        const entry = input.wallpapers[surface];
        if (!isRecord(entry)) {
          errors.push(`wallpapers.${surface} must be an object`);
          continue;
        }
        for (const k of Object.keys(entry)) {
          if (!WALLPAPER_KEYS.has(k)) errors.push(`unknown wallpapers.${surface} field "${k}"`);
        }
        const src = typeof entry.src === "string" ? entry.src.trim() : "";
        if (!RELATIVE_ASSET_SRC.test(src) || src.includes("..")) {
          errors.push(
            `wallpapers.${surface}.src must be a relative assets/<filename>.(svg|webp|png|jpg|jpeg) path`,
          );
        }

        let rendering: WallpaperRendering = "auto";
        if (entry.rendering !== undefined) {
          if (entry.rendering === "auto" || entry.rendering === "pixelated") {
            rendering = entry.rendering;
          } else {
            errors.push(`wallpapers.${surface}.rendering must be "auto" or "pixelated"`);
          }
        }

        let opacity = 1;
        if (entry.opacity !== undefined) {
          if (typeof entry.opacity !== "number" || !Number.isFinite(entry.opacity) || entry.opacity <= 0 || entry.opacity > 1) {
            errors.push(`wallpapers.${surface}.opacity must be a number in (0, 1]`);
          } else {
            opacity = entry.opacity;
          }
        }

        let veil: WallpaperVeil = "medium";
        if (entry.veil !== undefined) {
          if (entry.veil === "subtle" || entry.veil === "medium" || entry.veil === "strong") {
            veil = entry.veil;
          } else {
            errors.push(`wallpapers.${surface}.veil must be "subtle", "medium", or "strong"`);
          }
        }

        wallpapers[surface as WallpaperSurface] = { src, rendering, opacity, veil };
      }
    }
  }

  if (errors.length > 0) {
    return { ok: false, errors };
  }

  const manifest: ThemeManifest = {
    schema_version: THEME_SCHEMA_VERSION,
    name,
    ...(description !== undefined && description !== "" ? { description } : {}),
    mode,
    seeds: seeds as ThemeSeeds,
    ...(overrides && Object.keys(overrides).length > 0 ? { overrides } : {}),
    ...(wallpapers && Object.keys(wallpapers).length > 0 ? { wallpapers } : {}),
  };

  return { ok: true, value: manifest };
}

/**
 * Validates that a runtime `<img src>` URL for a wallpaper is same-origin, a
 * local `blob:` preview URL, or an image `data:` URI — strictly blocking any
 * external `http(s):` origin, protocol-relative `//`, or `javascript:` URL
 * (ADR-0076 §1).
 */
export function isSafeWallpaperUrl(url: string): boolean {
  const trimmed = url.trim();
  if (trimmed === "" || /[\r\n\0]/.test(trimmed)) return false;
  if (trimmed.startsWith("/") && !trimmed.startsWith("//") && !trimmed.includes("\\")) {
    return true;
  }
  if (trimmed.startsWith("blob:")) {
    if (typeof window !== "undefined" && window.location?.origin && window.location.origin !== "null") {
      try {
        return new URL(trimmed).origin === window.location.origin;
      } catch {
        return false;
      }
    }
    return true;
  }
  if (/^data:image\/(png|webp|jpeg|svg\+xml);/i.test(trimmed)) return true;
  return false;
}

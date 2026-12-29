import {
  BUILTIN_THEMES,
  isSafeWallpaperUrl,
  type ThemeDefinition,
  type WallpaperRendering,
  type WallpaperSurface,
  type WallpaperVeil,
} from "./schema";

// Deterministic hybrid theme resolution & per-surface wallpaper inheritance
// (ADR-0076 §§3, 5).

export interface ThemeResolutionInput {
  /** In-memory Live Preview (Theme Studio / Butler draft). Highest precedence. */
  livePreview?: ThemeDefinition | null;
  /** Browser-local "Force my personal theme" override (`gx-theme-force-personal`). */
  forcePersonal?: boolean;
  /** Whether the user is currently inside a Campaign Scope (`/c/:campaignId/...`). */
  inCampaignScope?: boolean;
  /** The active Campaign's bound Theme (applies to GMs and Campaign Guests). */
  campaignTheme?: ThemeDefinition | null;
  /** The signed-in user's Personal default Theme (`users.default_theme_id`). */
  personalTheme?: ThemeDefinition | null;
}

/**
 * Resolves the active Theme following ADR-0076 §5's deterministic 5-level
 * precedence ladder:
 *   1. Live Preview (in-memory only)
 *   2. Local "Force my personal theme" -> Personal default (fallback Arcane Dark)
 *   3. Campaign Theme (when inside Campaign Scope)
 *   4. Personal default Theme
 *   5. Built-in Arcane Dark
 */
export function resolveActiveTheme(input: ThemeResolutionInput): ThemeDefinition {
  if (input.livePreview) return input.livePreview;
  if (input.forcePersonal) return input.personalTheme ?? BUILTIN_THEMES["arcane-dark"];
  if (input.inCampaignScope && input.campaignTheme) return input.campaignTheme;
  if (input.personalTheme) return input.personalTheme;
  return BUILTIN_THEMES["arcane-dark"];
}

export interface ResolvedWallpaper {
  surface: WallpaperSurface;
  src: string;
  rendering: WallpaperRendering;
  opacity: number;
  veil: WallpaperVeil;
  animated: boolean;
  isSvg: boolean;
  /** Origin of this wallpaper: the active Theme ("theme") or a Scene backdrop ("scene"). */
  source?: "theme" | "scene";
  /** Optional human-readable label (e.g. the active Scene's name when `source === "scene"`). */
  label?: string;
}

function clampOpacity(raw: number | undefined): number {
  if (raw === undefined || !Number.isFinite(raw)) return 1;
  if (raw <= 0) return 0.01;
  if (raw > 1) return 1;
  return raw;
}

function looksLikeSvg(url: string, manifestSrc: string): boolean {
  return /\.svg(?:$|[?#])/i.test(manifestSrc) || /\.svg(?:$|[?#])/i.test(url) || /^data:image\/svg\+xml;/i.test(url);
}

/**
 * Resolves the effective wallpaper for an authenticated surface (`app`,
 * `session`, or `planning`). When `session` or `planning` is omitted on the
 * theme, inherits `app` (ADR-0076 §3). Rejects any unsafe/external URL.
 */
export function resolveSurfaceWallpaper(
  theme: ThemeDefinition,
  activeSurface: WallpaperSurface,
): ResolvedWallpaper | null {
  if (theme.kind !== "custom") return null;
  const wallpapers = theme.manifest.wallpapers;
  if (!wallpapers) return null;

  const matchedSurface: WallpaperSurface | null = wallpapers[activeSurface]
    ? activeSurface
    : activeSurface !== "app" && wallpapers.app
      ? "app"
      : null;

  if (!matchedSurface) return null;
  const cfg = wallpapers[matchedSurface];
  if (!cfg) return null;

  const candidateUrl = theme.assetUrls?.[matchedSurface] ?? "";
  if (!isSafeWallpaperUrl(candidateUrl)) return null;

  return {
    surface: matchedSurface,
    src: candidateUrl,
    rendering: cfg.rendering ?? "auto",
    opacity: clampOpacity(cfg.opacity),
    veil: cfg.veil ?? "medium",
    animated: Boolean(theme.animatedSurfaces?.[matchedSurface]),
    isSvg: looksLikeSvg(candidateUrl, cfg.src),
  };
}

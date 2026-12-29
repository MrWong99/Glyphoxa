import { isSafeWallpaperUrl, type ResolvedWallpaper, type WallpaperSurface, type WallpaperVeil } from "@/lib/theme";

// Scene backdrop byte-route URL builder & WallpaperLayer adapter (ADR-0072, ADR-0075, ADR-0076).
//
// Backdrops are served via GET /api/v1/scenes/{id}/backdrop with optional
// cache-busting ?v=<rev> and ?campaign=<campaignId> scope parameters so the
// browser caches cleanly via ETag / Cache-Control and Campaign Guests can view
// only the currently active live scene's backdrop without broad map/wiki access.

export interface SceneBackdropURLOptions {
  /** Revision token from `Scene.backdropRev` / `ActiveScene.backdropRev` for cache busting. */
  rev?: string;
  /** Campaign Scope ID (`?campaign=`, ADR-0075). */
  campaignId?: string;
  /** Optional Scene name attached as `ResolvedWallpaper.label`. */
  sceneName?: string;
}

/**
 * Builds the authenticated same-origin byte URL for a Scene's linked backdrop
 * image (`GET /api/v1/scenes/{id}/backdrop`).
 */
export function sceneBackdropURL(sceneId: string, opts?: SceneBackdropURLOptions): string {
  const params = new URLSearchParams();
  if (opts?.rev) params.set("v", opts.rev);
  if (opts?.campaignId) params.set("campaign", opts.campaignId);
  const qs = params.toString();
  const base = `/api/v1/scenes/${encodeURIComponent(sceneId)}/backdrop`;
  return qs ? `${base}?${qs}` : base;
}

/** Default readability veil applied over Scene backdrops (ADR-0076 §4). */
export const SCENE_BACKDROP_VEIL: WallpaperVeil = "medium";
/** Default image opacity for Scene backdrops so the surface veil keeps WCAG AA contrast. */
export const SCENE_BACKDROP_OPACITY = 0.9;

/**
 * Constructs a `ResolvedWallpaper` representing a Scene's backdrop for
 * `WallpaperLayer` on the `session` or `planning` surface. Returns `null` if
 * the scene id is empty or the resulting URL fails safety validation.
 */
export function resolveSceneBackdrop(
  sceneId: string,
  surface: Extract<WallpaperSurface, "session" | "planning">,
  opts?: SceneBackdropURLOptions,
): ResolvedWallpaper | null {
  if (!sceneId) return null;
  const src = sceneBackdropURL(sceneId, opts);
  if (!isSafeWallpaperUrl(src)) return null;
  return {
    surface,
    src,
    rendering: "auto",
    opacity: SCENE_BACKDROP_OPACITY,
    veil: SCENE_BACKDROP_VEIL,
    animated: false,
    isSvg: false,
    source: "scene",
    ...(opts?.sceneName ? { label: opts.sceneName } : {}),
  };
}

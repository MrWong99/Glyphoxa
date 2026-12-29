import { useEffect, useState } from "react";

import { useReduceMotion } from "@/lib/reducedMotion";
import { syncWallpaperRootAttrs, useTheme, type ResolvedWallpaper } from "@/lib/theme";

// Authenticated full-app & per-surface wallpaper layer (ADR-0076 §§3–4, #873).
//
// Renders strictly via `<img src="...">` (browser secure image mode: never
// inline `<svg>`, never CSS `url()` to external origins) behind `.gx-sidebar`
// and `.gx-main`. Synchronizes `data-has-wallpaper`, `data-wallpaper-veil`,
// and `data-strong-veil` on `document.documentElement`.
//
// Resilience & accessibility invariants:
//   - On `<img onError>`, hides itself and clears `data-has-wallpaper` so
//     chrome/cards revert cleanly to opaque fills — never a broken-image icon.
//   - Suppresses animated wallpapers under OS `prefers-reduced-motion: reduce`
//     or the in-app `data-reduce-motion="true"` toggle (and suppresses `.svg`
//     wallpapers when the in-app toggle is enabled, since parent DOM attributes
//     cannot propagate into an isolated SVG image document).
//   - Hidden completely under `@media (forced-colors: active)` in CSS.

export function shouldSuppressWallpaperForMotion(
  wallpaper: ResolvedWallpaper,
  motion: { reduced: boolean; effectiveReduced: boolean },
): boolean {
  if (motion.effectiveReduced && wallpaper.animated) return true;
  if (motion.reduced && wallpaper.isSvg) return true;
  return false;
}

export function WallpaperLayer() {
  const { authenticated, activeWallpaper, themeWallpaper, strongVeil } = useTheme();
  const motion = useReduceMotion();
  const primarySrc = activeWallpaper?.src ?? null;
  const fallbackSrc = themeWallpaper?.src ?? null;
  const [failedPrimary, setFailedPrimary] = useState<string | null>(null);
  const [failedFallback, setFailedFallback] = useState<string | null>(null);
  const [prevPrimary, setPrevPrimary] = useState<string | null>(primarySrc);
  const [prevFallback, setPrevFallback] = useState<string | null>(fallbackSrc);

  // Reset per-slot failure state whenever the active or fallback URL changes so
  // a transient 502/network error never permanently blacklists a URL after
  // switching away and back, and state stays O(1) bounded.
  if (primarySrc !== prevPrimary) {
    setPrevPrimary(primarySrc);
    setFailedPrimary(null);
  }
  if (fallbackSrc !== prevFallback) {
    setPrevFallback(fallbackSrc);
    setFailedFallback(null);
  }

  // If the primary wallpaper (e.g. a Scene backdrop whose image was deleted or
  // returned 404) fails to load, fall back cleanly to the Theme's own surface
  // wallpaper before hiding the layer completely — never a broken-image icon.
  let visibleWallpaper: ResolvedWallpaper | null = null;
  let usingFallback = false;
  if (authenticated) {
    if (
      activeWallpaper !== null &&
      failedPrimary !== activeWallpaper.src &&
      !shouldSuppressWallpaperForMotion(activeWallpaper, motion)
    ) {
      visibleWallpaper = activeWallpaper;
    } else if (
      themeWallpaper !== null &&
      themeWallpaper.src !== activeWallpaper?.src &&
      failedFallback !== themeWallpaper.src &&
      !shouldSuppressWallpaperForMotion(themeWallpaper, motion)
    ) {
      visibleWallpaper = themeWallpaper;
      usingFallback = true;
    }
  }

  useEffect(() => {
    if (visibleWallpaper) {
      syncWallpaperRootAttrs({
        hasWallpaper: true,
        veil: visibleWallpaper.veil,
        strongVeil,
      });
    } else {
      syncWallpaperRootAttrs({ hasWallpaper: false });
    }
  }, [visibleWallpaper, strongVeil]);

  useEffect(() => {
    return () => {
      syncWallpaperRootAttrs({ hasWallpaper: false });
    };
  }, []);

  if (!visibleWallpaper) return null;

  const failedUrl = visibleWallpaper.src;

  return (
    <div
      className="gx-wallpaper"
      data-testid="wallpaper-layer"
      data-surface={visibleWallpaper.surface}
      data-source={visibleWallpaper.source ?? "theme"}
      data-rendering={visibleWallpaper.rendering}
      data-veil={visibleWallpaper.veil}
      data-animated={visibleWallpaper.animated ? "true" : undefined}
      aria-hidden="true"
    >
      <img
        key={visibleWallpaper.src}
        className="gx-wallpaper__img"
        src={visibleWallpaper.src}
        alt=""
        decoding="async"
        style={{ opacity: visibleWallpaper.opacity }}
        onError={() => {
          if (usingFallback) setFailedFallback(failedUrl);
          else setFailedPrimary(failedUrl);
        }}
      />
      <div className="gx-wallpaper__veil" />
    </div>
  );
}

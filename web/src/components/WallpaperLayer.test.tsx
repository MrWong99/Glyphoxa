import { act, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

import { setReduceMotionPref } from "@/lib/reducedMotion";
import { resolveSceneBackdrop } from "@/lib/sceneBackdrop";
import {
  BUILTIN_THEMES,
  PAINT_CACHE_KEY,
  ThemeProvider,
  clearPaintCache,
  hydrateThemeFromPaintCache,
  resetDocumentTheme,
  useAuthenticatedThemeScope,
  useTheme,
  writeForcePersonalPref,
  writePaintCache,
  writeStrongVeilPref,
  type CustomThemeDefinition,
  type WallpaperSurface,
} from "@/lib/theme";
import { WallpaperLayer } from "./WallpaperLayer";

const WALLPAPER_THEME: CustomThemeDefinition = {
  kind: "custom",
  id: "saltmarsh",
  manifest: {
    schema_version: 1,
    name: "Saltmarsh",
    mode: "dark",
    seeds: {
      background: "#121a21",
      foreground: "#e8eff4",
      primary: "#26736a",
      primaryForeground: "#ffffff",
      accent: "#e3b341",
    },
    wallpapers: {
      app: { src: "assets/fog.png", rendering: "auto", opacity: 0.85, veil: "medium" },
      session: { src: "assets/dice.webp", rendering: "pixelated", opacity: 0.65, veil: "strong" },
    },
  },
  assetUrls: {
    app: "/api/v1/themes/saltmarsh/assets/app",
    session: "/api/v1/themes/saltmarsh/assets/session",
  },
};

const ANIMATED_THEME: CustomThemeDefinition = {
  ...WALLPAPER_THEME,
  id: "animated",
  manifest: {
    ...WALLPAPER_THEME.manifest,
    wallpapers: {
      app: { src: "assets/waves.webp", rendering: "auto", opacity: 0.9, veil: "subtle" },
    },
  },
  assetUrls: {
    app: "/api/v1/themes/animated/assets/app",
  },
  animatedSurfaces: { app: true },
};

const SVG_THEME: CustomThemeDefinition = {
  ...WALLPAPER_THEME,
  id: "svg-theme",
  manifest: {
    ...WALLPAPER_THEME.manifest,
    wallpapers: {
      app: { src: "assets/runes.svg", rendering: "auto", opacity: 0.8, veil: "medium" },
    },
  },
  assetUrls: {
    app: "/api/v1/themes/svg-theme/assets/app",
  },
};

function AuthenticatedProbe({ surface = "app", inCampaignScope = true }: { surface?: WallpaperSurface; inCampaignScope?: boolean }) {
  useAuthenticatedThemeScope(inCampaignScope, surface);
  const { setStrongVeil, setLivePreview, clearLivePreview, setCampaignTheme, activeTheme } = useTheme();
  return (
    <div>
      <WallpaperLayer />
      <output data-testid="active-id">{activeTheme.id}</output>
      <button type="button" onClick={() => setStrongVeil(true)}>
        strong-veil-on
      </button>
      <button type="button" onClick={() => setLivePreview(BUILTIN_THEMES["arcane-light"])}>
        preview-light
      </button>
      <button type="button" onClick={() => clearLivePreview()}>
        preview-clear
      </button>
      <button type="button" onClick={() => setCampaignTheme(SVG_THEME)}>
        switch-svg
      </button>
      <button type="button" onClick={() => setCampaignTheme(WALLPAPER_THEME)}>
        switch-static
      </button>
    </div>
  );
}

describe("WallpaperLayer & ThemeProvider integration", () => {
  beforeEach(() => {
    clearPaintCache();
    writeForcePersonalPref(false);
    writeStrongVeilPref(false);
    setReduceMotionPref(false);
    resetDocumentTheme();
  });

  afterEach(() => {
    clearPaintCache();
    writeForcePersonalPref(false);
    writeStrongVeilPref(false);
    act(() => {
      setReduceMotionPref(false);
    });
    resetDocumentTheme();
  });

  it("renders strictly via <img> with surface override, inheritance, opacity, rendering, and strong veil", () => {
    const { rerender } = render(
      <ThemeProvider initialCampaignTheme={WALLPAPER_THEME}>
        <AuthenticatedProbe surface="planning" />
      </ThemeProvider>,
    );

    // planning omitted -> inherits app
    const layer = screen.getByTestId("wallpaper-layer");
    expect(layer).toHaveAttribute("data-surface", "app");
    expect(layer).toHaveAttribute("data-rendering", "auto");
    const img = layer.querySelector("img");
    expect(img).not.toBeNull();
    expect(layer.querySelector("svg")).toBeNull();
    expect(img).toHaveAttribute("src", "/api/v1/themes/saltmarsh/assets/app");
    expect(img?.style.opacity).toBe("0.85");
    expect(document.documentElement.getAttribute("data-has-wallpaper")).toBe("true");
    expect(document.documentElement.getAttribute("data-wallpaper-veil")).toBe("medium");
    expect(document.documentElement.getAttribute("data-strong-veil")).toBeNull();

    // Switch to session -> uses session override (pixelated + strong veil)
    rerender(
      <ThemeProvider initialCampaignTheme={WALLPAPER_THEME}>
        <AuthenticatedProbe surface="session" />
      </ThemeProvider>,
    );
    const sessionLayer = screen.getByTestId("wallpaper-layer");
    expect(sessionLayer).toHaveAttribute("data-surface", "session");
    expect(sessionLayer).toHaveAttribute("data-rendering", "pixelated");
    expect(sessionLayer.querySelector("img")).toHaveAttribute("src", "/api/v1/themes/saltmarsh/assets/session");
    expect(document.documentElement.getAttribute("data-wallpaper-veil")).toBe("strong");

    // Enable Strong contrast veil toggle
    fireEvent.click(screen.getByText("strong-veil-on"));
    expect(document.documentElement.getAttribute("data-strong-veil")).toBe("true");
  });

  it("hides silently and clears data-has-wallpaper when the image fails to load, then recovers on new URL", () => {
    render(
      <ThemeProvider initialCampaignTheme={WALLPAPER_THEME}>
        <AuthenticatedProbe surface="app" />
      </ThemeProvider>,
    );

    const img = screen.getByTestId("wallpaper-layer").querySelector("img")!;
    fireEvent.error(img);

    expect(screen.queryByTestId("wallpaper-layer")).toBeNull();
    expect(document.documentElement.getAttribute("data-has-wallpaper")).toBeNull();

    // Switching to another theme with a different URL recovers cleanly.
    fireEvent.click(screen.getByText("switch-svg"));
    expect(screen.getByTestId("wallpaper-layer").querySelector("img")).toHaveAttribute(
      "src",
      "/api/v1/themes/svg-theme/assets/app",
    );
    expect(document.documentElement.getAttribute("data-has-wallpaper")).toBe("true");
  });

  it("suppresses animated and SVG wallpapers under reduced motion while keeping static raster images", () => {
    render(
      <ThemeProvider initialCampaignTheme={ANIMATED_THEME}>
        <AuthenticatedProbe surface="app" />
      </ThemeProvider>,
    );
    expect(screen.getByTestId("wallpaper-layer")).toHaveAttribute("data-animated", "true");

    act(() => {
      setReduceMotionPref(true);
    });
    expect(screen.queryByTestId("wallpaper-layer")).toBeNull();
    expect(document.documentElement.getAttribute("data-has-wallpaper")).toBeNull();

    // SVG wallpaper is also suppressed under explicit in-app reduce-motion toggle.
    fireEvent.click(screen.getByText("switch-svg"));
    expect(screen.queryByTestId("wallpaper-layer")).toBeNull();

    // Static PNG wallpaper remains visible.
    fireEvent.click(screen.getByText("switch-static"));
    expect(screen.getByTestId("wallpaper-layer")).toBeInTheDocument();
  });

  it("enforces Arcane Dark with no wallpaper when unauthenticated and never persists Live Preview", () => {
    const { rerender } = render(
      <ThemeProvider initialCampaignTheme={WALLPAPER_THEME} initialPersonalTheme={BUILTIN_THEMES["arcane-light"]}>
        <WallpaperLayer />
      </ThemeProvider>,
    );

    // Outside AppShell (unauthenticated): Arcane Dark, no wallpaper.
    expect(screen.queryByTestId("wallpaper-layer")).toBeNull();
    expect(document.documentElement.dataset.themeMode).toBe("dark");
    expect(document.documentElement.getAttribute("data-has-wallpaper")).toBeNull();

    // Mount authenticated scope -> Saltmarsh applies and caches.
    rerender(
      <ThemeProvider initialCampaignTheme={WALLPAPER_THEME} initialPersonalTheme={BUILTIN_THEMES["arcane-light"]}>
        <AuthenticatedProbe surface="app" />
      </ThemeProvider>,
    );
    expect(screen.getByTestId("active-id")).toHaveTextContent("saltmarsh");
    expect(localStorage.getItem(PAINT_CACHE_KEY)).toContain("#121a21");

    // Live Preview switches to Arcane Light in memory without overwriting paint cache.
    fireEvent.click(screen.getByText("preview-light"));
    expect(screen.getByTestId("active-id")).toHaveTextContent("arcane-light");
    expect(document.documentElement.dataset.themeMode).toBe("light");
    expect(localStorage.getItem(PAINT_CACHE_KEY)).toContain("#121a21");

    // Exiting Live Preview restores Saltmarsh cleanly.
    fireEvent.click(screen.getByText("preview-clear"));
    expect(screen.getByTestId("active-id")).toHaveTextContent("saltmarsh");
    expect(document.documentElement.dataset.themeMode).toBe("dark");

    // Unmounting authenticated scope (e.g. session expired -> /login) resets to Arcane Dark.
    rerender(
      <ThemeProvider initialCampaignTheme={WALLPAPER_THEME} initialPersonalTheme={BUILTIN_THEMES["arcane-light"]}>
        <WallpaperLayer />
      </ThemeProvider>,
    );
    expect(screen.queryByTestId("wallpaper-layer")).toBeNull();
    expect(document.documentElement.dataset.themeMode).toBe("dark");
    expect(document.documentElement.style.getPropertyValue("--surface-base")).toBe("");
  });

  it("preserves hydrated paint cache during AuthGate boot on /c/* and resets on client-side redirect to /login", () => {
    writePaintCache({
      mode: "light",
      themeColor: "#f8f3e6",
      tokens: {
        "--surface-base": "#f8f3e6",
        "--arcane": "#8a4b14",
      },
    });
    hydrateThemeFromPaintCache("/c/c1/session");
    expect(document.documentElement.dataset.themeMode).toBe("light");
    expect(document.documentElement.style.getPropertyValue("--surface-base")).toBe("#f8f3e6");

    function RouteRedirectProbe() {
      const { setRoutePathname } = useTheme();
      return (
        <button type="button" onClick={() => setRoutePathname("/login")}>
          redirect-login
        </button>
      );
    }

    // Mount ThemeProvider on `/c/c1/session` BEFORE AppShell mounts (simulating
    // async AuthGate / lazy AppShell boot): hydrated Light cache MUST NOT flash back to dark.
    render(
      <ThemeProvider initialPathname="/c/c1/session">
        <RouteRedirectProbe />
      </ThemeProvider>,
    );
    expect(document.documentElement.dataset.themeMode).toBe("light");
    expect(document.documentElement.style.getPropertyValue("--surface-base")).toBe("#f8f3e6");

    // Client-side 401 redirect from AuthGate to `/login` (before AppShell ever
    // mounted) MUST immediately reset document back to Arcane Dark.
    fireEvent.click(screen.getByText("redirect-login"));
    expect(document.documentElement.dataset.themeMode).toBe("dark");
    expect(document.documentElement.style.getPropertyValue("--surface-base")).toBe("");
  });

  it("overrides session and planning wallpapers with a Scene backdrop, supports local Planning overrides, and falls back to Theme wallpaper on error", () => {
    function SceneBackdropProbe({ surface }: { surface: WallpaperSurface }) {
      useAuthenticatedThemeScope(true, surface);
      const { setLiveSceneBackdrop, setPlanningSceneBackdrop, setLivePreview, clearLivePreview } = useTheme();
      return (
        <div>
          <WallpaperLayer />
          <button
            type="button"
            onClick={() =>
              setLiveSceneBackdrop(
                resolveSceneBackdrop("sc-live", "session", { rev: "r1", campaignId: "c1" }),
              )
            }
          >
            live-scene-on
          </button>
          <button type="button" onClick={() => setLiveSceneBackdrop(null)}>
            live-scene-off
          </button>
          <button
            type="button"
            onClick={() =>
              setPlanningSceneBackdrop(
                resolveSceneBackdrop("sc-prep", "planning", { rev: "r2", campaignId: "c1" }),
              )
            }
          >
            plan-scene-pick
          </button>
          <button type="button" onClick={() => setPlanningSceneBackdrop("theme")}>
            plan-theme-force
          </button>
          <button type="button" onClick={() => setPlanningSceneBackdrop(null)}>
            plan-scene-auto
          </button>
          <button type="button" onClick={() => setLivePreview(WALLPAPER_THEME)}>
            preview-on
          </button>
          <button type="button" onClick={() => clearLivePreview()}>
            preview-off
          </button>
        </div>
      );
    }

    const { rerender } = render(
      <ThemeProvider initialCampaignTheme={WALLPAPER_THEME}>
        <SceneBackdropProbe surface="session" />
      </ThemeProvider>,
    );

    // Starts on the Theme's session wallpaper.
    expect(screen.getByTestId("wallpaper-layer")).toHaveAttribute("data-source", "theme");
    expect(screen.getByTestId("wallpaper-layer").querySelector("img")).toHaveAttribute(
      "src",
      "/api/v1/themes/saltmarsh/assets/session",
    );

    // Live Scene backdrop overrides the session wallpaper and keeps WCAG veil attrs.
    fireEvent.click(screen.getByText("live-scene-on"));
    expect(screen.getByTestId("wallpaper-layer")).toHaveAttribute("data-source", "scene");
    expect(screen.getByTestId("wallpaper-layer")).toHaveAttribute("data-surface", "session");
    expect(screen.getByTestId("wallpaper-layer").querySelector("img")).toHaveAttribute(
      "src",
      "/api/v1/scenes/sc-live/backdrop?v=r1&campaign=c1",
    );
    expect(document.documentElement.getAttribute("data-has-wallpaper")).toBe("true");
    expect(document.documentElement.getAttribute("data-wallpaper-veil")).toBe("medium");

    // Live Preview in Theme Studio still takes precedence over Scene backdrop.
    fireEvent.click(screen.getByText("preview-on"));
    expect(screen.getByTestId("wallpaper-layer").querySelector("img")).toHaveAttribute(
      "src",
      "/api/v1/themes/saltmarsh/assets/session",
    );
    fireEvent.click(screen.getByText("preview-off"));
    expect(screen.getByTestId("wallpaper-layer").querySelector("img")).toHaveAttribute(
      "src",
      "/api/v1/scenes/sc-live/backdrop?v=r1&campaign=c1",
    );

    // Navigating to an app surface (e.g. Cast/Wiki) never shows the Scene backdrop.
    rerender(
      <ThemeProvider initialCampaignTheme={WALLPAPER_THEME}>
        <SceneBackdropProbe surface="app" />
      </ThemeProvider>,
    );
    expect(screen.getByTestId("wallpaper-layer")).toHaveAttribute("data-source", "theme");
    expect(screen.getByTestId("wallpaper-layer").querySelector("img")).toHaveAttribute(
      "src",
      "/api/v1/themes/saltmarsh/assets/app",
    );

    // Planning surface shows the live Scene backdrop by default, can override locally or force Theme.
    rerender(
      <ThemeProvider initialCampaignTheme={WALLPAPER_THEME}>
        <SceneBackdropProbe surface="planning" />
      </ThemeProvider>,
    );
    expect(screen.getByTestId("wallpaper-layer")).toHaveAttribute("data-source", "scene");
    expect(screen.getByTestId("wallpaper-layer").querySelector("img")).toHaveAttribute(
      "src",
      "/api/v1/scenes/sc-live/backdrop?v=r1&campaign=c1",
    );

    fireEvent.click(screen.getByText("plan-scene-pick"));
    expect(screen.getByTestId("wallpaper-layer").querySelector("img")).toHaveAttribute(
      "src",
      "/api/v1/scenes/sc-prep/backdrop?v=r2&campaign=c1",
    );

    // If the picked Scene backdrop errors (e.g. 404 or transient 502), fall back cleanly to Theme wallpaper without broken icon.
    fireEvent.error(screen.getByTestId("wallpaper-layer").querySelector("img")!);
    expect(screen.getByTestId("wallpaper-layer")).toHaveAttribute("data-source", "theme");
    expect(screen.getByTestId("wallpaper-layer").querySelector("img")).toHaveAttribute(
      "src",
      "/api/v1/themes/saltmarsh/assets/app",
    );

    // Switching away and back to the previously failed Scene backdrop retries it cleanly (no permanent URL blacklist).
    fireEvent.click(screen.getByText("plan-scene-auto"));
    expect(screen.getByTestId("wallpaper-layer").querySelector("img")).toHaveAttribute(
      "src",
      "/api/v1/scenes/sc-live/backdrop?v=r1&campaign=c1",
    );
    fireEvent.click(screen.getByText("plan-scene-pick"));
    expect(screen.getByTestId("wallpaper-layer")).toHaveAttribute("data-source", "scene");
    expect(screen.getByTestId("wallpaper-layer").querySelector("img")).toHaveAttribute(
      "src",
      "/api/v1/scenes/sc-prep/backdrop?v=r2&campaign=c1",
    );

    // Explicit "theme" override suppresses live Scene backdrop; "auto" restores it; clearing live reverts to Theme.
    fireEvent.click(screen.getByText("plan-theme-force"));
    expect(screen.getByTestId("wallpaper-layer")).toHaveAttribute("data-source", "theme");
    fireEvent.click(screen.getByText("plan-scene-auto"));
    expect(screen.getByTestId("wallpaper-layer")).toHaveAttribute("data-source", "scene");
    fireEvent.click(screen.getByText("live-scene-off"));
    expect(screen.getByTestId("wallpaper-layer")).toHaveAttribute("data-source", "theme");
  });
});

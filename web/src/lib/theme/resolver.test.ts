import { afterEach, beforeEach, describe, expect, it } from "vitest";

import { resolveActiveTheme, resolveSurfaceWallpaper } from "./resolver";
import { BUILTIN_THEMES, type CustomThemeDefinition } from "./schema";
import {
  MANAGED_THEME_VARS,
  PAINT_CACHE_KEY,
  clearPaintCache,
  hydrateThemeFromPaintCache,
  isAuthenticatedThemePath,
  readPaintCache,
  resetDocumentTheme,
  writePaintCache,
} from "./index";

const CUSTOM_CAMPAIGN: CustomThemeDefinition = {
  kind: "custom",
  id: "campaign-theme",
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
      app: { src: "assets/app.webp", rendering: "auto", opacity: 0.85, veil: "medium" },
      session: { src: "assets/session.png", rendering: "pixelated", opacity: 0.7, veil: "strong" },
    },
  },
  assetUrls: {
    app: "/api/v1/themes/campaign-theme/assets/app",
    session: "/api/v1/themes/campaign-theme/assets/session",
  },
};

const CUSTOM_PREVIEW: CustomThemeDefinition = {
  kind: "custom",
  id: "draft-preview",
  manifest: {
    schema_version: 1,
    name: "Draft Preview",
    mode: "light",
    seeds: {
      background: "#f8f3e6",
      foreground: "#2a2016",
      primary: "#8a4b14",
      primaryForeground: "#ffffff",
      accent: "#b57a00",
    },
  },
};

describe("resolveActiveTheme hybrid precedence (ADR-0076 §5)", () => {
  it("falls back to Arcane Dark when nothing is configured", () => {
    expect(resolveActiveTheme({})).toEqual(BUILTIN_THEMES["arcane-dark"]);
  });

  it("uses Personal Theme when outside Campaign Scope or when Campaign has no Theme", () => {
    expect(
      resolveActiveTheme({
        inCampaignScope: false,
        campaignTheme: CUSTOM_CAMPAIGN,
        personalTheme: BUILTIN_THEMES["arcane-light"],
      }),
    ).toEqual(BUILTIN_THEMES["arcane-light"]);

    expect(
      resolveActiveTheme({
        inCampaignScope: true,
        campaignTheme: null,
        personalTheme: BUILTIN_THEMES["arcane-light"],
      }),
    ).toEqual(BUILTIN_THEMES["arcane-light"]);
  });

  it("applies Campaign Theme over Personal Theme inside Campaign Scope (GM & Campaign Guest)", () => {
    expect(
      resolveActiveTheme({
        inCampaignScope: true,
        campaignTheme: CUSTOM_CAMPAIGN,
        personalTheme: BUILTIN_THEMES["arcane-light"],
      }),
    ).toEqual(CUSTOM_CAMPAIGN);
  });

  it("lets Force my personal theme override Campaign Theme (with Arcane Dark fallback)", () => {
    expect(
      resolveActiveTheme({
        forcePersonal: true,
        inCampaignScope: true,
        campaignTheme: CUSTOM_CAMPAIGN,
        personalTheme: BUILTIN_THEMES["arcane-light"],
      }),
    ).toEqual(BUILTIN_THEMES["arcane-light"]);

    expect(
      resolveActiveTheme({
        forcePersonal: true,
        inCampaignScope: true,
        campaignTheme: CUSTOM_CAMPAIGN,
        personalTheme: null,
      }),
    ).toEqual(BUILTIN_THEMES["arcane-dark"]);
  });

  it("gives Live Preview highest precedence over Force Personal and Campaign Theme", () => {
    expect(
      resolveActiveTheme({
        livePreview: CUSTOM_PREVIEW,
        forcePersonal: true,
        inCampaignScope: true,
        campaignTheme: CUSTOM_CAMPAIGN,
        personalTheme: BUILTIN_THEMES["arcane-light"],
      }),
    ).toEqual(CUSTOM_PREVIEW);
  });
});

describe("resolveSurfaceWallpaper inheritance and URL guard", () => {
  it("resolves surface overrides and falls back to app when omitted", () => {
    const onApp = resolveSurfaceWallpaper(CUSTOM_CAMPAIGN, "app");
    expect(onApp?.surface).toBe("app");
    expect(onApp?.src).toBe("/api/v1/themes/campaign-theme/assets/app");

    const onSession = resolveSurfaceWallpaper(CUSTOM_CAMPAIGN, "session");
    expect(onSession?.surface).toBe("session");
    expect(onSession?.rendering).toBe("pixelated");
    expect(onSession?.opacity).toBe(0.7);
    expect(onSession?.veil).toBe("strong");

    // planning omitted -> inherits app
    const onPlanning = resolveSurfaceWallpaper(CUSTOM_CAMPAIGN, "planning");
    expect(onPlanning?.surface).toBe("app");
    expect(onPlanning?.src).toBe("/api/v1/themes/campaign-theme/assets/app");
  });

  it("returns null for built-in themes and rejects external asset URLs", () => {
    expect(resolveSurfaceWallpaper(BUILTIN_THEMES["arcane-dark"], "app")).toBeNull();
    const evil: CustomThemeDefinition = {
      ...CUSTOM_CAMPAIGN,
      assetUrls: { app: "https://evil.example/track.png" },
    };
    expect(resolveSurfaceWallpaper(evil, "app")).toBeNull();
  });
});

describe("no-flash boot paint cache & unauthenticated route isolation", () => {
  beforeEach(() => {
    clearPaintCache();
    resetDocumentTheme();
  });

  afterEach(() => {
    clearPaintCache();
    resetDocumentTheme();
  });

  it("classifies only /c/* and /t/* as authenticated theme paths", () => {
    expect(isAuthenticatedThemePath("/c/abc/campaign/overview")).toBe(true);
    expect(isAuthenticatedThemePath("/t/default/campaigns")).toBe(true);

    for (const pub of [
      "/",
      "/login",
      "/landing",
      "/imprint",
      "/impressum",
      "/privacy",
      "/datenschutz",
      "/terms",
      "/nutzungsbedingungen",
      "/join/secret-token",
      "/onboarding/create-tenant",
    ]) {
      expect(isAuthenticatedThemePath(pub), pub).toBe(false);
    }
  });

  it("hydrates cached tokens on authenticated routes and forces Arcane Dark on unauthenticated routes", () => {
    writePaintCache({
      mode: "light",
      themeColor: "#f8f3e6",
      tokens: {
        "--surface-base": "#f8f3e6",
        "--arcane": "#8a4b14",
      },
    });

    expect(hydrateThemeFromPaintCache("/c/c1/session")).toBe("light");
    expect(document.documentElement.dataset.themeMode).toBe("light");
    expect(document.documentElement.style.getPropertyValue("--surface-base")).toBe("#f8f3e6");

    // Navigating to /login must strip custom properties and force Arcane Dark.
    expect(hydrateThemeFromPaintCache("/login")).toBe("dark");
    expect(document.documentElement.dataset.themeMode).toBe("dark");
    for (const prop of MANAGED_THEME_VARS) {
      expect(document.documentElement.style.getPropertyValue(prop)).toBe("");
    }
  });

  it("sanitizes unsafe or unknown keys out of localStorage paint cache", () => {
    localStorage.setItem(
      PAINT_CACHE_KEY,
      JSON.stringify({
        mode: "dark",
        themeColor: "#121a21",
        tokens: {
          "--surface-base": "#121a21",
          "--font-base": "Comic Sans",
          "--arcane": "url(https://evil.example/x)",
          "--rune": "#00ddff; background: red",
        },
      }),
    );

    const parsed = readPaintCache();
    expect(parsed).toEqual({
      mode: "dark",
      themeColor: "#121a21",
      tokens: { "--surface-base": "#121a21" },
    });
  });
});

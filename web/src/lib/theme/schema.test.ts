import { describe, expect, it } from "vitest";

import {
  BUILTIN_THEMES,
  THEME_SCHEMA_VERSION,
  isBuiltinThemeId,
  isReservedThemeName,
  isSafeWallpaperUrl,
  validateThemeManifest,
} from "./schema";

const SALTMARSH_MANIFEST = {
  schema_version: 1,
  name: "Saltmarsh Fog",
  description: "Muted sea-slate surfaces with lantern gold accents.",
  mode: "DARK",
  seeds: {
    background: "#121A21",
    foreground: "#E8EFF4",
    primary: "#26736a",
    primaryForeground: "#fff",
    accent: "#e3b341",
  },
  overrides: {
    sidebar: "#0e151b",
    card: "#18232c",
    overlay: "#1f2d38",
    inset: "#0c1217",
    border: "#26736a3d",
    borderStrong: "#26736a6b",
    link: "#7fe3d8",
    success: "#3fe1b0",
    warning: "#ffbd4f",
    danger: "#ff5c6a",
    speakerPalette: ["#7fe3d8", "#3fe1b0", "#c689ff", "#e3b341", "#ff66b2", "#ff8a50"],
    nodePalette: ["#4fa9ff", "#ab71ff", "#35c48d", "#e3b341", "#ff7139", "#ff5c6a", "#8b93a7"],
  },
  wallpapers: {
    app: {
      src: "assets/fog.svg",
      rendering: "auto",
      opacity: 0.85,
      veil: "medium",
    },
    session: {
      src: "assets/harbor.webp",
      rendering: "pixelated",
      opacity: 0.9,
      veil: "strong",
    },
  },
};

describe("validateThemeManifest", () => {
  it("accepts and normalizes a valid schema v1 manifest", () => {
    const res = validateThemeManifest(SALTMARSH_MANIFEST);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.value.schema_version).toBe(THEME_SCHEMA_VERSION);
    expect(res.value.mode).toBe("dark");
    expect(res.value.seeds.background).toBe("#121a21");
    expect(res.value.seeds.primaryForeground).toBe("#ffffff");
    expect(res.value.overrides?.border).toBe("#26736a3d");
    expect(res.value.wallpapers?.app).toEqual({
      src: "assets/fog.svg",
      rendering: "auto",
      opacity: 0.85,
      veil: "medium",
    });
  });

  it("applies default wallpaper rendering, opacity, and veil when omitted", () => {
    const res = validateThemeManifest({
      schema_version: 1,
      name: "Minimal",
      mode: "light",
      seeds: {
        background: "#f7f5fc",
        foreground: "#1d1133",
        primary: "#6835dc",
        primaryForeground: "#ffffff",
        accent: "#00698c",
      },
      wallpapers: {
        planning: { src: "assets/parchment.png" },
      },
    });
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.value.wallpapers?.planning).toEqual({
      src: "assets/parchment.png",
      rendering: "auto",
      opacity: 1,
      veil: "medium",
    });
  });

  it("rejects unknown fields and unsupported schema versions", () => {
    const future = validateThemeManifest({ ...SALTMARSH_MANIFEST, schema_version: 2 });
    expect(future.ok).toBe(false);
    if (!future.ok) expect(future.errors.join(" ")).toMatch(/schema_version/);

    const extraRoot = validateThemeManifest({ ...SALTMARSH_MANIFEST, customCss: "body{}" });
    expect(extraRoot.ok).toBe(false);
    if (!extraRoot.ok) expect(extraRoot.errors.join(" ")).toMatch(/customCss/);

    const extraSeed = validateThemeManifest({
      ...SALTMARSH_MANIFEST,
      seeds: { ...SALTMARSH_MANIFEST.seeds, shadow: "#000000" },
    });
    expect(extraSeed.ok).toBe(false);

    const extraOverride = validateThemeManifest({
      ...SALTMARSH_MANIFEST,
      overrides: { font: "Comic Sans" },
    });
    expect(extraOverride.ok).toBe(false);
  });

  it("rejects reserved built-in theme names and IDs", () => {
    for (const reserved of ["Arcane Dark", "arcane light", "arcane-dark", "ARCANE-LIGHT", "  Arcane Dark  "]) {
      const res = validateThemeManifest({ ...SALTMARSH_MANIFEST, name: reserved });
      expect(res.ok, reserved).toBe(false);
      if (!res.ok) expect(res.errors.join(" ")).toMatch(/reserved/i);
    }
  });

  it("rejects alpha hex on core seeds and solid overrides, while allowing it on border keys", () => {
    const alphaSeed = validateThemeManifest({
      ...SALTMARSH_MANIFEST,
      seeds: { ...SALTMARSH_MANIFEST.seeds, primary: "#26736a80" },
    });
    expect(alphaSeed.ok).toBe(false);

    const alphaCard = validateThemeManifest({
      ...SALTMARSH_MANIFEST,
      overrides: { card: "#18232ccc" },
    });
    expect(alphaCard.ok).toBe(false);
  });

  it("rejects invalid palette lengths, non-whitelisted wallpaper surfaces, unsafe src paths, and bad opacity", () => {
    const badSpeaker = validateThemeManifest({
      ...SALTMARSH_MANIFEST,
      overrides: { speakerPalette: ["#ffffff", "#000000"] },
    });
    expect(badSpeaker.ok).toBe(false);

    const badSurface = validateThemeManifest({
      ...SALTMARSH_MANIFEST,
      wallpapers: { login: { src: "assets/bg.png" } },
    });
    expect(badSurface.ok).toBe(false);

    for (const badSrc of [
      "../escape.png",
      "/assets/root.png",
      "https://evil.example/bg.png",
      "assets/anim.gif",
      "assets/sub/nested.png",
    ]) {
      const res = validateThemeManifest({
        ...SALTMARSH_MANIFEST,
        wallpapers: { app: { src: badSrc } },
      });
      expect(res.ok, badSrc).toBe(false);
    }

    for (const badOpacity of [0, -0.5, 1.1, Number.NaN]) {
      const res = validateThemeManifest({
        ...SALTMARSH_MANIFEST,
        wallpapers: { app: { src: "assets/bg.png", opacity: badOpacity } },
      });
      expect(res.ok, String(badOpacity)).toBe(false);
    }
  });
});

describe("built-in helpers and wallpaper URL safety", () => {
  it("recognizes built-in IDs and reserved names case-insensitively", () => {
    expect(isBuiltinThemeId("arcane-dark")).toBe(true);
    expect(isBuiltinThemeId("arcane-light")).toBe(true);
    expect(isBuiltinThemeId("custom-1")).toBe(false);
    expect(BUILTIN_THEMES["arcane-dark"].mode).toBe("dark");
    expect(BUILTIN_THEMES["arcane-light"].mode).toBe("light");

    expect(isReservedThemeName("Arcane Dark")).toBe(true);
    expect(isReservedThemeName("  arcane light  ")).toBe(true);
    expect(isReservedThemeName("arcane-dark")).toBe(true);
    expect(isReservedThemeName("ARCANE-LIGHT")).toBe(true);
    expect(isReservedThemeName("Saltmarsh Fog")).toBe(false);
  });

  it("allows only same-origin paths, same-origin blob: preview URLs, and safe image data URIs", () => {
    expect(isSafeWallpaperUrl("/api/v1/themes/t1/assets/app")).toBe(true);
    expect(isSafeWallpaperUrl(`blob:${window.location.origin}/1234`)).toBe(true);
    expect(isSafeWallpaperUrl("data:image/webp;base64,AAAA")).toBe(true);
    expect(isSafeWallpaperUrl("data:image/svg+xml;base64,AAAA")).toBe(true);

    expect(isSafeWallpaperUrl("blob:https://evil.example/1234")).toBe(false);
    expect(isSafeWallpaperUrl("https://evil.example/bg.png")).toBe(false);
    expect(isSafeWallpaperUrl("http://evil.example/bg.png")).toBe(false);
    expect(isSafeWallpaperUrl("//evil.example/bg.png")).toBe(false);
    expect(isSafeWallpaperUrl("javascript:alert(1)")).toBe(false);
    expect(isSafeWallpaperUrl("data:text/html,<script>alert(1)</script>")).toBe(false);
    expect(isSafeWallpaperUrl("assets/relative-unmapped.png")).toBe(false);
  });
});

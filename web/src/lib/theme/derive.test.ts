import { afterEach, describe, expect, it } from "vitest";

import { contrastRatio } from "./contrast";
import {
  CONTROL_MIN_CONTRAST,
  CORE_TEXT_MIN_CONTRAST,
  MANAGED_THEME_VARS,
  deriveThemeTokens,
  evaluateThemeContrast,
  repairCoreSeeds,
} from "./derive";
import { BUILTIN_THEMES, type CustomThemeDefinition, type ThemeManifest } from "./schema";
import { applyThemeToDocument } from "./storage";

const CASES: Array<{ label: string; manifest: ThemeManifest }> = [
  {
    label: "Saltmarsh Fog (dark, ADR-0076 reference)",
    manifest: {
      schema_version: 1,
      name: "Saltmarsh Fog",
      mode: "dark",
      seeds: {
        background: "#121a21",
        foreground: "#e8eff4",
        primary: "#26736a",
        primaryForeground: "#ffffff",
        accent: "#e3b341",
      },
      overrides: {
        sidebar: "#0e151b",
        card: "#18232c",
        overlay: "#1f2d38",
        inset: "#0c1217",
        border: "#26736a3d",
        borderStrong: "#26736a6b",
      },
    },
  },
  {
    label: "Sunlit Parchment (light)",
    manifest: {
      schema_version: 1,
      name: "Sunlit Parchment",
      mode: "light",
      seeds: {
        background: "#f8f3e6",
        foreground: "#2a2016",
        primary: "#8a4b14",
        primaryForeground: "#ffffff",
        accent: "#b57a00",
      },
    },
  },
  {
    label: "Low-contrast grey seeds (forces runtime clamping)",
    manifest: {
      schema_version: 1,
      name: "Mist",
      mode: "dark",
      seeds: {
        background: "#202226",
        foreground: "#4a4d54",
        primary: "#555860",
        primaryForeground: "#ffffff",
        accent: "#52555c",
      },
    },
  },
  {
    label: "Extreme neon yellow primary + accent on white light mode",
    manifest: {
      schema_version: 1,
      name: "Solar Flare",
      mode: "light",
      seeds: {
        background: "#ffffff",
        foreground: "#111111",
        primary: "#ffff00",
        primaryForeground: "#ffffff",
        accent: "#ffff00",
      },
    },
  },
  {
    label: "Extreme deep black background with dark red primary",
    manifest: {
      schema_version: 1,
      name: "Abyss",
      mode: "dark",
      seeds: {
        background: "#000000",
        foreground: "#f5f5f5",
        primary: "#300000",
        primaryForeground: "#000000",
        accent: "#220033",
      },
    },
  },
];

describe("deriveThemeTokens WCAG AA clamping", () => {
  it.each(CASES)("clamps every contrast-critical token for $label", ({ manifest }) => {
    const { tokens } = deriveThemeTokens(manifest);
    const hex = (k: string) => {
      const v = tokens[k];
      expect(v, `${k} defined`).toMatch(/^#[0-9a-f]{6}$/);
      return v!;
    };

    const allSurfaces = [
      "--surface-base",
      "--surface-raised",
      "--surface-card",
      "--surface-card-hover",
      "--surface-inset",
      "--surface-overlay",
    ];

    for (const text of ["--text-strong", "--text-default", "--text-muted"]) {
      for (const s of ["--surface-card", "--surface-overlay"]) {
        expect(contrastRatio(hex(text), hex(s)), `${text} on ${s}`).toBeGreaterThanOrEqual(CORE_TEXT_MIN_CONTRAST);
      }
    }

    for (const s of allSurfaces) {
      expect(contrastRatio(hex("--text-subtle"), hex(s)), `--text-subtle on ${s}`).toBeGreaterThanOrEqual(
        CORE_TEXT_MIN_CONTRAST,
      );
      expect(
        contrastRatio(hex("--focus-outline-color"), hex(s)),
        `--focus-outline-color on ${s}`,
      ).toBeGreaterThanOrEqual(CONTROL_MIN_CONTRAST);
    }

    expect(contrastRatio(hex("--text-on-arcane"), hex("--arcane-fill"))).toBeGreaterThanOrEqual(
      CORE_TEXT_MIN_CONTRAST,
    );
    expect(contrastRatio(hex("--text-on-arcane"), hex("--arcane-fill-hover"))).toBeGreaterThanOrEqual(
      CORE_TEXT_MIN_CONTRAST,
    );
    expect(contrastRatio(hex("--text-on-gold"), hex("--gold"))).toBeGreaterThanOrEqual(CORE_TEXT_MIN_CONTRAST);
    expect(contrastRatio(hex("--text-on-danger"), hex("--status-danger"))).toBeGreaterThanOrEqual(
      CORE_TEXT_MIN_CONTRAST,
    );
    expect(contrastRatio(hex("--text-on-accent"), hex("--arcane"))).toBeGreaterThanOrEqual(CORE_TEXT_MIN_CONTRAST);

    for (const s of ["--surface-card", "--surface-overlay", "--surface-inset"]) {
      expect(contrastRatio(hex("--border-control"), hex(s)), `--border-control on ${s}`).toBeGreaterThanOrEqual(
        CONTROL_MIN_CONTRAST,
      );
      expect(
        contrastRatio(hex("--border-control-hover"), hex(s)),
        `--border-control-hover on ${s}`,
      ).toBeGreaterThanOrEqual(CONTROL_MIN_CONTRAST);
    }

    for (const status of [
      "--status-success",
      "--status-warning",
      "--status-danger",
      "--status-danger-text",
      "--rune",
      "--arcane-text",
    ]) {
      expect(contrastRatio(hex(status), hex("--surface-overlay")), `${status} on overlay`).toBeGreaterThanOrEqual(
        CORE_TEXT_MIN_CONTRAST,
      );
    }

    for (const node of [
      "--node-character",
      "--node-npc",
      "--node-location",
      "--node-faction",
      "--node-item",
      "--node-plot-thread",
      "--node-note",
    ]) {
      expect(contrastRatio(hex(node), hex("--surface-card")), `${node} on card`).toBeGreaterThanOrEqual(
        CORE_TEXT_MIN_CONTRAST,
      );
      expect(contrastRatio(hex(node), hex("--surface-inset")), `${node} on inset`).toBeGreaterThanOrEqual(
        CORE_TEXT_MIN_CONTRAST,
      );
    }
  });

  it("is deterministic for identical inputs", () => {
    const a = deriveThemeTokens(CASES[0]!.manifest);
    const b = deriveThemeTokens(CASES[0]!.manifest);
    expect(a).toEqual(b);
  });
});

describe("evaluateThemeContrast and repairCoreSeeds", () => {
  it("reports failing core pairs and repairs them cleanly to >= 4.5:1", () => {
    const bad: ThemeManifest = {
      schema_version: 1,
      name: "Unreadable",
      mode: "light",
      seeds: {
        background: "#ffffff",
        foreground: "#bbbbbb",
        primary: "#ddddff",
        primaryForeground: "#ffffff",
        accent: "#00698c",
      },
      overrides: {
        card: "#f5f5f5",
        overlay: "#f0f0f0",
      },
    };
    const before = evaluateThemeContrast(bad);
    expect(before.valid).toBe(false);
    expect(before.checks.every((c) => !c.passes)).toBe(true);

    const repaired = repairCoreSeeds(bad);
    const after = evaluateThemeContrast(repaired);
    expect(after.valid).toBe(true);
    expect(after.checks.every((c) => c.ratio >= 4.5)).toBe(true);
  });
});

describe("applyThemeToDocument clean apply and reset", () => {
  afterEach(() => {
    applyThemeToDocument(BUILTIN_THEMES["arcane-dark"]);
  });

  it("writes custom properties on :root and leaves zero residual state when reverting to built-ins", () => {
    const custom: CustomThemeDefinition = {
      kind: "custom",
      id: "saltmarsh",
      manifest: CASES[0]!.manifest,
    };
    applyThemeToDocument(custom);
    expect(document.documentElement.dataset.themeMode).toBe("dark");
    expect(document.documentElement.style.getPropertyValue("--surface-base")).toBe("#121a21");
    expect(document.documentElement.style.getPropertyValue("--border-default")).toBe("#26736a3d");

    applyThemeToDocument(BUILTIN_THEMES["arcane-light"]);
    expect(document.documentElement.dataset.themeMode).toBe("light");
    for (const prop of MANAGED_THEME_VARS) {
      expect(document.documentElement.style.getPropertyValue(prop), `${prop} cleared`).toBe("");
    }

    applyThemeToDocument(BUILTIN_THEMES["arcane-dark"]);
    expect(document.documentElement.dataset.themeMode).toBe("dark");
    for (const prop of MANAGED_THEME_VARS) {
      expect(document.documentElement.style.getPropertyValue(prop), `${prop} cleared`).toBe("");
    }
  });
});

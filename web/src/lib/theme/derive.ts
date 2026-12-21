import {
  bestOnColor,
  clampForContrast,
  contrastRatio,
  mixHex,
  relativeLuminance,
} from "./contrast";
import type { ThemeManifest } from "./schema";

// Deterministic token derivation and runtime WCAG AA contrast clamping
// (ADR-0076 §4, #873).

export const CORE_TEXT_MIN_CONTRAST = 4.5;
export const CONTROL_MIN_CONTRAST = 3.0;

/**
 * Complete list of CSS custom properties that runtime custom Themes may write
 * onto `document.documentElement`. Used both for clean reset when reverting to
 * a built-in theme and for paint-cache sanitization.
 */
export const MANAGED_THEME_VARS = [
  "--arcane",
  "--arcane-hover",
  "--arcane-active",
  "--arcane-ink",
  "--arcane-fill",
  "--arcane-fill-hover",
  "--arcane-text",
  "--rune",
  "--spell",
  "--gold",
  "--ember",
  "--surface-void",
  "--surface-base",
  "--surface-raised",
  "--surface-card",
  "--surface-card-hover",
  "--surface-inset",
  "--surface-overlay",
  "--border-default",
  "--border-strong",
  "--border-control",
  "--border-control-hover",
  "--focus-outline-color",
  "--text-strong",
  "--text-default",
  "--text-muted",
  "--text-subtle",
  "--text-on-arcane",
  "--text-on-accent",
  "--text-on-gold",
  "--text-on-danger",
  "--text-link",
  "--text-link-hover",
  "--status-live",
  "--status-success",
  "--status-warning",
  "--status-danger",
  "--status-danger-text",
  "--status-info",
  "--speaker-1",
  "--speaker-2",
  "--speaker-3",
  "--speaker-4",
  "--speaker-5",
  "--speaker-6",
  "--node-character",
  "--node-npc",
  "--node-location",
  "--node-faction",
  "--node-item",
  "--node-plot-thread",
  "--node-note",
  "--avatar-bg-1",
  "--avatar-bg-2",
  "--avatar-bg-3",
  "--avatar-bg-4",
  "--avatar-bg-5",
  "--avatar-bg-6",
] as const;

export type ManagedThemeVar = (typeof MANAGED_THEME_VARS)[number];

export interface ContrastCheck {
  id:
    | "foreground-on-background"
    | "foreground-on-card"
    | "foreground-on-overlay"
    | "primaryForeground-on-primary";
  foreground: string;
  background: string;
  ratio: number;
  required: number;
  passes: boolean;
}

export interface ThemeContrastReport {
  valid: boolean;
  checks: ContrastCheck[];
}

/**
 * Evaluates the hard WCAG 2.x AA core-seed contrast pairs mandated by
 * ADR-0076 §4 (`foreground` over `background` and optional `overrides.card` /
 * `overrides.overlay`, plus `primaryForeground` over `primary`).
 */
export function evaluateThemeContrast(manifest: ThemeManifest): ThemeContrastReport {
  const { seeds, overrides } = manifest;
  const pairs: Array<{ id: ContrastCheck["id"]; foreground: string; background: string }> = [
    { id: "foreground-on-background", foreground: seeds.foreground, background: seeds.background },
  ];
  if (overrides?.card) {
    pairs.push({ id: "foreground-on-card", foreground: seeds.foreground, background: overrides.card });
  }
  if (overrides?.overlay) {
    pairs.push({ id: "foreground-on-overlay", foreground: seeds.foreground, background: overrides.overlay });
  }
  pairs.push({
    id: "primaryForeground-on-primary",
    foreground: seeds.primaryForeground,
    background: seeds.primary,
  });

  const checks: ContrastCheck[] = pairs.map((pair) => {
    const ratio = contrastRatio(pair.foreground, pair.background);
    return {
      ...pair,
      ratio,
      required: CORE_TEXT_MIN_CONTRAST,
      passes: ratio >= CORE_TEXT_MIN_CONTRAST,
    };
  });

  return {
    valid: checks.every((c) => c.passes),
    checks,
  };
}

/**
 * Auto-repairs core seed pairs (for Theme Studio's one-click repair) by
 * shifting `foreground` and `primary` the minimum amount needed to pass
 * WCAG AA (4.5:1) against their target surfaces.
 */
export function repairCoreSeeds(manifest: ThemeManifest): ThemeManifest {
  const isDark = manifest.mode === "dark";
  const textDir = isDark ? "lighter" : "darker";
  const textBackgrounds = [
    manifest.seeds.background,
    ...(manifest.overrides?.card ? [manifest.overrides.card] : []),
    ...(manifest.overrides?.overlay ? [manifest.overrides.overlay] : []),
  ];
  const foreground = clampForContrast(
    manifest.seeds.foreground,
    textBackgrounds,
    CORE_TEXT_MIN_CONTRAST,
    textDir,
  );
  const primaryDir = relativeLuminance(manifest.seeds.primaryForeground) > 0.5 ? "darker" : "lighter";
  const primary = clampForContrast(
    manifest.seeds.primary,
    [manifest.seeds.primaryForeground],
    CORE_TEXT_MIN_CONTRAST,
    primaryDir,
  );

  return {
    ...manifest,
    seeds: {
      ...manifest.seeds,
      foreground,
      primary,
    },
  };
}

export interface DerivedTheme {
  mode: ThemeManifest["mode"];
  themeColor: string;
  tokens: Record<string, string>;
  contrast: ThemeContrastReport;
}

const DEFAULT_DARK_SPEAKERS = ["#00ddff", "#3fe1b0", "#ab71ff", "#ffbd4f", "#ff4aa2", "#ff8a50"] as const;
const DEFAULT_LIGHT_SPEAKERS = ["#00698c", "#007a5e", "#7542e5", "#945a00", "#b8146b", "#b84414"] as const;

const DEFAULT_DARK_NODES = ["#4fa9ff", "#ab71ff", "#35c48d", "#ffbd4f", "#ff7139", "#ff4f5e", "#8b93a7"] as const;
const DEFAULT_LIGHT_NODES = ["#0258b8", "#6835dc", "#0a7a56", "#945a00", "#b84414", "#c50042", "#585f72"] as const;

/**
 * Deterministically derives the full semantic CSS custom-property map from a
 * validated `ThemeManifest`, automatically luminance-clamping contrast-critical
 * derived tokens so text/buttons always clear WCAG AA (>= 4.5:1) and form
 * control borders + focus rings always clear WCAG 1.4.11 (>= 3:1).
 */
export function deriveThemeTokens(manifest: ThemeManifest): DerivedTheme {
  const isDark = manifest.mode === "dark";
  const textDir: "lighter" | "darker" = isDark ? "lighter" : "darker";
  const { seeds, overrides } = manifest;

  const base = seeds.background;
  const fg = seeds.foreground;
  const primary = seeds.primary;
  const primaryFg = seeds.primaryForeground;
  const accent = seeds.accent;

  // 1. Surface elevation ladder.
  const surfaceBase = base;
  const surfaceVoid = isDark ? mixHex("#000000", base, 0.35) : mixHex(fg, base, 0.06);
  const surfaceInset = overrides?.inset ?? (isDark ? mixHex("#000000", base, 0.22) : mixHex(fg, base, 0.03));
  const surfaceRaised = overrides?.sidebar ?? (isDark ? mixHex("#ffffff", base, 0.04) : mixHex(fg, base, 0.03));
  const surfaceCard = overrides?.card ?? (isDark ? mixHex("#ffffff", base, 0.07) : mixHex("#ffffff", base, 0.78));
  const surfaceCardHover = isDark ? mixHex("#ffffff", surfaceCard, 0.05) : mixHex(primary, surfaceCard, 0.05);
  const surfaceOverlay = overrides?.overlay ?? (isDark ? mixHex("#ffffff", surfaceCard, 0.06) : mixHex("#ffffff", base, 0.85));

  const cardOverlay = [surfaceCard, surfaceOverlay] as const;
  const allSurfaces = [
    surfaceBase,
    surfaceRaised,
    surfaceCard,
    surfaceCardHover,
    surfaceInset,
    surfaceOverlay,
  ] as const;

  // 2. Text hierarchy (clamped >= 4.5:1).
  const textStrong = clampForContrast(
    isDark ? mixHex("#ffffff", fg, 0.4) : mixHex("#000000", fg, 0.2),
    cardOverlay,
    CORE_TEXT_MIN_CONTRAST,
    textDir,
  );
  const textDefault = clampForContrast(fg, cardOverlay, CORE_TEXT_MIN_CONTRAST, textDir);
  const textMuted = clampForContrast(mixHex(base, fg, 0.34), cardOverlay, CORE_TEXT_MIN_CONTRAST, textDir);
  const textSubtle = clampForContrast(mixHex(base, fg, 0.44), allSurfaces, CORE_TEXT_MIN_CONTRAST, textDir);

  // 3. Brand / primary fills (clamped >= 4.5:1 against primaryForeground).
  const primaryFillDir: "lighter" | "darker" = relativeLuminance(primaryFg) > 0.5 ? "darker" : "lighter";
  const arcaneFill = clampForContrast(primary, [primaryFg], CORE_TEXT_MIN_CONTRAST, primaryFillDir);
  const arcaneFillHover = clampForContrast(
    mixHex(primaryFillDir === "darker" ? "#000000" : "#ffffff", arcaneFill, 0.18),
    [primaryFg],
    CORE_TEXT_MIN_CONTRAST,
    primaryFillDir,
  );
  const arcaneHover = isDark ? mixHex("#ffffff", primary, 0.16) : mixHex("#000000", primary, 0.14);
  const arcaneActive = isDark ? mixHex("#000000", primary, 0.18) : mixHex("#000000", primary, 0.26);
  const arcaneInk = isDark ? mixHex("#000000", primary, 0.65) : mixHex("#ffffff", primary, 0.85);
  const arcaneText = clampForContrast(
    isDark ? mixHex("#ffffff", primary, 0.48) : mixHex("#000000", primary, 0.22),
    cardOverlay,
    CORE_TEXT_MIN_CONTRAST,
    textDir,
  );

  // 4. Secondary accent / rune / gold / spell / links.
  const rune = clampForContrast(accent, allSurfaces, CORE_TEXT_MIN_CONTRAST, textDir);
  const gold = clampForContrast(accent, cardOverlay, CORE_TEXT_MIN_CONTRAST, textDir);
  const spell = clampForContrast(mixHex(primary, accent, 0.5), cardOverlay, CORE_TEXT_MIN_CONTRAST, textDir);
  const ember = clampForContrast(isDark ? "#ff7139" : "#b84414", cardOverlay, CORE_TEXT_MIN_CONTRAST, textDir);

  const textLink = clampForContrast(
    overrides?.link ?? (isDark ? mixHex("#ffffff", accent, 0.35) : mixHex("#000000", accent, 0.18)),
    [surfaceBase, ...cardOverlay],
    CORE_TEXT_MIN_CONTRAST,
    textDir,
  );
  const textLinkHover = clampForContrast(
    isDark ? mixHex("#ffffff", textLink, 0.25) : mixHex("#000000", textLink, 0.2),
    [surfaceBase, ...cardOverlay],
    CORE_TEXT_MIN_CONTRAST,
    textDir,
  );

  // 5. Control borders & focus outline (WCAG 1.4.11 >= 3:1).
  const controlSurfaces = [surfaceCard, surfaceOverlay, surfaceInset] as const;
  const controlSeed = mixHex(primary, fg, 0.45);
  const borderControl = clampForContrast(controlSeed, controlSurfaces, CONTROL_MIN_CONTRAST, textDir);
  const borderControlCardRatio = contrastRatio(borderControl, surfaceCard);
  const borderControlHover = clampForContrast(
    mixHex(textDir === "lighter" ? "#ffffff" : "#000000", borderControl, 0.24),
    controlSurfaces,
    Math.min(Math.max(CONTROL_MIN_CONTRAST + 0.5, borderControlCardRatio + 0.5), 14),
    textDir,
  );
  const focusOutlineColor = clampForContrast(rune, allSurfaces, CONTROL_MIN_CONTRAST, textDir);

  // 6. Status colours.
  const statusSuccess = clampForContrast(
    overrides?.success ?? (isDark ? "#3fe1b0" : "#007a5e"),
    cardOverlay,
    CORE_TEXT_MIN_CONTRAST,
    textDir,
  );
  const statusWarning = clampForContrast(
    overrides?.warning ?? (isDark ? "#ffbd4f" : "#945a00"),
    cardOverlay,
    CORE_TEXT_MIN_CONTRAST,
    textDir,
  );
  const statusDanger = clampForContrast(
    overrides?.danger ?? (isDark ? "#ff4f5e" : "#c50042"),
    cardOverlay,
    CORE_TEXT_MIN_CONTRAST,
    textDir,
  );
  const statusDangerText = clampForContrast(
    isDark ? mixHex("#ffffff", statusDanger, 0.38) : mixHex("#000000", statusDanger, 0.16),
    cardOverlay,
    CORE_TEXT_MIN_CONTRAST,
    textDir,
  );
  const statusInfo = clampForContrast(
    overrides?.link ?? (isDark ? "#0090ed" : "#0250bb"),
    cardOverlay,
    CORE_TEXT_MIN_CONTRAST,
    textDir,
  );

  // 7. Speaker palette & KG node palette.
  const rawSpeakers = overrides?.speakerPalette ?? (isDark ? DEFAULT_DARK_SPEAKERS : DEFAULT_LIGHT_SPEAKERS);
  const speakers = rawSpeakers.map((c) =>
    clampForContrast(c, [surfaceCard, surfaceBase], CORE_TEXT_MIN_CONTRAST, textDir),
  );

  const rawNodes = overrides?.nodePalette ?? (isDark ? DEFAULT_DARK_NODES : DEFAULT_LIGHT_NODES);
  const nodes = rawNodes.map((c) =>
    clampForContrast(c, [surfaceCard, surfaceInset], CORE_TEXT_MIN_CONTRAST, textDir),
  );

  // 8. Avatar deterministic gradient stops harmonized to theme seeds.
  const avatarStop = (c: string) => clampForContrast(c, ["#ffffff"], 3.0, "darker");
  const av1a = avatarStop(spell);
  const av1b = avatarStop(arcaneFill);
  const av2b = avatarStop(mixHex(arcaneFill, statusDanger, 0.5));
  const av3a = avatarStop(rune);
  const av3b = avatarStop(statusInfo);
  const av4a = avatarStop(statusSuccess);
  const av5a = avatarStop(ember);
  const av5b = avatarStop(statusDanger);
  const av6a = avatarStop(gold);

  const tokens: Record<string, string> = {
    "--arcane": primary,
    "--arcane-hover": arcaneHover,
    "--arcane-active": arcaneActive,
    "--arcane-ink": arcaneInk,
    "--arcane-fill": arcaneFill,
    "--arcane-fill-hover": arcaneFillHover,
    "--arcane-text": arcaneText,
    "--rune": rune,
    "--spell": spell,
    "--gold": gold,
    "--ember": ember,

    "--surface-void": surfaceVoid,
    "--surface-base": surfaceBase,
    "--surface-raised": surfaceRaised,
    "--surface-card": surfaceCard,
    "--surface-card-hover": surfaceCardHover,
    "--surface-inset": surfaceInset,
    "--surface-overlay": surfaceOverlay,

    "--border-control": borderControl,
    "--border-control-hover": borderControlHover,
    "--focus-outline-color": focusOutlineColor,

    "--text-strong": textStrong,
    "--text-default": textDefault,
    "--text-muted": textMuted,
    "--text-subtle": textSubtle,
    "--text-on-arcane": primaryFg,
    "--text-on-accent": bestOnColor(primary),
    "--text-on-gold": bestOnColor(gold),
    "--text-on-danger": bestOnColor(statusDanger),
    "--text-link": textLink,
    "--text-link-hover": textLinkHover,

    "--status-live": statusSuccess,
    "--status-success": statusSuccess,
    "--status-warning": statusWarning,
    "--status-danger": statusDanger,
    "--status-danger-text": statusDangerText,
    "--status-info": statusInfo,

    "--speaker-1": speakers[0]!,
    "--speaker-2": speakers[1]!,
    "--speaker-3": speakers[2]!,
    "--speaker-4": speakers[3]!,
    "--speaker-5": speakers[4]!,
    "--speaker-6": speakers[5]!,

    "--node-character": nodes[0]!,
    "--node-npc": nodes[1]!,
    "--node-location": nodes[2]!,
    "--node-faction": nodes[3]!,
    "--node-item": nodes[4]!,
    "--node-plot-thread": nodes[5]!,
    "--node-note": nodes[6]!,

    "--avatar-bg-1": `linear-gradient(135deg, ${av1a}, ${av1b})`,
    "--avatar-bg-2": `linear-gradient(135deg, ${av1b}, ${av2b})`,
    "--avatar-bg-3": `linear-gradient(135deg, ${av3a}, ${av3b})`,
    "--avatar-bg-4": `linear-gradient(135deg, ${av4a}, ${av3b})`,
    "--avatar-bg-5": `linear-gradient(135deg, ${av5a}, ${av5b})`,
    "--avatar-bg-6": `linear-gradient(135deg, ${av6a}, ${av5a})`,
  };

  if (overrides?.border) {
    tokens["--border-default"] = overrides.border;
  }
  if (overrides?.borderStrong) {
    tokens["--border-strong"] = overrides.borderStrong;
  }

  return {
    mode: manifest.mode,
    themeColor: surfaceBase,
    tokens,
    contrast: evaluateThemeContrast(manifest),
  };
}

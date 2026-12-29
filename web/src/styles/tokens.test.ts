// @vitest-environment node
import { readdirSync, readFileSync } from "node:fs";
import { join, relative } from "node:path";
import { fileURLToPath } from "node:url";

import { BUILTIN_THEME_COLORS, contrastRatio } from "../lib/theme";

// Contrast is checked from the token VALUES, because nothing else can check
// it: jsdom runs no cascade, and a colour that drifts below AA still renders.
// The numbers are WCAG 2.x contrast ratios computed from the hex values in
// tokens.css, resolving var() references the way the browser would — across
// BOTH built-in reference themes: Arcane Dark (:root) and Arcane Light
// (:root[data-theme-mode="light"]).
const srcRoot = fileURLToPath(new URL("..", import.meta.url));
const styles = fileURLToPath(new URL(".", import.meta.url));
const tokensCss = readFileSync(`${styles}tokens.css`, "utf8");
const componentsCss = readFileSync(`${styles}components.css`, "utf8");
const baseCss = readFileSync(`${styles}base.css`, "utf8");

function stripComments(css: string): string {
  return css.replace(/\/\*[\s\S]*?\*\//g, "");
}

function extractBlock(css: string, selector: string): string {
  const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const match = new RegExp(`(?:^|\\n)\\s*${escaped}\\s*\\{([\\s\\S]*?)\\n\\}`).exec(stripComments(css));
  if (!match) throw new Error(`missing CSS block for "${selector}" in tokens.css`);
  return match[1]!;
}

function parseDeclarations(block: string): Map<string, string> {
  const map = new Map<string, string>();
  for (const [, name, value] of block.matchAll(/(--[a-z0-9-]+)\s*:\s*([^;]+);/g)) {
    map.set(name!, value!.trim().replace(/\s+/g, " "));
  }
  return map;
}

const darkTokens = parseDeclarations(extractBlock(tokensCss, ":root"));
const lightOverrides = parseDeclarations(extractBlock(tokensCss, ':root[data-theme-mode="light"]'));
const lightTokens = new Map<string, string>([...darkTokens, ...lightOverrides]);

function resolve(tokens: Map<string, string>, name: string, seen: string[] = []): string {
  const value = tokens.get(name);
  if (value === undefined) throw new Error(`token ${name} is not defined in tokens.css`);
  const reference = /^var\((--[a-z0-9-]+)\)$/.exec(value);
  if (!reference) return value;
  if (seen.includes(name)) throw new Error(`token cycle: ${[...seen, name].join(" -> ")}`);
  return resolve(tokens, reference[1]!, [...seen, name]);
}

function hex(tokens: Map<string, string>, name: string): string {
  const value = resolve(tokens, name);
  if (!/^#[0-9a-f]{6}$/i.test(value)) {
    throw new Error(`token ${name} resolves to "${value}", not a solid #rrggbb colour`);
  }
  return value;
}

const on = (tokens: Map<string, string>, foreground: string, background: string) =>
  contrastRatio(hex(tokens, foreground), hex(tokens, background));

function walkCssFiles(dir: string): string[] {
  const out: string[] = [];
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) {
      if (entry.name === "gen") continue;
      out.push(...walkCssFiles(full));
    } else if (entry.name.endsWith(".css")) {
      out.push(full);
    }
  }
  return out.sort();
}

const allCssFiles = walkCssFiles(srcRoot);
const nonTokenCssFiles = allCssFiles.filter((file) => relative(srcRoot, file) !== "styles/tokens.css");

describe("contrast math", () => {
  it("matches the WCAG reference points", () => {
    expect(contrastRatio("#ffffff", "#000000")).toBeCloseTo(21, 5);
    expect(contrastRatio("#777777", "#ffffff")).toBeCloseTo(4.48, 2);
    expect(contrastRatio("#123456", "#123456")).toBe(1);
  });
});

describe.each([
  ["Arcane Dark", darkTokens],
  ["Arcane Light", lightTokens],
] as const)("token contrast (WCAG AA) — %s", (_themeName, tokens) => {
  // Small hint and placeholder text: 4.5:1.
  it.each(["--surface-card", "--surface-overlay", "--surface-inset", "--surface-base", "--surface-raised"])(
    "--text-subtle is at least 4.5:1 on %s",
    (surface) => {
      expect(on(tokens, "--text-subtle", surface)).toBeGreaterThanOrEqual(4.5);
    },
  );

  it("the muted, default, and strong text colours clear 4.5:1 on the card and overlay surfaces", () => {
    for (const text of ["--text-muted", "--text-default", "--text-strong"]) {
      for (const surface of ["--surface-card", "--surface-overlay"]) {
        expect(on(tokens, text, surface), `${text} on ${surface}`).toBeGreaterThanOrEqual(4.5);
      }
    }
  });

  // Primary, gold, and danger button labels.
  it("--text-on-arcane is at least 4.5:1 on --arcane-fill and on its hover", () => {
    expect(on(tokens, "--text-on-arcane", "--arcane-fill")).toBeGreaterThanOrEqual(4.5);
    expect(on(tokens, "--text-on-arcane", "--arcane-fill-hover")).toBeGreaterThanOrEqual(4.5);
  });

  it("button foreground tokens clear 4.5:1 on --gold and --status-danger", () => {
    expect(on(tokens, "--text-on-gold", "--gold")).toBeGreaterThanOrEqual(4.5);
    expect(on(tokens, "--text-on-danger", "--status-danger")).toBeGreaterThanOrEqual(4.5);
  });

  // Non-text contrast (WCAG 1.4.11): the edge of an input, select or switch.
  it("--border-control is at least 3:1 on the surfaces a control sits on", () => {
    expect(on(tokens, "--border-control", "--surface-card")).toBeGreaterThanOrEqual(3);
    expect(on(tokens, "--border-control", "--surface-overlay")).toBeGreaterThanOrEqual(3);
    // … and against the control's own fill, so the edge is an edge from both sides.
    expect(on(tokens, "--border-control", "--surface-inset")).toBeGreaterThanOrEqual(3);
  });

  it("--border-control-hover is stronger than --border-control", () => {
    expect(on(tokens, "--border-control-hover", "--surface-card")).toBeGreaterThan(
      on(tokens, "--border-control", "--surface-card"),
    );
  });

  // The keyboard focus outline.
  it("the focus outline colour is at least 3:1 on every surface", () => {
    for (const surface of [
      "--surface-base",
      "--surface-raised",
      "--surface-card",
      "--surface-card-hover",
      "--surface-overlay",
    ]) {
      expect(on(tokens, "--focus-outline-color", surface), `focus on ${surface}`).toBeGreaterThanOrEqual(3);
    }
  });

  // Status & accent colours used as text (alerts, the danger menu item, toasts, active nav).
  it("status and accent text colours clear 4.5:1 on the overlay surface", () => {
    for (const status of [
      "--status-success",
      "--status-warning",
      "--status-danger",
      "--status-danger-text",
      "--rune",
      "--arcane-text",
      "--gold",
    ]) {
      expect(on(tokens, status, "--surface-overlay"), `${status} on overlay`).toBeGreaterThanOrEqual(4.5);
    }
  });

  // Knowledge Graph node-type palette (list badges, map pins, SVG graph strokes).
  it("Knowledge Graph node-type colours clear 4.5:1 on card and inset surfaces", () => {
    for (const nodeToken of [
      "--node-character",
      "--node-npc",
      "--node-location",
      "--node-faction",
      "--node-item",
      "--node-plot-thread",
      "--node-note",
    ]) {
      expect(on(tokens, nodeToken, "--surface-card"), `${nodeToken} on card`).toBeGreaterThanOrEqual(4.5);
      expect(on(tokens, nodeToken, "--surface-inset"), `${nodeToken} on inset`).toBeGreaterThanOrEqual(4.5);
    }
  });

  // Transcript speaker colour-coding.
  it("speaker palette colours clear 4.5:1 on card and base surfaces", () => {
    for (const speaker of [
      "--speaker-1",
      "--speaker-2",
      "--speaker-3",
      "--speaker-4",
      "--speaker-5",
      "--speaker-6",
    ]) {
      expect(on(tokens, speaker, "--surface-card"), `${speaker} on card`).toBeGreaterThanOrEqual(4.5);
      expect(on(tokens, speaker, "--surface-base"), `${speaker} on base`).toBeGreaterThanOrEqual(4.5);
    }
  });
});

describe("built-in theme invariants", () => {
  // The reason --arcane-fill exists in Arcane Dark: the brand violet itself
  // does not carry white text. If this ever passes, the fill tokens can fold
  // back into it.
  it("Arcane Dark white on --arcane itself is below 4.5:1", () => {
    expect(on(darkTokens, "--text-on-arcane", "--arcane")).toBeLessThan(4.5);
  });

  it("BUILTIN_THEME_COLORS stays synchronized with --surface-base in both built-in modes", () => {
    expect(BUILTIN_THEME_COLORS.dark).toBe(hex(darkTokens, "--surface-base"));
    expect(BUILTIN_THEME_COLORS.light).toBe(hex(lightTokens, "--surface-base"));
  });

  it("derived border, status tint, glow, gradient, wash, and grid tokens derive from semantic seeds via color-mix()", () => {
    for (const name of [
      "--rune-soft",
      "--gold-soft",
      "--surface-glass",
      "--surface-glass-strong",
      "--surface-card-subtle",
      "--scrollbar-thumb",
      "--scrollbar-thumb-hover",
      "--border-subtle",
      "--border-default",
      "--border-strong",
      "--border-rune",
      "--border-gold",
      "--status-live-bg",
      "--status-warning-bg",
      "--status-danger-bg",
      "--status-info-bg",
      "--glow-arcane",
      "--glow-arcane-soft",
      "--glow-rune",
      "--glow-rune-soft",
      "--glow-live",
      "--glow-gold",
      "--gradient-arcane",
      "--gradient-arcane-diag",
      "--gradient-gold",
      "--wash-arcane",
      "--wash-gold",
      "--rune-grid",
    ]) {
      const value = darkTokens.get(name);
      expect(value, `${name} must exist in :root`).toBeDefined();
      expect(value, `${name} should derive via color-mix()`).toMatch(/color-mix\(/);
      expect(value, `${name} must not hardcode raw palette or rgba/hex literals`).not.toMatch(
        /--color-|rgba?\(|#[0-9a-f]{3,8}\b/i,
      );
    }
    for (const name of ["--gradient-rune", "--gradient-spell"]) {
      const value = darkTokens.get(name);
      expect(value, `${name} must exist in :root`).toBeDefined();
      expect(value, `${name} must derive from semantic tokens`).not.toMatch(/--color-|rgba?\(|#[0-9a-f]{3,8}\b/i);
    }
    expect(darkTokens.has("--topbar-height")).toBe(true);
    expect(darkTokens.has("--scrollbar-track")).toBe(true);
  });

  it("uses standard scrollbar-color with @supports fallback and balanced heading wrapping in base.css", () => {
    expect(baseCss).toMatch(/scrollbar-color:\s*var\(--scrollbar-thumb\)\s+var\(--scrollbar-track\);/);
    expect(baseCss).toMatch(/@supports\s+not\s*\(scrollbar-color:\s*auto\)\s*\{[\s\S]*::-webkit-scrollbar/);
    expect(baseCss).toMatch(/h1,\s*h2,\s*h3,\s*h4,\s*h5,\s*h6\s*\{[\s\S]*text-wrap:\s*balance;/);
  });
});

describe("zero palette leaks outside tokens.css (ADR-0076 / #872)", () => {
  it("no component or screen stylesheet references raw --color-* palette tokens", () => {
    const leaks: string[] = [];
    for (const file of nonTokenCssFiles) {
      const css = stripComments(readFileSync(file, "utf8"));
      for (const match of css.matchAll(/--color-[a-z0-9-]+/g)) {
        leaks.push(`${relative(srcRoot, file)}: ${match[0]}`);
      }
    }
    expect(leaks).toEqual([]);
  });

  it("no component or screen stylesheet hardcodes violet rgba(144, 89, 255, ...) or any hex/rgb/hsl colour literals", () => {
    const literals: string[] = [];
    for (const file of nonTokenCssFiles) {
      const css = stripComments(readFileSync(file, "utf8"));
      const rel = relative(srcRoot, file);
      for (const match of css.matchAll(/(#[0-9a-f]{3,8}\b|\brgba?\s*\([^)]*\)|\bhsla?\s*\([^)]*\))/gi)) {
        literals.push(`${rel}: ${match[0]}`);
      }
    }
    expect(literals).toEqual([]);
  });

  it("no stylesheet carries var() fallbacks on global tokens, and every referenced token is defined in tokens.css", () => {
    const problems: string[] = [];
    for (const file of allCssFiles) {
      const css = stripComments(readFileSync(file, "utf8"));
      const rel = relative(srcRoot, file);
      for (const match of css.matchAll(/var\((--[a-z0-9-]+)\s*,/g)) {
        const name = match[1]!;
        // Component-scoped custom properties (--gx-*, --pin-*) carry their
        // own inline defaults; global theme tokens must not.
        if (/^--(gx|pin)-/.test(name)) continue;
        problems.push(`${rel}: fallback on global token ${name}`);
      }
      for (const match of css.matchAll(/var\((--[a-z0-9-]+)\)/g)) {
        const name = match[1]!;
        if (/^--(gx|pin|radix|normal|success|info|warning|error|border-radius)/.test(name)) continue;
        if (!darkTokens.has(name)) {
          problems.push(`${rel}: undefined token ${name}`);
        }
      }
    }
    expect(problems).toEqual([]);
  });

  it("Avatar.tsx and knowledgeVocab.ts consume semantic tokens instead of hardcoded hex colours", () => {
    const avatarTsx = readFileSync(join(srcRoot, "components/ui/Avatar.tsx"), "utf8");
    const vocabTs = readFileSync(join(srcRoot, "screens/campaign/knowledgeVocab.ts"), "utf8");
    expect(avatarTsx).not.toMatch(/#[0-9a-f]{6}\b/i);
    expect(vocabTs).not.toMatch(/#[0-9a-f]{6}\b/i);
    for (const token of [
      "--avatar-bg-1",
      "--avatar-bg-2",
      "--avatar-bg-3",
      "--avatar-bg-4",
      "--avatar-bg-5",
      "--avatar-bg-6",
    ]) {
      expect(avatarTsx).toContain(`var(${token})`);
      expect(darkTokens.has(token), `${token} missing in Arcane Dark`).toBe(true);
      expect(lightOverrides.has(token), `${token} missing in Arcane Light`).toBe(true);
    }
    for (const token of [
      "--node-character",
      "--node-npc",
      "--node-location",
      "--node-faction",
      "--node-item",
      "--node-plot-thread",
      "--node-note",
    ]) {
      expect(vocabTs).toContain(`var(${token})`);
      expect(darkTokens.has(token), `${token} missing in Arcane Dark`).toBe(true);
      expect(lightOverrides.has(token), `${token} missing in Arcane Light`).toBe(true);
    }
  });
});

describe("tokens in use", () => {
  it("the primary button and the solid badge are filled with --arcane-fill", () => {
    const rule = (selector: string) => {
      const match = new RegExp(`\\n${selector.replace(/[.-]/g, "\\$&")} \\{([^}]*)\\}`).exec(componentsCss);
      if (!match) throw new Error(`no rule for ${selector}`);
      return match[1]!;
    };
    expect(rule(".gx-btn--primary")).toMatch(/background:\s*var\(--arcane-fill\)/);
    expect(rule(".gx-btn--primary:hover")).toMatch(/background:\s*var\(--arcane-fill-hover\)/);
    expect(rule(".gx-badge--solid")).toMatch(/background:\s*var\(--arcane-fill\)/);
  });

  it("inputs, selects and the switch track are edged with --border-control", () => {
    for (const selector of [".gx-input", ".gx-select", ".gx-switch__track", ".gx-chipinput"]) {
      const match = new RegExp(`\\n${selector.replace(/[.-]/g, "\\$&")} \\{([^}]*)\\}`).exec(componentsCss);
      expect(match?.[1], selector).toMatch(/border:\s*1px solid var\(--border-control\)/);
    }
  });

  it("keyboard focus is an outline, never a box-shadow or a forced radius", () => {
    const focus = /\n:focus-visible \{([^}]*)\}/.exec(baseCss)?.[1] ?? "";
    expect(focus).toMatch(/outline:\s*var\(--focus-outline-width\) solid var\(--focus-outline-color\)/);
    expect(focus).not.toMatch(/box-shadow|border-radius|outline:\s*none/);
    // No rule in the shared stylesheets swaps the outline for the old ring.
    expect(componentsCss).not.toMatch(/var\(--focus-ring\)/);
    expect(baseCss).not.toMatch(/var\(--focus-ring\)/);
  });

  // base.css says every focusable element gets the outline. A later rule that
  // says `outline: none` at the same specificity silently takes it away again
  // (it did, for the campaign switcher's rows and the row-actions menu's
  // items, through .gx-select__item). So every such reset has to be listed
  // here with the thing that shows focus INSTEAD, and that thing has to exist.
  describe("every `outline: none` names what shows focus instead", () => {
    // selector of the reset -> selector of the rule that draws the indicator,
    // or a reason there is nothing to indicate.
    const SURFACE = "a surface that takes focus only as a container; focus inside it is drawn as usual";
    const OWN_SHAPE = "draws its own mark on its shape (the screen's stylesheet)";
    const resets: Record<string, string> = {
      // The rule itself swaps the outline for a border colour and a glow.
      ".gx-input:focus": ".gx-input:focus",
      '.gx-select:focus, .gx-select[data-state="open"]': '.gx-select:focus, .gx-select[data-state="open"]',
      // The highlighted row is the keyboard position in a listbox or a menu.
      '.gx-select__item[role="option"]': ".gx-select__item[data-highlighted]",
      ".gx-menu__item": ".gx-menu__item[data-highlighted]",
      // A borderless field inside a frame: the frame shows it.
      ".gx-combobox__input": ".gx-combobox__search:focus-within",
      ".gx-chipinput__input": ".gx-chipinput:focus-within",
      ".gx-dialog:focus-visible": SURFACE,
      ".gx-popover:focus-visible, .gx-menu:focus-visible": SURFACE,
      "svg g:focus-visible": OWN_SHAPE,
    };

    // Every `selector { declarations }` block, comments stripped. Blocks nest
    // one level deep at most (@media), and the inner blocks are what match.
    const rules = (css: string) =>
      [...stripComments(css).matchAll(/([^{}]+)\{([^{}]*)\}/g)].map((m) => ({
        selector: m[1]!.trim().replace(/\s+/g, " "),
        body: m[2]!,
      }));
    const all = [...rules(baseCss), ...rules(componentsCss)];
    const INDICATOR = /(^|[\s;])(outline|box-shadow|border-color|background)\s*:\s*(?!none)/;

    it("no reset is unlisted", () => {
      const found = all.filter((rule) => /outline:\s*(none|0)\s*;/.test(rule.body)).map((rule) => rule.selector);
      expect(found.length).toBeGreaterThan(0);
      for (const selector of found) {
        expect(Object.keys(resets), `"${selector}" resets the focus outline`).toContain(selector);
      }
    });

    it.each(Object.entries(resets).filter(([, instead]) => instead !== SURFACE && instead !== OWN_SHAPE))(
      "%s -> %s",
      (_reset, instead) => {
        const indicator = all.filter((rule) => rule.selector === instead);
        expect(indicator.length, `no rule for ${instead}`).toBeGreaterThan(0);
        expect(indicator.some((rule) => INDICATOR.test(rule.body.replace(/outline:\s*none\s*;/, "")))).toBe(true);
      },
    );

    // The regression itself: the row class shared by listbox options and real
    // buttons must not reset the outline for the buttons.
    it(".gx-select__item itself keeps the outline (only its role=option form drops it)", () => {
      const row = all.filter((rule) => rule.selector === ".gx-select__item");
      expect(row.length).toBeGreaterThan(0);
      for (const rule of row) expect(rule.body).not.toMatch(/outline\s*:/);
    });
  });

  it("layers come from the z-index tokens, not from literals", () => {
    for (const css of [componentsCss, baseCss]) {
      const literals = [...css.matchAll(/z-index:\s*([^;]+);/g)].map((m) => m[1]!.trim());
      for (const value of literals) expect(value).toMatch(/^var\(--z-[a-z]+\)$/);
    }
    // Floating surfaces sit above the modal pair, so a dropdown inside a
    // dialog opens over it; the drawer and its scrim sit below.
    const z = (name: string) => Number(resolve(darkTokens, name));
    expect(z("--z-scrim")).toBeLessThan(z("--z-drawer"));
    expect(z("--z-drawer")).toBeLessThan(z("--z-dropdown"));
    expect(z("--z-dropdown")).toBeLessThan(z("--z-overlay"));
    expect(z("--z-overlay")).toBeLessThan(z("--z-modal"));
    expect(z("--z-modal")).toBeLessThan(z("--z-popover"));
    expect(z("--z-popover")).toBeLessThan(z("--z-tooltip"));
  });

  // .gx-select__content is two things: the portalled Radix Select list, which
  // has to open above a dialog it is used in, and the surface of the panels
  // that open in place on the page (Combobox list, campaign switcher), which
  // have to stay under a dialog opened while they are up.
  it("only the portalled select list sits above the modal pair", () => {
    const zOf = (selector: string) => {
      const match = new RegExp(`\\n${selector.replace(/[.\-[\]"=]/g, "\\$&")} \\{([^}]*)\\}`).exec(componentsCss);
      if (!match) throw new Error(`no rule for ${selector}`);
      return /z-index:\s*var\((--z-[a-z]+)\)/.exec(stripComments(match[1]!))?.[1];
    };
    expect(zOf(".gx-select__content")).toBe("--z-dropdown");
    expect(zOf('.gx-select__content[role="listbox"]')).toBe("--z-popover");
  });

  // Reduced motion (ADR-0017 / #833): both the OS media query and the
  // explicit `data-reduce-motion="true"` root attribute collapse motion
  // duration tokens, disable animations/transitions, and stop smooth scrolling.
  it("honors both prefers-reduced-motion: reduce and data-reduce-motion=true across core stylesheets", () => {
    expect(tokensCss).toMatch(/@media\s*\(prefers-reduced-motion:\s*reduce\)\s*\{[\s\S]*--duration-fast:\s*0\.001ms;/);
    expect(tokensCss).toMatch(/:root\[data-reduce-motion="true"\]\s*\{[\s\S]*--duration-fast:\s*0\.001ms;/);
    expect(tokensCss).toMatch(/:root\[data-reduce-motion="true"\]\s*\{[\s\S]*--duration-base:\s*0\.001ms;/);
    expect(tokensCss).toMatch(/:root\[data-reduce-motion="true"\]\s*\{[\s\S]*--duration-slow:\s*0\.001ms;/);

    expect(baseCss).toMatch(
      /@media\s*\(prefers-reduced-motion:\s*reduce\)\s*\{[\s\S]*scroll-behavior:\s*auto\s*!important;/,
    );
    expect(baseCss).toMatch(
      /:root\[data-reduce-motion="true"\][\s\S]*animation-duration:\s*0\.001ms\s*!important;[\s\S]*transition-duration:\s*0\.001ms\s*!important;[\s\S]*scroll-behavior:\s*auto\s*!important;/,
    );

    expect(componentsCss).toMatch(
      /@media\s*\(prefers-reduced-motion:\s*reduce\)\s*\{[\s\S]*\.gx-skeleton[\s\S]*animation:\s*none;/,
    );
    expect(componentsCss).toMatch(/:root\[data-reduce-motion="true"\]\s+\.gx-skeleton[\s\S]*animation:\s*none;/);
    expect(componentsCss).toMatch(
      /@media\s*\(prefers-reduced-motion:\s*reduce\)\s*\{[\s\S]*\.gx-wallpaper\[data-animated="true"\][\s\S]*display:\s*none;/,
    );
    expect(componentsCss).toMatch(
      /:root\[data-reduce-motion="true"\]\s+\.gx-wallpaper\[data-animated="true"\][\s\S]*display:\s*none;/,
    );
    expect(componentsCss).toMatch(
      /@media\s*\(forced-colors:\s*active\)\s*\{[\s\S]*\.gx-wallpaper\s*\{\s*display:\s*none;\s*\}/,
    );
  });
});

// WCAG 2.x relative luminance, contrast ratio, colour mixing, and deterministic
// luminance clamping. Shared between styles/tokens.test.ts (build-time
// verification of Arcane Dark and Arcane Light) and the runtime Theme Engine
// (ADR-0076, #873).

const HEX3 = /^#[0-9a-f]{3}$/i;
const HEX6 = /^#[0-9a-f]{6}$/i;
const HEX8 = /^#[0-9a-f]{8}$/i;

/**
 * Normalizes an opaque `#rgb` or `#rrggbb` hex string to lowercase `#rrggbb`.
 * Returns `null` for alpha hex or any other input.
 */
export function normalizeHex(raw: string): string | null {
  const trimmed = raw.trim();
  if (HEX6.test(trimmed)) return trimmed.toLowerCase();
  if (HEX3.test(trimmed)) {
    const [, r, g, b] = trimmed.toLowerCase();
    return `#${r}${r}${g}${g}${b}${b}`;
  }
  return null;
}

/**
 * Normalizes `#rgb`, `#rrggbb`, or `#rrggbbaa` (used for translucent border
 * overrides in ADR-0076 §3) to lowercase `#rrggbb` or `#rrggbbaa`.
 */
export function normalizeHexWithAlpha(raw: string): string | null {
  const solid = normalizeHex(raw);
  if (solid) return solid;
  const trimmed = raw.trim();
  if (HEX8.test(trimmed)) return trimmed.toLowerCase();
  return null;
}

export function hexToRgb(hex: string): [number, number, number] {
  if (!HEX6.test(hex)) {
    throw new Error(`expected a solid #rrggbb colour, got "${hex}"`);
  }
  return [
    parseInt(hex.slice(1, 3), 16),
    parseInt(hex.slice(3, 5), 16),
    parseInt(hex.slice(5, 7), 16),
  ];
}

export function rgbToHex(r: number, g: number, b: number): string {
  const clamp = (n: number) => Math.max(0, Math.min(255, Math.round(n)));
  return (
    "#" +
    [clamp(r), clamp(g), clamp(b)]
      .map((c) => c.toString(16).padStart(2, "0"))
      .join("")
  );
}

/**
 * Linearly mixes two solid `#rrggbb` colours in sRGB space (`weightA` in [0, 1]
 * specifies the share of `a`, matching CSS `color-mix(in srgb, a <pct>, b)`).
 */
export function mixHex(a: string, b: string, weightA: number): string {
  const w = Math.max(0, Math.min(1, weightA));
  const [ar, ag, ab] = hexToRgb(a);
  const [br, bg, bb] = hexToRgb(b);
  return rgbToHex(ar * w + br * (1 - w), ag * w + bg * (1 - w), ab * w + bb * (1 - w));
}

/**
 * Computes WCAG 2.x relative luminance in [0, 1] for a solid `#rrggbb` colour.
 */
export function relativeLuminance(hex: string): number {
  if (!HEX6.test(hex)) {
    throw new Error(`expected a solid #rrggbb colour, got "${hex}"`);
  }
  const channel = (offset: number): number => {
    const c = parseInt(hex.slice(offset, offset + 2), 16) / 255;
    return c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4;
  };
  return 0.2126 * channel(1) + 0.7152 * channel(3) + 0.0722 * channel(5);
}

/**
 * Computes the WCAG 2.x contrast ratio in [1, 21] between two solid `#rrggbb`
 * colours. Order does not matter.
 */
export function contrastRatio(a: string, b: string): number {
  const la = relativeLuminance(a);
  const lb = relativeLuminance(b);
  const lighter = Math.max(la, lb);
  const darker = Math.min(la, lb);
  return (lighter + 0.05) / (darker + 0.05);
}

function minContrastAgainst(colour: string, backgrounds: readonly string[]): number {
  let min = Infinity;
  for (const bg of backgrounds) {
    const ratio = contrastRatio(colour, bg);
    if (ratio < min) min = ratio;
  }
  return min;
}

function searchToward(
  colour: string,
  target: string,
  backgrounds: readonly string[],
  minRatio: number,
): { hex: string; ratio: number } {
  const targetRatio = minContrastAgainst(target, backgrounds);
  if (targetRatio < minRatio) {
    return { hex: target, ratio: targetRatio };
  }

  let lo = 0;
  let hi = 1;
  let best = target;
  let bestRatio = targetRatio;
  for (let i = 0; i < 18; i++) {
    const mid = (lo + hi) / 2;
    const candidate = mixHex(target, colour, mid);
    const ratio = minContrastAgainst(candidate, backgrounds);
    if (ratio >= minRatio) {
      best = candidate;
      bestRatio = ratio;
      hi = mid;
    } else {
      lo = mid;
    }
  }
  return { hex: best, ratio: bestRatio };
}

/**
 * Adjusts `colour` toward white or black by the minimum amount required to
 * reach `minRatio` against every background in `backgrounds`. Preserves the
 * original hue when already compliant, and falls back to the opposite polarity
 * if the preferred direction cannot clear `minRatio`.
 */
export function clampForContrast(
  colour: string,
  backgrounds: readonly string[],
  minRatio: number,
  preferDirection: "lighter" | "darker" = "lighter",
): string {
  if (backgrounds.length === 0) return colour;
  if (minContrastAgainst(colour, backgrounds) >= minRatio) return colour;

  const firstTarget = preferDirection === "lighter" ? "#ffffff" : "#000000";
  const secondTarget = preferDirection === "lighter" ? "#000000" : "#ffffff";

  const first = searchToward(colour, firstTarget, backgrounds, minRatio);
  if (first.ratio >= minRatio) return first.hex;

  const second = searchToward(colour, secondTarget, backgrounds, minRatio);
  if (second.ratio >= minRatio) return second.hex;

  return first.ratio >= second.ratio ? first.hex : second.hex;
}

/**
 * Picks a solid foreground (`#ffffff`, `#120a24`, or `#000000`) guaranteed to
 * clear WCAG AA (4.5:1) against any solid `#rrggbb` background.
 */
export function bestOnColor(background: string): string {
  const whiteRatio = contrastRatio("#ffffff", background);
  const inkRatio = contrastRatio("#120a24", background);
  if (whiteRatio >= inkRatio && whiteRatio >= 4.5) return "#ffffff";
  if (inkRatio >= 4.5) return "#120a24";
  const blackRatio = contrastRatio("#000000", background);
  return whiteRatio >= blackRatio ? "#ffffff" : "#000000";
}

// WCAG 2.x relative luminance and contrast ratio calculations.
// Shared between styles/tokens.test.ts (build-time verification of built-in
// Arcane Dark and Arcane Light themes) and the runtime Theme Engine (ADR-0076).

const HEX6 = /^#[0-9a-f]{6}$/i;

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

import type { ThemeDraft } from "@gen/glyphoxa/management/v1/management_pb";
import {
  THEME_SCHEMA_VERSION,
  WALLPAPER_SURFACES,
  validateThemeManifest,
  type CustomThemeDefinition,
  type ThemeManifest,
  type WallpaperSurface,
} from "./schema";
import type { ThemeMode } from "./mode";

// Client-side helpers for AI Theme Drafts, Theme Studio live preview, and
// unsaved Theme Package (.json / .zip) exports (ADR-0076 §8, #876).

export interface DraftAsset {
  surface: WallpaperSurface;
  filename: string;
  contentType: string;
  data: Uint8Array;
  sha256?: string;
}

export interface ParsedThemeDraft {
  manifest: ThemeManifest;
  assets: DraftAsset[];
  warnings: string[];
  degradationHint: string;
  model: string;
  imageModel: string;
}

export const MAX_SVG_UPLOAD_BYTES = 512 * 1024;
export const MAX_RASTER_UPLOAD_BYTES = 4 * 1024 * 1024;

const ALLOWED_EXT_MIME: Record<string, string> = {
  ".svg": "image/svg+xml",
  ".webp": "image/webp",
  ".png": "image/png",
  ".jpg": "image/jpeg",
  ".jpeg": "image/jpeg",
};

export function isWallpaperSurface(value: string): value is WallpaperSurface {
  return (WALLPAPER_SURFACES as readonly string[]).includes(value);
}

/**
 * Safely parses a protobuf `ThemeDraft` into a validated `ThemeManifest` and
 * typed `DraftAsset[]`. Returns `null` if `manifestJson` is malformed or fails
 * strict schema-v1 validation.
 */
export function parseThemeDraft(draft: ThemeDraft): ParsedThemeDraft | null {
  let raw: unknown;
  try {
    raw = JSON.parse(draft.manifestJson);
  } catch {
    return null;
  }
  const checked = validateThemeManifest(raw);
  if (!checked.ok) return null;

  const assets: DraftAsset[] = [];
  for (const a of draft.assets) {
    if (!isWallpaperSurface(a.surface)) continue;
    assets.push({
      surface: a.surface,
      filename: a.filename,
      contentType: a.contentType || mimeForFilename(a.filename) || "application/octet-stream",
      data: a.data,
      sha256: a.sha256 || undefined,
    });
  }

  return {
    manifest: checked.value,
    assets,
    warnings: [...draft.warnings],
    degradationHint: draft.degradationHint,
    model: draft.model,
    imageModel: draft.imageModel,
  };
}

/** Returns the expected MIME type for an allowed wallpaper filename, or null. */
export function mimeForFilename(filename: string): string | null {
  const lower = filename.trim().toLowerCase();
  const dot = lower.lastIndexOf(".");
  if (dot < 0) return null;
  return ALLOWED_EXT_MIME[lower.slice(dot)] ?? null;
}

/** Returns the canonical extension (including dot) for an allowed wallpaper file, or null. */
export function extForFilename(filename: string): string | null {
  const lower = filename.trim().toLowerCase();
  const dot = lower.lastIndexOf(".");
  if (dot < 0) return null;
  const ext = lower.slice(dot);
  return ext in ALLOWED_EXT_MIME ? ext : null;
}

/**
 * Creates same-origin `blob:` object URLs for draft wallpaper assets so they
 * can be rendered strictly via `<img src="blob:...">` (never inline `<svg>`).
 * Callers MUST invoke the returned `revoke()` on draft change and unmount.
 */
export function createDraftAssetUrls(assets: readonly DraftAsset[]): {
  urls: Partial<Record<WallpaperSurface, string>>;
  revoke: () => void;
} {
  const urls: Partial<Record<WallpaperSurface, string>> = {};
  const created: string[] = [];
  if (typeof URL === "undefined" || typeof URL.createObjectURL !== "function") {
    return { urls, revoke: () => {} };
  }

  for (const asset of assets) {
    if (asset.data.byteLength === 0) continue;
    const copy = new Uint8Array(asset.data.byteLength);
    copy.set(asset.data);
    const blob = new Blob([copy], { type: asset.contentType || "application/octet-stream" });
    const objectUrl = URL.createObjectURL(blob);
    urls[asset.surface] = objectUrl;
    created.push(objectUrl);
  }

  return {
    urls,
    revoke: () => {
      if (typeof URL.revokeObjectURL !== "function") return;
      for (const u of created) {
        URL.revokeObjectURL(u);
      }
    },
  };
}

/** Wraps an unsaved Studio or Butler draft into a `CustomThemeDefinition` for `ThemeProvider.setLivePreview`. */
export function draftToCustomTheme(
  id: string,
  manifest: ThemeManifest,
  assetUrls?: Partial<Record<WallpaperSurface, string>>,
): CustomThemeDefinition {
  return {
    kind: "custom",
    id,
    manifest,
    isDraft: true,
    ...(assetUrls && Object.keys(assetUrls).length > 0 ? { assetUrls } : {}),
  };
}

/** Returns a WCAG-AA-compliant starter manifest for manual editing in Theme Studio. */
export function defaultStudioManifest(mode: ThemeMode = "dark"): ThemeManifest {
  if (mode === "light") {
    return {
      schema_version: THEME_SCHEMA_VERSION,
      name: "Custom Light Theme",
      description: "",
      mode: "light",
      seeds: {
        background: "#f5f3ef",
        foreground: "#1c1b22",
        primary: "#5b21b6",
        primaryForeground: "#ffffff",
        accent: "#9a3412",
      },
    };
  }
  return {
    schema_version: THEME_SCHEMA_VERSION,
    name: "Custom Dark Theme",
    description: "",
    mode: "dark",
    seeds: {
      background: "#13131b",
      foreground: "#f0eff4",
      primary: "#6d28d9",
      primaryForeground: "#ffffff",
      accent: "#e2b714",
    },
  };
}

/** Produces a filesystem-safe ASCII slug from a theme name. */
export function slugifyThemeName(name: string): string {
  const slug = name
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "");
  return slug || "theme";
}

// ── Pure-TS uncompressed (STORED) ZIP builder for unsaved draft export ──────

const CRC32_TABLE = (() => {
  const table = new Uint32Array(256);
  for (let i = 0; i < 256; i++) {
    let c = i;
    for (let j = 0; j < 8; j++) {
      c = (c & 1) !== 0 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    }
    table[i] = c >>> 0;
  }
  return table;
})();

function crc32(data: Uint8Array): number {
  let c = 0xffffffff;
  for (let i = 0; i < data.length; i++) {
    c = CRC32_TABLE[(c ^ data[i]!) & 0xff]! ^ (c >>> 8);
  }
  return (c ^ 0xffffffff) >>> 0;
}

interface ZipEntry {
  name: string;
  data: Uint8Array;
}

function buildStoredZip(entries: readonly ZipEntry[]): Uint8Array {
  const encoder = new TextEncoder();
  const prepared = entries.map((e) => ({
    nameBytes: encoder.encode(e.name),
    data: e.data,
    crc: crc32(e.data),
  }));

  let localSize = 0;
  let centralSize = 0;
  for (const e of prepared) {
    localSize += 30 + e.nameBytes.length + e.data.length;
    centralSize += 46 + e.nameBytes.length;
  }
  const totalSize = localSize + centralSize + 22;
  const out = new Uint8Array(totalSize);
  const view = new DataView(out.buffer);

  let offset = 0;
  const offsets: number[] = [];

  for (const e of prepared) {
    offsets.push(offset);
    view.setUint32(offset, 0x04034b50, true); // Local file header signature
    view.setUint16(offset + 4, 20, true); // Version needed (2.0)
    view.setUint16(offset + 6, 0x0800, true); // UTF-8 filename flag
    view.setUint16(offset + 8, 0, true); // Compression: STORED (0)
    view.setUint16(offset + 10, 0, true); // Mod time
    view.setUint16(offset + 12, 0, true); // Mod date
    view.setUint32(offset + 14, e.crc, true);
    view.setUint32(offset + 18, e.data.length, true);
    view.setUint32(offset + 22, e.data.length, true);
    view.setUint16(offset + 26, e.nameBytes.length, true);
    view.setUint16(offset + 28, 0, true); // Extra field length
    out.set(e.nameBytes, offset + 30);
    out.set(e.data, offset + 30 + e.nameBytes.length);
    offset += 30 + e.nameBytes.length + e.data.length;
  }

  const centralStart = offset;
  for (let i = 0; i < prepared.length; i++) {
    const e = prepared[i]!;
    view.setUint32(offset, 0x02014b50, true); // Central directory header signature
    view.setUint16(offset + 4, 20, true); // Version made by
    view.setUint16(offset + 6, 20, true); // Version needed
    view.setUint16(offset + 8, 0x0800, true); // UTF-8 filename flag
    view.setUint16(offset + 10, 0, true); // Compression: STORED
    view.setUint16(offset + 12, 0, true);
    view.setUint16(offset + 14, 0, true);
    view.setUint32(offset + 16, e.crc, true);
    view.setUint32(offset + 20, e.data.length, true);
    view.setUint32(offset + 24, e.data.length, true);
    view.setUint16(offset + 28, e.nameBytes.length, true);
    view.setUint16(offset + 30, 0, true);
    view.setUint16(offset + 32, 0, true);
    view.setUint16(offset + 34, 0, true);
    view.setUint16(offset + 36, 0, true);
    view.setUint32(offset + 38, 0, true);
    view.setUint32(offset + 42, offsets[i]!, true);
    out.set(e.nameBytes, offset + 46);
    offset += 46 + e.nameBytes.length;
  }

  view.setUint32(offset, 0x06054b50, true); // End of central directory signature
  view.setUint16(offset + 4, 0, true);
  view.setUint16(offset + 6, 0, true);
  view.setUint16(offset + 8, prepared.length, true);
  view.setUint16(offset + 10, prepared.length, true);
  view.setUint32(offset + 12, centralSize, true);
  view.setUint32(offset + 16, centralStart, true);
  view.setUint16(offset + 20, 0, true);

  return out;
}

/**
 * Packages an unsaved Theme Studio draft into a downloadable Theme Package:
 * standalone `.json` for color-only themes, or `.zip` (`theme.json` +
 * `assets/<filename>`) when wallpaper assets are attached.
 */
export function buildThemePackageDownload(
  manifest: ThemeManifest,
  assets: readonly DraftAsset[],
): { data: Uint8Array; filename: string; contentType: string } {
  const slug = slugifyThemeName(manifest.name);
  const manifestBytes = new TextEncoder().encode(JSON.stringify(manifest, null, 2) + "\n");

  const referencedAssets: ZipEntry[] = [];
  if (manifest.wallpapers) {
    for (const surface of WALLPAPER_SURFACES) {
      const cfg = manifest.wallpapers[surface];
      if (!cfg) continue;
      const asset = assets.find((a) => a.surface === surface);
      if (!asset) continue;
      referencedAssets.push({ name: cfg.src, data: asset.data });
    }
  }

  if (referencedAssets.length === 0) {
    return {
      data: manifestBytes,
      filename: `${slug}.json`,
      contentType: "application/json",
    };
  }

  const zipBytes = buildStoredZip([{ name: "theme.json", data: manifestBytes }, ...referencedAssets]);
  return {
    data: zipBytes,
    filename: `${slug}.zip`,
    contentType: "application/zip",
  };
}

import type {
  Campaign,
  GuestWorkspace,
  Theme as ProtoTheme,
} from "@gen/glyphoxa/management/v1/management_pb";
import {
  BUILTIN_THEMES,
  WALLPAPER_SURFACES,
  isBuiltinThemeId,
  validateThemeManifest,
  type CustomThemeDefinition,
  type ThemeDefinition,
  type WallpaperSurface,
} from "./schema";

// Proto <-> Runtime Theme Engine bridge and guarded wallpaper URL builder
// (ADR-0076 §§5–6, #874).

export interface ThemeAssetURLOptions {
  /** Campaign UUID — required for Campaign Guests (`?campaign=<id>`). */
  campaignId?: string;
  /** Optional cache-busting token (e.g. sha256 prefix) when asset changes. */
  version?: string;
}

/**
 * Builds the guarded wallpaper byte-mount URL for one Theme surface
 * (`GET /api/v1/themes/{themeId}/assets/{surface}`).
 *
 * Follows Glyphoxa's byte-URL convention (`web/src/screens/byteURLs.test.ts`):
 * carries `?campaign=<id>` when scoped to a Campaign so Campaign Guests pass
 * host-Campaign authorization.
 */
export function themeAssetURL(
  themeId: string,
  surface: WallpaperSurface,
  opts: ThemeAssetURLOptions = {},
): string {
  const base = `/api/v1/themes/${encodeURIComponent(themeId)}/assets/${encodeURIComponent(surface)}`;
  const params: string[] = [];
  if (opts.version) params.push(`v=${encodeURIComponent(opts.version)}`);
  if (opts.campaignId) params.push(`campaign=${encodeURIComponent(opts.campaignId)}`);
  return params.length > 0 ? `${base}?${params.join("&")}` : base;
}

function isSurface(value: string): value is WallpaperSurface {
  return (WALLPAPER_SURFACES as readonly string[]).includes(value);
}

/**
 * Converts a ConnectRPC `Theme` proto message into a runtime
 * `CustomThemeDefinition`, wiring each stored asset surface to its guarded
 * byte-mount URL. Returns `null` if the stored manifest fails validation.
 */
export function protoThemeToDefinition(
  pb: ProtoTheme | undefined,
  opts?: { campaignId?: string },
): CustomThemeDefinition | null {
  if (!pb || !pb.id || !pb.manifestJson) return null;
  let parsed: unknown;
  try {
    parsed = JSON.parse(pb.manifestJson);
  } catch {
    return null;
  }
  const validated = validateThemeManifest(parsed);
  if (!validated.ok) return null;

  const assetUrls: Partial<Record<WallpaperSurface, string>> = {};
  for (const asset of pb.assets) {
    if (!isSurface(asset.surface)) continue;
    assetUrls[asset.surface] = themeAssetURL(pb.id, asset.surface, {
      campaignId: opts?.campaignId,
      version: asset.sha256 ? asset.sha256.slice(0, 12) : undefined,
    });
  }

  return {
    kind: "custom",
    id: pb.id,
    manifest: validated.value,
    ...(Object.keys(assetUrls).length > 0 ? { assetUrls } : {}),
  };
}

/**
 * Resolves the signed-in user's Personal default Theme from `GetCurrentUser`
 * (`default_theme_id` + `default_theme`).
 */
export function resolveUserPersonalTheme(user: {
  defaultThemeId?: string;
  defaultTheme?: ProtoTheme;
}): ThemeDefinition | null {
  if (user.defaultTheme) {
    const custom = protoThemeToDefinition(user.defaultTheme);
    if (custom) return custom;
  }
  if (user.defaultThemeId && isBuiltinThemeId(user.defaultThemeId)) {
    return BUILTIN_THEMES[user.defaultThemeId];
  }
  return null;
}

/**
 * Resolves the active Campaign's bound Theme from either the Campaign Guest's
 * bootstrap `GuestWorkspace` or the GM's `GetActiveCampaign` read.
 */
export function resolveCampaignTheme(opts: {
  guest?: Pick<GuestWorkspace, "campaignId" | "theme">;
  campaign?: Pick<Campaign, "id" | "theme">;
}): ThemeDefinition | null {
  if (opts.guest) {
    return protoThemeToDefinition(opts.guest.theme, { campaignId: opts.guest.campaignId });
  }
  if (opts.campaign?.theme) {
    return protoThemeToDefinition(opts.campaign.theme, { campaignId: opts.campaign.id });
  }
  return null;
}

/**
 * Extracts a 5-colour preview swatch array `[background, card, primary, accent,
 * foreground]` from a `ThemeDefinition` for Theme Library cards and pickers.
 */
export function themeSwatches(theme: ThemeDefinition): readonly [string, string, string, string, string] {
  if (theme.kind === "builtin") {
    return theme.mode === "light"
      ? ["#f7f5fc", "#ffffff", "#6835dc", "#00698c", "#1d1133"]
      : ["#1d1133", "#241541", "#9059ff", "#00ddff", "#f0f0f4"];
  }
  const { seeds, overrides } = theme.manifest;
  return [
    seeds.background,
    overrides?.card ?? seeds.background,
    seeds.primary,
    seeds.accent,
    seeds.foreground,
  ];
}

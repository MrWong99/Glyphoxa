import { useEffect, useId, useMemo, useRef, useState, type ChangeEvent } from "react";
import { createConnectQueryKey, useMutation } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { Download, Eye, EyeOff, RefreshCw, Sparkles, Trash2, Upload, Wand2 } from "lucide-react";
import { toast } from "sonner";

import {
  AuthService,
  CampaignService,
  type ThemeDraft,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Alert } from "./ui/Alert";
import { Badge } from "./ui/Badge";
import { Button } from "./ui/Button";
import { Dialog } from "./ui/Dialog";
import { Input } from "./ui/Input";
import { SegmentedControl } from "./ui/SegmentedControl";
import { Textarea } from "./ui/Textarea";
import { SwatchStrip } from "./AppearanceDialog";
import { useI18n, type MessageKey } from "@/i18n";
import { errorMessage } from "@/lib/connectError";
import {
  MAX_RASTER_UPLOAD_BYTES,
  MAX_SVG_UPLOAD_BYTES,
  WALLPAPER_SURFACES,
  buildThemePackageDownload,
  createDraftAssetUrls,
  defaultStudioManifest,
  draftToCustomTheme,
  evaluateThemeContrast,
  extForFilename,
  isReservedThemeName,
  mimeForFilename,
  normalizeHex,
  parseThemeDraft,
  protoThemeToDefinition,
  repairCoreSeeds,
  useTheme,
  type ContrastCheck,
  type DraftAsset,
  type ThemeManifest,
  type ThemeSeeds,
  type WallpaperSurface,
  type WallpaperVeil,
} from "@/lib/theme";

import "./themeStudio.css";

// Theme Studio modal (ADR-0076 §8, #876).
//
// GM / Tenant Member only (never exposed to Campaign Guests). Generates
// draft Themes via CampaignService.GenerateTheme, supports iterative prompt
// refinement (`baseManifestJson`), local wallpaper uploads, live WCAG AA
// contrast inspection + one-click repair, live preview via ThemeProvider with
// properly revoked `blob:` object URLs, and explicit save/export actions.
// Zero DB or blob writes occur until the user explicitly clicks a Save button.

const STUDIO_PREVIEW_ID = "__theme_studio_preview__";
const MAX_PROMPT_RUNES = 2000;

type StudioModeOption = "auto" | "dark" | "light";
type StudioWallpaperOption = "none" | "svg" | "raster" | "upload";
type SaveTarget = "library" | "default" | "campaign";

const SEED_FIELDS: ReadonlyArray<{ key: keyof ThemeSeeds; labelKey: MessageKey }> = [
  { key: "background", labelKey: "theme.studioSeedBackground" },
  { key: "foreground", labelKey: "theme.studioSeedForeground" },
  { key: "primary", labelKey: "theme.studioSeedPrimary" },
  { key: "primaryForeground", labelKey: "theme.studioSeedPrimaryForeground" },
  { key: "accent", labelKey: "theme.studioSeedAccent" },
];

const SURFACE_LABEL_KEYS: Record<WallpaperSurface, MessageKey> = {
  app: "theme.studioSurfaceApp",
  session: "theme.studioSurfaceSession",
  planning: "theme.studioSurfacePlanning",
};

const CONTRAST_LABEL_KEYS: Record<ContrastCheck["id"], MessageKey> = {
  "foreground-on-background": "theme.studioContrastFgBg",
  "foreground-on-card": "theme.studioContrastFgCard",
  "foreground-on-overlay": "theme.studioContrastFgOverlay",
  "primaryForeground-on-primary": "theme.studioContrastPrimary",
};

function triggerDownload(data: Uint8Array, filename: string, contentType: string): void {
  if (typeof URL === "undefined" || typeof URL.createObjectURL !== "function") return;
  const copy = new Uint8Array(data.byteLength);
  copy.set(data);
  const blob = new Blob([copy], { type: contentType || "application/octet-stream" });
  const href = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = href;
  a.download = filename;
  a.style.display = "none";
  document.body.appendChild(a);
  a.click();
  a.remove();
  window.setTimeout(() => URL.revokeObjectURL(href), 60_000);
}

export interface ThemeStudioDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** Active campaign ID, enabling campaign-aware generation and "Save & set as campaign theme". */
  campaignId?: string;
  /** Optional pre-loaded AI draft (e.g. opened from Butler's ThemeDraftCard). */
  initialDraft?: ThemeDraft | null;
}

export function ThemeStudioDialog({
  open,
  onOpenChange,
  campaignId,
  initialDraft,
}: ThemeStudioDialogProps) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const {
    livePreview,
    setLivePreview,
    clearLivePreview,
    setPersonalTheme,
    setCampaignTheme,
  } = useTheme();

  const [prompt, setPrompt] = useState("");
  const [modeOpt, setModeOpt] = useState<StudioModeOption>("auto");
  const [wallpaperOpt, setWallpaperOpt] = useState<StudioWallpaperOption>("none");
  const [surfaces, setSurfaces] = useState<WallpaperSurface[]>(["app"]);

  const [manifest, setManifest] = useState<ThemeManifest | null>(null);
  const [assets, setAssets] = useState<DraftAsset[]>([]);
  const [warnings, setWarnings] = useState<string[]>([]);
  const [degradationHint, setDegradationHint] = useState("");
  const [inlineError, setInlineError] = useState<string | null>(null);
  const [hexDrafts, setHexDrafts] = useState<Partial<Record<keyof ThemeSeeds, string>>>({});
  const [previewActive, setPreviewActive] = useState(false);
  const [savingTarget, setSavingTarget] = useState<SaveTarget | null>(null);

  const uploadInputRefs = useRef<Partial<Record<WallpaperSurface, HTMLInputElement | null>>>({});
  const studioPreviewOwnedRef = useRef(false);
  const promptId = useId();

  // Create and cleanly revoke same-origin `blob:` object URLs whenever draft
  // assets change or the dialog unmounts.
  const [assetUrls, setAssetUrls] = useState<Partial<Record<WallpaperSurface, string>>>({});
  useEffect(() => {
    const bundle = createDraftAssetUrls(assets);
    setAssetUrls(bundle.urls);
    return () => bundle.revoke();
  }, [assets]);

  // Hydrate or reset local state when the dialog opens/closes or initialDraft changes.
  useEffect(() => {
    if (!open) {
      if (studioPreviewOwnedRef.current) {
        studioPreviewOwnedRef.current = false;
        clearLivePreview();
      }
      setPreviewActive(false);
      return;
    }
    setInlineError(null);
    setHexDrafts({});
    setSavingTarget(null);
    setPrompt("");
    if (initialDraft) {
      const parsed = parseThemeDraft(initialDraft);
      if (parsed) {
        setManifest(parsed.manifest);
        setAssets(parsed.assets);
        setWarnings(parsed.warnings);
        setDegradationHint(parsed.degradationHint);
        setModeOpt(parsed.manifest.mode);
        const existingSurfaces = parsed.assets.map((a) => a.surface);
        if (existingSurfaces.length > 0) {
          setSurfaces(existingSurfaces);
          const isSvg = parsed.assets.every((a) => a.contentType === "image/svg+xml");
          setWallpaperOpt(isSvg ? "svg" : "raster");
        } else {
          setWallpaperOpt("none");
          setSurfaces(["app"]);
        }
        return;
      }
    }
    setManifest(null);
    setAssets([]);
    setWarnings([]);
    setDegradationHint("");
    setModeOpt("auto");
    setWallpaperOpt("none");
    setSurfaces(["app"]);
  }, [open, initialDraft, clearLivePreview]);

  // Clear live preview on unmount if Studio still owns it.
  useEffect(() => {
    return () => {
      if (studioPreviewOwnedRef.current) {
        studioPreviewOwnedRef.current = false;
        clearLivePreview();
      }
    };
  }, [clearLivePreview]);

  // Sync previewActive if the user dismisses preview externally via ThemePreviewBanner.
  useEffect(() => {
    if (previewActive && livePreview?.id !== STUDIO_PREVIEW_ID) {
      studioPreviewOwnedRef.current = false;
      setPreviewActive(false);
    }
  }, [previewActive, livePreview]);

  // Push live manifest & blob URL updates into ThemeProvider while preview is on.
  useEffect(() => {
    if (!open || !previewActive || !manifest) return;
    studioPreviewOwnedRef.current = true;
    setLivePreview(draftToCustomTheme(STUDIO_PREVIEW_ID, manifest, assetUrls));
  }, [open, previewActive, manifest, assetUrls, setLivePreview]);

  const generateMut = useMutation(CampaignService.method.generateTheme);
  const createMut = useMutation(CampaignService.method.createTheme);
  const setDefaultMut = useMutation(CampaignService.method.setUserDefaultTheme);
  const setCampaignMut = useMutation(CampaignService.method.setCampaignTheme);

  const contrast = useMemo(() => (manifest ? evaluateThemeContrast(manifest) : null), [manifest]);
  const nameInvalid = manifest !== null && (manifest.name.trim() === "" || isReservedThemeName(manifest.name));
  const canSave = manifest !== null && !nameInvalid && (contrast?.valid ?? false) && savingTarget === null;

  const invalidateThemes = () => {
    void queryClient.invalidateQueries({
      queryKey: createConnectQueryKey({ schema: CampaignService.method.listThemes, cardinality: "finite" }),
    });
  };
  const invalidateCurrentUser = () => {
    void queryClient.invalidateQueries({
      queryKey: createConnectQueryKey({ schema: AuthService.method.getCurrentUser, cardinality: "finite" }),
    });
  };
  const invalidateActiveCampaign = () => {
    void queryClient.invalidateQueries({
      queryKey: createConnectQueryKey({ schema: CampaignService.method.getActiveCampaign, cardinality: "finite" }),
    });
  };

  const runGenerate = async (opts: {
    refine: boolean;
    wallpaperModeOverride?: "none" | "svg" | "raster";
    promptFallback?: string;
  }) => {
    const trimmed = (prompt.trim() || opts.promptFallback?.trim() || "").trim();
    if (!trimmed) return;
    setInlineError(null);
    const effectiveWallpaperMode =
      opts.wallpaperModeOverride ?? (wallpaperOpt === "upload" ? "none" : wallpaperOpt);
    const requestedSurfaces =
      effectiveWallpaperMode === "none" ? [] : surfaces.length > 0 ? surfaces : (["app"] as WallpaperSurface[]);
    const baseManifestJson = opts.refine && manifest ? JSON.stringify(manifest) : "";

    try {
      const res = await generateMut.mutateAsync({
        prompt: trimmed,
        baseManifestJson,
        mode: modeOpt,
        wallpaperMode: effectiveWallpaperMode,
        surfaces: requestedSurfaces,
        campaignId: campaignId ?? "",
      });
      if (!res.draft) {
        setInlineError(t("theme.studioGenerateError", { message: "empty response" }));
        return;
      }
      const parsed = parseThemeDraft(res.draft);
      if (!parsed) {
        setInlineError(t("theme.studioGenerateError", { message: "invalid theme manifest" }));
        return;
      }
      setManifest(parsed.manifest);
      setAssets(parsed.assets);
      setWarnings(parsed.warnings);
      setDegradationHint(parsed.degradationHint);
      setHexDrafts({});
      if (opts.wallpaperModeOverride) {
        setWallpaperOpt(opts.wallpaperModeOverride);
      }
    } catch (err) {
      setInlineError(t("theme.studioGenerateError", { message: errorMessage(err) }));
    }
  };

  const toggleSurface = (surface: WallpaperSurface) => {
    setSurfaces((prev) => {
      if (prev.includes(surface)) {
        if (prev.length === 1) return prev; // keep at least one target surface
        return prev.filter((s) => s !== surface);
      }
      return [...prev, surface];
    });
  };

  const updateSeed = (key: keyof ThemeSeeds, value: string) => {
    const normalized = normalizeHex(value);
    if (!normalized) return;
    setManifest((prev) =>
      prev
        ? {
            ...prev,
            seeds: {
              ...prev.seeds,
              [key]: normalized,
            },
          }
        : prev,
    );
  };

  const handleHexInputChange = (key: keyof ThemeSeeds, raw: string) => {
    setHexDrafts((prev) => ({ ...prev, [key]: raw }));
    const normalized = normalizeHex(raw);
    if (normalized) {
      updateSeed(key, normalized);
    }
  };

  const handleUploadWallpaper = async (surface: WallpaperSurface, e: ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    e.target.value = "";
    if (!file) return;
    setInlineError(null);

    const ext = extForFilename(file.name);
    const mime = mimeForFilename(file.name);
    if (!ext || !mime) {
      setInlineError(t("theme.studioUploadInvalidType"));
      return;
    }

    const limitBytes = ext === ".svg" ? MAX_SVG_UPLOAD_BYTES : MAX_RASTER_UPLOAD_BYTES;
    if (file.size > limitBytes) {
      setInlineError(t("theme.studioUploadTooLarge", { limit: ext === ".svg" ? "512 KiB" : "4 MiB" }));
      return;
    }

    const buf = await file.arrayBuffer();
    const data = new Uint8Array(buf);
    const canonicalName = `${surface}${ext}`;

    setAssets((prev) => [
      ...prev.filter((a) => a.surface !== surface),
      {
        surface,
        filename: canonicalName,
        contentType: mime,
        data,
      },
    ]);

    setManifest((prev) => {
      const base = prev ?? defaultStudioManifest(modeOpt === "light" ? "light" : "dark");
      return {
        ...base,
        wallpapers: {
          ...base.wallpapers,
          [surface]: {
            src: `assets/${canonicalName}`,
            rendering: base.wallpapers?.[surface]?.rendering ?? "auto",
            opacity: base.wallpapers?.[surface]?.opacity ?? 0.55,
            veil: base.wallpapers?.[surface]?.veil ?? "medium",
          },
        },
      };
    });
  };

  const updateWallpaperConfig = (
    surface: WallpaperSurface,
    patch: { opacity?: number; veil?: WallpaperVeil },
  ) => {
    setManifest((prev) => {
      if (!prev?.wallpapers?.[surface]) return prev;
      return {
        ...prev,
        wallpapers: {
          ...prev.wallpapers,
          [surface]: {
            ...prev.wallpapers[surface],
            ...patch,
          },
        },
      };
    });
  };

  const removeWallpaperSurface = (surface: WallpaperSurface) => {
    setAssets((prev) => prev.filter((a) => a.surface !== surface));
    setManifest((prev) => {
      if (!prev?.wallpapers) return prev;
      const nextWallpapers = { ...prev.wallpapers };
      delete nextWallpapers[surface];
      const remaining = Object.keys(nextWallpapers).length > 0 ? nextWallpapers : undefined;
      return {
        ...prev,
        wallpapers: remaining,
      };
    });
  };

  const toggleLivePreview = () => {
    if (!manifest) return;
    if (previewActive) {
      studioPreviewOwnedRef.current = false;
      setPreviewActive(false);
      clearLivePreview();
    } else {
      studioPreviewOwnedRef.current = true;
      setPreviewActive(true);
      setLivePreview(draftToCustomTheme(STUDIO_PREVIEW_ID, manifest, assetUrls));
    }
  };

  const handleExport = () => {
    if (!manifest) return;
    const pkg = buildThemePackageDownload(manifest, assets);
    triggerDownload(pkg.data, pkg.filename, pkg.contentType);
  };

  const handleSave = async (target: SaveTarget) => {
    if (!manifest || !canSave) return;
    setInlineError(null);
    setSavingTarget(target);

    try {
      const uploads = [];
      if (manifest.wallpapers) {
        for (const surface of WALLPAPER_SURFACES) {
          if (!manifest.wallpapers[surface]) continue;
          const asset = assets.find((a) => a.surface === surface);
          if (!asset) continue;
          uploads.push({
            surface: asset.surface,
            filename: asset.filename,
            data: asset.data,
          });
        }
      }

      const createdRes = await createMut.mutateAsync({
        manifestJson: JSON.stringify(manifest),
        assets: uploads,
      });
      const created = createdRes.theme;
      if (!created) {
        throw new Error("theme was not returned");
      }
      // Refresh library immediately so a subsequent default/campaign assignment
      // error never leaves the newly created theme invisible in the library.
      invalidateThemes();

      if (target === "default") {
        const res = await setDefaultMut.mutateAsync({ themeId: created.id });
        const def = protoThemeToDefinition(res.defaultTheme ?? created);
        if (def) setPersonalTheme(def);
        invalidateCurrentUser();
        toast.success(t("theme.studioSavedDefault", { name: created.name }));
      } else if (target === "campaign" && campaignId) {
        const res = await setCampaignMut.mutateAsync({ campaignId, themeId: created.id });
        const def = protoThemeToDefinition(res.campaign?.theme ?? created, { campaignId });
        if (def) setCampaignTheme(def);
        invalidateActiveCampaign();
        toast.success(t("theme.studioSavedCampaign", { name: created.name }));
      } else {
        toast.success(t("theme.studioSavedLibrary", { name: created.name }));
      }

      if (studioPreviewOwnedRef.current) {
        studioPreviewOwnedRef.current = false;
        clearLivePreview();
      }
      setPreviewActive(false);
      onOpenChange(false);
    } catch (err) {
      setInlineError(t("theme.studioSaveError", { message: errorMessage(err) }));
    } finally {
      setSavingTarget(null);
    }
  };

  const previewDefinition = useMemo(
    () => (manifest ? draftToCustomTheme(STUDIO_PREVIEW_ID, manifest, assetUrls) : null),
    [manifest, assetUrls],
  );

  const configuredSurfaces = useMemo(
    () =>
      manifest?.wallpapers
        ? WALLPAPER_SURFACES.filter((s) => Boolean(manifest.wallpapers?.[s]))
        : [],
    [manifest],
  );

  const busy = generateMut.isPending || savingTarget !== null;

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next && studioPreviewOwnedRef.current) {
          studioPreviewOwnedRef.current = false;
          clearLivePreview();
          setPreviewActive(false);
        }
        onOpenChange(next);
      }}
      size="lg"
      title={t("theme.studioTitle")}
      description={t("theme.studioDesc")}
    >
      <div className="gx-studio">
        {inlineError && <Alert tone="danger">{inlineError}</Alert>}

        {/* ── 1. Prompt & Generation Controls ─────────────────────────────── */}
        <section className="gx-studio__section">
          <Textarea
            id={promptId}
            label={t("theme.studioPromptLabel")}
            value={prompt}
            onChange={(e) => setPrompt(e.target.value)}
            maxLength={MAX_PROMPT_RUNES}
            rows={3}
            placeholder={
              manifest ? t("theme.studioPromptRefinePlaceholder") : t("theme.studioPromptPlaceholder")
            }
          />

          <div className="gx-studio__controls-grid">
            <div className="gx-studio__control">
              <span className="gx-studio__control-label">{t("theme.studioModeLabel")}</span>
              <SegmentedControl<StudioModeOption>
                label={t("theme.studioModeLabel")}
                size="sm"
                value={modeOpt}
                onChange={setModeOpt}
                options={[
                  { value: "auto", label: t("theme.studioModeAuto") },
                  { value: "dark", label: t("theme.modeDark") },
                  { value: "light", label: t("theme.modeLight") },
                ]}
              />
            </div>

            <div className="gx-studio__control">
              <span className="gx-studio__control-label">{t("theme.studioWallpaperLabel")}</span>
              <SegmentedControl<StudioWallpaperOption>
                label={t("theme.studioWallpaperLabel")}
                size="sm"
                value={wallpaperOpt}
                onChange={setWallpaperOpt}
                options={[
                  { value: "none", label: t("theme.studioWallpaperNone") },
                  { value: "svg", label: t("theme.studioWallpaperSvg") },
                  { value: "raster", label: t("theme.studioWallpaperRaster") },
                  { value: "upload", label: t("theme.studioWallpaperUpload") },
                ]}
              />
            </div>
          </div>

          {(wallpaperOpt === "svg" || wallpaperOpt === "raster") && (
            <div className="gx-studio__control">
              <span className="gx-studio__control-label">{t("theme.studioSurfacesLabel")}</span>
              <div className="gx-studio__surfaces" role="group" aria-label={t("theme.studioSurfacesLabel")}>
                {WALLPAPER_SURFACES.map((surface) => (
                  <label key={surface} className="gx-studio__surface-check">
                    <input
                      type="checkbox"
                      checked={surfaces.includes(surface)}
                      onChange={() => toggleSurface(surface)}
                    />
                    <span>{t(SURFACE_LABEL_KEYS[surface])}</span>
                  </label>
                ))}
              </div>
            </div>
          )}

          {wallpaperOpt === "upload" && (
            <div className="gx-studio__control">
              <span className="gx-studio__control-label">{t("theme.studioWallpapersTitle")}</span>
              <div className="gx-studio__upload-grid">
                {WALLPAPER_SURFACES.map((surface) => (
                  <div key={surface}>
                    <input
                      ref={(el) => {
                        uploadInputRefs.current[surface] = el;
                      }}
                      type="file"
                      accept=".svg,.webp,.png,.jpg,.jpeg,image/svg+xml,image/webp,image/png,image/jpeg"
                      className="gx-studio__file-input"
                      aria-label={t("theme.studioUploadSurface", { surface: t(SURFACE_LABEL_KEYS[surface]) })}
                      onChange={(e) => void handleUploadWallpaper(surface, e)}
                    />
                    <Button
                      type="button"
                      size="sm"
                      variant="secondary"
                      iconStart={<Upload />}
                      onClick={() => uploadInputRefs.current[surface]?.click()}
                    >
                      {t("theme.studioUploadSurface", { surface: t(SURFACE_LABEL_KEYS[surface]) })}
                    </Button>
                  </div>
                ))}
              </div>
            </div>
          )}

          <div className="gx-studio__gen-actions">
            {manifest ? (
              <>
                <Button
                  type="button"
                  variant="primary"
                  size="sm"
                  iconStart={<Sparkles />}
                  loading={generateMut.isPending}
                  disabled={busy || prompt.trim() === ""}
                  onClick={() => void runGenerate({ refine: true })}
                >
                  {generateMut.isPending ? t("theme.studioRefining") : t("theme.studioRefine")}
                </Button>
                <Button
                  type="button"
                  variant="secondary"
                  size="sm"
                  iconStart={<RefreshCw />}
                  disabled={busy || prompt.trim() === ""}
                  onClick={() => void runGenerate({ refine: false })}
                >
                  {t("theme.studioStartFresh")}
                </Button>
              </>
            ) : (
              <>
                <Button
                  type="button"
                  variant="primary"
                  size="sm"
                  iconStart={<Sparkles />}
                  loading={generateMut.isPending}
                  disabled={busy || prompt.trim() === ""}
                  onClick={() => void runGenerate({ refine: false })}
                >
                  {generateMut.isPending ? t("theme.studioGenerating") : t("theme.studioGenerate")}
                </Button>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  disabled={busy}
                  onClick={() => {
                    setManifest(defaultStudioManifest(modeOpt === "light" ? "light" : "dark"));
                    setAssets([]);
                    setWarnings([]);
                    setDegradationHint("");
                  }}
                >
                  {t("theme.studioManualStart")}
                </Button>
              </>
            )}
          </div>

          {degradationHint && (
            <Alert tone="warning">
              <div>
                <span>{degradationHint}</span>
                <div className="gx-studio__degrade-actions">
                  <Button
                    type="button"
                    size="sm"
                    variant="secondary"
                    disabled={busy || (prompt.trim() === "" && !manifest)}
                    onClick={() =>
                      void runGenerate({
                        refine: Boolean(manifest),
                        wallpaperModeOverride: "svg",
                        promptFallback: manifest ? `${manifest.name} ${manifest.description ?? ""}` : undefined,
                      })
                    }
                  >
                    {t("theme.studioFallbackSvg")}
                  </Button>
                  <Button
                    type="button"
                    size="sm"
                    variant="ghost"
                    disabled={busy}
                    onClick={() => {
                      setDegradationHint("");
                      setWallpaperOpt("none");
                    }}
                  >
                    {t("theme.studioFallbackColorOnly")}
                  </Button>
                </div>
              </div>
            </Alert>
          )}

          {warnings.length > 0 && (
            <Alert tone="info">
              {warnings.join(" ")}
            </Alert>
          )}
        </section>

        {/* ── 2. Draft Fine-Tuning, Contrast & Wallpapers ─────────────────── */}
        {manifest && contrast && (
          <section className="gx-studio__section">
            <div className="gx-studio__section-head">
              <div className="gx-theme-row__title-line">
                <h3 className="gx-studio__section-title">{t("theme.studioSectionDraft")}</h3>
                <Badge size="sm" variant="neutral">
                  {manifest.mode === "light" ? t("theme.modeLight") : t("theme.modeDark")}
                </Badge>
                {previewDefinition && <SwatchStrip theme={previewDefinition} />}
              </div>
              <Button
                type="button"
                size="sm"
                variant={previewActive ? "primary" : "secondary"}
                iconStart={previewActive ? <EyeOff /> : <Eye />}
                onClick={toggleLivePreview}
              >
                {previewActive ? t("theme.studioStopPreview") : t("theme.studioPreviewLive")}
              </Button>
            </div>

            <div className="gx-studio__identity">
              <Input
                label={t("theme.studioNameLabel")}
                value={manifest.name}
                maxLength={80}
                error={nameInvalid ? t("theme.studioNameError") : null}
                onChange={(e) => setManifest({ ...manifest, name: e.target.value })}
              />
              <Input
                label={t("theme.studioDescLabel")}
                value={manifest.description ?? ""}
                maxLength={500}
                onChange={(e) =>
                  setManifest({
                    ...manifest,
                    description: e.target.value || undefined,
                  })
                }
              />
            </div>

            {/* 5 Core Color Seeds */}
            <div className="gx-studio__control">
              <span className="gx-studio__control-label">{t("theme.studioSeedsTitle")}</span>
              <div className="gx-studio__seeds">
                {SEED_FIELDS.map(({ key, labelKey }) => {
                  const seedLabel = t(labelKey);
                  const currentHex = manifest.seeds[key];
                  const draftText = hexDrafts[key] ?? currentHex;
                  return (
                    <div key={key} className="gx-studio__seed">
                      <span className="gx-studio__seed-label">{seedLabel}</span>
                      <div className="gx-studio__seed-inputs">
                        <input
                          type="color"
                          className="gx-studio__color-picker"
                          aria-label={seedLabel}
                          value={currentHex}
                          onChange={(e) => {
                            setHexDrafts((prev) => ({ ...prev, [key]: e.target.value }));
                            updateSeed(key, e.target.value);
                          }}
                        />
                        <input
                          type="text"
                          className="gx-input gx-studio__hex-input"
                          aria-label={`${seedLabel} hex`}
                          value={draftText}
                          onChange={(e) => handleHexInputChange(key, e.target.value)}
                          onBlur={() =>
                            setHexDrafts((prev) => {
                              const next = { ...prev };
                              delete next[key];
                              return next;
                            })
                          }
                        />
                      </div>
                    </div>
                  );
                })}
              </div>
            </div>

            {/* Live WCAG 2.x AA Contrast Badges & Auto-Repair */}
            <div className="gx-studio__control">
              <div className="gx-studio__section-head">
                <span className="gx-studio__control-label">{t("theme.studioContrastTitle")}</span>
                {!contrast.valid && (
                  <Button
                    type="button"
                    size="sm"
                    variant="secondary"
                    iconStart={<Wand2 />}
                    onClick={() => {
                      setHexDrafts({});
                      setManifest((prev) => (prev ? repairCoreSeeds(prev) : prev));
                    }}
                  >
                    {t("theme.studioAutoRepair")}
                  </Button>
                )}
              </div>
              <div className="gx-studio__contrast-list" data-testid="studio-contrast-list">
                {contrast.checks.map((chk) => (
                  <span key={chk.id} className="gx-studio__contrast-item">
                    <span>{t(CONTRAST_LABEL_KEYS[chk.id])}</span>
                    <Badge size="sm" variant={chk.passes ? "success" : "danger"}>
                      {chk.passes
                        ? t("theme.studioContrastPass", { ratio: chk.ratio.toFixed(1) })
                        : t("theme.studioContrastFail", { ratio: chk.ratio.toFixed(1) })}
                    </Badge>
                  </span>
                ))}
              </div>
              {!contrast.valid && <p className="gx-studio__hint">{t("theme.studioContrastBlocking")}</p>}
            </div>

            {/* Wallpaper thumbnails + opacity / veil controls */}
            {configuredSurfaces.length > 0 && (
              <div className="gx-studio__control">
                <span className="gx-studio__control-label">{t("theme.studioWallpapersTitle")}</span>
                <div className="gx-studio__wallpapers">
                  {configuredSurfaces.map((surface) => {
                    const cfg = manifest.wallpapers?.[surface];
                    if (!cfg) return null;
                    const thumbUrl = assetUrls[surface];
                    const opacity = cfg.opacity ?? 1;
                    const veil: WallpaperVeil = cfg.veil ?? "medium";
                    const surfaceLabel = t(SURFACE_LABEL_KEYS[surface]);
                    return (
                      <div key={surface} className="gx-studio__wallpaper-row">
                        {thumbUrl && (
                          <img
                            src={thumbUrl}
                            alt={t("theme.draftWallpaperAlt", { name: manifest.name, surface: surfaceLabel })}
                            className="gx-studio__wallpaper-thumb"
                          />
                        )}
                        <div className="gx-studio__wallpaper-controls">
                          <div className="gx-studio__wallpaper-head">
                            <Badge size="sm" variant="info">
                              {surfaceLabel}
                            </Badge>
                            <Button
                              type="button"
                              size="sm"
                              variant="ghost"
                              iconStart={<Trash2 />}
                              onClick={() => removeWallpaperSurface(surface)}
                            >
                              {t("theme.studioRemoveWallpaper")}
                            </Button>
                          </div>

                          <label className="gx-studio__slider-row">
                            <span>{t("theme.studioWallpaperOpacity")}</span>
                            <input
                              type="range"
                              min={0.05}
                              max={1}
                              step={0.05}
                              className="gx-studio__slider"
                              aria-label={`${surfaceLabel} ${t("theme.studioWallpaperOpacity")}`}
                              value={opacity}
                              onChange={(e) =>
                                updateWallpaperConfig(surface, { opacity: Number(e.target.value) })
                              }
                            />
                            <span>{Math.round(opacity * 100)}%</span>
                          </label>

                          <div className="gx-studio__slider-row">
                            <span>{t("theme.studioWallpaperVeil")}</span>
                            <SegmentedControl<WallpaperVeil>
                              label={`${surfaceLabel} ${t("theme.studioWallpaperVeil")}`}
                              size="sm"
                              value={veil}
                              onChange={(nextVeil) => updateWallpaperConfig(surface, { veil: nextVeil })}
                              options={[
                                { value: "subtle", label: t("theme.studioVeilSubtle") },
                                { value: "medium", label: t("theme.studioVeilMedium") },
                                { value: "strong", label: t("theme.studioVeilStrong") },
                              ]}
                            />
                          </div>
                        </div>
                      </div>
                    );
                  })}
                </div>
              </div>
            )}

            {/* ── 3. Explicit Save & Export Footer ────────────────────────── */}
            <footer className="gx-studio__footer">
              <div className="gx-studio__footer-group">
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  iconStart={<Download />}
                  disabled={nameInvalid || !contrast.valid || savingTarget !== null}
                  onClick={handleExport}
                >
                  {t("theme.studioExportPackage")}
                </Button>
              </div>
              <div className="gx-studio__footer-group">
                <Button
                  type="button"
                  size="sm"
                  variant="secondary"
                  loading={savingTarget === "library"}
                  disabled={!canSave}
                  onClick={() => void handleSave("library")}
                >
                  {savingTarget === "library" ? t("theme.studioSaving") : t("theme.studioSaveLibrary")}
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant="secondary"
                  loading={savingTarget === "default"}
                  disabled={!canSave}
                  onClick={() => void handleSave("default")}
                >
                  {savingTarget === "default" ? t("theme.studioSaving") : t("theme.studioSaveDefault")}
                </Button>
                {campaignId && (
                  <Button
                    type="button"
                    size="sm"
                    variant="primary"
                    loading={savingTarget === "campaign"}
                    disabled={!canSave}
                    onClick={() => void handleSave("campaign")}
                  >
                    {savingTarget === "campaign" ? t("theme.studioSaving") : t("theme.studioSaveCampaign")}
                  </Button>
                )}
              </div>
            </footer>
          </section>
        )}
      </div>
    </Dialog>
  );
}

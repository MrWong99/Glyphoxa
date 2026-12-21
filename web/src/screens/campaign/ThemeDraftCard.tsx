import { useEffect, useMemo, useRef, useState } from "react";
import { createConnectQueryKey, useMutation } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { Check, Eye, EyeOff, Sparkles } from "lucide-react";
import { toast } from "sonner";

import {
  CampaignService,
  type ThemeDraft,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Alert } from "@/components/ui/Alert";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { SwatchStrip } from "@/components/AppearanceDialog";
import { useI18n, type MessageKey } from "@/i18n";
import { errorMessage } from "@/lib/connectError";
import {
  WALLPAPER_SURFACES,
  createDraftAssetUrls,
  draftToCustomTheme,
  parseThemeDraft,
  protoThemeToDefinition,
  useTheme,
  type WallpaperSurface,
} from "@/lib/theme";

import "@/components/themeStudio.css";

// Inline Theme Draft proposal card inside Butler Planning Chat (ADR-0076 §8, #876).
//
// Strictly transient in live session state (never persisted to the thread DB).
// Wallpapers render exclusively via `<img src="blob:...">` (never inline `<svg>`),
// and object URLs are revoked cleanly on draft change and unmount. Never silently
// applies or switches the active theme — requires explicit GM action.

const SURFACE_LABEL_KEYS: Record<WallpaperSurface, MessageKey> = {
  app: "theme.studioSurfaceApp",
  session: "theme.studioSurfaceSession",
  planning: "theme.studioSurfacePlanning",
};

export interface ThemeDraftCardProps {
  draft: ThemeDraft;
  campaignId: string;
  /** Unique ID scoping this card's live preview session. */
  cardId: string;
  onOpenStudio: (draft: ThemeDraft) => void;
}

export function ThemeDraftCard({ draft, campaignId, cardId, onOpenStudio }: ThemeDraftCardProps) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const { livePreview, setLivePreview, clearLivePreview, setCampaignTheme } = useTheme();

  const parsed = useMemo(() => parseThemeDraft(draft), [draft]);
  const previewId = `__butler_draft_${cardId}__`;
  const isPreviewing = livePreview?.id === previewId;
  const ownedPreviewRef = useRef(false);

  const [assetUrls, setAssetUrls] = useState<Partial<Record<WallpaperSurface, string>>>({});
  const [applyError, setApplyError] = useState<string | null>(null);
  const [applying, setApplying] = useState(false);

  useEffect(() => {
    if (!parsed) {
      setAssetUrls({});
      return;
    }
    const bundle = createDraftAssetUrls(parsed.assets);
    setAssetUrls(bundle.urls);
    return () => bundle.revoke();
  }, [parsed]);

  useEffect(() => {
    ownedPreviewRef.current = isPreviewing;
  }, [isPreviewing]);

  useEffect(() => {
    return () => {
      if (ownedPreviewRef.current) {
        ownedPreviewRef.current = false;
        clearLivePreview();
      }
    };
  }, [clearLivePreview]);

  const createMut = useMutation(CampaignService.method.createTheme);
  const setCampaignMut = useMutation(CampaignService.method.setCampaignTheme);

  const themeDef = useMemo(
    () => (parsed ? draftToCustomTheme(previewId, parsed.manifest, assetUrls) : null),
    [parsed, previewId, assetUrls],
  );

  if (!parsed || !themeDef) return null;

  const { manifest, assets, warnings, degradationHint } = parsed;

  const togglePreview = () => {
    if (isPreviewing) {
      ownedPreviewRef.current = false;
      clearLivePreview();
    } else {
      ownedPreviewRef.current = true;
      setLivePreview(themeDef);
    }
  };

  const handleSaveAndApply = async () => {
    setApplyError(null);
    setApplying(true);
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
      if (!created) throw new Error("theme was not returned");

      // Refresh library immediately so a subsequent SetCampaignTheme failure
      // never leaves the newly created theme missing from the library cache.
      void queryClient.invalidateQueries({
        queryKey: createConnectQueryKey({ schema: CampaignService.method.listThemes, cardinality: "finite" }),
      });

      const appliedRes = await setCampaignMut.mutateAsync({
        campaignId,
        themeId: created.id,
      });
      const appliedDef = protoThemeToDefinition(appliedRes.campaign?.theme ?? created, { campaignId });
      if (appliedDef) setCampaignTheme(appliedDef);

      if (isPreviewing) {
        ownedPreviewRef.current = false;
        clearLivePreview();
      }

      void queryClient.invalidateQueries({
        queryKey: createConnectQueryKey({ schema: CampaignService.method.getActiveCampaign, cardinality: "finite" }),
      });
      toast.success(t("theme.draftApplied", { name: created.name }));
    } catch (err) {
      setApplyError(t("theme.studioSaveError", { message: errorMessage(err) }));
    } finally {
      setApplying(false);
    }
  };

  const thumbs = assets
    .map((a) => ({ surface: a.surface, url: assetUrls[a.surface] }))
    .filter((item): item is { surface: WallpaperSurface; url: string } => Boolean(item.url));

  return (
    <article
      className="gx-theme-draft"
      data-testid="theme-draft-card"
      data-previewing={isPreviewing ? "true" : undefined}
    >
      <div className="gx-theme-draft__head">
        <div className="gx-theme-draft__meta">
          <div className="gx-theme-draft__title-line">
            <Badge size="sm" variant="arcane">
              {t("theme.draftBadge")}
            </Badge>
            <span className="gx-theme-draft__name">{manifest.name}</span>
            <Badge size="sm" variant="neutral">
              {manifest.mode === "light" ? t("theme.modeLight") : t("theme.modeDark")}
            </Badge>
          </div>
          {manifest.description && <p className="gx-theme-draft__desc">{manifest.description}</p>}
        </div>
        <SwatchStrip theme={themeDef} />
      </div>

      {thumbs.length > 0 && (
        <div className="gx-theme-draft__thumbs">
          {thumbs.map(({ surface, url }) => (
            <img
              key={surface}
              src={url}
              alt={t("theme.draftWallpaperAlt", {
                name: manifest.name,
                surface: t(SURFACE_LABEL_KEYS[surface]),
              })}
              className="gx-theme-draft__thumb"
            />
          ))}
        </div>
      )}

      {degradationHint && <Alert tone="warning">{degradationHint}</Alert>}
      {warnings.length > 0 && <Alert tone="info">{warnings.join(" ")}</Alert>}
      {applyError && <Alert tone="danger">{applyError}</Alert>}

      <div className="gx-theme-draft__actions">
        <Button
          type="button"
          size="sm"
          variant={isPreviewing ? "primary" : "secondary"}
          iconStart={isPreviewing ? <EyeOff /> : <Eye />}
          onClick={togglePreview}
        >
          {isPreviewing ? t("theme.stopPreviewAction") : t("theme.previewAction")}
        </Button>
        <Button
          type="button"
          size="sm"
          variant="secondary"
          iconStart={<Sparkles />}
          onClick={() => onOpenStudio(draft)}
        >
          {t("theme.draftOpenStudio")}
        </Button>
        <Button
          type="button"
          size="sm"
          variant="primary"
          iconStart={<Check />}
          loading={applying}
          disabled={applying}
          onClick={() => void handleSaveAndApply()}
        >
          {applying ? t("theme.draftApplying") : t("theme.draftSaveCampaign")}
        </Button>
      </div>
    </article>
  );
}

import { useEffect, useId, useMemo, useRef, useState } from "react";
import { createConnectQueryKey, useMutation, useQuery } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { Eye, EyeOff, Palette } from "lucide-react";
import { toast } from "sonner";

import { CampaignService, type Campaign } from "@gen/glyphoxa/management/v1/management_pb";
import { AppearanceDialog, SwatchStrip } from "@/components/AppearanceDialog";
import { Button } from "@/components/ui/Button";
import { Select } from "@/components/ui/Select";
import { Skeleton } from "@/components/ui/Skeleton";
import { useCurrentUser } from "@/app/currentUser";
import { useI18n } from "@/i18n";
import { errorMessage } from "@/lib/connectError";
import { protoThemeToDefinition, useTheme, type CustomThemeDefinition } from "@/lib/theme";

import "@/components/appearance.css";

// Sentinel value because Radix Select forbids empty string item values.
const NONE_VALUE = "__none__";

export function CampaignThemeSection({ campaign }: { campaign: Campaign }) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const currentUser = useCurrentUser();
  const { livePreview, setLivePreview, clearLivePreview } = useTheme();
  const headingId = useId();
  const selectId = useId();

  const listQ = useQuery(CampaignService.method.listThemes, {}, { retry: false });

  const [selectedValue, setSelectedValue] = useState<string>(campaign.themeId || NONE_VALUE);
  const [appearanceOpen, setAppearanceOpen] = useState(false);
  // Track whether this section activated the current live preview so unmounting
  // clears only our own preview.
  const startedPreviewRef = useRef(false);

  useEffect(() => {
    setSelectedValue(campaign.themeId || NONE_VALUE);
  }, [campaign.id, campaign.themeId]);

  useEffect(() => {
    return () => {
      if (startedPreviewRef.current) {
        clearLivePreview();
        startedPreviewRef.current = false;
      }
    };
  }, [clearLivePreview]);

  const parsedThemes = useMemo(() => {
    const out: Array<{ id: string; name: string; mode: string; def: CustomThemeDefinition }> = [];
    for (const pb of listQ.data?.themes ?? []) {
      const def = protoThemeToDefinition(pb, { campaignId: campaign.id });
      if (def) out.push({ id: pb.id, name: pb.name, mode: pb.mode, def });
    }
    return out;
  }, [listQ.data?.themes, campaign.id]);

  const selectedTheme = parsedThemes.find((item) => item.id === selectedValue) ?? null;
  const currentSavedValue = campaign.themeId || NONE_VALUE;
  const dirty = selectedValue !== currentSavedValue;
  const isPreviewingSelected = selectedTheme !== null && livePreview?.id === selectedTheme.id;

  const setCampaignThemeMut = useMutation(CampaignService.method.setCampaignTheme, {
    onSuccess: (_res, vars) => {
      if (startedPreviewRef.current) {
        clearLivePreview();
        startedPreviewRef.current = false;
      }
      void queryClient.invalidateQueries({
        queryKey: createConnectQueryKey({ schema: CampaignService.method.getActiveCampaign, cardinality: "finite" }),
      });
      toast.success(vars.themeId ? t("theme.campaignSaved") : t("theme.campaignCleared"));
    },
    onError: (err) => {
      toast.error(t("theme.campaignSaveError", { message: errorMessage(err) }));
    },
  });

  const options = [
    { value: NONE_VALUE, label: t("theme.campaignNoneOption") },
    ...parsedThemes.map((item) => ({
      value: item.id,
      label: `${item.name} (${item.mode === "light" ? t("theme.modeLight") : t("theme.modeDark")})`,
    })),
  ];

  return (
    <section className="gx-settings-section" aria-labelledby={headingId}>
      <h2 id={headingId} className="gx-settings-section__title">
        {t("theme.campaignSectionTitle")}
      </h2>
      <p className="gx-settings-section__lede">{t("theme.campaignSectionDesc")}</p>

      {listQ.isPending ? (
        <Skeleton lines={2} label={t("theme.campaignSectionTitle")} />
      ) : parsedThemes.length === 0 && !campaign.themeId ? (
        <div className="gx-settings-row">
          <p className="gx-appearance__hint">{t("theme.campaignNoThemesHint")}</p>
          <Button variant="secondary" iconStart={<Palette />} onClick={() => setAppearanceOpen(true)}>
            {t("theme.openAppearance")}
          </Button>
        </div>
      ) : (
        <div className="gx-campaign-theme__picker">
          <div className="gx-campaign-theme__select">
            <Select
              id={selectId}
              label={t("theme.campaignSelectLabel")}
              value={selectedValue}
              onValueChange={(val) => setSelectedValue(val)}
              options={options}
            />
          </div>

          {selectedTheme && <SwatchStrip theme={selectedTheme.def} />}

          <div className="gx-campaign-theme__actions">
            {selectedTheme && (
              <Button
                variant="secondary"
                iconStart={isPreviewingSelected ? <EyeOff /> : <Eye />}
                onClick={() => {
                  if (isPreviewingSelected) {
                    clearLivePreview();
                    startedPreviewRef.current = false;
                  } else {
                    setLivePreview(selectedTheme.def);
                    startedPreviewRef.current = true;
                  }
                }}
              >
                {isPreviewingSelected ? t("theme.exitPreview") : t("theme.previewAction")}
              </Button>
            )}
            <Button
              variant="primary"
              disabled={!dirty}
              loading={setCampaignThemeMut.isPending}
              onClick={() =>
                setCampaignThemeMut.mutate({
                  themeId: selectedValue === NONE_VALUE ? "" : selectedValue,
                })
              }
            >
              {setCampaignThemeMut.isPending ? t("theme.campaignApplying") : t("theme.campaignApply")}
            </Button>
          </div>
        </div>
      )}

      <AppearanceDialog
        open={appearanceOpen}
        onOpenChange={setAppearanceOpen}
        isGuest={Boolean(currentUser?.guest)}
        hasOwnTenant={currentUser?.hasOwnTenant ?? true}
        defaultThemeId={currentUser?.defaultThemeId ?? ""}
        defaultTheme={currentUser?.defaultTheme}
      />
    </section>
  );
}

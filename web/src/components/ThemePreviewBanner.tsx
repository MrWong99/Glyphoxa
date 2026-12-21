import { Eye } from "lucide-react";

import { Button } from "./ui/Button";
import { useI18n } from "@/i18n";
import { isDraftTheme, useTheme } from "@/lib/theme";

import "./appearance.css";

// Persistent banner mounted inside AppShell whenever an in-memory Live Preview
// Theme is active (ADR-0076 §5, #874), giving a one-click exit without mutating
// saved personal or campaign theme preferences.
export function ThemePreviewBanner() {
  const { t } = useI18n();
  const { livePreview, clearLivePreview } = useTheme();

  if (!livePreview) return null;

  const name = livePreview.kind === "builtin" ? livePreview.name : livePreview.manifest.name;
  const bannerKey = isDraftTheme(livePreview) ? "theme.previewDraftBanner" : "theme.previewBanner";

  return (
    <div className="gx-preview-banner" role="status" data-testid="theme-preview-banner">
      <span className="gx-preview-banner__label">
        <Eye size={16} aria-hidden="true" />
        <span>{t(bannerKey, { name })}</span>
      </span>
      <Button variant="secondary" size="sm" onClick={clearLivePreview}>
        {t("theme.exitPreview")}
      </Button>
    </div>
  );
}

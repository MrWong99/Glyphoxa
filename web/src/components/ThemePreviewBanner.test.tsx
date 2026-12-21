import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { render, screen } from "@testing-library/react";

import { I18nProvider, loadCatalog } from "@/i18n";
import {
  BUILTIN_THEMES,
  ThemeProvider,
  clearPaintCache,
  draftToCustomTheme,
  resetDocumentTheme,
  type CustomThemeDefinition,
  type ThemeManifest,
} from "@/lib/theme";
import { ThemePreviewBanner } from "./ThemePreviewBanner";

const SAMPLE_MANIFEST: ThemeManifest = {
  schema_version: 1,
  name: "Saltmarsh Fog",
  mode: "dark",
  seeds: {
    background: "#121a21",
    foreground: "#e8eff4",
    primary: "#26736a",
    primaryForeground: "#ffffff",
    accent: "#e3b341",
  },
};

const SAVED_THEME: CustomThemeDefinition = {
  kind: "custom",
  id: "theme-saved-1",
  manifest: SAMPLE_MANIFEST,
};

const DRAFT_THEME = draftToCustomTheme("__draft_1__", {
  ...SAMPLE_MANIFEST,
  name: "Crypt Candlelight",
});

describe("ThemePreviewBanner", () => {
  beforeEach(() => {
    localStorage.clear();
    clearPaintCache();
    resetDocumentTheme();
  });

  afterEach(() => {
    localStorage.clear();
    clearPaintCache();
    resetDocumentTheme();
  });

  it("distinguishes saved library themes and built-ins from unsaved drafts in English", () => {
    const { rerender } = render(
      <I18nProvider>
        <ThemeProvider key="saved" initialAuthenticated initialLivePreview={SAVED_THEME}>
          <ThemePreviewBanner />
        </ThemeProvider>
      </I18nProvider>,
    );
    expect(screen.getByTestId("theme-preview-banner")).toHaveTextContent(
      'Previewing "Saltmarsh Fog" — not applied yet.',
    );

    rerender(
      <I18nProvider>
        <ThemeProvider key="builtin" initialAuthenticated initialLivePreview={BUILTIN_THEMES["arcane-light"]}>
          <ThemePreviewBanner />
        </ThemeProvider>
      </I18nProvider>,
    );
    expect(screen.getByTestId("theme-preview-banner")).toHaveTextContent(
      'Previewing "Arcane Light" — not applied yet.',
    );

    rerender(
      <I18nProvider>
        <ThemeProvider key="draft" initialAuthenticated initialLivePreview={DRAFT_THEME}>
          <ThemePreviewBanner />
        </ThemeProvider>
      </I18nProvider>,
    );
    expect(screen.getByTestId("theme-preview-banner")).toHaveTextContent(
      'Previewing "Crypt Candlelight" — not saved yet.',
    );
  });

  it("distinguishes saved themes from unsaved drafts in German", async () => {
    await loadCatalog("de");
    localStorage.setItem("gx-lang", "de");

    const { rerender } = render(
      <I18nProvider>
        <ThemeProvider key="de-saved" initialAuthenticated initialLivePreview={SAVED_THEME}>
          <ThemePreviewBanner />
        </ThemeProvider>
      </I18nProvider>,
    );
    expect(screen.getByTestId("theme-preview-banner")).toHaveTextContent(
      "Vorschau für „Saltmarsh Fog“ — noch nicht übernommen.",
    );

    rerender(
      <I18nProvider>
        <ThemeProvider key="de-draft" initialAuthenticated initialLivePreview={DRAFT_THEME}>
          <ThemePreviewBanner />
        </ThemeProvider>
      </I18nProvider>,
    );
    expect(screen.getByTestId("theme-preview-banner")).toHaveTextContent(
      "Vorschau für „Crypt Candlelight“ — noch nicht gespeichert.",
    );
  });
});

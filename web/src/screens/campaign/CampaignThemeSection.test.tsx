import { describe, expect, it, vi, beforeEach, afterEach } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";

import {
  CampaignSchema,
  CampaignService,
  ListThemesResponseSchema,
  SetCampaignThemeResponseSchema,
  ThemeSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { clearPaintCache, resetDocumentTheme, useAuthenticatedThemeScope } from "@/lib/theme";
import { ThemePreviewBanner } from "@/components/ThemePreviewBanner";
import { CampaignThemeSection } from "./CampaignThemeSection";

vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));

const SALTMARSH = create(ThemeSchema, {
  id: "theme-saltmarsh",
  tenantId: "tenant-1",
  name: "Saltmarsh Fog",
  mode: "dark",
  manifestJson: JSON.stringify({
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
  }),
});

function Host({ themeId = "" }: { themeId?: string }) {
  useAuthenticatedThemeScope(true, "app");
  const campaign = create(CampaignSchema, {
    id: "camp-1",
    name: "Ghosts of Saltmarsh",
    themeId,
    theme: themeId ? SALTMARSH : undefined,
  });
  return (
    <>
      <ThemePreviewBanner />
      <CampaignThemeSection campaign={campaign} />
    </>
  );
}

describe("CampaignThemeSection", () => {
  beforeEach(() => {
    clearPaintCache();
    resetDocumentTheme();
  });

  afterEach(() => {
    clearPaintCache();
    resetDocumentTheme();
  });

  it("shows empty-library hint with Open Appearance CTA when no custom themes exist", async () => {
    const transport = createRouterTransport(({ service }) => {
      service(CampaignService, {
        listThemes: () => create(ListThemesResponseSchema, { themes: [] }),
      });
    });

    render(
      <Providers transport={transport} queryClient={makeQueryClient()}>
        <Host />
      </Providers>,
    );

    expect(await screen.findByText(/No custom themes in your library yet/i)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Open Appearance" })).toBeInTheDocument();
  });

  it("previews and applies a Campaign Theme via SetCampaignTheme", async () => {
    const bound: string[] = [];
    const transport = createRouterTransport(({ service }) => {
      service(CampaignService, {
        listThemes: () => create(ListThemesResponseSchema, { themes: [SALTMARSH] }),
        setCampaignTheme: (req) => {
          bound.push(req.themeId);
          return create(SetCampaignThemeResponseSchema, {
            campaign: create(CampaignSchema, {
              id: "camp-1",
              name: "Ghosts of Saltmarsh",
              themeId: req.themeId,
              theme: req.themeId ? SALTMARSH : undefined,
            }),
          });
        },
      });
    });

    render(
      <Providers transport={transport} queryClient={makeQueryClient()}>
        <Host />
      </Providers>,
    );

    // Wait for ListThemes to resolve and render the combobox.
    const trigger = await screen.findByRole("combobox", { name: "Theme for this campaign" });
    const applyBtn = screen.getByRole("button", { name: "Apply to campaign" });
    expect(applyBtn).toBeDisabled();

    // Open Radix Select and choose Saltmarsh Fog.
    fireEvent.keyDown(trigger, { key: "ArrowDown" });
    const option = await screen.findByRole("option", { name: /Saltmarsh Fog/i });
    fireEvent.click(option);

    // Preview applies :root tokens and shows saved-theme banner copy ("not applied yet") before applying.
    fireEvent.click(screen.getByRole("button", { name: "Preview" }));
    expect(screen.getByTestId("theme-preview-banner")).toHaveTextContent(
      'Previewing "Saltmarsh Fog" — not applied yet.',
    );
    expect(document.documentElement.style.getPropertyValue("--surface-base")).toBe("#121a21");

    // Apply persists via SetCampaignTheme and clears the transient preview.
    expect(applyBtn).toBeEnabled();
    fireEvent.click(applyBtn);
    await waitFor(() => expect(bound).toEqual(["theme-saltmarsh"]));
  });
});

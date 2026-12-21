import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";

import {
  CampaignSchema,
  CampaignService,
  CreateThemeResponseSchema,
  GetActiveCampaignResponseSchema,
  ListThemesResponseSchema,
  SetCampaignThemeResponseSchema,
  ThemeDraftAssetSchema,
  ThemeDraftSchema,
  ThemeSchema,
  type ThemeDraft,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import {
  clearPaintCache,
  resetDocumentTheme,
  useAuthenticatedThemeScope,
  writeForcePersonalPref,
  writeStrongVeilPref,
} from "@/lib/theme";
import { ThemePreviewBanner } from "@/components/ThemePreviewBanner";
import { ThemeDraftCard } from "./ThemeDraftCard";
import {
  getPlanningState,
  resetPlanningStreams,
  startExchange,
} from "./planningStream";
import { CAMPAIGN_ID, mockChat, renderPanel, thread } from "./planningTestKit";

vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));

const DRAFT_MANIFEST_JSON = JSON.stringify({
  schema_version: 1,
  name: "Crypt Candlelight",
  description: "Deep obsidian with warm wax amber highlights.",
  mode: "dark",
  seeds: {
    background: "#121015",
    foreground: "#f2ece4",
    primary: "#9e4b1e",
    primaryForeground: "#ffffff",
    accent: "#e3b341",
  },
  wallpapers: {
    app: { src: "assets/app.svg", rendering: "auto", opacity: 0.45, veil: "medium" },
  },
});

const DRAFT_SVG = new TextEncoder().encode(
  '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 60"><rect width="100" height="60" fill="#121015" data-inline-svg-leak="no"/></svg>',
);

function makeSampleDraft(): ThemeDraft {
  return create(ThemeDraftSchema, {
    manifestJson: DRAFT_MANIFEST_JSON,
    assets: [
      create(ThemeDraftAssetSchema, {
        surface: "app",
        filename: "app.svg",
        contentType: "image/svg+xml",
        data: DRAFT_SVG,
        sha256: "deadbeef",
      }),
    ],
    warnings: [],
    degradationHint: "",
    model: "test-llm",
  });
}

function CardHost({
  draft,
  onOpenStudio,
}: {
  draft: ThemeDraft;
  onOpenStudio: (d: ThemeDraft) => void;
}) {
  useAuthenticatedThemeScope(true, "planning");
  return (
    <>
      <ThemePreviewBanner />
      <ThemeDraftCard draft={draft} campaignId={CAMPAIGN_ID} cardId="card-1" onOpenStudio={onOpenStudio} />
    </>
  );
}

describe("ThemeDraftCard & Butler planningStream themeDraft handling", () => {
  let blobSeq = 0;
  let createObjectURLSpy: ReturnType<typeof vi.fn>;
  let revokeObjectURLSpy: ReturnType<typeof vi.fn>;
  const origCreate = URL.createObjectURL;
  const origRevoke = URL.revokeObjectURL;

  beforeEach(() => {
    blobSeq = 0;
    createObjectURLSpy = vi.fn(() => `blob:${window.location.origin}/draft-${++blobSeq}`);
    revokeObjectURLSpy = vi.fn();
    URL.createObjectURL = createObjectURLSpy as unknown as typeof URL.createObjectURL;
    URL.revokeObjectURL = revokeObjectURLSpy as unknown as typeof URL.revokeObjectURL;
    resetPlanningStreams();
    clearPaintCache();
    writeForcePersonalPref(false);
    writeStrongVeilPref(false);
    resetDocumentTheme();
  });

  afterEach(() => {
    URL.createObjectURL = origCreate;
    URL.revokeObjectURL = origRevoke;
    resetPlanningStreams();
    clearPaintCache();
    writeForcePersonalPref(false);
    writeStrongVeilPref(false);
    resetDocumentTheme();
  });

  it("renders wallpaper thumbnail strictly via <img src='blob:...'>, never auto-applies, supports Preview / Open Studio / Save & Apply, and revokes blob URLs on unmount", async () => {
    const createdManifests: string[] = [];
    const applied: Array<{ campaignId: string; themeId: string }> = [];
    const transport = createRouterTransport(({ service }) => {
      service(CampaignService, {
        listThemes: () => create(ListThemesResponseSchema, { themes: [] }),
        getActiveCampaign: () =>
          create(GetActiveCampaignResponseSchema, { campaign: create(CampaignSchema, { id: CAMPAIGN_ID, name: "Crypt" }) }),
        createTheme: (req) => {
          createdManifests.push(req.manifestJson);
          return create(CreateThemeResponseSchema, {
            theme: create(ThemeSchema, {
              id: "theme-42",
              tenantId: "t-1",
              name: "Crypt Candlelight",
              mode: "dark",
              manifestJson: req.manifestJson,
            }),
          });
        },
        setCampaignTheme: (req) => {
          applied.push({ campaignId: req.campaignId, themeId: req.themeId });
          return create(SetCampaignThemeResponseSchema, {
            campaign: create(CampaignSchema, { id: req.campaignId, name: "Crypt", themeId: req.themeId }),
          });
        },
      });
    });

    const onOpenStudio = vi.fn();
    const draft = makeSampleDraft();
    const { unmount } = render(
      <Providers transport={transport} queryClient={makeQueryClient()}>
        <CardHost draft={draft} onOpenStudio={onOpenStudio} />
      </Providers>,
    );

    // Theme is NOT silently applied on arrival!
    expect(screen.queryByTestId("theme-preview-banner")).toBeNull();
    expect(document.documentElement.style.getPropertyValue("--surface-base")).toBe("");

    // Thumbnail renders strictly via <img src="blob:...">, NEVER inline <svg> DOM injection.
    const thumb = screen.getByRole("img", { name: /Crypt Candlelight/i });
    expect(thumb.getAttribute("src")).toMatch(/^blob:/);
    expect(document.querySelector('[data-inline-svg-leak="no"]')).toBeNull();

    // Explicit Preview toggle activates live preview with unsaved-draft banner copy
    fireEvent.click(screen.getByRole("button", { name: "Preview" }));
    expect(screen.getByTestId("theme-preview-banner")).toHaveTextContent(
      'Previewing "Crypt Candlelight" — not saved yet.',
    );
    expect(document.documentElement.style.getPropertyValue("--surface-base")).toBe("#121015");

    // Open in Theme Studio hands the draft up
    fireEvent.click(screen.getByRole("button", { name: "Open in Theme Studio" }));
    expect(onOpenStudio).toHaveBeenCalledWith(draft);

    // Save & apply to campaign calls CreateTheme + SetCampaignTheme
    fireEvent.click(screen.getByRole("button", { name: "Save & apply to campaign" }));
    await waitFor(() => expect(applied).toEqual([{ campaignId: CAMPAIGN_ID, themeId: "theme-42" }]));
    expect(createdManifests).toHaveLength(1);
    expect(screen.queryByTestId("theme-preview-banner")).toBeNull();

    // Unmount revokes the blob: URL
    unmount();
    expect(revokeObjectURLSpy).toHaveBeenCalled();
  });

  it("captures themeDraft frames transiently in planningStream and renders ThemeDraftCard + Theme Studio inside PlanningPanel", async () => {
    const draft = makeSampleDraft();
    const th = thread("t-1", "Atmosphere", new Date("2026-08-12T20:00:00Z"));
    const chat = mockChat({
      threads: [th],
      messages: { "t-1": [] },
      scripts: [
        {
          tools: [{ name: "propose_theme" }],
          themeDrafts: [draft],
          deltas: ["Here is a candlelit crypt theme draft for your campaign."],
        },
      ],
    });

    // 1. Verify planningStream captures transient themeDraftsByMessage
    const qc = makeQueryClient();
    startExchange({
      transport: chat.transport,
      queryClient: qc,
      campaignId: CAMPAIGN_ID,
      threadId: "t-1",
      message: "Design a dark crypt theme",
      persisted: [],
    });

    await waitFor(() => {
      const s = getPlanningState();
      const drafts = Object.values(s.themeDraftsByMessage).flat();
      expect(drafts).toHaveLength(1);
    });

    // 2. Render PlanningPanel over the same session state -> ThemeDraftCard & tool chip appear!
    renderPanel(chat, { nav: { search: { thread: "t-1" } }, queryClient: qc });

    await waitFor(() => {
      expect(screen.getByText("Used theme proposal")).toBeInTheDocument();
      expect(screen.getByTestId("theme-draft-card")).toBeInTheDocument();
      expect(screen.getByText("Crypt Candlelight")).toBeInTheDocument();
      expect(screen.getByText("Here is a candlelit crypt theme draft for your campaign.")).toBeInTheDocument();
    });

    // Clicking "Open in Theme Studio" opens ThemeStudioDialog pre-loaded with this draft!
    fireEvent.click(screen.getByRole("button", { name: "Open in Theme Studio" }));
    expect(await screen.findByRole("dialog", { name: "Theme Studio" })).toBeInTheDocument();
    expect(screen.getByDisplayValue("Crypt Candlelight")).toBeInTheDocument();
  });
});

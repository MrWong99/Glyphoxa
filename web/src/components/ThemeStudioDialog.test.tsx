import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";

import {
  AuthService,
  CampaignSchema,
  CampaignService,
  CreateThemeResponseSchema,
  GenerateThemeResponseSchema,
  GetActiveCampaignResponseSchema,
  GetCurrentUserResponseSchema,
  ListThemesResponseSchema,
  SetCampaignThemeResponseSchema,
  SetUserDefaultThemeResponseSchema,
  ThemeDraftAssetSchema,
  ThemeDraftSchema,
  ThemeSchema,
  UserSchema,
  type CreateThemeRequest,
  type GenerateThemeRequest,
  type ThemeDraft,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import {
  buildThemePackageDownload,
  clearPaintCache,
  resetDocumentTheme,
  useAuthenticatedThemeScope,
  writeForcePersonalPref,
  writeStrongVeilPref,
  type ThemeManifest,
} from "@/lib/theme";
import { ThemeStudioDialog } from "./ThemeStudioDialog";
import { ThemePreviewBanner } from "./ThemePreviewBanner";

vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));

const HARBOUR_MANIFEST: ThemeManifest = {
  schema_version: 1,
  name: "Lantern Harbour",
  description: "Rain-soaked gothic harbour with warm lantern accents.",
  mode: "dark",
  seeds: {
    background: "#10171f",
    foreground: "#eef3f7",
    primary: "#2a6f68",
    primaryForeground: "#ffffff",
    accent: "#e3b341",
  },
  wallpapers: {
    app: { src: "assets/app.svg", rendering: "auto", opacity: 0.5, veil: "medium" },
  },
};

const SAFE_SVG_BYTES = new TextEncoder().encode(
  '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 120 80"><rect width="120" height="80" fill="#10171f" data-svg-marker="inside-asset"/></svg>',
);

function makeDraft(opts: {
  manifest?: ThemeManifest;
  withSvg?: boolean;
  degradationHint?: string;
  warnings?: string[];
} = {}): ThemeDraft {
  const manifest = opts.manifest ?? HARBOUR_MANIFEST;
  return create(ThemeDraftSchema, {
    manifestJson: JSON.stringify(manifest),
    assets:
      opts.withSvg !== false
        ? [
            create(ThemeDraftAssetSchema, {
              surface: "app",
              filename: "app.svg",
              contentType: "image/svg+xml",
              data: SAFE_SVG_BYTES,
              sha256: "abc123",
            }),
          ]
        : [],
    warnings: opts.warnings ?? [],
    degradationHint: opts.degradationHint ?? "",
    model: "test-llm",
    imageModel: "",
  });
}

function makeBackend(draftQueue: ThemeDraft[] = [makeDraft()]) {
  const queue = [...draftQueue];
  const state = {
    generateCalls: [] as GenerateThemeRequest[],
    createCalls: [] as CreateThemeRequest[],
    setCampaignCalls: [] as Array<{ campaignId: string; themeId: string }>,
    setDefaultCalls: [] as string[],
  };

  const transport = createRouterTransport(({ service }) => {
    service(AuthService, {
      getCurrentUser: () => create(GetCurrentUserResponseSchema, { user: create(UserSchema, { name: "Sora" }) }),
    });
    service(CampaignService, {
      listThemes: () => create(ListThemesResponseSchema, { themes: [] }),
      getActiveCampaign: () =>
        create(GetActiveCampaignResponseSchema, { campaign: create(CampaignSchema, { id: "camp-1", name: "Saltmarsh" }) }),
      generateTheme: (req) => {
        state.generateCalls.push(req);
        const draft = queue.shift() ?? makeDraft();
        return create(GenerateThemeResponseSchema, { draft });
      },
      createTheme: (req) => {
        state.createCalls.push(req);
        const parsed = JSON.parse(req.manifestJson) as ThemeManifest;
        const theme = create(ThemeSchema, {
          id: `theme-${state.createCalls.length}`,
          tenantId: "t-1",
          name: parsed.name,
          description: parsed.description ?? "",
          mode: parsed.mode,
          manifestJson: req.manifestJson,
        });
        return create(CreateThemeResponseSchema, { theme });
      },
      setCampaignTheme: (req) => {
        state.setCampaignCalls.push({ campaignId: req.campaignId, themeId: req.themeId });
        return create(SetCampaignThemeResponseSchema, {
          campaign: create(CampaignSchema, { id: req.campaignId, name: "Saltmarsh", themeId: req.themeId }),
        });
      },
      setUserDefaultTheme: (req) => {
        state.setDefaultCalls.push(req.themeId);
        return create(SetUserDefaultThemeResponseSchema, { defaultThemeId: req.themeId });
      },
    });
  });

  return { transport, state };
}

function StudioHost({
  open = true,
  onOpenChange = () => {},
  campaignId,
  initialDraft = null,
}: {
  open?: boolean;
  onOpenChange?: (next: boolean) => void;
  campaignId?: string;
  initialDraft?: ThemeDraft | null;
}) {
  useAuthenticatedThemeScope(true, "app");
  return (
    <>
      <ThemePreviewBanner />
      <ThemeStudioDialog
        open={open}
        onOpenChange={onOpenChange}
        campaignId={campaignId}
        initialDraft={initialDraft}
      />
    </>
  );
}

describe("ThemeStudioDialog", () => {
  let blobSeq = 0;
  let createObjectURLSpy: ReturnType<typeof vi.fn>;
  let revokeObjectURLSpy: ReturnType<typeof vi.fn>;
  const origCreate = URL.createObjectURL;
  const origRevoke = URL.revokeObjectURL;

  beforeEach(() => {
    blobSeq = 0;
    createObjectURLSpy = vi.fn(() => `blob:${window.location.origin}/studio-${++blobSeq}`);
    revokeObjectURLSpy = vi.fn();
    URL.createObjectURL = createObjectURLSpy as unknown as typeof URL.createObjectURL;
    URL.revokeObjectURL = revokeObjectURLSpy as unknown as typeof URL.revokeObjectURL;
    clearPaintCache();
    writeForcePersonalPref(false);
    writeStrongVeilPref(false);
    resetDocumentTheme();
  });

  afterEach(() => {
    URL.createObjectURL = origCreate;
    URL.revokeObjectURL = origRevoke;
    clearPaintCache();
    writeForcePersonalPref(false);
    writeStrongVeilPref(false);
    resetDocumentTheme();
  });

  it("generates a theme draft, refines iteratively with baseManifestJson, live-previews via blob: img, and discards cleanly without DB writes", async () => {
    const refinedManifest: ThemeManifest = {
      ...HARBOUR_MANIFEST,
      name: "Warm Lantern Harbour",
      seeds: { ...HARBOUR_MANIFEST.seeds, primary: "#8f4e1a" },
    };
    const b = makeBackend([makeDraft(), makeDraft({ manifest: refinedManifest })]);

    const onOpenChange = vi.fn();
    const { rerender } = render(
      <Providers transport={b.transport} queryClient={makeQueryClient()}>
        <StudioHost campaignId="camp-1" onOpenChange={onOpenChange} />
      </Providers>,
    );

    // 1. Generate initial theme
    fireEvent.change(screen.getByLabelText("Theme prompt"), {
      target: { value: "Rain-soaked gothic harbour" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Generated SVG" }));
    fireEvent.click(screen.getByRole("button", { name: "Generate theme" }));

    expect(await screen.findByDisplayValue("Lantern Harbour")).toBeInTheDocument();
    expect(b.state.generateCalls).toHaveLength(1);
    expect(b.state.generateCalls[0]?.baseManifestJson).toBe("");
    expect(b.state.generateCalls[0]?.wallpaperMode).toBe("svg");
    expect(b.state.generateCalls[0]?.campaignId).toBe("camp-1");

    // Wallpaper thumbnail is rendered strictly via <img src="blob:..."> — NEVER inline <svg> DOM injection.
    const thumb = screen.getByRole("img", { name: /Lantern Harbour/i });
    expect(thumb.getAttribute("src")).toMatch(/^blob:/);
    expect(document.querySelector('[data-svg-marker="inside-asset"]')).toBeNull();

    // 2. Iterative follow-up refinement passes baseManifestJson
    fireEvent.change(screen.getByLabelText("Theme prompt"), {
      target: { value: "Make the primary warmer amber" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Refine this theme" }));

    expect(await screen.findByDisplayValue("Warm Lantern Harbour")).toBeInTheDocument();
    expect(b.state.generateCalls).toHaveLength(2);
    expect(b.state.generateCalls[1]?.baseManifestJson).toContain("Lantern Harbour");

    // 3. Live Preview updates :root vars with unsaved-draft banner copy without calling CreateTheme
    fireEvent.click(screen.getByRole("button", { name: "Preview live" }));
    expect(screen.getByTestId("theme-preview-banner")).toHaveTextContent(
      'Previewing "Warm Lantern Harbour" — not saved yet.',
    );
    expect(document.documentElement.style.getPropertyValue("--surface-base")).toBe("#10171f");

    // 4. Close without saving -> clears live preview, revokes blob URLs, zero DB writes
    rerender(
      <Providers transport={b.transport} queryClient={makeQueryClient()}>
        <StudioHost open={false} campaignId="camp-1" onOpenChange={onOpenChange} />
      </Providers>,
    );
    await waitFor(() => expect(screen.queryByTestId("theme-preview-banner")).toBeNull());
    expect(b.state.createCalls).toHaveLength(0);
    expect(revokeObjectURLSpy).toHaveBeenCalled();
  });

  it("shows degradation hint when raster is unavailable and supports one-click SVG fallback", async () => {
    const colorOnly: ThemeManifest = { ...HARBOUR_MANIFEST, wallpapers: undefined };
    const b = makeBackend([
      makeDraft({
        manifest: colorOnly,
        withSvg: false,
        degradationHint: "No image generation provider is configured; returning a color-only draft.",
      }),
      makeDraft({ manifest: HARBOUR_MANIFEST, withSvg: true }),
    ]);

    render(
      <Providers transport={b.transport} queryClient={makeQueryClient()}>
        <StudioHost campaignId="camp-1" />
      </Providers>,
    );

    fireEvent.change(screen.getByLabelText("Theme prompt"), { target: { value: "Misty harbour" } });
    fireEvent.click(screen.getByRole("button", { name: "AI raster" }));
    fireEvent.click(screen.getByRole("button", { name: "Generate theme" }));

    expect(await screen.findByText(/No image generation provider is configured/i)).toBeInTheDocument();
    expect(b.state.generateCalls[0]?.wallpaperMode).toBe("raster");

    fireEvent.click(screen.getByRole("button", { name: "Generate with SVG wallpaper" }));
    await waitFor(() => expect(b.state.generateCalls).toHaveLength(2));
    expect(b.state.generateCalls[1]?.wallpaperMode).toBe("svg");
    expect(await screen.findByRole("img", { name: /Lantern Harbour/i })).toBeInTheDocument();
  });

  it("blocks saving on failing WCAG AA contrast and fixes it with one-click Auto-repair contrast", async () => {
    const b = makeBackend();
    render(
      <Providers transport={b.transport} queryClient={makeQueryClient()}>
        <StudioHost initialDraft={makeDraft()} />
      </Providers>,
    );

    expect(await screen.findByDisplayValue("Lantern Harbour")).toBeInTheDocument();
    const saveLibraryBtn = screen.getByRole("button", { name: "Save to library" });
    expect(saveLibraryBtn).not.toBeDisabled();

    // Lower foreground contrast deliberately against #10171f background.
    const fgHex = screen.getByLabelText("Foreground hex");
    fireEvent.change(fgHex, { target: { value: "#1c222a" } });

    expect(await screen.findByText(/< 4\.5:1/)).toBeInTheDocument();
    expect(saveLibraryBtn).toBeDisabled();

    // Click one-click Auto-repair contrast -> restores AA and re-enables save!
    fireEvent.click(screen.getByRole("button", { name: "Auto-repair contrast" }));
    await waitFor(() => expect(saveLibraryBtn).not.toBeDisabled());
    expect(screen.queryByText(/< 4\.5:1/)).toBeNull();
  });

  it("supports Save to library, Save & set as campaign theme, and Save & set as my default", async () => {
    // 1. Save & set as campaign theme
    const b1 = makeBackend();
    const close1 = vi.fn();
    const { unmount } = render(
      <Providers transport={b1.transport} queryClient={makeQueryClient()}>
        <StudioHost initialDraft={makeDraft()} campaignId="camp-1" onOpenChange={close1} />
      </Providers>,
    );

    fireEvent.click(screen.getByRole("button", { name: "Save & set as campaign theme" }));
    await waitFor(() => expect(b1.state.setCampaignCalls).toEqual([{ campaignId: "camp-1", themeId: "theme-1" }]));
    expect(b1.state.createCalls).toHaveLength(1);
    expect(b1.state.createCalls[0]?.assets).toHaveLength(1);
    expect(close1).toHaveBeenCalledWith(false);
    unmount();

    // 2. Save & set as my default
    const b2 = makeBackend();
    const close2 = vi.fn();
    render(
      <Providers transport={b2.transport} queryClient={makeQueryClient()}>
        <StudioHost initialDraft={makeDraft()} campaignId={undefined} onOpenChange={close2} />
      </Providers>,
    );

    // Without campaignId, campaign save button is omitted.
    expect(screen.queryByRole("button", { name: "Save & set as campaign theme" })).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Save & set as my default" }));
    await waitFor(() => expect(b2.state.setDefaultCalls).toEqual(["theme-1"]));
    expect(b2.state.createCalls).toHaveLength(1);
    expect(close2).toHaveBeenCalledWith(false);
  });

  it("supports local wallpaper upload and exports a valid Theme Package (.json or .zip)", async () => {
    const b = makeBackend();
    render(
      <Providers transport={b.transport} queryClient={makeQueryClient()}>
        <StudioHost campaignId="camp-1" />
      </Providers>,
    );

    fireEvent.click(screen.getByRole("button", { name: "Upload file" }));
    const fileInput = screen.getByLabelText("Upload App") as HTMLInputElement;
    const svgFile = new File([SAFE_SVG_BYTES], "custom.svg", { type: "image/svg+xml" });
    if (typeof svgFile.arrayBuffer !== "function") {
      Object.defineProperty(svgFile, "arrayBuffer", {
        value: () => Promise.resolve(SAFE_SVG_BYTES.buffer.slice(0)),
      });
    }

    await act(async () => {
      fireEvent.change(fileInput, { target: { files: [svgFile] } });
    });

    expect(await screen.findByRole("img", { name: /Custom Dark Theme/i })).toBeInTheDocument();

    // Verify package export helper produces .json for color-only and valid ZIP (PK\x03\x04) for wallpapers.
    const jsonPkg = buildThemePackageDownload({ ...HARBOUR_MANIFEST, wallpapers: undefined }, []);
    expect(jsonPkg.filename).toBe("lantern-harbour.json");
    expect(jsonPkg.contentType).toBe("application/json");
    expect(JSON.parse(new TextDecoder().decode(jsonPkg.data)).name).toBe("Lantern Harbour");

    const zipPkg = buildThemePackageDownload(HARBOUR_MANIFEST, [
      { surface: "app", filename: "app.svg", contentType: "image/svg+xml", data: SAFE_SVG_BYTES },
    ]);
    expect(zipPkg.filename).toBe("lantern-harbour.zip");
    expect(zipPkg.contentType).toBe("application/zip");
    // ZIP local file header magic PK\x03\x04
    expect(Array.from(zipPkg.data.slice(0, 4))).toEqual([0x50, 0x4b, 0x03, 0x04]);
    const zipAscii = new TextDecoder("latin1").decode(zipPkg.data);
    expect(zipAscii).toContain("theme.json");
    expect(zipAscii).toContain("assets/app.svg");
  });
});

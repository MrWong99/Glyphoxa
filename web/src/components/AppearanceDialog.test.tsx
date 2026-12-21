import { describe, expect, it, vi, beforeEach, afterEach } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";

import {
  AuthService,
  CampaignService,
  DeleteThemeResponseSchema,
  ExportThemePackageResponseSchema,
  GetCurrentUserResponseSchema,
  ImportThemePackageResponseSchema,
  ListThemesResponseSchema,
  SetUserDefaultThemeResponseSchema,
  ThemeAssetSchema,
  ThemeSchema,
  UpdateThemeResponseSchema,
  UserSchema,
  type Theme as ProtoTheme,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import {
  FORCE_PERSONAL_KEY,
  STRONG_VEIL_KEY,
  clearPaintCache,
  resetDocumentTheme,
  useAuthenticatedThemeScope,
  writeForcePersonalPref,
  writeStrongVeilPref,
} from "@/lib/theme";
import { AppearanceDialog } from "./AppearanceDialog";
import { ThemePreviewBanner } from "./ThemePreviewBanner";

vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));

const SALTMARSH_JSON = JSON.stringify({
  schema_version: 1,
  name: "Saltmarsh Fog",
  description: "Muted sea-slate surfaces.",
  mode: "dark",
  seeds: {
    background: "#121a21",
    foreground: "#e8eff4",
    primary: "#26736a",
    primaryForeground: "#ffffff",
    accent: "#e3b341",
  },
  wallpapers: {
    app: { src: "assets/app.webp", rendering: "auto", opacity: 0.85, veil: "medium" },
  },
});

function makeProtoTheme(id = "theme-1", name = "Saltmarsh Fog"): ProtoTheme {
  return create(ThemeSchema, {
    id,
    tenantId: "tenant-1",
    name,
    description: "Muted sea-slate surfaces.",
    mode: "dark",
    manifestJson: SALTMARSH_JSON.replace("Saltmarsh Fog", name),
    assets: [
      create(ThemeAssetSchema, {
        surface: "app",
        contentType: "image/webp",
        byteSize: 2048n,
        sha256: "abcdef1234567890",
      }),
    ],
  });
}

function makeBackend(opts: { initialThemes?: ProtoTheme[]; importError?: ConnectError } = {}) {
  const state = {
    themes: [...(opts.initialThemes ?? [makeProtoTheme()])],
    listCalls: 0,
    setDefaultIds: [] as string[],
    updatedNames: [] as string[],
    importedCalls: [] as Array<{ filename: string; nameOverride: string }>,
    exportedIds: [] as string[],
    deletedIds: [] as string[],
  };

  const transport = createRouterTransport(({ service }) => {
    service(AuthService, {
      getCurrentUser: () => create(GetCurrentUserResponseSchema, { user: create(UserSchema, { name: "Sora" }) }),
    });
    service(CampaignService, {
      listThemes: () => {
        state.listCalls++;
        return create(ListThemesResponseSchema, { themes: state.themes });
      },
      setUserDefaultTheme: (req) => {
        state.setDefaultIds.push(req.themeId);
        const match = state.themes.find((t) => t.id === req.themeId);
        return create(SetUserDefaultThemeResponseSchema, {
          defaultThemeId: req.themeId,
          defaultTheme: match,
        });
      },
      updateTheme: (req) => {
        const parsed = JSON.parse(req.manifestJson) as { name: string };
        state.updatedNames.push(parsed.name);
        const idx = state.themes.findIndex((t) => t.id === req.id);
        const updated = makeProtoTheme(req.id, parsed.name);
        if (idx >= 0) state.themes[idx] = updated;
        return create(UpdateThemeResponseSchema, { theme: updated });
      },
      exportThemePackage: (req) => {
        state.exportedIds.push(req.id);
        return create(ExportThemePackageResponseSchema, {
          filename: "saltmarsh-fog.zip",
          contentType: "application/zip",
          data: new Uint8Array([0x50, 0x4b, 0x03, 0x04]),
        });
      },
      importThemePackage: (req) => {
        if (opts.importError) throw opts.importError;
        state.importedCalls.push({ filename: req.filename, nameOverride: req.nameOverride });
        const created = makeProtoTheme(`theme-${state.themes.length + 1}`, req.nameOverride || "Imported Theme");
        state.themes = [...state.themes, created];
        return create(ImportThemePackageResponseSchema, { theme: created });
      },
      deleteTheme: (req) => {
        state.deletedIds.push(req.id);
        state.themes = state.themes.filter((t) => t.id !== req.id);
        return create(DeleteThemeResponseSchema, {});
      },
    });
  });

  return { transport, state };
}

function AuthenticatedHost({
  isGuest = false,
  hasOwnTenant = true,
  defaultThemeId = "",
}: {
  isGuest?: boolean;
  hasOwnTenant?: boolean;
  defaultThemeId?: string;
}) {
  useAuthenticatedThemeScope(true, "app");
  return (
    <>
      <ThemePreviewBanner />
      <AppearanceDialog
        open
        onOpenChange={() => {}}
        isGuest={isGuest}
        hasOwnTenant={hasOwnTenant}
        defaultThemeId={defaultThemeId}
      />
    </>
  );
}

describe("AppearanceDialog", () => {
  beforeEach(() => {
    clearPaintCache();
    writeForcePersonalPref(false);
    writeStrongVeilPref(false);
    resetDocumentTheme();
  });

  afterEach(() => {
    clearPaintCache();
    writeForcePersonalPref(false);
    writeStrongVeilPref(false);
    resetDocumentTheme();
  });

  it("lets a GM switch personal default theme, toggle local prefs, and live-preview / rename / duplicate / export / delete saved themes", async () => {
    const b = makeBackend();
    render(
      <Providers transport={b.transport} queryClient={makeQueryClient()}>
        <AuthenticatedHost />
      </Providers>,
    );

    // Saved theme loads into both personal choices and library, and GM sees Theme Studio.
    expect(await screen.findByText("1 saved")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Theme Studio" })).toBeInTheDocument();

    // 1. Personal default theme -> Arcane Light
    fireEvent.click(screen.getByRole("button", { name: /Arcane Light/i }));
    await waitFor(() => expect(b.state.setDefaultIds).toEqual(["arcane-light"]));
    expect(document.documentElement.dataset.themeMode).toBe("light");

    // 2. Local browser toggles
    fireEvent.click(screen.getByRole("switch", { name: "Force my personal theme" }));
    expect(localStorage.getItem(FORCE_PERSONAL_KEY)).toBe("1");

    fireEvent.click(screen.getByRole("switch", { name: "Strong contrast veil" }));
    expect(localStorage.getItem(STRONG_VEIL_KEY)).toBe("1");

    // 3. Live Preview activates banner with saved-theme copy ("not applied yet") and switches :root vars without mutating saved prefs
    fireEvent.click(screen.getByRole("button", { name: "Preview" }));
    expect(screen.getByTestId("theme-preview-banner")).toHaveTextContent(
      'Previewing "Saltmarsh Fog" — not applied yet.',
    );
    expect(screen.getByRole("dialog")).toHaveTextContent('Previewing "Saltmarsh Fog" — not applied yet.');
    expect(document.documentElement.style.getPropertyValue("--surface-base")).toBe("#121a21");

    // Exit preview (inside the open dialog's preview banner) restores Arcane Light cleanly
    fireEvent.click(screen.getByRole("button", { name: "Exit preview" }));
    expect(screen.queryByTestId("theme-preview-banner")).toBeNull();
    expect(document.documentElement.dataset.themeMode).toBe("light");

    // 4. Rename
    fireEvent.click(screen.getByRole("button", { name: "Rename" }));
    const renameInput = screen.getByPlaceholderText("Theme name");
    fireEvent.change(renameInput, { target: { value: "Deep Saltmarsh" } });
    fireEvent.click(screen.getByRole("button", { name: "Save name" }));
    await waitFor(() => expect(b.state.updatedNames).toEqual(["Deep Saltmarsh"]));

    // 5. Export
    await waitFor(() => expect(screen.getByRole("button", { name: "Export" })).toBeInTheDocument());
    fireEvent.click(screen.getByRole("button", { name: "Export" }));
    await waitFor(() => expect(b.state.exportedIds).toContain("theme-1"));

    // 6. Duplicate (exports + re-imports with copy suffix)
    fireEvent.click(screen.getByRole("button", { name: "Duplicate" }));
    await waitFor(() =>
      expect(b.state.importedCalls).toContainEqual({
        filename: "saltmarsh-fog.zip",
        nameOverride: "Deep Saltmarsh (copy)",
      }),
    );

    // 7. Delete with ConfirmDialog
    const deleteBtns = screen.getAllByRole("button", { name: "Delete" });
    fireEvent.click(deleteBtns[0]!);
    const confirmDialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(confirmDialog).getByRole("button", { name: "Delete theme" }));
    await waitFor(() => expect(b.state.deletedIds).toEqual(["theme-1"]));
  });

  it("uploads a Theme Package and displays inline validation errors inside the dialog", async () => {
    const importError = new ConnectError("foreground contrast ratio 2.1:1 is below 4.5:1", Code.InvalidArgument);
    const b = makeBackend({ importError });
    render(
      <Providers transport={b.transport} queryClient={makeQueryClient()}>
        <AuthenticatedHost />
      </Providers>,
    );

    await screen.findByText("1 saved");
    const fileInput = screen.getByLabelText("Import package") as HTMLInputElement;
    const file = new File([SALTMARSH_JSON], "bad-theme.json", { type: "application/json" });
    // Polyfill File.arrayBuffer in jsdom if missing.
    if (typeof file.arrayBuffer !== "function") {
      Object.defineProperty(file, "arrayBuffer", {
        value: () => Promise.resolve(new TextEncoder().encode(SALTMARSH_JSON).buffer),
      });
    }
    await act(async () => {
      fireEvent.change(fileInput, { target: { files: [file] } });
    });

    expect(await screen.findByRole("alert")).toHaveTextContent(/foreground contrast ratio 2\.1:1/);
  });

  it("limits a Tenant-less Campaign Guest to built-in themes + local toggles and never calls ListThemes", async () => {
    const b = makeBackend();
    render(
      <Providers transport={b.transport} queryClient={makeQueryClient()}>
        <AuthenticatedHost isGuest hasOwnTenant={false} />
      </Providers>,
    );

    // Built-ins and local toggles are present.
    expect(screen.getByRole("button", { name: /Arcane Dark/i })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /Arcane Light/i })).toBeInTheDocument();
    expect(screen.getByRole("switch", { name: "Force my personal theme" })).toBeInTheDocument();
    expect(screen.getByRole("switch", { name: "Strong contrast veil" })).toBeInTheDocument();

    // Library section and Theme Studio are absent and ListThemes was never called.
    expect(screen.queryByText("Theme library")).toBeNull();
    expect(screen.queryByRole("button", { name: "Theme Studio" })).toBeNull();
    expect(b.state.listCalls).toBe(0);

    // Guest can still save a built-in personal theme.
    fireEvent.click(screen.getByRole("button", { name: /Arcane Light/i }));
    await waitFor(() => expect(b.state.setDefaultIds).toEqual(["arcane-light"]));
  });
});

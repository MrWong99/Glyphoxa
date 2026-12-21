import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, render, screen, fireEvent, waitFor, within } from "@testing-library/react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { useQuery } from "@connectrpc/connect-query";

import {
  CampaignService,
  ListCampaignsResponseSchema,
  ListThemesResponseSchema,
  SetActiveCampaignResponseSchema,
  CampaignSchema,
  GetCampaignRosterResponseSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { ImportCampaignButton } from "./ImportCampaignButton";

// The bundle upload rides the plain-fetch helper; mock it so the import flow is
// observable without a network/multipart round-trip.
// Only the upload is mocked: the error classification (isBundleBusy and the
// BundleRequestError it reads) stays real, so the 503 hint is tested end to end.
vi.mock("@/lib/download", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/download")>()),
  importCampaignBundle: vi.fn(),
}));
import { BundleRequestError, importCampaignBundle, type ImportSummary } from "@/lib/download";
const mockImport = vi.mocked(importCampaignBundle);

// Toasts are the unmount-proof feedback channel (they render outside the panel),
// so assert them directly rather than only the inline alert/dialog.
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), warning: vi.fn() } }));
import { toast } from "sonner";
const mockToast = vi.mocked(toast);

const summaryFixture: ImportSummary = {
  campaignId: "imported-1",
  name: "The Prancing Pony",
  agents: 2,
  nodes: 4,
  edges: 2,
  characters: 1,
  sessions: 0,
  lines: 0,
  chunks: 0,
  droppedParticipantRefs: 0,
  standInConsentsReset: 0,
  droppedJournalEntries: 0,
  themeAssets: 0,
  themeWallpapersOmitted: 0,
};

// A stateful backend: SetActiveCampaign records the switch; ListCampaigns +
// getCampaignRoster let probes prove the post-import invalidation and the switch
// sweep from the screen's side.
function mockBackend(calls: Record<string, number> = {}) {
  const bump = (m: string) => {
    calls[m] = (calls[m] ?? 0) + 1;
  };
  return createRouterTransport(({ service }) => {
    service(CampaignService, {
      listCampaigns: () => {
        bump("listCampaigns");
        return create(ListCampaignsResponseSchema, { campaigns: [] });
      },
      listThemes: () => {
        bump("listThemes");
        return create(ListThemesResponseSchema, { themes: [] });
      },
      setActiveCampaign: (req) => {
        bump("setActiveCampaign");
        return create(SetActiveCampaignResponseSchema, {
          campaign: create(CampaignSchema, { id: req.campaignId, name: "The Prancing Pony" }),
        });
      },
      getCampaignRoster: () => {
        bump("getCampaignRoster");
        return create(GetCampaignRosterResponseSchema, { roster: [] });
      },
    });
  });
}

function ListProbe() {
  const { data } = useQuery(CampaignService.method.listCampaigns, {});
  return <div data-testid="list-probe">{data ? "loaded" : "…"}</div>;
}

function RosterProbe() {
  const { data } = useQuery(CampaignService.method.getCampaignRoster, {});
  return <div data-testid="roster-probe">{data ? "loaded" : "…"}</div>;
}

function ThemesProbe() {
  const { data } = useQuery(CampaignService.method.listThemes, {});
  return <div data-testid="themes-probe">{data ? "loaded" : "…"}</div>;
}

function renderButton(calls?: Record<string, number>, onSwitched?: () => void) {
  return render(
    <Providers transport={mockBackend(calls)} queryClient={makeQueryClient()}>
      <ImportCampaignButton onSwitched={onSwitched} />
      <ListProbe />
      <RosterProbe />
      <ThemesProbe />
    </Providers>,
  );
}

// pickFile fires a change on the hidden file input with a bundle File.
function pickFile(name = "bundle.glyphoxa.json.gz") {
  const input = document.querySelector<HTMLInputElement>('input[type="file"]:not([multiple])')!;
  const file = new File(["{}"], name, { type: "application/gzip" });
  Object.defineProperty(input, "files", { value: [file], configurable: true });
  fireEvent.change(input);
}

beforeEach(() => {
  mockImport.mockReset();
  mockToast.success.mockReset();
  mockToast.error.mockReset();
  mockToast.warning.mockReset();
});

describe("ImportCampaignButton", () => {
  // Radix opens a dropdown menu from the keyboard on Enter, Space or ArrowDown.
  function openMenu() {
    const trigger = screen.getByRole("button", { name: "Import" });
    act(() => trigger.focus());
    fireEvent.keyDown(trigger, { key: "Enter" });
    return trigger;
  }

  it("is a menu offering a Campaign Bundle or a Foundry VTT export", () => {
    renderButton();
    const trigger = screen.getByRole("button", { name: "Import" });
    expect(trigger).toHaveAttribute("aria-haspopup", "menu");
    expect(screen.queryByRole("menu")).not.toBeInTheDocument();

    openMenu();
    expect(screen.getAllByRole("menuitem").map((item) => item.textContent)).toEqual([
      "Campaign Bundle…",
      "Foundry VTT export…",
    ]);
  });

  it("opens the bundle file picker from the menu, and the bundle flow runs as before", async () => {
    mockImport.mockResolvedValue(summaryFixture);
    renderButton();
    const input = document.querySelector<HTMLInputElement>('input[type="file"]')!;
    // The bundle picker still takes exactly one bundle file.
    expect(input.multiple).toBe(false);
    expect(input.accept).toBe(".gz,.json,application/gzip,application/json");
    const opened = vi.spyOn(input, "click");

    openMenu();
    fireEvent.click(screen.getByRole("menuitem", { name: "Campaign Bundle…" }));
    expect(opened).toHaveBeenCalledOnce();
    await waitFor(() => expect(screen.queryByRole("menu")).not.toBeInTheDocument());
    // Choosing the item uploads nothing by itself.
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();

    pickFile();
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Import$/ }));
    await waitFor(() => expect(mockImport).toHaveBeenCalledOnce());
    expect(
      within(await screen.findByRole("alertdialog")).getByRole("heading", { name: /Imported.*The Prancing Pony/ }),
    ).toBeInTheDocument();
  });

  it("opens the Foundry import dialog from the menu, and closes it again", async () => {
    renderButton();
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

    openMenu();
    fireEvent.click(screen.getByRole("menuitem", { name: "Foundry VTT export…" }));

    const dialog = await screen.findByRole("dialog", { name: "Import from Foundry VTT" });
    // Its picker is its own: several files, Foundry's formats.
    expect(document.querySelector<HTMLInputElement>('input[type="file"][multiple]')).not.toBeNull();
    // Opening it sent nothing down the bundle path.
    expect(mockImport).not.toHaveBeenCalled();

    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  });

  it("does not open the menu while a bundle is uploading", async () => {
    let finish: (s: ImportSummary) => void = () => {};
    mockImport.mockReturnValue(new Promise<ImportSummary>((resolve) => (finish = resolve)));
    renderButton();

    pickFile();
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Import$/ }));
    const busy = await screen.findByRole("button", { name: "Importing…" });
    expect(busy).toHaveAttribute("aria-busy", "true");

    act(() => busy.focus());
    fireEvent.keyDown(busy, { key: "Enter" });
    expect(screen.queryByRole("menu")).not.toBeInTheDocument();

    // The upload answers: the success prompt opens as it always did.
    await act(async () => finish(summaryFixture));
    expect(await screen.findByRole("alertdialog")).toBeInTheDocument();
  });

  it("confirms, uploads, then offers to switch to the imported campaign", async () => {
    mockImport.mockResolvedValue(summaryFixture);
    renderButton();

    // Pick a file → a confirm dialog gates the upload (no fire-on-pick).
    pickFile();
    const confirm = await screen.findByRole("alertdialog");
    expect(within(confirm).getByText(/bundle\.glyphoxa\.json\.gz/)).toBeInTheDocument();
    expect(mockImport).not.toHaveBeenCalled();

    // Confirm → the upload fires with the picked file.
    fireEvent.click(within(confirm).getByRole("button", { name: /^Import$/ }));
    await waitFor(() => expect(mockImport).toHaveBeenCalledOnce());
    expect(mockImport.mock.calls[0][0]).toBeInstanceOf(File);

    // Success dialog names the campaign and offers an explicit Switch (ADR-0053 d7:
    // import never auto-activates).
    const success = await screen.findByRole("alertdialog");
    expect(within(success).getByRole("heading", { name: /Imported.*The Prancing Pony/ })).toBeInTheDocument();
    expect(within(success).getByRole("button", { name: /Switch/ })).toBeInTheDocument();
    // A toast fires too — unmount-proof feedback if the panel closes mid-flow.
    await waitFor(() => expect(mockToast.success).toHaveBeenCalledWith(expect.stringMatching(/The Prancing Pony/)));
  });

  it("notes dropped participant refs in the success dialog when > 0 (plural)", async () => {
    mockImport.mockResolvedValue({ ...summaryFixture, droppedParticipantRefs: 2 });
    renderButton();

    pickFile();
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Import$/ }));

    const success = await screen.findByRole("alertdialog");
    // Warning note — import still SUCCEEDED, so it's phrased as a caveat, not an error.
    const note = within(success).getByText(
      /2 participant references could not be mapped and were dropped/i,
    );
    expect(note).toBeInTheDocument();
    // Warning styling (not error): guards against a mutation to the danger class.
    expect(note.closest(".gx-import-campaign__warning")).not.toBeNull();
    // The caveat ALSO rides an unmount-proof warning toast (mirrors the success
    // toast): an Escape between confirm-close and success-open can unmount the
    // dialog, and the note must not vanish with it.
    await waitFor(() =>
      expect(mockToast.warning).toHaveBeenCalledWith(
        expect.stringMatching(/2 participant references could not be mapped and were dropped/i),
      ),
    );
  });

  // ADR-0066: Stand-in Consent is never carried by a bundle, and a journal
  // entry whose player is not in the bundle is left out. Both are said, not
  // done silently.
  it("says how many stand-in consents were reset and journal entries left out", async () => {
    mockImport.mockResolvedValue({
      ...summaryFixture,
      standInConsentsReset: 2,
      droppedJournalEntries: 1,
    } as typeof summaryFixture);
    renderButton();

    pickFile();
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Import$/ }));

    const success = await screen.findByRole("alertdialog");
    const consents = within(success).getByText(/2 players' stand-in consent was not imported/);
    expect(consents.closest(".gx-import-campaign__warning")).not.toBeNull();
    expect(within(success).getByText(/1 session journal entry belonged to no imported character/)).toBeInTheDocument();
    await waitFor(() =>
      expect(mockToast.warning).toHaveBeenCalledWith(expect.stringMatching(/2 players' stand-in consent/)),
    );
    expect(mockToast.warning).toHaveBeenCalledWith(expect.stringMatching(/1 session journal entry/));
  });

  it("says nothing about stand-ins when the bundle had none to reset or drop", async () => {
    mockImport.mockResolvedValue({ ...summaryFixture });
    renderButton();

    pickFile();
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Import$/ }));

    const success = await screen.findByRole("alertdialog");
    expect(within(success).queryByText(/stand-in consent/)).toBeNull();
    expect(within(success).queryByText(/session journal/)).toBeNull();
    expect(mockToast.warning).not.toHaveBeenCalled();
  });

  it("phrases the dropped-refs note in the singular for exactly one", async () => {
    mockImport.mockResolvedValue({ ...summaryFixture, droppedParticipantRefs: 1 });
    renderButton();

    pickFile();
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Import$/ }));

    const success = await screen.findByRole("alertdialog");
    expect(
      within(success).getByText(/1 participant reference could not be mapped and was dropped/i),
    ).toBeInTheDocument();
  });

  it("shows NO dropped-refs note when none were dropped", async () => {
    mockImport.mockResolvedValue({ ...summaryFixture, droppedParticipantRefs: 0 });
    renderButton();

    pickFile();
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Import$/ }));

    const success = await screen.findByRole("alertdialog");
    expect(within(success).queryByText(/could not be mapped/i)).not.toBeInTheDocument();
    // No drops → no warning toast either (only the plain success toast).
    expect(mockToast.warning).not.toHaveBeenCalled();
  });

  it("toasts the failure so feedback survives a mid-upload panel dismissal", async () => {
    mockImport.mockRejectedValue(new Error("import failed"));
    renderButton();
    pickFile();
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Import$/ }));
    // The confirm dialog is already closed by Radix; without a toast a failure
    // after a panel dismissal would report nowhere.
    await waitFor(() => expect(mockToast.error).toHaveBeenCalledWith(expect.stringMatching(/import failed/)));
  });

  it("surfaces the server error message when the import fails", async () => {
    mockImport.mockRejectedValue(new Error("bundle too large (limit 32 MiB)"));
    renderButton();

    pickFile();
    const confirm = await screen.findByRole("alertdialog");
    fireEvent.click(within(confirm).getByRole("button", { name: /^Import$/ }));

    expect(await screen.findByText(/bundle too large/)).toBeInTheDocument();
  });

  it("turns a 503 (another bundle in progress) into a retry hint", async () => {
    mockImport.mockRejectedValue(
      new BundleRequestError("another import or export is in progress", 503),
    );
    renderButton();

    pickFile();
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Import$/ }));

    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent(/then try again/i);
    expect(alert).not.toHaveTextContent(/another import or export is in progress/);
  });

  it("refreshes the campaign list on import even when the switch is declined", async () => {
    mockImport.mockResolvedValue(summaryFixture);
    const calls: Record<string, number> = {};
    renderButton(calls);
    // Let the ListProbe seed the campaign-list cache first.
    await waitFor(() => expect(calls.listCampaigns).toBeGreaterThanOrEqual(1));
    const listedBefore = calls.listCampaigns;

    pickFile();
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Import$/ }));

    // Success prompt is up; decline the switch (Not now).
    const success = await screen.findByRole("alertdialog");
    fireEvent.click(within(success).getByRole("button", { name: /Not now/ }));

    // listCampaigns is sweep-INVARIANT, so the import must invalidate it explicitly
    // or the freshly imported campaign is invisible in the picker until a reload.
    await waitFor(() => expect(calls.listCampaigns).toBeGreaterThan(listedBefore));
    // Declining did NOT switch.
    expect(calls.setActiveCampaign ?? 0).toBe(0);
  });

  it("switches to the imported campaign and sweeps campaign-scoped caches", async () => {
    mockImport.mockResolvedValue(summaryFixture);
    const calls: Record<string, number> = {};
    const onSwitched = vi.fn();
    renderButton(calls, onSwitched);
    // Seed the roster probe (a campaign-scoped read the sweep must refetch).
    await waitFor(() => expect(calls.getCampaignRoster).toBeGreaterThanOrEqual(1));
    const rosterBefore = calls.getCampaignRoster;

    pickFile();
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Import$/ }));
    const success = await screen.findByRole("alertdialog");
    fireEvent.click(within(success).getByRole("button", { name: /Switch/ }));

    // The switch fired with the imported campaign's id…
    await waitFor(() => expect(calls.setActiveCampaign).toBe(1));
    // …its success ran the campaign-scoped sweep, refetching the roster probe…
    await waitFor(() => expect(calls.getCampaignRoster).toBeGreaterThan(rosterBefore));
    // …and told the parent so it can close the switcher panel.
    await waitFor(() => expect(onSwitched).toHaveBeenCalled());
  });

  // ADR-0076 §7 (#875): v8 Campaign Bundles carry custom Tenant Themes and
  // built-in Theme references; the success dialog reports what arrived and
  // refreshes the Tenant Theme Library cache when a custom theme was created.
  it("reports an imported custom theme with wallpapers and refreshes the theme library", async () => {
    mockImport.mockResolvedValue({
      ...summaryFixture,
      themeId: "theme-42",
      themeName: "Twilight Tavern (2)",
      themeAssets: 2,
      themeWallpapersOmitted: 0,
    });
    const calls: Record<string, number> = {};
    renderButton(calls);
    await waitFor(() => expect(calls.listThemes).toBeGreaterThanOrEqual(1));
    const themesBefore = calls.listThemes;

    pickFile();
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Import$/ }));

    const success = await screen.findByRole("alertdialog");
    const note = within(success).getByText(
      /Imported custom theme “Twilight Tavern \(2\)” with 2 wallpapers into your theme library\./,
    );
    expect(note.closest(".gx-import-campaign__note")).not.toBeNull();
    expect(mockToast.warning).not.toHaveBeenCalled();
    await waitFor(() => expect(calls.listThemes).toBeGreaterThan(themesBefore));
  });

  it("warns in both dialog and toast when custom theme wallpapers were omitted from the bundle", async () => {
    mockImport.mockResolvedValue({
      ...summaryFixture,
      themeId: "theme-99",
      themeName: "Saltmarsh Mist",
      themeAssets: 0,
      themeWallpapersOmitted: 1,
    });
    renderButton();

    pickFile();
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Import$/ }));

    const success = await screen.findByRole("alertdialog");
    expect(
      within(success).getByText(/Imported custom theme “Saltmarsh Mist” into your theme library\./),
    ).toBeInTheDocument();
    const warn = within(success).getByText(
      /1 theme wallpaper was not included in this bundle; the theme's color palette was imported without it\./,
    );
    expect(warn.closest(".gx-import-campaign__warning")).not.toBeNull();
    await waitFor(() =>
      expect(mockToast.warning).toHaveBeenCalledWith(
        expect.stringMatching(/1 theme wallpaper was not included in this bundle/),
      ),
    );
  });

  it("reports a built-in theme reference without invalidating listThemes", async () => {
    mockImport.mockResolvedValue({
      ...summaryFixture,
      themeBuiltinId: "arcane-light",
      themeName: "Arcane Light",
      themeAssets: 0,
      themeWallpapersOmitted: 0,
    });
    const calls: Record<string, number> = {};
    renderButton(calls);
    await waitFor(() => expect(calls.listThemes).toBeGreaterThanOrEqual(1));
    const themesBefore = calls.listThemes;

    pickFile();
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Import$/ }));

    const success = await screen.findByRole("alertdialog");
    expect(within(success).getByText(/Bundle referenced built-in theme “Arcane Light”\./)).toBeInTheDocument();
    expect(mockToast.warning).not.toHaveBeenCalled();
    // Built-in references do not add a row to the Tenant theme library.
    expect(calls.listThemes).toBe(themesBefore);
  });
});

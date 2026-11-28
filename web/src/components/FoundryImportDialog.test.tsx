import { describe, it, expect, vi, beforeEach } from "vitest";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { useQuery } from "@connectrpc/connect-query";

import {
  CampaignService,
  CampaignSchema,
  ListCampaignsResponseSchema,
  SetActiveCampaignResponseSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { FoundryImportDialog } from "./FoundryImportDialog";

// Only the upload is mocked: BundleRequestError and the 503/413 classification
// stay real, so every error mapping is tested against what the helper throws.
vi.mock("@/lib/download", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/download")>()),
  importFoundryExport: vi.fn(),
}));
import { BundleRequestError, importFoundryExport, type FoundryImportSummary } from "@/lib/download";
const mockImport = vi.mocked(importFoundryExport);

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), warning: vi.fn(), info: vi.fn() } }));
import { toast } from "sonner";
const mockToast = vi.mocked(toast);

const summaryFixture: FoundryImportSummary = {
  campaignId: "imported-f1",
  name: "Stormwreck Isle",
  agents: 0,
  nodes: 1234,
  edges: 31,
  characters: 0,
  sessions: 0,
  lines: 0,
  chunks: 0,
  droppedParticipantRefs: 0,
  maps: 6,
  pins: 17,
  notices: [],
};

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
      setActiveCampaign: (req) => {
        bump("setActiveCampaign");
        return create(SetActiveCampaignResponseSchema, {
          campaign: create(CampaignSchema, { id: req.campaignId, name: "Stormwreck Isle" }),
        });
      },
    });
  });
}

function ListProbe() {
  const { data } = useQuery(CampaignService.method.listCampaigns, {});
  return <div data-testid="list-probe">{data ? "loaded" : "…"}</div>;
}

function renderDialog(calls?: Record<string, number>) {
  const onClose = vi.fn();
  const onSwitched = vi.fn();
  render(
    <Providers transport={mockBackend(calls)} queryClient={makeQueryClient()}>
      <FoundryImportDialog open onClose={onClose} onSwitched={onSwitched} />
      <ListProbe />
    </Providers>,
  );
  return { onClose, onSwitched, dialog: screen.getByRole("dialog", { name: "Import from Foundry VTT" }) };
}

const zip = (name = "stormwreck.zip") => new File(["PK"], name, { type: "application/zip" });
const json = (name = "fvtt-JournalEntry-inn.json") => new File(["{}"], name, { type: "application/json" });

// A File whose reported size is `bytes` without allocating them.
function sized(file: File, bytes: number): File {
  Object.defineProperty(file, "size", { value: bytes });
  return file;
}

function pick(...files: File[]) {
  const input = document.querySelector<HTMLInputElement>('input[type="file"][multiple]')!;
  Object.defineProperty(input, "files", { value: files, configurable: true });
  fireEvent.change(input);
}

const importButton = () => screen.getByRole("button", { name: "Import" });

beforeEach(() => {
  mockImport.mockReset();
  mockToast.success.mockReset();
  mockToast.error.mockReset();
});

describe("FoundryImportDialog", () => {
  it("says what to upload and whose content it is, and waits for files", () => {
    const { dialog } = renderDialog();

    expect(within(dialog).getByText(/zip of your world folder/)).toBeInTheDocument();
    expect(within(dialog).getByText(/Export Data/)).toBeInTheDocument();
    expect(within(dialog).getByText(/only when they are inside the zip/)).toBeInTheDocument();
    expect(
      within(dialog).getByText(
        "Only import content you have the right to use. Purchased adventures and modules stay under their own licence.",
      ),
    ).toBeInTheDocument();

    // The picker takes several files of the kinds Foundry exports.
    const input = document.querySelector<HTMLInputElement>('input[type="file"]')!;
    expect(input.multiple).toBe(true);
    expect(input.accept).toBe(".zip,.json,.yml,.yaml,application/zip,application/json");
    expect(within(dialog).getByRole("button", { name: "Choose files…" })).toBeInTheDocument();

    // Foundry's own visibility is the default.
    const visibility = within(dialog).getByRole("group", { name: "Visibility" });
    expect(within(visibility).getByRole("button", { name: "Keep Foundry's visibility" })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    expect(within(visibility).getByRole("button", { name: "Let NPCs know everything" })).toHaveAttribute(
      "aria-pressed",
      "false",
    );
    expect(within(dialog).getByText(/could not read in Foundry become GM-only/)).toBeInTheDocument();

    // Nothing to send yet.
    expect(importButton()).toBeDisabled();
    expect(mockImport).not.toHaveBeenCalled();
  });

  it("lists the chosen files with their total size", () => {
    const { dialog } = renderDialog();
    pick(sized(zip(), 3 * 1024 * 1024), sized(json(), 512 * 1024));

    expect(within(dialog).getByText("stormwreck.zip")).toBeInTheDocument();
    expect(within(dialog).getByText("fvtt-JournalEntry-inn.json")).toBeInTheDocument();
    expect(within(dialog).getByText("2 files, 3.5 MB in total")).toBeInTheDocument();
    expect(importButton()).toBeEnabled();
  });

  it("uploads the files, then reports counts and notices and offers the switch", async () => {
    mockImport.mockResolvedValue({
      ...summaryFixture,
      notices: [
        { code: "foundry_pages_skipped", count: 4 },
        { code: "foundry_images_missing", count: 2 },
        // A code this build does not know is not shown — never as a raw key.
        { code: "foundry_from_the_future", count: 9 },
      ],
    });
    const calls: Record<string, number> = {};
    const { onClose, onSwitched } = renderDialog(calls);
    await waitFor(() => expect(calls.listCampaigns).toBeGreaterThanOrEqual(1));
    const listedBefore = calls.listCampaigns;

    const files = [zip(), json()];
    pick(...files);
    fireEvent.click(importButton());

    await waitFor(() => expect(mockImport).toHaveBeenCalledOnce());
    expect(mockImport.mock.calls[0][0]).toEqual(files);
    expect(mockImport.mock.calls[0][1]).toEqual({ visibility: "foundry" });

    const result = await screen.findByRole("dialog", { name: "Imported “Stormwreck Isle”" });
    const counts = within(result).getByRole("list", { name: "What was imported" });
    expect(within(counts).getAllByRole("listitem").map((item) => item.textContent)).toEqual([
      "1,234Entries",
      "31Connections",
      "6Maps",
      "17Pins",
    ]);

    const notices = within(result).getByRole("list", { name: "Worth knowing" });
    const sentences = within(notices).getAllByRole("listitem").map((item) => item.textContent);
    expect(sentences).toHaveLength(2);
    expect(sentences[0]).toMatch(/Journal pages without text.*: 4/);
    expect(sentences[1]).toMatch(/Map images that were not in the upload: 2/);
    expect(result).not.toHaveTextContent(/foundry_/);

    // The new campaign shows up in the lists before any switch decision…
    await waitFor(() => expect(calls.listCampaigns).toBeGreaterThan(listedBefore));
    expect(mockToast.success).toHaveBeenCalledWith(expect.stringMatching(/Stormwreck Isle/));
    // …and it did not become the Active Campaign by itself (ADR-0053 d7).
    expect(calls.setActiveCampaign ?? 0).toBe(0);

    fireEvent.click(within(result).getByRole("button", { name: "Switch" }));
    await waitFor(() => expect(calls.setActiveCampaign).toBe(1));
    expect(onClose).toHaveBeenCalled();
    await waitFor(() => expect(onSwitched).toHaveBeenCalled());
  });

  it("shows no notice list when the converter had nothing to say, and can be left without switching", async () => {
    mockImport.mockResolvedValue(summaryFixture);
    const calls: Record<string, number> = {};
    const { onClose } = renderDialog(calls);

    pick(zip());
    fireEvent.click(importButton());

    const result = await screen.findByRole("dialog", { name: "Imported “Stormwreck Isle”" });
    expect(within(result).queryByRole("list", { name: "Worth knowing" })).not.toBeInTheDocument();

    fireEvent.click(within(result).getByRole("button", { name: "Not now" }));
    expect(onClose).toHaveBeenCalled();
    expect(calls.setActiveCampaign ?? 0).toBe(0);
  });

  it("sends the visibility the GM chose", async () => {
    mockImport.mockResolvedValue(summaryFixture);
    const { dialog } = renderDialog();

    fireEvent.click(within(dialog).getByRole("button", { name: "Let NPCs know everything" }));
    // The helper line follows the choice.
    expect(within(dialog).getByText(/Only secret blocks and GM notes stay GM-only/)).toBeInTheDocument();
    expect(within(dialog).queryByText(/could not read in Foundry become GM-only/)).not.toBeInTheDocument();

    pick(zip());
    fireEvent.click(importButton());
    await waitFor(() => expect(mockImport).toHaveBeenCalledOnce());
    expect(mockImport.mock.calls[0][1]).toEqual({ visibility: "open" });
  });

  it("refuses files over 96 MB before uploading anything", () => {
    const { dialog } = renderDialog();
    pick(sized(zip("huge.zip"), 90 * 1024 * 1024), sized(zip("maps.zip"), 7 * 1024 * 1024));

    const alert = within(dialog).getByRole("alert");
    expect(alert).toHaveTextContent(/97 MB/);
    expect(alert).toHaveTextContent(/at most 96 MB/);
    expect(importButton()).toBeDisabled();
    fireEvent.click(importButton());
    expect(mockImport).not.toHaveBeenCalled();

    // Exactly at the cap is fine; a new pick replaces the refused one.
    pick(sized(zip("fits.zip"), 96 * 1024 * 1024));
    expect(within(dialog).queryByRole("alert")).not.toBeInTheDocument();
    expect(importButton()).toBeEnabled();
  });

  describe("when the import is refused", () => {
    async function failWith(err: unknown) {
      mockImport.mockRejectedValue(err);
      const view = renderDialog();
      pick(zip());
      fireEvent.click(importButton());
      const alert = await within(view.dialog).findByRole("alert");
      return { ...view, alert };
    }

    it("turns a 503 into the shared 'another bundle is running' retry hint", async () => {
      const { alert } = await failWith(
        new BundleRequestError("another campaign import or export is in progress; retry shortly", 503),
      );
      expect(alert).toHaveTextContent(/then try again/i);
      expect(alert).not.toHaveTextContent(/retry shortly/);
    });

    it("answers a 413 with the Foundry-specific too-large message", async () => {
      const { alert } = await failWith(new BundleRequestError("upload exceeds maximum size", 413));
      expect(alert).toHaveTextContent(/too large/i);
      expect(alert).toHaveTextContent(/in parts/);
      expect(alert).not.toHaveTextContent("upload exceeds maximum size");
    });

    it.each([
      ["foundry_empty", /No journal entries, actors or scenes were found/],
      ["foundry_too_many_entries", /more entries than one import can take/],
      ["foundry_bad_option", /visibility choice was not understood/],
    ])("localizes the known error code %s", async (code, copy) => {
      const { alert } = await failWith(new BundleRequestError("server english", 400, code));
      expect(alert).toHaveTextContent(copy);
      expect(alert).not.toHaveTextContent("server english");
    });

    it("shows the server's own message for a code it does not know, or none", async () => {
      const { alert } = await failWith(
        new BundleRequestError("world.json is not valid JSON", 400, "foundry_something_new"),
      );
      expect(alert).toHaveTextContent("world.json is not valid JSON");
    });

    it("keeps the files and the choice for the retry", async () => {
      const { dialog, onClose } = await failWith(new Error("connection lost"));
      expect(within(dialog).getByRole("alert")).toHaveTextContent("connection lost");
      expect(within(dialog).getByText("stormwreck.zip")).toBeInTheDocument();
      expect(onClose).not.toHaveBeenCalled();

      mockImport.mockResolvedValue(summaryFixture);
      fireEvent.click(importButton());
      expect(await screen.findByRole("dialog", { name: "Imported “Stormwreck Isle”" })).toBeInTheDocument();
    });
  });

  it("renders nothing while closed", () => {
    render(
      <Providers transport={mockBackend()} queryClient={makeQueryClient()}>
        <FoundryImportDialog open={false} onClose={() => {}} />
      </Providers>,
    );
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });
});

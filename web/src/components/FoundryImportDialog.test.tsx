import { useState } from "react";
import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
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
import { de, en } from "@/i18n/messages/components";
import { FoundryImportDialog } from "./FoundryImportDialog";

// Only the upload is mocked: BundleRequestError and the 503/413 classification
// stay real, so every error mapping is tested against what the helper throws.
vi.mock("@/lib/download", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/download")>()),
  importFoundryExport: vi.fn(),
}));
import {
  BundleRequestError,
  FOUNDRY_MAX_FILES,
  FOUNDRY_MAX_PICK_BYTES,
  FOUNDRY_MAX_UPLOAD_BYTES,
  importFoundryExport,
  type FoundryImportSummary,
} from "@/lib/download";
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
  standInConsentsReset: 0,
  droppedJournalEntries: 0,
  themeAssets: 0,
  themeWallpapersOmitted: 0,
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
    // No YAML: the server does not read it, and says so when it gets some.
    expect(input.accept).toBe(".zip,.json,application/zip,application/json");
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

  // Every notice code the converter can attach (counts.notices in
  // internal/foundry/foundry.go). A code the server sends and the dialog has no
  // sentence for is dropped without a trace, so a new one has to be added here
  // and to NOTICE_COPY together.
  const SERVER_NOTICE_CODES = [
    "foundry_pages_skipped",
    "foundry_journals_empty",
    "foundry_actors_skipped",
    "foundry_actors_no_bio",
    "foundry_scenes_skipped",
    "foundry_images_missing",
    "foundry_images_unsupported",
    "foundry_images_over_budget",
    "foundry_pins_dropped",
    "foundry_pins_approximate",
    "foundry_text_truncated",
    "foundry_module_content",
    "foundry_files_ignored",
    "foundry_links_dropped",
    "foundry_ownership_missing",
    "foundry_yaml_skipped",
    "foundry_documents_dropped",
    "foundry_notes_private",
    "foundry_legacy_db_unverified",
  ];

  it("has a sentence for every notice code the server can send", async () => {
    // A distinct count per code (2001, 2002, …) so each sentence can be told apart.
    mockImport.mockResolvedValue({
      ...summaryFixture,
      notices: SERVER_NOTICE_CODES.map((code, i) => ({ code, count: 2001 + i })),
    });
    renderDialog();
    pick(zip());
    fireEvent.click(importButton());

    const result = await screen.findByRole("dialog", { name: "Imported “Stormwreck Isle”" });
    const notices = within(result).getByRole("list", { name: "Worth knowing" });
    const sentences = within(notices).getAllByRole("listitem").map((item) => item.textContent ?? "");
    const missing = SERVER_NOTICE_CODES.filter(
      (_, i) => !sentences.some((text) => text.includes((2001 + i).toLocaleString("en"))),
    );
    expect(missing).toEqual([]);
    expect(sentences).toHaveLength(SERVER_NOTICE_CODES.length);
    for (const text of sentences) {
      expect(text).not.toMatch(/foundry_/);
      expect(text).not.toMatch(/\{\w+\}/);
    }
  });

  it("says how many map notes came in GM-only because their journal entry or page is missing", async () => {
    mockImport.mockResolvedValue({ ...summaryFixture, notices: [{ code: "foundry_notes_private", count: 1234 }] });
    renderDialog();
    pick(zip());
    fireEvent.click(importButton());

    const result = await screen.findByRole("dialog", { name: "Imported “Stormwreck Isle”" });
    const notices = within(result).getByRole("list", { name: "Worth knowing" });
    const [pins] = within(notices).getAllByRole("listitem").map((item) => item.textContent);
    expect(pins).toMatch(/^Map notes that came in GM-only because .* is not in the import: 1,234\. Share those pins yourself/);
  });

  it("says why documents without ownership came in GM-only, and which choice changes that", async () => {
    mockImport.mockResolvedValue({
      ...summaryFixture,
      notices: [
        { code: "foundry_ownership_missing", count: 12 },
        { code: "foundry_links_dropped", count: 3456 },
      ],
    });
    renderDialog();
    pick(zip());
    fireEvent.click(importButton());

    const result = await screen.findByRole("dialog", { name: "Imported “Stormwreck Isle”" });
    const notices = within(result).getByRole("list", { name: "Worth knowing" });
    const [ownership, links] = within(notices).getAllByRole("listitem").map((item) => item.textContent);
    expect(ownership).toMatch(/no sharing information.*GM-only: 12\./);
    // Names the choice by the label it has in this dialog.
    expect(ownership).toContain(`“${en["components.foundryVisibilityOpen"]}”`);
    expect(links).toMatch(/Links between entries.*1,000.*20,000.*: 3,456\./);
    expect(links).toMatch(/text of the entries is unaffected/);
  });

  it("says that YAML files were not read, and what to do about it", async () => {
    mockImport.mockResolvedValue({ ...summaryFixture, notices: [{ code: "foundry_yaml_skipped", count: 1234 }] });
    renderDialog();
    pick(zip());
    fireEvent.click(importButton());

    const result = await screen.findByRole("dialog", { name: "Imported “Stormwreck Isle”" });
    const notices = within(result).getByRole("list", { name: "Worth knowing" });
    const [yaml] = within(notices).getAllByRole("listitem").map((item) => item.textContent);
    expect(yaml).toMatch(/^YAML files are not read: 1,234\. Unpack the compendium again without the --yaml option/);
    expect(yaml).toMatch(/JSON is the Foundry CLI's default/);
    expect(yaml).toMatch(/came from that copy alone, so check how it is shared\.$/);
  });

  // A file or a document that was left out can hold another copy of an entry
  // that was imported, shared less widely than the copy that was read.
  it("says what was left out, and to check the sharing of entries that are stored twice", async () => {
    mockImport.mockResolvedValue({
      ...summaryFixture,
      notices: [
        { code: "foundry_files_ignored", count: 3 },
        { code: "foundry_documents_dropped", count: 524288 },
      ],
    });
    renderDialog();
    pick(zip());
    fireEvent.click(importButton());

    const result = await screen.findByRole("dialog", { name: "Imported “Stormwreck Isle”" });
    const notices = within(result).getByRole("list", { name: "Worth knowing" });
    const [files, documents] = within(notices).getAllByRole("listitem").map((item) => item.textContent);
    expect(files).toMatch(/^Files that were not recognised and were ignored: 3\. .*copy that could be read, so check how it is shared\.$/);
    expect(documents).toMatch(
      /^Records in a database that were damaged or too large and could not be read: 524,288\. .*copy that could be read, which may be an older version, so check its text and how it is shared\.$/,
    );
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

  it("refuses a pick the 64 MB upload cannot hold before uploading anything", () => {
    const { dialog } = renderDialog();
    pick(sized(zip("huge.zip"), 60 * 1024 * 1024), sized(zip("maps.zip"), 7 * 1024 * 1024));

    const alert = within(dialog).getByRole("alert");
    expect(alert).toHaveTextContent(/67 MB/);
    expect(alert).toHaveTextContent(/at most 64 MB/);
    expect(importButton()).toBeDisabled();
    fireEvent.click(importButton());
    expect(mockImport).not.toHaveBeenCalled();
  });

  // The server caps the WHOLE multipart body at 64 MiB, and that body is the
  // files plus a boundary and headers per part plus the visibility field. So
  // the pick has to stay a margin below the cap, or a pick the dialog accepts
  // is answered with a 413 after the whole upload has run.
  it("leaves room under the server's cap for the multipart envelope", () => {
    expect(FOUNDRY_MAX_UPLOAD_BYTES).toBe(64 * 1024 * 1024);
    expect(FOUNDRY_MAX_UPLOAD_BYTES - FOUNDRY_MAX_PICK_BYTES).toBeGreaterThanOrEqual(1024 * 1024);

    const { dialog } = renderDialog();
    // What the cap itself would hold is already too much for the files alone…
    pick(sized(zip("at-the-cap.zip"), FOUNDRY_MAX_UPLOAD_BYTES));
    expect(within(dialog).getByRole("alert")).toHaveTextContent(/at most 64 MB/);
    expect(importButton()).toBeDisabled();

    pick(sized(zip("one-byte-over.zip"), FOUNDRY_MAX_PICK_BYTES + 1));
    expect(within(dialog).getByRole("alert")).toBeInTheDocument();
    expect(importButton()).toBeDisabled();

    // …and exactly the margin below it is fine; a new pick replaces the refused one.
    pick(sized(zip("fits.zip"), FOUNDRY_MAX_PICK_BYTES));
    expect(within(dialog).queryByRole("alert")).not.toBeInTheDocument();
    expect(importButton()).toBeEnabled();
  });

  it("refuses more files than one upload takes before uploading anything", () => {
    expect(FOUNDRY_MAX_FILES).toBe(64);
    const { dialog } = renderDialog();
    const many = (n: number) => Array.from({ length: n }, (_, i) => json(`fvtt-JournalEntry-${i}.json`));

    pick(...many(65));
    const alert = within(dialog).getByRole("alert");
    expect(alert).toHaveTextContent(/at most 64 files/);
    expect(alert).toHaveTextContent(/zip/i);
    expect(importButton()).toBeDisabled();
    fireEvent.click(importButton());
    expect(mockImport).not.toHaveBeenCalled();

    // The server refuses on the 65th part, so 64 go through.
    pick(...many(64));
    expect(within(dialog).queryByRole("alert")).not.toBeInTheDocument();
    expect(importButton()).toBeEnabled();
  });

  // The upload outlives the dialog's view of it: the form swaps to the result
  // inside the SAME dialog, so what opened it is still known when it closes.
  it("returns focus to what opened it when the result view is dismissed", async () => {
    mockImport.mockResolvedValue(summaryFixture);
    function Harness() {
      const [open, setOpen] = useState(false);
      return (
        <Providers transport={mockBackend()} queryClient={makeQueryClient()}>
          <button type="button" onClick={() => setOpen(true)}>
            opener
          </button>
          <FoundryImportDialog open={open} onClose={() => setOpen(false)} />
        </Providers>
      );
    }
    render(<Harness />);
    const opener = screen.getByRole("button", { name: "opener" });
    act(() => opener.focus());
    fireEvent.click(opener);
    await screen.findByRole("dialog", { name: "Import from Foundry VTT" });

    pick(zip());
    fireEvent.click(importButton());
    const result = await screen.findByRole("dialog", { name: "Imported “Stormwreck Isle”" });
    // Focus stays inside the dialog across the swap, not on the page behind it.
    await waitFor(() => expect(result.contains(document.activeElement)).toBe(true));

    fireEvent.click(within(result).getByRole("button", { name: "Not now" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    await waitFor(() => expect(opener).toHaveFocus());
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
      // The toast says the same thing, in the GM's language too.
      expect(mockToast.error).toHaveBeenCalledOnce();
      expect(mockToast.error.mock.calls[0][0]).toMatch(/^Couldn't import campaign: .*then try again/i);
      expect(mockToast.error.mock.calls[0][0]).not.toMatch(/retry shortly/);
    });

    it("answers a 413 with the Foundry-specific too-large message", async () => {
      const { alert } = await failWith(new BundleRequestError("upload exceeds maximum size", 413));
      expect(alert).toHaveTextContent(/too large/i);
      expect(alert).toHaveTextContent(/in parts/);
      expect(alert).not.toHaveTextContent("upload exceeds maximum size");
    });

    it.each([
      ["foundry_empty", /No journal entries, actors or scenes were found/],
      ["foundry_only_yaml", /only YAML files, which are not read\. Unpack the compendium again without the --yaml option/],
      ["foundry_too_many_entries", /more entries than one import can take/],
      ["foundry_too_much_text", /more text than one import can take/],
      ["foundry_too_slow", /took too long and was stopped/],
      ["foundry_bad_option", /visibility choice was not understood/],
      // A stale page, or a count the client check let through.
      ["upload_too_many_files", /at most 64 files/],
    ])("localizes the known error code %s", async (code, copy) => {
      const { alert } = await failWith(new BundleRequestError("server english", 400, code));
      expect(alert).toHaveTextContent(copy);
      expect(alert).not.toHaveTextContent("server english");
      expect(alert).not.toHaveTextContent(/\{\w+\}/);
    });

    // The inline alert lives in a dialog the GM may have navigated away from
    // by the time the server answers; the toast is anchored in the shell.
    it("also raises a toast, so a refusal is heard after the dialog is gone", async () => {
      await failWith(new BundleRequestError("server english", 400, "foundry_empty"));
      expect(mockToast.error).toHaveBeenCalledOnce();
      expect(mockToast.error).toHaveBeenCalledWith(
        expect.stringMatching(/^Couldn't import campaign: No journal entries, actors or scenes were found/),
      );
      expect(mockToast.success).not.toHaveBeenCalled();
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

  // The German catalog is not rendered by these tests; pin the terms the rest
  // of the German UI has settled on.
  describe("German copy", () => {
    const foundry = Object.entries(de).filter(([key]) => key.startsWith("components.foundry"));

    it("says „nur für GM“ like the rest of the UI, never „nur für den GM“", () => {
      for (const [key, text] of foundry) expect(text, key).not.toMatch(/nur für den GM/i);
      expect(de["components.foundryVisibilityFoundryHint"]).toMatch(/nur für GM/);
      expect(de["components.foundryVisibilityOpenHint"]).toMatch(/nur für GM/);
      // No doubled „Nur … nur“.
      expect(de["components.foundryVisibilityOpenHint"]).not.toMatch(/Nur geheime/);
    });

    it("has the reviewed sentences", () => {
      expect(de["components.foundryTooLarge"]).not.toMatch(/entpackt mehr/);
      expect(de["components.foundryNoticeImagesOverBudget"]).not.toMatch(/trug/);
      expect(de["components.foundryErrorBadOption"]).not.toMatch(/nicht verstanden/);
    });

    it("explains the ownership and link notices in the dialog's own terms", () => {
      const ownership = de["components.foundryNoticeOwnershipMissing"];
      expect(ownership).toMatch(/nur für GM/);
      expect(ownership).toContain(`„${de["components.foundryVisibilityOpen"]}“`);
      expect(ownership).toContain("{count}");
      const links = de["components.foundryNoticeLinksDropped"];
      expect(links).toMatch(/1\.000/);
      expect(links).toMatch(/20\.000/);
      expect(links).toContain("{count}");
    });

    it("never calls the GM „SL“: the German UI says GM", () => {
      for (const [key, text] of foundry) expect(text, key).not.toMatch(/\bSL\b|Spielleit/);
    });

    it("names no size the server does not enforce", () => {
      for (const [key, text] of foundry) expect(text, key).not.toMatch(/96/);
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

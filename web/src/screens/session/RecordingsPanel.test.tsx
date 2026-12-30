import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";

vi.mock("sonner", () => ({
  toast: Object.assign(vi.fn(), { error: vi.fn(), success: vi.fn(), warning: vi.fn(), dismiss: vi.fn() }),
  Toaster: () => null,
}));

import {
  DeleteRecordingResponseSchema,
  ListRecordingsResponseSchema,
  RecordingSchema,
  SessionService,
  type Recording,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { tEn } from "@/actions/testKit";
import {
  RecordingsPanel,
  formatRecordingDuration,
  formatRecordingExpiry,
  formatRecordingSize,
} from "./RecordingsPanel";

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const NOW = new Date("2026-12-30T20:00:00Z").getTime();

function makeRec(over: Partial<Omit<Recording, "$typeName" | "$unknown">> = {}): Recording {
  return create(RecordingSchema, {
    id: "rec-1",
    voiceSessionId: "vs-1",
    campaignId: "camp-1",
    status: "ready",
    contentType: "audio/ogg",
    sizeBytes: BigInt(1536 * 1024), // 1.5 MB
    durationMs: BigInt(3_665_000), // 1:01:05
    startedAt: timestampFromDate(new Date("2026-12-30T18:00:00Z")),
    endedAt: timestampFromDate(new Date("2026-12-30T19:01:05Z")),
    expiresAt: timestampFromDate(new Date(NOW + 5 * 24 * 60 * 60 * 1000)),
    createdAt: timestampFromDate(new Date("2026-12-30T18:00:00Z")),
    lastError: "",
    ...over,
  });
}

function renderPanel(recordings: Recording[], opts: { failList?: boolean; onDelete?: (id: string) => void } = {}) {
  let rows = [...recordings];
  const transport = createRouterTransport(({ service }) => {
    service(SessionService, {
      listRecordings: () => {
        if (opts.failList) throw new ConnectError("db down", Code.Internal);
        return create(ListRecordingsResponseSchema, { recordings: rows });
      },
      deleteRecording: (req) => {
        opts.onDelete?.(req.id);
        rows = rows.filter((r) => r.id !== req.id);
        return create(DeleteRecordingResponseSchema, {});
      },
    });
  });

  return render(
    <Providers transport={transport} queryClient={makeQueryClient()}>
      <RecordingsPanel now={NOW} />
    </Providers>,
  );
}

describe("RecordingsPanel formatting helpers", () => {
  it("formats durations as MM:SS and H:MM:SS", () => {
    expect(formatRecordingDuration(BigInt(0))).toBe("00:00");
    expect(formatRecordingDuration(BigInt(65_000))).toBe("01:05");
    expect(formatRecordingDuration(BigInt(3_665_000))).toBe("1:01:05");
  });

  it("formats byte sizes according to display language", () => {
    expect(formatRecordingSize(BigInt(512), "en")).toBe("512 B");
    expect(formatRecordingSize(BigInt(1536 * 1024), "en")).toBe("1.5 MB");
    expect(formatRecordingSize(BigInt(1536 * 1024), "de")).toBe("1,5 MB");
  });

  it("marks expiry under 24 hours as urgent", () => {
    expect(formatRecordingExpiry(NOW + 5 * 24 * 3600_000, NOW, tEn)).toEqual({
      label: "Expires in 5 days",
      urgent: false,
    });
    expect(formatRecordingExpiry(NOW + 30 * 3600_000, NOW, tEn)).toEqual({
      label: "Expires in 1 day",
      urgent: false,
    });
    expect(formatRecordingExpiry(NOW + 23.5 * 3600_000, NOW, tEn)).toEqual({
      label: "Expires in 23 hours",
      urgent: true,
    });
    expect(formatRecordingExpiry(NOW + 12 * 3600_000, NOW, tEn)).toEqual({
      label: "Expires in 12 hours",
      urgent: true,
    });
    expect(formatRecordingExpiry(NOW + 1.5 * 3600_000, NOW, tEn)).toEqual({
      label: "Expires in 1 hour",
      urgent: true,
    });
    expect(formatRecordingExpiry(NOW + 20 * 60_000, NOW, tEn)).toEqual({
      label: "Expires in under an hour",
      urgent: true,
    });
    expect(formatRecordingExpiry(NOW - 1000, NOW, tEn)).toEqual({
      label: "Expired",
      urgent: true,
    });
  });
});

describe("RecordingsPanel", () => {
  it("renders a clean empty state explaining how to record and TTL retention", async () => {
    renderPanel([]);
    expect(await screen.findByText("No recordings yet")).toBeInTheDocument();
    expect(screen.getByText(/\/record start/i)).toBeInTheDocument();
    expect(screen.getByText(/retention period/i)).toBeInTheDocument();
  });

  it("surfaces a load error inline rather than a false empty state", async () => {
    renderPanel([], { failList: true });
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent(/Couldn't load recordings/);
  });

  it("renders ready, recording, and failed rows with audio player, download link, urgent TTL, lastError, and confirmed delete", async () => {
    const deleted: string[] = [];
    renderPanel(
      [
        makeRec({
          id: "rec-active",
          status: "recording",
          durationMs: BigInt(0),
          sizeBytes: BigInt(0),
          expiresAt: timestampFromDate(new Date(NOW + 7 * 24 * 3600_000)),
        }),
        makeRec({
          id: "rec-ready",
          status: "ready",
          expiresAt: timestampFromDate(new Date(NOW + 6 * 3600_000)), // <24h -> urgent
          lastError: "Stopped early: storage quota reached",
        }),
        makeRec({
          id: "rec-failed",
          status: "failed",
          durationMs: BigInt(15_000),
          sizeBytes: BigInt(0),
          lastError: "Encoder failed",
          expiresAt: timestampFromDate(new Date(NOW + 3 * 24 * 3600_000)),
        }),
      ],
      { onDelete: (id) => deleted.push(id) },
    );

    const activeRow = await waitFor(() => {
      const el = document.querySelector<HTMLElement>('[data-recording-id="rec-active"]');
      expect(el).not.toBeNull();
      return el!;
    });
    expect(within(activeRow).getByText("Recording")).toBeInTheDocument();
    expect(activeRow.querySelector("audio")).toBeNull();
    expect(within(activeRow).queryByRole("link", { name: /Download/i })).toBeNull();
    expect(within(activeRow).getByRole("button", { name: /Delete/i })).toBeDisabled();

    const readyRow = document.querySelector<HTMLElement>('[data-recording-id="rec-ready"]')!;
    expect(within(readyRow).getByText("Ready")).toBeInTheDocument();
    expect(within(readyRow).getByTestId("recording-duration")).toHaveTextContent("1:01:05");
    expect(within(readyRow).getByTestId("recording-size")).toHaveTextContent("1.5 MB");
    const expiry = within(readyRow).getByTestId("recording-expiry");
    expect(expiry).toHaveTextContent("Expires in 6 hours");
    expect(expiry).toHaveAttribute("data-urgent", "true");
    expect(within(readyRow).getByTestId("recording-last-error")).toHaveTextContent(
      "Note: Stopped early: storage quota reached",
    );

    const audio = readyRow.querySelector("audio")!;
    expect(audio).not.toBeNull();
    expect(audio).toHaveAttribute("preload", "metadata");
    expect(audio).toHaveAttribute("src", "/api/v1/recordings/rec-ready/audio?campaign=camp-1");

    const dl = within(readyRow).getByRole("link", { name: /Download recording from .+ \(\.ogg\)/i });
    expect(dl).toHaveAttribute("href", "/api/v1/recordings/rec-ready/audio?campaign=camp-1&download=1");

    const failedRow = document.querySelector<HTMLElement>('[data-recording-id="rec-failed"]')!;
    expect(within(failedRow).getByText("Failed")).toBeInTheDocument();
    expect(failedRow.querySelector("audio")).toBeNull();
    expect(within(failedRow).getByTestId("recording-last-error")).toHaveTextContent("Note: Encoder failed");

    // Delete requires confirmation via ConfirmDialog
    fireEvent.click(within(readyRow).getByRole("button", { name: /Delete/i }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText("Delete this recording?")).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete recording" }));

    await waitFor(() => expect(deleted).toEqual(["rec-ready"]));
    await waitFor(() => expect(document.querySelector('[data-recording-id="rec-ready"]')).toBeNull());
  });
});

import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { toast } from "sonner";

vi.mock("sonner", () => ({
  toast: Object.assign(vi.fn(), { error: vi.fn(), success: vi.fn(), warning: vi.fn(), dismiss: vi.fn() }),
  Toaster: () => null,
}));

import {
  AgentMemoryChunkSchema,
  AgentMemorySessionSchema,
  CampaignService,
  DetachAgentMemoryResponseSchema,
  ListAgentMemoryResponseSchema,
  ListSessionsResponseSchema,
  SessionService,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { loadCatalog } from "@/i18n";
import { makeQueryClient } from "@/lib/queryClient";
import { formatDay, formatTime } from "@/screens/session/sessionFormat";
import { AgentMemorySection } from "./AgentMemorySection";

type DetachCall = {
  agentId: string;
  chunkIds: string[];
  voiceSessionId: string;
  detachAll: boolean;
};

type SessionFixture = {
  voiceSessionId: string;
  startedAt?: Date;
  status?: string;
  chunks: { id: string; startedAt?: Date; content: string }[];
};

const SESSION_1_DATE = new Date("2026-04-12T19:30:00Z");
const CHUNK_1_DATE = new Date("2026-04-12T19:35:00Z");
const CHUNK_2_DATE = new Date("2026-04-12T19:42:00Z");
const SESSION_2_DATE = new Date("2026-04-05T18:00:00Z");
const CHUNK_3_DATE = new Date("2026-04-05T18:15:00Z");

function sampleSessions(): SessionFixture[] {
  return [
    {
      voiceSessionId: "vs-2",
      startedAt: SESSION_1_DATE,
      status: "ended",
      chunks: [
        { id: "ch-2", startedAt: CHUNK_2_DATE, content: "Mira handed over the brass key at the dock gate." },
        { id: "ch-1", startedAt: CHUNK_1_DATE, content: "The harbor watch warned about smugglers near Pier 4." },
      ],
    },
    {
      voiceSessionId: "vs-1",
      startedAt: SESSION_2_DATE,
      status: "ended",
      chunks: [
        {
          id: "ch-0",
          startedAt: CHUNK_3_DATE,
          content: "A".repeat(260),
        },
      ],
    },
  ];
}

function renderMemory(
  opts: {
    agentId?: string;
    agentName?: string;
    isButler?: boolean;
    initialSessions?: SessionFixture[];
    failListOnce?: boolean;
    failListAlways?: boolean;
    failDetach?: boolean;
  } = {},
) {
  let sessions: SessionFixture[] = structuredClone(opts.initialSessions ?? sampleSessions());
  let listCalls = 0;
  let listSessionsCalls = 0;
  const detachCalls: DetachCall[] = [];

  const transport = createRouterTransport(({ service }) => {
    service(CampaignService, {
      listAgentMemory: () => {
        listCalls += 1;
        if (opts.failListAlways || (opts.failListOnce && listCalls === 1)) {
          throw new ConnectError("db unreachable", Code.Unavailable);
        }
        const totalChunkCount = sessions.reduce((acc, s) => acc + s.chunks.length, 0);
        return create(ListAgentMemoryResponseSchema, {
          totalChunkCount,
          sessionCount: sessions.length,
          sessions: sessions.map((s) =>
            create(AgentMemorySessionSchema, {
              voiceSessionId: s.voiceSessionId,
              startedAt: s.startedAt ? timestampFromDate(s.startedAt) : undefined,
              status: s.status ?? "ended",
              chunkCount: s.chunks.length,
              chunks: s.chunks.map((c) =>
                create(AgentMemoryChunkSchema, {
                  id: c.id,
                  startedAt: c.startedAt ? timestampFromDate(c.startedAt) : undefined,
                  content: c.content,
                }),
              ),
            }),
          ),
        });
      },
      detachAgentMemory: (req) => {
        detachCalls.push({
          agentId: req.agentId,
          chunkIds: [...req.chunkIds],
          voiceSessionId: req.voiceSessionId,
          detachAll: req.detachAll,
        });
        if (opts.failDetach) {
          throw new ConnectError("write failed", Code.Internal);
        }
        let detachedCount = 0;
        if (req.detachAll) {
          detachedCount = sessions.reduce((acc, s) => acc + s.chunks.length, 0);
          sessions = [];
        } else if (req.voiceSessionId) {
          const target = sessions.find((s) => s.voiceSessionId === req.voiceSessionId);
          detachedCount = target?.chunks.length ?? 0;
          sessions = sessions.filter((s) => s.voiceSessionId !== req.voiceSessionId);
        } else if (req.chunkIds.length > 0) {
          const remove = new Set(req.chunkIds);
          sessions = sessions
            .map((s) => {
              const kept = s.chunks.filter((c) => {
                if (remove.has(c.id)) {
                  detachedCount += 1;
                  return false;
                }
                return true;
              });
              return { ...s, chunks: kept };
            })
            .filter((s) => s.chunks.length > 0);
        }
        return create(DetachAgentMemoryResponseSchema, { detachedCount });
      },
    });
    service(SessionService, {
      listSessions: () => {
        listSessionsCalls += 1;
        return create(ListSessionsResponseSchema, { sessions: [] });
      },
    });
  });

  const queryClient = makeQueryClient();
  // Disable retries in error tests so status settles immediately.
  if (opts.failListOnce || opts.failListAlways) {
    queryClient.setDefaultOptions({ queries: { retry: false } });
  }

  render(
    <Providers transport={transport} queryClient={queryClient}>
      <div className="gx-cast">
        <AgentMemorySection
          agentId={opts.agentId ?? "n1"}
          agentName={opts.agentName ?? "Mira"}
          isButler={opts.isButler ?? false}
        />
      </div>
    </Providers>,
  );

  return {
    detachCalls,
    getListCalls: () => listCalls,
    getListSessionsCalls: () => listSessionsCalls,
    queryClient,
  };
}

beforeEach(() => {
  localStorage.clear();
  vi.mocked(toast).mockClear();
  vi.mocked(toast.success).mockClear();
  vi.mocked(toast.error).mockClear();
});

describe("AgentMemorySection", () => {
  it("shows an empty state for a Character NPC with no recalled memories", async () => {
    renderMemory({ initialSessions: [] });
    expect(await screen.findByText("No recalled memories yet.")).toBeInTheDocument();
    expect(screen.getByText("Recalled memory")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Inspect" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Clear all" })).not.toBeInTheDocument();
  });

  it("hides completely for the Butler when it has 0 linked memory chunks", async () => {
    const { getListCalls } = renderMemory({ isButler: true, initialSessions: [] });
    await waitFor(() => expect(getListCalls()).toBe(1));
    expect(screen.queryByTestId("agent-memory-section")).not.toBeInTheDocument();
  });

  it("renders for the Butler when it has linked memory chunks", async () => {
    renderMemory({ isButler: true, agentName: "Glyphoxa" });
    expect(await screen.findByText("3 memories across 2 sessions")).toBeInTheDocument();
    expect(screen.getByTestId("agent-memory-section")).toBeInTheDocument();
  });

  it("groups chunks by Voice Session, formats dates via explicit lang, and truncates long excerpts", async () => {
    renderMemory();
    expect(await screen.findByText("3 memories across 2 sessions")).toBeInTheDocument();

    const inspectBtn = screen.getByRole("button", { name: "Inspect" });
    expect(inspectBtn).toHaveAttribute("aria-expanded", "false");
    fireEvent.click(inspectBtn);
    expect(screen.getByRole("button", { name: "Hide" })).toHaveAttribute("aria-expanded", "true");

    const list = screen.getByRole("list", { name: "Recalled memory sessions for Mira" });
    const summaries = list.querySelectorAll("summary");
    expect(summaries).toHaveLength(2);
    const expectedFirstWhen = `${formatDay(SESSION_1_DATE, "en")}, ${formatTime(SESSION_1_DATE, "en")}`;
    const expectedSecondWhen = `${formatDay(SESSION_2_DATE, "en")}, ${formatTime(SESSION_2_DATE, "en")}`;
    expect(summaries[0]).toHaveTextContent(expectedFirstWhen);
    expect(summaries[0]).toHaveTextContent("2 chunks");
    expect(summaries[1]).toHaveTextContent(expectedSecondWhen);
    expect(summaries[1]).toHaveTextContent("1 chunk");

    // Expand second session to verify truncated excerpt.
    fireEvent.click(summaries[1]);
    expect(screen.getByText(`${"A".repeat(219)}…`)).toBeInTheDocument();
  });

  it("detaches a single chunk after confirmation explicitly noting transcripts are not deleted", async () => {
    const { detachCalls } = renderMemory();
    fireEvent.click(await screen.findByRole("button", { name: "Inspect" }));
    const firstSummary = screen
      .getByRole("list", { name: "Recalled memory sessions for Mira" })
      .querySelector("summary")!;
    fireEvent.click(firstSummary);

    const chunk2Time = formatTime(CHUNK_2_DATE, "en");
    const detachBtn = screen.getByRole("button", { name: `Detach memory from ${chunk2Time}` });
    fireEvent.click(detachBtn);

    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("Detach this memory from Mira?");
    expect(dialog).toHaveTextContent(/transcripts are not deleted/i);

    // Cancel leaves state untouched.
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    expect(detachCalls).toHaveLength(0);

    // Reopen and confirm.
    fireEvent.click(detachBtn);
    const confirmDialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(confirmDialog).getByRole("button", { name: "Detach" }));

    await waitFor(() => expect(detachCalls).toHaveLength(1));
    expect(detachCalls[0]).toEqual({
      agentId: "n1",
      chunkIds: ["ch-2"],
      voiceSessionId: "",
      detachAll: false,
    });
    expect(toast.success).toHaveBeenCalledWith("Detached 1 memory from Mira. Transcripts remain intact.");
    expect(await screen.findByText("2 memories across 2 sessions")).toBeInTheDocument();
    expect(screen.queryByText(/brass key/i)).not.toBeInTheDocument();
  });

  it("detaches an entire Voice Session for this NPC after confirmation", async () => {
    const { detachCalls } = renderMemory();
    fireEvent.click(await screen.findByRole("button", { name: "Inspect" }));
    const firstSummary = screen
      .getByRole("list", { name: "Recalled memory sessions for Mira" })
      .querySelector("summary")!;
    fireEvent.click(firstSummary);

    const expectedFirstWhen = `${formatDay(SESSION_1_DATE, "en")}, ${formatTime(SESSION_1_DATE, "en")}`;
    fireEvent.click(
      screen.getByRole("button", { name: `Detach session ${expectedFirstWhen} from Mira` }),
    );

    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("Detach session memory from Mira?");
    expect(dialog).toHaveTextContent(/2 memories/i);
    expect(dialog).toHaveTextContent(/transcripts are not deleted/i);

    fireEvent.click(within(dialog).getByRole("button", { name: "Detach session" }));

    await waitFor(() => expect(detachCalls).toHaveLength(1));
    expect(detachCalls[0]).toEqual({
      agentId: "n1",
      chunkIds: [],
      voiceSessionId: "vs-2",
      detachAll: false,
    });
    expect(toast.success).toHaveBeenCalledWith("Detached 2 memories from Mira. Transcripts remain intact.");
    expect(await screen.findByText("1 memory across 1 session")).toBeInTheDocument();
  });

  it("omits the Detach session button for unbound chunks (empty voiceSessionId)", async () => {
    renderMemory({
      initialSessions: [
        {
          voiceSessionId: "",
          chunks: [{ id: "ch-unbound", content: "An imported memory without a voice session." }],
        },
      ],
    });
    fireEvent.click(await screen.findByRole("button", { name: "Inspect" }));
    const summary = screen
      .getByRole("list", { name: "Recalled memory sessions for Mira" })
      .querySelector("summary")!;
    expect(summary).toHaveTextContent("Earlier session");
    fireEvent.click(summary);

    expect(screen.queryByRole("button", { name: /detach session/i })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Detach memory snippet" })).toBeInTheDocument();
  });

  it("clears all memory links for this NPC after confirmation", async () => {
    const { detachCalls } = renderMemory();
    fireEvent.click(await screen.findByRole("button", { name: "Clear all" }));

    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("Clear all memories for Mira?");
    expect(dialog).toHaveTextContent(/3 memories/i);
    expect(dialog).toHaveTextContent(/transcripts are not deleted/i);

    fireEvent.click(within(dialog).getByRole("button", { name: "Clear all" }));

    await waitFor(() => expect(detachCalls).toHaveLength(1));
    expect(detachCalls[0]).toEqual({
      agentId: "n1",
      chunkIds: [],
      voiceSessionId: "",
      detachAll: true,
    });
    expect(toast.success).toHaveBeenCalledWith("Detached 3 memories from Mira. Transcripts remain intact.");
    expect(await screen.findByText("No recalled memories yet.")).toBeInTheDocument();
  });

  it("shows an error state with retry on load failure, and toasts on detach error", async () => {
    renderMemory({ failListOnce: true, failDetach: true });
    expect(await screen.findByText("Couldn't load recalled memories.")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("3 memories across 2 sessions")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Clear all" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Clear all" }));

    await waitFor(() => expect(toast.error).toHaveBeenCalledTimes(1));
    expect(vi.mocked(toast.error).mock.calls[0][0]).toMatch(/couldn't detach memory/i);
    // Data remains visible after failed mutation.
    expect(screen.getByText("3 memories across 2 sessions")).toBeInTheDocument();
  });

  it("formats dates and copy in German when Display Language is de", async () => {
    await loadCatalog("de");
    localStorage.setItem("gx-lang", "de");
    renderMemory();

    expect(await screen.findByText("3 Erinnerungen aus 2 Sessions")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Anzeigen" }));

    const expectedDeWhen = `${formatDay(SESSION_1_DATE, "de")}, ${formatTime(SESSION_1_DATE, "de")}`;
    const firstSummary = screen
      .getByRole("list", { name: "Verknüpfte Sessions für Mira" })
      .querySelector("summary")!;
    expect(firstSummary).toHaveTextContent(expectedDeWhen);
  });
});

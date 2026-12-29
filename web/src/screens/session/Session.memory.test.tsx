import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { createConnectQueryKey } from "@connectrpc/connect-query";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { toast } from "sonner";

vi.mock("sonner", () => ({
  toast: Object.assign(vi.fn(), { error: vi.fn(), success: vi.fn(), warning: vi.fn(), dismiss: vi.fn() }),
  Toaster: () => null,
}));

import {
  CampaignSchema,
  CampaignService,
  ForgetSessionMemoryResponseSchema,
  GetActiveCampaignResponseSchema,
  GetSessionResponseSchema,
  GuestRight,
  ListAgentMemoryResponseSchema,
  ListHighlightsResponseSchema,
  ListSessionsResponseSchema,
  SessionService,
  VoiceSessionSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import type { VoiceSession } from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { MemoryScreenNav } from "@/app/screenNav";
import { loadCatalog } from "@/i18n";
import { makeQueryClient } from "@/lib/queryClient";
import { AsGuest } from "@/test/guest";
import { SessionArchive } from "./SessionArchive";
import { Screen } from "./testScreen";

const SNAPSHOT_OK = { lines: [], status: "ended", typing: { active: false, label: "" } };

function makeSession(
  overrides: Parameters<typeof create<typeof VoiceSessionSchema>>[1] = {},
): VoiceSession {
  return create(VoiceSessionSchema, {
    id: "vs-past",
    campaignId: "c1",
    status: "ended",
    startedAt: timestampFromDate(new Date("2026-04-10T18:00:00Z")),
    endedAt: timestampFromDate(new Date("2026-04-10T20:00:00Z")),
    lineCount: 24,
    memoryChunkCount: 4,
    memoryForgotten: false,
    ...overrides,
  });
}

function renderGmSession(
  opts: {
    active?: boolean;
    current?: VoiceSession;
    sessions?: VoiceSession[];
    viewedSessionId?: string;
    failForget?: boolean;
  } = {},
) {
  let current = opts.current;
  let sessions = (opts.sessions ?? (current ? [current] : [makeSession()])).map((s) => ({ ...s }));
  const forgetCalls: string[] = [];

  const transport = createRouterTransport(({ service }) => {
    service(SessionService, {
      getSession: () =>
        create(GetSessionResponseSchema, {
          active: opts.active ?? false,
          session: current ? create(VoiceSessionSchema, current) : undefined,
        }),
      listSessions: () =>
        create(ListSessionsResponseSchema, {
          sessions: sessions.map((s) => create(VoiceSessionSchema, s)),
        }),
      listHighlights: () => create(ListHighlightsResponseSchema, { highlights: [] }),
      forgetSessionMemory: (req) => {
        forgetCalls.push(req.sessionId);
        if (opts.failForget) {
          throw new ConnectError("failed to forget", Code.Internal);
        }
        let detached = 0;
        sessions = sessions.map((s) => {
          if (s.id === req.sessionId) {
            detached = s.memoryChunkCount;
            return { ...s, memoryChunkCount: 0, memoryForgotten: true };
          }
          return s;
        });
        if (current && current.id === req.sessionId) {
          current = create(VoiceSessionSchema, {
            ...current,
            memoryChunkCount: 0,
            memoryForgotten: true,
          });
        }
        return create(ForgetSessionMemoryResponseSchema, { detachedChunkCount: detached });
      },
    });
    service(CampaignService, {
      getActiveCampaign: () =>
        create(GetActiveCampaignResponseSchema, {
          campaign: create(CampaignSchema, { id: "c1", name: "The Sunless Citadel" }),
        }),
      listAgentMemory: () =>
        create(ListAgentMemoryResponseSchema, {
          totalChunkCount: 0,
          sessionCount: 0,
          sessions: [],
        }),
    });
  });

  const queryClient = makeQueryClient();
  render(
    <Providers transport={transport} queryClient={queryClient}>
      <Screen search={opts.viewedSessionId ? { session: opts.viewedSessionId } : undefined} />
    </Providers>,
  );

  return { forgetCalls, queryClient };
}

beforeEach(() => {
  localStorage.clear();
  vi.mocked(toast).mockClear();
  vi.mocked(toast.success).mockClear();
  vi.mocked(toast.error).mockClear();
  globalThis.fetch = (async () =>
    new Response(JSON.stringify(SNAPSHOT_OK), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    })) as typeof fetch;
});

describe("GM Session screen — Forget for NPCs (#902)", () => {
  it("forgets a past session viewed via ?session= after confirmation, invalidating ListSessions & ListAgentMemory", async () => {
    const latest = makeSession({ id: "vs-latest", memoryChunkCount: 2 });
    const older = makeSession({ id: "vs-old", memoryChunkCount: 5, memoryForgotten: false });
    const { forgetCalls, queryClient } = renderGmSession({
      active: false,
      current: latest,
      sessions: [latest, older],
      viewedSessionId: "vs-old",
    });

    // Seed a ListAgentMemory cache entry to verify it gets invalidated.
    const memoryKey = createConnectQueryKey({
      schema: CampaignService.method.listAgentMemory,
      input: { agentId: "n1" },
      cardinality: "finite",
    });
    queryClient.setQueryData(
      memoryKey,
      create(ListAgentMemoryResponseSchema, { totalChunkCount: 5, sessionCount: 1, sessions: [] }),
    );
    expect(queryClient.getQueryState(memoryKey)?.isInvalidated).toBe(false);

    const forgetBtn = await screen.findByTestId("forget-session-memory-button");
    expect(forgetBtn).toHaveTextContent("Forget for NPCs");
    fireEvent.click(forgetBtn);

    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("Forget this session for NPCs?");
    expect(dialog).toHaveTextContent(/transcript remains intact, readable, and searchable/i);

    // Cancel does nothing.
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    expect(forgetCalls).toEqual([]);

    // Confirm triggers ForgetSessionMemory.
    fireEvent.click(forgetBtn);
    const confirmDialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(confirmDialog).getByRole("button", { name: "Forget for NPCs" }));

    await waitFor(() => expect(forgetCalls).toEqual(["vs-old"]));
    expect(toast.success).toHaveBeenCalledWith(
      "Excluded this session from NPC memory. The transcript remains intact.",
    );
    expect(queryClient.getQueryState(memoryKey)?.isInvalidated).toBe(true);
    expect(await screen.findByTestId("session-memory-forgotten-badge")).toHaveTextContent(
      "Forgotten by NPCs",
    );
    expect(screen.queryByTestId("forget-session-memory-button")).not.toBeInTheDocument();
  });

  it("shows Forget for NPCs on the idle latest ended session and flips to Forgotten badge", async () => {
    const latest = makeSession({ id: "vs-latest", memoryChunkCount: 3, memoryForgotten: false });
    const { forgetCalls } = renderGmSession({
      active: false,
      current: latest,
      sessions: [latest],
    });

    const btn = await screen.findByTestId("forget-session-memory-button");
    fireEvent.click(btn);
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Forget for NPCs" }));

    await waitFor(() => expect(forgetCalls).toEqual(["vs-latest"]));
    expect(await screen.findByTestId("session-memory-forgotten-badge")).toHaveTextContent(
      "Forgotten by NPCs",
    );
  });

  it("shows the Forgotten by NPCs badge immediately for an already-forgotten past session", async () => {
    const forgotten = makeSession({ id: "vs-forgotten", memoryChunkCount: 0, memoryForgotten: true });
    renderGmSession({
      active: false,
      current: forgotten,
      sessions: [forgotten],
    });

    expect(await screen.findByTestId("session-memory-forgotten-badge")).toHaveTextContent(
      "Forgotten by NPCs",
    );
    expect(screen.queryByTestId("forget-session-memory-button")).not.toBeInTheDocument();
  });

  it("never shows Forget for NPCs or Forgotten badge on a running (live) session", async () => {
    const live = makeSession({
      id: "vs-live",
      status: "running",
      endedAt: undefined,
      memoryChunkCount: 6,
      memoryForgotten: false,
    });
    renderGmSession({
      active: true,
      current: live,
      sessions: [live],
    });

    expect(await screen.findByRole("button", { name: /stop session/i })).toBeInTheDocument();
    expect(screen.queryByTestId("forget-session-memory-button")).not.toBeInTheDocument();
    expect(screen.queryByTestId("session-memory-forgotten-badge")).not.toBeInTheDocument();
  });

  it("surfaces a toast when ForgetSessionMemory fails", async () => {
    const past = makeSession({ id: "vs-past", memoryChunkCount: 2, memoryForgotten: false });
    renderGmSession({
      active: false,
      current: past,
      sessions: [past],
      failForget: true,
    });

    fireEvent.click(await screen.findByTestId("forget-session-memory-button"));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Forget for NPCs" }));

    await waitFor(() => expect(toast.error).toHaveBeenCalledTimes(1));
    expect(vi.mocked(toast.error).mock.calls[0][0]).toMatch(/couldn't exclude session from npc memory/i);
  });

  it("renders German copy when Display Language is de", async () => {
    await loadCatalog("de");
    localStorage.setItem("gx-lang", "de");
    const past = makeSession({ id: "vs-de", memoryChunkCount: 2, memoryForgotten: false });
    renderGmSession({
      active: false,
      current: past,
      sessions: [past],
    });

    const btn = await screen.findByTestId("forget-session-memory-button");
    expect(btn).toHaveTextContent("Für NPCs vergessen");
    fireEvent.click(btn);
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("Diese Session für NPCs vergessen?");
    expect(dialog).toHaveTextContent(/Mitschrift bleibt vollständig erhalten/i);
  });
});

describe("Campaign Guest SessionArchive — strictly no memory detach controls (#902)", () => {
  it("never renders Forget for NPCs or Forgotten badge and never calls ForgetSessionMemory", async () => {
    const forgetSpy = vi.fn();
    const sessions = [
      makeSession({ id: "vs-1", memoryChunkCount: 5, memoryForgotten: false }),
      makeSession({ id: "vs-2", memoryChunkCount: 0, memoryForgotten: true }),
    ];
    const transport = createRouterTransport(({ service }) => {
      service(SessionService, {
        getSession: () => create(GetSessionResponseSchema, { active: false }),
        listSessions: () => create(ListSessionsResponseSchema, { sessions }),
        listHighlights: () => create(ListHighlightsResponseSchema, { highlights: [] }),
        forgetSessionMemory: () => {
          forgetSpy();
          return create(ForgetSessionMemoryResponseSchema, { detachedChunkCount: 0 });
        },
      });
    });

    render(
      <Providers transport={transport} queryClient={makeQueryClient()}>
        <AsGuest rights={[GuestRight.TRANSCRIPTS_READ, GuestRight.HIGHLIGHTS_READ]}>
          <MemoryScreenNav initial={{ screen: "session", search: { session: "vs-1" } }}>
            <SessionArchive />
          </MemoryScreenNav>
        </AsGuest>
      </Providers>,
    );

    expect(await screen.findByRole("heading", { name: "Session transcript" })).toBeInTheDocument();
    expect(screen.queryByTestId("forget-session-memory-button")).not.toBeInTheDocument();
    expect(screen.queryByTestId("session-memory-forgotten-badge")).not.toBeInTheDocument();
    expect(screen.queryByText(/forget for npcs/i)).not.toBeInTheDocument();
    expect(screen.queryByText(/forgotten by npcs/i)).not.toBeInTheDocument();
    expect(forgetSpy).not.toHaveBeenCalled();
  });
});

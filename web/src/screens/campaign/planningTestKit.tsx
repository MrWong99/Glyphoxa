import { render } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import type { ReactNode } from "react";

import {
  ChatService,
  SessionService,
  PlanningCallActivity,
  PlanningCallState,
  PlanningCallSchema,
  GetPlanningCallResponseSchema,
  StartPlanningCallResponseSchema,
  StopPlanningCallResponseSchema,
  GetSessionResponseSchema,
  ListSessionVoiceChannelsResponseSchema,
  VoiceChannelSchema,
  PlanningThreadSchema,
  PlanningMessageSchema,
  ListPlanningThreadsResponseSchema,
  GetPlanningThreadResponseSchema,
  CreatePlanningThreadResponseSchema,
  DeletePlanningThreadResponseSchema,
  RenamePlanningThreadResponseSchema,
  PlanningExchangeResponseSchema,
  PlanningTextDeltaSchema,
  PlanningToolActivitySchema,
  PlanningExchangeDoneSchema,
  type PlanningCall,
  type PlanningMessage,
  type PlanningThread,
  type PlanningExchangeRequest,
  type StartPlanningCallRequest,
  type StopPlanningCallRequest,
  type ThemeDraft,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { MemoryScreenNav, type ScreenLocation } from "@/app/screenNav";
import { makeQueryClient } from "@/lib/queryClient";
import { PlanningPanel } from "./PlanningPanel";

// An in-memory ChatService that behaves like the server where the panel can
// tell: it persists the user turn before "calling the model", reuses a
// trailing unanswered user turn when the same text comes again, keeps the
// streamed text as the reply when the client stops, and auto-titles. It also
// holds the Tenant's Planning Call (ADR-0074), with the two SessionService
// reads the call bar makes; by default the deployment cannot run a call, so a
// test that is not about calls sees no bar.

export const CAMPAIGN_ID = "c-1";

export function thread(
  id: string,
  title: string,
  updated: Date,
  over: Partial<Pick<PlanningThread, "openCallSpeech">> = {},
): PlanningThread {
  return create(PlanningThreadSchema, { id, campaignId: CAMPAIGN_ID, title, updatedAt: timestampFromDate(updated), ...over });
}

export function message(
  id: string,
  role: "user" | "assistant",
  content: string,
  at: Date = new Date("2026-08-12T20:00:00Z"),
): PlanningMessage {
  return create(PlanningMessageSchema, { id, role, content, createdAt: timestampFromDate(at) });
}

/**
 * A Planning Call as GetPlanningCall reports it; live in CAMPAIGN_ID's
 * "t-recent" with the Butler idle unless told otherwise.
 */
export function planningCall(over: Partial<Omit<PlanningCall, "$typeName" | "$unknown">> = {}): PlanningCall {
  return create(PlanningCallSchema, {
    id: "call-1",
    campaignId: CAMPAIGN_ID,
    threadId: "t-recent",
    voiceChannelId: "111111111111111111",
    state: PlanningCallState.LIVE,
    activity: PlanningCallActivity.IDLE,
    startedAt: timestampFromDate(new Date()),
    ...over,
  });
}

/**
 * The Planning Call side of the mock (ADR-0074). Left out, the deployment
 * cannot run a call (`available` false) and the panel shows no call bar.
 *   call           the Tenant's call as the server holds it when the panel mounts
 *   channels       the linked guild's voice channels
 *   defaultChannelId  the Tenant's Default Voice Channel
 *   sessionLiveIn  a Voice Session is live in this campaign
 *   startRefuse    StartPlanningCall fails with this
 */
export type CallOptions = {
  available?: boolean;
  call?: PlanningCall;
  channels?: { id: string; name: string }[];
  channelsError?: ConnectError;
  defaultChannelId?: string;
  sessionLiveIn?: string;
  startRefuse?: ConnectError;
};

/**
 * One scripted exchange:
 *   deltas    streamed text, in order
 *   tools     tool frames sent before the text
 *   hold      after the deltas, wait for release() — or for the client to stop
 *   refuse    fail BEFORE persisting anything (allowance, no key)
 *   fail      fail AFTER persisting the user turn and streaming the deltas
 *   latePartial  on a stop, save the partial reply only at releasePartial()
 *                (the engine notices a cancel a moment after the browser)
 *   stallBeforeSave  wait for the client to stop BEFORE saving the user turn;
 *                    nothing is saved (a Stop during the server's checks)
 */
export type Script = {
  deltas?: string[];
  tools?: { name: string; isError?: boolean }[];
  themeDrafts?: ThemeDraft[];
  hold?: boolean;
  refuse?: ConnectError;
  fail?: ConnectError;
  latePartial?: boolean;
  stallBeforeSave?: boolean;
};

export function mockChat(
  opts: {
    threads?: PlanningThread[];
    messages?: Record<string, PlanningMessage[]>;
    scripts?: Script[];
    planningCall?: CallOptions;
  } = {},
) {
  const threads = [...(opts.threads ?? [])];
  const messages = new Map<string, PlanningMessage[]>(
    threads.map((th) => [th.id, [...(opts.messages?.[th.id] ?? [])]] as const),
  );
  const scripts = [...(opts.scripts ?? [])];
  const exchanges: PlanningExchangeRequest[] = [];
  const calls = { create: 0, list: 0, get: 0, delete: 0, rename: 0, getCall: 0 };
  // The Planning Call the server holds: running, ended a moment ago, or none.
  const callOpts = opts.planningCall ?? {};
  let currentCall: PlanningCall | undefined = callOpts.call;
  const callStarts: StartPlanningCallRequest[] = [];
  const callStops: StopPlanningCallRequest[] = [];
  const aborted: boolean[] = [];
  let seq = 0;
  let release: () => void = () => {};
  let releasePartial: () => void = () => {};
  // While set, thread reads wait for it: a slow re-read.
  let readGate: Promise<void> | null = null;
  let openReads: () => void = () => {};
  // The same for the call's status reads, and the error they fail with.
  let callReadGate: Promise<void> | null = null;
  let openCallReads: () => void = () => {};
  let callReadError: ConnectError | null = null;

  const append = (threadId: string, role: "user" | "assistant", content: string) => {
    // A row the server writes during the test is stored now.
    const m = message(`m-${++seq}`, role, content, new Date());
    messages.get(threadId)?.push(m);
    return m;
  };

  const transport = createRouterTransport(({ service }) => {
    service(ChatService, {
      listPlanningThreads: () => {
        calls.list++;
        return create(ListPlanningThreadsResponseSchema, { threads });
      },
      getPlanningThread: async (req) => {
        calls.get++;
        if (readGate) await readGate;
        const th = threads.find((x) => x.id === req.threadId);
        if (!th) throw new ConnectError("thread not found", Code.NotFound);
        return create(GetPlanningThreadResponseSchema, { thread: th, messages: [...(messages.get(req.threadId) ?? [])] });
      },
      createPlanningThread: () => {
        calls.create++;
        const th = thread(`t-new-${calls.create}`, "", new Date());
        threads.unshift(th);
        messages.set(th.id, []);
        return create(CreatePlanningThreadResponseSchema, { thread: th });
      },
      renamePlanningThread: (req) => {
        calls.rename++;
        const th = threads.find((x) => x.id === req.threadId)!;
        th.title = req.title;
        return create(RenamePlanningThreadResponseSchema, { thread: th });
      },
      deletePlanningThread: (req) => {
        calls.delete++;
        const i = threads.findIndex((x) => x.id === req.threadId);
        if (i >= 0) threads.splice(i, 1);
        messages.delete(req.threadId);
        return create(DeletePlanningThreadResponseSchema, {});
      },
      async *planningExchange(req, ctx) {
        exchanges.push(req);
        const index = aborted.length;
        aborted.push(false);
        const script = scripts.shift() ?? { deltas: ["Start with the docks."] };
        if (script.refuse) throw script.refuse;
        if (script.stallBeforeSave) {
          await new Promise<void>((resolve) => ctx.signal.addEventListener("abort", () => resolve()));
          aborted[index] = true;
          return;
        }

        const history = messages.get(req.threadId) ?? [];
        const last = history[history.length - 1];
        if (!(last && last.role === "user" && last.content === req.message)) append(req.threadId, "user", req.message);
        const th = threads.find((x) => x.id === req.threadId);
        if (th && th.title === "") th.title = req.message.slice(0, 60);

        for (const tool of script.tools ?? []) {
          yield create(PlanningExchangeResponseSchema, {
            frame: { case: "tool", value: create(PlanningToolActivitySchema, { toolName: tool.name, isError: tool.isError ?? false }) },
          });
        }
        for (const draft of script.themeDrafts ?? []) {
          yield create(PlanningExchangeResponseSchema, {
            frame: { case: "themeDraft", value: draft },
          });
        }
        let streamed = "";
        for (const delta of script.deltas ?? []) {
          streamed += delta;
          yield create(PlanningExchangeResponseSchema, {
            frame: { case: "text", value: create(PlanningTextDeltaSchema, { delta }) },
          });
        }
        if (script.hold) {
          const stopped = await new Promise<boolean>((resolve) => {
            release = () => resolve(false);
            ctx.signal.addEventListener("abort", () => resolve(true));
          });
          if (stopped) {
            aborted[index] = true;
            if (script.latePartial) await new Promise<void>((resolve) => (releasePartial = resolve));
            // The engine keeps what had streamed (ADR-0062 amendment).
            if (streamed.trim() !== "") append(req.threadId, "assistant", streamed.trim());
            return;
          }
        }
        if (script.fail) throw script.fail;
        const reply = append(req.threadId, "assistant", streamed.trim());
        yield create(PlanningExchangeResponseSchema, {
          frame: { case: "done", value: create(PlanningExchangeDoneSchema, { assistantMessage: reply, thread: th }) },
        });
      },
      getPlanningCall: async () => {
        calls.getCall++;
        if (callReadGate) await callReadGate;
        if (callReadError) throw callReadError;
        return create(GetPlanningCallResponseSchema, { call: currentCall, available: callOpts.available ?? false });
      },
      startPlanningCall: (req) => {
        callStarts.push(req);
        if (callOpts.startRefuse) throw callOpts.startRefuse;
        currentCall = planningCall({
          id: `call-${callStarts.length}`,
          campaignId: req.campaignId,
          threadId: req.threadId,
          voiceChannelId: req.voiceChannelId,
          openToAll: req.openToAll,
          state: PlanningCallState.CONNECTING,
        });
        return create(StartPlanningCallResponseSchema, { call: currentCall });
      },
      stopPlanningCall: (req) => {
        callStops.push(req);
        if (!currentCall || currentCall.state === PlanningCallState.ENDED) {
          throw new ConnectError(
            "no planning call is running",
            Code.FailedPrecondition,
            new Headers({ "Glyphoxa-Error-Reason": "no_planning_call" }),
          );
        }
        currentCall = planningCall({
          ...currentCall,
          state: PlanningCallState.ENDED,
          endedAt: timestampFromDate(new Date()),
          endReason: "stopped",
        });
        return create(StopPlanningCallResponseSchema, { call: currentCall });
      },
    });
    // What the call bar reads beside the call itself, and only once a call is
    // available: the live-session signal and the voice-channel list.
    service(SessionService, {
      getSession: () => create(GetSessionResponseSchema, { active: false, liveCampaignId: callOpts.sessionLiveIn ?? "" }),
      listSessionVoiceChannels: () => {
        if (callOpts.channelsError) throw callOpts.channelsError;
        return create(ListSessionVoiceChannelsResponseSchema, {
          channels: (callOpts.channels ?? []).map((c) => create(VoiceChannelSchema, c)),
          defaultChannelId: callOpts.defaultChannelId ?? "",
        });
      },
    });
  });

  return {
    transport,
    exchanges,
    calls,
    aborted,
    messages,
    threads,
    callStarts,
    callStops,
    /** Moves the server's call on: another state, an end by itself, or none at all. */
    setCall: (call: PlanningCall | undefined) => {
      currentCall = call;
    },
    /** Writes a row the way a call does: on the server, without the panel asking. */
    speak: (threadId: string, role: "user" | "assistant", content: string) => {
      const th = threads.find((x) => x.id === threadId);
      if (th && th.title === "" && role === "user") th.title = content.slice(0, 60);
      return append(threadId, role, content);
    },
    release: () => release(),
    releasePartial: () => releasePartial(),
    /** Holds every thread read from now until the returned function is called. */
    holdReads: () => {
      readGate = new Promise<void>((resolve) => (openReads = resolve));
      return () => {
        readGate = null;
        openReads();
      };
    },
    /** Makes every status read of the call fail with `err` from now on; null lets them answer again. */
    failCallReads: (err: ConnectError | null) => {
      callReadError = err;
    },
    /** Holds every status read of the call from now until the returned function is called. */
    holdCallReads: () => {
      callReadGate = new Promise<void>((resolve) => (openCallReads = resolve));
      return () => {
        callReadGate = null;
        openCallReads();
      };
    },
    userTurns: (threadId: string, text: string) =>
      (messages.get(threadId) ?? []).filter((m) => m.role === "user" && m.content === text).length,
  };
}

export type MockChat = ReturnType<typeof mockChat>;

/** Renders the panel over a mock, optionally under an in-memory screen nav. */
export function renderPanel(
  chat: MockChat,
  opts: { nav?: Partial<ScreenLocation>; onNavigate?: (next: ScreenLocation) => void; queryClient?: ReturnType<typeof makeQueryClient> } = {},
) {
  const queryClient = opts.queryClient ?? makeQueryClient();
  const wrap = (node: ReactNode) => (
    <Providers transport={chat.transport} queryClient={queryClient}>
      {opts.nav || opts.onNavigate ? (
        <MemoryScreenNav initial={{ screen: "campaign", view: "planning", ...opts.nav }} onNavigate={opts.onNavigate}>
          {node}
        </MemoryScreenNav>
      ) : (
        node
      )}
    </Providers>
  );
  const result = render(wrap(<PlanningPanel campaignId={CAMPAIGN_ID} />));
  return {
    ...result,
    queryClient,
    /** Unmounts the panel (another view) and mounts it again (back to Planning). */
    remount: () => {
      result.rerender(wrap(<div data-testid="other-view" />));
      result.rerender(wrap(<PlanningPanel campaignId={CAMPAIGN_ID} />));
    },
    leave: () => result.rerender(wrap(<div data-testid="other-view" />)),
  };
}

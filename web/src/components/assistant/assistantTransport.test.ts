import { describe, it, expect, vi } from "vitest";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";

import type { AssistantRequest, AssistantStreamEvent } from "./assistantTypes";
import { connectAssistantTransport, fromWireResponse, toWireRequest } from "./assistantTransport";

// The App Assistant's transport seam (ADR-0080): the one place that maps
// AppAssistantExchange frames onto the domain events.

// createClient is wrapped so one test can stand in a client that HAS the RPC,
// whatever gen/ this runs against; every other call goes to the real one.
const fakeClient = vi.hoisted(() => ({ current: null as unknown }));
vi.mock("@connectrpc/connect", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@connectrpc/connect")>();
  return {
    ...actual,
    createClient: ((...args: Parameters<typeof actual.createClient>) =>
      fakeClient.current ?? actual.createClient(...args)) as typeof actual.createClient,
  };
});

const REQUEST: AssistantRequest = {
  campaignId: "c1",
  message: "How do I add an NPC?",
  history: [
    { role: "user", content: "hi" },
    { role: "assistant", content: "Hello!" },
  ],
  pageContext: { screen: "campaign", view: "cast", campaignId: "c1", displayLanguage: "en", currentPath: "/c/c1/campaign/cast" },
};

async function collect(it: AsyncIterable<AssistantStreamEvent>): Promise<AssistantStreamEvent[]> {
  const out: AssistantStreamEvent[] = [];
  for await (const ev of it) out.push(ev);
  return out;
}

describe("toWireRequest", () => {
  it("maps the request field for field", () => {
    const wire = toWireRequest(REQUEST);
    expect(wire).toEqual({
      campaignId: "c1",
      message: "How do I add an NPC?",
      history: [
        { role: "user", content: "hi" },
        { role: "assistant", content: "Hello!" },
      ],
      pageContext: REQUEST.pageContext,
    });
    // Copies, never the caller's own objects.
    expect(wire.pageContext).not.toBe(REQUEST.pageContext);
    expect(wire.history[0]).not.toBe(REQUEST.history[0]);
  });

  it("sends an empty campaign id when there is none", () => {
    expect(toWireRequest({ ...REQUEST, campaignId: undefined }).campaignId).toBe("");
  });
});

describe("fromWireResponse", () => {
  it("maps a text delta", () => {
    expect(fromWireResponse({ event: { case: "textDelta", value: "Hel" } })).toEqual({ type: "textDelta", text: "Hel" });
  });

  it("maps a tool call", () => {
    expect(fromWireResponse({ event: { case: "toolCall", value: { toolName: "list_npcs", isError: false } } })).toEqual({
      type: "toolCall",
      toolName: "list_npcs",
      isError: false,
    });
    expect(fromWireResponse({ event: { case: "toolCall", value: { toolName: "x", isError: true } } })).toMatchObject({
      isError: true,
    });
  });

  it("maps a UI directive", () => {
    const directive = {
      kind: "highlight",
      screen: "campaign",
      view: "cast",
      campaignId: "c1",
      targetId: "cast.new-npc",
      title: "Add NPC",
      description: "Click here.",
      uiAction: "",
    };
    expect(fromWireResponse({ event: { case: "uiDirective", value: directive } })).toEqual({ type: "uiDirective", directive });
  });

  it("maps an action card, keeping only string params", () => {
    const res = fromWireResponse({
      event: {
        case: "actionCard",
        value: {
          id: "a1",
          kind: "start_session",
          title: "Start",
          description: "Start the session",
          confirmLabel: "Start",
          params: { campaign_id: "c1", n: 3 as unknown as string },
          destructive: false,
        },
      },
    });
    expect(res).toEqual({
      type: "actionCard",
      card: {
        id: "a1",
        kind: "start_session",
        title: "Start",
        description: "Start the session",
        confirmLabel: "Start",
        params: { campaign_id: "c1" },
        destructive: false,
      },
    });
  });

  it("maps the done frame", () => {
    expect(fromWireResponse({ event: { case: "done", value: { fullText: "All done." } } })).toEqual({
      type: "done",
      fullText: "All done.",
    });
  });

  it("returns null for a frame it does not know", () => {
    expect(fromWireResponse({ event: { case: undefined } })).toBeNull();
    expect(fromWireResponse({ event: { case: "somethingNew", value: 1 } } as never)).toBeNull();
  });

  it("coerces missing or mistyped fields to safe defaults", () => {
    const loose = <T,>(v: unknown) => v as T;
    expect(fromWireResponse({ event: { case: "textDelta", value: loose<string>(undefined) } })).toEqual({
      type: "textDelta",
      text: "",
    });
    expect(
      fromWireResponse({ event: { case: "toolCall", value: loose({ toolName: 7, isError: "yes" }) } }),
    ).toEqual({ type: "toolCall", toolName: "", isError: false });
    expect(fromWireResponse({ event: { case: "uiDirective", value: loose({ kind: "navigate" }) } })).toEqual({
      type: "uiDirective",
      directive: { kind: "navigate", screen: "", view: "", campaignId: "", targetId: "", title: "", description: "", uiAction: "" },
    });
    expect(fromWireResponse({ event: { case: "actionCard", value: loose({ id: "a", destructive: "true" }) } })).toEqual({
      type: "actionCard",
      card: { id: "a", kind: "", title: "", description: "", confirmLabel: "", params: {}, destructive: false },
    });
    expect(fromWireResponse({ event: { case: "done", value: loose({}) } })).toEqual({ type: "done", fullText: "" });
  });
});

describe("connectAssistantTransport", () => {
  it("fails Unimplemented when the server does not serve the RPC", async () => {
    // An empty router serves nothing: with today's gen/ the client has no
    // appAssistantExchange at all; with a newer one the server answers
    // Unimplemented. Either way the bar sees the same code.
    const exchange = connectAssistantTransport(createRouterTransport(() => {}));
    const err = await collect(exchange(REQUEST, new AbortController().signal)).then(
      () => null,
      (e: unknown) => e,
    );
    expect(err).toBeInstanceOf(ConnectError);
    expect((err as ConnectError).code).toBe(Code.Unimplemented);
  });

  it("streams the mapped frames from a client that has the RPC, skipping unknown ones", async () => {
    const seen: { request: unknown; signal: AbortSignal }[] = [];
    fakeClient.current = {
      appAssistantExchange: async function* (request: unknown, options: { signal: AbortSignal }) {
        seen.push({ request, signal: options.signal });
        yield { event: { case: "textDelta", value: "Hi" } };
        yield { event: { case: undefined } };
        yield { event: { case: "toolCall", value: { toolName: "search_wiki", isError: false } } };
        yield { event: { case: "done", value: { fullText: "Hi there" } } };
      },
    };
    try {
      const abort = new AbortController();
      const events = await collect(connectAssistantTransport(createRouterTransport(() => {}))(REQUEST, abort.signal));
      expect(events).toEqual([
        { type: "textDelta", text: "Hi" },
        { type: "toolCall", toolName: "search_wiki", isError: false },
        { type: "done", fullText: "Hi there" },
      ]);
      expect(seen).toHaveLength(1);
      expect(seen[0]!.request).toEqual(toWireRequest(REQUEST));
      expect(seen[0]!.signal).toBe(abort.signal);
    } finally {
      fakeClient.current = null;
    }
  });
});

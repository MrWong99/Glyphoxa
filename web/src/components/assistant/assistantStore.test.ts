import { afterEach, describe, it, expect } from "vitest";
import { act, renderHook } from "@testing-library/react";
import { Code, ConnectError } from "@connectrpc/connect";

import type { ActionCard, AssistantPageContext, AssistantRequest, AssistantStreamEvent, AssistantTransport, UIDirective } from "./assistantTypes";
import {
  HISTORY_MAX_CHARS,
  HISTORY_MAX_MESSAGES,
  MESSAGE_MAX_CHARS,
  assistantScopeKey,
  classifyAssistantError,
  clearAssistant,
  dismissAssistantError,
  getAssistantState,
  historyFor,
  resetAssistant,
  sendAssistantMessage,
  setAssistantScope,
  setCardState,
  stopAssistant,
  takeDirectives,
  useAssistantState,
  type ChatMessage,
} from "./assistantStore";

// The App Assistant's ephemeral, browser-local conversation (ADR-0080).

const STORAGE_PREFIX = "gx-assistant:v1:";

afterEach(() => {
  resetAssistant();
  sessionStorage.clear();
});

const PAGE: AssistantPageContext = {
  screen: "campaign",
  view: "cast",
  campaignId: "c1",
  displayLanguage: "en",
  currentPath: "/c/c1/campaign/cast",
};

/**
 * A scripted AssistantTransport: the test pushes frames (or an error, or the
 * end of the stream) and the store reads them as if from the server.
 */
function scripted() {
  const requests: AssistantRequest[] = [];
  const signals: AbortSignal[] = [];
  const queue: ({ ev: AssistantStreamEvent } | { end: true } | { err: unknown })[] = [];
  let wake: (() => void) | null = null;
  const put = (item: (typeof queue)[number]) => {
    queue.push(item);
    wake?.();
    wake = null;
  };
  const transport: AssistantTransport = async function* (request, signal) {
    requests.push(request);
    signals.push(signal);
    for (;;) {
      while (queue.length === 0) await new Promise<void>((r) => (wake = r));
      const item = queue.shift()!;
      if ("end" in item) return;
      if ("err" in item) throw item.err;
      yield item.ev;
    }
  };
  return {
    transport,
    requests,
    signals,
    push: (...evs: AssistantStreamEvent[]) => evs.forEach((ev) => put({ ev })),
    end: () => put({ end: true }),
    fail: (err: unknown) => put({ err }),
  };
}

/** Lets the store's read loop drain what was pushed. */
const flush = () => act(async () => {
  for (let i = 0; i < 10; i++) await Promise.resolve();
});

const send = (transport: AssistantTransport, message = "How do I add an NPC?") =>
  sendAssistantMessage({ transport, message, campaignId: "c1", pageContext: PAGE });

const lastReply = () => getAssistantState().messages.at(-1)!;

function msg(role: "user" | "assistant", content: string, over: Partial<ChatMessage> = {}): ChatMessage {
  return { id: `${role}-${content.slice(0, 8)}-${Math.random()}`, role, content, tools: [], cards: [], guides: [], status: "done", ...over };
}

const CARD: ActionCard = {
  id: "card-1",
  kind: "navigate",
  title: "Open Cast",
  description: "",
  confirmLabel: "Open",
  params: { screen: "campaign", view: "cast" },
  destructive: false,
};

const HIGHLIGHT: UIDirective = {
  kind: "highlight",
  screen: "",
  view: "",
  campaignId: "",
  targetId: "cast.new-npc",
  title: "Add NPC",
  description: "Here.",
  uiAction: "",
};
const NAVIGATE: UIDirective = { ...HIGHLIGHT, kind: "navigate", screen: "campaign", view: "cast", targetId: "" };

describe("assistantScopeKey", () => {
  it("keys by user and Workspace", () => {
    expect(assistantScopeKey("u1", undefined)).toBe("u1:own");
    expect(assistantScopeKey("u1", "c9")).toBe("u1:guest:c9");
    expect(assistantScopeKey("", undefined)).toBe("me:own");
  });
});

describe("historyFor", () => {
  it("sends the recent turns, trimmed, skipping empty ones", () => {
    expect(historyFor([msg("user", "  hi  "), msg("assistant", "   "), msg("assistant", "Hello!")])).toEqual([
      { role: "user", content: "hi" },
      { role: "assistant", content: "Hello!" },
    ]);
  });

  it(`keeps at most ${HISTORY_MAX_MESSAGES} messages, the newest`, () => {
    const messages = Array.from({ length: 26 }, (_, i) => msg(i % 2 === 0 ? "user" : "assistant", `m${i}`));
    const h = historyFor(messages);
    expect(h).toHaveLength(HISTORY_MAX_MESSAGES);
    expect(h[0]).toEqual({ role: "user", content: "m6" });
    expect(h.at(-1)).toEqual({ role: "assistant", content: "m25" });
  });

  it("always starts with a user turn", () => {
    const messages = Array.from({ length: 25 }, (_, i) => msg(i % 2 === 0 ? "user" : "assistant", `m${i}`));
    // The newest 20 start at m5, an assistant turn: it is dropped.
    const h = historyFor(messages);
    expect(h[0]).toEqual({ role: "user", content: "m6" });
    expect(h).toHaveLength(HISTORY_MAX_MESSAGES - 1);
    expect(historyFor([msg("assistant", "Welcome!")])).toEqual([]);
  });

  it(`caps each message at ${MESSAGE_MAX_CHARS} characters`, () => {
    const h = historyFor([msg("user", "x".repeat(MESSAGE_MAX_CHARS + 500))]);
    expect(h[0]!.content).toHaveLength(MESSAGE_MAX_CHARS);
  });

  it(`caps the whole history at ${HISTORY_MAX_CHARS} characters, dropping the oldest`, () => {
    const big = (role: "user" | "assistant", c: string) => msg(role, c.repeat(MESSAGE_MAX_CHARS));
    const h = historyFor([big("user", "a"), big("assistant", "b"), big("user", "c"), big("assistant", "d"), big("user", "e")]);
    // 4 × 4000 = 16000 fits; a fifth would not. The window then starts at
    // "b" (assistant), which is dropped to start with the user.
    expect(h.map((m) => m.content[0])).toEqual(["c", "d", "e"]);
    expect(h.reduce((n, m) => n + m.content.length, 0)).toBeLessThanOrEqual(HISTORY_MAX_CHARS);
  });
});

describe("sendAssistantMessage", () => {
  it("streams a reply into the store: text, tools, cards, directives, done", async () => {
    setAssistantScope("u1:own");
    const s = scripted();
    expect(send(s.transport, "  How do I add an NPC?  ")).toBe(true);

    let st = getAssistantState();
    expect(st.streaming).toBe(true);
    expect(st.messages.map((m) => [m.role, m.content, m.status])).toEqual([
      ["user", "How do I add an NPC?", "done"],
      ["assistant", "", "streaming"],
    ]);
    await flush();
    expect(s.requests).toEqual([{ campaignId: "c1", message: "How do I add an NPC?", history: [], pageContext: PAGE }]);

    s.push(
      { type: "textDelta", text: "Open " },
      { type: "textDelta", text: "Cast." },
      { type: "toolCall", toolName: "list_npcs", isError: false },
      { type: "actionCard", card: CARD },
      { type: "uiDirective", directive: HIGHLIGHT },
      { type: "uiDirective", directive: NAVIGATE },
    );
    await flush();
    st = getAssistantState();
    expect(lastReply().content).toBe("Open Cast.");
    expect(lastReply().tools).toEqual([{ toolName: "list_npcs", isError: false }]);
    expect(lastReply().cards).toEqual([{ card: CARD, state: "idle" }]);
    // Only highlights are kept on the message (as "Show me").
    expect(lastReply().guides).toEqual([HIGHLIGHT]);
    expect(st.directives.map((d) => d.directive)).toEqual([HIGHLIGHT, NAVIGATE]);
    expect(st.streaming).toBe(true);

    s.push({ type: "done", fullText: "Open the Cast view." });
    s.end();
    await flush();
    st = getAssistantState();
    expect(st.streaming).toBe(false);
    expect(st.error).toBeNull();
    expect(lastReply()).toMatchObject({ content: "Open the Cast view.", status: "done" });

    // Each directive is handed over once.
    expect(takeDirectives()).toEqual([HIGHLIGHT, NAVIGATE]);
    expect(takeDirectives()).toEqual([]);

    // Persisted for a reload, under the Workspace's key.
    const stored = JSON.parse(sessionStorage.getItem(STORAGE_PREFIX + "u1:own")!) as { messages: ChatMessage[] };
    expect(stored.messages.map((m) => [m.role, m.content, m.status])).toEqual([
      ["user", "How do I add an NPC?", "done"],
      ["assistant", "Open the Cast view.", "done"],
    ]);
  });

  it("keeps the streamed text when the done frame's is empty", async () => {
    const s = scripted();
    send(s.transport);
    s.push({ type: "textDelta", text: "Streamed." }, { type: "done", fullText: "  " });
    s.end();
    await flush();
    expect(lastReply()).toMatchObject({ content: "Streamed.", status: "done" });
  });

  it("sends the earlier turns as history, not the new message", async () => {
    const s = scripted();
    send(s.transport, "first");
    s.push({ type: "done", fullText: "reply one" });
    s.end();
    await flush();
    const s2 = scripted();
    send(s2.transport, "second");
    await flush();
    expect(s2.requests[0]!.message).toBe("second");
    expect(s2.requests[0]!.history).toEqual([
      { role: "user", content: "first" },
      { role: "assistant", content: "reply one" },
    ]);
  });

  it("replaces a repeated card instead of duplicating it", async () => {
    const s = scripted();
    send(s.transport);
    s.push(
      { type: "actionCard", card: CARD },
      { type: "actionCard", card: { ...CARD, title: "Open the Cast" } },
      { type: "actionCard", card: { ...CARD, id: "card-2" } },
    );
    await flush();
    expect(lastReply().cards.map((c) => [c.card.id, c.card.title])).toEqual([
      ["card-1", "Open the Cast"],
      ["card-2", "Open Cast"],
    ]);
  });

  it("marks a stream that ends without done as failed", async () => {
    const s = scripted();
    send(s.transport);
    s.push({ type: "textDelta", text: "Half" });
    s.end();
    await flush();
    const st = getAssistantState();
    expect(st.streaming).toBe(false);
    expect(lastReply()).toMatchObject({ content: "Half", status: "failed" });
    expect(st.error?.kind).toBe("generic");
  });

  it("ignores a send while a reply is streaming, and an empty one", async () => {
    const s = scripted();
    expect(send(s.transport, "   ")).toBe(false);
    expect(getAssistantState().messages).toEqual([]);
    expect(send(s.transport, "one")).toBe(true);
    expect(send(s.transport, "two")).toBe(false);
    await flush();
    expect(s.requests).toHaveLength(1);
    expect(getAssistantState().messages.filter((m) => m.role === "user").map((m) => m.content)).toEqual(["one"]);
  });

  it("caps the outgoing message", async () => {
    const s = scripted();
    send(s.transport, "y".repeat(MESSAGE_MAX_CHARS + 10));
    await flush();
    expect(s.requests[0]!.message).toHaveLength(MESSAGE_MAX_CHARS);
  });
});

describe("stopAssistant", () => {
  it("ends the reply in flight, keeps what streamed, and ignores later frames", async () => {
    const s = scripted();
    send(s.transport);
    s.push({ type: "textDelta", text: "So far" });
    await flush();
    act(() => stopAssistant());
    const st = getAssistantState();
    expect(st.streaming).toBe(false);
    expect(lastReply()).toMatchObject({ content: "So far", status: "stopped" });
    expect(s.signals[0]!.aborted).toBe(true);

    s.push({ type: "textDelta", text: " and more" }, { type: "done", fullText: "Other" });
    s.end();
    await flush();
    expect(lastReply()).toMatchObject({ content: "So far", status: "stopped" });
    expect(getAssistantState().error).toBeNull();
    // A new send works after a stop.
    expect(send(scripted().transport, "again")).toBe(true);
  });

  it("does nothing when nothing is streaming", () => {
    const before = getAssistantState();
    stopAssistant();
    expect(getAssistantState()).toBe(before);
  });
});

describe("errors", () => {
  async function failWith(err: unknown) {
    const s = scripted();
    send(s.transport);
    s.fail(err);
    await flush();
    return getAssistantState();
  }

  it("shows Unimplemented as \"not available on this server\"", async () => {
    const st = await failWith(new ConnectError("no such rpc", Code.Unimplemented));
    expect(st.error).toEqual({ kind: "unavailable", message: "no such rpc" });
    expect(st.streaming).toBe(false);
    expect(lastReply().status).toBe("failed");
  });

  it("tells an allowance refusal apart through the Planning classifier", async () => {
    const st = await failWith(
      new ConnectError("plan used up", Code.ResourceExhausted, { "Glyphoxa-Error-Reason": "allowance_exhausted" }),
    );
    expect(st.error?.kind).toBe("allowance");
  });

  it("classifies the other codes", () => {
    expect(classifyAssistantError(new ConnectError("x", Code.PermissionDenied)).kind).toBe("denied");
    expect(classifyAssistantError(new ConnectError("x", Code.Unauthenticated)).kind).toBe("denied");
    expect(classifyAssistantError(new ConnectError("x", Code.ResourceExhausted)).kind).toBe("provider");
    expect(classifyAssistantError(new ConnectError("x", Code.FailedPrecondition)).kind).toBe("noKey");
    expect(classifyAssistantError(new Error("boom")).kind).toBe("generic");
  });

  it("dismisses the error", async () => {
    await failWith(new Error("boom"));
    act(() => dismissAssistantError());
    expect(getAssistantState().error).toBeNull();
  });
});

describe("Workspace scope", () => {
  it("keeps the conversation on a remount into the same Workspace", async () => {
    setAssistantScope("u1:own");
    const s = scripted();
    send(s.transport, "hello");
    s.push({ type: "done", fullText: "hi" });
    s.end();
    await flush();
    setAssistantScope("u1:own");
    expect(getAssistantState().messages.map((m) => m.content)).toEqual(["hello", "hi"]);
  });

  it("drops the previous Workspace's conversation and aborts its stream on a switch", async () => {
    setAssistantScope("u1:own");
    const s = scripted();
    send(s.transport, "secret plans");
    s.push({ type: "textDelta", text: "Partial" });
    await flush();
    expect(sessionStorage.getItem(STORAGE_PREFIX + "u1:own")).not.toBeNull();

    act(() => setAssistantScope("u1:guest:c9"));
    let st = getAssistantState();
    expect(st.scopeKey).toBe("u1:guest:c9");
    expect(st.messages).toEqual([]);
    expect(st.streaming).toBe(false);
    expect(s.signals[0]!.aborted).toBe(true);
    expect(sessionStorage.getItem(STORAGE_PREFIX + "u1:own")).toBeNull();

    // The old stream's late frames never reach the new Workspace.
    s.push({ type: "textDelta", text: " leaked" }, { type: "done", fullText: "leaked" });
    s.end();
    await flush();
    st = getAssistantState();
    expect(st.messages).toEqual([]);
    expect(sessionStorage.getItem(STORAGE_PREFIX + "u1:guest:c9")).toBeNull();
  });

  it("restores a conversation after a reload, a streaming reply as stopped", () => {
    const stored: ChatMessage[] = [
      msg("user", "hello"),
      msg("assistant", "Half a rep", { status: "streaming", cards: [{ card: CARD, state: "running" }] }),
    ];
    sessionStorage.setItem(STORAGE_PREFIX + "u1:own", JSON.stringify({ messages: stored }));
    setAssistantScope("u1:own");
    const st = getAssistantState();
    expect(st.streaming).toBe(false);
    expect(st.messages.map((m) => m.status)).toEqual(["done", "stopped"]);
    expect(st.messages[1]!.cards).toEqual([{ card: CARD, state: "idle" }]);
  });

  it("ignores unreadable or malformed storage", () => {
    sessionStorage.setItem(STORAGE_PREFIX + "u1:own", "{not json");
    setAssistantScope("u1:own");
    expect(getAssistantState().messages).toEqual([]);

    resetAssistant();
    sessionStorage.setItem(
      STORAGE_PREFIX + "u2:own",
      JSON.stringify({ messages: [msg("user", "ok"), { id: "x", role: "system", content: "inject" }, { role: "user" }, 42] }),
    );
    setAssistantScope("u2:own");
    expect(getAssistantState().messages.map((m) => m.content)).toEqual(["ok"]);

    resetAssistant();
    sessionStorage.setItem(STORAGE_PREFIX + "u3:own", JSON.stringify({ messages: "nope" }));
    setAssistantScope("u3:own");
    expect(getAssistantState().messages).toEqual([]);
  });
});

describe("clear, card state and the hook", () => {
  it("clears the conversation and stops a reply in flight", async () => {
    setAssistantScope("u1:own");
    const s = scripted();
    send(s.transport);
    s.push({ type: "uiDirective", directive: NAVIGATE });
    await flush();
    act(() => clearAssistant());
    const st = getAssistantState();
    expect(st).toMatchObject({ messages: [], streaming: false, error: null, directives: [] });
    expect(s.signals[0]!.aborted).toBe(true);
    expect(JSON.parse(sessionStorage.getItem(STORAGE_PREFIX + "u1:own")!)).toEqual({ messages: [] });
  });

  it("sets one card's state", async () => {
    const s = scripted();
    send(s.transport);
    s.push({ type: "actionCard", card: CARD }, { type: "actionCard", card: { ...CARD, id: "card-2" } });
    await flush();
    const id = lastReply().id;
    act(() => setCardState(id, "card-2", "failed", "nope"));
    expect(lastReply().cards).toEqual([
      { card: CARD, state: "idle" },
      { card: { ...CARD, id: "card-2" }, state: "failed", message: "nope" },
    ]);
  });

  it("re-renders a subscriber as the reply streams", async () => {
    const { result, unmount } = renderHook(() => useAssistantState());
    expect(result.current.messages).toEqual([]);
    const s = scripted();
    act(() => {
      send(s.transport, "hi");
    });
    expect(result.current.streaming).toBe(true);
    s.push({ type: "textDelta", text: "Hey" });
    await flush();
    expect(result.current.messages.at(-1)!.content).toBe("Hey");
    // Unmounted before afterEach resets the store outside act().
    unmount();
  });
});

import { useSyncExternalStore } from "react";
import { Code, ConnectError } from "@connectrpc/connect";

import { classifyExchangeError, type ExchangeErrorKind } from "@/screens/campaign/planningStream";
import type {
  ActionCard,
  AssistantHistoryMessage,
  AssistantPageContext,
  AssistantTransport,
  UIDirective,
} from "./assistantTypes";

// The App Assistant's conversation (ADR-0080), at module level like the
// Planning chat's exchanges (planningStream.ts): a reply keeps streaming while
// the shell remounts — a campaign switch remounts the whole shell — and the
// bar picks it up again when it comes back.
//
// The conversation is EPHEMERAL and browser-local. It is never a Planning
// Thread and never touches the server's storage: the server is stateless per
// exchange and gets the recent turns as `history`. A copy lives in
// sessionStorage, keyed by the user and the Workspace (the GM's own, or one
// guest Campaign), so a page change or a reload keeps it, closing the tab
// forgets it, and switching Workspace drops it — a guest conversation never
// shows up in the GM's own Workspace or the other way round.

export type ToolChip = { toolName: string; isError: boolean };

export type CardState = "idle" | "running" | "done" | "failed";

export type CardEntry = { card: ActionCard; state: CardState; message?: string };

export type MessageStatus = "streaming" | "done" | "stopped" | "failed";

export type ChatMessage = {
  id: string;
  role: "user" | "assistant";
  content: string;
  tools: ToolChip[];
  cards: CardEntry[];
  /** Highlights the assistant made in this reply — offered again as "Show me". */
  guides: UIDirective[];
  status: MessageStatus;
};

export type AssistantErrorKind = ExchangeErrorKind | "unavailable" | "denied";

export type AssistantError = { kind: AssistantErrorKind; message: string };

export type AssistantState = {
  /** The Workspace the conversation belongs to; null before the bar mounted. */
  scopeKey: string | null;
  messages: ChatMessage[];
  streaming: boolean;
  error: AssistantError | null;
  /** UI directives received and not yet acted on, oldest first. */
  directives: { id: number; directive: UIDirective }[];
};

const EMPTY: AssistantState = { scopeKey: null, messages: [], streaming: false, error: null, directives: [] };

/** What the server is sent of the conversation (it caps the same way). */
export const HISTORY_MAX_MESSAGES = 20;
export const HISTORY_MAX_CHARS = 16_000;
export const MESSAGE_MAX_CHARS = 4_000;
/** What the browser keeps, so sessionStorage never grows without bound. */
const STORED_MAX_MESSAGES = 60;

const STORAGE_PREFIX = "gx-assistant:v1:";

let state: AssistantState = EMPTY;
const listeners = new Set<() => void>();
let controller: AbortController | null = null;
let lastId = 0;
let lastDirectiveId = 0;

function emit(next: AssistantState, persist = true) {
  state = next;
  if (persist) save();
  for (const l of listeners) l();
}

function subscribe(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

export function getAssistantState(): AssistantState {
  return state;
}

export function useAssistantState(): AssistantState {
  return useSyncExternalStore(subscribe, getAssistantState, getAssistantState);
}

/** The sessionStorage key of one user's conversation in one Workspace. */
export function assistantScopeKey(userId: string, guestCampaignId: string | undefined): string {
  return `${userId || "me"}:${guestCampaignId ? `guest:${guestCampaignId}` : "own"}`;
}

function save() {
  if (!state.scopeKey) return;
  try {
    const messages = state.messages.slice(-STORED_MAX_MESSAGES);
    sessionStorage.setItem(STORAGE_PREFIX + state.scopeKey, JSON.stringify({ messages }));
  } catch {
    // storage full or unavailable: the conversation just does not survive a reload
  }
}

function load(scopeKey: string): ChatMessage[] {
  try {
    const raw = sessionStorage.getItem(STORAGE_PREFIX + scopeKey);
    if (!raw) return [];
    const parsed = JSON.parse(raw) as { messages?: unknown };
    if (!Array.isArray(parsed.messages)) return [];
    return parsed.messages.filter(isMessage).map((m) => ({
      ...m,
      // A reply that was streaming when the page went away will not finish.
      status: m.status === "streaming" ? "stopped" : m.status,
      cards: m.cards.map((c) => (c.state === "running" ? { ...c, state: "idle" } : c)),
    }));
  } catch {
    return [];
  }
}

function isMessage(m: unknown): m is ChatMessage {
  if (!m || typeof m !== "object") return false;
  const o = m as Record<string, unknown>;
  return (
    typeof o.id === "string" &&
    (o.role === "user" || o.role === "assistant") &&
    typeof o.content === "string" &&
    Array.isArray(o.tools) &&
    Array.isArray(o.cards) &&
    Array.isArray(o.guides) &&
    typeof o.status === "string"
  );
}

function forget(scopeKey: string) {
  try {
    sessionStorage.removeItem(STORAGE_PREFIX + scopeKey);
  } catch {
    // nothing stored
  }
}

/**
 * Puts the store on the conversation of `scopeKey`. Moving to ANOTHER
 * Workspace stops a reply in flight and drops the previous Workspace's
 * conversation; the same Workspace again (a remount) changes nothing.
 */
export function setAssistantScope(scopeKey: string) {
  if (state.scopeKey === scopeKey) return;
  const previous = state.scopeKey;
  controller?.abort();
  controller = null;
  if (previous) forget(previous);
  emit({ ...EMPTY, scopeKey, messages: load(scopeKey) }, false);
}

function patchMessage(id: string, change: (m: ChatMessage) => ChatMessage, persist = true) {
  const i = state.messages.findIndex((m) => m.id === id);
  if (i < 0) return;
  const messages = state.messages.slice();
  messages[i] = change(messages[i]!);
  emit({ ...state, messages }, persist);
}

/** The recent turns the server is sent, newest last, within its caps. */
export function historyFor(messages: readonly ChatMessage[]): AssistantHistoryMessage[] {
  const out: AssistantHistoryMessage[] = [];
  let chars = 0;
  for (let i = messages.length - 1; i >= 0 && out.length < HISTORY_MAX_MESSAGES; i--) {
    const m = messages[i]!;
    const content = m.content.trim().slice(0, MESSAGE_MAX_CHARS);
    if (content === "") continue;
    if (chars + content.length > HISTORY_MAX_CHARS) break;
    chars += content.length;
    out.unshift({ role: m.role, content });
  }
  // The server wants a conversation that starts with the user.
  while (out.length > 0 && out[0]!.role !== "user") out.shift();
  return out;
}

export function classifyAssistantError(err: unknown): AssistantError {
  const ce = ConnectError.from(err);
  if (ce.code === Code.Unimplemented) return { kind: "unavailable", message: ce.rawMessage };
  if (ce.code === Code.PermissionDenied || ce.code === Code.Unauthenticated) return { kind: "denied", message: ce.rawMessage };
  return classifyExchangeError(ce);
}

export type SendOptions = {
  transport: AssistantTransport;
  message: string;
  campaignId?: string;
  pageContext: AssistantPageContext;
};

/**
 * Sends one message and reads the reply into the store. Returns at once; a
 * send while a reply is streaming is ignored.
 */
export function sendAssistantMessage({ transport, message, campaignId, pageContext }: SendOptions): boolean {
  const text = message.trim().slice(0, MESSAGE_MAX_CHARS);
  if (text === "" || state.streaming) return false;
  const history = historyFor(state.messages);
  const user: ChatMessage = {
    id: `m${++lastId}-${Date.now()}`,
    role: "user",
    content: text,
    tools: [],
    cards: [],
    guides: [],
    status: "done",
  };
  const reply: ChatMessage = {
    id: `m${++lastId}-${Date.now()}`,
    role: "assistant",
    content: "",
    tools: [],
    cards: [],
    guides: [],
    status: "streaming",
  };
  emit({ ...state, messages: [...state.messages, user, reply], streaming: true, error: null });
  const abort = new AbortController();
  controller = abort;
  void run(transport, abort, reply.id, { campaignId, message: text, history, pageContext });
  return true;
}

async function run(
  transport: AssistantTransport,
  abort: AbortController,
  replyId: string,
  request: Parameters<AssistantTransport>[0],
) {
  const mine = () => controller === abort && !abort.signal.aborted;
  let done = false;
  try {
    for await (const ev of transport(request, abort.signal)) {
      if (!mine()) return;
      switch (ev.type) {
        case "textDelta":
          // Deltas are not persisted one by one; the end of the stream is.
          patchMessage(replyId, (m) => ({ ...m, content: m.content + ev.text }), false);
          break;
        case "toolCall":
          patchMessage(replyId, (m) => ({ ...m, tools: [...m.tools, { toolName: ev.toolName, isError: ev.isError }] }), false);
          break;
        case "actionCard":
          patchMessage(replyId, (m) =>
            // One card per id: a repeated frame replaces, never duplicates.
            ({ ...m, cards: [...m.cards.filter((c) => c.card.id !== ev.card.id || ev.card.id === ""), { card: ev.card, state: "idle" }] }),
          );
          break;
        case "uiDirective":
          emit(
            {
              ...state,
              directives: [...state.directives, { id: ++lastDirectiveId, directive: ev.directive }],
              messages: ev.directive.kind === "highlight"
                ? state.messages.map((m) => (m.id === replyId ? { ...m, guides: [...m.guides, ev.directive] } : m))
                : state.messages,
            },
            false,
          );
          break;
        case "done":
          done = true;
          patchMessage(replyId, (m) => ({ ...m, content: ev.fullText.trim() !== "" ? ev.fullText : m.content }), false);
          break;
      }
    }
    if (!mine()) return;
    controller = null;
    if (done) {
      patchMessage(replyId, (m) => ({ ...m, status: "done" }));
      emit({ ...state, streaming: false });
    } else {
      patchMessage(replyId, (m) => ({ ...m, status: "failed" }));
      emit({ ...state, streaming: false, error: { kind: "generic", message: "" } });
    }
  } catch (err) {
    if (abort.signal.aborted || controller !== abort) return;
    controller = null;
    patchMessage(replyId, (m) => ({ ...m, status: "failed" }));
    emit({ ...state, streaming: false, error: classifyAssistantError(err) });
  }
}

/** Stop: ends the reply in flight; what streamed so far stays. */
export function stopAssistant() {
  if (!state.streaming) return;
  controller?.abort();
  controller = null;
  const messages = state.messages.map((m) => (m.status === "streaming" ? { ...m, status: "stopped" as const } : m));
  emit({ ...state, messages, streaming: false });
}

/** New chat: forgets the conversation (and stops a reply in flight). */
export function clearAssistant() {
  controller?.abort();
  controller = null;
  emit({ ...state, messages: [], streaming: false, error: null, directives: [] });
}

export function dismissAssistantError() {
  emit({ ...state, error: null }, false);
}

/** Hands over the directives received so far; each is handed over once. */
export function takeDirectives(): UIDirective[] {
  if (state.directives.length === 0) return [];
  const out = state.directives.map((d) => d.directive);
  emit({ ...state, directives: [] }, false);
  return out;
}

export function setCardState(messageId: string, cardId: string, cardState: CardState, message?: string) {
  patchMessage(messageId, (m) => ({
    ...m,
    cards: m.cards.map((c) => (c.card.id === cardId ? { ...c, state: cardState, message } : c)),
  }));
}

/** Test seam: aborts everything and empties the store (storage is left to the test). */
export function resetAssistant() {
  controller?.abort();
  controller = null;
  emit(EMPTY, false);
}

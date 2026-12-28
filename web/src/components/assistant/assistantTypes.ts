// The App Assistant's domain types (ADR-0080), shared by the transport, the
// store, the bar and the spotlight. They mirror ChatService.AppAssistantExchange
// in proto/glyphoxa/management/v1/management.proto, but as plain objects: the
// rest of the assistant never sees a generated message, so the one file that
// does (assistantTransport.ts) is the only one a proto change touches.

export type AssistantRole = "user" | "assistant";

export type AssistantHistoryMessage = { role: AssistantRole; content: string };

/** Where the user is while asking — the server tailors its answer to it. */
export type AssistantPageContext = {
  screen: string;
  view: string;
  campaignId: string;
  displayLanguage: string;
  currentPath: string;
};

export type AssistantRequest = {
  campaignId?: string;
  message: string;
  history: AssistantHistoryMessage[];
  pageContext: AssistantPageContext;
};

export type UIDirectiveKind = "navigate" | "highlight" | "open_ui";
export type UIAction = "command_palette" | "appearance" | "new_campaign" | "new_npc";

/** A UI step the assistant asks the web app to take (navigate, point at, open). */
export type UIDirective = {
  kind: string;
  screen: string;
  view: string;
  campaignId: string;
  targetId: string;
  title: string;
  description: string;
  uiAction: string;
};

export type ActionCardKind =
  | "start_session"
  | "stop_session"
  | "switch_campaign"
  | "navigate"
  | "open_ui"
  | "run_table_action";

/** A 1-click action the assistant proposes; nothing happens until the user confirms it. */
export type ActionCard = {
  id: string;
  kind: string;
  title: string;
  description: string;
  confirmLabel: string;
  params: Record<string, string>;
  destructive: boolean;
};

export type AssistantStreamEvent =
  | { type: "textDelta"; text: string }
  | { type: "toolCall"; toolName: string; isError: boolean }
  | { type: "uiDirective"; directive: UIDirective }
  | { type: "actionCard"; card: ActionCard }
  | { type: "done"; fullText: string };

/**
 * One exchange on the wire: sends `request` and yields the server's events
 * until the stream ends. Aborting `signal` ends it early. Injectable, so the
 * bar is tested against a scripted stream and never needs a server.
 */
export type AssistantTransport = (request: AssistantRequest, signal: AbortSignal) => AsyncIterable<AssistantStreamEvent>;

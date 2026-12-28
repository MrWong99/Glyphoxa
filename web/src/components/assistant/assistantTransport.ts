import { Code, ConnectError, createClient, type Transport } from "@connectrpc/connect";

import { ChatService } from "@gen/glyphoxa/management/v1/management_pb";
import type { ActionCard, AssistantRequest, AssistantStreamEvent, AssistantTransport, UIDirective } from "./assistantTypes";

// The App Assistant's transport seam (ADR-0080): the ONE file that knows the
// assistant runs over ChatService.AppAssistantExchange, a Connect server
// stream, and that maps its generated messages onto the plain domain types of
// ./assistantTypes.
//
// It is called the way planningStream.ts calls ChatService.planningExchange —
// createClient(ChatService, transport) — through the app's transport, so the
// Campaign Scope header, CSRF and the session cookie ride along exactly as on
// every other call.
//
// The client is looked up by method name rather than through the generated
// typings, so this file compiles against a gen/ that predates the RPC: there
// the method is simply absent and the exchange fails Unimplemented, which the
// bar shows as "the assistant is not available on this server".
// TODO(ADR-0080): once gen/ carries AppAssistantExchange everywhere, replace
// the WireClient cast with `createClient(ChatService, transport).appAssistantExchange`
// and the Wire* types with the generated AppAssistantExchangeRequest/Response.

type WireDirective = UIDirective;
type WireCard = Omit<ActionCard, "params"> & { params: { [key: string]: string } };

/** The generated AppAssistantExchangeResponse, structurally. */
type WireResponse = {
  event:
    | { case: "textDelta"; value: string }
    | { case: "toolCall"; value: { toolName: string; isError: boolean } }
    | { case: "uiDirective"; value: WireDirective }
    | { case: "actionCard"; value: WireCard }
    | { case: "done"; value: { fullText: string } }
    | { case: undefined; value?: undefined };
};

/** The generated AppAssistantExchangeRequest init shape, structurally. */
type WireRequest = {
  campaignId: string;
  message: string;
  history: { role: string; content: string }[];
  pageContext: {
    screen: string;
    view: string;
    campaignId: string;
    displayLanguage: string;
    currentPath: string;
  };
};

type WireClient = {
  appAssistantExchange?: (request: WireRequest, options: { signal: AbortSignal }) => AsyncIterable<WireResponse>;
};

export function toWireRequest(request: AssistantRequest): WireRequest {
  return {
    campaignId: request.campaignId ?? "",
    message: request.message,
    history: request.history.map((m) => ({ role: m.role, content: m.content })),
    pageContext: { ...request.pageContext },
  };
}

const str = (v: unknown): string => (typeof v === "string" ? v : "");

/** Maps one stream frame onto a domain event; null for a frame this client does not know. */
export function fromWireResponse(res: WireResponse): AssistantStreamEvent | null {
  const ev = res.event;
  switch (ev.case) {
    case "textDelta":
      return { type: "textDelta", text: str(ev.value) };
    case "toolCall":
      return { type: "toolCall", toolName: str(ev.value.toolName), isError: ev.value.isError === true };
    case "uiDirective": {
      const d = ev.value;
      return {
        type: "uiDirective",
        directive: {
          kind: str(d.kind),
          screen: str(d.screen),
          view: str(d.view),
          campaignId: str(d.campaignId),
          targetId: str(d.targetId),
          title: str(d.title),
          description: str(d.description),
          uiAction: str(d.uiAction),
        },
      };
    }
    case "actionCard": {
      const c = ev.value;
      const params: Record<string, string> = {};
      for (const [k, v] of Object.entries(c.params ?? {})) if (typeof v === "string") params[k] = v;
      return {
        type: "actionCard",
        card: {
          id: str(c.id),
          kind: str(c.kind),
          title: str(c.title),
          description: str(c.description),
          confirmLabel: str(c.confirmLabel),
          params,
          destructive: c.destructive === true,
        },
      };
    }
    case "done":
      return { type: "done", fullText: str(ev.value.fullText) };
    default:
      return null;
  }
}

/** The production transport: AppAssistantExchange over the app's Connect transport. */
export function connectAssistantTransport(transport: Transport): AssistantTransport {
  return async function* exchange(request, signal) {
    const client = createClient(ChatService, transport) as unknown as WireClient;
    if (typeof client.appAssistantExchange !== "function") {
      throw new ConnectError("the App Assistant is not available on this server", Code.Unimplemented);
    }
    for await (const res of client.appAssistantExchange(toWireRequest(request), { signal })) {
      const event = fromWireResponse(res);
      if (event) yield event;
    }
  };
}

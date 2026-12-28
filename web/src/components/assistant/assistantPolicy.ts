import type { GuestWorkspace } from "@gen/glyphoxa/management/v1/management_pb";
import { capabilitiesFor, type Capabilities } from "@/app/capabilities";
import { campaignDestinationsFor, screenDestinationsFor } from "@/app/destinations";
import type { ScreenName } from "@/app/screenNav";
import { isCampaignView, type CampaignView } from "@/screens/campaign/views";
import type { ActionCard, ActionCardKind, UIAction, UIDirective } from "./assistantTypes";
import { guideLocation, isGuideTargetId, type GuideTargetId } from "./guideTargets";

// What the App Assistant may make the web app DO, decided client-side
// (ADR-0080). The server validates every directive and card against the
// caller's role and Guest Rights before it sends one; this is the second
// check, so a directive that slipped through — a prompt-injected screen name,
// a GM card in a guest's stream — is dropped here instead of acted on.
//
// Everything is an allowlist: a screen, view, guide target, UI action or card
// kind this file does not name is refused. Nothing from the wire ever becomes
// a URL, a selector or a route segment without passing through here.

/** Who is asking: the same facts the sidebar filters its destinations by. */
export type AssistantViewer = {
  isPlatformAdmin?: boolean;
  guest?: Pick<GuestWorkspace, "rights" | "hasCharacter" | "campaignId">;
};

/** A place in the app the assistant may take the viewer. */
export type Destination =
  | { screen: "campaign"; view: CampaignView; campaignId?: string }
  | { screen: Exclude<ScreenName, "campaign">; campaignId?: string };

export const CARD_KINDS: readonly ActionCardKind[] = [
  "start_session",
  "stop_session",
  "switch_campaign",
  "navigate",
  "open_ui",
  "run_table_action",
];

/** Card kinds only the GM may be offered — never rendered, never run, for a Campaign Guest. */
export const GM_ONLY_CARD_KINDS: ReadonlySet<string> = new Set<ActionCardKind>([
  "start_session",
  "stop_session",
  "switch_campaign",
  "run_table_action",
]);

export const UI_ACTIONS: readonly UIAction[] = ["command_palette", "appearance", "new_campaign", "new_npc"];
const GM_ONLY_UI_ACTIONS: ReadonlySet<string> = new Set<UIAction>(["new_campaign", "new_npc"]);

// The screen being offered is not always enough: a guest with transcripts
// opens the Session screen too, but its live controls are the GM's and are
// never drawn for them. A target listed here also needs this capability.
const TARGET_NEEDS: Partial<Record<GuideTargetId, keyof Capabilities>> = {
  "session.channel-select": "manage",
  "session.start": "manage",
  "session.stop": "manage",
  "session.voice-controls": "manage",
  "session.action-bar": "manage",
  "session.voice-desk": "manage",
  "session.transcript": "transcriptsRead",
  "session.highlights": "highlightsRead",
  "wiki.new-entry": "wikiEdit",
  "wiki.search": "wikiRead",
  "maps.new": "manage",
  "planning.composer": "planningUse",
  // Planning Calls are the GM's (ADR-0074), whatever a guest may type.
  "planning.call": "manage",
};

// The server's campaign ids are UUIDs; anything else is not one of ours.
const CAMPAIGN_ID = /^[A-Za-z0-9_-]{1,64}$/;

export function isCardKind(kind: string): kind is ActionCardKind {
  return (CARD_KINDS as readonly string[]).includes(kind);
}

function isUIAction(action: string): action is UIAction {
  return (UI_ACTIONS as readonly string[]).includes(action);
}

/** True when the viewer may open this UI. */
export function uiActionAllowed(action: string, viewer: AssistantViewer): action is UIAction {
  if (!isUIAction(action)) return false;
  return !(viewer.guest && GM_ONLY_UI_ACTIONS.has(action));
}

/**
 * Turns a requested screen / view / campaign into a destination this viewer
 * is offered, or null. `currentCampaignId` is the campaign the tab is on: a
 * request for another campaign is a GM's switch, which a guest never gets.
 */
export function resolveDestination(
  req: { screen: string; view?: string; campaignId?: string },
  viewer: AssistantViewer,
  currentCampaignId?: string,
): Destination | null {
  // The model sometimes says "setup" for the Setup screen; the web calls it
  // configuration.
  const screen = req.screen === "setup" ? "configuration" : req.screen;
  let campaignId: string | undefined;
  if (req.campaignId && req.campaignId !== currentCampaignId) {
    if (!CAMPAIGN_ID.test(req.campaignId)) return null;
    // A guest's one campaign is the one their Workspace names.
    if (viewer.guest) {
      if (req.campaignId !== viewer.guest.campaignId) return null;
    } else {
      campaignId = req.campaignId;
    }
  }
  if (screen === "campaign") {
    const offered = campaignDestinationsFor(viewer);
    const view = req.view ? req.view : offered[0]?.view;
    if (!isCampaignView(view) || !offered.some((d) => d.view === view)) return null;
    return campaignId ? { screen: "campaign", view, campaignId } : { screen: "campaign", view };
  }
  const dest = screenDestinationsFor(viewer).find((d) => d.screen === screen);
  if (!dest) return null;
  return campaignId ? { screen: dest.screen, campaignId } : { screen: dest.screen };
}

/** The destination a guide target lives on: null for the shell's chrome, undefined when not offered. */
export function targetDestination(id: GuideTargetId, viewer: AssistantViewer): Destination | null | undefined {
  const need = TARGET_NEEDS[id];
  if (need && !capabilitiesFor(viewer.guest)[need]) return undefined;
  const where = guideLocation(id);
  if (where.kind === "chrome") {
    // A sidebar item is only drawn for a destination the viewer is offered:
    // pointing a guest at "nav.cast" would point at nothing.
    if (id.startsWith("nav.")) {
      const name = id.slice(4);
      const offered =
        campaignDestinationsFor(viewer).some((d) => d.view === name) ||
        screenDestinationsFor(viewer).some((d) => d.screen === name);
      if (!offered) return undefined;
    }
    return null;
  }
  const dest =
    where.kind === "campaign"
      ? resolveDestination({ screen: "campaign", view: where.view }, viewer)
      : resolveDestination({ screen: where.screen }, viewer);
  return dest ?? undefined;
}

/** A validated directive, ready to act on. */
export type ResolvedDirective =
  | { kind: "navigate"; destination: Destination }
  | { kind: "highlight"; targetId: GuideTargetId; destination: Destination | null; title: string; description: string }
  | { kind: "open_ui"; action: UIAction };

/** Validates a directive from the stream; null when this viewer may not act on it. */
export function resolveDirective(
  d: UIDirective,
  viewer: AssistantViewer,
  currentCampaignId?: string,
): ResolvedDirective | null {
  switch (d.kind) {
    case "navigate": {
      const destination = resolveDestination(d, viewer, currentCampaignId);
      return destination ? { kind: "navigate", destination } : null;
    }
    case "highlight": {
      if (!isGuideTargetId(d.targetId)) return null;
      const destination = targetDestination(d.targetId, viewer);
      if (destination === undefined) return null;
      return {
        kind: "highlight",
        targetId: d.targetId,
        destination,
        title: d.title.slice(0, 120),
        description: d.description.slice(0, 600),
      };
    }
    case "open_ui":
      return uiActionAllowed(d.uiAction, viewer) ? { kind: "open_ui", action: d.uiAction } : null;
    default:
      return null;
  }
}

/** True when this card may be shown to (and run by) this viewer. */
export function cardAllowed(card: ActionCard, viewer: AssistantViewer, currentCampaignId?: string): boolean {
  if (!isCardKind(card.kind)) return false;
  if (viewer.guest && GM_ONLY_CARD_KINDS.has(card.kind)) return false;
  const p = card.params;
  switch (card.kind) {
    case "navigate":
      return resolveDestination({ screen: p.screen ?? "", view: p.view, campaignId: p.campaign_id }, viewer, currentCampaignId) !== null;
    case "open_ui":
      return uiActionAllowed(p.ui_action ?? "", viewer);
    case "switch_campaign":
      return CAMPAIGN_ID.test(p.campaign_id ?? "");
    case "start_session":
    case "stop_session":
      return !p.campaign_id || CAMPAIGN_ID.test(p.campaign_id);
    case "run_table_action":
      // One line, as the server validates it: never a second command smuggled
      // in after a newline.
      return (
        typeof p.line === "string" && p.line.trim().startsWith("/") && p.line.length <= 500 && !/[\r\n]/.test(p.line)
      );
  }
}

import type { ScreenName } from "@/app/screenNav";
import type { CampaignView } from "@/screens/campaign/views";

// The UI Guide Target catalog (ADR-0080): every element the App Assistant may
// point at, by a stable id carried in the DOM as `data-guide-target="<id>"`.
//
// The ids are a contract with the server: internal/appassist lists the same
// catalog in its system prompt and validates `highlight_ui` against it. A
// directive naming an id that is not here is dropped by the client, so a
// prompt-injected id can never become an arbitrary CSS selector.
//
// `where` says which screen (and Campaign view) renders the element, so a
// highlight of something on another page navigates there first. "chrome" is
// the shell itself — the sidebar and the topbar — present on every screen.

export type GuideLocation =
  | { kind: "chrome" }
  | { kind: "screen"; screen: Exclude<ScreenName, "campaign"> }
  | { kind: "campaign"; view: CampaignView };

const chrome: GuideLocation = { kind: "chrome" };
const onScreen = (screen: Exclude<ScreenName, "campaign">): GuideLocation => ({ kind: "screen", screen });
const onView = (view: CampaignView): GuideLocation => ({ kind: "campaign", view });

export const GUIDE_TARGETS = {
  // ── Sidebar / chrome ────────────────────────────────────────────────────
  "nav.overview": chrome,
  "nav.cast": chrome,
  "nav.scenes": chrome,
  "nav.knowledge": chrome,
  "nav.maps": chrome,
  "nav.players": chrome,
  "nav.proposals": chrome,
  "nav.planning": chrome,
  "nav.sharing": chrome,
  "nav.settings": chrome,
  "nav.character": chrome,
  "nav.session": chrome,
  "nav.campaigns": chrome,
  "nav.configuration": chrome,
  "nav.admin": chrome,
  "topbar.search": chrome,
  "topbar.campaign-switcher": chrome,
  "topbar.sidebar-toggle": chrome,
  "sidebar.user-menu": chrome,
  // ── Session ─────────────────────────────────────────────────────────────
  "session.channel-select": onScreen("session"),
  "session.start": onScreen("session"),
  "session.stop": onScreen("session"),
  "session.voice-controls": onScreen("session"),
  "session.action-bar": onScreen("session"),
  "session.voice-desk": onScreen("session"),
  "session.transcript": onScreen("session"),
  "session.highlights": onScreen("session"),
  // ── Campaign views ──────────────────────────────────────────────────────
  "cast.new-npc": onView("cast"),
  "cast.butler": onView("cast"),
  "scenes.new": onView("scenes"),
  "wiki.new-entry": onView("knowledge"),
  "wiki.search": onView("knowledge"),
  "maps.new": onView("maps"),
  "players.add": onView("players"),
  "planning.composer": onView("planning"),
  "planning.call": onView("planning"),
  // ── Tenant screens ──────────────────────────────────────────────────────
  "campaigns.new": onScreen("campaigns"),
  "campaigns.import": onScreen("campaigns"),
  "setup.discord": onScreen("configuration"),
  "setup.providers": onScreen("configuration"),
  "setup.models": onScreen("configuration"),
  "setup.spend": onScreen("configuration"),
} as const satisfies Record<string, GuideLocation>;

export type GuideTargetId = keyof typeof GUIDE_TARGETS;

export const GUIDE_TARGET_IDS = Object.keys(GUIDE_TARGETS) as GuideTargetId[];

export function isGuideTargetId(id: unknown): id is GuideTargetId {
  return typeof id === "string" && Object.prototype.hasOwnProperty.call(GUIDE_TARGETS, id);
}

/** Where the element with this id is rendered. */
export function guideLocation(id: GuideTargetId): GuideLocation {
  return GUIDE_TARGETS[id];
}

/** The attribute to spread onto the element: `<button {...guideTarget("cast.new-npc")}>`. */
export function guideTarget(id: GuideTargetId): { "data-guide-target": GuideTargetId } {
  return { "data-guide-target": id };
}

/**
 * The element currently rendered for `id`, if any. The id comes from the
 * catalog, never straight from the wire, so it is safe in a selector; the
 * first VISIBLE match wins (a screen can render the same control twice — one
 * copy for the phone layout, one for the desktop).
 */
export function findGuideElement(id: GuideTargetId, root: ParentNode = document): HTMLElement | null {
  const all = root.querySelectorAll<HTMLElement>(`[data-guide-target="${id}"]`);
  let first: HTMLElement | null = null;
  for (const el of all) {
    first ??= el;
    // jsdom lays nothing out (every rect is 0×0), so only a real layout can
    // tell a hidden copy apart; there, prefer one that takes up space.
    const rect = el.getBoundingClientRect();
    if (rect.width > 0 || rect.height > 0) return el;
  }
  return first;
}

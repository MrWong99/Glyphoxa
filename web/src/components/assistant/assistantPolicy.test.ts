import { describe, it, expect } from "vitest";

import { GuestRight } from "@gen/glyphoxa/management/v1/management_pb";
import {
  CARD_KINDS,
  GM_ONLY_CARD_KINDS,
  UI_ACTIONS,
  cardAllowed,
  isCardKind,
  resolveDestination,
  resolveDirective,
  targetDestination,
  uiActionAllowed,
  type AssistantViewer,
} from "./assistantPolicy";
import type { ActionCard, UIDirective } from "./assistantTypes";

// The client-side second check on everything the App Assistant asks the web
// app to do (ADR-0080): an allowlist per viewer.

const GM: AssistantViewer = {};
const ADMIN: AssistantViewer = { isPlatformAdmin: true };

function guest(rights: GuestRight[], opts: { hasCharacter?: boolean; admin?: boolean } = {}): AssistantViewer {
  return {
    isPlatformAdmin: opts.admin,
    guest: { rights, hasCharacter: opts.hasCharacter ?? false, campaignId: "c-guest" },
  };
}

// A guest shared the wiki and the Planning chat, nothing else.
const GUEST = guest([GuestRight.WIKI_READ, GuestRight.PLANNING_USE]);

function card(kind: string, params: Record<string, string> = {}): ActionCard {
  return { id: `card-${kind}`, kind, title: "T", description: "D", confirmLabel: "Go", params, destructive: false };
}

function directive(over: Partial<UIDirective>): UIDirective {
  return {
    kind: "",
    screen: "",
    view: "",
    campaignId: "",
    targetId: "",
    title: "",
    description: "",
    uiAction: "",
    ...over,
  };
}

// Valid params for every card kind, so a refusal is about WHO, not about WHAT.
const VALID_PARAMS: Record<string, Record<string, string>> = {
  start_session: { campaign_id: "c1", campaign_name: "Sunless", voice_channel_id: "v1", voice_channel_name: "Table" },
  stop_session: { campaign_id: "c1", campaign_name: "Sunless" },
  switch_campaign: { campaign_id: "c2", campaign_name: "Other" },
  navigate: { screen: "campaign", view: "knowledge" },
  open_ui: { ui_action: "command_palette" },
  run_table_action: { line: "/roll 2d6" },
};

describe("card kinds", () => {
  it("names exactly the six kinds the server sends", () => {
    expect([...CARD_KINDS].sort()).toEqual(
      ["navigate", "open_ui", "run_table_action", "start_session", "stop_session", "switch_campaign"].sort(),
    );
    expect(isCardKind("navigate")).toBe(true);
    expect(isCardKind("delete_campaign")).toBe(false);
    expect(isCardKind("")).toBe(false);
  });

  it("offers the GM every kind", () => {
    for (const kind of CARD_KINDS) {
      expect(cardAllowed(card(kind, VALID_PARAMS[kind]), GM, "c1"), kind).toBe(true);
    }
  });

  it("never offers a Campaign Guest a GM-only card, even with valid params", () => {
    expect([...GM_ONLY_CARD_KINDS].sort()).toEqual(
      ["run_table_action", "start_session", "stop_session", "switch_campaign"].sort(),
    );
    for (const kind of GM_ONLY_CARD_KINDS) {
      expect(cardAllowed(card(kind, VALID_PARAMS[kind]), GUEST, "c-guest"), kind).toBe(false);
    }
    // Not even a guest who is also a Platform Admin.
    const adminGuest = guest([GuestRight.WIKI_READ], { admin: true });
    for (const kind of GM_ONLY_CARD_KINDS) {
      expect(cardAllowed(card(kind, VALID_PARAMS[kind]), adminGuest, "c-guest"), kind).toBe(false);
    }
  });

  it("offers a guest navigate / open_ui only within their share", () => {
    expect(cardAllowed(card("navigate", { screen: "campaign", view: "knowledge" }), GUEST, "c-guest")).toBe(true);
    expect(cardAllowed(card("navigate", { screen: "campaign", view: "cast" }), GUEST, "c-guest")).toBe(false);
    expect(cardAllowed(card("navigate", { screen: "setup" }), GUEST, "c-guest")).toBe(false);
    expect(cardAllowed(card("open_ui", { ui_action: "appearance" }), GUEST)).toBe(true);
    expect(cardAllowed(card("open_ui", { ui_action: "new_npc" }), GUEST)).toBe(false);
    expect(cardAllowed(card("open_ui", { ui_action: "new_campaign" }), GUEST)).toBe(false);
  });

  it("refuses an unknown kind", () => {
    expect(cardAllowed(card("delete_campaign", { campaign_id: "c1" }), GM)).toBe(false);
    expect(cardAllowed(card("", {}), GM)).toBe(false);
  });

  it("validates each kind's params", () => {
    // navigate: the same destination rules as a directive.
    expect(cardAllowed(card("navigate", { screen: "setup" }), GM)).toBe(true);
    expect(cardAllowed(card("navigate", { screen: "billing" }), GM)).toBe(false);
    expect(cardAllowed(card("navigate", {}), GM)).toBe(false);
    expect(cardAllowed(card("navigate", { screen: "campaign", view: "cast", campaign_id: "c/../x" }), GM)).toBe(false);
    // open_ui
    expect(cardAllowed(card("open_ui", { ui_action: "new_npc" }), GM)).toBe(true);
    expect(cardAllowed(card("open_ui", { ui_action: "rm_rf" }), GM)).toBe(false);
    expect(cardAllowed(card("open_ui", {}), GM)).toBe(false);
    // switch_campaign needs a well-formed id.
    expect(cardAllowed(card("switch_campaign", {}), GM)).toBe(false);
    expect(cardAllowed(card("switch_campaign", { campaign_id: "has space" }), GM)).toBe(false);
    expect(cardAllowed(card("switch_campaign", { campaign_id: "x".repeat(65) }), GM)).toBe(false);
    // start/stop: the id is optional (the current campaign), but never malformed.
    expect(cardAllowed(card("start_session", {}), GM)).toBe(true);
    expect(cardAllowed(card("stop_session", {}), GM)).toBe(true);
    expect(cardAllowed(card("start_session", { campaign_id: "<script>" }), GM)).toBe(false);
    expect(cardAllowed(card("stop_session", { campaign_id: "a/b" }), GM)).toBe(false);
    // run_table_action: a slash command line, bounded.
    expect(cardAllowed(card("run_table_action", { line: "  /say hello" }), GM)).toBe(true);
    expect(cardAllowed(card("run_table_action", { line: "roll 2d6" }), GM)).toBe(false);
    expect(cardAllowed(card("run_table_action", {}), GM)).toBe(false);
    expect(cardAllowed(card("run_table_action", { line: "/" + "x".repeat(500) }), GM)).toBe(false);
    expect(cardAllowed(card("run_table_action", { line: "/roll 2d6\n/end" }), GM)).toBe(false);
    expect(cardAllowed(card("run_table_action", { line: "/roll 2d6\r" }), GM)).toBe(false);
  });
});

describe("UI actions", () => {
  it("lets the GM open every known UI", () => {
    for (const action of UI_ACTIONS) expect(uiActionAllowed(action, GM), action).toBe(true);
  });

  it("never lets a guest open New campaign or New NPC", () => {
    expect(uiActionAllowed("command_palette", GUEST)).toBe(true);
    expect(uiActionAllowed("appearance", GUEST)).toBe(true);
    expect(uiActionAllowed("new_campaign", GUEST)).toBe(false);
    expect(uiActionAllowed("new_npc", GUEST)).toBe(false);
  });

  it("refuses an unknown UI action", () => {
    expect(uiActionAllowed("delete_everything", GM)).toBe(false);
    expect(uiActionAllowed("", GM)).toBe(false);
  });
});

describe("resolveDestination — GM", () => {
  it("resolves a Campaign view, defaulting to the first one offered", () => {
    expect(resolveDestination({ screen: "campaign", view: "cast" }, GM)).toEqual({ screen: "campaign", view: "cast" });
    expect(resolveDestination({ screen: "campaign" }, GM)).toEqual({ screen: "campaign", view: "overview" });
    expect(resolveDestination({ screen: "campaign", view: "" }, GM)).toEqual({ screen: "campaign", view: "overview" });
  });

  it("maps the model's \"setup\" onto the configuration screen", () => {
    expect(resolveDestination({ screen: "setup" }, GM)).toEqual({ screen: "configuration" });
    expect(resolveDestination({ screen: "configuration" }, GM)).toEqual({ screen: "configuration" });
  });

  it("resolves the tenant screens", () => {
    expect(resolveDestination({ screen: "campaigns" }, GM)).toEqual({ screen: "campaigns" });
    expect(resolveDestination({ screen: "session" }, GM)).toEqual({ screen: "session" });
  });

  it("offers Admin to a Platform Admin only", () => {
    expect(resolveDestination({ screen: "admin" }, GM)).toBeNull();
    expect(resolveDestination({ screen: "admin" }, ADMIN)).toEqual({ screen: "admin" });
  });

  it("carries another campaign's id (a GM's switch), but not the current one", () => {
    expect(resolveDestination({ screen: "campaign", view: "cast", campaignId: "c2" }, GM, "c1")).toEqual({
      screen: "campaign",
      view: "cast",
      campaignId: "c2",
    });
    expect(resolveDestination({ screen: "session", campaignId: "c2" }, GM, "c1")).toEqual({
      screen: "session",
      campaignId: "c2",
    });
    expect(resolveDestination({ screen: "campaign", view: "cast", campaignId: "c1" }, GM, "c1")).toEqual({
      screen: "campaign",
      view: "cast",
    });
  });

  it("refuses unknown screens, unknown views and malformed campaign ids", () => {
    expect(resolveDestination({ screen: "billing" }, GM)).toBeNull();
    expect(resolveDestination({ screen: "" }, GM)).toBeNull();
    expect(resolveDestination({ screen: "https://evil.example" }, GM)).toBeNull();
    expect(resolveDestination({ screen: "campaign", view: "secrets" }, GM)).toBeNull();
    // A GM never has a "character" view: that is a guest's own Character.
    expect(resolveDestination({ screen: "campaign", view: "character" }, GM)).toBeNull();
    for (const bad of ["../c1", "c1/cast", "c 1", "c1?x=1", "", "x".repeat(65)]) {
      if (bad === "") continue; // empty means "this campaign"
      expect(resolveDestination({ screen: "campaign", view: "cast", campaignId: bad }, GM, "c1"), bad).toBeNull();
    }
  });
});

describe("resolveDestination — Campaign Guest", () => {
  it("offers only the views their Guest Rights open", () => {
    expect(resolveDestination({ screen: "campaign", view: "knowledge" }, GUEST)).toEqual({
      screen: "campaign",
      view: "knowledge",
    });
    expect(resolveDestination({ screen: "campaign", view: "planning" }, GUEST)).toEqual({
      screen: "campaign",
      view: "planning",
    });
    for (const view of ["overview", "cast", "scenes", "maps", "players", "proposals", "sharing", "settings", "character"]) {
      expect(resolveDestination({ screen: "campaign", view }, GUEST), view).toBeNull();
    }
    // No view asked for: the first one shared.
    expect(resolveDestination({ screen: "campaign" }, GUEST)).toEqual({ screen: "campaign", view: "knowledge" });
  });

  it("offers their own Character view only when they have one", () => {
    expect(resolveDestination({ screen: "campaign", view: "character" }, guest([], { hasCharacter: true }))).toEqual({
      screen: "campaign",
      view: "character",
    });
  });

  it("goes nowhere in a Campaign nothing is shared from", () => {
    expect(resolveDestination({ screen: "campaign" }, guest([]))).toBeNull();
  });

  it("never navigates to another campaign", () => {
    expect(resolveDestination({ screen: "campaign", view: "knowledge", campaignId: "c-other" }, GUEST, "c-guest")).toBeNull();
    expect(resolveDestination({ screen: "campaign", view: "knowledge", campaignId: "c-other" }, GUEST)).toBeNull();
    // Their own campaign is fine, and is not a switch.
    expect(resolveDestination({ screen: "campaign", view: "knowledge", campaignId: "c-guest" }, GUEST, "c-guest")).toEqual({
      screen: "campaign",
      view: "knowledge",
    });
    expect(resolveDestination({ screen: "campaign", view: "knowledge", campaignId: "c-guest" }, GUEST, "c-x")).toEqual({
      screen: "campaign",
      view: "knowledge",
    });
  });

  it("never reaches Setup or Campaigns (the user's own Workspace)", () => {
    expect(resolveDestination({ screen: "setup" }, GUEST)).toBeNull();
    expect(resolveDestination({ screen: "configuration" }, GUEST)).toBeNull();
    expect(resolveDestination({ screen: "campaigns" }, GUEST)).toBeNull();
    expect(resolveDestination({ screen: "admin" }, GUEST)).toBeNull();
  });

  it("reaches the session archive only with a transcript or highlight right", () => {
    expect(resolveDestination({ screen: "session" }, GUEST)).toBeNull();
    expect(resolveDestination({ screen: "session" }, guest([GuestRight.TRANSCRIPTS_READ]))).toEqual({ screen: "session" });
    expect(resolveDestination({ screen: "session" }, guest([GuestRight.HIGHLIGHTS_READ]))).toEqual({ screen: "session" });
  });

  it("keeps Admin for a guest who is a Platform Admin", () => {
    expect(resolveDestination({ screen: "admin" }, guest([], { admin: true }))).toEqual({ screen: "admin" });
  });
});

describe("targetDestination / resolveDirective — highlight", () => {
  it("resolves a target to the screen or view that renders it", () => {
    expect(targetDestination("cast.new-npc", GM)).toEqual({ screen: "campaign", view: "cast" });
    expect(targetDestination("wiki.search", GM)).toEqual({ screen: "campaign", view: "knowledge" });
    expect(targetDestination("setup.spend", GM)).toEqual({ screen: "configuration" });
    expect(targetDestination("session.start", GM)).toEqual({ screen: "session" });
    // Chrome is on every screen: nowhere to go.
    expect(targetDestination("topbar.search", GM)).toBeNull();
    expect(targetDestination("nav.cast", GM)).toBeNull();
  });

  it("refuses a target on a view the guest is not offered", () => {
    expect(targetDestination("cast.new-npc", GUEST)).toBeUndefined();
    expect(targetDestination("setup.discord", GUEST)).toBeUndefined();
    expect(targetDestination("campaigns.new", GUEST)).toBeUndefined();
    expect(targetDestination("wiki.search", GUEST)).toEqual({ screen: "campaign", view: "knowledge" });
  });

  it("refuses a sidebar item that is not drawn for the viewer", () => {
    expect(targetDestination("nav.admin", GM)).toBeUndefined();
    expect(targetDestination("nav.admin", ADMIN)).toBeNull();
    expect(targetDestination("nav.cast", GUEST)).toBeUndefined();
    expect(targetDestination("nav.configuration", GUEST)).toBeUndefined();
    expect(targetDestination("nav.campaigns", GUEST)).toBeUndefined();
    expect(targetDestination("nav.knowledge", GUEST)).toBeNull();
    expect(targetDestination("nav.planning", GUEST)).toBeNull();
    expect(targetDestination("nav.character", GM)).toBeUndefined();
    expect(targetDestination("nav.character", guest([], { hasCharacter: true }))).toBeNull();
  });

  it("refuses a target the viewer's capabilities never draw (TARGET_NEEDS)", () => {
    // Live session controls are the GM's, even for a guest who may open the
    // Session archive.
    const archive = guest([GuestRight.TRANSCRIPTS_READ]);
    for (const id of [
      "session.channel-select",
      "session.start",
      "session.stop",
      "session.voice-controls",
      "session.action-bar",
      "session.voice-desk",
    ] as const) {
      expect(targetDestination(id, archive), id).toBeUndefined();
      expect(targetDestination(id, GM), id).toEqual({ screen: "session" });
    }
    expect(targetDestination("session.transcript", archive)).toEqual({ screen: "session" });
    expect(targetDestination("session.highlights", archive)).toBeUndefined();
    expect(targetDestination("session.highlights", guest([GuestRight.HIGHLIGHTS_READ]))).toEqual({ screen: "session" });
    // Wiki: reading lets a guest search, only editing shows New entry.
    expect(targetDestination("wiki.search", GUEST)).toEqual({ screen: "campaign", view: "knowledge" });
    expect(targetDestination("wiki.new-entry", GUEST)).toBeUndefined();
    expect(targetDestination("wiki.new-entry", guest([GuestRight.WIKI_READ, GuestRight.WIKI_EDIT]))).toEqual({
      screen: "campaign",
      view: "knowledge",
    });
    // Maps: a guest who may even edit pins never gets New map.
    expect(targetDestination("maps.new", guest([GuestRight.MAPS_READ, GuestRight.MAPS_EDIT]))).toBeUndefined();
    expect(targetDestination("maps.new", GM)).toEqual({ screen: "campaign", view: "maps" });
    // Planning: needs the planning right.
    expect(targetDestination("planning.composer", GUEST)).toEqual({ screen: "campaign", view: "planning" });
    expect(targetDestination("planning.call", guest([GuestRight.WIKI_READ]))).toBeUndefined();
    // Planning Calls are the GM's (ADR-0074): the planning right is not enough.
    expect(targetDestination("planning.call", guest([GuestRight.PLANNING_USE]))).toBeUndefined();
    expect(targetDestination("planning.call", GM)).toEqual({ screen: "campaign", view: "planning" });
  });

  it("validates a highlight directive and bounds its copy", () => {
    const d = directive({
      kind: "highlight",
      targetId: "cast.new-npc",
      title: "t".repeat(200),
      description: "d".repeat(1000),
    });
    const r = resolveDirective(d, GM);
    expect(r).toEqual({
      kind: "highlight",
      targetId: "cast.new-npc",
      destination: { screen: "campaign", view: "cast" },
      title: "t".repeat(120),
      description: "d".repeat(600),
    });
    expect(resolveDirective(d, GUEST)).toBeNull();
    expect(resolveDirective(directive({ kind: "highlight", targetId: "topbar.search" }), GUEST)).toMatchObject({
      kind: "highlight",
      destination: null,
    });
  });

  it("refuses a target id that is not in the catalog (never a selector)", () => {
    for (const id of ["", "button", "#app", '[data-guide-target="x"]', "cast", "constructor", "__proto__", "nav.secret"]) {
      expect(resolveDirective(directive({ kind: "highlight", targetId: id }), GM), id).toBeNull();
    }
  });
});

describe("resolveDirective — navigate / open_ui / unknown", () => {
  it("navigates the GM anywhere they are offered", () => {
    expect(resolveDirective(directive({ kind: "navigate", screen: "setup" }), GM)).toEqual({
      kind: "navigate",
      destination: { screen: "configuration" },
    });
    expect(resolveDirective(directive({ kind: "navigate", screen: "campaign", view: "cast", campaignId: "c2" }), GM, "c1")).toEqual({
      kind: "navigate",
      destination: { screen: "campaign", view: "cast", campaignId: "c2" },
    });
  });

  it("refuses a guest's navigate outside their share", () => {
    expect(resolveDirective(directive({ kind: "navigate", screen: "setup" }), GUEST)).toBeNull();
    expect(resolveDirective(directive({ kind: "navigate", screen: "campaigns" }), GUEST)).toBeNull();
    expect(resolveDirective(directive({ kind: "navigate", screen: "campaign", view: "sharing" }), GUEST)).toBeNull();
    expect(
      resolveDirective(directive({ kind: "navigate", screen: "campaign", view: "knowledge", campaignId: "c-other" }), GUEST, "c-guest"),
    ).toBeNull();
    expect(resolveDirective(directive({ kind: "navigate", screen: "campaign", view: "knowledge" }), GUEST)).toEqual({
      kind: "navigate",
      destination: { screen: "campaign", view: "knowledge" },
    });
  });

  it("refuses a navigate to an unknown screen or view", () => {
    expect(resolveDirective(directive({ kind: "navigate", screen: "javascript:alert(1)" }), GM)).toBeNull();
    expect(resolveDirective(directive({ kind: "navigate", screen: "campaign", view: "../admin" }), GM)).toBeNull();
  });

  it("opens UI by the same rules as the cards", () => {
    expect(resolveDirective(directive({ kind: "open_ui", uiAction: "new_npc" }), GM)).toEqual({ kind: "open_ui", action: "new_npc" });
    expect(resolveDirective(directive({ kind: "open_ui", uiAction: "new_npc" }), GUEST)).toBeNull();
    expect(resolveDirective(directive({ kind: "open_ui", uiAction: "new_campaign" }), GUEST)).toBeNull();
    expect(resolveDirective(directive({ kind: "open_ui", uiAction: "command_palette" }), GUEST)).toEqual({
      kind: "open_ui",
      action: "command_palette",
    });
    expect(resolveDirective(directive({ kind: "open_ui", uiAction: "devtools" }), GM)).toBeNull();
  });

  it("refuses an unknown directive kind", () => {
    expect(resolveDirective(directive({ kind: "eval", screen: "setup" }), GM)).toBeNull();
    expect(resolveDirective(directive({ kind: "" }), GM)).toBeNull();
  });
});

import { afterEach, describe, it, expect, vi } from "vitest";

import { isCampaignView } from "@/screens/campaign/views";
import {
  GUIDE_TARGETS,
  GUIDE_TARGET_IDS,
  findGuideElement,
  guideLocation,
  guideTarget,
  isGuideTargetId,
  type GuideTargetId,
} from "./guideTargets";

// The UI Guide Target catalog (ADR-0080) is a contract with the server's
// internal/appassist catalog: the ids are pinned here exactly.
const EXPECTED_IDS = [
  "nav.overview",
  "nav.cast",
  "nav.scenes",
  "nav.knowledge",
  "nav.maps",
  "nav.players",
  "nav.proposals",
  "nav.planning",
  "nav.sharing",
  "nav.settings",
  "nav.character",
  "nav.session",
  "nav.campaigns",
  "nav.configuration",
  "nav.admin",
  "topbar.search",
  "topbar.campaign-switcher",
  "topbar.sidebar-toggle",
  "sidebar.user-menu",
  "session.channel-select",
  "session.start",
  "session.stop",
  "session.voice-controls",
  "session.action-bar",
  "session.voice-desk",
  "session.transcript",
  "session.highlights",
  "cast.new-npc",
  "cast.butler",
  "scenes.new",
  "wiki.new-entry",
  "wiki.search",
  "maps.new",
  "players.add",
  "planning.composer",
  "planning.call",
  "campaigns.new",
  "campaigns.import",
  "setup.discord",
  "setup.providers",
  "setup.models",
  "setup.spend",
];

afterEach(() => {
  document.body.innerHTML = "";
  vi.restoreAllMocks();
});

describe("the guide target catalog", () => {
  it("has all 42 ids, each once", () => {
    expect(GUIDE_TARGET_IDS).toHaveLength(42);
    expect(new Set(GUIDE_TARGET_IDS).size).toBe(42);
    expect([...GUIDE_TARGET_IDS].sort()).toEqual([...EXPECTED_IDS].sort());
  });

  it("uses ids that are safe inside an attribute selector", () => {
    for (const id of GUIDE_TARGET_IDS) expect(id).toMatch(/^[a-z]+\.[a-z-]+$/);
  });

  it("knows its own ids and nothing else", () => {
    for (const id of EXPECTED_IDS) expect(isGuideTargetId(id), id).toBe(true);
    for (const id of ["", "nav", "nav.", "toString", "constructor", "__proto__", "hasOwnProperty", "#app", "NAV.CAST"]) {
      expect(isGuideTargetId(id), id).toBe(false);
    }
    for (const v of [undefined, null, 42, {}, ["nav.cast"]]) expect(isGuideTargetId(v)).toBe(false);
  });

  it("puts each target where it is rendered", () => {
    for (const id of GUIDE_TARGET_IDS) {
      const where = guideLocation(id);
      if (id.startsWith("nav.") || id.startsWith("topbar.") || id.startsWith("sidebar.")) {
        expect(where, id).toEqual({ kind: "chrome" });
      } else if (id.startsWith("session.")) {
        expect(where, id).toEqual({ kind: "screen", screen: "session" });
      } else if (id.startsWith("campaigns.")) {
        expect(where, id).toEqual({ kind: "screen", screen: "campaigns" });
      } else if (id.startsWith("setup.")) {
        expect(where, id).toEqual({ kind: "screen", screen: "configuration" });
      } else {
        expect(where.kind, id).toBe("campaign");
        if (where.kind === "campaign") expect(isCampaignView(where.view), id).toBe(true);
      }
    }
    expect(guideLocation("wiki.search")).toEqual({ kind: "campaign", view: "knowledge" });
    expect(guideLocation("cast.butler")).toEqual({ kind: "campaign", view: "cast" });
    expect(guideLocation("planning.call")).toEqual({ kind: "campaign", view: "planning" });
  });

  it("spreads as the data attribute", () => {
    expect(guideTarget("cast.new-npc")).toEqual({ "data-guide-target": "cast.new-npc" });
  });
});

// Every screen-owned target is actually carried by some element in the app's
// source — a catalog id nothing renders would spotlight nothing. (Chrome ids
// are the shell's; they are left to the shell's own tests.)
describe("every screen target is placed in the app", () => {
  const sources = import.meta.glob<string>(["/src/**/*.tsx", "!/src/**/*.test.tsx", "!/src/components/assistant/**"], {
    query: "?raw",
    import: "default",
    eager: true,
  });
  const carriers = Object.values(sources).filter((s) => s.includes("data-guide-target") || s.includes("guideTarget("));

  const screenIds = GUIDE_TARGET_IDS.filter((id) => GUIDE_TARGETS[id].kind !== "chrome");
  it.each(screenIds)("%s", (id) => {
    expect(carriers.some((s) => s.includes(`"${id}"`))).toBe(true);
  });
});

describe("findGuideElement", () => {
  function mount(html: string) {
    document.body.innerHTML = html;
  }
  function sized(el: Element, width: number, height: number) {
    vi.spyOn(el, "getBoundingClientRect").mockReturnValue({
      width,
      height,
      x: 0,
      y: 0,
      top: 0,
      left: 0,
      right: width,
      bottom: height,
      toJSON: () => ({}),
    } as DOMRect);
  }

  it("finds nothing when nothing carries the id", () => {
    mount(`<button data-guide-target="cast.butler">Butler</button>`);
    expect(findGuideElement("cast.new-npc")).toBeNull();
  });

  it("finds the element carrying the id", () => {
    mount(`<div><button id="b" data-guide-target="cast.new-npc">Add NPC</button></div>`);
    expect(findGuideElement("cast.new-npc")?.id).toBe("b");
  });

  it("falls back to the first copy when none is laid out (jsdom)", () => {
    mount(`<button id="phone" data-guide-target="session.action-bar"></button><div id="desk" data-guide-target="session.action-bar"></div>`);
    expect(findGuideElement("session.action-bar")?.id).toBe("phone");
  });

  it("prefers the copy that takes up space", () => {
    mount(`<div id="phone" data-guide-target="session.action-bar"></div><div id="desk" data-guide-target="session.action-bar"></div>`);
    sized(document.getElementById("phone")!, 0, 0);
    sized(document.getElementById("desk")!, 300, 40);
    expect(findGuideElement("session.action-bar")?.id).toBe("desk");
  });

  it("searches only inside the given root", () => {
    mount(
      `<section id="a"><button id="out" data-guide-target="scenes.new"></button></section>` +
        `<section id="b"><button id="in" data-guide-target="scenes.new"></button></section>`,
    );
    expect(findGuideElement("scenes.new", document.getElementById("b")!)?.id).toBe("in");
    expect(findGuideElement("maps.new" as GuideTargetId, document.getElementById("b")!)).toBeNull();
  });
});

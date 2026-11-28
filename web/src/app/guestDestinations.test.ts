import { describe, it, expect } from "vitest";

import { GuestRight as R } from "@gen/glyphoxa/management/v1/management_pb";
import { GM_CAPABILITIES, capabilitiesFor } from "./capabilities";
import {
  CAMPAIGN_DESTINATIONS,
  MY_CHARACTER_DESTINATION,
  SCREEN_DESTINATIONS,
  campaignDestinationsFor,
  campaignLede,
  landingFor,
  screenDestination,
  screenDestinationsFor,
} from "./destinations";
import { OWN_WORKSPACE_SLUG, guestWorkspaceSlug, slugGuestCampaign, workspaceSlug } from "./workspace";

// What a Campaign Guest is OFFERED (ADR-0065). The sidebar, the palette, the
// route guard and the not-found page all read these two filters, so pinning
// them per Guest Right pins every one of those surfaces at once.

const viewer = (...rights: R[]) => ({ guest: { rights, hasCharacter: false } });
// The same guest once the GM has bound a Character to their Discord account.
const player = (...rights: R[]) => ({ guest: { rights, hasCharacter: true } });
const views = (...rights: R[]) => campaignDestinationsFor(viewer(...rights)).map((d) => d.view);
const screens = (...rights: R[]) => screenDestinationsFor(viewer(...rights)).map((d) => d.screen);

describe("capabilities", () => {
  it("lets the GM do everything — and anyone outside the AuthGate is treated as the GM", () => {
    expect(capabilitiesFor(undefined)).toBe(GM_CAPABILITIES);
    // …except be a guest, or need "My character": the GM edits their own
    // Character in Players (ADR-0066).
    const notTheGms = new Set(["guest", "myCharacter"]);
    expect(Object.entries(GM_CAPABILITIES).filter(([k]) => !notTheGms.has(k)).every(([, v]) => v)).toBe(true);
    expect(GM_CAPABILITIES.guest).toBe(false);
    expect(GM_CAPABILITIES.myCharacter).toBe(false);
  });

  it("gives a guest exactly their rights, and never what no right covers", () => {
    expect(capabilitiesFor({ rights: [R.WIKI_READ, R.MAPS_READ, R.MAPS_EDIT], hasCharacter: false })).toEqual({
      guest: true,
      manage: false,
      wikiRead: true,
      wikiSecrets: false,
      wikiEdit: false,
      mapsRead: true,
      mapsEdit: true,
      transcriptsRead: false,
      highlightsRead: false,
      planningUse: false,
      myCharacter: false,
    });
    // Even a guest with every right is not the GM.
    const everything = capabilitiesFor({
      rights: Object.values(R).filter((v): v is R => typeof v === "number"),
      hasCharacter: false,
    });
    expect(everything.manage).toBe(false);
    expect(everything.guest).toBe(true);
  });
});

describe("a guest's destinations, right by right", () => {
  it.each([
    ["wiki.read", [R.WIKI_READ], ["knowledge"], []],
    ["wiki.secrets alone (nothing to open)", [R.WIKI_SECRETS], [], []],
    ["wiki.edit (normalized)", [R.WIKI_READ, R.WIKI_SECRETS, R.WIKI_EDIT], ["knowledge"], []],
    ["maps.read", [R.MAPS_READ], ["maps"], []],
    ["maps.edit (normalized)", [R.MAPS_READ, R.MAPS_EDIT], ["maps"], []],
    ["transcripts.read", [R.TRANSCRIPTS_READ], [], ["session"]],
    ["highlights.read", [R.HIGHLIGHTS_READ], [], ["session"]],
    ["planning.use (normalized)", [R.WIKI_READ, R.WIKI_SECRETS, R.PLANNING_USE], ["knowledge", "planning"], []],
  ] as const)("%s", (_name, rights, wantViews, wantScreens) => {
    expect(views(...rights)).toEqual(wantViews);
    expect(screens(...rights)).toEqual(wantScreens);
  });

  it("offers nothing to a guest with no rights", () => {
    expect(views()).toEqual([]);
    expect(screens()).toEqual([]);
    expect(landingFor(viewer())).toBeNull();
  });

  it("never offers a guest the GM's views or screens, whatever they hold", () => {
    const all = Object.values(R).filter((v): v is R => typeof v === "number");
    expect(views(...all)).toEqual(["knowledge", "maps", "planning"]);
    expect(screens(...all)).toEqual(["session"]);
    expect(screenDestination("configuration", viewer(...all))).toBeUndefined();
    expect(screenDestination("campaigns", viewer(...all))).toBeUndefined();
    expect(screenDestination("admin", viewer(...all))).toBeUndefined();
  });

  // Admin is about the deployment, not a Workspace: an admin whose session is a
  // guest one (they signed in through a campaign link) must still reach it.
  it("keeps Admin for a Platform Admin who is acting as a guest — and only Admin", () => {
    const all = Object.values(R).filter((v): v is R => typeof v === "number");
    const admin = (...rights: R[]) => ({ isPlatformAdmin: true, guest: { rights, hasCharacter: false } });
    expect(screenDestinationsFor(admin(...all)).map((d) => d.screen)).toEqual(["session", "admin"]);
    expect(screenDestinationsFor(admin()).map((d) => d.screen)).toEqual(["admin"]);
    expect(screenDestination("admin", admin())?.label).toBe("shell.navAdmin");
    expect(screenDestination("configuration", admin(...all))).toBeUndefined();
    expect(screenDestination("campaigns", admin(...all))).toBeUndefined();
    // Admin is not part of the Campaign, so it is never where a guest Campaign opens.
    expect(landingFor(admin())).toBeNull();
    expect(landingFor(admin(R.HIGHLIGHTS_READ))).toEqual({ screen: "session" });
  });

  it("words a view's lede for whoever reads it: the GM's own, or a guest's", () => {
    expect(campaignLede("knowledge", false)).toBe("campaign.ledeWiki");
    expect(campaignLede("knowledge", true)).toBe("access.ledeWikiGuest");
    expect(campaignLede("maps", true)).toBe("access.ledeMapsGuest");
    expect(campaignLede("planning", true)).toBe("access.ledePlanningGuest");
    // Every view a guest can be offered has a guest wording.
    for (const d of CAMPAIGN_DESTINATIONS) {
      if (d.guestNeeds) expect(d.guestLede, d.view).toBeDefined();
    }
    // A view no guest reaches keeps the one it has.
    expect(campaignLede("cast", true)).toBe("campaign.ledeCast");
  });

  it("calls a guest's Session screen what it is: past sessions", () => {
    expect(screenDestination("session", viewer(R.TRANSCRIPTS_READ))?.label).toBe("access.navSessions");
    expect(screenDestination("session", undefined)?.label).toBe("shell.navSession");
  });

  it("leaves the GM every destination", () => {
    expect(campaignDestinationsFor(undefined)).toBe(CAMPAIGN_DESTINATIONS);
    expect(campaignDestinationsFor({ isPlatformAdmin: false })).toBe(CAMPAIGN_DESTINATIONS);
    expect(screenDestinationsFor({ isPlatformAdmin: true })).toEqual(SCREEN_DESTINATIONS);
  });

  it("lands a guest on the first thing shared with them", () => {
    expect(landingFor(viewer(R.MAPS_READ, R.WIKI_READ))).toEqual({ screen: "campaign", view: "knowledge" });
    expect(landingFor(viewer(R.MAPS_READ))).toEqual({ screen: "campaign", view: "maps" });
    expect(landingFor(viewer(R.HIGHLIGHTS_READ))).toEqual({ screen: "session" });
    expect(landingFor(undefined)).toEqual({ screen: "campaign", view: "overview" });
  });
});

// ADR-0066: a guest the GM has bound a Character to is offered "My character".
// It follows from the binding, not from a Guest Right, and it is offered LAST.
describe("a guest's own Character", () => {
  const all = Object.values(R).filter((v): v is R => typeof v === "number");

  it("is offered only to a guest who has one — whatever rights they hold", () => {
    expect(capabilitiesFor({ rights: [], hasCharacter: true }).myCharacter).toBe(true);
    expect(capabilitiesFor({ rights: all, hasCharacter: false }).myCharacter).toBe(false);
    expect(campaignDestinationsFor(player()).map((d) => d.view)).toEqual(["character"]);
    expect(views(...all)).not.toContain("character");
    // It opens nothing else: no screen, no other view.
    expect(screenDestinationsFor(player()).map((d) => d.screen)).toEqual([]);
  });

  it("comes last, after everything that is shared", () => {
    expect(campaignDestinationsFor(player(...all)).map((d) => d.view)).toEqual([
      "knowledge",
      "maps",
      "planning",
      "character",
    ]);
    expect(campaignDestinationsFor(player(R.WIKI_READ)).at(-1)).toBe(MY_CHARACTER_DESTINATION);
  });

  it("is where a guest with nothing else lands, and never displaces a shared view", () => {
    expect(landingFor(player())).toEqual({ screen: "campaign", view: "character" });
    expect(landingFor(player(R.WIKI_READ))).toEqual({ screen: "campaign", view: "knowledge" });
    expect(landingFor(player(R.MAPS_READ))).toEqual({ screen: "campaign", view: "maps" });
  });

  it("leaves every landing that existed before it where it was", () => {
    expect(landingFor(viewer(R.MAPS_READ, R.WIKI_READ))).toEqual({ screen: "campaign", view: "knowledge" });
    // A guest shared only the highlights still lands on the past sessions.
    expect(landingFor(viewer(R.HIGHLIGHTS_READ))).toEqual({ screen: "session" });
    // Nothing shared and no Character: still "nothing is shared with you yet".
    expect(landingFor(viewer())).toBeNull();
    expect(landingFor(undefined)).toEqual({ screen: "campaign", view: "overview" });
  });

  it("is not one of the GM's destinations: their list is the same array as ever", () => {
    expect(CAMPAIGN_DESTINATIONS.map((d) => d.view)).not.toContain("character");
    expect(campaignDestinationsFor(undefined)).toBe(CAMPAIGN_DESTINATIONS);
    expect(campaignDestinationsFor({ isPlatformAdmin: true })).toBe(CAMPAIGN_DESTINATIONS);
    // It reads the same to whoever opens it, and has a name of its own.
    expect(campaignLede("character", true)).toBe("character.lede");
    expect(campaignLede("character", false)).toBe("character.lede");
  });
});

describe("workspace slugs", () => {
  it("names the own Workspace `default` and a guest Campaign by its id", () => {
    expect(workspaceSlug({})).toBe(OWN_WORKSPACE_SLUG);
    expect(workspaceSlug(undefined)).toBe("default");
    expect(workspaceSlug({ guest: { campaignId: "c9" } })).toBe("guest-c9");
  });

  it("reads every slug that is not a guest slug as the own Workspace", () => {
    expect(slugGuestCampaign(guestWorkspaceSlug("c9"))).toBe("c9");
    expect(slugGuestCampaign("default")).toBeNull();
    // Old bookmarks carry whatever slug the Tenant had.
    expect(slugGuestCampaign("acme")).toBeNull();
    expect(slugGuestCampaign("guest-")).toBeNull();
  });
});

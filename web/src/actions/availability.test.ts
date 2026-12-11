import { describe, expect, it, vi } from "vitest";

import { allowed, availability, invocationAvailability, type ActionEnv } from "./availability";
import { ACTIONS, actionById } from "./registry";
import { GUEST, IDLE, LIVE, LIVE_ELSEWHERE, NO_CAMPAIGN, tDe, tEn } from "./testKit";
import type { ActionId, Availability } from "./types";

const reason = (a: Availability) => (a.ok ? null : a.reason);
const of = (id: ActionId, env: ActionEnv) => availability(actionById(id), env, tEn);

const LIVE_ONLY: ActionId[] = ["say", "direct", "where", "scene", "standin", "end", "mute", "muteall"];

describe("availability", () => {
  it("a Campaign Guest gets no Table Action at all, the dice roll included", () => {
    for (const def of ACTIONS) {
      expect(allowed(def, GUEST.can), def.id).toBe(false);
      expect(reason(availability(def, GUEST, tEn)), def.id).toBe("Only the GM can do this.");
    }
  });

  it("the GM may use every one", () => {
    for (const def of ACTIONS) expect(allowed(def, IDLE.can), def.id).toBe(true);
  });

  it("idle: the live-only actions say what they need; the rest run", () => {
    for (const id of LIVE_ONLY) expect(reason(of(id, IDLE)), id).toBe("Needs a live session.");
    for (const id of ["roll", "use", "start", "recap", "search"] as const) expect(of(id, IDLE), id).toEqual({ ok: true });
  });

  it("live here: everything runs except starting a second session", () => {
    for (const id of LIVE_ONLY) expect(of(id, LIVE), id).toEqual({ ok: true });
    for (const id of ["roll", "use", "recap", "search"] as const) expect(of(id, LIVE), id).toEqual({ ok: true });
    expect(reason(of("start", LIVE))).toBe("A session is already running.");
  });

  it("live in another campaign: says where the session is", () => {
    for (const id of LIVE_ONLY) {
      expect(reason(of(id, LIVE_ELSEWHERE)), id).toBe("The session is running in another campaign.");
    }
    expect(reason(of("start", LIVE_ELSEWHERE))).toBe("A session is already running in another campaign.");
    expect(of("roll", LIVE_ELSEWHERE)).toEqual({ ok: true });
    expect(of("recap", LIVE_ELSEWHERE)).toEqual({ ok: true });
  });

  it("no campaign yet: only the roll and the campaign switch are left", () => {
    expect(of("roll", NO_CAMPAIGN)).toEqual({ ok: true });
    expect(of("use", NO_CAMPAIGN)).toEqual({ ok: true });
    for (const id of [...LIVE_ONLY, "start", "recap", "search"] as const) {
      expect(reason(of(id, NO_CAMPAIGN)), id).toBe("Create a campaign first.");
    }
  });

  it("offers the way to the live campaign when the surface can go there", () => {
    const goToLive = vi.fn();
    const a = of("say", { ...LIVE_ELSEWHERE, goToLive });
    expect(a).toMatchObject({ ok: false, remedy: { label: "Go to that campaign" } });
    if (!a.ok) a.remedy?.run();
    expect(goToLive).toHaveBeenCalledOnce();
    // Without a way there, no remedy is promised.
    expect(of("say", LIVE_ELSEWHERE)).not.toHaveProperty("remedy");
    expect(of("start", { ...LIVE_ELSEWHERE, goToLive })).toMatchObject({ remedy: { label: "Go to that campaign" } });
  });

  it("offers Start session as the remedy of a live-only action while idle", () => {
    const startSession = vi.fn();
    const a = of("mute", { ...IDLE, startSession });
    expect(a).toMatchObject({ ok: false, remedy: { label: "Start session" } });
    if (!a.ok) a.remedy?.run();
    expect(startSession).toHaveBeenCalledOnce();
    expect(of("mute", IDLE)).not.toHaveProperty("remedy");
  });

  it("speaks German", () => {
    expect(reason(availability(actionById("say"), IDLE, tDe))).toBe("Braucht eine laufende Session.");
  });
});

describe("invocationAvailability", () => {
  const recap = actionById("recap");
  const inv = (delivery: "me" | "aloud" | "post") =>
    ({ action: "recap", sessionId: "", delivery, channelId: "" }) as const;

  it("a recap read aloud needs the live session; shown or posted it does not", () => {
    expect(reason(invocationAvailability(recap, inv("aloud"), IDLE, tEn))).toBe("Needs a live session.");
    expect(reason(invocationAvailability(recap, inv("aloud"), LIVE_ELSEWHERE, tEn))).toBe(
      "The session is running in another campaign.",
    );
    expect(invocationAvailability(recap, inv("aloud"), LIVE, tEn)).toEqual({ ok: true });
    expect(invocationAvailability(recap, inv("me"), IDLE, tEn)).toEqual({ ok: true });
    expect(invocationAvailability(recap, inv("post"), IDLE, tEn)).toEqual({ ok: true });
  });

  it("keeps the action's own refusal", () => {
    expect(reason(invocationAvailability(recap, inv("me"), NO_CAMPAIGN, tEn))).toBe("Create a campaign first.");
    expect(reason(invocationAvailability(actionById("end"), { action: "end" }, IDLE, tEn))).toBe(
      "Needs a live session.",
    );
  });
});

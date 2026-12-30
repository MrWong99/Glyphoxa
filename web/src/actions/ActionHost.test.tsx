import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";

vi.mock("sonner", () => ({
  toast: Object.assign(vi.fn(), {
    error: vi.fn(),
    success: vi.fn(),
    warning: vi.fn(),
    info: vi.fn(),
    loading: vi.fn(() => "toast-1"),
    dismiss: vi.fn(),
  }),
  Toaster: () => null,
}));

import { toast } from "sonner";
import { useQuery } from "@connectrpc/connect-query";
import { CampaignService, GuestRight } from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { useGenerateRecap } from "@/screens/session/useRecap";
import { AsGuest } from "@/test/guest";
import { ActionHost, HISTORY_MAX, useActionHost } from "./ActionHost";
import {
  BART,
  DOCKS,
  KIRA,
  SALTMARSH,
  SESSION_NEW,
  SESSION_OLD,
  THORN,
  UNDERCITY,
  VAULT,
  WHISPER,
  ZOE,
  mountHost,
  spyReporter,
  untilLive,
  untilLiveAnywhere,
  type Harness,
  type HostOpts,
} from "./hostTestKit";
import type { ActionHostApi, Invocation, Outcome, Surface } from "./types";

const reason = (r: string, code: Code = Code.FailedPrecondition) =>
  new ConnectError("SERVER ENGLISH", code, { "Glyphoxa-Error-Reason": r });

/** Runs one action to its end and returns how it ended and what was reported. */
async function run(h: Harness, inv: Invocation, surface: Surface = "bar") {
  const reporter = spyReporter();
  let outcome!: Outcome;
  await act(async () => {
    outcome = await h.host().run(inv, reporter, surface);
  });
  return { outcome, reporter };
}

/** Starts a run that will stop at a dialog; resolve it by answering the dialog. */
function start(h: Harness, inv: Invocation, surface: Surface = "bar") {
  const reporter = spyReporter();
  let promise!: Promise<Outcome>;
  act(() => {
    promise = h.host().run(inv, reporter, surface);
  });
  return { promise, reporter };
}

async function liveHost(opts: HostOpts = {}) {
  const h = mountHost({ live: true, ...opts });
  await untilLive(h);
  return h;
}

const say = (text = "Hello there"): Invocation => ({ action: "say", agentId: BART.id, name: "Bart", text });
const direct = (note: string, turns = 0): Invocation => ({
  action: "direct",
  agentId: BART.id,
  name: "Bart",
  note,
  turns,
});

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  vi.restoreAllMocks();
});

describe("ActionHost", () => {
  it("issues no RPC by being mounted, beyond the shell's own live-session read", async () => {
    const h = mountHost();
    await waitFor(() => expect(h.of("getSession")).toHaveLength(1));
    expect(h.wire).toEqual(["GetSession"]);
  });

  it("is not there for a Campaign Guest", () => {
    let seen: ActionHostApi | null | undefined;
    function Probe() {
      seen = useActionHost();
      return <p>inside</p>;
    }
    const transport = createRouterTransport(() => {});
    render(
      <Providers transport={transport} queryClient={makeQueryClient()}>
        <AsGuest rights={[GuestRight.WIKI_READ, GuestRight.MAPS_EDIT]}>
          <ActionHost>
            <Probe />
          </ActionHost>
        </AsGuest>
      </Providers>,
    );
    expect(screen.getByText("inside")).toBeInTheDocument();
    expect(seen).toBeNull();
  });

  it("is null outside a host", () => {
    let seen: ActionHostApi | null | undefined;
    function Probe() {
      seen = useActionHost();
      return null;
    }
    render(<Probe />);
    expect(seen).toBeNull();
  });
});

describe("availability is checked in code", () => {
  it("runs nothing for a live-only action while idle, and says why", async () => {
    const h = mountHost();
    await waitFor(() => expect(h.of("getSession")).toHaveLength(1));
    const { outcome, reporter } = await run(h, say());
    expect(outcome).toMatchObject({ kind: "refused", message: "Needs a live session.", remedy: { label: "Start session" } });
    expect(reporter.settle).toHaveBeenCalledExactlyOnceWith(outcome);
    expect(h.of("say")).toEqual([]);
  });

  // The host reads "is there a campaign at all" off the entry the shell keeps.
  it("with no campaign yet: dice and switching work, the rest says what it needs", async () => {
    function Shell() {
      useQuery(CampaignService.method.getActiveCampaign, {}, { retry: false });
      return null;
    }
    const h = mountHost({
      fail: { getActiveCampaign: new ConnectError("no campaign", Code.NotFound) },
      children: <Shell />,
    });
    expect(h.host().env.hasCampaign).toBe(true); // not known yet is not "none"
    await waitFor(() => expect(h.host().env.hasCampaign).toBe(false));

    expect((await run(h, { action: "roll", expression: "2d6" })).outcome).toMatchObject({ kind: "done" });
    expect(h.of("rollDice")).toEqual([{ expression: "2d6" }]);

    const needs = { kind: "refused", message: "Create a campaign first." };
    expect((await run(h, { action: "recap", sessionId: "", delivery: "me", channelId: "" })).outcome).toEqual(needs);
    expect((await run(h, { action: "search", query: "the key" })).outcome).toEqual(needs);
    expect((await run(h, { action: "start", channelId: "" })).outcome).toEqual(needs);
    // Refused here, before anything was asked of the server.
    expect(h.of("listSessions")).toEqual([]);
    expect(h.of("generateRecap")).toEqual([]);
    expect(h.of("startSession")).toEqual([]);
    // A live-only action says the same, and offers no Start it could not keep.
    const idle = (await run(h, say())).outcome;
    expect(idle).toEqual(needs);

    expect((await run(h, { action: "use", campaignId: "c2", name: "Saltmarsh Nights" })).outcome).toEqual({
      kind: "handoff",
    });
  });

  it("points at the campaign the session runs in", async () => {
    const h = mountHost({ liveElsewhere: true });
    await untilLiveAnywhere(h);
    const { outcome } = await run(h, { action: "muteall", muted: true });
    expect(outcome).toMatchObject({
      kind: "refused",
      message: "The session is running in another campaign.",
      remedy: { label: "Go to that campaign" },
    });
    if (outcome.kind === "refused") act(() => outcome.remedy?.run());
    expect(h.locations.at(-1)).toMatchObject({ campaignId: "c2", screen: "session" });
    expect(h.of("setAllMute")).toEqual([]);
  });

  it("does not start a second session", async () => {
    const h = await liveHost();
    const { outcome } = await run(h, { action: "start", channelId: "" });
    expect(outcome).toMatchObject({ kind: "refused", message: "A session is already running." });
    expect(h.of("startSession")).toEqual([]);
  });
});

describe("roll", () => {
  it("rolls on the server, idle and all, and keeps the result", async () => {
    const h = mountHost({ roll: () => ({ count: 2, sides: 6, rolls: [4, 3], total: 7 }) });
    const { outcome, reporter } = await run(h, { action: "roll", expression: "2D6" });
    expect(h.of("rollDice")).toEqual([{ expression: "2d6" }]);
    expect(outcome).toMatchObject({
      kind: "done",
      message: "Rolled 2d6: 4, 3. Total 7.",
      roll: { expression: "2d6", count: 2, sides: 6, rolls: [4, 3], total: 7 },
    });
    expect(reporter.settle).toHaveBeenCalledExactlyOnceWith(outcome);
    expect(h.host().rolls).toHaveLength(1);
    expect(h.host().rolls[0]).toMatchObject({ expression: "2d6", total: 7 });
    // Only the GM sees it: nothing is toasted by the host itself.
    expect(toast.success).not.toHaveBeenCalled();
  });

  it("says one die without a sum", async () => {
    const h = mountHost({ roll: () => ({ count: 1, sides: 20, rolls: [17], total: 17 }) });
    expect((await run(h, { action: "roll", expression: "d20" })).outcome).toMatchObject({
      message: "Rolled d20: 17.",
    });
  });

  it("refuses a bad expression without asking the server", async () => {
    const h = mountHost();
    expect((await run(h, { action: "roll", expression: "2x6" })).outcome).toEqual({
      kind: "refused",
      message: "Can't roll “2x6”. Use NdM, like 2d6 or d20.",
    });
    expect((await run(h, { action: "roll", expression: "500d6" })).outcome).toEqual({
      kind: "refused",
      message: "Roll 1 to 100 dice with 2 to 1000 sides.",
    });
    expect(h.of("rollDice")).toEqual([]);
  });

  it("says the server's own refusal in the same words", async () => {
    const h = mountHost({ fail: { rollDice: reason("dice_out_of_range", Code.InvalidArgument) } });
    expect((await run(h, { action: "roll", expression: "3d6" })).outcome).toEqual({
      kind: "refused",
      message: "Roll 1 to 100 dice with 2 to 1000 sides.",
    });
  });

  it("keeps the last twenty, newest first, the same from both surfaces", async () => {
    let n = 0;
    const h = mountHost({ roll: () => ({ count: 1, sides: 6, rolls: [1], total: ++n }) });
    for (let i = 0; i < HISTORY_MAX + 3; i++) {
      await run(h, { action: "roll", expression: "d6" }, i % 2 === 0 ? "bar" : "palette");
    }
    const { rolls } = h.host();
    expect(rolls).toHaveLength(HISTORY_MAX);
    expect(rolls[0].total).toBe(HISTORY_MAX + 3);
    expect(rolls.at(-1)?.total).toBe(4);
    expect(HISTORY_MAX).toBe(20);
  });
});

describe("say", () => {
  it("sends the NPC's id and the words", async () => {
    const h = await liveHost();
    const { outcome } = await run(h, say("Stand down, all of you."));
    expect(h.of("say")).toEqual([{ agentId: BART.id, text: "Stand down, all of you." }]);
    expect(outcome).toEqual({ kind: "done", message: "Bart is saying it." });
  });

  it("refuses nothing to say and too much to say before the call", async () => {
    const h = await liveHost();
    expect((await run(h, say("   "))).outcome).toEqual({ kind: "refused", message: "There is nothing to say yet." });
    expect((await run(h, say("x".repeat(1001)))).outcome).toEqual({
      kind: "refused",
      message: "That is 1001 characters. 1000 is the most.",
    });
    expect(h.of("say")).toEqual([]);
  });

  it("says who has no voice, from the server's reason", async () => {
    const h = await liveHost({ fail: { say: reason("agent_voiceless") } });
    const { outcome } = await run(h, { action: "say", agentId: WHISPER.id, name: "Whisper", text: "hi" });
    expect(outcome).toEqual({ kind: "refused", message: "Whisper has no voice yet. Pick one in Cast." });
  });

  it("reports a call nobody confirmed as unconfirmed, and does not try again", async () => {
    const h = await liveHost({ fail: { say: reason("control_pending", Code.Unavailable) } });
    const { outcome, reporter } = await run(h, say());
    expect(outcome).toEqual({ kind: "unconfirmed", message: "That is not confirmed yet. It may still take effect." });
    expect(reporter.settle).toHaveBeenCalledExactlyOnceWith(outcome);
    expect(h.of("say")).toHaveLength(1);
    // Nothing that could be pressed to say it twice.
    expect(outcome).not.toHaveProperty("remedy");
  });

  it("treats any unanswered Say as unconfirmed", async () => {
    const h = await liveHost({ fail: { say: new ConnectError("upstream gone", Code.Unavailable) } });
    expect((await run(h, say())).outcome.kind).toBe("unconfirmed");
    expect(h.of("say")).toHaveLength(1);
  });

  it("a Say whose answer was lost on the way is unconfirmed too: Bart may have spoken", async () => {
    // What a dropped connection looks like in a browser: the server handled
    // the call, fetch rejected. Not a failure to retry.
    const h = await liveHost({ lost: ["say"] });
    const { outcome } = await run(h, say());
    expect(outcome).toEqual({ kind: "unconfirmed", message: "That is not confirmed yet. It may still take effect." });
    expect(h.of("say")).toEqual([{ agentId: BART.id, text: "Hello there" }]);
  });

  it("says when the session is already over", async () => {
    const h = await liveHost({ fail: { say: reason("no_active_session") } });
    expect((await run(h, say())).outcome).toEqual({ kind: "refused", message: "No Voice Session is running." });
  });

  it("says when the NPC is gone and drops the stale roster", async () => {
    const h = await liveHost({ fail: { say: new ConnectError("no such agent", Code.NotFound) } });
    const invalidate = vi.spyOn(h.queryClient, "invalidateQueries");
    expect((await run(h, say())).outcome).toEqual({
      kind: "refused",
      message: "Bart is no longer in this campaign.",
    });
    expect(invalidate).toHaveBeenCalled();
  });

  it("falls back to the server's message", async () => {
    const h = await liveHost({ fail: { say: new ConnectError("the bard is on strike", Code.Internal) } });
    expect((await run(h, say())).outcome).toEqual({
      kind: "refused",
      message: "Couldn't say that: the bard is on strike",
    });
  });
});

describe("the pending guard", () => {
  it("runs one of a kind at a time and lets everything else through", async () => {
    let release!: () => void;
    const held = new Promise<void>((resolve) => (release = resolve));
    const h = await liveHost({ hold: { say: held } });

    const first = start(h, say());
    await waitFor(() => expect(h.host().isPending(`say:${BART.id}`)).toBe(true));

    const second = await run(h, say());
    expect(second.outcome).toEqual({ kind: "cancelled", message: "Still working on that." });
    expect(second.reporter.settle).toHaveBeenCalledExactlyOnceWith(second.outcome);
    // The same action for another NPC, and another action, are not held up.
    expect((await run(h, { action: "mute", agentId: ZOE.id, name: "Zoë", muted: true })).outcome.kind).toBe("done");
    expect(h.host().isPending(`say:${ZOE.id}`)).toBe(false);

    await act(async () => {
      release();
      await first.promise;
    });
    expect(h.of("say")).toHaveLength(1);
    expect(h.host().isPending(`say:${BART.id}`)).toBe(false);
  });
});

describe("direct", () => {
  it("sends the note and how long it lasts", async () => {
    const h = await liveHost();
    expect((await run(h, direct("lies about the key", 3))).outcome).toEqual({
      kind: "done",
      message: "Bart has a new direction for 3 replies.",
    });
    expect(h.of("direct")).toEqual([{ agentId: BART.id, note: "lies about the key", turns: 3 }]);
    expect((await run(h, direct("lies", 0))).outcome).toMatchObject({
      message: "Bart has a new direction until you clear it.",
    });
    expect((await run(h, direct("lies", 1))).outcome).toMatchObject({
      message: "Bart has a new direction for 1 reply.",
    });
  });

  it("clears with an empty note", async () => {
    const h = await liveHost();
    expect((await run(h, direct("", 0))).outcome).toEqual({ kind: "done", message: "Bart's direction is cleared." });
    expect(h.of("direct")).toEqual([{ agentId: BART.id, note: "", turns: 0 }]);
  });

  it("refuses a duration the server would refuse", async () => {
    const h = await liveHost();
    expect((await run(h, direct("lies", 26))).outcome).toEqual({
      kind: "refused",
      message: "turns: takes a whole number from 0 to 25.",
    });
    expect(h.of("direct")).toEqual([]);
  });

  it("remembers who, how long and when — for the running session only", async () => {
    const h = await liveHost();
    expect(h.host().lastDirect(BART.id)).toBeUndefined();
    await run(h, direct("lies about the key", 3));
    expect(h.host().lastDirect(BART.id)).toMatchObject({ turns: 3, cleared: false });
    expect(Object.keys(h.host().lastDirect(BART.id)!).sort()).toEqual(["at", "cleared", "turns"]);
    expect(h.host().lastDirect(ZOE.id)).toBeUndefined();
    await run(h, direct("", 0));
    expect(h.host().lastDirect(BART.id)).toMatchObject({ cleared: true });

    // The session ends: the record goes with it.
    await run(h, { action: "end" });
    await waitFor(() => expect(h.host().env.live).toBe(false));
    expect(h.host().lastDirect(BART.id)).toBeUndefined();
  });

  it("an unconfirmed directive is not retried", async () => {
    const h = await liveHost({ fail: { direct: new ConnectError("timeout", Code.Unavailable) } });
    expect((await run(h, direct("lies"))).outcome.kind).toBe("unconfirmed");
    expect(h.of("direct")).toHaveLength(1);
    expect(h.host().lastDirect(BART.id)).toBeUndefined();
  });

  it("keeps the note out of everything but the request", async () => {
    const NOTE = "zanzibar-is-the-traitor";
    const SAID = "quixotic-password-swordfish";
    const consoles = (["log", "info", "warn", "error", "debug"] as const).map((level) =>
      vi.spyOn(console, level).mockImplementation(() => {}),
    );
    let failing = false;
    const fail: HostOpts["fail"] = {};
    Object.defineProperty(fail, "direct", {
      enumerable: true,
      get: () => (failing ? new ConnectError("worker lost", Code.Unavailable) : undefined),
    });
    const h = await liveHost({ fail });

    const reports = [];
    reports.push(await run(h, direct(NOTE, 3)));
    reports.push(await run(h, say(SAID)));
    failing = true;
    reports.push(await run(h, direct(NOTE, 3)));
    expect(reports.map((r) => r.outcome.kind)).toEqual(["done", "done", "unconfirmed"]);
    // It did reach the server — and only the server.
    expect(h.of("direct")[0]).toEqual({ agentId: BART.id, note: NOTE, turns: 3 });

    const secrets = [NOTE, SAID];
    const clean = (what: string, value: unknown) => {
      const text = typeof value === "string" ? value : JSON.stringify(value);
      for (const secret of secrets) expect(text, what).not.toContain(secret);
    };
    // No status text, no outcome.
    for (const r of reports) {
      clean("outcome", r.outcome);
      clean("reporter.settle", r.reporter.settle.mock.calls);
      clean("reporter.pending", r.reporter.pending.mock.calls);
    }
    // No toast.
    for (const fn of [toast, toast.error, toast.success, toast.warning, toast.info, toast.loading]) {
      clean("toast", vi.mocked(fn).mock.calls);
    }
    // No URL, no storage.
    clean("location", window.location.href);
    clean("navigation", h.locations);
    clean("localStorage", Object.entries({ ...localStorage }));
    clean("sessionStorage", Object.entries({ ...sessionStorage }));
    // Nothing the host keeps.
    const host = h.host();
    clean("host", { rolls: host.rolls, history: host.history, form: host.formRequest, last: host.lastDirect(BART.id) });
    // No query key, and — once the calls have settled — no mutation left
    // holding the request.
    clean("query keys", h.queryClient.getQueryCache().getAll().map((q) => q.queryKey));
    await waitFor(() => {
      const held = h.queryClient
        .getMutationCache()
        .getAll()
        .map((m) => ({ variables: m.state.variables, key: m.options.mutationKey }));
      clean("mutation cache", held);
    });
    // No log line.
    for (const spy of consoles) clean("console", spy.mock.calls);
    // The page itself shows neither.
    clean("document", document.body.textContent ?? "");
  });
});

describe("scene", () => {
  it("switches the live session to a Scene and patches who is off scene", async () => {
    const h = await liveHost();
    const { outcome } = await run(h, { action: "scene", sceneId: "sc-pub", name: "The Pub" });
    expect(h.of("setScene")).toEqual([{ sceneId: "sc-pub" }]);
    expect(outcome).toEqual({ kind: "done", message: "The scene is now The Pub. Only its NPCs answer." });
    await waitFor(() => expect(h.live().activeScene?.id).toBe("sc-pub"));
    expect(h.live().offSceneAgentIds).toContain("a-zoe");
  });

  it("ends the Scene with none", async () => {
    const h = await liveHost({ sceneId: "sc-pub" });
    await waitFor(() => expect(h.live().activeScene?.id).toBe("sc-pub"));
    const { outcome } = await run(h, { action: "scene", sceneId: "", name: "" });
    expect(h.of("setScene")).toEqual([{ sceneId: "" }]);
    expect(outcome).toEqual({ kind: "done", message: "The scene has ended. Every NPC is present again." });
    await waitFor(() => expect(h.live().activeScene).toBeUndefined());
    expect(h.live().offSceneAgentIds).toEqual([]);
  });

  it("says when the Scene is gone, and reads the Scenes again", async () => {
    const h = await liveHost({ fail: { setScene: new ConnectError("scene not found", Code.NotFound) } });
    const before = h.of("listScenes").length;
    expect((await run(h, { action: "scene", sceneId: "sc-x", name: "X" })).outcome).toEqual({
      kind: "refused",
      message: "That scene is no longer in this campaign.",
    });
    expect(h.of("listScenes").length).toBeGreaterThanOrEqual(before);
  });

  it("reports a switch the voice worker has not confirmed as unconfirmed", async () => {
    const h = await liveHost({
      fail: {
        setScene: new ConnectError("pending", Code.Unavailable, { "Glyphoxa-Error-Reason": "control_pending" }),
      },
    });
    expect((await run(h, { action: "scene", sceneId: "sc-pub", name: "The Pub" })).outcome).toMatchObject({
      kind: "unconfirmed",
    });
  });
});

describe("where", () => {
  it("moves the Party Marker and patches where the party is", async () => {
    const h = await liveHost();
    const { outcome } = await run(h, {
      action: "where",
      mapId: SALTMARSH.id,
      mapName: "Saltmarsh",
      pinId: DOCKS.id,
      pinLabel: "Docks",
    });
    expect(h.of("setPartyMarker")).toEqual([{ mapId: SALTMARSH.id, pinId: DOCKS.id }]);
    expect(outcome).toEqual({ kind: "done", message: "The party is on Saltmarsh, at Docks." });
    await waitFor(() => expect(h.live().partyMarker).toMatchObject({ mapId: SALTMARSH.id, pinLabel: "Docks" }));
  });

  it("says when the place is GM-only", async () => {
    const h = await liveHost();
    expect(
      (await run(h, { action: "where", mapId: UNDERCITY.id, mapName: "The Undercity", pinId: "", pinLabel: "" }))
        .outcome,
    ).toEqual({
      kind: "done",
      message: "The party is on The Undercity. It is GM-only, so the NPCs will not mention it.",
    });
    expect(
      (await run(h, { action: "where", mapId: SALTMARSH.id, mapName: "Saltmarsh", pinId: VAULT.id, pinLabel: "x" }))
        .outcome,
    ).toMatchObject({
      message: "The party is on Saltmarsh, at The Vault. It is GM-only, so the NPCs will not mention it.",
    });
  });

  it("takes the party off the map", async () => {
    const h = await liveHost();
    await run(h, { action: "where", mapId: SALTMARSH.id, mapName: "Saltmarsh", pinId: "", pinLabel: "" });
    await waitFor(() => expect(h.live().partyMarker).toBeDefined());
    const { outcome } = await run(h, { action: "where", mapId: "", mapName: "", pinId: "", pinLabel: "" });
    expect(h.of("setPartyMarker").at(-1)).toEqual({ mapId: "", pinId: "" });
    expect(outcome).toEqual({ kind: "done", message: "The party is nowhere in particular now." });
    await waitFor(() => expect(h.live().partyMarker).toBeUndefined());
  });

  it("says when the map or pin is gone", async () => {
    const h = await liveHost({ fail: { setPartyMarker: new ConnectError("no such pin", Code.NotFound) } });
    expect(
      (await run(h, { action: "where", mapId: "m-x", mapName: "X", pinId: "", pinLabel: "" })).outcome,
    ).toEqual({ kind: "refused", message: "That map or pin is no longer in this campaign." });
  });

  // A place that is gone means the lists this tab holds are stale: both are
  // read again, so the next thing typed is matched against what is there now.
  it("a place that is gone makes the maps and the pins be read again", async () => {
    function Lists() {
      useQuery(CampaignService.method.listMaps, {}, { retry: false });
      useQuery(CampaignService.method.getMapView, { id: SALTMARSH.id }, { retry: false });
      return null;
    }
    const h = await liveHost({
      fail: { setPartyMarker: new ConnectError("no such pin", Code.NotFound) },
      children: <Lists />,
    });
    await waitFor(() => expect([h.of("listMaps").length, h.of("getMapView").length]).toEqual([1, 1]));
    await run(h, { action: "where", mapId: SALTMARSH.id, mapName: "Saltmarsh", pinId: "p-gone", pinLabel: "Gone" });
    await waitFor(() => expect([h.of("listMaps").length, h.of("getMapView").length]).toEqual([2, 2]));
    // Nothing else was thrown away with them.
    expect(h.of("getCampaignRoster")).toHaveLength(0);
  });
});

describe("mute", () => {
  it("mutes one NPC and patches the muted set", async () => {
    const h = await liveHost();
    const { outcome } = await run(h, { action: "mute", agentId: BART.id, name: "Bart", muted: true });
    expect(h.of("setAgentMute")).toEqual([{ agentId: BART.id, muted: true }]);
    expect(outcome).toEqual({ kind: "done", message: "Bart is muted." });
    await waitFor(() => expect(h.live().mutedAgentIds).toEqual([BART.id]));

    expect((await run(h, { action: "mute", agentId: BART.id, name: "Bart", muted: false })).outcome).toEqual({
      kind: "done",
      message: "Bart can speak again.",
    });
    await waitFor(() => expect(h.live().mutedAgentIds).toEqual([]));
  });

  it("mutes and unmutes everyone", async () => {
    const h = await liveHost();
    expect((await run(h, { action: "muteall", muted: true })).outcome).toEqual({
      kind: "done",
      message: "All NPCs are muted.",
    });
    expect(h.of("setAllMute")).toEqual([{ muted: true }]);
    await waitFor(() => expect(h.live().mutedAgentIds).toHaveLength(3));
    expect((await run(h, { action: "muteall", muted: false })).outcome).toMatchObject({
      message: "All NPCs can speak again.",
    });
  });
});

describe("stand-in", () => {
  const on: Invocation = { action: "standin", characterId: KIRA.id, name: "Kira", active: true };

  it("asks first, with the notice the table is given, and switches on only on yes", async () => {
    const h = await liveHost();
    const { promise } = start(h, on);
    const dialog = await screen.findByRole("alertdialog", { name: "Let an AI stand-in speak for Kira?" });
    expect(dialog).toHaveTextContent("Kira is voiced by an AI stand-in for this session");
    expect(h.of("setStandIn")).toEqual([]);

    fireEvent.click(within(dialog).getByRole("button", { name: "Switch on" }));
    let outcome!: Outcome;
    await act(async () => {
      outcome = await promise;
    });
    expect(h.of("setStandIn")).toEqual([{ characterId: KIRA.id, active: true }]);
    expect(outcome).toEqual({ kind: "done", message: "Kira's stand-in is on." });
    await waitFor(() => expect(h.live().standinCharacterIds).toEqual([KIRA.id]));
  });

  it("does nothing when the GM says no", async () => {
    const h = await liveHost();
    const { promise, reporter } = start(h, on);
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    let outcome!: Outcome;
    await act(async () => {
      outcome = await promise;
    });
    expect(outcome).toEqual({ kind: "cancelled" });
    expect(reporter.settle).toHaveBeenCalledExactlyOnceWith(outcome);
    expect(h.of("setStandIn")).toEqual([]);
  });

  it("switches off without asking", async () => {
    const h = await liveHost({ standins: [KIRA.id] });
    const { outcome } = await run(h, { ...on, active: false });
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
    expect(h.of("setStandIn")).toEqual([{ characterId: KIRA.id, active: false }]);
    expect(outcome).toEqual({ kind: "done", message: "Kira's stand-in is off." });
    await waitFor(() => expect(h.live().standinCharacterIds).toEqual([]));
  });

  it("refuses a Character that is not ready, and points at Players", async () => {
    const h = await liveHost();
    const { outcome } = await run(h, { action: "standin", characterId: THORN.id, name: "Thorn", active: true });
    expect(outcome).toMatchObject({ kind: "refused", message: "No consent", remedy: { label: "Open Players" } });
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
    expect(h.of("setStandIn")).toEqual([]);
    if (outcome.kind === "refused") act(() => outcome.remedy?.run());
    expect(h.locations.at(-1)).toMatchObject({ screen: "campaign", view: "players" });
  });

  it("says the server's Stand-in refusal in the Voice panel's words", async () => {
    const h = await liveHost({ standins: [KIRA.id], fail: { setStandIn: reason("standin_no_consent") } });
    const { outcome } = await run(h, { ...on, active: false });
    expect(outcome.kind).toBe("refused");
    expect(outcome).toHaveProperty("message", expect.stringContaining("Kira"));
  });
});

describe("start and end", () => {
  it("starts in the channel that was typed", async () => {
    const h = mountHost({ voiceChannels: [{ id: "v-tavern", name: "The Tavern" }, { id: "v-war", name: "War Room" }] });
    const { outcome } = await run(h, { action: "start", channelId: "v-war" });
    expect(h.of("startSession")).toEqual([{ voiceChannelId: "v-war" }]);
    expect(outcome).toEqual({ kind: "done", message: "Session started." });
    expect(localStorage.getItem("gx-voice-channel:g1")).toBe("v-war");
  });

  it("without one: the remembered channel, then the default, then the only one", async () => {
    const two = [
      { id: "v-tavern", name: "The Tavern" },
      { id: "v-war", name: "War Room" },
    ];
    localStorage.setItem("gx-voice-channel:g1", "v-war");
    const remembered = mountHost({ voiceChannels: two, defaultChannelId: "v-tavern" });
    await run(remembered, { action: "start", channelId: "" });
    expect(remembered.of("startSession")).toEqual([{ voiceChannelId: "v-war" }]);
    cleanup();
    localStorage.clear();

    const byDefault = mountHost({ voiceChannels: two, defaultChannelId: "v-tavern" });
    await run(byDefault, { action: "start", channelId: "" });
    expect(byDefault.of("startSession")).toEqual([{ voiceChannelId: "v-tavern" }]);
    cleanup();
    localStorage.clear();

    const only = mountHost({ voiceChannels: [{ id: "v-tavern", name: "The Tavern" }] });
    await run(only, { action: "start", channelId: "" });
    expect(only.of("startSession")).toEqual([{ voiceChannelId: "v-tavern" }]);
  });

  it("asks for a pick when it cannot know the channel", async () => {
    const opts: HostOpts = {
      voiceChannels: [
        { id: "v-tavern", name: "The Tavern" },
        { id: "v-war", name: "War Room" },
      ],
      initial: { screen: "campaign", view: "cast" },
    };
    const h = mountHost(opts);
    const fromBar = await run(h, { action: "start", channelId: "" }, "bar");
    expect(fromBar.outcome).toEqual({ kind: "refused", code: "pick_channel", message: "Pick a voice channel." });
    expect(h.locations).toEqual([]);
    // From the palette the GM is taken to where the pick is made.
    const fromPalette = await run(h, { action: "start", channelId: "" }, "palette");
    expect(fromPalette.outcome).toMatchObject({ kind: "refused", code: "pick_channel" });
    expect(h.locations.at(-1)).toMatchObject({ screen: "session" });
    expect(h.of("startSession")).toEqual([]);
  });

  // The Session screen's picker hands its selection in (registerStartChannel):
  // a Start with no channel typed joins THAT one, from every surface — the
  // line, the palette, and the "Start session" button a live-only tile offers.
  describe("with the Session screen's channel picker on screen", () => {
    const two = [
      { id: "v-tavern", name: "The Tavern" },
      { id: "v-war", name: "War Room" },
    ];

    it("joins the channel the picker shows, not the one remembered from last time", async () => {
      // Last session was in the War Room; the GM has picked the Tavern, which
      // is not remembered until a start succeeds.
      localStorage.setItem("gx-voice-channel:g1", "v-war");
      const h = mountHost({ voiceChannels: two });
      act(() => void h.host().registerStartChannel("v-tavern"));
      await run(h, { action: "start", channelId: "" }, "palette");
      expect(h.of("startSession")).toEqual([{ voiceChannelId: "v-tavern" }]);
    });

    it("so does the Start session remedy of a tile that needs a live session", async () => {
      localStorage.setItem("gx-voice-channel:g1", "v-war");
      const h = mountHost({ voiceChannels: two });
      await waitFor(() => expect(h.of("getSession")).toHaveLength(1));
      act(() => void h.host().registerStartChannel("v-tavern"));
      await act(async () => h.host().env.startSession?.());
      await waitFor(() => expect(h.of("startSession")).toEqual([{ voiceChannelId: "v-tavern" }]));
    });

    it("a typed channel still wins", async () => {
      const h = mountHost({ voiceChannels: two });
      act(() => void h.host().registerStartChannel("v-tavern"));
      await run(h, { action: "start", channelId: "v-war" });
      expect(h.of("startSession")).toEqual([{ voiceChannelId: "v-war" }]);
    });

    it("with nothing picked there, says so and puts the GM on the picker — from the palette too", async () => {
      const focusPicker = vi.fn();
      const h = mountHost({ voiceChannels: two });
      act(() => void h.host().registerStartChannel("", focusPicker));
      const { outcome } = await run(h, { action: "start", channelId: "" }, "palette");
      expect(outcome).toEqual({ kind: "refused", code: "pick_channel", message: "Pick a voice channel." });
      expect(focusPicker).toHaveBeenCalledTimes(1);
      expect(h.of("startSession")).toEqual([]);
    });

    it("a channel that is no longer in the list is not joined", async () => {
      localStorage.setItem("gx-voice-channel:g1", "v-war");
      const h = mountHost({ voiceChannels: two });
      act(() => void h.host().registerStartChannel("v-deleted"));
      await run(h, { action: "start", channelId: "" });
      expect(h.of("startSession")).toEqual([{ voiceChannelId: "v-war" }]);
    });

    it("once the picker is gone, the remembered channel is used again", async () => {
      localStorage.setItem("gx-voice-channel:g1", "v-war");
      const h = mountHost({ voiceChannels: two });
      let unregister!: () => void;
      act(() => {
        unregister = h.host().registerStartChannel("v-tavern");
      });
      act(() => unregister());
      await run(h, { action: "start", channelId: "" });
      expect(h.of("startSession")).toEqual([{ voiceChannelId: "v-war" }]);
    });
  });

  it("refuses with the pre-flight's sentence when Discord is not set up", async () => {
    const h = mountHost({
      fail: { listSessionVoiceChannels: new ConnectError("link a Discord server first", Code.FailedPrecondition) },
    });
    const { outcome } = await run(h, { action: "start", channelId: "" });
    expect(outcome).toMatchObject({
      kind: "refused",
      message: "Link a Discord server first.",
      remedy: { label: "Open Setup" },
    });
    expect(h.of("startSession")).toEqual([]);
  });

  it("says a refused Start in the Session screen's words", async () => {
    const h = mountHost({ fail: { startSession: reason("session_limit") } });
    const { outcome } = await run(h, { action: "start", channelId: "" });
    expect(outcome.kind).toBe("refused");
    expect(outcome).not.toHaveProperty("message", expect.stringContaining("SERVER ENGLISH"));
  });

  it("from the palette, a started session opens the Session screen", async () => {
    const h = mountHost({ initial: { screen: "campaign", view: "cast" } });
    await run(h, { action: "start", channelId: "" }, "palette");
    expect(h.locations.at(-1)).toMatchObject({ screen: "session" });
  });

  it("ends a session that has only just started without asking", async () => {
    const h = await liveHost({ startedSecondsAgo: 20 });
    const { outcome } = await run(h, { action: "end" });
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
    expect(h.of("stopSession")).toHaveLength(1);
    expect(outcome).toEqual({ kind: "done", message: "Session ended." });
  });

  it("asks before ending one that has run for a minute", async () => {
    const h = await liveHost({ startedSecondsAgo: 61 });
    const first = start(h, { action: "end" });
    const dialog = await screen.findByRole("alertdialog", { name: "Stop the session?" });
    expect(h.of("stopSession")).toEqual([]);
    fireEvent.click(within(dialog).getByRole("button", { name: "Keep playing" }));
    await act(async () => {
      expect(await first.promise).toEqual({ kind: "cancelled" });
    });
    expect(h.of("stopSession")).toEqual([]);

    const second = start(h, { action: "end" });
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Stop session" }));
    await act(async () => {
      expect(await second.promise).toEqual({ kind: "done", message: "Session ended." });
    });
    expect(h.of("stopSession")).toHaveLength(1);
  });
});

describe("use", () => {
  it("switches campaign and hands over", async () => {
    const h = mountHost();
    const { outcome } = await run(h, { action: "use", campaignId: "c2", name: "Saltmarsh Nights" });
    expect(outcome).toEqual({ kind: "handoff" });
    await waitFor(() => expect(h.of("setActiveCampaign")).toEqual([{ campaignId: "c2" }]));
    await waitFor(() => expect(h.locations.at(-1)).toMatchObject({ campaignId: "c2" }));
  });

  it("says so when the GM is already there", async () => {
    const h = mountHost();
    const { outcome } = await run(h, { action: "use", campaignId: "c1", name: "Citadel" });
    expect(outcome).toEqual({ kind: "done", message: "You are already in Citadel." });
    expect(h.of("setActiveCampaign")).toEqual([]);
  });
});

describe("recap", () => {
  const recap = (delivery: "me" | "aloud" | "post", sessionId = "", channelId = ""): Invocation => ({
    action: "recap",
    sessionId,
    delivery,
    channelId,
  });

  it("writes one of the newest finished session and shows it on the Session screen", async () => {
    const h = mountHost({ initial: { screen: "campaign", view: "cast" } });
    const { outcome, reporter } = await run(h, recap("me"));
    expect(h.of("generateRecap")).toEqual([{ sessionIds: [SESSION_NEW.id] }]);
    expect(reporter.pending).toHaveBeenCalledWith("Writing the recap. This can take up to two minutes.");
    expect(outcome).toEqual({ kind: "done", message: "Recap ready." });
    expect(h.locations.at(-1)).toMatchObject({ screen: "session", search: { session: SESSION_NEW.id } });
  });

  it("prefers the session on screen, and takes a named one", async () => {
    const h = mountHost({ initial: { screen: "session", search: { session: SESSION_OLD.id } } });
    await run(h, recap("me"));
    expect(h.of("generateRecap")).toEqual([{ sessionIds: [SESSION_OLD.id] }]);
    // `latest` means the newest, whatever is on screen.
    await run(h, recap("me", "latest"));
    expect(h.of("generateRecap").at(-1)).toEqual({ sessionIds: [SESSION_NEW.id] });
    cleanup();

    const named = mountHost();
    await run(named, recap("me", SESSION_OLD.id));
    expect(named.of("generateRecap")).toEqual([{ sessionIds: [SESSION_OLD.id] }]);
  });

  it("refuses when there is nothing to recap", async () => {
    const h = mountHost({ sessions: [] });
    expect((await run(h, recap("me"))).outcome).toEqual({
      kind: "refused",
      message: "No finished session with a transcript yet.",
    });
    expect(h.of("generateRecap")).toEqual([]);
  });

  it("reuses a recap already written in this tab", async () => {
    const h = await liveHost();
    await run(h, recap("me"));
    expect(h.of("generateRecap")).toHaveLength(1);
    const again = await run(h, recap("aloud"));
    expect(h.of("generateRecap")).toHaveLength(1);
    expect(again.reporter.pending).not.toHaveBeenCalled();
    expect(h.of("speakRecap")).toEqual([{ text: `Recap of ${SESSION_NEW.id}` }]);
  });

  // Writing a recap costs allowance and takes up to two minutes: one is never
  // written twice for the same session, whoever asked first and however.
  it("joins a recap that is already being written instead of paying for a second", async () => {
    let release!: () => void;
    const gate = new Promise<void>((resolve) => (release = resolve));
    const h = await liveHost({ hold: { generateRecap: gate } });
    const shown = start(h, recap("me"));
    await waitFor(() => expect(h.of("generateRecap")).toHaveLength(1));
    // The same session three more ways: read aloud, by `latest`, by its id.
    const aloud = start(h, recap("aloud"));
    const latest = start(h, recap("me", "latest"));
    const named = start(h, recap("aloud", SESSION_NEW.id));
    await waitFor(() => expect(named.reporter.pending).toHaveBeenCalled());

    await act(async () => {
      release();
      await Promise.all([shown.promise, aloud.promise, latest.promise, named.promise]);
    });
    expect(h.of("generateRecap")).toEqual([{ sessionIds: [SESSION_NEW.id] }]);
    await expect(shown.promise).resolves.toEqual({ kind: "done", message: "Recap ready." });
    await expect(aloud.promise).resolves.toEqual({ kind: "done", message: "The Butler is reading the recap." });
    await expect(latest.promise).resolves.toEqual({ kind: "done", message: "Recap ready." });
    // Each read-aloud waited for the text and then spoke it.
    expect(h.of("speakRecap")).toEqual([
      { text: `Recap of ${SESSION_NEW.id}` },
      { text: `Recap of ${SESSION_NEW.id}` },
    ]);
  });

  it("joins one the Session screen's own Generate button started", async () => {
    let release!: () => void;
    const gate = new Promise<void>((resolve) => (release = resolve));
    function GenerateButton() {
      const generate = useGenerateRecap();
      return <button onClick={() => generate(SESSION_NEW.id)}>Generate</button>;
    }
    const h = await liveHost({ hold: { generateRecap: gate }, children: <GenerateButton /> });
    fireEvent.click(screen.getByRole("button", { name: "Generate" }));
    await waitFor(() => expect(h.of("generateRecap")).toHaveLength(1));
    const aloud = start(h, recap("aloud"));
    await waitFor(() => expect(aloud.reporter.pending).toHaveBeenCalled());
    await act(async () => {
      release();
      await aloud.promise;
    });
    expect(h.of("generateRecap")).toHaveLength(1);
    expect(h.of("speakRecap")).toEqual([{ text: `Recap of ${SESSION_NEW.id}` }]);
  });

  it("writes it after all when the generation it joined failed", async () => {
    let fail!: () => void;
    const gate = new Promise<void>((_, reject) => (fail = () => reject(new ConnectError("boom", Code.Internal))));
    gate.catch(() => {});
    function GenerateButton() {
      const generate = useGenerateRecap();
      return <button onClick={() => generate(SESSION_NEW.id)}>Generate</button>;
    }
    const h = await liveHost({ hold: { generateRecap: gate }, children: <GenerateButton /> });
    fireEvent.click(screen.getByRole("button", { name: "Generate" }));
    await waitFor(() => expect(h.of("generateRecap")).toHaveLength(1));
    const aloud = start(h, recap("aloud"));
    await waitFor(() => expect(aloud.reporter.pending).toHaveBeenCalled());
    await act(async () => {
      fail();
      // The held call rejected for good; the host's own attempt meets the same gate.
      await aloud.promise;
    });
    expect(h.of("generateRecap")).toHaveLength(2);
    await expect(aloud.promise).resolves.toMatchObject({ kind: "refused" });
    expect(h.of("speakRecap")).toEqual([]);
  });

  it("post: a recap that arrived while the dialog was open is not written again", async () => {
    const h = mountHost();
    const post = start(h, recap("post", "", "t-general"));
    const dialog = await screen.findByRole("dialog", { name: "Post the recap to Discord" });
    await waitFor(() => expect(dialog).toHaveTextContent("Everyone in #general can read it."));
    // Meanwhile the same recap is written another way.
    await run(h, recap("me"));
    expect(h.of("generateRecap")).toHaveLength(1);
    fireEvent.click(within(dialog).getByRole("button", { name: "Post recap" }));
    await act(async () => {
      await post.promise;
    });
    expect(h.of("generateRecap")).toHaveLength(1);
    expect(h.of("postRecap")).toEqual([{ text: `Recap of ${SESSION_NEW.id}`, channelId: "t-general" }]);
  });

  it("read aloud: writes it, then has the Butler speak it", async () => {
    const h = await liveHost();
    const { outcome } = await run(h, recap("aloud"));
    const order = h.calls.map((c) => c.rpc).filter((rpc) => rpc === "generateRecap" || rpc === "speakRecap");
    expect(order).toEqual(["generateRecap", "speakRecap"]);
    expect(outcome).toEqual({ kind: "done", message: "The Butler is reading the recap." });
  });

  it("read aloud needs the live session", async () => {
    const h = mountHost();
    await waitFor(() => expect(h.of("getSession")).toHaveLength(1));
    expect((await run(h, recap("aloud"))).outcome).toMatchObject({ kind: "refused", message: "Needs a live session." });
    expect(h.of("generateRecap")).toEqual([]);
  });

  it("an unanswered read-aloud is unconfirmed; a Butler with no voice is refused", async () => {
    const lost = await liveHost({ fail: { speakRecap: new ConnectError("gone", Code.Unavailable) } });
    expect((await run(lost, recap("aloud"))).outcome.kind).toBe("unconfirmed");
    expect(lost.of("speakRecap")).toHaveLength(1);
    cleanup();
    const mute = await liveHost({ fail: { speakRecap: reason("butler_voiceless") } });
    expect((await run(mute, recap("aloud"))).outcome).toEqual({
      kind: "refused",
      message: "The Butler has no voice yet. Pick one in Cast.",
    });
  });

  it("post: always asks first, and writes or posts nothing before the GM confirms", async () => {
    const h = mountHost({ lastShareChannelId: "t-recaps" });
    const { promise, reporter } = start(h, recap("post"));
    const dialog = await screen.findByRole("dialog", { name: "Post the recap to Discord" });
    await waitFor(() => expect(dialog).toHaveTextContent("Everyone in #recaps can read it."));
    expect(dialog).toHaveTextContent("Uses your AI allowance");
    expect(h.of("generateRecap")).toEqual([]);
    expect(h.of("postRecap")).toEqual([]);

    fireEvent.click(within(dialog).getByRole("button", { name: "Post recap" }));
    let outcome!: Outcome;
    await act(async () => {
      outcome = await promise;
    });
    expect(h.of("generateRecap")).toEqual([{ sessionIds: [SESSION_NEW.id] }]);
    expect(h.of("postRecap")).toEqual([{ text: `Recap of ${SESSION_NEW.id}`, channelId: "t-recaps" }]);
    expect(outcome).toEqual({ kind: "done", message: "Recap posted to #recaps." });
    expect(reporter.pending).toHaveBeenLastCalledWith("Posting the recap…");
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  it("post: the channel just posted to is the one the next post starts on", async () => {
    // The server has no remembered channel for this campaign yet.
    const h = mountHost();
    const first = start(h, recap("post", "", "t-recaps"));
    const dialog = await screen.findByRole("dialog", { name: "Post the recap to Discord" });
    await waitFor(() => expect(dialog).toHaveTextContent("Everyone in #recaps can read it."));
    fireEvent.click(within(dialog).getByRole("button", { name: "Post recap" }));
    await act(async () => {
      await first.promise;
    });
    expect(h.of("postRecap")).toEqual([{ text: `Recap of ${SESSION_NEW.id}`, channelId: "t-recaps" }]);

    // No channel typed this time: the dialog starts on #recaps, not on the first of the list.
    const second = start(h, recap("post"));
    const again = await screen.findByRole("dialog", { name: "Post the recap to Discord" });
    await waitFor(() => expect(again).toHaveTextContent("Everyone in #recaps can read it."));
    fireEvent.click(within(again).getByRole("button", { name: "Cancel" }));
    await act(async () => {
      await second.promise;
    });
    expect(h.of("postRecap")).toHaveLength(1);
  });

  it("post: cancelling posts nothing", async () => {
    const h = mountHost();
    const { promise } = start(h, recap("post", "", "t-general"));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await act(async () => {
      expect(await promise).toEqual({ kind: "cancelled" });
    });
    expect(h.of("generateRecap")).toEqual([]);
    expect(h.of("postRecap")).toEqual([]);
  });

  it("post: says what Discord did when it stops partway", async () => {
    const h = mountHost({ fail: { postRecap: reason("discord_post_partial", Code.Unavailable) } });
    const { promise } = start(h, recap("post", "", "t-general"));
    const dialog = await screen.findByRole("dialog");
    await waitFor(() => expect(dialog).toHaveTextContent("Everyone in #general can read it."));
    fireEvent.click(within(dialog).getByRole("button", { name: "Post recap" }));
    await act(async () => {
      expect(await promise).toEqual({
        kind: "refused",
        message: "Discord stopped partway: only the beginning of the recap was posted.",
      });
    });
  });
});

describe("search", () => {
  it("hands the query to the transcript search that registered", async () => {
    const h = mountHost();
    const onSearch = vi.fn();
    let unregister!: () => void;
    act(() => {
      unregister = h.host().registerSearch(onSearch);
    });
    expect((await run(h, { action: "search", query: "black dragon" })).outcome).toEqual({ kind: "handoff" });
    expect(onSearch).toHaveBeenCalledExactlyOnceWith("black dragon");
    expect(h.locations).toEqual([]);
    unregister();
  });

  it("with none on screen: opens the Session screen and delivers the query there", async () => {
    const h = mountHost({ initial: { screen: "campaign", view: "cast" } });
    expect((await run(h, { action: "search", query: "black dragon" }, "palette")).outcome).toEqual({
      kind: "handoff",
    });
    expect(h.locations.at(-1)).toMatchObject({ screen: "session" });
    const onSearch = vi.fn();
    act(() => void h.host().registerSearch(onSearch));
    expect(onSearch).toHaveBeenCalledExactlyOnceWith("black dragon");
  });
});

describe("record action (ADR-0081)", () => {
  it("starts and stops recording in a live session and surfaces reason-coded refusals", async () => {
    const h = mountHost({ live: true });
    await untilLive(h);

    expect((await run(h, { action: "record", mode: "start" })).outcome).toEqual({
      kind: "done",
      message: "Recording started.",
    });
    expect(h.of("startRecording")).toHaveLength(1);

    expect((await run(h, { action: "record", mode: "stop" })).outcome).toEqual({
      kind: "done",
      message: "Recording saved.",
    });
    expect(h.of("stopRecording")).toHaveLength(1);

    const errHost = mountHost({
      live: true,
      fail: {
        startRecording: new ConnectError("already active", Code.AlreadyExists, {
          "Glyphoxa-Error-Reason": "recording_already_active",
        }),
        stopRecording: new ConnectError("not active", Code.FailedPrecondition, {
          "Glyphoxa-Error-Reason": "no_active_recording",
        }),
      },
    });
    await untilLive(errHost);

    expect((await run(errHost, { action: "record", mode: "start" })).outcome).toEqual({
      kind: "refused",
      message: "A recording is already running in this session.",
    });
    expect((await run(errHost, { action: "record", mode: "stop" })).outcome).toEqual({
      kind: "refused",
      message: "No recording is currently active in this session.",
    });
  });
});

describe("forms and history", () => {
  it("asks for a form, each time anew, and withdraws the request", () => {
    const h = mountHost();
    expect(h.host().formRequest).toBeNull();
    act(() => h.host().openForm("say", { as: BART.id }));
    expect(h.host().formRequest).toEqual({ form: "say", prefill: { as: BART.id }, seq: 1 });
    act(() => h.host().openForm("say", { as: BART.id }));
    expect(h.host().formRequest?.seq).toBe(2);
    act(() => h.host().closeForm());
    expect(h.host().formRequest).toBeNull();
  });

  it("keeps twenty lines, newest first, each once", () => {
    const h = mountHost();
    act(() => {
      for (let i = 0; i < 25; i++) h.host().remember(`/roll ${i}d6`);
      h.host().remember("/roll 20d6");
      h.host().remember("/roll 20d6");
      h.host().remember("   ");
    });
    const { history } = h.host();
    expect(history).toHaveLength(HISTORY_MAX);
    expect(history[0]).toBe("/roll 20d6");
    expect(history.filter((line) => line === "/roll 20d6")).toHaveLength(1);
    expect(history[1]).toBe("/roll 24d6");
  });
});

import { useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, waitFor } from "@testing-library/react";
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

import { create } from "@bufbuild/protobuf";

import { timestampFromDate } from "@bufbuild/protobuf/wkt";

import { AgentSchema, CharacterSchema, VoiceSessionSchema } from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import {
  BART,
  DOCKS,
  KIRA,
  SALTMARSH,
  SESSION_EMPTY,
  SESSION_NEW,
  SESSION_OLD,
  ZOE,
  mountHost,
  spyReporter,
  untilLive,
  type HostOpts,
} from "./hostTestKit";
import { KEYWORD_ID } from "./complete";
import type { ActionRow, CompletionRow, Surface } from "./types";
import { useActionLine, type ActionLine, type LineSubmit } from "./useActionLine";

// The line as a surface holds it: the text is the surface's, the hook reads it.
type Probe = { line: ActionLine; text: string; setText: (text: string) => void };

function lineProbe(initial: string, surface: Surface, opts?: Parameters<typeof useActionLine>[2]) {
  const seen: { current: Probe | null } = { current: null };
  function Line() {
    const [text, setText] = useState(initial);
    seen.current = { line: useActionLine(text, surface, opts), text, setText };
    return null;
  }
  return { Line, probe: () => seen.current! };
}

async function mountLine(
  initial: string,
  host: HostOpts = {},
  surface: Surface = "bar",
  opts?: Parameters<typeof useActionLine>[2],
) {
  const { Line, probe } = lineProbe(initial, surface, opts);
  const h = mountHost({ ...host, children: <Line /> });
  if (host.live) await untilLive(h);
  const type = (text: string) => act(() => probe().setText(text));
  const submit = async () => {
    const reporter = spyReporter();
    let result!: LineSubmit;
    await act(async () => {
      result = await probe().line.submit(reporter);
    });
    return { result, reporter };
  };
  const accept = (row: ActionRow) => act(() => probe().setText(probe().line.accept(row)));
  return { h, probe, type, submit, accept };
}

const labels = (rows: ActionRow[]) =>
  rows.filter((r): r is CompletionRow => r.kind === "completion").map((r) => r.entity.label);
const kinds = (rows: ActionRow[]) => rows.map((r) => r.kind);

beforeEach(() => localStorage.clear());
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("useActionLine", () => {
  it("lists all thirteen for a slash without reading anything", async () => {
    const { h, probe } = await mountLine("/");
    await waitFor(() => expect(h.of("getSession")).toHaveLength(1));
    expect(probe().line.rows).toHaveLength(13);
    expect(probe().line.runRow).toBeNull();
    expect(h.wire).toEqual(["GetSession"]);
  });

  it("lists the live-only ones with why they cannot run while idle", async () => {
    const { h, probe } = await mountLine("/");
    await waitFor(() => expect(h.of("getSession")).toHaveLength(1));
    const say = probe().line.rows.find((r) => r.kind === "action" && r.def.id === "say");
    expect(say).toMatchObject({ availability: { ok: false, reason: "Needs a live session." } });
  });

  it("reads only the list the action completes from, once it is named", async () => {
    const { h, probe, type } = await mountLine("/", { live: true, muted: [ZOE.id] });
    type("/mute ");
    await waitFor(() => expect(labels(probe().line.rows)).toEqual(["Bart", "Zoë", "Whisper"]));
    expect(h.calls.map((c) => c.rpc).filter((rpc) => rpc !== "getSession")).toEqual(["getCampaignRoster"]);
    // The Butler is never offered; who is muted right now is marked.
    const zoe = probe().line.rows.find((r) => r.kind === "completion" && r.entity.id === ZOE.id);
    expect(zoe).toMatchObject({ entity: { hint: "muted" } });
  });

  it("says a list is loading until it has answered", async () => {
    let release!: () => void;
    const held = new Promise<void>((resolve) => (release = resolve));
    const { probe } = await mountLine("/mute ", { live: true, hold: { getCampaignRoster: held } });
    expect(probe().line.rows).toContainEqual({ kind: "state", text: "Loading NPCs…" });
    await act(async () => {
      release();
      await held;
    });
    await waitFor(() => expect(labels(probe().line.rows)).toContain("Bart"));
  });

  it("reads nothing while its surface is closed", async () => {
    const { h, probe } = await mountLine("/mute ", { live: true }, "palette", { active: false });
    expect(labels(probe().line.rows)).toEqual([]);
    expect(h.of("getCampaignRoster")).toEqual([]);
  });

  it("takes an action row into the line", async () => {
    const { probe, type, accept } = await mountLine("/mu", { live: true });
    const mute = probe().line.rows[0];
    expect(mute).toMatchObject({ kind: "action", def: { id: "mute" } });
    accept(mute);
    expect(probe().text).toBe("/mute ");
    type("/glyphoxa mu");
    accept(probe().line.rows[0]);
    expect(probe().text).toBe("/glyphoxa mute ");
  });

  it("takes a completion into the line and remembers which one it was", async () => {
    const { probe, type, accept } = await mountLine("/mute ", { live: true });
    await waitFor(() => expect(labels(probe().line.rows)).toContain("Bart"));
    type("/mute Zo");
    expect(kinds(probe().line.rows)).toEqual(["completion", "run"]);
    accept(probe().line.rows[0]);
    expect(probe().text).toBe("/mute Zoë ");
    expect(probe().line.bindings).toEqual({ npc: { id: ZOE.id, label: "Zoë", text: "Zoë" } });
    expect(probe().line.runRow).toMatchObject({ label: "Mute Zoë", bound: { state: "ready" } });
    // A keyword is not a thing with an id.
    accept(probe().line.rows.find((r) => r.kind === "completion" && r.entity.label === "off")!);
    expect(probe().text).toBe("/mute Zoë off ");
    expect(Object.keys(probe().line.bindings)).toEqual(["npc"]);
  });

  it("correcting a mistyped name keeps everything typed after it", async () => {
    // `/sa` is no action, so the list offers `/say` — taking it must not cost
    // the GM the sentence they had already typed.
    const { probe, type, accept } = await mountLine("/sa Bart The dragon descends", { live: true });
    const say = probe().line.rows[0];
    expect(say).toMatchObject({ kind: "action", def: { id: "say" } });
    accept(say);
    expect(probe().text).toBe("/say Bart The dragon descends");
    type("/glyphoxa dir   Bart lie about the map turns:3");
    accept(probe().line.rows[0]);
    expect(probe().text).toBe("/glyphoxa direct Bart lie about the map turns:3");
  });

  describe("an accepted completion lives as long as the token it was accepted for", () => {
    const BART_TWO = create(AgentSchema, { ...BART, id: "a-bart-2" });
    // Two NPCs of one name: only an accepted completion tells them apart.
    const twins = { live: true, roster: [BART, BART_TWO, ZOE] } as const;
    const pickSecondBart = async (line: Awaited<ReturnType<typeof mountLine>>) => {
      await waitFor(() => expect(labels(line.probe().line.rows)).toEqual(["Bart", "Bart", "Zoë"]));
      line.accept(line.probe().line.rows[1]);
      expect(line.probe().text).toBe("/say Bart ");
    };

    it("holds while the line still reads up to that token, through a run that keeps the target", async () => {
      const line = await mountLine("/say ", twins);
      await pickSecondBart(line);
      line.type("/say Bart Hello there");
      expect(line.probe().line.runRow).toMatchObject({ bound: { state: "ready", invocation: { agentId: "a-bart-2" } } });
      const { result } = await line.submit();
      expect(result.text).toBe("/say Bart ");
      line.type(result.text!);
      line.type("/say Bart And another thing");
      expect(line.probe().line.runRow).toMatchObject({ bound: { state: "ready", invocation: { agentId: "a-bart-2" } } });
    });

    it("is dropped when the token changes, and does not come back when the same name is typed again", async () => {
      const line = await mountLine("/say ", twins);
      await pickSecondBart(line);
      line.type("/say Bar");
      line.type("/say Bart hi");
      expect(line.probe().line.bindings).toEqual({});
      expect(line.probe().line.runRow).toMatchObject({
        bound: { state: "problem", message: "More than one NPC matches “Bart”: pick one." },
      });
    });

    // "Pick one." with nothing to pick was a dead end: the list was matched
    // against the name AND the text after it.
    it("a name two NPCs share is still offered for picking once text follows it", async () => {
      const line = await mountLine("/say Bart hi there", twins);
      await waitFor(() =>
        expect(line.probe().line.runRow).toMatchObject({
          bound: { state: "problem", message: "More than one NPC matches “Bart”: pick one." },
        }),
      );
      const rows = line.probe().line.rows;
      expect(labels(rows)).toEqual(["Bart", "Bart"]);
      // The choices first, the line that cannot run yet after them.
      expect(kinds(rows)).toEqual(["completion", "completion", "run"]);

      // Picking one replaces the name only — no second space before the text.
      line.accept(rows[1]);
      expect(line.probe().text).toBe("/say Bart hi there");
      expect(line.probe().line.runRow).toMatchObject({
        bound: { state: "ready", invocation: { agentId: "a-bart-2", text: "hi there" } },
      });
    });

    it("is dropped with the line: a later line typed by hand asks again", async () => {
      const line = await mountLine("/say ", twins);
      await pickSecondBart(line);
      line.type("");
      line.type("/say Bart hi");
      expect(line.probe().line.bindings).toEqual({});
      expect(line.probe().line.runRow).toMatchObject({ bound: { state: "problem" } });
    });

    it("a pin accepted for one map is not carried to another", async () => {
      const line = await mountLine("/where Saltmarsh ", { live: true });
      await waitFor(() => expect(labels(line.probe().line.rows)).toEqual(["Docks", "The Vault"]));
      line.accept(line.probe().line.rows.find((r) => r.kind === "completion")!);
      expect(line.probe().text).toBe("/where Saltmarsh Docks ");
      expect(line.probe().line.bindings).toEqual({ at: { id: DOCKS.id, label: "Docks", text: "Docks" } });
      // The map is replaced in one edit; the pin's own token reads the same.
      line.type('/where "The Undercity" Docks');
      expect(line.probe().line.bindings).toEqual({});
      await waitFor(() =>
        expect(line.probe().line.runRow).toMatchObject({ bound: { state: "problem", message: "No pin called “Docks” on this map." } }),
      );
    });
  });

  it("offers the pins of the map the line names", async () => {
    const { h, probe, type } = await mountLine("/where ", { live: true });
    await waitFor(() => expect(labels(probe().line.rows)).toEqual(["none", "Saltmarsh", "The Undercity"]));
    expect(h.of("getMapView")).toEqual([]);
    type("/where Saltmarsh ");
    await waitFor(() => expect(labels(probe().line.rows)).toEqual(["Docks", "The Vault"]));
    expect(h.of("getMapView")).toEqual([{ id: SALTMARSH.id }]);
    type("/where Saltmarsh Docks");
    expect(probe().line.runRow).toMatchObject({
      label: "Move the party to Saltmarsh, at Docks",
      bound: { state: "ready", invocation: { mapId: SALTMARSH.id, pinId: DOCKS.id } },
    });
    // The keyword is not a map: no pins are asked for.
    type("/where none ");
    expect(h.of("getMapView")).toEqual([{ id: SALTMARSH.id }]);
  });

  it("runs a ready line, clears it and remembers it", async () => {
    const { h, probe, submit } = await mountLine("/mute ", { live: true });
    await waitFor(() => expect(labels(probe().line.rows)).toContain("Bart"));
    act(() => probe().setText("/mute Bart"));
    const { result, reporter } = await submit();
    expect(h.of("setAgentMute")).toEqual([{ agentId: BART.id, muted: true }]);
    expect(result).toEqual({ outcome: { kind: "done", message: "Bart is muted." }, text: "" });
    expect(reporter.settle).toHaveBeenCalledExactlyOnceWith(result.outcome);
    expect(h.host().history).toEqual(["/mute Bart"]);
  });

  it("after a Say keeps the NPC, and never remembers what was said", async () => {
    const { h, probe, type, submit } = await mountLine("/say ", { live: true });
    await waitFor(() => expect(labels(probe().line.rows)).toContain("Bart"));
    type("/say Bart quixotic-password-swordfish");
    const { result } = await submit();
    expect(h.of("say")).toEqual([{ agentId: BART.id, text: "quixotic-password-swordfish" }]);
    expect(result.text).toBe("/say Bart ");
    expect(h.host().history).toEqual(["/say Bart "]);
  });

  it("never remembers a directive's note", async () => {
    const { h, probe, type, submit } = await mountLine("/direct ", { live: true });
    await waitFor(() => expect(labels(probe().line.rows)).toContain("Bart"));
    type("/direct Bart zanzibar-is-the-traitor turns:3");
    // The row carries the invocation to run; what it SHOWS never repeats the note.
    const shown = probe().line.rows.map((r) => (r.kind === "run" ? [r.label, r.meta] : r));
    expect(JSON.stringify(shown)).not.toContain("zanzibar");
    const { result } = await submit();
    expect(h.of("direct")).toEqual([{ agentId: BART.id, note: "zanzibar-is-the-traitor", turns: 3 }]);
    expect(result.text).toBe("/direct Bart ");
    expect(h.host().history).toEqual(["/direct Bart turns:3 "]);
    expect(JSON.stringify(result)).not.toContain("zanzibar");
  });

  it("a roll stays on the line to be rolled again", async () => {
    const { h, submit } = await mountLine("/roll 2d6");
    expect((await submit()).result.text).toBeNull();
    expect((await submit()).result.text).toBeNull();
    expect(h.of("rollDice")).toHaveLength(2);
    expect(h.host().rolls).toHaveLength(2);
    expect(h.host().history).toEqual(["/roll 2d6"]);
  });

  it("a refused run keeps what was typed and is not remembered", async () => {
    const { h, probe, submit } = await mountLine("/mute ", {
      live: true,
      fail: { setAgentMute: new ConnectError("no", Code.Internal) },
    });
    await waitFor(() => expect(labels(probe().line.rows)).toContain("Bart"));
    act(() => probe().setText("/mute Bart"));
    const { result, reporter } = await submit();
    expect(result).toEqual({ outcome: { kind: "refused", message: "Couldn't change the mute: no" }, text: null });
    expect(reporter.settle).toHaveBeenCalledExactlyOnceWith(result.outcome);
    expect(h.host().history).toEqual([]);
  });

  it("an unconfirmed run keeps what was typed", async () => {
    const { probe, type, submit } = await mountLine("/say ", {
      live: true,
      fail: { say: new ConnectError("gone", Code.Unavailable) },
    });
    await waitFor(() => expect(labels(probe().line.rows)).toContain("Bart"));
    type("/say Bart hello");
    const { result } = await submit();
    expect(result).toMatchObject({ outcome: { kind: "unconfirmed" }, text: null });
  });

  it("an action that cannot run announces why and calls nothing", async () => {
    const { h, probe, type, submit } = await mountLine("/muteall");
    await waitFor(() => expect(h.of("getSession")).toHaveLength(1));
    expect(probe().line.runRow).toMatchObject({ availability: { ok: false } });
    const { result, reporter } = await submit();
    expect(result.outcome).toMatchObject({ kind: "refused", message: "Needs a live session." });
    expect(result.text).toBeNull();
    expect(reporter.settle).toHaveBeenCalledOnce();
    expect(h.of("setAllMute")).toEqual([]);
    type("/say Bart");
    expect((await submit()).result.outcome).toMatchObject({ kind: "refused", message: "Needs a live session." });
    expect(h.host().formRequest).toBeNull();
  });

  it("an incomplete form-backed line opens its form with what was typed", async () => {
    const { h, probe, type, submit } = await mountLine("/say ", { live: true });
    await waitFor(() => expect(labels(probe().line.rows)).toContain("Bart"));
    type("/say Bart");
    expect(probe().line.runRow).toMatchObject({ label: "Open the Say form" });
    // Typing alone opened nothing.
    expect(h.host().formRequest).toBeNull();
    const { result, reporter } = await submit();
    expect(result).toEqual({ outcome: { kind: "handoff" }, text: "", form: "say" });
    expect(reporter.settle).toHaveBeenCalledExactlyOnceWith({ kind: "handoff" });
    expect(h.host().formRequest).toEqual({ form: "say", prefill: { as: BART.id }, seq: 1 });
    expect(h.of("say")).toEqual([]);
  });

  it("an incomplete line with no form says what is missing", async () => {
    const { submit } = await mountLine("/mute", { live: true });
    const { result } = await submit();
    expect(result).toEqual({
      outcome: { kind: "refused", message: "Not complete yet: /mute ‹NPC› [off]" },
      text: null,
    });
  });

  it("a name nobody has, and an action nobody knows, are said and run nothing", async () => {
    const { h, probe, type, submit } = await mountLine("/mute ", { live: true });
    await waitFor(() => expect(labels(probe().line.rows)).toContain("Bart"));
    type("/mute Bort");
    expect((await submit()).result.outcome).toEqual({ kind: "refused", message: "No NPC called “Bort”." });
    type("/frobnicate now");
    expect((await submit()).result.outcome).toEqual({
      kind: "refused",
      message: "No table action is called “/frobnicate”.",
    });
    type("");
    expect((await submit()).result.outcome).toEqual({ kind: "cancelled" });
    expect(h.of("setAgentMute")).toEqual([]);
  });

  it("warns that a recap uses allowance until one is written", async () => {
    const { h, probe, submit } = await mountLine("/recap ");
    await waitFor(() => expect(labels(probe().line.rows)).toContain("latest"));
    await waitFor(() => expect(h.of("listSessions")).toHaveLength(1));
    expect(probe().line.runRow).toMatchObject({
      label: "Write a recap and show it here",
      meta: "Uses your AI allowance",
    });
    expect(probe().line.rows.find((r) => r.kind === "run")).toBe(probe().line.runRow);
    await submit();
    expect(h.of("generateRecap")).toEqual([{ sessionIds: [SESSION_NEW.id] }]);
    act(() => probe().setText("/recap  "));
    await waitFor(() => expect(probe().line.runRow?.meta).toBeUndefined());
  });

  it("lists only the run row while the caret is not at the end", async () => {
    const { probe } = await mountLine("/mute Ba", { live: true }, "bar", { caretAtEnd: false });
    await waitFor(() => expect(probe().line.lookup.muteTarget?.state).toBe("ready"));
    expect(kinds(probe().line.rows)).toEqual(["run"]);
  });

  it("offers nothing outside a host", () => {
    const { Line, probe } = lineProbe("/roll 2d6", "bar");
    render(
      <Providers transport={createRouterTransport(() => {})} queryClient={makeQueryClient()}>
        <Line />
      </Providers>,
    );
    expect(probe().line.rows).toEqual([]);
    expect(probe().line.runRow).toBeNull();
  });
});

describe("what a line can name", () => {
  // "Ended sessions that have a transcript": not the one still running, not
  // one in which nobody said anything.
  it("a recap is offered for finished sessions with a transcript only", async () => {
    const running = create(VoiceSessionSchema, {
      id: "vs-running",
      campaignId: "c1",
      status: "running",
      startedAt: timestampFromDate(new Date("2025-08-24T19:30:00Z")),
      lineCount: 12,
    });
    const { h, probe } = await mountLine("/recap ", { sessions: [running, SESSION_EMPTY, SESSION_NEW, SESSION_OLD] });
    await waitFor(() => expect(h.of("listSessions")).toHaveLength(1));
    const sessions = () =>
      probe()
        .line.rows.filter((r): r is CompletionRow => r.kind === "completion" && r.arg.kind === "session")
        .map((r) => r.entity.id);
    // The newest by its keyword, then the two that can be named.
    await waitFor(() => expect(sessions()).toEqual([`${KEYWORD_ID}latest`, SESSION_NEW.id, SESSION_OLD.id]));
  });

  describe("a Character an AI Stand-in speaks for", () => {
    const puppets = (rows: ActionRow[]) =>
      rows.filter((r): r is CompletionRow => r.kind === "completion" && r.arg.name === "as");

    it("can be made to say something, and be directed, like an NPC", async () => {
      const { h, type, submit } = await mountLine("/say Kira Hold the line.", { live: true, standins: [KIRA.id] });
      await waitFor(() => expect(h.of("listCharacters")).toHaveLength(1));
      await waitFor(async () => expect((await submit()).result.outcome).toMatchObject({ kind: "done" }));
      expect(h.of("say")).toEqual([{ agentId: KIRA.id, text: "Hold the line." }]);

      type("/direct Kira be evasive");
      await waitFor(async () => expect((await submit()).result.outcome).toMatchObject({ kind: "done" }));
      expect(h.of("direct")).toEqual([{ agentId: KIRA.id, note: "be evasive", turns: 0 }]);
    });

    it("is listed among the NPCs, marked as a stand-in", async () => {
      const { probe } = await mountLine("/say ", { live: true, standins: [KIRA.id] });
      await waitFor(() => expect(labels(probe().line.rows)).toContain("Kira"));
      const kira = puppets(probe().line.rows).find((r) => r.entity.id === KIRA.id)!;
      expect(kira.entity.hint).toBe("stand-in");
      expect(kira.entity.blocked).toBeUndefined();
      // Thorn has no Stand-in running: not a puppet.
      expect(labels(probe().line.rows)).toEqual(["Bart", "Zoë", "Whisper", "Kira"]);
    });

    it("is flagged when its stand-in has no voice", async () => {
      const mute = create(CharacterSchema, { id: "ch-mute", name: "Mute", standinConsent: true, standinVoice: "" });
      const { probe } = await mountLine("/say ", { live: true, standins: [mute.id], characters: [KIRA, mute] });
      await waitFor(() => expect(labels(probe().line.rows)).toContain("Mute"));
      const row = puppets(probe().line.rows).find((r) => r.entity.id === mute.id)!;
      expect(row.entity.blocked).toBe("No voice picked");
      // Kira is in the campaign, but nobody stands in for her.
      expect(labels(probe().line.rows)).not.toContain("Kira");
    });

    it("without a Stand-in running, the Characters are not even read", async () => {
      const { h, probe } = await mountLine("/say ", { live: true });
      await waitFor(() => expect(labels(probe().line.rows)).toEqual(["Bart", "Zoë", "Whisper"]));
      expect(h.of("listCharacters")).toHaveLength(0);
    });
  });
});

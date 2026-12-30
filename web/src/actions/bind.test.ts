import { describe, expect, it } from "vitest";

import { bindArgs, diceProblem, exactMatches, textLength } from "./bind";
import { parseLine } from "./parse";
import {
  BART,
  DOCKS,
  GENERAL,
  MIRA,
  MUTE_NPC,
  NONE_MAP,
  OLD_BART,
  PUB,
  SALTMARSH,
  SESSION_OLD,
  TAVERN,
  THORN,
  WORLD,
  ZOE,
  read,
  tDe,
} from "./testKit";
import type { Bound, Invocation, Lookup } from "./types";

function ready(text: string, lookup: Lookup = WORLD): Invocation {
  const { bound } = read(text, lookup).analysis;
  if (bound.state !== "ready") throw new Error(`${text}: ${JSON.stringify(bound)}`);
  return bound.invocation;
}

function problem(text: string, lookup: Lookup = WORLD): string {
  const { bound } = read(text, lookup).analysis;
  if (bound.state !== "problem") throw new Error(`${text}: expected a problem, got ${bound.state}`);
  return bound.message;
}

function incomplete(text: string): Extract<Bound, { state: "incomplete" }> {
  const { bound } = read(text).analysis;
  if (bound.state !== "incomplete") throw new Error(`${text}: expected incomplete, got ${bound.state}`);
  return bound;
}

describe("binding names to ids", () => {
  it("binds one word", () => {
    expect(ready("/say Bart hello there")).toEqual({
      action: "say",
      agentId: BART.id,
      name: "Bart",
      text: "hello there",
    });
  });

  it("takes the longest exact name: Old Bart, not Old", () => {
    expect(ready("/say Old Bart hello")).toEqual({
      action: "say",
      agentId: OLD_BART.id,
      name: "Old Bart",
      text: "hello",
    });
  });

  it("matches an alias, ignoring case and diacritics", () => {
    expect(ready("/say bartholomew the bold stand down")).toMatchObject({ agentId: BART.id, text: "stand down" });
    expect(ready("/mute zoe")).toMatchObject({ agentId: ZOE.id, name: "Zoë" });
  });

  it("matches a quoted name as a whole", () => {
    expect(ready('/say "Old Bart" hello')).toMatchObject({ agentId: OLD_BART.id, text: "hello" });
  });

  it("reports a name nobody has", () => {
    expect(problem("/say Bort hello")).toBe("No NPC called “Bort”.");
    expect(problem("/mute Old Brt off")).toBe("No NPC called “Old Brt”.");
    expect(problem('/where "Nowhere Land"')).toBe("No map called “Nowhere Land”.");
  });

  it("never binds on a prefix", () => {
    expect(problem("/mute Bar")).toBe("No NPC called “Bar”.");
  });

  it("reports a name two things share", () => {
    const twins: Lookup = {
      ...WORLD,
      muteTarget: { state: "ready", items: [BART, { id: "a-bart-2", label: "Bart" }] },
    };
    expect(problem("/mute Bart", twins)).toBe("More than one NPC matches “Bart”: pick one.");
  });

  it("marks the shared name — not the text after it — as what a pick replaces", () => {
    const twins: Lookup = {
      ...WORLD,
      puppet: { state: "ready", items: [BART, { id: "a-bart-2", label: "Bart" }] },
    };
    const text = "/say Bart hello there";
    const { analysis } = read(text, twins);
    expect(analysis.bound).toMatchObject({ state: "problem", message: "More than one NPC matches “Bart”: pick one." });
    expect(analysis.end).toMatchObject({ typed: "Bart", unresolved: true });
    expect(text.slice(analysis.end!.start, analysis.end!.end)).toBe("Bart");
  });

  it("says so in German", () => {
    const parsed = parseLine("/mute Bort");
    expect(bindArgs(parsed.def!, parsed, WORLD, {}, tDe)).toMatchObject({
      state: "problem",
      message: "Kein NPC heißt „Bort“.",
    });
  });

  it("waits for a list that has not loaded", () => {
    expect(problem("/mute Bart", { ...WORLD, muteTarget: { state: "loading", items: [] } })).toBe("Loading NPCs…");
    expect(problem("/mute Bart", { ...WORLD, muteTarget: undefined })).toBe("Loading NPCs…");
    expect(problem("/where Saltmarsh", { ...WORLD, map: { state: "error", items: [] } })).toBe(
      "Couldn't load the maps.",
    );
  });
});

describe("accepted completions", () => {
  const twins: Lookup = {
    ...WORLD,
    muteTarget: { state: "ready", items: [BART, { id: "a-bart-2", label: "Bart" }, ZOE] },
  };

  it("a binding for the token wins over the name", () => {
    const { bound } = read("/mute Bart", twins, { npc: { id: "a-bart-2", label: "Bart", text: "Bart" } }).analysis;
    expect(bound).toMatchObject({ state: "ready", invocation: { agentId: "a-bart-2" } });
  });

  it("is dropped once the token text changes", () => {
    const { bound } = read("/mute Zoë", twins, { npc: { id: "a-bart-2", label: "Bart", text: "Bart" } }).analysis;
    expect(bound).toMatchObject({ state: "ready", invocation: { agentId: ZOE.id } });
  });

  it("holds for a quoted token and a keyed one", () => {
    const oldBarts: Lookup = { ...WORLD, puppet: { state: "ready", items: [OLD_BART, { id: "x1", label: "Old Bart" }] } };
    const quoted = read('/say "Old Bart" hi', oldBarts, { as: { id: "x1", label: "Old Bart", text: '"Old Bart"' } });
    expect(quoted.analysis.bound).toMatchObject({ state: "ready", invocation: { agentId: "x1", text: "hi" } });
    const barts: Lookup = { ...WORLD, puppet: { state: "ready", items: [BART, { id: "x2", label: "Bart" }] } };
    const keyed = read("/say as:Bart hi", barts, { as: { id: "x2", label: "Bart", text: "Bart" } });
    expect(keyed.analysis.bound).toMatchObject({ state: "ready", invocation: { agentId: "x2" } });
  });

  // What was accepted is an id from a list. Once that list is there and no
  // longer holds the id — the NPC was deleted and made anew, the pin belongs
  // to another map — the name is read again, as if nothing had been accepted.
  it("is not trusted once the list no longer holds what was accepted", () => {
    const gone = { npc: { id: "a-bart-deleted", label: "Bart", text: "Bart" } };
    expect(read("/mute Bart", WORLD, gone).analysis.bound).toMatchObject({
      state: "ready",
      invocation: { agentId: BART.id },
    });
    // Two of that name and the accepted one is neither: the GM is asked again.
    expect(read("/mute Bart", twins, gone).analysis.bound).toMatchObject({
      state: "problem",
      message: "More than one NPC matches “Bart”: pick one.",
    });
    // A pin accepted on another map is not sent with this one.
    const otherMap = { at: { id: "p-other-docks", label: "Docks", text: "Docks" } };
    expect(read("/where Saltmarsh Docks", WORLD, otherMap).analysis.bound).toMatchObject({
      state: "ready",
      invocation: { mapId: SALTMARSH.id, pinId: DOCKS.id },
    });
  });

  it("is kept while the list it came from is not there to check against", () => {
    const loading: Lookup = { ...WORLD, muteTarget: { state: "loading", items: [] } };
    const { bound } = read("/mute Bart", loading, { npc: { id: "a-bart-2", label: "Bart", text: "Bart" } }).analysis;
    expect(bound).toMatchObject({ state: "ready", invocation: { agentId: "a-bart-2", name: "Bart" } });
  });
});

describe("keywords and quoting", () => {
  it("a bare none is the keyword: off the map", () => {
    expect(ready("/where none")).toEqual({ action: "where", mapId: "", mapName: "", pinId: "", pinLabel: "" });
  });

  it('a quoted "none" is the map called none', () => {
    expect(ready('/where "none"')).toMatchObject({ mapId: NONE_MAP.id, mapName: "none" });
  });

  it("refuses a pin after none", () => {
    expect(problem("/where none Docks")).toBe("“Docks” does not belong here.");
  });
});

describe("free text", () => {
  it("is kept verbatim: inner spacing stays, the ends are trimmed", () => {
    expect(ready("/say Bart   two  spaces   here  ")).toMatchObject({ text: "two  spaces   here" });
  });

  it("reads no key inside positional text", () => {
    expect(ready("/say Bart tell them as:Zoe is here")).toMatchObject({
      agentId: BART.id,
      text: "tell them as:Zoe is here",
    });
    expect(ready("/search query:dragon as:x")).toEqual({ action: "search", query: "dragon as:x" });
  });

  it("works in Discord's keyed order", () => {
    expect(ready("/say text:Hello there as:Old Bart")).toEqual({
      action: "say",
      agentId: OLD_BART.id,
      name: "Old Bart",
      text: "Hello there",
    });
  });

  it("refuses 1001 characters with the count, and takes 1000", () => {
    expect(problem(`/say Bart ${"x".repeat(1001)}`)).toBe("That is 1001 characters. 1000 is the most.");
    expect(ready(`/say Bart ${"x".repeat(1000)}`)).toMatchObject({ action: "say" });
    expect(problem(`/direct Bart ${"y".repeat(1001)}`)).toBe("That is 1001 characters. 1000 is the most.");
  });

  it("counts characters the way the server does", () => {
    expect(textLength("añ🎲")).toBe(3);
  });

  it("is missing when nothing follows the name", () => {
    const b = incomplete("/say Bart");
    expect(b.missing.name).toBe("text");
    expect(b.partial).toEqual({ as: BART.id });
  });
});

describe("/direct", () => {
  it("sets a note until cleared by default", () => {
    expect(ready("/direct Bart lies about the key")).toEqual({
      action: "direct",
      agentId: BART.id,
      name: "Bart",
      note: "lies about the key",
      turns: 0,
    });
  });

  it("reads turns: directly after the target", () => {
    expect(ready("/direct Bart turns:3 lies about the key")).toMatchObject({ note: "lies about the key", turns: 3 });
  });

  it("reads turns: as the last token of the line", () => {
    expect(ready("/direct Bart lies about the key turns:3")).toMatchObject({ note: "lies about the key", turns: 3 });
  });

  it("leaves turns: in the middle of a note alone", () => {
    expect(ready("/direct Bart count turns:3 aloud")).toMatchObject({ note: "count turns:3 aloud", turns: 0 });
  });

  it("refuses 26 and -1 turns", () => {
    expect(problem("/direct Bart lie turns:26")).toBe("turns: takes a whole number from 0 to 25.");
    expect(problem("/direct Bart lie turns:-1")).toBe("turns: takes a whole number from 0 to 25.");
    expect(problem("/direct Bart turns:x lie")).toBe("turns: takes a whole number from 0 to 25.");
    expect(ready("/direct Bart lie turns:25")).toMatchObject({ turns: 25 });
  });

  it("clears with off or clear", () => {
    expect(ready("/direct Bart off")).toMatchObject({ note: "", turns: 0 });
    expect(ready("/direct Bart CLEAR")).toMatchObject({ note: "", turns: 0 });
    // Clearing has no duration.
    expect(ready("/direct Bart off turns:3")).toMatchObject({ note: "", turns: 0 });
  });

  it("is incomplete without a note, and hands the form the target only", () => {
    const b = incomplete("/direct Bart");
    expect(b.missing.name).toBe("note");
    expect(b.partial).toEqual({ as: BART.id });
    expect(incomplete("/direct Bart turns:3").partial).toEqual({ as: BART.id, turns: "3" });
  });

  it("never puts the note into what a form is opened with", () => {
    const { bound } = read("/direct note:lies").analysis;
    expect(bound.state).toBe("incomplete");
    expect(JSON.stringify(bound)).not.toContain("lies");
  });

  it("takes a target with no voice", () => {
    const { bound, blocked } = read("/direct Whisper stay silent").analysis;
    expect(bound).toMatchObject({ state: "ready", invocation: { agentId: MUTE_NPC.id } });
    expect(blocked).toBeNull();
  });
});

describe("blocked targets", () => {
  it("binds a voiceless NPC for /say and says why it cannot speak", () => {
    const { bound, blocked } = read("/say Whisper hello").analysis;
    expect(bound.state).toBe("ready");
    expect(blocked).toBe("No voice picked");
  });

  it("blocks a stand-in that is not ready only when switching it on", () => {
    expect(read("/standin Thorn").analysis.blocked).toBe("No consent");
    const off = read("/standin Thorn off").analysis;
    expect(off.blocked).toBeNull();
    expect(off.bound).toMatchObject({ state: "ready", invocation: { characterId: THORN.id, active: false } });
  });
});

describe("the other shapes", () => {
  it("/roll takes NdM with N optional", () => {
    expect(ready("/roll 2d6")).toEqual({ action: "roll", expression: "2d6" });
    expect(ready("/roll D20")).toEqual({ action: "roll", expression: "d20" });
    expect(ready("/roll dice:3d8")).toEqual({ action: "roll", expression: "3d8" });
  });

  it("/roll hints at a bad shape and at bounds", () => {
    expect(problem("/roll 2x6")).toBe("Can't roll “2x6”. Use NdM, like 2d6 or d20.");
    expect(problem("/roll 500d6")).toBe("Roll 1 to 100 dice with 2 to 1000 sides.");
    expect(problem("/roll 2d1")).toBe("Roll 1 to 100 dice with 2 to 1000 sides.");
    expect(problem("/roll 0d6")).toBe("Roll 1 to 100 dice with 2 to 1000 sides.");
    expect(problem("/roll 2d6 3d8")).toBe("“3d8” does not belong here.");
    expect(incomplete("/roll ").missing.name).toBe("dice");
  });

  it("diceProblem mirrors the Dice Tool's bounds", () => {
    expect(diceProblem("100d1000")).toBeNull();
    expect(diceProblem("d2")).toBeNull();
    expect(diceProblem("101d6")).toBe("range");
    expect(diceProblem("1d1001")).toBe("range");
    expect(diceProblem("1d6+2")).toBe("invalid");
    expect(diceProblem("")).toBe("invalid");
  });

  it("/where takes a map and an optional pin, positional or keyed", () => {
    expect(ready("/where Saltmarsh")).toEqual({
      action: "where",
      mapId: SALTMARSH.id,
      mapName: "Saltmarsh",
      pinId: "",
      pinLabel: "",
    });
    expect(ready("/where Saltmarsh Docks")).toMatchObject({ mapId: SALTMARSH.id, pinId: DOCKS.id, pinLabel: "Docks" });
    expect(ready("/where Saltmarsh at:Docks")).toMatchObject({ pinId: DOCKS.id });
    expect(ready("/where The Undercity at:The Wicker Goat")).toMatchObject({ mapId: "m-under", pinId: "p-inn" });
    expect(problem("/where Saltmarsh Pier")).toBe("No pin called “Pier” on this map.");
    expect(incomplete("/where ").missing.name).toBe("map");
  });

  // ADR-0072: like /where, `none` ends the Scene; a Scene called none is quoted.
  it("/scene switches to a Scene by name, and ends it with none", () => {
    expect(ready("/scene The Pub")).toEqual({ action: "scene", sceneId: PUB.id, name: "The Pub" });
    expect(ready("/scene the pub")).toMatchObject({ sceneId: PUB.id });
    expect(ready("/scene none")).toEqual({ action: "scene", sceneId: "", name: "" });
    expect(problem("/scene The Moon")).toBe("No scene called “The Moon”.");
    expect(incomplete("/scene ").missing.name).toBe("scene");
  });

  it("/standin switches on, and off with the flag", () => {
    expect(ready("/standin Mira")).toEqual({ action: "standin", characterId: MIRA.id, name: "Mira", active: true });
    expect(ready("/standin Mira off")).toMatchObject({ active: false });
    expect(incomplete("/standin ").missing.name).toBe("character");
  });

  it("/mute mutes, and unmutes with off", () => {
    expect(ready("/mute Old Bart")).toEqual({ action: "mute", agentId: OLD_BART.id, name: "Old Bart", muted: true });
    expect(ready("/glyphoxa mute Old Bart off")).toMatchObject({ agentId: OLD_BART.id, muted: false });
    expect(problem("/mute Bart loudly")).toBe("“loudly” does not belong here.");
  });

  it("/muteall takes only the flag", () => {
    expect(ready("/muteall ")).toEqual({ action: "muteall", muted: true });
    expect(ready("/muteall off")).toEqual({ action: "muteall", muted: false });
    expect(problem("/muteall now")).toBe("“now” does not belong here.");
  });

  it("/use takes a campaign", () => {
    expect(ready("/use Saltmarsh Nights")).toEqual({ action: "use", campaignId: "c2", name: "Saltmarsh Nights" });
  });

  it("/start takes an optional voice channel", () => {
    expect(ready("/start ")).toEqual({ action: "start", channelId: "" });
    expect(ready("/start The Tavern")).toEqual({ action: "start", channelId: TAVERN.id });
    expect(ready("/start channel:War-Room")).toEqual({ action: "start", channelId: "v-war" });
    expect(problem("/start Cellar")).toBe("No voice channel called “Cellar”.");
  });

  it("/end and its alias take nothing", () => {
    expect(ready("/end ")).toEqual({ action: "end" });
    expect(ready("/stop ")).toEqual({ action: "end" });
    expect(problem("/end now")).toBe("“now” does not belong here.");
  });

  it("/search takes the query verbatim", () => {
    expect(ready('/search the "black dragon"')).toEqual({ action: "search", query: 'the "black dragon"' });
    expect(incomplete("/search ").missing.name).toBe("query");
  });
});

describe("/recap", () => {
  it("defaults to the session on screen, shown to the GM only", () => {
    expect(ready("/recap ")).toEqual({ action: "recap", sessionId: "", delivery: "me", channelId: "" });
  });

  it("reads the delivery keywords, without a session", () => {
    expect(ready("/recap aloud")).toMatchObject({ sessionId: "", delivery: "aloud" });
    expect(ready("/recap post")).toMatchObject({ sessionId: "", delivery: "post" });
    expect(ready("/recap me")).toMatchObject({ delivery: "me" });
  });

  it("accepts Discord's delivery values, positional and keyed", () => {
    expect(ready("/recap delivery:voice")).toMatchObject({ delivery: "aloud" });
    expect(ready("/recap delivery:text")).toMatchObject({ delivery: "post" });
    expect(ready("/recap voice")).toMatchObject({ delivery: "aloud" });
    expect(problem("/recap delivery:fax")).toBe("“fax” is no delivery. Use me, aloud or post.");
  });

  it("reads latest and a named session", () => {
    expect(ready("/recap latest aloud")).toMatchObject({ sessionId: "latest", delivery: "aloud" });
    expect(ready('/recap "Aug 3, 19:30" post')).toMatchObject({ sessionId: SESSION_OLD.id, delivery: "post" });
    expect(problem("/recap yesterday")).toBe("No finished session called “yesterday”.");
  });

  it("takes in: with post only", () => {
    expect(ready("/recap post in:#general")).toMatchObject({ delivery: "post", channelId: GENERAL.id });
    expect(ready("/recap post in:general")).toMatchObject({ channelId: GENERAL.id });
    expect(ready("/recap in:#general post")).toMatchObject({ delivery: "post", channelId: GENERAL.id });
    expect(problem("/recap aloud in:#general")).toBe("in: only goes with post.");
    expect(problem("/recap post in:#nope")).toBe("No text channel called “#nope”.");
  });
});

describe("/record (ADR-0081)", () => {
  it("binds start and stop positional or keyed", () => {
    expect(ready("/record start")).toEqual({ action: "record", mode: "start" });
    expect(ready("/record stop")).toEqual({ action: "record", mode: "stop" });
    expect(ready("/record mode:start")).toEqual({ action: "record", mode: "start" });
    expect(ready("/record mode:stop")).toEqual({ action: "record", mode: "stop" });
  });

  it("reports missing or invalid mode", () => {
    expect(incomplete("/record ").missing.name).toBe("mode");
    expect(problem("/record pause")).toBe("Use “start” or “stop”, not “pause”.");
  });
});

describe("exactMatches", () => {
  it("compares folded, with inner space collapsed, and never matches nothing", () => {
    expect(exactMatches([OLD_BART], "old   bart")).toEqual([OLD_BART]);
    expect(exactMatches([OLD_BART], "")).toEqual([]);
    expect(exactMatches([BART], "Bartholomew the Bold")).toEqual([BART]);
  });
});

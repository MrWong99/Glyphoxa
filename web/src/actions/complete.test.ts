import { describe, expect, it } from "vitest";

import type { ActionEnv } from "./availability";
import { analyze } from "./bind";
import { MAX_COMPLETIONS, historyLine, lineAfterRun, quoteLabel, suggest } from "./complete";
import { parseLine } from "./parse";
import { actionById } from "./registry";
import { GUEST, IDLE, LIVE, LIVE_ELSEWHERE, WORLD, read, tDe, tEn } from "./testKit";
import type { ActionRow, Bindings, CompletionRow, Entity, Lookup, RunRow } from "./types";

function rowsFor(
  text: string,
  env: ActionEnv = LIVE,
  lookup: Lookup = WORLD,
  opts: { caretAtEnd?: boolean; bindings?: Bindings } = {},
): ActionRow[] {
  const parsed = parseLine(text);
  const analysis = parsed.def ? analyze(parsed.def, parsed, lookup, opts.bindings ?? {}, tEn) : null;
  return suggest(parsed, analysis, lookup, env, tEn, { caretAtEnd: opts.caretAtEnd });
}

const actionNames = (rows: ActionRow[]) => rows.flatMap((r) => (r.kind === "action" ? [r.def.id] : []));
const completions = (rows: ActionRow[]) => rows.filter((r): r is CompletionRow => r.kind === "completion");
const labels = (rows: ActionRow[]) => completions(rows).map((r) => r.entity.label);
const runOf = (rows: ActionRow[]) => rows.find((r): r is RunRow => r.kind === "run");
const kinds = (rows: ActionRow[]) => rows.map((r) => r.kind);

/** What accepting a completion turns the line into. */
const accept = (text: string, row: CompletionRow) => text.slice(0, row.start) + row.insert + text.slice(row.end);

describe("name completion", () => {
  it("lists all fifteen for a bare slash", () => {
    const rows = rowsFor("/");
    expect(rows).toHaveLength(15);
    expect(kinds(rows).every((k) => k === "action")).toBe(true);
  });

  it("lists them for an empty line too (the Action bar opens its list on ArrowDown)", () => {
    expect(rowsFor("")).toHaveLength(15);
  });

  it("puts the usable ones first and keeps the others, with their reason", () => {
    const rows = rowsFor("/", IDLE);
    expect(actionNames(rows)).toEqual([
      "roll",
      "use",
      "start",
      "recap",
      "search",
      "say",
      "direct",
      "where",
      "scene",
      "clip",
      "record",
      "standin",
      "end",
      "mute",
      "muteall",
    ]);
    const say = rows.find((r) => r.kind === "action" && r.def.id === "say");
    expect(say).toMatchObject({ availability: { ok: false, reason: "Needs a live session." } });
  });

  it("filters by name prefix", () => {
    expect(actionNames(rowsFor("/mu"))).toEqual(["mute", "muteall"]);
    // Names and aliases that begin with it (stop is an alias of end); record
    // matches via its translated title ("Record session"); start is last
    // because a session is already live.
    expect(actionNames(rowsFor("/s"))).toEqual(["say", "scene", "standin", "end", "search", "record", "start"]);
    // From three letters on, a name that contains it counts too.
    expect(actionNames(rowsFor("/all"))).toEqual(["muteall"]);
    expect(actionNames(rowsFor("/s", IDLE)).slice(0, 2)).toEqual(["start", "search"]);
  });

  it("ranks an exact name before a longer one", () => {
    expect(actionNames(rowsFor("/mute"))).toEqual(["mute", "muteall"]);
  });

  it("filters by alias", () => {
    expect(actionNames(rowsFor("/sto"))).toEqual(["end"]);
  });

  it("filters by the translated title", () => {
    expect(actionNames(rowsFor("/campaign"))).toEqual(["use"]);
    const parsed = parseLine("/würf");
    expect(actionNames(suggest(parsed, null, WORLD, LIVE, tDe))).toEqual(["roll"]);
  });

  it("offers the /glyphoxa family while that prefix is typed, and everything after it", () => {
    expect(actionNames(rowsFor("/glyph")).sort()).toEqual(
      ["use", "start", "end", "mute", "muteall", "recap", "search"].sort(),
    );
    expect(rowsFor("/glyphoxa ")).toHaveLength(15);
    expect(actionNames(rowsFor("/glyphoxa re"))).toEqual(["record", "recap"]);
  });

  it("completes and labels /record start and /record stop (ADR-0081)", () => {
    const blank = rowsFor("/record ");
    expect(labels(blank)).toEqual(["start", "stop"]);
    expect(kinds(blank)).toEqual(["completion", "completion", "run"]);

    const partial = rowsFor("/record st");
    expect(labels(partial)).toEqual(["start", "stop"]);
    expect(accept("/record st", completions(partial)[0]!)).toBe("/record start ");

    const startRun = runOf(rowsFor("/record start"));
    expect(startRun?.bound).toEqual({ state: "ready", invocation: { action: "record", mode: "start" } });
    expect(startRun?.label).toBe("Start recording the session");

    const stopRun = runOf(rowsFor("/record stop"));
    expect(stopRun?.bound).toEqual({ state: "ready", invocation: { action: "record", mode: "stop" } });
    expect(stopRun?.label).toBe("Stop and save the recording");
  });

  it("binds /clip with default or explicit 15-120 seconds (#694)", () => {
    const defRun = runOf(rowsFor("/clip "));
    expect(defRun?.bound).toEqual({ state: "ready", invocation: { action: "clip", seconds: 0 } });
    expect(defRun?.label).toBe("Clip the last 45 seconds");

    const explicit = runOf(rowsFor("/clip 60"));
    expect(explicit?.bound).toEqual({ state: "ready", invocation: { action: "clip", seconds: 60 } });
    expect(explicit?.label).toBe("Clip the last 60 seconds");

    const keyed = runOf(rowsFor("/clip seconds:90"));
    expect(keyed?.bound).toEqual({ state: "ready", invocation: { action: "clip", seconds: 90 } });

    const tooShort = runOf(rowsFor("/clip 5"));
    expect(tooShort?.bound.state).toBe("problem");

    const tooLong = runOf(rowsFor("/clip 200"));
    expect(tooLong?.bound.state).toBe("problem");
  });

  it("says so when nothing is called that", () => {
    expect(rowsFor("/frobnicate")).toEqual([{ kind: "state", text: "No table action is called “/frobnicate”." }]);
  });

  it("an action that needs nothing runs from its bare name", () => {
    const rows = rowsFor("/end");
    expect(rows[0]).toMatchObject({ kind: "run", label: "End the session", bound: { state: "ready" } });
    expect(actionNames(rows)).toEqual([]);
    const idle = rowsFor("/stop", IDLE);
    expect(idle[0]).toMatchObject({ kind: "run", availability: { ok: false, reason: "Needs a live session." } });
  });

  it("an action that needs an argument is completed first", () => {
    expect(kinds(rowsFor("/mute"))).toEqual(["action", "action"]);
  });

  it("a Campaign Guest gets no row", () => {
    expect(rowsFor("/", GUEST)).toEqual([]);
    expect(rowsFor("/roll 2d6", GUEST)).toEqual([]);
  });
});

describe("the run row", () => {
  it("says what Enter does", () => {
    expect(runOf(rowsFor("/roll 2d6"))?.label).toBe("Roll 2d6");
    expect(runOf(rowsFor("/say Bart Hello there"))?.label).toBe("Say as Bart: “Hello there”");
    expect(runOf(rowsFor("/where Saltmarsh Docks"))?.label).toBe("Move the party to Saltmarsh, at Docks");
    expect(runOf(rowsFor("/where none"))?.label).toBe("Take the party off the map");
    expect(runOf(rowsFor("/scene The Pub"))?.label).toBe("Switch to the scene The Pub");
    expect(runOf(rowsFor("/scene none"))?.label).toBe("End the scene");
    expect(runOf(rowsFor("/standin Mira off"))?.label).toBe("Switch Mira's stand-in off");
    expect(runOf(rowsFor("/mute Bart off"))?.label).toBe("Unmute Bart");
    expect(runOf(rowsFor("/muteall "))?.label).toBe("Mute all NPCs");
    expect(runOf(rowsFor("/start The Tavern", IDLE))?.label).toBe("Start the session in The Tavern");
    expect(runOf(rowsFor("/start ", IDLE))?.label).toBe("Start the session");
    expect(runOf(rowsFor("/recap post"))?.label).toBe("Post a recap to Discord…");
    expect(runOf(rowsFor("/search dragon"))?.label).toBe("Search the transcripts for “dragon”");
    expect(runOf(rowsFor("/use Citadel"))?.label).toBe("Switch to Citadel");
  });

  it("never repeats a directive's note", () => {
    const rows = rowsFor("/direct Bart bluffs about the key turns:3");
    expect(runOf(rows)?.label).toBe("Direct Bart for 3 replies");
    expect(runOf(rowsFor("/direct Bart bluffs about the key"))?.label).toBe("Direct Bart until you clear it");
    expect(runOf(rowsFor("/direct Bart bluffs turns:1"))?.label).toBe("Direct Bart for 1 reply");
    expect(runOf(rowsFor("/direct Bart off"))?.label).toBe("Clear Bart's direction");
    expect(JSON.stringify(rows.map((r) => (r.kind === "run" ? r.label : r)))).not.toContain("bluff");
  });

  it("clips a long line it quotes", () => {
    const label = runOf(rowsFor(`/say Bart ${"a".repeat(200)}`))?.label ?? "";
    expect(label.length).toBeLessThan(90);
    expect(label).toContain("…");
  });

  it("offers the form for an incomplete form-backed action", () => {
    const run = runOf(rowsFor("/say Bart"));
    expect(run).toMatchObject({ label: "Open the Say form", bound: { state: "incomplete", partial: { as: "a-bart" } } });
    expect(run?.def.form).toBe("say");
  });

  it("shows the usage for an incomplete action without a form", () => {
    expect(runOf(rowsFor("/mute "))?.label).toBe("Not complete yet: /mute ‹NPC› [off]");
  });

  it("states the problem", () => {
    expect(runOf(rowsFor("/roll 2x6"))?.label).toBe("Can't roll “2x6”. Use NdM, like 2d6 or d20.");
  });

  it("is listed with its reason when the action cannot run", () => {
    expect(runOf(rowsFor("/say Bart hi", IDLE))).toMatchObject({
      bound: { state: "ready" },
      availability: { ok: false, reason: "Needs a live session." },
    });
    expect(runOf(rowsFor("/mute Bart", LIVE_ELSEWHERE))?.availability).toMatchObject({
      ok: false,
      reason: "The session is running in another campaign.",
    });
  });

  it("a recap read aloud needs the live session, a shown one does not", () => {
    expect(runOf(rowsFor("/recap aloud", IDLE))?.availability).toMatchObject({ ok: false });
    expect(runOf(rowsFor("/recap aloud", LIVE))?.availability).toEqual({ ok: true });
    expect(runOf(rowsFor("/recap ", IDLE))?.availability).toEqual({ ok: true });
  });

  it("states why a blocked target cannot be used", () => {
    expect(runOf(rowsFor("/say Whisper hello"))?.availability).toEqual({ ok: false, reason: "No voice picked" });
    expect(runOf(rowsFor("/standin Thorn"))?.availability).toEqual({ ok: false, reason: "No consent" });
    expect(runOf(rowsFor("/standin Thorn off"))?.availability).toEqual({ ok: true });
    expect(runOf(rowsFor("/direct Whisper hush"))?.availability).toEqual({ ok: true });
  });
});

describe("value completion", () => {
  it("offers every value for an empty required slot, before the run row", () => {
    const rows = rowsFor("/mute ");
    expect(labels(rows)).toEqual(["Bart", "Old Bart", "Zoë"]);
    expect(kinds(rows)).toEqual(["completion", "completion", "completion", "run"]);
  });

  it("ranks exact, then prefix, then substring", () => {
    const lookup: Lookup = {
      ...WORLD,
      muteTarget: {
        state: "ready",
        items: [
          { id: "1", label: "Sir Bartleby" },
          { id: "2", label: "Bartender" },
          { id: "3", label: "Bart" },
          { id: "4", label: "Zoë", aliases: ["the bart-maid"] },
          { id: "5", label: "Mo" },
        ],
      },
    };
    // Two Barts would be ambiguous; here "bart" is exact for one, so it binds —
    // and the list offers what else begins with or contains it.
    expect(labels(rowsFor("/mute bart", LIVE, lookup))).toEqual(["Bartender", "Sir Bartleby", "Zoë"]);
    // Unresolved: the exact one would lead, were there one.
    expect(labels(rowsFor("/mute bar", LIVE, lookup))).toEqual(["Bartender", "Bart", "Sir Bartleby", "Zoë"]);
    const twins: Lookup = {
      ...lookup,
      muteTarget: { state: "ready", items: [...lookup.muteTarget!.items, { id: "6", label: "Bart" }] },
    };
    expect(labels(rowsFor("/mute bart", LIVE, twins)).slice(0, 3)).toEqual(["Bart", "Bart", "Bartender"]);
  });

  it("puts completions first while the end token is unresolved, the run row first once it is", () => {
    expect(kinds(rowsFor("/mute Ba"))).toEqual(["completion", "completion", "run"]);
    expect(kinds(rowsFor("/mute Bart"))).toEqual(["run", "completion"]);
    expect(labels(rowsFor("/mute Bart"))).toEqual(["Old Bart"]);
  });

  it("completes a name of several words typed bare", () => {
    const text = "/say Old Ba";
    const rows = rowsFor(text);
    expect(labels(rows)).toEqual(["Old Bart"]);
    expect(accept(text, completions(rows)[0])).toBe('/say "Old Bart" ');
  });

  it("completes inside an open quote", () => {
    const text = '/mute "Old B';
    const rows = rowsFor(text);
    expect(labels(rows)).toEqual(["Old Bart"]);
    expect(accept(text, completions(rows)[0])).toBe('/mute "Old Bart" ');
  });

  it("keeps the key when the slot is keyed", () => {
    const text = "/say as:Zo";
    const rows = rowsFor(text);
    expect(accept(text, completions(rows)[0])).toBe("/say as:Zoë ");
  });

  it("caps the list at eight values", () => {
    const many: Entity[] = Array.from({ length: 20 }, (_, n) => ({ id: `n${n}`, label: `Npc${n}` }));
    const rows = rowsFor("/mute ", LIVE, { ...WORLD, muteTarget: { state: "ready", items: many } });
    expect(completions(rows)).toHaveLength(MAX_COMPLETIONS);
    expect(MAX_COMPLETIONS).toBe(8);
  });

  it("flags a blocked value and still offers it", () => {
    const whisper = completions(rowsFor("/say Whi"))[0];
    expect(whisper.entity).toMatchObject({ label: "Whisper", blocked: "No voice picked" });
  });

  it("offers a value only for the token at the end of the line", () => {
    expect(kinds(rowsFor("/mute Ba", LIVE, WORLD, { caretAtEnd: false }))).toEqual(["run"]);
    // Text after the name: the name is no longer at the end, so nothing is offered for it.
    expect(labels(rowsFor("/say Bort hello there"))).toEqual([]);
  });

  it("offers the keyword of a slot first, with what it does", () => {
    const rows = rowsFor("/where ");
    expect(completions(rows)[0].entity).toEqual({
      id: "keyword:none",
      label: "none",
      hint: "Take the party off the map",
    });
    expect(labels(rows)).toEqual(["none", "Saltmarsh", "The Undercity", "none"]);
  });

  // ADR-0072: the Scenes complete like the maps, `none` first; the live one is marked.
  it("offers the Scenes after the keyword that ends one", () => {
    const rows = rowsFor("/scene ");
    expect(completions(rows)[0].entity).toEqual({
      id: "keyword:none",
      label: "none",
      hint: "End the scene: every NPC is present again",
    });
    expect(labels(rows)).toEqual(["none", "The Pub", "The Shop"]);
    expect(labels(rowsFor("/scene pu"))).toEqual(["The Pub"]);
    expect(completions(rowsFor("/scene sh"))[0].entity.hint).toBe("Active now");
  });

  it("quotes a label with a space or one that reads as a keyword", () => {
    const where = actionById("where");
    expect(quoteLabel("Saltmarsh", where)).toBe("Saltmarsh");
    expect(quoteLabel("The Undercity", where)).toBe('"The Undercity"');
    expect(quoteLabel("none", where)).toBe('"none"');
    expect(quoteLabel("None", where)).toBe('"None"');
    expect(quoteLabel('The "Rusty" Anchor', where)).toBe('"The \\"Rusty\\" Anchor"');
    expect(quoteLabel("at:home", where)).toBe('"at:home"');
    expect(quoteLabel("aloud", actionById("recap"))).toBe('"aloud"');
    expect(quoteLabel("#general", actionById("recap"))).toBe("#general");
  });

  it("what is inserted binds back to the thing it names", () => {
    const text = "/where ";
    const rows = completions(rowsFor(text));
    const keyword = accept(text, rows[0]);
    expect(read(keyword).analysis.bound).toMatchObject({ state: "ready", invocation: { mapId: "" } });
    const mapNamedNone = accept(text, rows[3]);
    expect(mapNamedNone).toBe('/where "none" ');
    expect(read(mapNamedNone).analysis.bound).toMatchObject({ state: "ready", invocation: { mapId: "m-none" } });
    const undercity = accept(text, rows[2]);
    expect(read(undercity).analysis.bound).toMatchObject({ state: "ready", invocation: { mapId: "m-under" } });
  });

  it("offers the flag after its target, and completes it while typed", () => {
    expect(labels(rowsFor("/mute Bart "))).toEqual(["off"]);
    expect(kinds(rowsFor("/mute Bart "))).toEqual(["run", "completion"]);
    const text = "/standin Mira o";
    const rows = rowsFor(text);
    expect(kinds(rows)).toEqual(["completion", "run"]);
    expect(accept(text, completions(rows)[0])).toBe("/standin Mira off ");
  });

  it("offers the pins of the chosen map, and the delivery words of a recap", () => {
    expect(labels(rowsFor("/where Saltmarsh "))).toEqual(["Docks", "The Wicker Goat"]);
    expect(labels(rowsFor("/recap "))).toEqual(["latest", "me", "aloud", "post", "Aug 3, 19:30"]);
    expect(labels(rowsFor("/recap al"))).toEqual(["aloud"]);
    expect(labels(rowsFor("/recap post in:"))).toEqual([]);
    expect(labels(rowsFor("/recap post in:#g"))).toEqual(["#general"]);
  });

  it("offers off for a directive, after the run row, and never clear", () => {
    const rows = rowsFor("/direct Bart ");
    expect(kinds(rows)).toEqual(["run", "completion"]);
    expect(labels(rows)).toEqual(["off"]);
    expect(labels(rowsFor("/direct Bart o"))).toEqual(["off"]);
    expect(labels(rowsFor("/direct Bart off"))).toEqual([]);
    expect(labels(rowsFor("/direct Bart c"))).toEqual([]);
  });

  it("says a list is loading, or could not be loaded", () => {
    const loading = rowsFor("/mute ", LIVE, { ...WORLD, muteTarget: { state: "loading", items: [] } });
    expect(loading).toContainEqual({ kind: "state", text: "Loading NPCs…" });
    const idle = rowsFor("/mute Ba", LIVE, { ...WORLD, muteTarget: undefined });
    expect(idle).toContainEqual({ kind: "state", text: "Loading NPCs…" });
    const failed = rowsFor("/where ", LIVE, { ...WORLD, map: { state: "error", items: [] } });
    expect(failed).toContainEqual({ kind: "state", text: "Couldn't load the maps." });
    // The keyword still works without the list.
    expect(labels(failed)).toEqual(["none"]);
  });

  it("says when there is nothing to pick from", () => {
    const rows = rowsFor("/standin ", LIVE, { ...WORLD, character: { state: "ready", items: [] } });
    expect(rows).toContainEqual({ kind: "state", text: "No characters to pick from yet." });
  });
});

describe("history and the line after a run", () => {
  const history = (text: string) => {
    const { parsed, analysis } = read(text);
    return historyLine(parsed, analysis);
  };
  const after = (text: string) => {
    const { parsed, analysis } = read(text);
    return lineAfterRun(parsed, analysis);
  };

  it("strips what an NPC was made to say", () => {
    expect(history("/say Bart Hello there")).toBe("/say Bart ");
    expect(history('say "Old Bart" the secret')).toBe('/say "Old Bart" ');
    expect(history("/say text:the secret as:Bart")).toBe("/say as:Bart ");
  });

  it("strips a directive's note and keeps its duration", () => {
    expect(history("/direct Bart lies about the key turns:3")).toBe("/direct Bart turns:3 ");
    expect(history("/direct Bart turns:3 lies about the key")).toBe("/direct Bart turns:3 ");
    expect(history("/direct Bart lies about the key")).toBe("/direct Bart ");
    expect(history("/direct Bart off")).toBe("/direct Bart ");
    for (const line of [history("/direct Bart lies about the key turns:3"), history("/say Bart the secret")]) {
      expect(line).not.toMatch(/lies|secret/);
    }
  });

  it("keeps everything else as typed, with the slash and the alias", () => {
    expect(history("roll 2d6")).toBe("/roll 2d6");
    expect(history("/glyphoxa mute Old Bart off")).toBe("/mute Old Bart off");
    expect(history("/stop ")).toBe("/stop");
    expect(history("/where Saltmarsh at:Docks")).toBe("/where Saltmarsh at:Docks");
    expect(history("/search black dragon")).toBe("/search black dragon");
  });

  it("after a run: the target stays for Say and Direct, a roll stays as it is, the rest clears", () => {
    expect(after("/say Bart Hello there")).toBe("/say Bart ");
    expect(after("/direct Bart lies about the key turns:3")).toBe("/direct Bart ");
    expect(after("/roll 2d6")).toBeNull();
    expect(after("/search dragon")).toBeNull();
    expect(after("/mute Bart")).toBe("");
    expect(after("/end ")).toBe("");
  });
});

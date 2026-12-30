import type { MessageKey, TFunc } from "@/i18n";
import { fold } from "@/lib/fold";
import { allowed, availability, invocationAvailability, type ActionEnv } from "./availability";
import { KIND_PLURAL, deliveryOf, isEntityKind, type Analysis, type EndSlot } from "./bind";
import { ACTIONS, GLYPHOXA_SUBCOMMANDS } from "./registry";
import type {
  ActionDef,
  ActionRow,
  ArgSpec,
  Availability,
  Entity,
  Invocation,
  Lookup,
  ParsedLine,
  RunRow,
} from "./types";

// The rows a surface lists for a line — the same rows in the command palette's
// action mode and in the Session screen's Action bar. Pure.
//
//   only a name typed   the matching actions, the usable ones first
//   name complete       what Enter does (the run row) and the values that fit
//                       the argument at the end of the line
//
// A row that cannot run is LISTED, with its reason: an action a GM cannot find
// teaches nothing, one that says "Needs a live session" does.

/** At most this many values are offered for one argument. */
export const MAX_COMPLETIONS = 8;

/** The id prefix of a completion that is a keyword (`off`, `none`), not something the server holds. */
export const KEYWORD_ID = "keyword:";

// What a keyword does, said beside it. A keyword with no entry is accepted
// when typed but not offered (`clear` is `off` by another name).
const KEYWORD_HINTS: Partial<Record<string, MessageKey>> = {
  "where.none": "actions.kwWhereNone",
  "scene.none": "actions.kwSceneNone",
  "record.start": "actions.kwRecordStart",
  "record.stop": "actions.kwRecordStop",
  "direct.off": "actions.kwDirectOff",
  "standin.off": "actions.kwStandinOff",
  "mute.off": "actions.kwMuteOff",
  "muteall.off": "actions.kwMuteallOff",
  "recap.latest": "actions.kwRecapLatest",
  "recap.me": "actions.kwRecapMe",
  "recap.aloud": "actions.kwRecapAloud",
  "recap.post": "actions.kwRecapPost",
};

function norm(text: string): string {
  return fold(text).replace(/\s+/g, " ").trim();
}

// 0 exact, 1 prefix, 2 substring — over the label and the aliases; null when
// the text is nowhere in them. An empty text matches everything alike.
function matchRank(entity: Entity, typed: string): number | null {
  if (typed === "") return 0;
  let best: number | null = null;
  for (const name of [entity.label, ...(entity.aliases ?? [])]) {
    const n = norm(name);
    const rank = n === typed ? 0 : n.startsWith(typed) ? 1 : n.includes(typed) ? 2 : null;
    if (rank !== null && (best === null || rank < best)) best = rank;
  }
  return best;
}

/**
 * A label as it is typed into a line: bare when it is one plain word, quoted
 * when it has a space, a quote, looks like `key:value`, or is a word the
 * action reads as a keyword — so what is inserted always binds back to the
 * thing it names.
 */
export function quoteLabel(label: string, def: ActionDef): string {
  const lower = label.toLowerCase();
  const reserved = def.args.some(
    (a) => (a.keywords ?? []).includes(lower) || (a.kind === "delivery" && deliveryOf(lower) !== undefined),
  );
  const plain = label !== "" && !/[\s"]/.test(label) && !/^[A-Za-z]+:\S/.test(label) && !reserved;
  return plain ? label : `"${label.replace(/"/g, '\\"')}"`;
}

// The keywords a slot offers: its own, and — when it is optional — those of
// the slots after it, up to the first required one (`/recap ` offers `latest`
// and `me`, `aloud`, `post`).
function keywordChoices(def: ActionDef, slotArg: ArgSpec): { arg: ArgSpec; keyword: string }[] {
  const out: { arg: ArgSpec; keyword: string }[] = [];
  const add = (arg: ArgSpec) => {
    for (const keyword of arg.keywords ?? []) out.push({ arg, keyword });
  };
  add(slotArg);
  if (!slotArg.required && slotArg.positional) {
    const positional = def.args.filter((a) => a.positional);
    for (const arg of positional.slice(positional.indexOf(slotArg) + 1)) {
      add(arg);
      if (arg.required) break;
    }
  }
  return out;
}

function completionRows(def: ActionDef, slot: EndSlot, lookup: Lookup, t: TFunc): ActionRow[] {
  const typed = norm(slot.typed);
  const completions: ActionRow[] = [];
  const states: ActionRow[] = [];

  for (const { arg, keyword } of keywordChoices(def, slot.arg)) {
    const hint = KEYWORD_HINTS[`${def.id}.${keyword}`];
    if (!hint) continue;
    if (typed !== "" && !keyword.startsWith(typed)) continue;
    // Already typed in full: nothing to complete.
    if (typed === keyword && !slot.unresolved) continue;
    completions.push({
      kind: "completion",
      arg,
      entity: { id: `${KEYWORD_ID}${keyword}`, label: keyword, hint: t(hint) },
      insert: `${keyword} `,
      start: slot.start,
      end: slot.end,
    });
  }

  if (isEntityKind(slot.arg.kind)) {
    const what = t(KIND_PLURAL[slot.arg.kind]);
    const source = lookup[slot.arg.kind];
    if (!source || source.state === "idle" || source.state === "loading") {
      states.push({ kind: "state", text: t("actions.loading", { what }) });
    } else if (source.state === "error") {
      states.push({ kind: "state", text: t("actions.loadFailed", { what }) });
    } else {
      const ranked = source.items
        .map((entity, order) => ({ entity, order, rank: matchRank(entity, typed) }))
        .filter((r): r is { entity: Entity; order: number; rank: number } => r.rank !== null)
        // What is already bound is not offered again.
        .filter((r) => slot.unresolved || typed === "" || r.rank !== 0)
        .sort((a, b) => a.rank - b.rank || a.order - b.order);
      for (const { entity } of ranked) {
        completions.push({
          kind: "completion",
          arg: slot.arg,
          entity,
          insert: `${quoteLabel(entity.label, def)} `,
          start: slot.start,
          end: slot.end,
        });
      }
      if (source.items.length === 0 && completions.length === 0) {
        states.push({ kind: "state", text: t("actions.nothingToPick", { what }) });
      }
    }
  }
  return [...completions.slice(0, MAX_COMPLETIONS), ...states];
}

function clip(text: string, max: number): string {
  const chars = [...text];
  return chars.length <= max ? text : `${chars.slice(0, max - 1).join("")}…`;
}

// What Enter does, as a sentence. A GM Directive's note is never echoed here:
// the row may be listed in a second surface, and the note has exactly one home
// (the field it was typed into).
function readyLabel(inv: Invocation, lookup: Lookup, t: TFunc): string {
  switch (inv.action) {
    case "roll":
      return t("actions.runRoll", { expr: inv.expression });
    case "say":
      return t("actions.runSay", { name: inv.name, text: clip(inv.text, 60) });
    case "direct":
      if (inv.note === "") return t("actions.runDirectClear", { name: inv.name });
      if (inv.turns === 0) return t("actions.runDirectSticky", { name: inv.name });
      return inv.turns === 1
        ? t("actions.runDirectOne", { name: inv.name })
        : t("actions.runDirect", { name: inv.name, n: inv.turns });
    case "where":
      if (inv.mapId === "") return t("actions.runWhereNone");
      return inv.pinId === ""
        ? t("actions.runWhere", { map: inv.mapName })
        : t("actions.runWhereAt", { map: inv.mapName, pin: inv.pinLabel });
    case "scene":
      return inv.sceneId === "" ? t("actions.runSceneNone") : t("actions.runScene", { name: inv.name });
    case "clip":
      return inv.seconds > 0
        ? t("actions.runClipSeconds", { seconds: inv.seconds })
        : t("actions.runClip");
    case "record":
      return t(inv.mode === "start" ? "actions.runRecordStart" : "actions.runRecordStop");
    case "standin":
      return t(inv.active ? "actions.runStandinOn" : "actions.runStandinOff", { name: inv.name });
    case "use":
      return t("actions.runUse", { name: inv.name });
    case "start": {
      const channel = lookup.voiceChannel?.items.find((c) => c.id === inv.channelId)?.label;
      return channel ? t("actions.runStartIn", { channel }) : t("actions.runStart");
    }
    case "end":
      return t("actions.runEnd");
    case "mute":
      return t(inv.muted ? "session.muteAgent" : "session.unmuteAgent", { name: inv.name });
    case "muteall":
      return t(inv.muted ? "actions.runMuteAll" : "actions.runUnmuteAll");
    case "recap":
      return t(
        inv.delivery === "aloud"
          ? "actions.runRecapAloud"
          : inv.delivery === "post"
            ? "actions.runRecapPost"
            : "actions.runRecapMe",
      );
    case "search":
      return t("actions.runSearch", { query: clip(inv.query, 60) });
  }
}

/**
 * The run row of an action: what Enter does with the line as it stands, and
 * whether it can. `suggest` lists it; a surface that has to act on Enter while
 * the name is still being typed (`/mute` with no space yet) builds it here.
 */
export function runRow(def: ActionDef, analysis: Analysis, lookup: Lookup, env: ActionEnv, t: TFunc): RunRow {
  const { bound } = analysis;
  let label: string;
  let avail: Availability = availability(def, env, t);
  if (bound.state === "ready") {
    label = readyLabel(bound.invocation, lookup, t);
    avail = invocationAvailability(def, bound.invocation, env, t);
    if (avail.ok && analysis.blocked !== null) avail = { ok: false, reason: analysis.blocked };
  } else if (bound.state === "problem") {
    label = bound.message;
  } else if (def.form) {
    label = t("actions.openForm", { form: t(def.title) });
  } else {
    label = t("actions.pickFirst", { name: def.names[0], usage: def.usage ? t(def.usage) : "" });
  }
  return { kind: "run", def, label, bound, availability: avail };
}

// 0 exact name, 1 name prefix, 2 a word of the translated title begins with it
// (or, from three letters on, a name contains it), 3 the `/glyphoxa` family
// while that prefix is being typed; null = no match.
function nameRank(def: ActionDef, typed: string, t: TFunc): number | null {
  if (typed === "") return 0;
  if (def.names.includes(typed)) return 0;
  if (def.names.some((n) => n.startsWith(typed))) return 1;
  const want = fold(typed);
  if (fold(t(def.title)).split(/[\s-]+/).some((word) => word.startsWith(want))) return 2;
  if (typed.length >= 3 && def.names.some((n) => n.includes(typed))) return 2;
  if ("glyphoxa".startsWith(typed) && GLYPHOXA_SUBCOMMANDS.has(def.id)) return 3;
  return null;
}

function nameRows(
  parsed: ParsedLine,
  analysis: Analysis | null,
  lookup: Lookup,
  env: ActionEnv,
  t: TFunc,
): ActionRow[] {
  const typed = parsed.nameText;
  const exact = parsed.def;
  // An action with nothing required runs from its bare name: `/end` + Enter.
  const runsBare = exact !== null && analysis !== null && allowed(exact, env.can) && !exact.args.some((a) => a.required);

  const ranked = ACTIONS.filter((def) => allowed(def, env.can))
    .filter((def) => !(runsBare && def === exact))
    .map((def, order) => ({ def, order, rank: nameRank(def, typed, t), availability: availability(def, env, t) }))
    .filter((r): r is typeof r & { rank: number } => r.rank !== null)
    .sort(
      (a, b) => Number(!a.availability.ok) - Number(!b.availability.ok) || a.rank - b.rank || a.order - b.order,
    );

  const rows: ActionRow[] = ranked.map(({ def, availability: avail }) => ({
    kind: "action",
    def,
    availability: avail,
  }));
  if (runsBare) rows.unshift(runRow(exact, analysis, lookup, env, t));
  if (rows.length === 0 && typed !== "") {
    return [{ kind: "state", text: t("actions.unknownAction", { name: typed }) }];
  }
  return rows;
}

/**
 * The rows for a line. `analysis` is analyze() of the line's action — null
 * when the name is not (yet) an action. `caretAtEnd: false` means the GM is
 * editing mid-line: values are offered only for the token at the END of the
 * line, so then only the run row shows.
 *
 * A Campaign Guest gets no row at all.
 */
export function suggest(
  parsed: ParsedLine,
  analysis: Analysis | null,
  lookup: Lookup,
  env: ActionEnv,
  t: TFunc,
  opts: { caretAtEnd?: boolean } = {},
): ActionRow[] {
  if (env.can.guest) return [];
  const def = parsed.def;
  if (!def || !parsed.nameComplete || !analysis) return nameRows(parsed, analysis, lookup, env, t);
  if (!allowed(def, env.can)) return [{ kind: "state", text: t("actions.gmOnly") }];

  const run = runRow(def, analysis, lookup, env, t);
  const slot = analysis.end;
  if (opts.caretAtEnd === false || !slot) return [run];
  const completions = completionRows(def, slot, lookup, t);
  return slot.unresolved ? [...completions, run] : [run, ...completions];
}

function typedName(parsed: ParsedLine, def: ActionDef): string {
  return def.names.includes(parsed.nameText) ? parsed.nameText : def.names[0];
}

/**
 * A line as history keeps it: the action and its non-sensitive arguments only.
 * What an NPC was made to say and what a GM Directive read are never stored —
 * `/say Bart hello` is remembered as `/say Bart `, `/direct Bart lie turns:3`
 * as `/direct Bart turns:3`.
 */
export function historyLine(parsed: ParsedLine, analysis: Analysis): string {
  const def = parsed.def;
  if (!def) return "";
  const slice = (a: number, b: number) => parsed.rest.slice(a - parsed.restOffset, b - parsed.restOffset);
  const kept = analysis.spans
    .filter((s) => !s.arg.sensitive)
    .sort((a, b) => a.start - b.start)
    .map((s) => slice(s.start, s.end));
  const stripped = analysis.spans.some((s) => s.arg.sensitive);
  const line = `/${[typedName(parsed, def), ...kept].join(" ")}`;
  // The trailing space is where the next text goes.
  return stripped ? `${line} ` : line;
}

/**
 * What the line reads after the action ran: unchanged (null) for one that is
 * run again as it stands (roll, search), the target without the text for Say
 * and Direct (`/say Bart `), and empty for everything else.
 */
export function lineAfterRun(parsed: ParsedLine, analysis: Analysis): string | null {
  const def = parsed.def;
  if (!def) return "";
  if (def.keepsOpen) return null;
  if (!def.args.some((a) => a.sensitive)) return "";
  const slice = (a: number, b: number) => parsed.rest.slice(a - parsed.restOffset, b - parsed.restOffset);
  const kept = analysis.spans
    .filter((s) => !s.arg.sensitive && s.arg.positional)
    .sort((a, b) => a.start - b.start)
    .map((s) => slice(s.start, s.end));
  return `/${[typedName(parsed, def), ...kept].join(" ")} `;
}

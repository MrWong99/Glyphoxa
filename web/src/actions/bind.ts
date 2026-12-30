import type { MessageKey, TFunc } from "@/i18n";
import { fold } from "@/lib/fold";
import {
  CLIP_MAX_SECONDS,
  CLIP_MIN_SECONDS,
  DICE_MAX_COUNT,
  DICE_MAX_SIDES,
  DICE_MIN_SIDES,
  TEXT_MAX,
  TURNS_MAX,
} from "./registry";
import type {
  ActionDef,
  ArgKind,
  ArgSpec,
  Bindings,
  Bound,
  Entity,
  EntityKind,
  Invocation,
  Lookup,
  ParsedLine,
  Prefill,
  RecapDelivery,
  Token,
} from "./types";

// The binder: a parsed line plus the lists the server holds becomes an
// Invocation with ids — or says what is missing, or what is wrong. Pure.
//
// Positional arguments are bound left to right. For an argument that names a
// thing (an NPC, a map, a channel …):
//
//   1. a completion the GM accepted for that token wins (a Binding), so two
//      NPCs of one name stay distinguishable — for as long as the list still
//      holds the one that was accepted;
//   2. a keyword of the slot (`none`, `latest` …) wins over a name, for an
//      unquoted token;
//   3. a quoted token is matched as a whole, literally — `"none"` is the map
//      called none;
//   4. otherwise the LONGEST run of bare tokens that is exactly one thing's
//      name or alias is taken, so `/say Old Bart hello` binds "Old Bart";
//   5. otherwise it is reported: no such name, or more than one.
//
// Matching is exact (folded: case and diacritics do not count). Prefix and
// substring matches are for suggestions (complete.ts), never for binding.
//
// `rest` takes everything left, verbatim. In positional mode no key is read
// inside it — except a keyed-only argument as the LAST token (`turns:3`). In
// keyed mode (`text:`, `note:`, `query:`) it runs to the next valid key.

const ENTITY_KINDS: ReadonlySet<ArgKind> = new Set<ArgKind>([
  "puppet",
  "muteTarget",
  "character",
  "campaign",
  "map",
  "pin",
  "scene",
  "voiceChannel",
  "textChannel",
  "session",
]);

export function isEntityKind(kind: ArgKind): kind is EntityKind {
  return ENTITY_KINDS.has(kind);
}

const NO_MATCH: Record<EntityKind, MessageKey> = {
  puppet: "actions.noMatchNpc",
  muteTarget: "actions.noMatchNpc",
  character: "actions.noMatchCharacter",
  campaign: "actions.noMatchCampaign",
  map: "actions.noMatchMap",
  pin: "actions.noMatchPin",
  scene: "actions.noMatchScene",
  voiceChannel: "actions.noMatchVoiceChannel",
  textChannel: "actions.noMatchTextChannel",
  session: "actions.noMatchSession",
};

const AMBIGUOUS: Record<EntityKind, MessageKey> = {
  puppet: "actions.ambiguousNpc",
  muteTarget: "actions.ambiguousNpc",
  character: "actions.ambiguousCharacter",
  campaign: "actions.ambiguousCampaign",
  map: "actions.ambiguousMap",
  pin: "actions.ambiguousPin",
  scene: "actions.ambiguousScene",
  voiceChannel: "actions.ambiguousVoiceChannel",
  textChannel: "actions.ambiguousTextChannel",
  session: "actions.ambiguousSession",
};

/** What a list of each kind is called: "NPCs", "maps". */
export const KIND_PLURAL: Record<EntityKind, MessageKey> = {
  puppet: "actions.kindNpcs",
  muteTarget: "actions.kindNpcs",
  character: "actions.kindCharacters",
  campaign: "actions.kindCampaigns",
  map: "actions.kindMaps",
  pin: "actions.kindPins",
  scene: "actions.kindScenes",
  voiceChannel: "actions.kindVoiceChannels",
  textChannel: "actions.kindTextChannels",
  session: "actions.kindSessions",
};

// What `delivery` accepts: the web's words, and Discord's option values.
const DELIVERY: Readonly<Record<string, RecapDelivery>> = {
  me: "me",
  aloud: "aloud",
  voice: "aloud",
  post: "post",
  text: "post",
};

/** The delivery a word names, or undefined. */
export function deliveryOf(word: string): RecapDelivery | undefined {
  return DELIVERY[word.toLowerCase()];
}

/** The argument at the end of the line: what a completion would fill. */
export type EndSlot = {
  arg: ArgSpec;
  /** What is typed for it so far, unquoted. */
  typed: string;
  /** The span an accepted completion replaces. */
  start: number;
  end: number;
  /** Nothing usable is there yet: completions go before the run row. */
  unresolved: boolean;
};

/** Which part of the line an argument was read from. */
export type ArgSpan = { arg: ArgSpec; start: number; end: number };

export type Analysis = {
  bound: Bound;
  end: EndSlot | null;
  spans: ArgSpan[];
  /** Why the chosen target cannot be used right now, when the source says so. */
  blocked: string | null;
};

type Value =
  | { kind: "entity"; entity: Entity }
  | { kind: "keyword"; keyword: string }
  | { kind: "text"; text: string }
  | { kind: "number"; n: number };

function norm(text: string): string {
  return fold(text).replace(/\s+/g, " ").trim();
}

/** The things whose name or alias is exactly `text` (folded). */
export function exactMatches(items: readonly Entity[], text: string): Entity[] {
  const want = norm(text);
  if (want === "") return [];
  return items.filter((e) => norm(e.label) === want || (e.aliases ?? []).some((a) => norm(a) === want));
}

/** A dice expression's count and sides, or null when it is not `NdM`. */
export function diceShape(expression: string): { count: number; sides: number } | null {
  const m = /^(\d*)d(\d+)$/.exec(expression.trim().toLowerCase());
  if (!m) return null;
  return { count: m[1] === "" ? 1 : Number(m[1]), sides: Number(m[2]) };
}

/** The client's reading of a dice expression: fine, or which hint to show. The server is authoritative. */
export function diceProblem(expression: string): "invalid" | "range" | null {
  const shape = diceShape(expression);
  if (!shape) return "invalid";
  const { count, sides } = shape;
  if (count < 1 || count > DICE_MAX_COUNT || sides < DICE_MIN_SIDES || sides > DICE_MAX_SIDES) return "range";
  return null;
}

/** Characters as the server's Field Caps count them: code points. */
export function textLength(text: string): number {
  return [...text].length;
}

export function analyze(
  def: ActionDef,
  parsed: ParsedLine,
  lookup: Lookup,
  bindings: Bindings,
  t: TFunc,
): Analysis {
  const toks = parsed.tokens;
  const lineEnd = parsed.restOffset + parsed.rest.length;
  const slice = (a: number, b: number) => parsed.rest.slice(a - parsed.restOffset, b - parsed.restOffset);
  const last: Token | undefined = toks[toks.length - 1];
  // The line ends on a space: the GM has moved on to the next argument.
  const trailingSpace = !last || (!last.open && last.end < lineEnd);
  const argByName = new Map(def.args.map((a) => [a.name, a]));
  const positional = def.args.filter((a) => a.positional);

  const values: Record<string, Value> = {};
  const spans: ArgSpan[] = [];
  let problem: string | null = null;
  let end: EndSlot | null = null;
  let i = 0;

  // A key is live only until its argument is filled; after that the token is
  // ordinary text again.
  const isKey = (tok: Token | undefined): tok is Token & { key: string } =>
    tok !== undefined && tok.key !== undefined && !(tok.key in values);
  // A token read as ordinary text: a dead key keeps its `key:` prefix.
  const plain = (tok: Token) => (tok.key !== undefined ? tok.text : tok.value);
  const isQuoted = (tok: Token) => tok.quoted && tok.key === undefined;

  // A keyed-only argument may trail the line (`… turns:3`, `… in:#general`):
  // it is held back from the positional walk and read last.
  let limit = toks.length;
  let trailing: (Token & { key: string }) | null = null;
  if (last && last.key !== undefined && argByName.get(last.key)?.positional === false) {
    trailing = last as Token & { key: string };
    limit = toks.length - 1;
  }

  const laterPositional = (arg: ArgSpec) => {
    const at = positional.indexOf(arg);
    return at < 0 ? [] : positional.slice(at + 1);
  };
  const laterTakes = (arg: ArgSpec, word: string) =>
    laterPositional(arg).some((a) =>
      a.kind === "delivery" ? deliveryOf(word) !== undefined : (a.keywords ?? []).includes(word.toLowerCase()),
    );

  function takeEntity(arg: ArgSpec, idx: number): void {
    const kind = arg.kind as EntityKind;
    const tok = toks[idx];
    const viaKey = isKey(tok) && tok.key === arg.name;
    const start = viaKey ? tok.valueStart : tok.start;
    const quoted = viaKey ? tok.quoted : isQuoted(tok);
    const word = viaKey ? tok.value : plain(tok);

    const done = (value: Value, count: number, typed: string) => {
      values[arg.name] = value;
      spans.push({ arg, start: tok.start, end: toks[idx + count - 1].end });
      if (idx + count === toks.length && !trailingSpace) {
        end = { arg, typed, start, end: lineEnd, unresolved: false };
      }
      i = idx + count;
    };

    // 1. A completion the GM accepted for exactly this token. Once the list
    // is there it must still hold what was accepted: an id it no longer has
    // (the NPC was deleted and made anew, the pin is another map's) is not
    // sent — the name is read again, below. Until then the accepted id stands.
    const binding = bindings[arg.name];
    if (binding && binding.text === slice(start, tok.end)) {
      const from = lookup[kind];
      const held = from?.items.find((e) => e.id === binding.id);
      if (held || from?.state !== "ready") {
        done({ kind: "entity", entity: held ?? { id: binding.id, label: binding.label } }, 1, tok.value);
        return;
      }
    }

    // 2. A keyword of the slot.
    if (!quoted && (arg.keywords ?? []).includes(word.toLowerCase())) {
      done({ kind: "keyword", keyword: word.toLowerCase() }, 1, word);
      return;
    }

    // An optional slot steps aside for a word the next one takes (`/recap aloud`).
    if (!viaKey && !quoted && !arg.required && laterTakes(arg, word)) return;

    // The bare run this name may span.
    let run = 1;
    if (!quoted) {
      while (idx + run < limit && !isKey(toks[idx + run]) && !isQuoted(toks[idx + run])) run++;
    }
    const runText = (count: number) =>
      [word, ...toks.slice(idx + 1, idx + count).map(plain)].join(" ");
    const failed = (message: string) => {
      problem = message;
      // The unresolved text reaches the end of the line: it is what a
      // completion would replace.
      if (idx + run === toks.length) {
        end = { arg, typed: quoted ? tok.value : runText(run), start, end: lineEnd, unresolved: true };
      }
    };

    const source = lookup[kind];
    if (!source || source.state === "idle" || source.state === "loading") {
      failed(t("actions.loading", { what: t(KIND_PLURAL[kind]) }));
      return;
    }
    if (source.state === "error") {
      failed(t("actions.loadFailed", { what: t(KIND_PLURAL[kind]) }));
      return;
    }

    // 3. A quoted token, as a whole.
    if (quoted) {
      const found = exactMatches(source.items, tok.value);
      if (found.length === 1) done({ kind: "entity", entity: found[0] }, 1, tok.value);
      else failed(t(found.length === 0 ? NO_MATCH[kind] : AMBIGUOUS[kind], { text: tok.value }));
      return;
    }

    // 4. The longest run that is exactly one thing.
    let ambiguous: { text: string; count: number } | null = null;
    for (let count = run; count >= 1; count--) {
      const candidate = runText(count);
      const found = exactMatches(source.items, candidate);
      if (found.length === 1) {
        done({ kind: "entity", entity: found[0] }, count, candidate);
        return;
      }
      if (found.length > 1 && ambiguous === null) ambiguous = { text: candidate, count };
    }

    // 5. Reported. A name several things share is known exactly — where it
    // starts and where it ends — so that, and not the text after it, is what
    // a pick replaces: "pick one" comes with the ones to pick from, wherever
    // in the line the name stands (`/say Bart hello` with two Barts).
    if (ambiguous !== null) {
      problem = t(AMBIGUOUS[kind], { text: ambiguous.text });
      end = {
        arg,
        typed: ambiguous.text,
        start,
        end: toks[idx + ambiguous.count - 1].end,
        unresolved: true,
      };
      return;
    }
    // Before a free-text argument only the first word can be blamed (where
    // the name ends is unknown); otherwise the whole run, less a trailing
    // word a later slot would take (`/mute Old Brt off`).
    let blamed = run;
    if (laterPositional(arg).some((a) => a.kind === "rest")) blamed = 1;
    else while (blamed > 1 && laterTakes(arg, plain(toks[idx + blamed - 1]))) blamed--;
    failed(t(NO_MATCH[kind], { text: runText(blamed) }));
  }

  function takeRest(arg: ArgSpec, viaKey: boolean): void {
    const first = toks[i];
    const from = viaKey ? first.valueStart : first.start;
    let stop = limit;
    if (viaKey) {
      stop = i + 1;
      while (stop < limit && !isKey(toks[stop])) stop++;
    }
    const until = stop < toks.length ? toks[stop].start : lineEnd;
    const single = stop === i + 1 && !(viaKey ? first.quoted : isQuoted(first)) ? first : null;
    const word = single ? (viaKey ? single.value : plain(single)) : null;
    if (word !== null && (arg.keywords ?? []).includes(word.toLowerCase())) {
      values[arg.name] = { kind: "keyword", keyword: word.toLowerCase() };
    } else {
      values[arg.name] = { kind: "text", text: slice(from, until).trim() };
    }
    spans.push({ arg, start: first.start, end: toks[stop - 1].end });
    // One bare word at the end of the line may still become a keyword (`of` → `off`).
    if (arg.keywords && word !== null && stop === toks.length && !trailingSpace) {
      end = { arg, typed: word, start: from, end: lineEnd, unresolved: false };
    }
    i = stop;
  }

  function takeDice(arg: ArgSpec, tok: Token, viaKey: boolean): void {
    const word = viaKey ? tok.value : plain(tok);
    const bad = diceProblem(word);
    if (bad === "invalid") problem = t("actions.errDiceInvalid", { expr: word });
    else if (bad === "range") problem = t("actions.errDiceRange");
    values[arg.name] = { kind: "text", text: word.trim().toLowerCase() };
    spans.push({ arg, start: tok.start, end: tok.end });
    i++;
  }

  function takeTurns(arg: ArgSpec, tok: Token): void {
    const n = /^\d+$/.test(tok.value) ? Number(tok.value) : Number.NaN;
    if (!Number.isInteger(n) || n < 0 || n > TURNS_MAX) problem = t("actions.turnsRange", { max: TURNS_MAX });
    else values[arg.name] = { kind: "number", n };
    spans.push({ arg, start: tok.start, end: tok.end });
    i++;
  }

  function takeClipSeconds(arg: ArgSpec, tok: Token, viaKey: boolean): void {
    const word = viaKey ? tok.value : plain(tok);
    const n = /^\d+$/.test(word) ? Number(word) : Number.NaN;
    if (!Number.isInteger(n) || n < CLIP_MIN_SECONDS || n > CLIP_MAX_SECONDS) {
      problem = t("actions.clipSecondsRange", { min: CLIP_MIN_SECONDS, max: CLIP_MAX_SECONDS });
    } else {
      values[arg.name] = { kind: "number", n };
    }
    spans.push({ arg, start: tok.start, end: tok.end });
    i++;
  }

  function takeRecordMode(arg: ArgSpec, tok: Token, viaKey: boolean): void {
    const raw = viaKey ? tok.value : plain(tok);
    const quoted = viaKey ? tok.quoted : isQuoted(tok);
    const word = raw.toLowerCase();
    if (!quoted && (word === "start" || word === "stop")) {
      values[arg.name] = { kind: "keyword", keyword: word };
      spans.push({ arg, start: tok.start, end: tok.end });
      i++;
      return;
    }
    const typing = tok === last && !trailingSpace && !quoted;
    if (typing && (arg.keywords ?? []).some((k) => k.startsWith(word))) {
      end = {
        arg,
        typed: raw,
        start: viaKey ? tok.valueStart : tok.start,
        end: lineEnd,
        unresolved: true,
      };
    }
    problem = t("actions.badRecordMode", { text: raw });
    i++;
  }

  function takeDelivery(arg: ArgSpec, tok: Token, viaKey: boolean): void {
    const word = viaKey ? tok.value : plain(tok);
    const delivery = deliveryOf(word);
    if (delivery !== undefined) {
      values[arg.name] = { kind: "keyword", keyword: delivery };
      spans.push({ arg, start: tok.start, end: tok.end });
      i++;
      return;
    }
    if (viaKey) {
      problem = t("actions.badDelivery", { text: word });
      i++;
      return;
    }
    // Not consumed: it is reported as unexpected, unless it is a keyword still
    // being typed.
    partialKeyword(arg, tok, word);
  }

  function takeFlag(arg: ArgSpec, tok: Token): void {
    const word = plain(tok);
    if (!isQuoted(tok) && (arg.keywords ?? []).includes(word.toLowerCase())) {
      values[arg.name] = { kind: "keyword", keyword: word.toLowerCase() };
      spans.push({ arg, start: tok.start, end: tok.end });
      i++;
      return;
    }
    partialKeyword(arg, tok, word);
  }

  // The last token of the line is the beginning of one of the slot's keywords.
  function partialKeyword(arg: ArgSpec, tok: Token, word: string): void {
    const typing = tok === last && !trailingSpace && !isQuoted(tok);
    if (typing && (arg.keywords ?? []).some((k) => k.startsWith(word.toLowerCase()))) {
      end = { arg, typed: word, start: tok.start, end: lineEnd, unresolved: true };
    }
  }

  function takeKeyed(tok: Token & { key: string }): void {
    const arg = argByName.get(tok.key);
    if (!arg) {
      i++;
      return;
    }
    if (arg.kind === "rest") takeRest(arg, true);
    else if (arg.kind === "dice") takeDice(arg, tok, true);
    else if (arg.kind === "turns") takeTurns(arg, tok);
    else if (arg.kind === "clipSeconds") takeClipSeconds(arg, tok, true);
    else if (arg.kind === "recordMode") takeRecordMode(arg, tok, true);
    else if (arg.kind === "delivery") takeDelivery(arg, tok, true);
    else if (isEntityKind(arg.kind)) takeEntity(arg, i);
    else i++;
  }

  const drainKeys = () => {
    while (problem === null && i < limit) {
      const tok = toks[i];
      if (!isKey(tok)) break;
      takeKeyed(tok);
    }
  };

  for (const arg of positional) {
    drainKeys();
    if (problem !== null) break;
    if (arg.name in values || i >= limit) continue;
    const tok = toks[i];
    if (arg.kind === "rest") takeRest(arg, false);
    else if (arg.kind === "dice") takeDice(arg, tok, false);
    else if (arg.kind === "clipSeconds") takeClipSeconds(arg, tok, false);
    else if (arg.kind === "recordMode") takeRecordMode(arg, tok, false);
    else if (arg.kind === "flag") takeFlag(arg, tok);
    else if (arg.kind === "delivery") takeDelivery(arg, tok, false);
    else if (isEntityKind(arg.kind)) takeEntity(arg, i);
    if (problem !== null) break;
  }
  drainKeys();
  if (problem === null && trailing && i >= limit) {
    i = limit;
    limit = toks.length;
    if (isKey(trailing)) takeKeyed(trailing);
  }
  if (problem === null && i < toks.length) {
    problem = t("actions.unexpected", { text: toks[i].text });
  }

  // On a trailing space the next open slot is what a completion would fill.
  if (problem === null && end === null && trailingSpace) {
    const next = positional.find((a) => !(a.name in values));
    if (next && (isEntityKind(next.kind) || next.keywords)) {
      end = {
        arg: next,
        typed: "",
        start: lineEnd,
        end: lineEnd,
        unresolved: next.required && (isEntityKind(next.kind) || next.kind === "recordMode"),
      };
    }
  }

  const partial: Prefill = {};
  for (const arg of def.args) {
    const v = values[arg.name];
    if (!v || arg.sensitive) continue;
    partial[arg.name] =
      v.kind === "entity" ? v.entity.id : v.kind === "keyword" ? v.keyword : v.kind === "text" ? v.text : String(v.n);
  }

  if (problem !== null) {
    return { bound: { state: "problem", message: problem, partial }, end, spans, blocked: null };
  }
  const missing = def.args.find((a) => a.required && !(a.name in values));
  if (missing) {
    return { bound: { state: "incomplete", missing, partial }, end, spans, blocked: null };
  }

  const built = build(def, values, t);
  if ("problem" in built) {
    return { bound: { state: "problem", message: built.problem, partial }, end, spans, blocked: null };
  }

  // A target the source marks as unusable, where that stops the action.
  let blocked: string | null = null;
  for (const arg of def.args) {
    const v = values[arg.name];
    if (!v || v.kind !== "entity" || arg.allowBlocked || !v.entity.blocked) continue;
    // A live Stand-in can always be switched off, whatever has lapsed since.
    if (built.action === "standin" && !built.active) continue;
    blocked = v.entity.blocked;
    break;
  }
  return { bound: { state: "ready", invocation: built }, end, spans, blocked };
}

function build(def: ActionDef, values: Record<string, Value>, t: TFunc): Invocation | { problem: string } {
  const entity = (name: string): Entity | null => {
    const v = values[name];
    return v?.kind === "entity" ? v.entity : null;
  };
  const text = (name: string): string => {
    const v = values[name];
    return v?.kind === "text" ? v.text : "";
  };
  const keyword = (name: string): string | null => {
    const v = values[name];
    return v?.kind === "keyword" ? v.keyword : null;
  };
  const tooLong = (value: string) =>
    textLength(value) > TEXT_MAX ? { problem: t("actions.tooLong", { n: textLength(value), max: TEXT_MAX }) } : null;

  switch (def.id) {
    case "roll":
      return { action: "roll", expression: text("dice") };
    case "say": {
      const target = entity("as")!;
      const line = text("text");
      return tooLong(line) ?? { action: "say", agentId: target.id, name: target.label, text: line };
    }
    case "direct": {
      const target = entity("as")!;
      // `off` / `clear` is the keyword; an empty note clears too.
      const note = keyword("note") !== null ? "" : text("note");
      const turnsValue = values.turns;
      const turns = note !== "" && turnsValue?.kind === "number" ? turnsValue.n : 0;
      return tooLong(note) ?? { action: "direct", agentId: target.id, name: target.label, note, turns };
    }
    case "where": {
      const pin = entity("at");
      if (keyword("map") === "none") {
        if (pin) return { problem: t("actions.unexpected", { text: pin.label }) };
        return { action: "where", mapId: "", mapName: "", pinId: "", pinLabel: "" };
      }
      const map = entity("map")!;
      return { action: "where", mapId: map.id, mapName: map.label, pinId: pin?.id ?? "", pinLabel: pin?.label ?? "" };
    }
    case "scene": {
      if (keyword("scene") === "none") return { action: "scene", sceneId: "", name: "" };
      const scene = entity("scene")!;
      return { action: "scene", sceneId: scene.id, name: scene.label };
    }
    case "clip": {
      const sec = values.seconds;
      return { action: "clip", seconds: sec?.kind === "number" ? sec.n : 0 };
    }
    case "record":
      return { action: "record", mode: keyword("mode") as "start" | "stop" };
    case "standin": {
      const character = entity("character")!;
      return { action: "standin", characterId: character.id, name: character.label, active: keyword("off") === null };
    }
    case "use": {
      const campaign = entity("campaign")!;
      return { action: "use", campaignId: campaign.id, name: campaign.label };
    }
    case "start":
      return { action: "start", channelId: entity("channel")?.id ?? "" };
    case "end":
      return { action: "end" };
    case "mute": {
      const npc = entity("npc")!;
      return { action: "mute", agentId: npc.id, name: npc.label, muted: keyword("off") === null };
    }
    case "muteall":
      return { action: "muteall", muted: keyword("off") === null };
    case "recap": {
      const delivery = (keyword("delivery") ?? "me") as RecapDelivery;
      const channel = entity("in");
      if (channel && delivery !== "post") return { problem: t("actions.inNeedsPost") };
      const sessionId = keyword("session") === "latest" ? "latest" : (entity("session")?.id ?? "");
      return { action: "recap", sessionId, delivery, channelId: channel?.id ?? "" };
    }
    case "search":
      return { action: "search", query: text("query") };
  }
}

/** The binder: names to ids. See analyze for what else a surface can ask. */
export function bindArgs(
  def: ActionDef,
  parsed: ParsedLine,
  lookup: Lookup,
  bindings: Bindings,
  t: TFunc,
): Bound {
  return analyze(def, parsed, lookup, bindings, t).bound;
}

import { diceProblem } from "@/actions/bind";
import {
  CLIP_MAX_SECONDS,
  CLIP_MIN_SECONDS,
  DICE_MAX_COUNT,
  DICE_MAX_SIDES,
  DICE_MIN_SIDES,
} from "@/actions/registry";
import { fold } from "@/lib/fold";

// Deterministic, zero-LLM-latency bilingual (EN + DE) voice command parser for
// the Push-to-Talk GM Voice Desk (ADR-0078). Pure module — no React, no network.

export type VoiceDeskMode = "command" | "direct" | "say";

export interface VoiceEntity {
  id: string;
  name: string;
  aliases?: readonly string[];
  hint?: string;
  blocked?: string;
}

export interface VoicePinEntity {
  id: string;
  mapId: string;
  label: string;
  aliases?: readonly string[];
}

export interface VoiceParserInput {
  transcript: string;
  mode: VoiceDeskMode;
  activeTargetId?: string;
  agents: readonly VoiceEntity[];
  standIns?: readonly VoiceEntity[];
  scenes: readonly VoiceEntity[];
  maps: readonly VoiceEntity[];
  pins: readonly VoicePinEntity[];
  lang: "en" | "de" | string;
}

export type VoiceCommandConfidence = "high" | "ambiguous" | "unknown";

export type VoiceCommandReason =
  | "empty_transcript"
  | "no_target_selected"
  | "target_not_found"
  | "target_ambiguous"
  | "missing_text"
  | "scene_not_found"
  | "scene_ambiguous"
  | "location_not_found"
  | "location_ambiguous"
  | "invalid_dice"
  | "dice_out_of_range"
  | "unrecognized";

export interface VoiceCandidate {
  id: string;
  label: string;
  kind: "agent" | "scene" | "map" | "pin";
  /** Parent map id/name when kind === "pin". */
  mapId?: string;
  mapName?: string;
}

export type VoiceCommandAction =
  | { kind: "direct"; agentId: string; agentName: string; text: string }
  | { kind: "say"; agentId: string; agentName: string; text: string }
  | { kind: "scene"; sceneId: string; sceneName: string; clear?: boolean }
  | { kind: "where"; mapId: string; mapName: string; pinId: string; pinLabel: string; clear?: boolean }
  | {
      kind: "roll";
      /** Normalized expression, e.g. "2d20+5", "2d20kh1", "1d100". */
      expression: string;
      /** Pure NdM base expression accepted by Glyphoxa's RollDice RPC, e.g. "2d20". */
      baseExpression: string;
      count: number;
      sides: number;
      modifier: number;
      keep?: "kh1" | "kl1";
    }
  | { kind: "clip"; label?: string; seconds: number }
  | { kind: "record"; mode: "start" | "stop" }
  | { kind: "mute"; agentId: string; agentName: string; muted: boolean }
  | { kind: "muteall"; muted: boolean };

export type PartialVoiceCommandAction =
  | { kind: "direct"; agentId?: string; agentName?: string; text?: string }
  | { kind: "say"; agentId?: string; agentName?: string; text?: string }
  | { kind: "scene"; sceneId?: string; sceneName?: string; clear?: boolean }
  | { kind: "where"; mapId?: string; mapName?: string; pinId?: string; pinLabel?: string; clear?: boolean }
  | { kind: "mute"; agentId?: string; agentName?: string; muted: boolean };

export type ParsedVoiceCommand =
  | {
      confidence: "high";
      transcript: string;
      action: VoiceCommandAction;
    }
  | {
      confidence: "ambiguous";
      transcript: string;
      reason: VoiceCommandReason;
      action?: PartialVoiceCommandAction;
      candidates: readonly VoiceCandidate[];
    }
  | {
      confidence: "unknown";
      transcript: string;
      reason: VoiceCommandReason;
    };

export interface SpokenDiceDetails {
  expression: string;
  baseExpression: string;
  count: number;
  sides: number;
  modifier: number;
  keep?: "kh1" | "kl1";
}

export type SpokenDiceParseOutcome =
  | { ok: true; result: SpokenDiceDetails }
  | { ok: false; reason: "invalid_dice" | "dice_out_of_range" };

// ---- Text normalization & entity matching -----------------------------------

/**
 * Case-insensitive, accent- & punctuation-tolerant normalization.
 * Maps German eszett (ß -> ss), folds diacritics (Zoë -> zoe, Müller -> muller),
 * replaces punctuation with spaces, and collapses whitespace.
 */
export function normalizeForMatch(text: string): string {
  return fold(text.replace(/ß/g, "ss"))
    .replace(/[^\p{L}\p{N}\s]+/gu, " ")
    .replace(/\s+/g, " ")
    .trim();
}

/** Strips trailing sentence punctuation that STT engines commonly append. */
function stripTrailingPunct(text: string): string {
  return text.trim().replace(/[.!?,;:]+$/g, "").trim();
}

/** Strips leading separator punctuation (e.g. after an NPC name: ", ...", ": ..."). */
function stripLeadingSeparator(text: string): string {
  return text.replace(/^[\s,:;—–-]+/, "").trim();
}

export type MatchResult<T> =
  | { kind: "match"; item: T; tier: 3 | 2 | 1 }
  | { kind: "ambiguous"; items: T[]; tier: 3 | 2 | 1 }
  | { kind: "none" };

/**
 * Matches a spoken query against a list of entities (checking name + aliases).
 * Ranking priority: exact (tier 3) > prefix (tier 2) > substring (tier 1).
 * Ties within the highest matching tier are returned cleanly as ambiguous.
 */
export function matchEntity<T extends { id: string; name: string; aliases?: readonly string[] }>(
  query: string,
  items: readonly T[],
): MatchResult<T> {
  const q = normalizeForMatch(query);
  if (q === "" || items.length === 0) return { kind: "none" };

  const exact: T[] = [];
  const prefix: T[] = [];
  const sub: T[] = [];

  for (const item of items) {
    const forms = [item.name, ...(item.aliases ?? [])]
      .map(normalizeForMatch)
      .filter((f) => f !== "");
    if (forms.some((f) => f === q)) {
      exact.push(item);
    } else if (q.length >= 2 && forms.some((f) => f.startsWith(q))) {
      prefix.push(item);
    } else if (q.length >= 2 && forms.some((f) => f.includes(q))) {
      sub.push(item);
    }
  }

  const pick = (bucket: T[], tier: 3 | 2 | 1): MatchResult<T> => {
    const unique = dedupeById(bucket);
    if (unique.length === 1) return { kind: "match", item: unique[0]!, tier };
    return { kind: "ambiguous", items: unique, tier };
  };

  if (exact.length > 0) return pick(exact, 3);
  if (prefix.length > 0) return pick(prefix, 2);
  if (sub.length > 0) return pick(sub, 1);
  return { kind: "none" };
}

function dedupeById<T extends { id: string }>(items: readonly T[]): T[] {
  const seen = new Set<string>();
  const out: T[] = [];
  for (const item of items) {
    if (seen.has(item.id)) continue;
    seen.add(item.id);
    out.push(item);
  }
  return out;
}

function mergeTargets(agents: readonly VoiceEntity[], standIns?: readonly VoiceEntity[]): VoiceEntity[] {
  return dedupeById([...agents, ...(standIns ?? [])]);
}

function toAgentCandidates(items: readonly VoiceEntity[]): VoiceCandidate[] {
  return items.map((e) => ({ id: e.id, label: e.name, kind: "agent" }));
}

function toSceneCandidates(items: readonly VoiceEntity[]): VoiceCandidate[] {
  return items.map((e) => ({ id: e.id, label: e.name, kind: "scene" }));
}

// Splits a string into word spans so we can inspect leading 1..k word prefixes
// while keeping the exact original substring for the trailing free text.
interface WordSpan {
  raw: string;
  start: number;
  end: number;
}

function wordSpans(text: string): WordSpan[] {
  const spans: WordSpan[] = [];
  const re = /\S+/g;
  let m: RegExpExecArray | null;
  while ((m = re.exec(text)) !== null) {
    spans.push({ raw: m[0], start: m.index, end: m.index + m[0].length });
  }
  return spans;
}

/**
 * Resolves a leading target name from `<target> <rest>` (e.g. "Old Bart tell them",
 * "Bart, sei vorsichtig", "Zoë: komm her").
 *
 * Strategy:
 * 1. If a comma or colon separates the opening phrase, try matching the head first.
 * 2. Otherwise walk word-prefix lengths from longest to shortest (capped by max
 *    word count across candidate names/aliases) for an exact match first, then
 *    prefix/substring on a single-word head if nothing matched exactly.
 */
function matchLeadingTarget(
  body: string,
  targets: readonly VoiceEntity[],
):
  | { kind: "match"; target: VoiceEntity; rest: string }
  | { kind: "ambiguous"; targets: VoiceEntity[]; rest: string }
  | { kind: "none" } {
  const trimmed = body.trim();
  if (trimmed === "" || targets.length === 0) return { kind: "none" };

  // 1. Punctuation-delimited head: "<Name>, <rest>" or "<Name>: <rest>"
  const punct = /^([^,:;]{1,60}?)\s*[,:;]\s*(.*)$/s.exec(trimmed);
  if (punct) {
    const head = punct[1]!.trim();
    const rest = punct[2]!.trim();
    const m = matchEntity(head, targets);
    if (m.kind === "match") return { kind: "match", target: m.item, rest };
    if (m.kind === "ambiguous") return { kind: "ambiguous", targets: m.items, rest };
  }

  // 2. Longest-prefix word scan
  const spans = wordSpans(trimmed);
  if (spans.length === 0) return { kind: "none" };

  const maxCandidateWords = Math.max(
    1,
    ...targets.flatMap((t) => [t.name, ...(t.aliases ?? [])].map((n) => normalizeForMatch(n).split(" ").length)),
  );
  const maxPrefix = Math.min(spans.length, maxCandidateWords + 1);

  // First pass: exact matches, longest prefix wins (so "Old Bart" beats "Old").
  let exactAmbig: { items: VoiceEntity[]; rest: string } | null = null;
  for (let count = maxPrefix; count >= 1; count--) {
    const end = spans[count - 1]!.end;
    const head = trimmed.slice(0, end);
    const rest = stripLeadingSeparator(trimmed.slice(end));
    const m = matchEntity(head, targets);
    if (m.kind === "match" && m.tier === 3) {
      return { kind: "match", target: m.item, rest };
    }
    if (m.kind === "ambiguous" && m.tier === 3 && exactAmbig === null) {
      exactAmbig = { items: m.items, rest };
    }
  }
  if (exactAmbig) {
    return { kind: "ambiguous", targets: exactAmbig.items, rest: exactAmbig.rest };
  }

  // Second pass: prefix / substring match on longest down to 1 word (preferring higher tier).
  let best: { match: MatchResult<VoiceEntity>; rest: string } | null = null;
  for (let count = Math.min(spans.length, maxCandidateWords); count >= 1; count--) {
    const end = spans[count - 1]!.end;
    const head = trimmed.slice(0, end);
    const rest = stripLeadingSeparator(trimmed.slice(end));
    const m = matchEntity(head, targets);
    if (m.kind === "none") continue;
    if (!best || (best.match.kind !== "none" && m.tier > best.match.tier)) {
      best = { match: m, rest };
    }
  }
  if (best) {
    if (best.match.kind === "match") return { kind: "match", target: best.match.item, rest: best.rest };
    if (best.match.kind === "ambiguous") return { kind: "ambiguous", targets: best.match.items, rest: best.rest };
  }

  return { kind: "none" };
}

// ---- Natural EN + DE Spoken Dice Parser -------------------------------------

const NUMBER_WORDS: Readonly<Record<string, number>> = {
  // English
  zero: 0,
  a: 1,
  an: 1,
  one: 1,
  two: 2,
  three: 3,
  four: 4,
  five: 5,
  six: 6,
  seven: 7,
  eight: 8,
  nine: 9,
  ten: 10,
  eleven: 11,
  twelve: 12,
  thirteen: 13,
  fourteen: 14,
  fifteen: 15,
  sixteen: 16,
  seventeen: 17,
  eighteen: 18,
  nineteen: 19,
  twenty: 20,
  thirty: 30,
  forty: 40,
  fifty: 50,
  sixty: 60,
  seventy: 70,
  eighty: 80,
  ninety: 90,
  hundred: 100,
  thousand: 1000,
  // German (folded: ü->u, ö->o, ß->ss)
  null: 0,
  ein: 1,
  eine: 1,
  einen: 1,
  einem: 1,
  einer: 1,
  eins: 1,
  zwei: 2,
  zwo: 2,
  drei: 3,
  vier: 4,
  funf: 5,
  fuenf: 5,
  sechs: 6,
  sieben: 7,
  acht: 8,
  neun: 9,
  zehn: 10,
  elf: 11,
  zwolf: 12,
  zwoelf: 12,
  dreizehn: 13,
  vierzehn: 14,
  funfzehn: 15,
  fuenfzehn: 15,
  sechzehn: 16,
  siebzehn: 17,
  achtzehn: 18,
  neunzehn: 19,
  zwanzig: 20,
  dreissig: 30,
  vierzig: 40,
  funfzig: 50,
  fuenfzig: 50,
  sechzig: 60,
  siebzig: 70,
  achtzig: 80,
  neunzig: 90,
  hundert: 100,
  einhundert: 100,
  tausend: 1000,
  eintausend: 1000,
};

const GERMAN_UNITS: Readonly<Record<string, number>> = {
  ein: 1,
  eins: 1,
  zwei: 2,
  zwo: 2,
  drei: 3,
  vier: 4,
  funf: 5,
  fuenf: 5,
  sechs: 6,
  sieben: 7,
  acht: 8,
  neun: 9,
};

const GERMAN_TENS: Readonly<Record<string, number>> = {
  zwanzig: 20,
  dreissig: 30,
  vierzig: 40,
  funfzig: 50,
  fuenfzig: 50,
  sechzig: 60,
  siebzig: 70,
  achtzig: 80,
  neunzig: 90,
};

/** Parses a single folded German or English number token (e.g. "20", "zwanzig", "einundzwanzig"). */
function parseSingleNumberWord(token: string): number | null {
  if (/^\d+$/.test(token)) return Number(token);
  if (token in NUMBER_WORDS) return NUMBER_WORDS[token]!;
  // German compound: "einundzwanzig" (21) .. "neunundneunzig" (99)
  const deCompound = /^([a-z]+)und([a-z]+)$/.exec(token);
  if (deCompound) {
    const unit = GERMAN_UNITS[deCompound[1]!];
    const ten = GERMAN_TENS[deCompound[2]!];
    if (unit !== undefined && ten !== undefined) return ten + unit;
  }
  // German hundred compound: "zweihundert" (200) .. "neunhundert" (900)
  const deHundred = /^([a-z]+)hundert$/.exec(token);
  if (deHundred) {
    const mult = GERMAN_UNITS[deHundred[1]!];
    if (mult !== undefined) return mult * 100;
  }
  return null;
}

/** Parses 1..2 spoken tokens into a non-negative integer (e.g. "twenty one" -> 21, "one hundred" -> 100). */
function parseSpokenInteger(phrase: string): number | null {
  const cleaned = fold(phrase.replace(/ß/g, "ss"))
    .replace(/-/g, " ")
    .replace(/[^a-z0-9\s]/g, " ")
    .replace(/\s+/g, " ")
    .trim();
  if (cleaned === "") return null;
  const parts = cleaned.split(" ");
  if (parts.length === 1) return parseSingleNumberWord(parts[0]!);
  if (parts.length === 2) {
    const a = parseSingleNumberWord(parts[0]!);
    const b = parseSingleNumberWord(parts[1]!);
    if (a === null || b === null) return null;
    // "one hundred" / "a hundred" / "two hundred"
    if (b === 100 && a >= 1 && a <= 10) return a * 100;
    if (b === 1000 && a === 1) return 1000;
    // "twenty one" .. "ninety nine"
    if (a >= 20 && a <= 90 && a % 10 === 0 && b >= 1 && b <= 9) return a + b;
  }
  return null;
}

/**
 * Parses natural English & German spoken dice expressions into structured details
 * and validates them against Glyphoxa's dice bounds (1..100 dice, 2..1000 sides).
 */
export function parseSpokenDiceDetails(raw: string): SpokenDiceParseOutcome {
  let s = fold(raw.replace(/ß/g, "ss"))
    .replace(/[−–—]/g, "-")
    .replace(/[.!?,;:]+$/g, "")
    .trim();
  if (s === "") return { ok: false, reason: "invalid_dice" };

  // Strip optional leading roll verb so `parseSpokenDice("roll 3d8 plus 2")` works directly.
  s = s.replace(/^(?:roll(?:e)?|wurf(?:le|el|eln)?|wuerf(?:le|el|eln)?)\s+/i, "").trim();
  if (s === "") return { ok: false, reason: "invalid_dice" };

  // Detect advantage / disadvantage cues anywhere in the phrase.
  let keep: "kh1" | "kl1" | undefined;
  const advPattern = /\b(?:(?:with|mit)\s+)?(?:advantage|vorteil)\b/i;
  const disPattern = /\b(?:(?:with|mit)\s+)?(?:disadvantage|nachteil)\b/i;

  if (disPattern.test(s)) {
    keep = "kl1";
    s = s.replace(disPattern, " ").replace(/\s+/g, " ").trim();
  } else if (advPattern.test(s)) {
    keep = "kh1";
    s = s.replace(advPattern, " ").replace(/\s+/g, " ").trim();
  }

  // Extract trailing modifier: "plus 5", "minus 1", "+ 5", "-2", "2d20+5", "plus fünf".
  // Require a digit/whitespace before +/- so hyphenated words like "twenty-one" stay intact.
  let modifier = 0;
  const modMatch = /(?:(?<=[\d\s])([+-])|\b(plus|minus)\b)\s*([a-z0-9-]+(?:\s+[a-z0-9-]+)?)\s*$/i.exec(s);
  if (modMatch) {
    const signWord = (modMatch[1] ?? modMatch[2]!).toLowerCase();
    const numText = modMatch[3]!;
    const modVal = parseSpokenInteger(numText);
    if (modVal === null || modVal > 1000) return { ok: false, reason: "invalid_dice" };
    modifier = signWord === "-" || signWord === "minus" ? -modVal : modVal;
    s = s.slice(0, modMatch.index).trim();
  }

  // Bare "with advantage" / "mit Vorteil" (no explicit die stated) -> 2d20kh1 / 2d20kl1.
  if (s === "" && keep !== undefined) {
    const modSuffix = modifier > 0 ? `+${modifier}` : modifier < 0 ? `${modifier}` : "";
    return {
      ok: true,
      result: {
        expression: `2d20${keep}${modSuffix}`,
        baseExpression: "2d20",
        count: 2,
        sides: 20,
        modifier,
        keep,
      },
    };
  }

  // Handle raw compact expression with optional kh1/kl1 already present, e.g. "2d20kh1", "2d20", "d20", "2w6".
  const compact = /^(\d*)\s*[dw]\s*(\d+)(?:\s*(kh1|kl1))?$/i.exec(s);
  let count: number | null = null;
  let sides: number | null = null;

  if (compact) {
    count = compact[1] === "" ? 1 : Number(compact[1]);
    sides = Number(compact[2]);
    if (compact[3]) {
      keep = compact[3].toLowerCase() as "kh1" | "kl1";
    }
  } else {
    // Spoken forms:
    //   "zwei w sechs", "einen w100", "drei w 8", "ein w zwanzig", "w20", "d20",
    //   "2 mal w6", "two d twenty", "a d100", "one d six"
    // Separate attached digits/letters like "w100" -> "w 100", "2w20" -> "2 w 20", "3d8" -> "3 d 8".
    const spaced = s
      .replace(/(\d+)([dw])(\d+)/gi, "$1 $2 $3")
      .replace(/(\d+)([dw])\b/gi, "$1 $2")
      .replace(/\b([dw])(\d+)/gi, "$1 $2")
      .replace(/\s+/g, " ")
      .trim();

    const tokens = spaced.split(" ");
    const sepIdx = tokens.findIndex((tok) => tok === "d" || tok === "w");
    if (sepIdx === -1) return { ok: false, reason: "invalid_dice" };

    let leftTokens = tokens.slice(0, sepIdx);
    // Drop filler "mal" / "times" right before w/d ("zwei mal w6").
    if (leftTokens.length > 0 && (leftTokens[leftTokens.length - 1] === "mal" || leftTokens[leftTokens.length - 1] === "times")) {
      leftTokens = leftTokens.slice(0, -1);
    }
    const rightTokens = tokens.slice(sepIdx + 1);
    if (rightTokens.length === 0) return { ok: false, reason: "invalid_dice" };

    if (leftTokens.length === 0) {
      count = 1;
    } else {
      count = parseSpokenInteger(leftTokens.join(" "));
    }
    sides = parseSpokenInteger(rightTokens.join(" "));
  }

  if (count === null || sides === null || !Number.isInteger(count) || !Number.isInteger(sides)) {
    return { ok: false, reason: "invalid_dice" };
  }

  // Advantage / disadvantage upgrades a single d20 roll to 2d20kh1 / 2d20kl1.
  if (keep !== undefined && count === 1 && sides === 20) {
    count = 2;
  }

  if (count < 1 || count > DICE_MAX_COUNT || sides < DICE_MIN_SIDES || sides > DICE_MAX_SIDES) {
    return { ok: false, reason: "dice_out_of_range" };
  }

  const baseExpression = `${count}d${sides}`;
  if (diceProblem(baseExpression) !== null) {
    return { ok: false, reason: "dice_out_of_range" };
  }

  const keepSuffix = keep ?? "";
  const modSuffix = modifier > 0 ? `+${modifier}` : modifier < 0 ? `${modifier}` : "";
  const expression = `${baseExpression}${keepSuffix}${modSuffix}`;

  return {
    ok: true,
    result: {
      expression,
      baseExpression,
      count,
      sides,
      modifier,
      keep,
    },
  };
}

/**
 * Convenience wrapper returning the normalized dice expression string (e.g.
 * `"2d20+5"`, `"2d6-1"`, `"1d100"`, `"2d20kh1"`), or `null` if invalid or out
 * of Glyphoxa's dice bounds.
 */
export function parseSpokenDice(raw: string): string | null {
  const parsed = parseSpokenDiceDetails(raw);
  return parsed.ok ? parsed.result.expression : null;
}

// ---- Targeted PTT modes ("direct" and "say") --------------------------------

function parseTargetedMode(
  mode: "direct" | "say",
  transcript: string,
  activeTargetId: string | undefined,
  targets: readonly VoiceEntity[],
): ParsedVoiceCommand {
  const trimmed = transcript.trim();
  if (trimmed === "") {
    return { confidence: "unknown", transcript, reason: "empty_transcript" };
  }

  // Leading-name override: "<AgentName>, <text>" or "<AgentName>: <text>".
  // Only overrides when the opening head before comma/colon actually matches a target.
  const punct = /^([^,:;]{1,60}?)\s*[,:]\s*(.+)$/s.exec(trimmed);
  if (punct) {
    const head = punct[1]!.trim();
    const rest = punct[2]!.trim();
    const matched = matchEntity(head, targets);
    if (matched.kind === "match") {
      if (rest === "") {
        return {
          confidence: "ambiguous",
          transcript,
          reason: "missing_text",
          action: { kind: mode, agentId: matched.item.id, agentName: matched.item.name, text: "" },
          candidates: [],
        };
      }
      return {
        confidence: "high",
        transcript,
        action: { kind: mode, agentId: matched.item.id, agentName: matched.item.name, text: rest },
      };
    }
    if (matched.kind === "ambiguous") {
      return {
        confidence: "ambiguous",
        transcript,
        reason: "target_ambiguous",
        action: { kind: mode, text: rest },
        candidates: toAgentCandidates(matched.items),
      };
    }
  }

  const active = activeTargetId ? targets.find((t) => t.id === activeTargetId) : undefined;
  if (active) {
    return {
      confidence: "high",
      transcript,
      action: { kind: mode, agentId: active.id, agentName: active.name, text: trimmed },
    };
  }

  return {
    confidence: "ambiguous",
    transcript,
    reason: "no_target_selected",
    action: { kind: mode, text: trimmed },
    candidates: toAgentCandidates(targets),
  };
}

// ---- Smart Command Mode ("command") -----------------------------------------

function parseWhereLocation(
  query: string,
  maps: readonly VoiceEntity[],
  pins: readonly VoicePinEntity[],
  transcript: string,
): ParsedVoiceCommand {
  const cleaned = stripTrailingPunct(query);
  if (cleaned === "") {
    return {
      confidence: "ambiguous",
      transcript,
      reason: "location_not_found",
      action: { kind: "where" },
      candidates: buildLocationCandidates(maps, pins),
    };
  }

  const mapById = new Map(maps.map((m) => [m.id, m]));

  // Check "<Map> <Pin>" / "<Map>, <Pin>" / "<Map> at/bei/am/in <Pin>"
  for (const map of maps) {
    const mapForms = [map.name, ...(map.aliases ?? [])]
      .map(normalizeForMatch)
      .filter(Boolean);
    const normCleaned = normalizeForMatch(cleaned);
    for (const mf of mapForms) {
      if (normCleaned.startsWith(mf + " ")) {
        let pinPart = normCleaned.slice(mf.length + 1).trim();
        pinPart = pinPart.replace(/^(?:at|in|bei|beim|am|an|im|auf)\s+/, "").trim();
        if (pinPart !== "") {
          const mapPins = pins
            .filter((p) => p.mapId === map.id)
            .map((p) => ({ id: p.id, name: p.label, aliases: p.aliases, mapId: p.mapId }));
          const pm = matchEntity(pinPart, mapPins);
          if (pm.kind === "match") {
            return {
              confidence: "high",
              transcript,
              action: {
                kind: "where",
                mapId: map.id,
                mapName: map.name,
                pinId: pm.item.id,
                pinLabel: pm.item.name,
              },
            };
          }
          if (pm.kind === "ambiguous") {
            return {
              confidence: "ambiguous",
              transcript,
              reason: "location_ambiguous",
              action: { kind: "where", mapId: map.id, mapName: map.name },
              candidates: pm.items.map((p) => ({
                id: p.id,
                label: `${map.name} · ${p.name}`,
                kind: "pin" as const,
                mapId: map.id,
                mapName: map.name,
              })),
            };
          }
        }
      }
    }
  }

  const mapMatch = matchEntity(cleaned, maps);
  const pinEntities = pins
    .filter((p) => mapById.has(p.mapId))
    .map((p) => ({ id: p.id, name: p.label, aliases: p.aliases, mapId: p.mapId }));
  const pinMatch = matchEntity(cleaned, pinEntities);

  const mapTier = mapMatch.kind === "none" ? 0 : mapMatch.tier;
  const pinTier = pinMatch.kind === "none" ? 0 : pinMatch.tier;

  if (mapTier === 0 && pinTier === 0) {
    return {
      confidence: "ambiguous",
      transcript,
      reason: "location_not_found",
      action: { kind: "where" },
      candidates: buildLocationCandidates(maps, pins),
    };
  }

  // Strictly higher tier wins.
  if (mapTier > pinTier) {
    if (mapMatch.kind === "match") {
      return {
        confidence: "high",
        transcript,
        action: { kind: "where", mapId: mapMatch.item.id, mapName: mapMatch.item.name, pinId: "", pinLabel: "" },
      };
    }
    if (mapMatch.kind === "ambiguous") {
      return {
        confidence: "ambiguous",
        transcript,
        reason: "location_ambiguous",
        action: { kind: "where" },
        candidates: mapMatch.items.map((m) => ({ id: m.id, label: m.name, kind: "map" as const })),
      };
    }
  }

  if (pinTier > mapTier) {
    if (pinMatch.kind === "match") {
      const parent = mapById.get(pinMatch.item.mapId)!;
      return {
        confidence: "high",
        transcript,
        action: {
          kind: "where",
          mapId: parent.id,
          mapName: parent.name,
          pinId: pinMatch.item.id,
          pinLabel: pinMatch.item.name,
        },
      };
    }
    if (pinMatch.kind === "ambiguous") {
      return {
        confidence: "ambiguous",
        transcript,
        reason: "location_ambiguous",
        action: { kind: "where" },
        candidates: pinMatch.items.map((p) => {
          const parent = mapById.get(p.mapId)!;
          return {
            id: p.id,
            label: `${parent.name} · ${p.name}`,
            kind: "pin" as const,
            mapId: parent.id,
            mapName: parent.name,
          };
        }),
      };
    }
  }

  // Equal non-zero tier across maps AND pins -> ambiguous with combined candidates.
  const combined: VoiceCandidate[] = [];
  if (mapMatch.kind === "match") {
    combined.push({ id: mapMatch.item.id, label: mapMatch.item.name, kind: "map" });
  } else if (mapMatch.kind === "ambiguous") {
    for (const m of mapMatch.items) combined.push({ id: m.id, label: m.name, kind: "map" });
  }
  if (pinMatch.kind === "match") {
    const parent = mapById.get(pinMatch.item.mapId)!;
    combined.push({
      id: pinMatch.item.id,
      label: `${parent.name} · ${pinMatch.item.name}`,
      kind: "pin",
      mapId: parent.id,
      mapName: parent.name,
    });
  } else if (pinMatch.kind === "ambiguous") {
    for (const p of pinMatch.items) {
      const parent = mapById.get(p.mapId)!;
      combined.push({
        id: p.id,
        label: `${parent.name} · ${p.name}`,
        kind: "pin",
        mapId: parent.id,
        mapName: parent.name,
      });
    }
  }

  return {
    confidence: "ambiguous",
    transcript,
    reason: "location_ambiguous",
    action: { kind: "where" },
    candidates: combined,
  };
}

function buildLocationCandidates(maps: readonly VoiceEntity[], pins: readonly VoicePinEntity[]): VoiceCandidate[] {
  const mapById = new Map(maps.map((m) => [m.id, m]));
  const out: VoiceCandidate[] = maps.map((m) => ({ id: m.id, label: m.name, kind: "map" }));
  for (const p of pins) {
    const parent = mapById.get(p.mapId);
    if (!parent) continue;
    out.push({
      id: p.id,
      label: `${parent.name} · ${p.label}`,
      kind: "pin",
      mapId: parent.id,
      mapName: parent.name,
    });
  }
  return out;
}

function resolveDirectedAction(
  kind: "direct" | "say",
  body: string,
  targets: readonly VoiceEntity[],
  transcript: string,
): ParsedVoiceCommand {
  const matched = matchLeadingTarget(body, targets);
  if (matched.kind === "match") {
    if (matched.rest === "") {
      return {
        confidence: "ambiguous",
        transcript,
        reason: "missing_text",
        action: { kind, agentId: matched.target.id, agentName: matched.target.name, text: "" },
        candidates: [],
      };
    }
    return {
      confidence: "high",
      transcript,
      action: { kind, agentId: matched.target.id, agentName: matched.target.name, text: matched.rest },
    };
  }
  if (matched.kind === "ambiguous") {
    return {
      confidence: "ambiguous",
      transcript,
      reason: "target_ambiguous",
      action: { kind, text: matched.rest },
      candidates: toAgentCandidates(matched.targets),
    };
  }
  return {
    confidence: "ambiguous",
    transcript,
    reason: "target_not_found",
    action: { kind, text: body.trim() },
    candidates: toAgentCandidates(targets),
  };
}

function resolveExplicitTargetAndText(
  kind: "direct" | "say",
  targetRaw: string,
  textRaw: string,
  targets: readonly VoiceEntity[],
  transcript: string,
): ParsedVoiceCommand {
  const text = stripLeadingSeparator(textRaw);
  const matched = matchEntity(targetRaw, targets);
  if (matched.kind === "match") {
    if (text === "") {
      return {
        confidence: "ambiguous",
        transcript,
        reason: "missing_text",
        action: { kind, agentId: matched.item.id, agentName: matched.item.name, text: "" },
        candidates: [],
      };
    }
    return {
      confidence: "high",
      transcript,
      action: { kind, agentId: matched.item.id, agentName: matched.item.name, text },
    };
  }
  if (matched.kind === "ambiguous") {
    return {
      confidence: "ambiguous",
      transcript,
      reason: "target_ambiguous",
      action: { kind, text },
      candidates: toAgentCandidates(matched.items),
    };
  }
  return {
    confidence: "ambiguous",
    transcript,
    reason: "target_not_found",
    action: { kind, text },
    candidates: toAgentCandidates(targets),
  };
}

function resolveMuteTarget(
  targetRaw: string,
  muted: boolean,
  agents: readonly VoiceEntity[],
  transcript: string,
): ParsedVoiceCommand {
  const cleaned = stripTrailingPunct(targetRaw);
  const matched = matchEntity(cleaned, agents);
  if (matched.kind === "match") {
    return {
      confidence: "high",
      transcript,
      action: { kind: "mute", agentId: matched.item.id, agentName: matched.item.name, muted },
    };
  }
  if (matched.kind === "ambiguous") {
    return {
      confidence: "ambiguous",
      transcript,
      reason: "target_ambiguous",
      action: { kind: "mute", muted },
      candidates: toAgentCandidates(matched.items),
    };
  }
  return {
    confidence: "ambiguous",
    transcript,
    reason: "target_not_found",
    action: { kind: "mute", muted },
    candidates: toAgentCandidates(agents),
  };
}

function parseClipCommand(restRaw: string, transcript: string): ParsedVoiceCommand {
  const rest = stripTrailingPunct(stripLeadingSeparator(restRaw));
  if (rest === "") {
    return { confidence: "high", transcript, action: { kind: "clip", seconds: 0 } };
  }
  // Check if rest is a pure duration ("60", "60s", "60 seconds", "60 sekunden").
  const dur = /^(\d+)\s*(?:s|sec|secs|second|seconds|sek|sekunde|sekunden)?$/i.exec(rest);
  if (dur) {
    const n = Number(dur[1]);
    const clamped = Math.min(CLIP_MAX_SECONDS, Math.max(CLIP_MIN_SECONDS, n));
    return { confidence: "high", transcript, action: { kind: "clip", seconds: clamped } };
  }
  return { confidence: "high", transcript, action: { kind: "clip", label: rest, seconds: 0 } };
}

function parseCommandMode(input: VoiceParserInput): ParsedVoiceCommand {
  const { transcript, agents, standIns, scenes, maps, pins } = input;
  const trimmed = transcript.trim();
  if (trimmed === "") {
    return { confidence: "unknown", transcript, reason: "empty_transcript" };
  }

  // Strip optional leading slash if the GM spoke or typed "/mute Bart".
  const clean = trimmed.replace(/^\/+/, "").trim();
  const foldedClean = normalizeForMatch(clean);
  const targets = mergeTargets(agents, standIns);

  // 1. Mute all / Unmute all (check before single-target mute).
  if (/^(?:mute\s+(?:all|everyone)|muteall|alle\s+(?:stummschalten|stumm\s+schalten|muten|leise)|stummschalten\s+alle)$/.test(foldedClean)) {
    return { confidence: "high", transcript, action: { kind: "muteall", muted: true } };
  }
  if (/^(?:unmute\s+(?:all|everyone)|muteall\s+off|alle\s+(?:lautschalten|laut\s+schalten|entmuten|wieder\s+laut)|alle\s+stummschaltung\s+aufheben)$/.test(foldedClean)) {
    return { confidence: "high", transcript, action: { kind: "muteall", muted: false } };
  }

  // 2. Mute / Unmute single NPC (EN + DE).
  let m: RegExpExecArray | null;
  if ((m = /^(?:unmute)\s+(.+)$/i.exec(clean))) {
    return resolveMuteTarget(m[1]!, false, agents, transcript);
  }
  if ((m = /^(?:mute|silence)\s+(.+?)\s+off$/i.exec(stripTrailingPunct(clean)))) {
    return resolveMuteTarget(m[1]!, false, agents, transcript);
  }
  if ((m = /^(?:mute|silence)\s+(.+)$/i.exec(clean))) {
    return resolveMuteTarget(m[1]!, true, agents, transcript);
  }
  if ((m = /^schalte\s+(.+?)\s+stumm[.!?]*$/i.exec(clean))) {
    return resolveMuteTarget(m[1]!, true, agents, transcript);
  }
  if ((m = /^schalte\s+(.+?)\s+laut[.!?]*$/i.exec(clean))) {
    return resolveMuteTarget(m[1]!, false, agents, transcript);
  }
  if ((m = /^(.+?)\s+(?:stummschalten|stumm\s+schalten|muten)[.!?]*$/i.exec(clean))) {
    return resolveMuteTarget(m[1]!, true, agents, transcript);
  }
  if ((m = /^(.+?)\s+(?:lautschalten|laut\s+schalten|entmuten|stummschaltung\s+aufheben)[.!?]*$/i.exec(clean))) {
    return resolveMuteTarget(m[1]!, false, agents, transcript);
  }

  // 3. Direct / Whisper (EN + DE).
  // "sag <NPC> heimlich <text>"
  if ((m = /^sag(?:e)?\s+(.+?)\s+heimlich\b(.*)$/is.exec(clean))) {
    return resolveExplicitTargetAndText("direct", m[1]!, m[2]!, targets, transcript);
  }
  // "flüster(e) (zu|an) <NPC> <text>", "anweisung (an|für) <NPC> <text>", "direct <NPC> <text>", "whisper (to) <NPC> <text>"
  if (
    (m =
      /^(?:fl[uü]ster(?:e|n)?(?:\s+(?:zu|an))?|heimlich(?:\s+(?:an|zu))?|(?:regie)?anweisung(?:\s+(?:an|f[uü]r))?|direct|whisper(?:\s+to)?)\s+(.+)$/is.exec(
        clean,
      ))
  ) {
    return resolveDirectedAction("direct", m[1]!, targets, transcript);
  }

  // 4. Say / Puppet (EN + DE).
  // "lass <NPC> sagen <text>"
  if ((m = /^lass(?:e)?\s+(.+?)\s+sagen\b(.*)$/is.exec(clean))) {
    return resolveExplicitTargetAndText("say", m[1]!, m[2]!, targets, transcript);
  }
  // "sprich als <NPC> <text>", "speak as <NPC> <text>", "say (as) <NPC> <text>"
  if ((m = /^(?:sprich\s+als|speak\s+as|say(?:\s+as)?)\s+(.+)$/is.exec(clean))) {
    return resolveDirectedAction("say", m[1]!, targets, transcript);
  }
  // "<NPC> sagt <text>", "<NPC> soll sagen <text>", "<NPC> says <text>"
  if ((m = /^(.+?)\s+(?:sagt|soll\s+sagen|says)\b(.*)$/is.exec(clean))) {
    const head = m[1]!.trim();
    const rest = m[2]!;
    // Avoid hijacking sentences whose prefix isn't a real NPC unless there's at least a match/ambiguity
    const targetMatch = matchEntity(head, targets);
    if (targetMatch.kind !== "none") {
      return resolveExplicitTargetAndText("say", head, rest, targets, transcript);
    }
    // If head is short (1-3 words) and explicitly uses "sagt"/"says", report target_not_found cleanly.
    if (head.split(/\s+/).length <= 3) {
      return resolveExplicitTargetAndText("say", head, rest, targets, transcript);
    }
  }

  // 5. Scene (clear & switch, EN + DE).
  if (
    /^(?:szene\s+(?:beenden|verlassen|aus|leeren|zurucksetzen|none|off)|keine\s+szene|(?:end|clear|leave|no)\s+scene|scene\s+(?:none|off|clear|end))$/.test(
      foldedClean,
    )
  ) {
    return { confidence: "high", transcript, action: { kind: "scene", sceneId: "", sceneName: "", clear: true } };
  }
  if (
    (m =
      /^(?:wechs(?:el(?:e|n)?|le)\s+(?:zu|zur|in\s+die)\s+szene|geh(?:e)?\s+(?:zu|zur|in\s+die)\s+szene|szene(?:\s+(?:wechseln\s+zu|auf))?|switch\s+to\s+scene|change\s+scene\s+to|set\s+scene(?:\s+to)?|scene)\s+(.+)$/i.exec(
        clean,
      ))
  ) {
    const sceneQuery = stripTrailingPunct(stripLeadingSeparator(m[1]!));
    const sm = matchEntity(sceneQuery, scenes);
    if (sm.kind === "match") {
      return {
        confidence: "high",
        transcript,
        action: { kind: "scene", sceneId: sm.item.id, sceneName: sm.item.name },
      };
    }
    if (sm.kind === "ambiguous") {
      return {
        confidence: "ambiguous",
        transcript,
        reason: "scene_ambiguous",
        action: { kind: "scene" },
        candidates: toSceneCandidates(sm.items),
      };
    }
    return {
      confidence: "ambiguous",
      transcript,
      reason: "scene_not_found",
      action: { kind: "scene" },
      candidates: toSceneCandidates(scenes),
    };
  }

  // 6. Where / Party Marker (EN + DE).
  if (/^(?:where\s+none|clear\s+party|remove\s+party|party\s+entfernen|ort\s+leeren|keine\s+karte)$/.test(foldedClean)) {
    return {
      confidence: "high",
      transcript,
      action: { kind: "where", mapId: "", mapName: "", pinId: "", pinLabel: "", clear: true },
    };
  }
  if (
    (m =
      /^(?:(?:bewege?\s+(?:die\s+)?)?(?:party|gruppe)\s+(?:nach|zu|zur|zum|in|ins|auf|an)|move\s+(?:the\s+)?party\s+to|party\s+to|ort|wo|where)\b(.*)$/i.exec(
        clean,
      ))
  ) {
    const loc = stripLeadingSeparator(m[1]!);
    if (loc !== "" || /^(?:party|gruppe|move|ort|wo|where)\b/i.test(clean)) {
      return parseWhereLocation(loc, maps, pins, transcript);
    }
  }

  // 7. Roll (EN + DE — explicit verb).
  if ((m = /^(?:w[uü]rf(?:le|el|eln)?|wuerf(?:le|el|eln)?|roll(?:e)?)\s+(.+)$/i.exec(clean))) {
    const dice = parseSpokenDiceDetails(m[1]!);
    if (dice.ok) {
      return {
        confidence: "high",
        transcript,
        action: { kind: "roll", ...dice.result },
      };
    }
    return { confidence: "unknown", transcript, reason: dice.reason };
  }

  // 8. Clip / Highlight (EN + DE).
  if ((m = /^(?:clip(?:pe|pen)?|highlight|moment\s+merken|mark(?:\s+a)?\s+moment|markiere?\s+moment)\b(.*)$/i.exec(clean))) {
    return parseClipCommand(m[1]!, transcript);
  }

  // 8b. Session Audio Recording start / stop (EN + DE, ADR-0081).
  if (
    /^(?:(?:start|begin)\s+(?:the\s+)?(?:(?:session|audio)\s+)?recording|record\s+(?:start|(?:the\s+)?session)|(?:sitzungs|session)?(?:aufnahme|aufzeichnung)\s+starten|starte\s+(?:die\s+)?(?:sitzungs|session)?(?:aufnahme|aufzeichnung)|aufnehmen|(?:die\s+)?(?:session|sitzung)\s+aufnehmen)$/.test(
      foldedClean,
    )
  ) {
    return { confidence: "high", transcript, action: { kind: "record", mode: "start" } };
  }
  if (
    /^(?:(?:stop|end|finish|save)\s+(?:the\s+)?(?:(?:session|audio)\s+)?recording|record\s+stop|(?:sitzungs|session)?(?:aufnahme|aufzeichnung)\s+(?:beenden|stoppen|anhalten|speichern)|(?:beende|stoppe)\s+(?:die\s+)?(?:sitzungs|session)?(?:aufnahme|aufzeichnung)|halte\s+(?:die\s+)?(?:sitzungs|session)?(?:aufnahme|aufzeichnung)(?:\s+an)?)$/.test(
      foldedClean,
    )
  ) {
    return { confidence: "high", transcript, action: { kind: "record", mode: "stop" } };
  }

  // 9. Bare dice expression (e.g. "2W20 plus 5", "1d20 mit Vorteil", "2d6").
  const bareDice = parseSpokenDiceDetails(clean);
  if (bareDice.ok) {
    return {
      confidence: "high",
      transcript,
      action: { kind: "roll", ...bareDice.result },
    };
  }
  if (bareDice.reason === "dice_out_of_range") {
    return { confidence: "unknown", transcript, reason: "dice_out_of_range" };
  }

  return { confidence: "unknown", transcript, reason: "unrecognized" };
}

/**
 * Parses a voice transcript into a typed `ParsedVoiceCommand` with confidence
 * (`"high"`, `"ambiguous"`, or `"unknown"`).
 */
export function parseVoiceCommand(input: VoiceParserInput): ParsedVoiceCommand {
  if (input.mode === "direct" || input.mode === "say") {
    return parseTargetedMode(
      input.mode,
      input.transcript,
      input.activeTargetId,
      mergeTargets(input.agents, input.standIns),
    );
  }
  return parseCommandMode(input);
}

/**
 * Resolves an ambiguous `ParsedVoiceCommand` when the GM picks one of its
 * candidate chips in the Safe Preview Strip.
 */
export function resolveVoiceCandidate(
  parsed: Extract<ParsedVoiceCommand, { confidence: "ambiguous" }>,
  candidate: VoiceCandidate,
): ParsedVoiceCommand {
  const draft = parsed.action;
  if (!draft) return parsed;

  switch (draft.kind) {
    case "direct":
    case "say": {
      const text = (draft.text ?? "").trim();
      if (text === "") {
        return {
          ...parsed,
          reason: "missing_text",
          action: { ...draft, agentId: candidate.id, agentName: candidate.label },
          candidates: [],
        };
      }
      return {
        confidence: "high",
        transcript: parsed.transcript,
        action: { kind: draft.kind, agentId: candidate.id, agentName: candidate.label, text },
      };
    }
    case "scene":
      return {
        confidence: "high",
        transcript: parsed.transcript,
        action: { kind: "scene", sceneId: candidate.id, sceneName: candidate.label },
      };
    case "where": {
      if (candidate.kind === "pin" && candidate.mapId) {
        const pinOnly = candidate.label.includes(" · ")
          ? candidate.label.split(" · ").slice(1).join(" · ")
          : candidate.label;
        return {
          confidence: "high",
          transcript: parsed.transcript,
          action: {
            kind: "where",
            mapId: candidate.mapId,
            mapName: candidate.mapName ?? "",
            pinId: candidate.id,
            pinLabel: pinOnly,
          },
        };
      }
      return {
        confidence: "high",
        transcript: parsed.transcript,
        action: {
          kind: "where",
          mapId: candidate.id,
          mapName: candidate.label,
          pinId: "",
          pinLabel: "",
        },
      };
    }
    case "mute":
      return {
        confidence: "high",
        transcript: parsed.transcript,
        action: { kind: "mute", agentId: candidate.id, agentName: candidate.label, muted: draft.muted },
      };
  }
}

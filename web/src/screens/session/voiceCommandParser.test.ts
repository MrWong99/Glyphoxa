import { describe, expect, it } from "vitest";

import {
  matchEntity,
  normalizeForMatch,
  parseSpokenDice,
  parseSpokenDiceDetails,
  parseVoiceCommand,
  resolveVoiceCandidate,
  type VoiceEntity,
  type VoiceParserInput,
  type VoicePinEntity,
} from "./voiceCommandParser";

const AGENTS: readonly VoiceEntity[] = [
  { id: "a-bart", name: "Bart", aliases: ["Barkeep", "Old Bart"] },
  { id: "a-zoe", name: "Zoë", aliases: ["Zoe the Mage"] },
  { id: "a-muller", name: "Müller", aliases: ["Schmied"] },
  { id: "a-elara", name: "Elara" },
];

const STAND_INS: readonly VoiceEntity[] = [
  { id: "ch-kira", name: "Kira", aliases: ["Kira Windrunner"], hint: "Stand-in" },
];

const SCENES: readonly VoiceEntity[] = [
  { id: "sc-pub", name: "The Pub" },
  { id: "sc-cellar", name: "The Cellar" },
  { id: "sc-tavern", name: "Taverne zum Goldenen Greif" },
];

const MAPS: readonly VoiceEntity[] = [
  { id: "m-salt", name: "Saltmarsh" },
  { id: "m-under", name: "The Undercity" },
];

const PINS: readonly VoicePinEntity[] = [
  { id: "p-docks", mapId: "m-salt", label: "Docks" },
  { id: "p-vault", mapId: "m-salt", label: "The Vault" },
  { id: "p-gate", mapId: "m-under", label: "Nordtor" },
];

function parse(over: Partial<VoiceParserInput> & { transcript: string }) {
  return parseVoiceCommand({
    mode: "command",
    agents: AGENTS,
    standIns: STAND_INS,
    scenes: SCENES,
    maps: MAPS,
    pins: PINS,
    lang: "en",
    ...over,
  });
}

describe("normalizeForMatch & matchEntity", () => {
  it("folds accents, case, German eszett, and punctuation", () => {
    expect(normalizeForMatch("Zoë!")).toBe("zoe");
    expect(normalizeForMatch("Große Straße")).toBe("grosse strasse");
    expect(normalizeForMatch("  Müller, der Schmied. ")).toBe("muller der schmied");
  });

  it("ranks exact > prefix > substring and matches aliases", () => {
    const items: VoiceEntity[] = [
      { id: "1", name: "Bart" },
      { id: "2", name: "Bartholomew" },
      { id: "3", name: "Hobart", aliases: ["Old Hob"] },
    ];
    expect(matchEntity("bart", items)).toMatchObject({ kind: "match", item: { id: "1" }, tier: 3 });
    expect(matchEntity("Bartho", items)).toMatchObject({ kind: "match", item: { id: "2" }, tier: 2 });
    expect(matchEntity("obart", items)).toMatchObject({ kind: "match", item: { id: "3" }, tier: 1 });
    expect(matchEntity("old hob", items)).toMatchObject({ kind: "match", item: { id: "3" }, tier: 3 });
  });

  it("detects ambiguity when two candidates tie at the highest matching tier", () => {
    const items: VoiceEntity[] = [
      { id: "1", name: "Gareth North" },
      { id: "2", name: "Gareth South" },
    ];
    const res = matchEntity("Gareth", items);
    expect(res.kind).toBe("ambiguous");
    if (res.kind === "ambiguous") {
      expect(res.items.map((i) => i.id)).toEqual(["1", "2"]);
    }
  });
});

describe("parseSpokenDice", () => {
  it("parses German and English spoken dice expressions with modifiers", () => {
    expect(parseSpokenDice("2W20 plus 5")).toBe("2d20+5");
    expect(parseSpokenDice("zwei W sechs minus 1")).toBe("2d6-1");
    expect(parseSpokenDice("einen W100")).toBe("1d100");
    expect(parseSpokenDice("roll 3d8 plus 2")).toBe("3d8+2");
    expect(parseSpokenDice("ein W zwanzig")).toBe("1d20");
    expect(parseSpokenDice("a d twenty plus five")).toBe("1d20+5");
    expect(parseSpokenDice("drei mal W6")).toBe("3d6");
    expect(parseSpokenDice("2d20+5")).toBe("2d20+5");
    expect(parseSpokenDice("d100")).toBe("1d100");
    expect(parseSpokenDice("zwanzig W zehn")).toBe("20d10");
    expect(parseSpokenDice("one d hundred")).toBe("1d100");
    expect(parseSpokenDice("vier W acht minus zwei")).toBe("4d8-2");
  });

  it("parses advantage and disadvantage in German and English", () => {
    expect(parseSpokenDice("W20 mit Vorteil")).toBe("2d20kh1");
    expect(parseSpokenDice("d20 with advantage")).toBe("2d20kh1");
    expect(parseSpokenDice("mit Vorteil")).toBe("2d20kh1");
    expect(parseSpokenDice("with advantage")).toBe("2d20kh1");
    expect(parseSpokenDice("W20 mit Nachteil")).toBe("2d20kl1");
    expect(parseSpokenDice("d20 with disadvantage")).toBe("2d20kl1");
    expect(parseSpokenDice("mit Nachteil")).toBe("2d20kl1");
    expect(parseSpokenDice("with disadvantage")).toBe("2d20kl1");
    expect(parseSpokenDice("W20 mit Vorteil plus 4")).toBe("2d20kh1+4");
  });

  it("validates Glyphoxa dice bounds (1..100 dice, 2..1000 sides)", () => {
    expect(parseSpokenDice("100d1000")).toBe("100d1000");
    expect(parseSpokenDice("101d20")).toBeNull();
    expect(parseSpokenDice("0d6")).toBeNull();
    expect(parseSpokenDice("2d1")).toBeNull();
    expect(parseSpokenDice("1d1001")).toBeNull();
    expect(parseSpokenDiceDetails("101d6")).toEqual({ ok: false, reason: "dice_out_of_range" });
    expect(parseSpokenDiceDetails("hello world")).toEqual({ ok: false, reason: "invalid_dice" });
  });
});

describe("parseVoiceCommand — explicit direct & say PTT modes", () => {
  it("routes direct mode to activeTargetId when set", () => {
    const res = parse({
      mode: "direct",
      activeTargetId: "a-bart",
      transcript: "Sei misstrauisch gegenüber der Gruppe.",
      lang: "de",
    });
    expect(res).toEqual({
      confidence: "high",
      transcript: "Sei misstrauisch gegenüber der Gruppe.",
      action: {
        kind: "direct",
        agentId: "a-bart",
        agentName: "Bart",
        text: "Sei misstrauisch gegenüber der Gruppe.",
      },
    });
  });

  it("supports leading-name override in direct and say modes (comma or colon)", () => {
    const dir = parse({
      mode: "direct",
      activeTargetId: "a-bart",
      transcript: "Zoë, reveal the hidden rune.",
    });
    expect(dir).toEqual({
      confidence: "high",
      transcript: "Zoë, reveal the hidden rune.",
      action: { kind: "direct", agentId: "a-zoe", agentName: "Zoë", text: "reveal the hidden rune." },
    });

    const say = parse({
      mode: "say",
      activeTargetId: "a-bart",
      transcript: "Kira: I cover the flank!",
    });
    expect(say).toEqual({
      confidence: "high",
      transcript: "Kira: I cover the flank!",
      action: { kind: "say", agentId: "ch-kira", agentName: "Kira", text: "I cover the flank!" },
    });
  });

  it("keeps active target when text before comma is not an NPC name", () => {
    const res = parse({
      mode: "say",
      activeTargetId: "a-bart",
      transcript: "Listen, the ale is fresh tonight.",
    });
    expect(res).toEqual({
      confidence: "high",
      transcript: "Listen, the ale is fresh tonight.",
      action: { kind: "say", agentId: "a-bart", agentName: "Bart", text: "Listen, the ale is fresh tonight." },
    });
  });

  it("marks direct/say ambiguous with candidate list when no target is selected", () => {
    const res = parse({
      mode: "direct",
      activeTargetId: undefined,
      transcript: "Hide the key.",
    });
    expect(res.confidence).toBe("ambiguous");
    if (res.confidence === "ambiguous") {
      expect(res.reason).toBe("no_target_selected");
      expect(res.action).toEqual({ kind: "direct", text: "Hide the key." });
      expect(res.candidates.map((c) => c.id)).toEqual(["a-bart", "a-zoe", "a-muller", "a-elara", "ch-kira"]);
      const resolved = resolveVoiceCandidate(res, res.candidates[0]!);
      expect(resolved).toEqual({
        confidence: "high",
        transcript: "Hide the key.",
        action: { kind: "direct", agentId: "a-bart", agentName: "Bart", text: "Hide the key." },
      });
    }
  });

  it("returns unknown on empty transcript", () => {
    expect(parse({ mode: "direct", activeTargetId: "a-bart", transcript: "   " })).toEqual({
      confidence: "unknown",
      transcript: "   ",
      reason: "empty_transcript",
    });
  });
});

describe("parseVoiceCommand — Smart Command mode (EN + DE)", () => {
  it("parses direct / whisper commands in DE and EN including alias and accent tolerance", () => {
    expect(parse({ transcript: "flüstere Bart lass dir nichts anmerken", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "direct", agentId: "a-bart", agentName: "Bart", text: "lass dir nichts anmerken" },
    });
    expect(parse({ transcript: "flüster Zoe sei vorsichtig", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "direct", agentId: "a-zoe", agentName: "Zoë", text: "sei vorsichtig" },
    });
    expect(parse({ transcript: "sag Schmied heimlich, der Schlüssel ist weg", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "direct", agentId: "a-muller", agentName: "Müller", text: "der Schlüssel ist weg" },
    });
    expect(parse({ transcript: "Anweisung an Elara: sprich leiser", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "direct", agentId: "a-elara", agentName: "Elara", text: "sprich leiser" },
    });
    expect(parse({ transcript: "whisper to Old Bart keep the cellar locked" })).toMatchObject({
      confidence: "high",
      action: { kind: "direct", agentId: "a-bart", agentName: "Bart", text: "keep the cellar locked" },
    });
    expect(parse({ transcript: "direct Kira check the door" })).toMatchObject({
      confidence: "high",
      action: { kind: "direct", agentId: "ch-kira", agentName: "Kira", text: "check the door" },
    });
  });

  it("parses say / puppet commands in DE and EN", () => {
    expect(parse({ transcript: "Bart sagt: Willkommen Fremde!", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "say", agentId: "a-bart", agentName: "Bart", text: "Willkommen Fremde!" },
    });
    expect(parse({ transcript: "lass Müller sagen Die Klinge ist fertig.", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "say", agentId: "a-muller", agentName: "Müller", text: "Die Klinge ist fertig." },
    });
    expect(parse({ transcript: "sprich als Zoë: Der Zauber hält nicht lange.", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "say", agentId: "a-zoe", agentName: "Zoë", text: "Der Zauber hält nicht lange." },
    });
    expect(parse({ transcript: "say Bart Another round for everyone." })).toMatchObject({
      confidence: "high",
      action: { kind: "say", agentId: "a-bart", agentName: "Bart", text: "Another round for everyone." },
    });
    expect(parse({ transcript: "speak as Elara Follow me quietly." })).toMatchObject({
      confidence: "high",
      action: { kind: "say", agentId: "a-elara", agentName: "Elara", text: "Follow me quietly." },
    });
  });

  it("parses scene switch and clear-scene commands in DE and EN", () => {
    expect(parse({ transcript: "Szene The Pub.", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "scene", sceneId: "sc-pub", sceneName: "The Pub" },
    });
    expect(parse({ transcript: "wechsle zur Szene Taverne zum Goldenen Greif", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "scene", sceneId: "sc-tavern", sceneName: "Taverne zum Goldenen Greif" },
    });
    expect(parse({ transcript: "switch to scene The Cellar" })).toMatchObject({
      confidence: "high",
      action: { kind: "scene", sceneId: "sc-cellar", sceneName: "The Cellar" },
    });
    for (const phrase of ["Szene beenden.", "keine Szene", "end scene", "clear scene", "scene none"]) {
      expect(parse({ transcript: phrase }), phrase).toMatchObject({
        confidence: "high",
        action: { kind: "scene", sceneId: "", sceneName: "", clear: true },
      });
    }
  });

  it("parses where / party marker commands for maps, pins, and combined map+pin", () => {
    expect(parse({ transcript: "Party nach Saltmarsh.", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "where", mapId: "m-salt", mapName: "Saltmarsh", pinId: "", pinLabel: "" },
    });
    expect(parse({ transcript: "Party zum Nordtor", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "where", mapId: "m-under", mapName: "The Undercity", pinId: "p-gate", pinLabel: "Nordtor" },
    });
    expect(parse({ transcript: "Ort: The Vault", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "where", mapId: "m-salt", mapName: "Saltmarsh", pinId: "p-vault", pinLabel: "The Vault" },
    });
    expect(parse({ transcript: "wo Docks", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "where", mapId: "m-salt", mapName: "Saltmarsh", pinId: "p-docks", pinLabel: "Docks" },
    });
    expect(parse({ transcript: "move party to Saltmarsh Docks" })).toMatchObject({
      confidence: "high",
      action: { kind: "where", mapId: "m-salt", mapName: "Saltmarsh", pinId: "p-docks", pinLabel: "Docks" },
    });
    expect(parse({ transcript: "where The Undercity" })).toMatchObject({
      confidence: "high",
      action: { kind: "where", mapId: "m-under", mapName: "The Undercity", pinId: "", pinLabel: "" },
    });
  });

  it("parses roll commands with German & English spoken dice and advantage/disadvantage", () => {
    expect(parse({ transcript: "würfle 2W20 plus 5", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "roll", expression: "2d20+5", baseExpression: "2d20", count: 2, sides: 20, modifier: 5 },
    });
    expect(parse({ transcript: "würfel zwei W sechs minus 1", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "roll", expression: "2d6-1", baseExpression: "2d6", count: 2, sides: 6, modifier: -1 },
    });
    expect(parse({ transcript: "roll d20 with advantage" })).toMatchObject({
      confidence: "high",
      action: { kind: "roll", expression: "2d20kh1", baseExpression: "2d20", count: 2, sides: 20, keep: "kh1" },
    });
    expect(parse({ transcript: "würfle W20 mit Nachteil.", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "roll", expression: "2d20kl1", baseExpression: "2d20", count: 2, sides: 20, keep: "kl1" },
    });
    expect(parse({ transcript: "roll 200d20" })).toEqual({
      confidence: "unknown",
      transcript: "roll 200d20",
      reason: "dice_out_of_range",
    });
  });

  it("parses clip / highlight commands with optional label or seconds", () => {
    expect(parse({ transcript: "clip" })).toMatchObject({
      confidence: "high",
      action: { kind: "clip", seconds: 0 },
    });
    expect(parse({ transcript: "highlight Dragon breath!" })).toMatchObject({
      confidence: "high",
      action: { kind: "clip", label: "Dragon breath", seconds: 0 },
    });
    expect(parse({ transcript: "Moment merken Kritischer Treffer", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "clip", label: "Kritischer Treffer", seconds: 0 },
    });
    expect(parse({ transcript: "mark moment Tavern brawl" })).toMatchObject({
      confidence: "high",
      action: { kind: "clip", label: "Tavern brawl", seconds: 0 },
    });
    expect(parse({ transcript: "clip 60 seconds" })).toMatchObject({
      confidence: "high",
      action: { kind: "clip", seconds: 60 },
    });
  });

  it("parses mute / unmute single NPC and mute all / unmute all", () => {
    expect(parse({ transcript: "mute Bart." })).toMatchObject({
      confidence: "high",
      action: { kind: "mute", agentId: "a-bart", agentName: "Bart", muted: true },
    });
    expect(parse({ transcript: "Bart stummschalten", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "mute", agentId: "a-bart", agentName: "Bart", muted: true },
    });
    expect(parse({ transcript: "unmute Zoë" })).toMatchObject({
      confidence: "high",
      action: { kind: "mute", agentId: "a-zoe", agentName: "Zoë", muted: false },
    });
    expect(parse({ transcript: "Müller lautschalten.", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "mute", agentId: "a-muller", agentName: "Müller", muted: false },
    });
    expect(parse({ transcript: "alle stummschalten", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "muteall", muted: true },
    });
    expect(parse({ transcript: "mute all" })).toMatchObject({
      confidence: "high",
      action: { kind: "muteall", muted: true },
    });
    expect(parse({ transcript: "alle lautschalten", lang: "de" })).toMatchObject({
      confidence: "high",
      action: { kind: "muteall", muted: false },
    });
    expect(parse({ transcript: "unmute all" })).toMatchObject({
      confidence: "high",
      action: { kind: "muteall", muted: false },
    });
  });

  it("detects ambiguity when two agents share a prefix and resolves via resolveVoiceCandidate", () => {
    const dupAgents: VoiceEntity[] = [
      { id: "a-g1", name: "Guard Alpha" },
      { id: "a-g2", name: "Guard Beta" },
    ];
    const res = parse({ agents: dupAgents, standIns: [], transcript: "mute Guard" });
    expect(res.confidence).toBe("ambiguous");
    if (res.confidence === "ambiguous") {
      expect(res.reason).toBe("target_ambiguous");
      expect(res.candidates.map((c) => c.id)).toEqual(["a-g1", "a-g2"]);
      const resolved = resolveVoiceCandidate(res, res.candidates[1]!);
      expect(resolved).toEqual({
        confidence: "high",
        transcript: "mute Guard",
        action: { kind: "mute", agentId: "a-g2", agentName: "Guard Beta", muted: true },
      });
    }
  });

  it("detects scene ambiguity and resolves via resolveVoiceCandidate", () => {
    const res = parse({ transcript: "scene The" });
    expect(res.confidence).toBe("ambiguous");
    if (res.confidence === "ambiguous") {
      expect(res.reason).toBe("scene_ambiguous");
      expect(res.candidates.map((c) => c.id)).toEqual(["sc-pub", "sc-cellar"]);
      expect(resolveVoiceCandidate(res, res.candidates[0]!)).toMatchObject({
        confidence: "high",
        action: { kind: "scene", sceneId: "sc-pub", sceneName: "The Pub" },
      });
    }
  });

  it("parses EN and DE session audio recording start and stop commands (ADR-0081)", () => {
    const starts = [
      "start recording",
      "start the recording",
      "start session recording",
      "record start",
      "begin recording",
      "record session",
      "record the session",
      "start audio recording",
      "Aufnahme starten",
      "Sitzungsaufnahme starten",
      "Starte die Aufnahme",
      "Starte Aufnahme",
      "aufnehmen",
      "Aufzeichnung starten",
      "Starte die Aufzeichnung",
      "Session aufnehmen",
    ];
    for (const phrase of starts) {
      expect(parse({ transcript: phrase }), phrase).toEqual({
        confidence: "high",
        transcript: phrase,
        action: { kind: "record", mode: "start" },
      });
    }

    const stops = [
      "stop recording",
      "stop the recording",
      "stop session recording",
      "record stop",
      "end recording",
      "end the recording",
      "finish recording",
      "save recording",
      "save the recording",
      "Aufnahme beenden",
      "Aufnahme stoppen",
      "Aufnahme anhalten",
      "Aufnahme speichern",
      "Sitzungsaufnahme beenden",
      "Beende die Aufnahme",
      "Stoppe Aufnahme",
      "Halte die Aufnahme",
      "Halte die Aufnahme an",
      "Aufzeichnung beenden",
      "Aufzeichnung stoppen",
      "Aufzeichnung anhalten",
      "Aufzeichnung speichern",
      "Beende die Aufzeichnung",
      "Stoppe Aufzeichnung",
      "Halte die Aufzeichnung an",
    ];
    for (const phrase of stops) {
      expect(parse({ transcript: phrase }), phrase).toEqual({
        confidence: "high",
        transcript: phrase,
        action: { kind: "record", mode: "stop" },
      });
    }
  });

  it("falls back to unknown cleanly for unrecognized utterances", () => {
    expect(parse({ transcript: "The weather looks lovely tonight" })).toEqual({
      confidence: "unknown",
      transcript: "The weather looks lovely tonight",
      reason: "unrecognized",
    });
  });
});

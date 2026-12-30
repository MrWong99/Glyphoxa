import { describe, expect, it } from "vitest";

import { parseLine } from "./parse";
import { ACTIONS, findAction } from "./registry";

describe("registry", () => {
  it("holds the fifteen Table Actions under their Discord names", () => {
    expect(ACTIONS.map((a) => a.id)).toEqual([
      "roll",
      "say",
      "direct",
      "where",
      "scene",
      "clip",
      "record",
      "standin",
      "use",
      "start",
      "end",
      "mute",
      "muteall",
      "recap",
      "search",
    ]);
  });

  it("finds an action by name or alias, whatever the case", () => {
    expect(findAction("roll")?.id).toBe("roll");
    expect(findAction("STOP")?.id).toBe("end");
    expect(findAction("rolls")).toBeNull();
  });

  it("opens only the dice roll to a non-GM member", () => {
    expect(ACTIONS.filter((a) => a.capability === "member").map((a) => a.id)).toEqual(["roll"]);
  });

  it("marks what an NPC says and what a directive reads as sensitive, and nothing else", () => {
    const sensitive = ACTIONS.flatMap((a) => a.args.filter((arg) => arg.sensitive).map((arg) => `${a.id}.${arg.name}`));
    expect(sensitive).toEqual(["say.text", "direct.note"]);
  });
});

describe("parseLine: the name", () => {
  it("reads a line with a leading slash", () => {
    const p = parseLine("/roll 2d6");
    expect(p.slash).toBe(true);
    expect(p.glyphoxa).toBe(false);
    expect(p.nameText).toBe("roll");
    expect(p.def?.id).toBe("roll");
    expect(p.nameComplete).toBe(true);
    expect(p.rest).toBe("2d6");
  });

  it("reads the same line without the slash", () => {
    const p = parseLine("roll 2d6");
    expect(p.slash).toBe(false);
    expect(p.def?.id).toBe("roll");
    expect(p.rest).toBe("2d6");
  });

  it("tolerates space around the slash and upper case", () => {
    const p = parseLine("  /  ROLL  d20");
    expect(p.slash).toBe(true);
    expect(p.nameText).toBe("roll");
    expect(p.def?.id).toBe("roll");
    expect(p.rest).toBe("d20");
  });

  it("takes the optional glyphoxa prefix", () => {
    const p = parseLine("/glyphoxa mute Bart");
    expect(p.glyphoxa).toBe(true);
    expect(p.def?.id).toBe("mute");
    expect(p.rest).toBe("Bart");
  });

  it("treats a bare /glyphoxa as a name still being typed", () => {
    const p = parseLine("/glyphoxa");
    expect(p.glyphoxa).toBe(false);
    expect(p.nameText).toBe("glyphoxa");
    expect(p.def).toBeNull();
    expect(p.nameComplete).toBe(false);
  });

  it("waits for a name after the prefix", () => {
    const p = parseLine("/glyphoxa ");
    expect(p.glyphoxa).toBe(true);
    expect(p.nameText).toBe("");
    expect(p.def).toBeNull();
    expect(p.nameComplete).toBe(false);
  });

  it("resolves the stop alias to end", () => {
    expect(parseLine("/stop").def?.id).toBe("end");
    expect(parseLine("/glyphoxa stop").def?.id).toBe("end");
  });

  it("knows a name is complete only once a space follows it", () => {
    expect(parseLine("/say").nameComplete).toBe(false);
    expect(parseLine("/say ").nameComplete).toBe(true);
  });

  it("matches a name exactly: a prefix is no action yet", () => {
    const p = parseLine("/mu");
    expect(p.nameText).toBe("mu");
    expect(p.def).toBeNull();
  });

  it("reads an empty line and a lone slash as no name", () => {
    expect(parseLine("")).toMatchObject({ slash: false, nameText: "", def: null, tokens: [] });
    expect(parseLine("/")).toMatchObject({ slash: true, nameText: "", def: null, tokens: [] });
  });
});

describe("parseLine: tokens", () => {
  it("splits bare tokens on any run of space and keeps their offsets", () => {
    const text = "/say Old   Bart hi";
    const p = parseLine(text);
    expect(p.restOffset).toBe(5);
    expect(p.tokens.map((t) => t.value)).toEqual(["Old", "Bart", "hi"]);
    for (const tok of p.tokens) expect(text.slice(tok.start, tok.end)).toBe(tok.text);
    expect(p.tokens[1]).toMatchObject({ start: 11, end: 15, valueStart: 11, quoted: false });
  });

  it("keeps the rest verbatim, inner spacing and all", () => {
    expect(parseLine("/say Bart  two  spaces ").rest).toBe("Bart  two  spaces ");
  });

  it("reads a quoted token as one value", () => {
    const p = parseLine('/mute "Old Bart" off');
    expect(p.tokens).toHaveLength(2);
    expect(p.tokens[0]).toMatchObject({ text: '"Old Bart"', value: "Old Bart", quoted: true });
    expect(p.tokens[0].open).toBeUndefined();
    expect(p.tokens[1]).toMatchObject({ value: "off", quoted: false });
  });

  it("unescapes a quote inside a quoted token", () => {
    const p = parseLine('/where "The \\"Rusty\\" Anchor"');
    expect(p.tokens[0].value).toBe('The "Rusty" Anchor');
    expect(p.tokens[0].quoted).toBe(true);
  });

  it("runs an unclosed quote to the end of the line and marks it open", () => {
    const p = parseLine('/mute "Old Ba');
    expect(p.tokens).toHaveLength(1);
    expect(p.tokens[0]).toMatchObject({ value: "Old Ba", quoted: true, open: true, end: 13 });
  });

  it("does not treat a quote inside a word as quoting", () => {
    const p = parseLine('/search 5"3 tall');
    expect(p.tokens.map((t) => [t.value, t.quoted])).toEqual([
      ['5"3', false],
      ["tall", false],
    ]);
  });
});

describe("parseLine: keys", () => {
  it("recognises a key that names one of the action's arguments", () => {
    const p = parseLine("/say text:Hello as:Bart");
    expect(p.tokens.map((t) => [t.key, t.value])).toEqual([
      ["text", "Hello"],
      ["as", "Bart"],
    ]);
    expect(p.tokens[1]).toMatchObject({ text: "as:Bart", start: 16, valueStart: 19, end: 23 });
  });

  it("reads a key in any case", () => {
    expect(parseLine("/direct Bart TURNS:3").tokens[1]).toMatchObject({ key: "turns", value: "3" });
  });

  it("takes a quoted value after a key", () => {
    const tok = parseLine('/say as:"Old Bart" hi').tokens[0];
    expect(tok).toMatchObject({ key: "as", value: "Old Bart", quoted: true, text: 'as:"Old Bart"' });
  });

  it("leaves an unknown key as ordinary text", () => {
    const tok = parseLine("/say Bart https://example.com").tokens[1];
    expect(tok.key).toBeUndefined();
    expect(tok.value).toBe("https://example.com");
    // `map:` is a key of /where, not of /say.
    expect(parseLine("/say Bart map:Saltmarsh").tokens[1].key).toBeUndefined();
  });

  it("leaves a key that was already given as ordinary text", () => {
    const p = parseLine("/say as:Bart as:Zoe");
    expect(p.tokens[0].key).toBe("as");
    expect(p.tokens[1].key).toBeUndefined();
    expect(p.tokens[1].value).toBe("as:Zoe");
  });

  it("needs the value attached: a key followed by a space is text", () => {
    const p = parseLine("/say as: Bart");
    expect(p.tokens.map((t) => [t.key, t.value])).toEqual([
      [undefined, "as:"],
      [undefined, "Bart"],
    ]);
  });

  it("does not key a quoted token", () => {
    const tok = parseLine('/say "as:Bart" hi').tokens[0];
    expect(tok.key).toBeUndefined();
    expect(tok.value).toBe("as:Bart");
  });

  it("never keys a flag", () => {
    expect(parseLine("/mute Bart off:true").tokens[1].key).toBeUndefined();
  });

  it("reads no key for a name that is not an action", () => {
    expect(parseLine("/nope as:Bart").tokens[0].key).toBeUndefined();
  });
});

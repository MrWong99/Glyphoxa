import { findAction } from "./registry";
import type { ActionDef, ParsedLine, Token } from "./types";

// The tokenizer of a Table Action line. Pure: it knows the registry (to tell a
// `key:` from ordinary text) and nothing else.
//
//   line    = ws* [ "/" ] ws* [ "glyphoxa" ws+ ] name [ ws+ args ]
//   name    = 1*ALPHA                      ; case-insensitive
//   args    = token *( ws+ token )
//   token   = [ key ":" ] ( quoted / bare )   ; no space after the colon
//   quoted  = DQUOTE *( any char but DQUOTE / "\" DQUOTE ) DQUOTE
//   bare    = 1*( non-space )
//
// `key:` is a key only when it names one of the action's arguments (a flag is
// not keyed), is unquoted, is directly followed by a value, and that key has
// not been given earlier in the line. Anything else is ordinary text: a URL in
// a `/say` line stays a URL.
//
// A quote that never closes is still a quoted token, running to the end of the
// line: it is a name being typed.

const WS = /\s/;
const KEY = /^([A-Za-z]+):(?=\S)/;

function skipSpace(text: string, from: number): number {
  let i = from;
  while (i < text.length && WS.test(text[i])) i++;
  return i;
}

function wordEnd(text: string, from: number): number {
  let i = from;
  while (i < text.length && !WS.test(text[i])) i++;
  return i;
}

function tokenize(text: string, from: number, def: ActionDef | null): Token[] {
  const keys = new Set((def?.args ?? []).filter((a) => a.kind !== "flag").map((a) => a.name));
  const seen = new Set<string>();
  const tokens: Token[] = [];
  let i = skipSpace(text, from);
  while (i < text.length) {
    const start = i;
    let key: string | undefined;
    let valueStart = start;
    const keyed = KEY.exec(text.slice(i));
    if (keyed) {
      const name = keyed[1].toLowerCase();
      if (keys.has(name) && !seen.has(name)) {
        key = name;
        seen.add(name);
        valueStart = start + keyed[0].length;
      }
    }
    if (text[valueStart] === '"') {
      let value = "";
      let j = valueStart + 1;
      let closed = false;
      while (j < text.length) {
        if (text[j] === "\\" && text[j + 1] === '"') {
          value += '"';
          j += 2;
          continue;
        }
        if (text[j] === '"') {
          closed = true;
          j++;
          break;
        }
        value += text[j];
        j++;
      }
      tokens.push({
        text: text.slice(start, j),
        value,
        quoted: true,
        ...(closed ? {} : { open: true }),
        ...(key ? { key } : {}),
        start,
        end: j,
        valueStart,
      });
      i = skipSpace(text, j);
      continue;
    }
    const end = wordEnd(text, valueStart);
    tokens.push({
      text: text.slice(start, end),
      value: text.slice(valueStart, end),
      quoted: false,
      ...(key ? { key } : {}),
      start,
      end,
      valueStart,
    });
    i = skipSpace(text, end);
  }
  return tokens;
}

/** Parses one line. Never throws: anything it cannot place is ordinary text. */
export function parseLine(text: string): ParsedLine {
  let i = skipSpace(text, 0);
  const slash = text[i] === "/";
  if (slash) i = skipSpace(text, i + 1);

  let nameStart = i;
  let nameEnd = wordEnd(text, i);
  let glyphoxa = false;
  // The prefix only counts once a space follows it: "/glyphoxa" alone is a
  // name still being typed.
  if (text.slice(nameStart, nameEnd).toLowerCase() === "glyphoxa" && nameEnd < text.length) {
    glyphoxa = true;
    nameStart = skipSpace(text, nameEnd);
    nameEnd = wordEnd(text, nameStart);
  }

  const nameText = text.slice(nameStart, nameEnd).toLowerCase();
  const def = nameText === "" ? null : findAction(nameText);
  const nameComplete = nameText !== "" && nameEnd < text.length;
  const restOffset = skipSpace(text, nameEnd);
  return {
    slash,
    glyphoxa,
    nameText,
    def,
    nameComplete,
    rest: text.slice(restOffset),
    restOffset,
    tokens: tokenize(text, restOffset, def),
  };
}

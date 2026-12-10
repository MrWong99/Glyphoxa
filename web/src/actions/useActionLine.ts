import { useCallback, useEffect, useMemo, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";

import { useScreenNav } from "@/app/screenNav";
import { useI18n } from "@/i18n";
import { readRecap } from "@/screens/session/useRecap";
import { useActionHost } from "./ActionHost";
import type { ActionEnv } from "./availability";
import { analyze, type Analysis } from "./bind";
import { KEYWORD_ID, historyLine, lineAfterRun, runRow as buildRunRow, suggest } from "./complete";
import { parseLine } from "./parse";
import { useActionSources } from "./useActionSources";
import type {
  ActionRow,
  Binding,
  Bindings,
  FormName,
  Lookup,
  Outcome,
  ParsedLine,
  Reporter,
  RunRow,
  Surface,
} from "./types";

// One typed line of a Table Action, as both surfaces use it: the command
// palette's action mode hands in its query, the Action bar its input. The hook
// parses the line, reads the lists its action completes from, and returns the
// rows to list and what Enter does. It holds no text itself — the surface owns
// the input — only the completions the GM accepted (so a name two NPCs share
// stays bound to the one that was picked), each for exactly as long as the
// line still reads up to and including the token it was accepted for.
//
// Typing never runs anything and never opens a form: `submit` does, and only
// when the surface calls it.

/** The environment of somebody who gets no Table Action: no host, so no rows. */
const NO_HOST: ActionEnv = {
  can: { guest: true, manage: false },
  live: false,
  liveAnywhere: false,
  liveCampaignId: "",
  hasCampaign: false,
};

/** An accepted completion, and the line as it stood before its token. */
type Held = Binding & { before: string };
const NO_BINDINGS: Bindings = {};

// A binding belongs to one token of one line: it holds while the line still
// begins with what stood before that token, followed by the token itself.
// `/say Bart ` after a Say keeps it (the next line is for the same NPC); an
// edited name, another map before the pin, or a new line does not.
function holds(held: Held, text: string): boolean {
  const upTo = held.before + held.text;
  return text.startsWith(upTo) && (text.length === upTo.length || /\s/.test(text[upTo.length]));
}

export type LineSubmit = {
  outcome: Outcome;
  /** What the line should read now; null leaves it as the GM typed it. */
  text: string | null;
  /** The form that was asked for instead of running (an incomplete `/say Bart`). */
  form?: FormName;
};

export type ActionLine = {
  parsed: ParsedLine;
  analysis: Analysis | null;
  lookup: Lookup;
  /** What to list, in order. Empty for a Campaign Guest and outside a host. */
  rows: ActionRow[];
  /** What Enter does with the line as it stands; null until it names an action. */
  runRow: RunRow | null;
  bindings: Bindings;
  /**
   * Takes a row into the line and returns the new text: an action row writes
   * `/name ` and keeps what was already typed after the name, a completion
   * row replaces the token at the end (and is remembered as a binding). Any
   * other row returns the text unchanged.
   */
  accept(row: ActionRow): string;
  /**
   * Enter: runs the line if it is ready, opens the form of an incomplete
   * form-backed action, and otherwise reports — through `reporter`, once — why
   * nothing ran. Never throws.
   */
  submit(reporter: Reporter): Promise<LineSubmit>;
};

export function useActionLine(
  text: string,
  surface: Surface,
  opts: {
    /** False while the surface is closed: nothing is read. Default true. */
    active?: boolean;
    /** False while the caret is not at the end of the line: only the run row is listed. */
    caretAtEnd?: boolean;
  } = {},
): ActionLine {
  const { t } = useI18n();
  const host = useActionHost();
  const nav = useScreenNav();
  const queryClient = useQueryClient();
  const [held, setHeld] = useState<Readonly<Record<string, Held>>>({});
  const active = opts.active ?? true;

  // The bindings the line reads are the held ones that still fit it; one that
  // no longer does is dropped for good, so typing the same name again later —
  // on this line or another — asks which one is meant.
  const bindings = useMemo<Bindings>(() => {
    const live: Record<string, Binding> = {};
    for (const [name, h] of Object.entries(held)) {
      if (holds(h, text)) live[name] = { id: h.id, label: h.label, text: h.text };
    }
    return Object.keys(live).length === 0 ? NO_BINDINGS : live;
  }, [held, text]);
  useEffect(() => {
    setHeld((prev) => {
      const kept = Object.entries(prev).filter(([, h]) => holds(h, text));
      return kept.length === Object.keys(prev).length ? prev : Object.fromEntries(kept);
    });
  }, [text]);

  const parsed = useMemo(() => parseLine(text), [text]);
  const def = parsed.def;

  const lookup = useActionSources(def, {
    enabled: active && host !== null,
    // The pins belong to the map the line names.
    mapIdFrom: (base) => {
      if (!def) return "";
      const { bound } = analyze(def, parsed, base, bindings, t);
      const id =
        bound.state === "ready"
          ? bound.invocation.action === "where"
            ? bound.invocation.mapId
            : ""
          : (bound.partial.map ?? "");
      // A keyword (`none`) is not a map.
      return base.map?.items.some((m) => m.id === id) ? id : "";
    },
  });

  const analysis = useMemo(
    () => (def ? analyze(def, parsed, lookup, bindings, t) : null),
    [def, parsed, lookup, bindings, t],
  );
  const env = host?.env ?? NO_HOST;

  const screenSession = nav.screen === "session" ? nav.search.session : undefined;
  const { rows, runRow } = useMemo(() => {
    if (!host) return { rows: [] as ActionRow[], runRow: null };
    const listed = suggest(parsed, analysis, lookup, env, t, { caretAtEnd: opts.caretAtEnd });
    let run: RunRow | null =
      listed.find((r): r is RunRow => r.kind === "run") ??
      (def && analysis ? buildRunRow(def, analysis, lookup, env, t) : null);
    // Writing a recap spends AI allowance; one already written in this tab does not.
    if (run && run.bound.state === "ready" && run.bound.invocation.action === "recap") {
      const { sessionId } = run.bound.invocation;
      const sessions = lookup.session?.items ?? [];
      const named = sessionId !== "" && sessionId !== "latest" ? sessionId : undefined;
      const onScreen = sessionId === "" && sessions.some((s) => s.id === screenSession) ? screenSession : undefined;
      const target = named ?? onScreen ?? sessions[0]?.id;
      if (!target || !readRecap(queryClient, target)) {
        const withMeta: RunRow = { ...run, meta: t("actions.usesAllowance") };
        const at = listed.indexOf(run);
        if (at >= 0) listed[at] = withMeta;
        run = withMeta;
      }
    }
    return { rows: listed, runRow: run };
  }, [host, parsed, analysis, lookup, env, t, opts.caretAtEnd, def, screenSession, queryClient]);

  const accept = useCallback(
    (row: ActionRow): string => {
      if (row.kind === "action") {
        const head = `/${parsed.glyphoxa ? "glyphoxa " : ""}${row.def.names[0]} `;
        // A name corrected after the fact (`/sa Bart Hello` → `/say`): what
        // was typed after it is the GM's draft and stays.
        return parsed.nameComplete ? head + parsed.rest : head;
      }
      if (row.kind !== "completion") return text;
      const before = text.slice(0, row.start);
      // A keyword is not a thing with an id: nothing to remember.
      if (!row.entity.id.startsWith(KEYWORD_ID)) {
        setHeld((prev) => ({
          ...prev,
          [row.arg.name]: { id: row.entity.id, label: row.entity.label, text: row.insert.trimEnd(), before },
        }));
      }
      // The insert ends on the space the next argument starts after — which
      // is already there when the completion replaces a name in mid-line.
      const after = text.slice(row.end);
      return before + (/^\s/.test(after) ? row.insert.trimEnd() : row.insert) + after;
    },
    [text, parsed.glyphoxa, parsed.nameComplete, parsed.rest],
  );

  const submit = useCallback(
    async (reporter: Reporter): Promise<LineSubmit> => {
      const keep = (outcome: Outcome): LineSubmit => {
        reporter.settle(outcome);
        return { outcome, text: null };
      };
      if (!host) return keep({ kind: "cancelled" });
      if (!def || !analysis || !runRow) {
        return keep(
          parsed.nameText === ""
            ? { kind: "cancelled" }
            : { kind: "refused", message: t("actions.unknownAction", { name: parsed.nameText }) },
        );
      }
      if (!runRow.availability.ok) {
        const { reason, remedy } = runRow.availability;
        return keep({ kind: "refused", message: reason, remedy });
      }
      const { bound } = runRow;
      if (bound.state === "problem") return keep({ kind: "refused", message: bound.message });
      if (bound.state === "incomplete") {
        if (!def.form) return keep({ kind: "refused", message: runRow.label });
        // One-directional: the line hands what it has to the form and is done.
        host.openForm(def.form, bound.partial);
        const outcome: Outcome = { kind: "handoff" };
        reporter.settle(outcome);
        return { outcome, text: "", form: def.form };
      }
      const outcome = await host.run(bound.invocation, reporter, surface);
      if (outcome.kind === "done") {
        host.remember(historyLine(parsed, analysis));
        return { outcome, text: lineAfterRun(parsed, analysis) };
      }
      if (outcome.kind === "handoff") {
        host.remember(historyLine(parsed, analysis));
        return { outcome, text: def.keepsOpen ? null : "" };
      }
      // Refused, unconfirmed or cancelled: what the GM typed stays.
      return { outcome, text: null };
    },
    [host, def, analysis, runRow, parsed, surface, t],
  );

  return { parsed, analysis, lookup, rows, runRow, bindings, accept, submit };
}

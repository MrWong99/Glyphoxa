import { useCallback, useMemo, useState } from "react";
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
// stays bound to the one that was picked).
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
   * `/name `, a completion row replaces the token at the end (and is
   * remembered as a binding). Any other row returns the text unchanged.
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
  const [bindings, setBindings] = useState<Bindings>({});
  const active = opts.active ?? true;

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
      if (row.kind === "action") return `/${parsed.glyphoxa ? "glyphoxa " : ""}${row.def.names[0]} `;
      if (row.kind !== "completion") return text;
      // A keyword is not a thing with an id: nothing to remember.
      if (!row.entity.id.startsWith(KEYWORD_ID)) {
        setBindings((prev) => ({
          ...prev,
          [row.arg.name]: { id: row.entity.id, label: row.entity.label, text: row.insert.trimEnd() },
        }));
      }
      return text.slice(0, row.start) + row.insert + text.slice(row.end);
    },
    [text, parsed.glyphoxa],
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

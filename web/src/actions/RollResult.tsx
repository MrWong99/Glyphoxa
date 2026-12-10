import type { CSSProperties } from "react";

import { Badge } from "@/components/ui/Badge";
import { useI18n } from "@/i18n";
import { rollSentence } from "./executors";
import type { RollEntry } from "./types";

import "./actions.css";

// One dice result: a tile per die, the total, and — for a single d20 — the
// table's two favourite words. The same component in the Roll form, the Action
// bar's status and the palette's result panel.
//
// The status region is rendered even before anything was rolled and stays
// mounted across results: a live region announces what CHANGES inside it, so
// it has to exist first. The tiles and the total are decoration for it
// (aria-hidden) — the sentence says everything they show, the crit included,
// in words and not by a glow alone.

/** How many dice get a tile; the rest are summarised as "+N more". */
export const ROLL_TILES_MAX = 20;

function critOf(entry: RollEntry): "nat20" | "nat1" | null {
  if (entry.count !== 1 || entry.sides !== 20) return null;
  return entry.total === 20 ? "nat20" : entry.total === 1 ? "nat1" : null;
}

export function RollResult({ entry }: { entry: RollEntry | undefined }) {
  const { t } = useI18n();
  const crit = entry ? critOf(entry) : null;
  const critText = crit === "nat20" ? t("actions.nat20") : crit === "nat1" ? t("actions.nat1") : null;
  const shown = entry?.rolls.slice(0, ROLL_TILES_MAX) ?? [];
  const more = (entry?.rolls.length ?? 0) - shown.length;

  return (
    <div className="gx-roll" data-crit={crit ?? undefined}>
      {entry && (
        // Keyed by the result, so a re-roll of the same dice plays the entrance again.
        <div
          className="gx-roll__visual"
          aria-hidden="true"
          key={entry.at}
          // How many tiles tumble in: the total waits for the last of them.
          style={{ "--gx-roll-n": shown.length } as CSSProperties}
        >
          <ul className="gx-roll__dice">
            {shown.map((value, i) => (
              <li
                key={i}
                className="gx-roll__die"
                data-crit={crit ?? undefined}
                style={{ "--gx-roll-i": i } as CSSProperties}
              >
                {value}
              </li>
            ))}
            {more > 0 && <li className="gx-roll__more">{t("actions.moreDice", { n: more })}</li>}
          </ul>
          {entry.rolls.length > 1 && (
            <span className="gx-roll__sum">
              <span className="gx-roll__sum-label">{t("actions.rollTotal")}</span>
              <span className="gx-roll__total">{entry.total}</span>
            </span>
          )}
          {crit && <Badge variant={crit === "nat20" ? "gold" : "danger"}>{critText}</Badge>}
        </div>
      )}
      <p className="gx-visually-hidden" role="status">
        {entry ? `${rollSentence(entry, t)}${critText ? ` ${critText}.` : ""}` : ""}
      </p>
    </div>
  );
}

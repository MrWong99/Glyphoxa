import { CornerDownLeft } from "lucide-react";

import { useI18n } from "@/i18n";
import type { ActionRow } from "./types";

import "./actions.css";

// The content of one Table Action row, the same in the command palette and in
// the Action bar's list: an icon, the title, the argument hint, a quiet note —
// and, when the row cannot be used right now, the reason in words.
//
// A row that cannot run is LISTED, never disabled: cmdk skips a disabled item,
// and a GM who typed `/say` while idle should read "Needs a live session", not
// wonder where it went. The surface marks such an item with
// `data-unavailable="true"` (rowReason says whether); the reason is rendered
// here as text, so it is part of the item's accessible name and never carried
// by colour or opacity alone.

/** Why this row runs nothing right now, or null when it can be used. */
export function rowReason(row: ActionRow): string | null {
  switch (row.kind) {
    case "action":
    case "run":
      return row.availability.ok ? null : row.availability.reason;
    case "completion":
      return row.entity.blocked ?? null;
    case "state":
      return null;
  }
}

/** A stable, unique value for the row in a list (cmdk keys selection on it). */
export function rowValue(row: ActionRow, index: number): string {
  switch (row.kind) {
    case "action":
      return `action:${row.def.id}`;
    case "run":
      return "run";
    case "completion":
      return `completion:${row.arg.name}:${row.entity.id}`;
    case "state":
      return `state:${index}`;
  }
}

export function ActionRowView({ row }: { row: ActionRow }) {
  const { t } = useI18n();
  const reason = rowReason(row);
  const unavailable = reason !== null ? "true" : undefined;

  if (row.kind === "state") {
    return (
      <span className="gx-action-row" data-kind="state">
        <span className="gx-action-row__meta">{row.text}</span>
      </span>
    );
  }

  if (row.kind === "action") {
    const Icon = row.def.icon;
    return (
      <span className="gx-action-row" data-kind="action" data-unavailable={unavailable}>
        <span className="gx-action-row__icon" aria-hidden="true">
          <Icon size={14} />
        </span>
        <span className="gx-action-row__title">/{row.def.names[0]}</span>
        {row.def.usage && <span className="gx-action-row__usage">{t(row.def.usage)}</span>}
        <span className="gx-action-row__meta">{reason ?? t(row.def.description)}</span>
      </span>
    );
  }

  if (row.kind === "run") {
    return (
      <span
        className="gx-action-row"
        data-kind="run"
        data-unavailable={unavailable}
        data-problem={row.bound.state === "problem" ? "true" : undefined}
      >
        <span className="gx-action-row__icon" aria-hidden="true">
          <CornerDownLeft size={14} />
        </span>
        <span className="gx-action-row__label">{row.label}</span>
        {(reason ?? row.meta) && <span className="gx-action-row__meta">{reason ?? row.meta}</span>}
      </span>
    );
  }

  return (
    <span className="gx-action-row" data-kind="completion" data-unavailable={unavailable}>
      <span className="gx-action-row__title">{row.entity.label}</span>
      {row.entity.hint && <span className="gx-action-row__usage">{row.entity.hint}</span>}
      {reason && <span className="gx-action-row__meta">{reason}</span>}
    </span>
  );
}

import { useState } from "react";

import { Button } from "@/components/ui/Button";
import { SegmentedControl, type SegmentOption } from "@/components/ui/SegmentedControl";
import { Textarea } from "@/components/ui/Textarea";
import { useI18n } from "@/i18n";
import { formatTime } from "@/screens/session/sessionFormat";
import { turnsLabel } from "../executors";
import { TURNS_MAX } from "../registry";
import { usePuppetSource } from "../useActionSources";
import type { Prefill } from "../types";
import { FormStatus, TargetPicker, counterOf, submitOnModEnter, useFormRun } from "./shared";

import "../actions.css";

// The Direct form: a private stage note for one NPC's next replies (a GM
// Directive), how long it lasts, and a way to clear it.
//
// PRIVACY. The note is `useState` in this component and nothing else: it is
// not lifted, not mirrored into a ref, a key, a tooltip, a title, the URL or
// storage, and it is gone when the form unmounts (including when initialized
// from `prefill?.note` via the Voice Desk's ephemeral in-memory "Edit in form"
// handoff). It leaves through the host's `run` to the server. What the form
// shows afterwards ("Last sent from this browser: 20:15, 3 replies") is the
// host's record of who, how long and when — never of what.

/** How long a directive lasts, as the control offers it; 0 = until cleared. */
const TURN_CHOICES = [1, 3, 5, 0] as const;

function initialTurns(prefill: string | undefined): number {
  const n = Number(prefill);
  return prefill !== undefined && Number.isInteger(n) && n >= 0 && n <= TURNS_MAX ? n : 0;
}

export function DirectForm({ prefill }: { prefill?: Prefill }) {
  const { t, lang } = useI18n();
  const { host, status, run, busy } = useFormRun();
  const puppets = usePuppetSource(host !== null);
  const [target, setTarget] = useState(prefill?.as ?? "");
  const [note, setNote] = useState(prefill?.note ?? "");
  const [turns, setTurns] = useState(() => initialTurns(prefill?.turns));

  if (!host) return null;

  const who = puppets.items.find((e) => e.id === target);
  const counter = counterOf(note, t);
  const ready = who !== undefined && note.trim() !== "" && !counter.over && !busy;
  const submit = async () => {
    if (!ready) return;
    const sent = note;
    const outcome = await run({ action: "direct", agentId: who.id, name: who.label, note: sent, turns });
    // Sent: the draft has done its work — unless it is already the next one,
    // typed while this one was on its way. Refused or unconfirmed: it stays.
    if (outcome.kind === "done") setNote((now) => (now === sent ? "" : now));
  };
  const clear = () => {
    if (who && !busy) void run({ action: "direct", agentId: who.id, name: who.label, note: "", turns: 0 });
  };

  // A duration typed on the line (`turns:2`) that the control has no segment
  // for gets one, so the form never shows something other than what it sends.
  const choices: number[] = TURN_CHOICES.includes(turns as (typeof TURN_CHOICES)[number])
    ? [...TURN_CHOICES]
    : [turns, ...TURN_CHOICES];
  const options: SegmentOption<string>[] = choices.map((n) => ({ value: String(n), label: turnsLabel(n, t) }));

  const last = who ? host.lastDirect(who.id) : undefined;
  const lastTime = last ? formatTime(new Date(last.at), lang) : "";

  return (
    <div
      className="gx-action-form"
      role="group"
      aria-label={t("actions.directTitle")}
      onKeyDown={submitOnModEnter(() => void submit())}
    >
      <TargetPicker source={puppets} value={target} onChange={setTarget} />
      <Textarea
        label={t("actions.formNote")}
        autoGrow
        rows={2}
        maxRows={4}
        value={note}
        onChange={(e) => setNote(e.target.value)}
        autoComplete="off"
        hint={
          <>
            {t("actions.formNoteHint")}
            {counter.hint && <> {counter.hint}</>}
          </>
        }
        error={counter.error}
      />
      <SegmentedControl
        label={t("actions.formTurns")}
        size="sm"
        value={String(turns)}
        onChange={(value) => setTurns(Number(value))}
        options={options}
      />
      <div className="gx-action-form__actions">
        <Button onClick={() => void submit()} loading={busy} disabled={!ready}>
          {t("actions.setDirection")}
        </Button>
        <Button variant="ghost" onClick={clear} disabled={who === undefined || busy}>
          {t("actions.clearDirection")}
        </Button>
      </div>
      {last && (
        <p className="gx-action-form__last">
          {last.cleared
            ? t("actions.lastCleared", { time: lastTime })
            : t("actions.lastSent", { time: lastTime, turns: turnsLabel(last.turns, t) })}
        </p>
      )}
      <FormStatus status={status} />
    </div>
  );
}

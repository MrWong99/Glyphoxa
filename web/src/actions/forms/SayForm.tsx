import { useState } from "react";

import { Button } from "@/components/ui/Button";
import { Textarea } from "@/components/ui/Textarea";
import { useI18n } from "@/i18n";
import { usePuppetSource } from "../useActionSources";
import type { Prefill } from "../types";
import { FormStatus, TargetPicker, counterOf, submitOnModEnter, useFormRun } from "./shared";

import "../actions.css";

// The Say form: an NPC, and what it says word for word. After a line is said
// the NPC stays chosen and the text is cleared — a scene is usually several
// lines from the same mouth. A line that was refused, or not confirmed, stays
// in the field.
//
// The text lives in this component's state and goes to the host's `run` only.

export function SayForm({ prefill }: { prefill?: Prefill }) {
  const { t } = useI18n();
  const { host, status, run, busy } = useFormRun();
  const puppets = usePuppetSource(host !== null);
  const [target, setTarget] = useState(prefill?.as ?? "");
  const [text, setText] = useState(prefill?.text ?? "");

  if (!host) return null;

  const who = puppets.items.find((e) => e.id === target);
  const counter = counterOf(text, t);
  const ready = who !== undefined && text.trim() !== "" && !counter.over && !busy;
  const submit = async () => {
    if (!ready) return;
    const sent = text;
    const outcome = await run({ action: "say", agentId: who.id, name: who.label, text: sent });
    // Said: the line has done its work — unless the GM has typed the next one
    // meanwhile (the field stays editable while this one is on its way).
    if (outcome.kind === "done") setText((now) => (now === sent ? "" : now));
  };

  return (
    <div
      className="gx-action-form"
      role="group"
      aria-label={t("actions.sayTitle")}
      onKeyDown={submitOnModEnter(() => void submit())}
    >
      <TargetPicker source={puppets} value={target} onChange={setTarget} />
      <Textarea
        label={t("actions.formText")}
        autoGrow
        rows={2}
        maxRows={4}
        value={text}
        onChange={(e) => setText(e.target.value)}
        hint={counter.hint}
        error={counter.error}
      />
      <div className="gx-action-form__actions">
        <Button onClick={() => void submit()} loading={busy} disabled={!ready}>
          {t("actions.sayIt")}
        </Button>
      </div>
      <FormStatus status={status} />
    </div>
  );
}

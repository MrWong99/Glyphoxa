import { useState } from "react";
import { RotateCw } from "lucide-react";

import { Button } from "@/components/ui/Button";
import { IconButton } from "@/components/ui/IconButton";
import { Input } from "@/components/ui/Input";
import { useI18n } from "@/i18n";
import { formatTime } from "@/screens/session/sessionFormat";
import { DICE_MAX_COUNT } from "../registry";
import { ROLL_TILES_MAX, RollResult } from "../RollResult";
import type { Prefill } from "../types";
import { FormStatus, submitOnModEnter, useFormRun } from "./shared";

import "../actions.css";

// The Roll form: the dice a table reaches for as buttons, a field for anything
// else, the newest result, and what was rolled before (in this tab's memory —
// a roll is never posted anywhere and only the GM sees it).

/** The dice with a button of their own. */
export const DICE = [4, 6, 8, 10, 12, 20, 100] as const;

export function RollForm({ prefill }: { prefill?: Prefill }) {
  const { t, lang } = useI18n();
  const { host, status, run, busy } = useFormRun();
  const [count, setCount] = useState("1");
  const [expression, setExpression] = useState(prefill?.dice ?? "");

  if (!host) return null;

  // How many of a die its button rolls: the count field, 1 when it is empty or
  // not a number, and never more than the server takes.
  const dice = Math.min(DICE_MAX_COUNT, Math.max(1, Math.floor(Number(count)) || 1));
  const roll = (expr: string) => void run({ action: "roll", expression: expr });
  const rollTyped = () => {
    if (expression.trim() !== "") roll(expression.trim());
  };
  const latest = host.rolls[0];

  return (
    <div className="gx-action-form" role="group" aria-label={t("actions.rollTitle")}>
      <div className="gx-action-form__dice">
        {DICE.map((sides) => {
          const expr = dice === 1 ? `d${sides}` : `${dice}d${sides}`;
          return (
            <Button
              key={sides}
              variant="secondary"
              size="sm"
              aria-label={dice === 1 ? t("actions.rollDie", { sides }) : t("actions.runRoll", { expr })}
              onClick={() => roll(expr)}
            >
              d{sides}
            </Button>
          );
        })}
      </div>

      <div className="gx-action-form__row" onKeyDown={submitOnModEnter(rollTyped)}>
        <Input
          label={t("actions.rollCount")}
          type="number"
          inputMode="numeric"
          min={1}
          max={DICE_MAX_COUNT}
          value={count}
          onChange={(e) => setCount(e.target.value)}
        />
        <Input
          label={t("actions.rollExpression")}
          hint={t("actions.rollExpressionHint")}
          value={expression}
          onChange={(e) => setExpression(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter" && !e.nativeEvent.isComposing) {
              e.preventDefault();
              rollTyped();
            }
          }}
          autoComplete="off"
          spellCheck={false}
          voiceInput={false}
        />
        <Button onClick={rollTyped} loading={busy} disabled={expression.trim() === ""}>
          {t("actions.roll")}
        </Button>
      </div>

      <section className="gx-action-form__result" aria-label={t("actions.rollLatest")}>
        <RollResult entry={latest} />
      </section>
      <FormStatus status={status} quietDone />

      <section className="gx-action-form__history" aria-label={t("actions.rollHistory")}>
        <h3 className="gx-action-form__heading">{t("actions.rollHistory")}</h3>
        {host.rolls.length === 0 ? (
          <p className="gx-action-form__empty">{t("actions.rollHistoryEmpty")}</p>
        ) : (
          <ul className="gx-roll-history">
            {host.rolls.map((entry, i) => (
              <li key={`${entry.at}:${host.rolls.length - i}`} className="gx-roll-history__item">
                <span className="gx-roll-history__expr">{entry.expression}</span>
                <span className="gx-roll-history__rolls">
                  {entry.rolls.slice(0, ROLL_TILES_MAX).join(", ")}
                  {entry.rolls.length > ROLL_TILES_MAX &&
                    ` ${t("actions.moreDice", { n: entry.rolls.length - ROLL_TILES_MAX })}`}
                </span>
                <span className="gx-roll-history__total">{entry.total}</span>
                <time className="gx-roll-history__time" dateTime={new Date(entry.at).toISOString()}>
                  {formatTime(new Date(entry.at), lang)}
                </time>
                <IconButton
                  label={t("actions.rollAgain", { expr: entry.expression })}
                  size="sm"
                  onClick={() => roll(entry.expression)}
                >
                  <RotateCw size={14} />
                </IconButton>
              </li>
            ))}
          </ul>
        )}
      </section>
    </div>
  );
}

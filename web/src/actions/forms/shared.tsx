import { useCallback, useEffect, useRef, useState, type KeyboardEvent, type ReactNode } from "react";

import { Alert } from "@/components/ui/Alert";
import { Button } from "@/components/ui/Button";
import { Combobox } from "@/components/ui/Combobox";
import { Spinner } from "@/components/ui/Spinner";
import { useI18n, type TFunc } from "@/i18n";
import { useActionHost } from "../ActionHost";
import { textLength } from "../bind";
import { TEXT_MAX } from "../registry";
import { inlineReporter, type InlineStatus } from "../reporters";
import type { Source } from "../useActionSources";
import type { Invocation, Outcome } from "../types";

// What the Table Action forms share: running through the host with the result
// reported inside the form, the target picker, and the character counter.

/**
 * Runs Table Actions for a form and holds what the form shows about them. The
 * outcome is reported INLINE (the form may sit in a sheet, where a toast would
 * be hidden behind the modal); if the form is gone by the time a slow run
 * ends, it is said as a toast instead.
 */
export function useFormRun() {
  const host = useActionHost();
  const [status, setStatus] = useState<InlineStatus | null>(null);
  const [running, setRunning] = useState(0);
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  const run = useCallback(
    async (inv: Invocation): Promise<Outcome> => {
      if (!host) return { kind: "cancelled" };
      setRunning((n) => n + 1);
      try {
        return await host.run(inv, inlineReporter(setStatus, mounted), "form");
      } finally {
        if (mounted.current) setRunning((n) => n - 1);
      }
    },
    [host],
  );

  return { host, status, run, busy: running > 0 };
}

/**
 * What a form says about its last run. Progress and success go into a status
 * region that is always there (a live region announces changes, so it must
 * exist before the first one); a refusal is an Alert, with its remedy as a
 * button; an unconfirmed run is a warning and offers no retry — it may still
 * take effect.
 */
export function FormStatus({ status, quietDone = false }: { status: InlineStatus | null; quietDone?: boolean }) {
  let quiet: ReactNode = null;
  if (status?.kind === "pending") {
    quiet = (
      <>
        <Spinner size={14} /> {status.message}
      </>
    );
  } else if (status?.kind === "done" && !quietDone) quiet = status.message;
  else if (status?.kind === "cancelled") quiet = status.message ?? null;

  return (
    <>
      <p className="gx-action-form__status" role="status">
        {quiet}
      </p>
      {status?.kind === "refused" && (
        <Alert
          tone="danger"
          action={
            status.remedy && (
              <Button size="sm" variant="secondary" onClick={status.remedy.run}>
                {status.remedy.label}
              </Button>
            )
          }
        >
          {status.message}
        </Alert>
      )}
      {status?.kind === "unconfirmed" && <Alert tone="warning">{status.message}</Alert>}
    </>
  );
}

/**
 * Ctrl/Cmd+Enter submits a form from any of its fields — unless a field has
 * already taken the key (one whose own Enter submits): once is enough.
 */
export function submitOnModEnter(submit: () => void) {
  return (e: KeyboardEvent) => {
    if (e.defaultPrevented) return;
    if (e.key !== "Enter" || !(e.ctrlKey || e.metaKey) || e.nativeEvent.isComposing) return;
    e.preventDefault();
    submit();
  };
}

/** Who a Say or a Direct goes to. One that cannot be used is listed with the reason beside its name. */
export function TargetPicker({
  source,
  value,
  onChange,
}: {
  source: Source;
  value: string;
  onChange: (id: string) => void;
}) {
  const { t } = useI18n();
  const options = source.items.map((e) => {
    const note = e.blocked ?? e.hint;
    return { value: e.id, label: note ? `${e.label} · ${note}` : e.label };
  });
  const what = t("actions.kindNpcs");
  return (
    <Combobox
      label={t("actions.formTarget")}
      options={options}
      value={value || undefined}
      onValueChange={onChange}
      disabled={source.state !== "ready"}
      placeholder={
        source.state === "error"
          ? t("actions.loadFailed", { what })
          : source.state === "ready"
            ? t("actions.formTargetPlaceholder")
            : t("actions.loading", { what })
      }
      searchPlaceholder={t("actions.formTargetSearch")}
      emptyText={t("actions.formTargetEmpty")}
    />
  );
}

/** From this many characters on, a text field says how many are left. */
export const COUNTER_FROM = 800;
/** From this many on, it says so in the warning tone. */
export const COUNTER_WARN_FROM = 900;

/**
 * The counter of a text with the server's 1000-character Field Cap, as the
 * `hint` or `error` of a Textarea (which wires either to the field with
 * aria-describedby): nothing while there is plenty of room, "N characters
 * left" from 800, the warning tone from 900, and an error once it is over.
 */
export function counterOf(text: string, t: TFunc): { hint: ReactNode; error: ReactNode; over: boolean } {
  const n = textLength(text);
  if (n > TEXT_MAX) return { hint: null, error: t("actions.charsOver", { n: n - TEXT_MAX }), over: true };
  if (n < COUNTER_FROM) return { hint: null, error: null, over: false };
  return {
    hint: (
      <span className="gx-action-form__counter" data-tone={n >= COUNTER_WARN_FROM ? "warning" : undefined}>
        {t("actions.charsLeft", { n: TEXT_MAX - n })}
      </span>
    ),
    error: null,
    over: false,
  };
}

import {
  forwardRef,
  useCallback,
  useEffect,
  useId,
  useImperativeHandle,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ComponentType,
  type KeyboardEvent,
  type ReactNode,
  type RefObject,
} from "react";
import { Command } from "cmdk";
import { ChevronDown, CircleCheck, CornerDownLeft, Radio, Sparkles, X } from "lucide-react";

import { ActionRowView, rowReason, rowValue } from "@/actions/ActionRowView";
import { useActionHost } from "@/actions/ActionHost";
import { availability } from "@/actions/availability";
import { DirectForm } from "@/actions/forms/DirectForm";
import { RollForm } from "@/actions/forms/RollForm";
import { SayForm } from "@/actions/forms/SayForm";
import { WhereForm } from "@/actions/forms/WhereForm";
import { ACTIONS, actionById } from "@/actions/registry";
import { inlineReporter, type InlineStatus } from "@/actions/reporters";
import { RollResult } from "@/actions/RollResult";
import type { ActionDef, ActionId, ActionRow, FormName, Invocation, Prefill, Reporter } from "@/actions/types";
import { useActionLine } from "@/actions/useActionLine";
import { useActiveOption } from "@/actions/useActiveOption";
import { Alert } from "@/components/ui/Alert";
import { Button } from "@/components/ui/Button";
import { Dialog } from "@/components/ui/Dialog";
import { IconButton } from "@/components/ui/IconButton";
import { Menu, MenuItem } from "@/components/ui/Menu";
import { Popover } from "@/components/ui/Popover";
import { Spinner } from "@/components/ui/Spinner";
import { usePopoverDismiss } from "@/components/ui/usePopoverDismiss";
import { useI18n } from "@/i18n";
import { computeInsertedText } from "@/lib/insertText";
import { VoiceMicButton } from "@/components/ui/VoiceMicButton";
import { useAtMost } from "@/lib/useAtMost";
import { useLiveSession } from "@/lib/useLiveSession";
import { VoiceDesk } from "./VoiceDesk";

import "@/actions/actions.css";
import "./actionBar.css";

// The Action bar (ADR-0070): the Table Actions on the Session screen, docked
// under the control card — so it sticks with the bar while a session is live.
//
//   Roll · Say · Direct · Where · More ▾     / [ type a table action …… ]  Run ↵
//                                              ┌ suggestions, in place ┐
//   the last result, or why nothing ran
//
// Two ways in, one engine (useActionLine → the host's `run`):
//
//   the tiles   the four actions a table reaches for most, each a real form in
//               a popover; "More" holds the other eight.
//   the line    the same actions typed, as on Discord: `/say Bart Hello`.
//               "/" anywhere on the screen puts the caret here.
//
// What a run did is said HERE, inline (the status region; a refusal is an
// Alert), never as a toast as well — the surface the GM asked on is still on
// screen (the feedback rule, ADR-0017).
//
// The line is a text field first. Typing never runs anything and never opens a
// form; Escape closes the list and then leaves the field, and never throws the
// draft away; Tab only completes when a completion is highlighted, and
// otherwise moves on like in any other field.
//
// On a phone the bar is one button that opens the same line and tiles in a
// sheet; a tile's form then opens inline below them (no popover inside a
// sheet), and a refusal is an Alert in the sheet (a toast would sit behind it).

const FORMS: Record<FormName, ComponentType<{ prefill?: Prefill }>> = {
  roll: RollForm,
  say: SayForm,
  direct: DirectForm,
  where: WhereForm,
};

/** The actions with a tile of their own, in the order a table reaches for them. */
const TILES: readonly FormName[] = ["roll", "say", "direct", "where"];
/** Everything else sits behind "More". */
const MORE: readonly ActionDef[] = ACTIONS.filter((def) => def.form === undefined);
/** What a "More" item with nothing to fill in runs at once. */
const RUNS_AT_ONCE: Partial<Record<ActionId, Invocation>> = {
  end: { action: "end" },
  muteall: { action: "muteall", muted: true },
};

/** A form the bar shows: which, and what it starts with. */
type OpenForm = { name: FormName; prefill: Prefill; key: number };

type LineApi = {
  /** Brings the line on screen and puts the caret in it. */
  focus(): void;
  /** Writes `text` into the line and opens the list under it. */
  prefill(text: string): void;
};

export type ActionBarProps = {
  /** True while the list under the line is open: the Session screen lifts its sticky top above the voice strip. */
  onListOpenChange?: (open: boolean) => void;
};

function typingElsewhere(target: EventTarget | null): boolean {
  if (!(target instanceof Element)) return false;
  return target.closest('input, textarea, select, [contenteditable]:not([contenteditable="false"])') !== null;
}

export const ActionBar = forwardRef<HTMLDivElement, ActionBarProps>(function ActionBar(
  { onListOpenChange },
  ref,
) {
  const { t } = useI18n();
  const host = useActionHost();
  const phone = useAtMost("phone");
  const { partyMarker } = useLiveSession();

  // The draft lives here, above the sheet: closing the sheet keeps it.
  const [text, setText] = useState("");
  const [status, setStatus] = useState<InlineStatus | null>(null);
  const [form, setForm] = useState<OpenForm | null>(null);
  const [sheetOpen, setSheetOpen] = useState(false);
  const lineRef = useRef<LineApi | null>(null);
  // True while the status region is on screen. A run that outlives it (the
  // sheet was closed while a recap was being written) reports as a toast.
  const statusShown = useRef(false);
  const formKeys = useRef(0);
  const toLineAfterMenu = useRef(false);
  const formsId = useId();

  const report = useCallback((): Reporter => inlineReporter(setStatus, statusShown), []);

  // Whether the form on screen was asked for from the line; read as it closes.
  const requestedForm = useRef(false);
  const openForm = useCallback((name: FormName, prefill: Prefill, requested: boolean) => {
    formKeys.current += 1;
    requestedForm.current = requested;
    setForm({ name, prefill, key: formKeys.current });
  }, []);

  // A form is open in the layout it was opened in, and goes with it: the one
  // state drives the sheet's inline form and the wide bar's popover, so a form
  // left open in a sheet that was closed came back as a popover, by itself,
  // the moment the window was widened. (Before the effect below, so that a
  // form asked for in the same breath is not the one closed.)
  const wasPhone = useRef(phone);
  useEffect(() => {
    if (wasPhone.current === phone) return;
    wasPhone.current = phone;
    setForm(null);
    setSheetOpen(false);
  }, [phone]);

  // A form somebody asked for — the line's Enter on `/say Bart`, or the
  // palette — is taken over here and the request withdrawn, so coming back to
  // this screen later does not open it a second time.
  const request = host?.formRequest ?? null;
  const closeRequest = host?.closeForm;
  useEffect(() => {
    if (!request) return;
    openForm(request.form, request.prefill, true);
    if (phone) setSheetOpen(true);
    closeRequest?.();
  }, [request, closeRequest, openForm, phone]);

  // In the sheet a form that was asked for opens in the flow, below the line
  // and the tiles — possibly below the fold, and with the caret still in the
  // line that asked. A popover (the wide bar) takes focus as it opens; here it
  // is given: to the form's first control, scrolled into view.
  const inlineForm = useRef<HTMLDivElement>(null);
  const formKey = form?.key;
  useEffect(() => {
    if (!phone || !sheetOpen || formKey === undefined || !requestedForm.current) return;
    requestedForm.current = false;
    const first = inlineForm.current?.querySelector<HTMLElement>(
      "button:not(:disabled), input:not(:disabled), textarea:not(:disabled)",
    );
    if (!first) return;
    first.focus({ preventScroll: true });
    inlineForm.current?.scrollIntoView({ block: "nearest" });
  }, [phone, sheetOpen, formKey]);

  // "/" from anywhere on the screen. No shift test: on a German keyboard "/" is
  // Shift+7. Not while the GM is typing somewhere else, and not while a
  // dialog, a menu or a popover is open — the key belongs to that layer.
  useEffect(() => {
    const onKey = (e: globalThis.KeyboardEvent) => {
      if (e.key !== "/" || e.defaultPrevented) return;
      if (e.ctrlKey || e.metaKey || e.altKey) return;
      if (e.isComposing || e.keyCode === 229) return;
      if (typingElsewhere(e.target)) return;
      if (document.querySelector('[role="dialog"],[role="alertdialog"],[role="menu"]')) return;
      e.preventDefault();
      if (lineRef.current) lineRef.current.focus();
      // The phone bar: the line is in the sheet, which focuses it as it opens.
      else setSheetOpen(true);
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  if (!host) return null;

  const runNow = (inv: Invocation) => void host.run(inv, report(), "bar");
  const pickMore = (def: ActionDef) => {
    const direct = RUNS_AT_ONCE[def.id];
    if (direct) {
      runNow(direct);
      return;
    }
    // One with something to fill in is started on the line: `/mute ` and the
    // list of who can be muted.
    toLineAfterMenu.current = true;
    lineRef.current?.prefill(`/${def.names[0]} `);
  };
  // What the bar says when the line is edited: a refusal was about the line as
  // it stood. A result, and an unconfirmed run, stay until the next run.
  const onEdit = () => setStatus((prev) => (prev?.kind === "refused" || prev?.kind === "cancelled" ? null : prev));

  const place = partyMarker && partyMarker.mapId !== ""
    ? partyMarker.pinLabel !== ""
      ? `${partyMarker.mapName} · ${partyMarker.pinLabel}`
      : partyMarker.mapName
    : null;
  const tileLabel = (name: FormName): ReactNode => (
    <>
      {t(actionById(name).title)}
      {name === "where" && place && (
        <>
          {/* For the tile's name as it is read out ("Where Saltmarsh"); on
              screen the gap is the note's margin. */}{" "}
          {/* Cut short on the tile (actionBar.css); the title has it in full. */}
          <span className="gx-actionbar__tile-note" title={place}>
            {place}
          </span>
        </>
      )}
    </>
  );

  const more = (
    <Menu
      align="start"
      trigger={
        <Button variant="ghost" size="sm" iconEnd={<ChevronDown size={14} />}>
          {t("actions.more")}
        </Button>
      }
      onCloseAutoFocus={(event) => {
        // The item put the caret into the line; the trigger must not take it back.
        if (!toLineAfterMenu.current) return;
        toLineAfterMenu.current = false;
        event.preventDefault();
      }}
    >
      {MORE.map((def) => (
        <MenuItem key={def.id} icon={<def.icon />} hint={`/${def.names[0]}`} onSelect={() => pickMore(def)}>
          {t(def.title)}
        </MenuItem>
      ))}
    </Menu>
  );

  const line = (
    <BarLine
      ref={lineRef}
      text={text}
      onText={setText}
      onEdit={onEdit}
      report={report}
      onListOpenChange={phone ? undefined : onListOpenChange}
    />
  );

  // The session runs in another campaign of this Tenant: nothing live can be
  // done from here, and the way there is one press.
  const elsewhere = !host.env.live && host.env.liveAnywhere && host.env.goToLive && (
    <p className="gx-actionbar__hint">
      <Radio size={14} aria-hidden="true" />
      <span>{t("actions.liveElsewhere")}</span>
      <Button variant="ghost" size="sm" onClick={host.env.goToLive}>
        {t("actions.goToLive")}
      </Button>
    </p>
  );

  const statusRegion = (
    <BarStatus
      status={status}
      shown={statusShown}
      onDismiss={() => setStatus(null)}
      // The button that cleared a result is gone with it: the caret goes to
      // the line rather than nowhere.
      onClear={() => {
        setStatus(null);
        lineRef.current?.focus();
      }}
    />
  );

  const voiceDesk = (
    <VoiceDesk
      report={report}
      onOpenForm={(name, prefill) => {
        openForm(name, prefill, true);
        if (phone) setSheetOpen(true);
      }}
      onPrefillLine={(next) => {
        if (phone) {
          setText(next);
          setSheetOpen(true);
        } else {
          lineRef.current?.prefill(next);
        }
      }}
    />
  );

  if (phone) {
    return (
      <>
        <div ref={ref} className="gx-actionbar gx-actionbar--compact" data-guide-target="session.action-bar">
          <Button
            variant="secondary"
            size="sm"
            block
            iconStart={<Sparkles size={15} />}
            aria-keyshortcuts="/"
            onClick={() => setSheetOpen(true)}
          >
            {t("actions.openSheet")}
          </Button>
          {voiceDesk}
        </div>
        <Dialog
          variant="sheet"
          open={sheetOpen}
          onOpenChange={(open) => {
            setSheetOpen(open);
            // The form goes with the sheet it was opened in.
            if (!open) setForm(null);
          }}
          title={t("actions.name")}
        >
          <div className="gx-actionbar gx-actionbar--sheet">
            {line}
            {elsewhere}
            {statusRegion}
            <div className="gx-actionbar__tiles">
              {TILES.map((name) => {
                const def = actionById(name);
                const active = form?.name === name;
                return (
                  <Button
                    key={name}
                    variant={active ? "secondary" : "ghost"}
                    size="sm"
                    iconStart={<def.icon size={15} />}
                    aria-expanded={active}
                    aria-controls={formsId}
                    onClick={() => (active ? setForm(null) : openForm(name, {}, false))}
                  >
                    {tileLabel(name)}
                  </Button>
                );
              })}
              {more}
            </div>
            <div id={formsId} ref={inlineForm} className="gx-actionbar__inline-form">
              {form && <FormPanel key={form.key} name={form.name} prefill={form.prefill} />}
            </div>
          </div>
        </Dialog>
      </>
    );
  }

  return (
    <div
      ref={ref}
      className="gx-actionbar"
      role="group"
      aria-label={t("actions.barLabel")}
      data-guide-target="session.action-bar"
    >
      <div className="gx-actionbar__tiles">
        {TILES.map((name) => {
          const def = actionById(name);
          const shown = form?.name === name ? form : null;
          return (
            <Popover
              key={name}
              label={t(def.title)}
              className="gx-actionbar__popover"
              open={shown !== null}
              onOpenChange={(next) => (next ? openForm(name, {}, false) : setForm(null))}
              onCloseAutoFocus={(event) => {
                // Asked for from the line: that is where the GM was typing, so
                // that is where focus returns — unless a press elsewhere has
                // already put it somewhere.
                if (!requestedForm.current || !lineRef.current) return;
                requestedForm.current = false;
                const active = document.activeElement;
                if (active instanceof HTMLElement && active !== document.body && active.isConnected) return;
                event.preventDefault();
                lineRef.current.focus();
              }}
              trigger={
                <Button variant="ghost" size="sm" iconStart={<def.icon size={15} />}>
                  {tileLabel(name)}
                </Button>
              }
            >
              {shown && (
                <FormPanel key={shown.key} name={name} prefill={shown.prefill} onRemedy={() => setForm(null)} />
              )}
            </Popover>
          );
        })}
        {more}
      </div>
      {line}
      {voiceDesk}
      {elsewhere}
      {statusRegion}
    </div>
  );
});

// The form of one tile — or, while its action cannot run (Say with no live
// session), the reason and the way out. A tile is never disabled: a control
// that does nothing explains nothing.
function FormPanel({ name, prefill, onRemedy }: { name: FormName; prefill: Prefill; onRemedy?: () => void }) {
  const { t } = useI18n();
  const host = useActionHost();
  if (!host) return null;
  const def = actionById(name);
  const avail = availability(def, host.env, t);
  if (!avail.ok) {
    const { remedy } = avail;
    return (
      <div className="gx-actionbar__blocked" role="group" aria-label={t(def.title)}>
        <p className="gx-actionbar__blocked-reason">{avail.reason}</p>
        {remedy && (
          <Button
            variant="secondary"
            size="sm"
            onClick={() => {
              onRemedy?.();
              remedy.run();
            }}
          >
            {remedy.label}
          </Button>
        )}
      </div>
    );
  }
  const Form = FORMS[name];
  return <Form prefill={prefill} />;
}

// What the bar says about the last run. The status region and the dice result
// are always in the document (a live region announces what CHANGES inside it,
// so it has to exist first) and take no room while they are empty.
function BarStatus({
  status,
  shown,
  onDismiss,
  onClear,
}: {
  status: InlineStatus | null;
  shown: RefObject<boolean>;
  onDismiss: () => void;
  /** Clears a finished run's result (and says where focus goes). */
  onClear: () => void;
}) {
  const { t } = useI18n();
  useEffect(() => {
    shown.current = true;
    return () => {
      shown.current = false;
    };
  }, [shown]);

  const roll = status?.kind === "done" ? status.roll : undefined;
  // "Pick a voice channel." is the next step, not a failure.
  const prompt = status?.kind === "refused" && status.code === "pick_channel";
  let icon: ReactNode = null;
  let said: string | null = null;
  if (status?.kind === "pending") {
    icon = <Spinner size={14} />;
    said = status.message;
  } else if (status?.kind === "done" && !roll) {
    icon = <CircleCheck size={14} aria-hidden="true" className="gx-actionbar__done-icon" />;
    said = status.message;
  } else if (status?.kind === "cancelled") said = status.message ?? null;
  else if (prompt) said = status.message;

  const empty = said === null && !roll;
  return (
    <>
      {/* Either the row or nothing to see — never both classes: the row's own
          box would undo what hides it. */}
      <div className={empty ? "gx-visually-hidden" : "gx-actionbar__status"}>
        <p className="gx-actionbar__status-text" role="status" aria-live="polite">
          {said !== null && (
            // Keyed by what it says, so a new sentence fades in.
            <span className="gx-actionbar__said" key={`${status?.kind}:${said}`}>
              {icon}
              {said}
            </span>
          )}
        </p>
        <div className="gx-actionbar__roll">
          {roll && (
            <span className="gx-actionbar__roll-expr" aria-hidden="true">
              {roll.expression}
            </span>
          )}
          <RollResult entry={roll} />
        </div>
        {/* A result stays until the next run — in the sticky top of a live
            session, where twenty dice are three rows of the transcript. So it
            can be put away, like the refusals below. */}
        {status?.kind === "done" && (
          <IconButton
            label={t("common.dismiss")}
            size="sm"
            className="gx-actionbar__status-dismiss"
            onClick={onClear}
          >
            <X size={15} />
          </IconButton>
        )}
      </div>
      {status?.kind === "refused" && !prompt && (
        <Alert
          tone="danger"
          className="gx-actionbar__alert"
          onDismiss={onDismiss}
          action={
            status.remedy && (
              <Button variant="secondary" size="sm" onClick={status.remedy.run}>
                {status.remedy.label}
              </Button>
            )
          }
        >
          {status.message}
        </Alert>
      )}
      {/* Not confirmed is not failed: a warning, and deliberately no retry —
          a second try could make an NPC say it twice. */}
      {status?.kind === "unconfirmed" && (
        <Alert tone="warning" className="gx-actionbar__alert" onDismiss={onDismiss}>
          {status.message}
        </Alert>
      )}
    </>
  );
}

// The line: a cmdk combobox whose list opens in place. cmdk supplies the
// listbox and the highlighted option; the keys that make it a command line
// are handled here, on the input, before cmdk sees them — and so are the two
// attributes cmdk cannot get right for a list that opens, closes and has its
// highlight reset from outside (aria-expanded, aria-activedescendant).
const BarLine = forwardRef<
  LineApi,
  {
    text: string;
    onText: (text: string) => void;
    onEdit: () => void;
    report: () => Reporter;
    onListOpenChange?: (open: boolean) => void;
  }
>(function BarLine({ text, onText, onEdit, report, onListOpenChange }, ref) {
  const { t } = useI18n();
  const host = useActionHost();
  const wrapRef = useRef<HTMLDivElement | null>(null);
  const inputRef = useRef<HTMLInputElement | null>(null);
  const [open, setOpen] = useState(false);
  const [focused, setFocused] = useState(false);
  const [caretAtEnd, setCaretAtEnd] = useState(true);
  const [selected, setSelected] = useState("");
  // Where in the history the line is while ArrowUp walks it; -1 = not walking.
  const [recall, setRecall] = useState(-1);
  const [running, setRunning] = useState(0);
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  const textRef = useRef(text);
  textRef.current = text;

  // Nothing is read while the GM is elsewhere: a list is fetched once the line
  // has the caret and names an action that needs it.
  const line = useActionLine(text, "bar", { active: focused || open, caretAtEnd });
  const rows = line.rows;
  const listed = open && rows.length > 0;
  const values = useMemo(() => rows.map(rowValue), [rows]);
  const highlighted = listed ? rows.find((_, i) => values[i] === selected) : undefined;

  // One row is always highlighted while the list is open — the first that can
  // be chosen — so Enter and Tab have something to act on from the first key.
  // Whenever the rows themselves change the highlight goes back to the first:
  // by typing (cmdk does the same on its own), and also when a list arrives
  // after the last keystroke — `/mute Ba`, then the NPCs load — so that Enter
  // takes "Bart" and not the "No NPC called Ba" that stood there before. The
  // arrows move it from there (cmdk, through onValueChange).
  const firstValue = useMemo(() => values.find((_, i) => rows[i].kind !== "state") ?? "", [values, rows]);
  const rowsKey = values.join("\n");
  useLayoutEffect(() => {
    setSelected(listed ? firstValue : "");
    // firstValue is derived from the rows the key stands for.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [listed, rowsKey]);

  // cmdk writes aria-expanded="true" on its input, whatever is on screen. The
  // list here opens and closes, so the attribute is set from that after every
  // render (React does not touch an attribute whose prop did not change).
  useLayoutEffect(() => {
    inputRef.current?.setAttribute("aria-expanded", listed ? "true" : "false");
  });
  // And aria-activedescendant follows the option that is highlighted, not the
  // one cmdk last moved to itself: what is announced is what Enter takes.
  useActiveOption(inputRef);

  useEffect(() => {
    onListOpenChange?.(listed);
  }, [listed, onListOpenChange]);
  useEffect(() => () => onListOpenChange?.(false), [onListOpenChange]);

  usePopoverDismiss(wrapRef, open, () => setOpen(false));

  const focusLine = useCallback(() => {
    const input = inputRef.current;
    if (!input) return;
    wrapRef.current?.scrollIntoView?.({ block: "nearest" });
    input.focus();
    const end = input.value.length;
    input.setSelectionRange?.(end, end);
  }, []);
  // The caret goes to the end of a text that was written for the GM — once the
  // input holds it.
  const caretToEnd = useRef(false);
  useLayoutEffect(() => {
    if (!caretToEnd.current) return;
    caretToEnd.current = false;
    const input = inputRef.current;
    if (!input) return;
    const end = input.value.length;
    input.setSelectionRange?.(end, end);
  });
  const write = useCallback(
    (next: string, thenOpen: boolean) => {
      onText(next);
      setRecall(-1);
      setCaretAtEnd(true);
      setOpen(thenOpen);
      caretToEnd.current = true;
      inputRef.current?.focus();
    },
    [onText],
  );
  useImperativeHandle(ref, () => ({ focus: focusLine, prefill: (next) => write(next, true) }), [focusLine, write]);

  const syncCaret = () => {
    const input = inputRef.current;
    if (!input) return;
    const end = input.value.length;
    setCaretAtEnd(input.selectionStart === end && input.selectionEnd === end);
  };

  if (!host) return null;

  // A name or a value taken into the line; the list stays open for what comes next.
  const take = (row: ActionRow) => write(line.accept(row), true);

  const submit = async () => {
    if (text.trim() === "") return;
    const submitted = text;
    setOpen(false);
    setRecall(-1);
    setRunning((n) => n + 1);
    try {
      const result = await line.submit(report());
      // The line is rewritten only if it still reads what was run: the GM may
      // have typed on while a slow run was under way.
      if (result.text !== null && alive.current && textRef.current === submitted) onText(result.text);
    } finally {
      if (alive.current) setRunning((n) => n - 1);
    }
  };

  const walkHistory = (step: 1 | -1) => {
    const next = recall + step;
    if (next >= host.history.length) return;
    setRecall(next);
    onText(next < 0 ? "" : host.history[next]);
    setCaretAtEnd(true);
    caretToEnd.current = true;
  };
  const walking = recall >= 0 && text === host.history[recall];

  const onKeyDown = (e: KeyboardEvent<HTMLInputElement>) => {
    // A key that belongs to an input method composing a character is not ours.
    if (e.nativeEvent.isComposing || e.keyCode === 229) return;
    switch (e.key) {
      case "Enter": {
        e.preventDefault();
        const row = e.ctrlKey || e.metaKey ? undefined : highlighted;
        if (row && (row.kind === "action" || row.kind === "completion")) take(row);
        else void submit();
        return;
      }
      case "Tab": {
        // Only a highlighted completion makes Tab ours. Otherwise — and for
        // Shift+Tab always — focus moves on, as from any other field.
        if (e.shiftKey || !highlighted) return;
        if (highlighted.kind !== "action" && highlighted.kind !== "completion") return;
        e.preventDefault();
        e.stopPropagation();
        take(highlighted);
        return;
      }
      case "Escape": {
        // First the list, then the field. Never the draft.
        if (listed) {
          e.preventDefault();
          e.stopPropagation();
          setOpen(false);
        } else {
          e.currentTarget.blur();
        }
        return;
      }
      case "ArrowDown": {
        if (listed) return; // cmdk moves the highlight
        e.preventDefault();
        e.stopPropagation();
        if (walking) walkHistory(-1);
        else setOpen(true);
        return;
      }
      case "ArrowUp": {
        if (listed) return;
        e.stopPropagation();
        if (text === "" || walking) {
          e.preventDefault();
          walkHistory(1);
        }
        return;
      }
      case "Home":
      case "End":
        // In a text field these move the caret; cmdk would take them for the list.
        e.stopPropagation();
        return;
    }
  };

  return (
    <div
      ref={wrapRef}
      className="gx-actionbar__line"
      onFocus={() => setFocused(true)}
      onBlur={(e) => {
        if (e.currentTarget.contains(e.relatedTarget)) return;
        setFocused(false);
        setOpen(false);
      }}
    >
      <Command
        shouldFilter={false}
        loop
        label={t("actions.lineLabel")}
        value={selected}
        onValueChange={setSelected}
        // A text field: Ctrl+K opens the palette and Ctrl+J/N/P are the
        // browser's, not moves in the list.
        vimBindings={false}
        className="gx-actionbar__command"
      >
        <div className="gx-actionbar__field">
          <kbd className="gx-actionbar__prompt" aria-hidden="true">
            /
          </kbd>
          <Command.Input
            ref={inputRef}
            className="gx-input gx-actionbar__input gx-input--has-mic"
            placeholder={t("actions.linePlaceholder")}
            aria-keyshortcuts="/"
            value={text}
            onValueChange={(next) => {
              onText(next);
              onEdit();
              setRecall(-1);
              setOpen(next.trim() !== "");
              const input = inputRef.current;
              setCaretAtEnd(!input || input.selectionStart === null || input.selectionStart >= next.length);
            }}
            onKeyDown={onKeyDown}
            onSelect={syncCaret}
            onKeyUp={syncCaret}
            onClick={syncCaret}
          />
          <VoiceMicButton
            placement="input"
            onTranscript={(spoken) => {
              const el = inputRef.current;
              const next = computeInsertedText(
                text,
                spoken,
                el?.selectionStart ?? null,
                el?.selectionEnd ?? null,
              );
              onText(next.value);
              onEdit();
              setRecall(-1);
              setOpen(next.value.trim() !== "");
              setCaretAtEnd(next.caret >= next.value.length);
              el?.focus();
            }}
          />
        </div>
        <Command.List
          className="gx-actionbar__list gx-select__content"
          label={t("actions.groupHeading")}
          hidden={!listed}
          // A press on a row must not take focus out of the line (it would
          // close the list before the click lands).
          onMouseDown={(e) => e.preventDefault()}
        >
          {listed &&
            rows.map((row, i) =>
              row.kind === "state" ? (
                <div key={values[i]} className="gx-actionbar__state" role="presentation">
                  <ActionRowView row={row} />
                </div>
              ) : (
                <Command.Item
                  key={values[i]}
                  value={values[i]}
                  className="gx-select__item gx-actionbar__item"
                  // Listed, never disabled: cmdk skips a disabled item, and the
                  // reason is the point of showing it.
                  data-unavailable={rowReason(row) !== null ? "true" : undefined}
                  onSelect={() => {
                    if (row.kind === "run") void submit();
                    else take(row);
                  }}
                >
                  <ActionRowView row={row} />
                </Command.Item>
              ),
            )}
        </Command.List>
      </Command>
      <Button
        variant="secondary"
        size="sm"
        className="gx-actionbar__run"
        iconEnd={<CornerDownLeft size={14} />}
        loading={running > 0}
        disabled={text.trim() === ""}
        onClick={() => {
          inputRef.current?.focus();
          void submit();
        }}
      >
        {t("actions.run")}
      </Button>
    </div>
  );
});

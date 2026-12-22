import { useEffect, useState, type ReactNode } from "react";
import * as RAlert from "@radix-ui/react-alert-dialog";

import { Button } from "./Button";
import { Input } from "./Input";
import { useRestoreFocus } from "./useRestoreFocus";
import { useI18n } from "@/i18n";

// ConfirmDialog — a modal confirmation gate on a Radix AlertDialog (ADR-0017:
// Radix backs the accessibility-heavy primitives). Built for destructive actions
// that must not fire on a single click (#209 hard-delete): the caller drives it
// controlled via `open`, issues the side effect in `onConfirm`, and clears its
// state in `onOpenChange`. AlertDialog's native behaviour supplies the rest —
// Escape and Cancel dismiss without confirming, focus is trapped, and the
// overlay does NOT close on click (a mis-click can't destroy data).
//
// For irreversible deletes (#269 campaign hard-delete) pass `confirmText`: the
// dialog then renders a text field and keeps confirm disabled until the operator
// re-types that exact string (e.g. the campaign name). The typed value resets
// whenever the dialog closes, so a reopened dialog never inherits a prior entry.
//
// It is always driven controlled, so it has no Radix Trigger for Radix to give
// focus back to; useRestoreFocus returns focus to whatever opened it (when that
// element still exists) instead of leaving a keyboard user on <body>.

export function ConfirmDialog({
  open,
  onOpenChange,
  title,
  description,
  confirmLabel,
  cancelLabel,
  onConfirm,
  confirmDisabled = false,
  destructive = true,
  confirmText,
  confirmTextLabel,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: ReactNode;
  description?: ReactNode;
  confirmLabel?: string;
  cancelLabel?: string;
  onConfirm: () => void;
  confirmDisabled?: boolean;
  destructive?: boolean;
  // confirmText, when set, gates confirm behind an exact re-typed match (#269).
  confirmText?: string;
  // confirmTextLabel labels the confirmation field; defaults to a generic prompt.
  confirmTextLabel?: ReactNode;
}) {
  const { t } = useI18n();
  const restoreFocus = useRestoreFocus();
  const [typed, setTyped] = useState("");

  // Default labels resolve here, not in the parameter list — a default
  // parameter can't call hooks, and the fallbacks must follow the live display
  // language. An explicit prop still wins.
  const confirmLabelText = confirmLabel ?? t("common.delete");
  const cancelLabelText = cancelLabel ?? t("common.cancel");

  // Reset the typed value whenever the dialog is closed — keyed on `open` rather
  // than the Radix onOpenChange callback so it fires for BOTH close paths: the
  // native Cancel/Escape (which flows through onOpenChange) AND a programmatic
  // close by the caller (e.g. a delete's onSuccess flipping `open` to false,
  // which bypasses onOpenChange). Either way a reopened dialog starts empty, so a
  // stale match can't let the next open confirm without a fresh re-type.
  useEffect(() => {
    if (!open) setTyped("");
  }, [open]);

  const typedGateOpen = confirmText === undefined || typed === confirmText;
  const disabled = confirmDisabled || !typedGateOpen;

  return (
    <RAlert.Root open={open} onOpenChange={onOpenChange}>
      <RAlert.Portal>
        <RAlert.Overlay className="gx-confirm__overlay" />
        {/* Radix auto-wires aria-describedby to the Description below when present. */}
        <RAlert.Content className="gx-confirm" {...restoreFocus}>
          <RAlert.Title className="gx-confirm__title">{title}</RAlert.Title>
          {description && (
            <RAlert.Description className="gx-confirm__desc">{description}</RAlert.Description>
          )}
          {confirmText !== undefined && (
            <Input
              label={confirmTextLabel ?? t("components.typeToConfirm", { text: confirmText })}
              value={typed}
              onChange={(e) => setTyped(e.target.value)}
              autoComplete="off"
              autoFocus
              voiceInput={false}
              data-testid="confirm-text-input"
            />
          )}
          <div className="gx-confirm__actions">
            <RAlert.Cancel asChild>
              <Button variant="ghost">{cancelLabelText}</Button>
            </RAlert.Cancel>
            <RAlert.Action asChild>
              <Button
                variant={destructive ? "danger" : "primary"}
                onClick={onConfirm}
                disabled={disabled}
              >
                {confirmLabelText}
              </Button>
            </RAlert.Action>
          </div>
        </RAlert.Content>
      </RAlert.Portal>
    </RAlert.Root>
  );
}

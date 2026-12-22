import { forwardRef, useCallback, useId, useRef } from "react";
import type { InputHTMLAttributes, ReactNode } from "react";

import { insertTextIntoElement } from "@/lib/insertText";
import { VoiceMicButton } from "./VoiceMicButton";

// Input — ported from the handoff components/forms/Input.jsx onto .gx-input /
// .gx-field. Inked well on the inset surface with an arcane focus ring.
//
// forwardRef: the ref is the <input> itself, for a caller that has to move
// focus into the field (the transcript search a Table Action fills).

const EXCLUDED_VOICE_TYPES = new Set([
  "password",
  "number",
  "email",
  "url",
  "tel",
  "date",
  "time",
  "datetime-local",
  "month",
  "week",
  "color",
  "file",
  "hidden",
]);

const EXCLUDED_VOICE_INPUT_MODES = new Set(["numeric", "decimal"]);

export function shouldOfferVoiceInput(props: {
  voiceInput?: boolean;
  type?: string;
  inputMode?: InputHTMLAttributes<HTMLInputElement>["inputMode"];
  disabled?: boolean;
  readOnly?: boolean;
}): boolean {
  if (props.voiceInput === false) return false;
  if (props.disabled || props.readOnly) return false;
  if (props.voiceInput === true) return true;
  const type = (props.type ?? "text").toLowerCase();
  if (EXCLUDED_VOICE_TYPES.has(type)) return false;
  if (props.inputMode && EXCLUDED_VOICE_INPUT_MODES.has(props.inputMode)) return false;
  return true;
}

type InputProps = {
  label?: ReactNode;
  hint?: ReactNode;
  error?: ReactNode;
  icon?: ReactNode;
  /** Enable/disable the trailing microphone dictation button (auto-excluded for secrets/numbers/URLs). */
  voiceInput?: boolean;
} & InputHTMLAttributes<HTMLInputElement>;

export const Input = forwardRef<HTMLInputElement, InputProps>(function Input(
  { label = null, hint = null, error = null, icon = null, voiceInput, id, className = "", ...props },
  forwardedRef,
) {
  const generatedId = useId();
  const fid = id || generatedId;
  const localRef = useRef<HTMLInputElement | null>(null);
  const setRefs = useCallback(
    (node: HTMLInputElement | null) => {
      localRef.current = node;
      if (typeof forwardedRef === "function") forwardedRef(node);
      else if (forwardedRef) forwardedRef.current = node;
    },
    [forwardedRef],
  );

  const showMic = shouldOfferVoiceInput({
    voiceInput,
    type: props.type,
    inputMode: props.inputMode,
    disabled: props.disabled,
    readOnly: props.readOnly,
  });

  const invalid = Boolean(error);
  // The hint/error line is announced WITH the field, not just painted under it.
  const describedBy = error || hint ? `${fid}-hint` : undefined;
  const inputCls = [
    "gx-input",
    icon ? "gx-input--has-icon" : "",
    showMic ? "gx-input--has-mic" : "",
    invalid ? "gx-input--invalid" : "",
    className,
  ]
    .filter(Boolean)
    .join(" ");

  return (
    <div className="gx-field">
      {label && (
        <label className="gx-field__label" htmlFor={fid}>
          {label}
        </label>
      )}
      <div className="gx-field__wrap">
        {icon && <span className="gx-field__icon">{icon}</span>}
        <input
          ref={setRefs}
          id={fid}
          className={inputCls}
          aria-invalid={invalid || undefined}
          aria-describedby={describedBy}
          {...props}
        />
        {showMic && (
          <VoiceMicButton
            placement="input"
            onTranscript={(text) => {
              if (localRef.current) insertTextIntoElement(localRef.current, text);
            }}
          />
        )}
      </div>
      {(error || hint) && (
        <span id={describedBy} className={"gx-field__hint" + (error ? " gx-field__hint--error" : "")}>
          {error || hint}
        </span>
      )}
    </div>
  );
});

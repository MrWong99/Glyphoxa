import { forwardRef, useId } from "react";
import type { InputHTMLAttributes, ReactNode } from "react";

// Input — ported from the handoff components/forms/Input.jsx onto .gx-input /
// .gx-field. Inked well on the inset surface with an arcane focus ring.
//
// forwardRef: the ref is the <input> itself, for a caller that has to move
// focus into the field (the transcript search a Table Action fills).

type InputProps = {
  label?: ReactNode;
  hint?: ReactNode;
  error?: ReactNode;
  icon?: ReactNode;
} & InputHTMLAttributes<HTMLInputElement>;

export const Input = forwardRef<HTMLInputElement, InputProps>(function Input(
  { label = null, hint = null, error = null, icon = null, id, className = "", ...props },
  ref,
) {
  const generatedId = useId();
  const fid = id || generatedId;
  const invalid = Boolean(error);
  // The hint/error line is announced WITH the field, not just painted under it.
  const describedBy = error || hint ? `${fid}-hint` : undefined;
  const inputCls = ["gx-input", icon ? "gx-input--has-icon" : "", invalid ? "gx-input--invalid" : "", className]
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
          ref={ref}
          id={fid}
          className={inputCls}
          aria-invalid={invalid || undefined}
          aria-describedby={describedBy}
          {...props}
        />
      </div>
      {(error || hint) && (
        <span id={describedBy} className={"gx-field__hint" + (error ? " gx-field__hint--error" : "")}>
          {error || hint}
        </span>
      )}
    </div>
  );
});

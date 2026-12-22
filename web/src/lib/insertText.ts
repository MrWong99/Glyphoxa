// Cursor-aware text insertion for voice dictation into controlled React
// <input> and <textarea> elements without requiring caller-side boilerplate.

const LEADING_NO_SPACE = /^[\s.,!?;:)\]}"'»›\u2019\u201D]/;
const TRAILING_NO_SPACE = /[\s([{"'«‹\u2018\u201C/-]$/;
const AFTER_NO_SPACE = /^[\s.,!?;:)\]}"'»›\u2019\u201D-]/;

export interface InsertionResult {
  value: string;
  caret: number;
}

/**
 * Computes the next string and caret position when inserting dictated text
 * at `selectionStart..selectionEnd` (or appending when no selection is given).
 *
 * Adds smart single-space padding around adjacent words while avoiding double
 * spaces or spaces before punctuation, and enforces `maxLength` when set.
 */
export function computeInsertedText(
  currentValue: string,
  rawInsertion: string,
  selectionStart: number | null,
  selectionEnd: number | null,
  maxLength?: number,
): InsertionResult {
  const trimmed = rawInsertion.trim();
  const len = currentValue.length;
  const start = selectionStart === null ? len : Math.max(0, Math.min(len, selectionStart));
  const end = selectionEnd === null ? start : Math.max(start, Math.min(len, selectionEnd));

  if (trimmed === "") {
    return { value: currentValue, caret: end };
  }

  const before = currentValue.slice(0, start);
  const after = currentValue.slice(end);

  const needsLeadingSpace =
    before.length > 0 && !TRAILING_NO_SPACE.test(before) && !LEADING_NO_SPACE.test(trimmed);
  const needsTrailingSpace =
    after.length > 0 && !AFTER_NO_SPACE.test(after) && !/\s$/.test(trimmed);

  const prefix = needsLeadingSpace ? " " : "";
  const suffix = needsTrailingSpace ? " " : "";
  let snippet = `${prefix}${trimmed}${suffix}`;

  if (maxLength !== undefined && maxLength >= 0) {
    const available = Math.max(0, maxLength - (before.length + after.length));
    if (snippet.length > available) {
      // Trim the snippet to fit available space, avoiding a dangling trailing space.
      snippet = snippet.slice(0, available).replace(/\s+$/, "");
      // If even a leading space took the only remaining slot, drop it.
      if (snippet === "") {
        return { value: currentValue, caret: start };
      }
    }
  }

  const value = before + snippet + after;
  const caret = before.length + snippet.length;
  return { value, caret };
}

/**
 * Inserts dictated text into a native <input> or <textarea> element at the
 * current caret/selection and fires a bubbling `input` event through the native
 * prototype value setter so React 18/19 controlled state updates reliably.
 */
export function insertTextIntoElement(
  el: HTMLInputElement | HTMLTextAreaElement,
  text: string,
): InsertionResult {
  if (el.disabled || el.readOnly) {
    return { value: el.value, caret: el.value.length };
  }

  // Some input types (e.g. "search" in older engines) support selectionStart,
  // while others throw on access; guard defensively.
  let selStart: number | null = null;
  let selEnd: number | null = null;
  try {
    selStart = el.selectionStart;
    selEnd = el.selectionEnd;
  } catch {
    selStart = null;
    selEnd = null;
  }

  const maxLength = el.maxLength >= 0 ? el.maxLength : undefined;
  const result = computeInsertedText(el.value, text, selStart, selEnd, maxLength);

  if (result.value === el.value) {
    return result;
  }

  const proto =
    el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  const descriptor = Object.getOwnPropertyDescriptor(proto, "value");
  if (descriptor?.set) {
    descriptor.set.call(el, result.value);
  } else {
    el.value = result.value;
  }

  // React tracks the last value seen on the DOM node via its internal value
  // tracker; setting via the native prototype setter bypasses React's wrapper
  // so dispatching an `input` event triggers React's synthetic `onChange`.
  el.dispatchEvent(new Event("input", { bubbles: true }));

  try {
    el.focus();
    el.setSelectionRange(result.caret, result.caret);
  } catch {
    // Non-selectable inputs or detached nodes in tests: value is already updated.
  }

  return result;
}

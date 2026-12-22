import { useRef, useState } from "react";
import { describe, expect, it } from "vitest";
import { render, screen } from "@testing-library/react";

import { Input } from "@/components/ui/Input";
import { Textarea } from "@/components/ui/Textarea";
import { computeInsertedText, insertTextIntoElement } from "./insertText";

describe("computeInsertedText", () => {
  it("inserts into an empty string without leading or trailing spaces", () => {
    expect(computeInsertedText("", "hello world", 0, 0)).toEqual({
      value: "hello world",
      caret: 11,
    });
  });

  it("appends with a single space when selection is null", () => {
    expect(computeInsertedText("Hello", "world", null, null)).toEqual({
      value: "Hello world",
      caret: 11,
    });
  });

  it("inserts in the middle with smart spacing on both sides", () => {
    expect(computeInsertedText("Hello world", "brave", 5, 5)).toEqual({
      value: "Hello brave world",
      caret: 11,
    });
  });

  it("omits leading space before punctuation or after opening brackets", () => {
    expect(computeInsertedText("Hello", ", adventurer!", 5, 5)).toEqual({
      value: "Hello, adventurer!",
      caret: 18,
    });
    expect(computeInsertedText("(", "whispering", 1, 1)).toEqual({
      value: "(whispering",
      caret: 11,
    });
  });

  it("replaces a highlighted selection range", () => {
    expect(computeInsertedText("Meet Bart at noon", "Gesa", 5, 9)).toEqual({
      value: "Meet Gesa at noon",
      caret: 9,
    });
  });

  it("respects maxLength by truncating the inserted text cleanly", () => {
    expect(computeInsertedText("Hello", "wonderful world", 5, 5, 12)).toEqual({
      value: "Hello wonder",
      caret: 12,
    });
    // Zero remaining space leaves original text untouched.
    expect(computeInsertedText("12345", "more", 5, 5, 5)).toEqual({
      value: "12345",
      caret: 5,
    });
  });
});

describe("insertTextIntoElement with React controlled components", () => {
  it("updates controlled <Input> React state and moves caret", () => {
    function Harness() {
      const [val, setVal] = useState("Hello world");
      const ref = useRef<HTMLInputElement | null>(null);
      return (
        <div>
          <Input
            ref={ref}
            aria-label="Test input"
            value={val}
            maxLength={25}
            onChange={(e) => setVal(e.target.value)}
          />
          <button
            type="button"
            onClick={() => {
              if (ref.current) {
                ref.current.setSelectionRange(5, 5);
                insertTextIntoElement(ref.current, "arcane");
              }
            }}
          >
            Insert
          </button>
          <span data-testid="state">{val}</span>
        </div>
      );
    }

    render(<Harness />);
    screen.getByRole("button", { name: "Insert" }).click();

    expect(screen.getByTestId("state").textContent).toBe("Hello arcane world");
    const input = screen.getByLabelText("Test input") as HTMLInputElement;
    expect(input.value).toBe("Hello arcane world");
    expect(input.selectionStart).toBe(12);
  });

  it("updates controlled <Textarea> React state", () => {
    function Harness() {
      const [val, setVal] = useState("Line one.");
      const ref = useRef<HTMLTextAreaElement | null>(null);
      return (
        <div>
          <Textarea
            ref={ref}
            aria-label="Test textarea"
            value={val}
            onChange={(e) => setVal(e.target.value)}
          />
          <button
            type="button"
            onClick={() => {
              if (ref.current) {
                ref.current.setSelectionRange(val.length, val.length);
                insertTextIntoElement(ref.current, "Line two.");
              }
            }}
          >
            Insert
          </button>
          <span data-testid="state">{val}</span>
        </div>
      );
    }

    render(<Harness />);
    screen.getByRole("button", { name: "Insert" }).click();

    expect(screen.getByTestId("state").textContent).toBe("Line one. Line two.");
  });

  it("is a no-op on disabled or readOnly inputs", () => {
    const input = document.createElement("input");
    input.value = "Locked";
    input.readOnly = true;
    const res = insertTextIntoElement(input, "extra");
    expect(res.value).toBe("Locked");
    expect(input.value).toBe("Locked");
  });
});

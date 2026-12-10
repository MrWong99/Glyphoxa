import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";

import { I18nProvider } from "@/i18n";
import { ActionRowView, rowReason, rowValue } from "./ActionRowView";
import { actionById } from "./registry";
import type { ActionRow } from "./types";

afterEach(cleanup);

describe("ActionRowView", () => {
  const show = (row: ActionRow) =>
    render(
      <I18nProvider>
        <ActionRowView row={row} />
      </I18nProvider>,
    ).container.firstElementChild as HTMLElement;

  it("an action row: its name, its arguments and what it does", () => {
    const row: ActionRow = { kind: "action", def: actionById("say"), availability: { ok: true } };
    const el = show(row);
    expect(el).toHaveTextContent("/say");
    expect(el).toHaveTextContent("‹NPC› ‹text›");
    expect(el).toHaveTextContent("Make an NPC say something, word for word.");
    expect(el).not.toHaveAttribute("data-unavailable");
    expect(rowReason(row)).toBeNull();
    expect(rowValue(row, 0)).toBe("action:say");
  });

  it("an action that cannot run says why, in words", () => {
    const row: ActionRow = {
      kind: "action",
      def: actionById("say"),
      availability: { ok: false, reason: "Needs a live session." },
    };
    const el = show(row);
    expect(el).toHaveAttribute("data-unavailable", "true");
    expect(screen.getByText("Needs a live session.")).toBeInTheDocument();
    expect(rowReason(row)).toBe("Needs a live session.");
    // Listed, not disabled.
    expect(el).not.toHaveAttribute("aria-disabled");
  });

  it("a run row: what Enter does, a quiet note, and a problem marked as one", () => {
    const def = actionById("recap");
    const ready: ActionRow = {
      kind: "run",
      def,
      label: "Write a recap and show it here",
      bound: { state: "ready", invocation: { action: "recap", sessionId: "", delivery: "me", channelId: "" } },
      availability: { ok: true },
      meta: "Uses your AI allowance",
    };
    expect(show(ready)).toHaveTextContent("Write a recap and show it hereUses your AI allowance");
    expect(rowValue(ready, 3)).toBe("run");
    cleanup();
    const problem: ActionRow = {
      kind: "run",
      def,
      label: "No finished session called “x”.",
      bound: { state: "problem", message: "No finished session called “x”.", partial: {} },
      availability: { ok: true },
    };
    expect(show(problem)).toHaveAttribute("data-problem", "true");
  });

  it("a completion row: the value, its hint, and why it is blocked", () => {
    const arg = actionById("say").args[0];
    const row: ActionRow = {
      kind: "completion",
      arg,
      entity: { id: "a1", label: "Whisper", hint: "stand-in", blocked: "No voice picked" },
      insert: "Whisper ",
      start: 5,
      end: 5,
    };
    const el = show(row);
    expect(el).toHaveTextContent("Whisper");
    expect(el).toHaveTextContent("stand-in");
    expect(el).toHaveTextContent("No voice picked");
    expect(el).toHaveAttribute("data-unavailable", "true");
    expect(rowValue(row, 0)).toBe("completion:as:a1");
  });

  it("a state row is just its sentence", () => {
    const row: ActionRow = { kind: "state", text: "Loading NPCs…" };
    expect(show(row)).toHaveTextContent("Loading NPCs…");
    expect(rowValue(row, 4)).toBe("state:4");
  });
});

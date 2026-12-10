import { useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { QueryClient } from "@tanstack/react-query";

vi.mock("sonner", () => ({
  toast: Object.assign(vi.fn(), {
    error: vi.fn(),
    success: vi.fn(),
    warning: vi.fn(),
    info: vi.fn(),
    loading: vi.fn(() => "toast-1"),
    dismiss: vi.fn(),
  }),
  Toaster: () => null,
}));

import { toast } from "sonner";
import {
  ListShareChannelsResponseSchema,
  SessionService,
  TextChannelSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { BART, DOCKS, SALTMARSH, UNDERCITY, VAULT, mountHost, untilLive, type HostOpts } from "../hostTestKit";
import { DirectForm } from "./DirectForm";
import { RecapPostDialog } from "./RecapPostDialog";
import { RollForm } from "./RollForm";
import { SayForm } from "./SayForm";
import { COUNTER_FROM, COUNTER_WARN_FROM } from "./shared";
import { WhereForm } from "./WhereForm";

const reason = (r: string, code: Code = Code.FailedPrecondition) =>
  new ConnectError("SERVER ENGLISH", code, { "Glyphoxa-Error-Reason": r });

async function live(opts: HostOpts) {
  const h = mountHost({ live: true, ...opts });
  await untilLive(h);
  return h;
}

/** Picks an NPC in a form's target Combobox. */
async function pickTarget(name: RegExp | string) {
  const trigger = screen.getByRole("button", { name: "Who" });
  await waitFor(() => expect(trigger).toBeEnabled());
  fireEvent.click(trigger);
  fireEvent.click(await screen.findByRole("option", { name }));
}

/** Picks an option of a Select. */
async function choose(label: string, option: string) {
  const trigger = screen.getByRole("combobox", { name: label });
  await waitFor(() => expect(trigger).toBeEnabled());
  fireEvent.keyDown(trigger, { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

beforeEach(() => localStorage.clear());
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("RollForm", () => {
  it("a die button rolls one of that die and announces the result", async () => {
    const h = mountHost({ roll: () => ({ count: 1, sides: 8, rolls: [5], total: 5 }), children: <RollForm /> });
    const form = screen.getByRole("group", { name: "Roll" });
    fireEvent.click(within(form).getByRole("button", { name: "Roll a d8" }));
    await waitFor(() => expect(h.of("rollDice")).toEqual([{ expression: "d8" }]));
    await waitFor(() => expect(within(form).getAllByRole("status")[0]).toHaveTextContent("Rolled d8: 5."));
    // Inline, in the form: never a toast.
    expect(toast.success).not.toHaveBeenCalled();
  });

  it("offers the seven dice a table reaches for", () => {
    mountHost({ children: <RollForm /> });
    for (const sides of [4, 6, 8, 10, 12, 20, 100]) {
      expect(screen.getByRole("button", { name: `Roll a d${sides}` })).toBeInTheDocument();
    }
  });

  it("the count sets how many of a die its button rolls", async () => {
    const h = mountHost({ children: <RollForm /> });
    fireEvent.change(screen.getByLabelText("Number of dice"), { target: { value: "3" } });
    fireEvent.click(screen.getByRole("button", { name: "Roll 3d6" }));
    await waitFor(() => expect(h.of("rollDice")).toEqual([{ expression: "3d6" }]));
    await waitFor(() => expect(screen.getAllByRole("status")[0]).toHaveTextContent("Rolled 3d6: 3, 3, 3. Total 9."));
  });

  it("rolls anything else from the expression field, on the button, Enter and Ctrl+Enter", async () => {
    const h = mountHost({ children: <RollForm /> });
    const field = screen.getByLabelText("Dice");
    expect(screen.getByRole("button", { name: "Roll" })).toBeDisabled();
    fireEvent.change(field, { target: { value: "2d7" } });
    fireEvent.click(screen.getByRole("button", { name: "Roll" }));
    await waitFor(() => expect(h.of("rollDice")).toHaveLength(1));
    fireEvent.keyDown(field, { key: "Enter" });
    await waitFor(() => expect(h.of("rollDice")).toHaveLength(2));
    fireEvent.keyDown(field, { key: "Enter", ctrlKey: true });
    await waitFor(() => expect(h.of("rollDice")).toHaveLength(3));
    expect(h.of("rollDice")).toEqual(Array(3).fill({ expression: "2d7" }));
  });

  // The field's own Enter and the row's Ctrl+Enter both heard the key: the
  // second run met the first and said "Still working on that."
  it("Ctrl+Enter in the Dice field rolls once", async () => {
    let release!: () => void;
    const gate = new Promise<void>((resolve) => (release = resolve));
    const h = mountHost({ hold: { rollDice: gate }, children: <RollForm /> });
    const field = screen.getByLabelText("Dice");
    fireEvent.change(field, { target: { value: "2d6" } });
    fireEvent.keyDown(field, { key: "Enter", ctrlKey: true });
    await waitFor(() => expect(h.of("rollDice")).toHaveLength(1));
    const form = screen.getByRole("group", { name: "Roll" });
    expect(form).not.toHaveTextContent("Still working on that.");
    await act(async () => release());
    await waitFor(() => expect(screen.getAllByRole("status")[0]).toHaveTextContent("Rolled 2d6: 3, 3. Total 6."));
    expect(h.of("rollDice")).toHaveLength(1);
    expect(form).not.toHaveTextContent("Still working on that.");
  });

  it("says Natural 20 and Natural 1 in words, for a single d20 only", async () => {
    let next = 20;
    mountHost({
      roll: (expr) => ({ count: expr === "d20" ? 1 : 2, sides: 20, rolls: expr === "d20" ? [next] : [20, 20], total: expr === "d20" ? next : 40 }),
      children: <RollForm />,
    });
    fireEvent.click(screen.getByRole("button", { name: "Roll a d20" }));
    expect(await screen.findByText("Natural 20")).toBeInTheDocument();
    expect(screen.getAllByRole("status")[0]).toHaveTextContent("Rolled d20: 20. Natural 20.");

    next = 1;
    fireEvent.click(screen.getByRole("button", { name: "Roll a d20" }));
    expect(await screen.findByText("Natural 1")).toBeInTheDocument();
    expect(screen.queryByText("Natural 20")).not.toBeInTheDocument();

    fireEvent.change(screen.getByLabelText("Dice"), { target: { value: "2d20" } });
    fireEvent.click(screen.getByRole("button", { name: "Roll" }));
    await waitFor(() => expect(screen.getAllByRole("status")[0]).toHaveTextContent("Rolled 2d20: 20, 20. Total 40."));
    expect(screen.queryByText("Natural 20")).not.toBeInTheDocument();
    expect(screen.queryByText("Natural 1")).not.toBeInTheDocument();
  });

  // The badge is for a single d20; the tile is not. A 1 among four d20s was
  // shown like any other number.
  it("marks every d20 that shows a 20 or a 1, in a roll of several too", async () => {
    mountHost({
      roll: (expr) =>
        expr === "4d20"
          ? { count: 4, sides: 20, rolls: [1, 13, 20, 7], total: 41 }
          : { count: 3, sides: 6, rolls: [1, 6, 1], total: 8 },
      children: <RollForm />,
    });
    const tiles = () =>
      [...document.querySelectorAll(".gx-action-form__result .gx-roll__die")].map((die) => [
        die.textContent,
        die.getAttribute("data-crit"),
      ]);
    fireEvent.change(screen.getByLabelText("Dice"), { target: { value: "4d20" } });
    fireEvent.click(screen.getByRole("button", { name: "Roll" }));
    await waitFor(() =>
      expect(tiles()).toEqual([
        ["1", "nat1"],
        ["13", null],
        ["20", "nat20"],
        ["7", null],
      ]),
    );
    // No badge, and the roll as a whole is not a crit.
    expect(screen.queryByText("Natural 1")).not.toBeInTheDocument();
    expect(document.querySelector(".gx-action-form__result .gx-roll")).not.toHaveAttribute("data-crit");

    // Only a d20 has a natural 1.
    fireEvent.change(screen.getByLabelText("Dice"), { target: { value: "3d6" } });
    fireEvent.click(screen.getByRole("button", { name: "Roll" }));
    await waitFor(() => expect(tiles()).toEqual([["1", null], ["6", null], ["1", null]]));
  });

  it("shows twenty dice and counts the rest", async () => {
    mountHost({
      roll: () => ({ count: 25, sides: 6, rolls: Array(25).fill(2), total: 50 }),
      children: <RollForm />,
    });
    fireEvent.change(screen.getByLabelText("Dice"), { target: { value: "25d6" } });
    fireEvent.click(screen.getByRole("button", { name: "Roll" }));
    const latest = await screen.findByRole("region", { name: "Latest roll" });
    await waitFor(() => expect(within(latest).getByText("+5 more")).toBeInTheDocument());
    expect(latest.querySelectorAll(".gx-roll__die")).toHaveLength(20);
    expect(within(latest).getByRole("status")).toHaveTextContent("+5 more. Total 50.");
  });

  it("lists what was rolled, and rolls an entry again", async () => {
    const h = mountHost({ children: <RollForm /> });
    expect(screen.getByText("Nothing rolled yet.")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Roll a d6" }));
    const history = screen.getByRole("region", { name: "Earlier rolls" });
    fireEvent.click(await within(history).findByRole("button", { name: "Roll d6 again" }));
    await waitFor(() => expect(h.of("rollDice")).toEqual([{ expression: "d6" }, { expression: "d6" }]));
    await waitFor(() => expect(within(history).getAllByRole("listitem")).toHaveLength(2));
  });

  it("shows a refusal inline and keeps what was typed", async () => {
    mountHost({ children: <RollForm /> });
    const field = screen.getByLabelText("Dice");
    fireEvent.change(field, { target: { value: "2x6" } });
    fireEvent.click(screen.getByRole("button", { name: "Roll" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Can't roll “2x6”. Use NdM, like 2d6 or d20.");
    expect(field).toHaveValue("2x6");
    expect(toast.error).not.toHaveBeenCalled();
  });

  it("starts on the dice typed on the line", () => {
    mountHost({ children: <RollForm prefill={{ dice: "4d6" }} /> });
    expect(screen.getByLabelText("Dice")).toHaveValue("4d6");
  });
});

describe("SayForm", () => {
  it("says the line, keeps the NPC and clears the text", async () => {
    const h = await live({ children: <SayForm /> });
    const form = screen.getByRole("group", { name: "Say" });
    const say = within(form).getByRole("button", { name: "Say it" });
    expect(say).toBeDisabled();
    await pickTarget("Bart");
    const text = within(form).getByLabelText("What they say");
    fireEvent.change(text, { target: { value: "Stand down." } });
    fireEvent.click(say);
    await waitFor(() => expect(h.of("say")).toEqual([{ agentId: BART.id, text: "Stand down." }]));
    await waitFor(() => expect(text).toHaveValue(""));
    expect(within(form).getByRole("button", { name: "Who" })).toHaveTextContent("Bart");
    expect(within(form).getByRole("status")).toHaveTextContent("Bart is saying it.");
    expect(toast.success).not.toHaveBeenCalled();
  });

  // The field stays editable while the line is on its way.
  it("does not wipe what was typed while the line before it was being said", async () => {
    let release!: () => void;
    const gate = new Promise<void>((resolve) => (release = resolve));
    const h = await live({ hold: { say: gate }, children: <SayForm prefill={{ as: BART.id }} /> });
    await waitFor(() => expect(screen.getByRole("button", { name: "Who" })).toHaveTextContent("Bart"));
    const text = screen.getByLabelText("What they say");
    fireEvent.change(text, { target: { value: "Stand down." } });
    fireEvent.click(screen.getByRole("button", { name: "Say it" }));
    await waitFor(() => expect(h.of("say")).toHaveLength(1));
    fireEvent.change(text, { target: { value: "And drop the knife." } });
    await act(async () => release());
    await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("Bart is saying it."));
    expect(text).toHaveValue("And drop the knife.");
  });

  it("submits on Ctrl+Enter", async () => {
    const h = await live({ children: <SayForm prefill={{ as: BART.id }} /> });
    await waitFor(() => expect(screen.getByRole("button", { name: "Who" })).toHaveTextContent("Bart"));
    const text = screen.getByLabelText("What they say");
    fireEvent.change(text, { target: { value: "Hello" } });
    fireEvent.keyDown(text, { key: "Enter" });
    expect(h.of("say")).toEqual([]);
    fireEvent.keyDown(text, { key: "Enter", metaKey: true });
    await waitFor(() => expect(h.of("say")).toHaveLength(1));
  });

  it("a refused line stays in the field, with the reason beside it", async () => {
    await live({ fail: { say: reason("no_active_session") }, children: <SayForm prefill={{ as: BART.id }} /> });
    await waitFor(() => expect(screen.getByRole("button", { name: "Who" })).toHaveTextContent("Bart"));
    const text = screen.getByLabelText("What they say");
    fireEvent.change(text, { target: { value: "Stand down." } });
    fireEvent.click(screen.getByRole("button", { name: "Say it" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("No Voice Session is running.");
    expect(text).toHaveValue("Stand down.");
  });

  it("an unconfirmed line stays too, as a warning with nothing to press", async () => {
    await live({
      fail: { say: reason("control_pending", Code.Unavailable) },
      children: <SayForm prefill={{ as: BART.id }} />,
    });
    await waitFor(() => expect(screen.getByRole("button", { name: "Who" })).toHaveTextContent("Bart"));
    const text = screen.getByLabelText("What they say");
    fireEvent.change(text, { target: { value: "Stand down." } });
    fireEvent.click(screen.getByRole("button", { name: "Say it" }));
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("That is not confirmed yet. It may still take effect.");
    expect(within(alert).queryByRole("button")).not.toBeInTheDocument();
    expect(text).toHaveValue("Stand down.");
  });

  it("counts down from 800, warns from 900 and stops at 1000", async () => {
    await live({ children: <SayForm prefill={{ as: BART.id }} /> });
    await waitFor(() => expect(screen.getByRole("button", { name: "Who" })).toHaveTextContent("Bart"));
    const text = screen.getByLabelText("What they say");
    const type = (n: number) => fireEvent.change(text, { target: { value: "x".repeat(n) } });

    type(COUNTER_FROM - 1);
    expect(screen.queryByText(/characters left/)).not.toBeInTheDocument();

    type(COUNTER_FROM);
    const counter = screen.getByText("200 characters left");
    expect(counter).not.toHaveAttribute("data-tone");
    // Announced with the field.
    expect(text.getAttribute("aria-describedby")).toBe(counter.closest("[id]")?.id);

    type(COUNTER_WARN_FROM);
    expect(screen.getByText("100 characters left")).toHaveAttribute("data-tone", "warning");

    type(1000);
    expect(screen.getByText("0 characters left")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Say it" })).toBeEnabled();

    type(1003);
    expect(screen.getByText("3 characters too many")).toBeInTheDocument();
    expect(text).toHaveAttribute("aria-invalid", "true");
    expect(screen.getByRole("button", { name: "Say it" })).toBeDisabled();
  });

  it("flags an NPC that has no voice", async () => {
    await live({ children: <SayForm /> });
    const trigger = screen.getByRole("button", { name: "Who" });
    await waitFor(() => expect(trigger).toBeEnabled());
    fireEvent.click(trigger);
    expect(await screen.findByRole("option", { name: "Whisper · No voice picked" })).toBeInTheDocument();
    // The Butler is never a puppet.
    expect(screen.queryByRole("option", { name: /Butler/ })).not.toBeInTheDocument();
  });

  it("while idle, says what it needs and offers to start", async () => {
    const h = mountHost({ children: <SayForm prefill={{ as: BART.id }} /> });
    await waitFor(() => expect(screen.getByRole("button", { name: "Who" })).toHaveTextContent("Bart"));
    fireEvent.change(screen.getByLabelText("What they say"), { target: { value: "Hello" } });
    fireEvent.click(screen.getByRole("button", { name: "Say it" }));
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("Needs a live session.");
    expect(within(alert).getByRole("button", { name: "Start session" })).toBeInTheDocument();
    expect(h.of("say")).toEqual([]);
  });
});

describe("DirectForm", () => {
  async function mountDirect(opts: HostOpts = {}) {
    const h = await live({ children: <DirectForm prefill={{ as: BART.id }} />, ...opts });
    await waitFor(() => expect(screen.getByRole("button", { name: "Who" })).toHaveTextContent("Bart"));
    return h;
  }

  it("sends the note for the chosen number of replies, then clears the draft", async () => {
    const h = await mountDirect();
    const lasts = screen.getByRole("group", { name: "Lasts for" });
    expect(within(lasts).getAllByRole("button").map((b) => b.textContent)).toEqual([
      "1 reply",
      "3 replies",
      "5 replies",
      "Until cleared",
    ]);
    expect(within(lasts).getByRole("button", { name: "Until cleared" })).toHaveAttribute("aria-pressed", "true");
    fireEvent.click(within(lasts).getByRole("button", { name: "3 replies" }));

    const note = screen.getByLabelText("Stage note");
    expect(note).toHaveAccessibleDescription(/Only you see this\. It is not saved anywhere\./);
    fireEvent.change(note, { target: { value: "lies about the key" } });
    fireEvent.click(screen.getByRole("button", { name: "Set direction" }));
    await waitFor(() => expect(h.of("direct")).toEqual([{ agentId: BART.id, note: "lies about the key", turns: 3 }]));
    await waitFor(() => expect(note).toHaveValue(""));
    const form = screen.getByRole("group", { name: "Direct" });
    expect(within(form).getByRole("status")).toHaveTextContent("Bart has a new direction for 3 replies.");
    // What the form remembers afterwards: when and for how long, not what.
    expect(form).toHaveTextContent(/Last sent from this browser: .+ · 3 replies/);
    expect(form).not.toHaveTextContent("lies about the key");
  });

  it("does not wipe a note typed while the one before it was on its way", async () => {
    let release!: () => void;
    const gate = new Promise<void>((resolve) => (release = resolve));
    const h = await live({ hold: { direct: gate }, children: <DirectForm prefill={{ as: BART.id }} /> });
    await waitFor(() => expect(screen.getByRole("button", { name: "Who" })).toHaveTextContent("Bart"));
    const note = screen.getByLabelText("Stage note");
    fireEvent.change(note, { target: { value: "Be evasive." } });
    fireEvent.click(screen.getByRole("button", { name: "Set direction" }));
    await waitFor(() => expect(h.of("direct")).toHaveLength(1));
    fireEvent.change(note, { target: { value: "Then storm out." } });
    await act(async () => release());
    await waitFor(() => expect(screen.getByRole("status")).not.toBeEmptyDOMElement());
    expect(note).toHaveValue("Then storm out.");
  });

  it("clears the direction without touching the draft", async () => {
    const h = await mountDirect();
    const note = screen.getByLabelText("Stage note");
    fireEvent.change(note, { target: { value: "a new idea" } });
    fireEvent.click(screen.getByRole("button", { name: "Clear direction" }));
    await waitFor(() => expect(h.of("direct")).toEqual([{ agentId: BART.id, note: "", turns: 0 }]));
    const form = screen.getByRole("group", { name: "Direct" });
    await waitFor(() => expect(within(form).getByRole("status")).toHaveTextContent("Bart's direction is cleared."));
    expect(form).toHaveTextContent(/Last cleared from this browser: /);
    expect(note).toHaveValue("a new idea");
  });

  it("a note that was not confirmed stays in the field", async () => {
    await mountDirect({ fail: { direct: new ConnectError("timeout", Code.Unavailable) } });
    const note = screen.getByLabelText("Stage note");
    fireEvent.change(note, { target: { value: "lies about the key" } });
    fireEvent.click(screen.getByRole("button", { name: "Set direction" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("That is not confirmed yet. It may still take effect.");
    expect(note).toHaveValue("lies about the key");
  });

  it("starts on the duration typed on the line, with a segment for an unusual one", async () => {
    await live({ children: <DirectForm prefill={{ as: BART.id, turns: "2" }} /> });
    const lasts = screen.getByRole("group", { name: "Lasts for" });
    expect(within(lasts).getByRole("button", { name: "2 replies" })).toHaveAttribute("aria-pressed", "true");
    expect(within(lasts).getAllByRole("button")).toHaveLength(5);
  });

  it("a voiceless NPC can still be directed", async () => {
    const h = await live({ children: <DirectForm /> });
    await pickTarget("Whisper · No voice picked");
    fireEvent.change(screen.getByLabelText("Stage note"), { target: { value: "stay silent" } });
    fireEvent.click(screen.getByRole("button", { name: "Set direction" }));
    await waitFor(() => expect(h.of("direct")).toHaveLength(1));
  });

  it("the note is gone when the form is", async () => {
    function Toggle() {
      const [open, setOpen] = useState(true);
      return (
        <>
          <button type="button" onClick={() => setOpen(!open)}>
            toggle
          </button>
          {open && <DirectForm prefill={{ as: BART.id }} />}
        </>
      );
    }
    const h = await live({ children: <Toggle /> });
    fireEvent.change(screen.getByLabelText("Stage note"), { target: { value: "zanzibar-is-the-traitor" } });
    fireEvent.click(screen.getByRole("button", { name: "toggle" }));
    expect(screen.queryByLabelText("Stage note")).not.toBeInTheDocument();
    expect(document.body).not.toHaveTextContent("zanzibar");
    expect(JSON.stringify({ ...localStorage })).not.toContain("zanzibar");
    expect(window.location.href).not.toContain("zanzibar");
    fireEvent.click(screen.getByRole("button", { name: "toggle" }));
    expect(screen.getByLabelText("Stage note")).toHaveValue("");
    expect(h.of("direct")).toEqual([]);
  });
});

describe("WhereForm", () => {
  it("moves the party to a map and a pin", async () => {
    const h = await live({ children: <WhereForm /> });
    const form = screen.getByRole("group", { name: "Where" });
    expect(form).toHaveTextContent("The party is nowhere in particular.");
    // No pin without a map.
    expect(screen.getByRole("combobox", { name: "Pin" })).toBeDisabled();

    await choose("Map", "Saltmarsh");
    await waitFor(() => expect(screen.getByRole("combobox", { name: "Pin" })).toBeEnabled());
    expect(h.of("getMapView")).toEqual([{ id: SALTMARSH.id }]);
    await choose("Pin", "Docks");
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Move the party" }));
    await waitFor(() => expect(h.of("setPartyMarker")).toEqual([{ mapId: SALTMARSH.id, pinId: DOCKS.id }]));
    await waitFor(() => expect(within(form).getByRole("status")).toHaveTextContent("The party is on Saltmarsh, at Docks."));
    // The current-place line follows the patched marker.
    await waitFor(() => expect(form.querySelector(".gx-action-form__now")).toHaveTextContent("The party is on Saltmarsh, at Docks."));
  });

  it("warns when the place is GM-only", async () => {
    await live({ children: <WhereForm /> });
    await choose("Map", "The Undercity · GM-only");
    expect(screen.getByRole("alert")).toHaveTextContent("This place is GM-only, so the NPCs will not mention it.");

    await choose("Map", "Saltmarsh");
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    await waitFor(() => expect(screen.getByRole("combobox", { name: "Pin" })).toBeEnabled());
    await choose("Pin", "The Vault · GM-only");
    expect(screen.getByRole("alert")).toHaveTextContent("This place is GM-only");
  });

  // An unanswered list is not "Nowhere": sending then took the party off the
  // map (no map known yet) or dropped its pin (no pins known yet).
  it("cannot be sent before its lists are there", async () => {
    let release!: () => void;
    const gate = new Promise<void>((resolve) => (release = resolve));
    const h = await live({
      hold: { listMaps: gate, getMapView: gate },
      children: <WhereForm prefill={{ map: SALTMARSH.id, at: VAULT.id }} />,
    });
    const form = screen.getByRole("group", { name: "Where" });
    const move = within(form).getByRole("button", { name: "Move the party" });
    await waitFor(() => expect(h.of("listMaps")).toHaveLength(1));
    expect(move).toBeDisabled();
    fireEvent.keyDown(form, { key: "Enter", ctrlKey: true });
    expect(h.of("setPartyMarker")).toHaveLength(0);

    await act(async () => release());
    await waitFor(() => expect(screen.getByRole("combobox", { name: "Pin" })).toHaveTextContent("The Vault"));
    expect(move).toBeEnabled();
    fireEvent.click(move);
    await waitFor(() => expect(h.of("setPartyMarker")).toEqual([{ mapId: SALTMARSH.id, pinId: VAULT.id }]));
  });

  it("changing the map drops the pin; Nowhere takes the party off the map", async () => {
    const h = await live({ children: <WhereForm prefill={{ map: SALTMARSH.id, at: VAULT.id }} /> });
    await waitFor(() => expect(screen.getByRole("combobox", { name: "Pin" })).toHaveTextContent("The Vault"));
    await choose("Map", "The Undercity · GM-only");
    expect(screen.getByRole("combobox", { name: "Pin" })).toHaveTextContent("No pin");
    await choose("Map", "Nowhere");
    expect(screen.getByRole("combobox", { name: "Pin" })).toBeDisabled();
    fireEvent.click(screen.getByRole("button", { name: "Move the party" }));
    await waitFor(() => expect(h.of("setPartyMarker")).toEqual([{ mapId: "", pinId: "" }]));
    expect(UNDERCITY.gmPrivate).toBe(true);
  });
});

describe("RecapPostDialog", () => {
  type DialogOpts = {
    channels?: { id: string; name: string }[];
    last?: string;
    typed?: string;
    cached?: boolean;
    fail?: ConnectError;
  };
  function mountDialog(opts: DialogOpts = {}) {
    const onConfirm = vi.fn();
    const onCancel = vi.fn();
    const transport = createRouterTransport(({ service }) => {
      service(SessionService, {
        listShareChannels: () => {
          if (opts.fail) throw opts.fail;
          return create(ListShareChannelsResponseSchema, {
            channels: (
              opts.channels ?? [
                { id: "t-general", name: "general" },
                { id: "t-recaps", name: "recaps" },
                { id: "t-lore", name: "lore" },
              ]
            ).map((c) => create(TextChannelSchema, c)),
            lastShareChannelId: opts.last ?? "",
          });
        },
      });
    });
    render(
      <Providers
        transport={transport}
        // A refused list is retried with back-off in the app; a test does not wait for that.
        queryClient={opts.fail ? new QueryClient({ defaultOptions: { queries: { retry: false } } }) : makeQueryClient()}
      >
        <RecapPostDialog
          open
          stamp="Aug 3, 19:30"
          typedChannelId={opts.typed ?? ""}
          cached={opts.cached ?? true}
          onCancel={onCancel}
          onConfirm={onConfirm}
        />
      </Providers>,
    );
    return { onConfirm, onCancel };
  }
  const channel = () => screen.getByRole("combobox", { name: "Channel" });

  it("names the session and who will read it", async () => {
    mountDialog();
    const dialog = screen.getByRole("dialog", { name: "Post the recap to Discord" });
    expect(dialog).toHaveTextContent("Recap of the session of Aug 3, 19:30");
    await waitFor(() => expect(dialog).toHaveTextContent("Everyone in #general can read it."));
  });

  it("pre-selects the typed channel, else the last one shared to, else the first", async () => {
    const typed = mountDialog({ typed: "t-lore", last: "t-recaps" });
    await waitFor(() => expect(channel()).toHaveTextContent("#lore"));
    fireEvent.click(screen.getByRole("button", { name: "Post recap" }));
    expect(typed.onConfirm).toHaveBeenCalledExactlyOnceWith({ id: "t-lore", name: "lore" });
    cleanup();

    mountDialog({ last: "t-recaps" });
    await waitFor(() => expect(channel()).toHaveTextContent("#recaps"));
    cleanup();

    mountDialog();
    await waitFor(() => expect(channel()).toHaveTextContent("#general"));
    cleanup();

    // A typed or remembered channel that Discord no longer has does not count.
    mountDialog({ typed: "t-gone", last: "t-also-gone" });
    await waitFor(() => expect(channel()).toHaveTextContent("#general"));
  });

  it("posts to the channel the GM picks instead", async () => {
    const h = mountDialog({ last: "t-recaps" });
    await waitFor(() => expect(channel()).toHaveTextContent("#recaps"));
    fireEvent.keyDown(channel(), { key: "Enter" });
    fireEvent.click(await screen.findByRole("option", { name: "#lore" }));
    expect(screen.getByRole("dialog")).toHaveTextContent("Everyone in #lore can read it.");
    fireEvent.click(screen.getByRole("button", { name: "Post recap" }));
    expect(h.onConfirm).toHaveBeenCalledExactlyOnceWith({ id: "t-lore", name: "lore" });
    expect(h.onCancel).not.toHaveBeenCalled();
  });

  it("warns that writing a recap uses allowance only when none is written yet", async () => {
    mountDialog({ cached: false });
    expect(screen.getByRole("dialog")).toHaveTextContent("Uses your AI allowance");
    cleanup();
    mountDialog({ cached: true });
    expect(screen.getByRole("dialog")).not.toHaveTextContent("Uses your AI allowance");
  });

  it("shows a failed channel list inline and cannot post", async () => {
    const h = mountDialog({ fail: reason("discord_not_configured") });
    const alert = await screen.findByRole("alert");
    expect(alert).not.toHaveTextContent("SERVER ENGLISH");
    expect(screen.getByRole("button", { name: "Post recap" })).toBeDisabled();
    expect(toast.error).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(h.onCancel).toHaveBeenCalled();
    expect(h.onConfirm).not.toHaveBeenCalled();
  });

  it("says so when the server has no channel to post in", async () => {
    mountDialog({ channels: [] });
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "The linked Discord server has no text channel the Bot can post in.",
    );
    expect(screen.getByRole("button", { name: "Post recap" })).toBeDisabled();
  });
});

describe("a form whose surface has gone", () => {
  it("says a slow run's outcome as a toast instead of dropping it", async () => {
    let release!: () => void;
    const held = new Promise<void>((resolve) => (release = resolve));
    function Toggle() {
      const [open, setOpen] = useState(true);
      return (
        <>
          <button type="button" onClick={() => setOpen(false)}>
            close
          </button>
          {open && <SayForm prefill={{ as: BART.id }} />}
        </>
      );
    }
    const h = await live({ hold: { say: held }, children: <Toggle /> });
    await waitFor(() => expect(screen.getByRole("button", { name: "Who" })).toHaveTextContent("Bart"));
    fireEvent.change(screen.getByLabelText("What they say"), { target: { value: "Hello" } });
    fireEvent.click(screen.getByRole("button", { name: "Say it" }));
    await waitFor(() => expect(h.of("say")).toHaveLength(1));
    fireEvent.click(screen.getByRole("button", { name: "close" }));
    await act(async () => {
      release();
      await held;
    });
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Bart is saying it.", { id: undefined }));
  });
});

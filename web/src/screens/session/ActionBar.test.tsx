import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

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
import { Providers } from "@/app/Providers";
import { MemoryScreenNav } from "@/app/screenNav";
import { makeQueryClient } from "@/lib/queryClient";
import { mountHost, untilLive, untilLiveAnywhere, type HostOpts } from "@/actions/hostTestKit";
import { ActionBar, type ActionBarProps } from "./ActionBar";

// The Action bar (ADR-0070) over a mocked server: what the tiles and the typed
// line do, key by key, and where a run reports. Every test mounts the bar
// inside a real Table Action host, so "Enter ran it" is read off the RPCs that
// left the page.

function mount(opts: HostOpts = {}, props: ActionBarProps = {}) {
  return mountHost({ ...opts, children: <ActionBar {...props} /> });
}

async function mountLive(opts: HostOpts = {}, props: ActionBarProps = {}) {
  const h = mount({ live: true, ...opts }, props);
  await untilLive(h);
  return h;
}

const line = () => screen.getByRole<HTMLInputElement>("combobox", { name: "Table action" });
/** Puts the caret into the line — in act(): taking focus is a state change. */
const focusLine = () => act(() => line().focus());
const type = (text: string) => fireEvent.change(line(), { target: { value: text } });
const key = (k: string, init: KeyboardEventInit = {}) => fireEvent.keyDown(line(), { key: k, ...init });
// By its place, not by its name: while it is closed it is hidden, and a hidden
// element has no accessible name to be found by.
const list = () => line().closest(".gx-actionbar__line")!.querySelector<HTMLElement>('[role="listbox"]')!;
const option = (name: RegExp | string) => within(list()).findByRole("option", { name });
const highlighted = () => list().querySelector('[cmdk-item][data-selected="true"]');
/** The bar's own status sentence (the dice result has a second region of its own). */
const said = () => screen.getByRole("group", { name: "Table actions" }).querySelector(".gx-actionbar__status-text")!;

/** A phone: the one breakpoint the bar asks about. */
function stubPhone() {
  vi.stubGlobal("matchMedia", (query: string) => ({
    matches: query.includes("640px"),
    addEventListener: () => {},
    removeEventListener: () => {},
  }));
}

beforeEach(() => localStorage.clear());
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

describe("ActionBar", () => {
  it("renders nothing without a Table Action host", () => {
    // Outside any host — a Campaign Guest, a screen under test — there is no bar.
    const { container } = render(
      <Providers transport={createRouterTransport(() => {})} queryClient={makeQueryClient()}>
        <MemoryScreenNav initial={{ campaignId: "c1", screen: "session" }}>
          <ActionBar />
        </MemoryScreenNav>
      </Providers>,
    );
    expect(container).toBeEmptyDOMElement();
  });

  it("shows the four tiles, More, the line and a Run button that waits for text", () => {
    mount();
    const bar = screen.getByRole("group", { name: "Table actions" });
    for (const name of ["Roll", "Say", "Direct", "Where", "More"]) {
      expect(within(bar).getByRole("button", { name })).toBeInTheDocument();
    }
    expect(line()).toHaveAttribute("placeholder", "Type / for a table action, e.g. /roll 2d6");
    expect(line()).toHaveAttribute("aria-keyshortcuts", "/");
    expect(within(bar).getByRole("button", { name: "Run" })).toBeDisabled();
    // The status region exists before there is anything to say.
    expect(said()).toHaveAttribute("role", "status");
    expect(said()).toBeEmptyDOMElement();
  });

  describe('the "/" hotkey', () => {
    it("puts the caret into the line from anywhere on the screen", () => {
      mount();
      expect(line()).not.toHaveFocus();
      const notPrevented = fireEvent.keyDown(document.body, { key: "/" });
      expect(notPrevented).toBe(false);
      expect(line()).toHaveFocus();
    });

    it("works with Shift held: on a German keyboard the slash is Shift+7", () => {
      mount();
      fireEvent.keyDown(document.body, { key: "/", shiftKey: true });
      expect(line()).toHaveFocus();
    });

    it("is left alone while the GM types in another field", () => {
      mountHost({
        children: (
          <>
            <input aria-label="Elsewhere" />
            <textarea aria-label="Notes" />
            <ActionBar />
          </>
        ),
      });
      for (const name of ["Elsewhere", "Notes"]) {
        const field = screen.getByLabelText(name);
        act(() => field.focus());
        expect(fireEvent.keyDown(field, { key: "/" })).toBe(true);
        expect(field).toHaveFocus();
      }
    });

    it("is left alone with Ctrl, Cmd or Alt, and while a character is being composed", () => {
      mount();
      for (const init of [{ ctrlKey: true }, { metaKey: true }, { altKey: true }, { isComposing: true }, { keyCode: 229 }]) {
        expect(fireEvent.keyDown(document.body, { key: "/", ...init })).toBe(true);
        expect(line()).not.toHaveFocus();
      }
    });

    it("belongs to a dialog or a menu while one is open", async () => {
      mount();
      fireEvent.click(screen.getByRole("button", { name: "Roll" }));
      const panel = await screen.findByRole("dialog", { name: "Roll" });
      expect(fireEvent.keyDown(panel, { key: "/" })).toBe(true);
      expect(line()).not.toHaveFocus();
    });
  });

  describe("the list", () => {
    it("opens as the GM types, and aria-expanded says so", async () => {
      const onListOpenChange = vi.fn();
      mount({}, { onListOpenChange });
      expect(line()).toHaveAttribute("aria-expanded", "false");
      expect(list()).not.toBeVisible();

      focusLine();
      type("/");
      expect(line()).toHaveAttribute("aria-expanded", "true");
      expect(list()).toBeVisible();
      expect(list()).toHaveAccessibleName("Table actions");
      expect(line()).toHaveAttribute("aria-controls", list().id);
      expect(await option(/^\/roll/)).toBeInTheDocument();
      // All fifteen, and the first is the one Enter takes.
      expect(within(list()).getAllByRole("option")).toHaveLength(15);
      expect(highlighted()).toHaveTextContent("/roll");
      await waitFor(() => expect(onListOpenChange).toHaveBeenLastCalledWith(true));

      key("Escape");
      expect(line()).toHaveAttribute("aria-expanded", "false");
      await waitFor(() => expect(onListOpenChange).toHaveBeenLastCalledWith(false));
    });

    // The option Enter and Tab act on is the one assistive technology must be
    // pointed at — from the first key, not only after an arrow key (cmdk
    // refreshes the attribute on its own moves only).
    it("points aria-activedescendant at the highlighted option as the GM types", async () => {
      await mountLive();
      focusLine();
      for (const text of ["/", "/m", "/mute ", "/mute Zo"]) {
        type(text);
        await waitFor(() => expect(highlighted(), text).not.toBeNull());
        await waitFor(() => expect(line().getAttribute("aria-activedescendant"), text).toBe(highlighted()!.id));
      }
      expect(highlighted()).toHaveTextContent("Zoë");
    });

    it("never leaves aria-activedescendant on an option other than the highlighted one", async () => {
      await mountLive();
      focusLine();
      type("/mute ");
      await option(/^Bart/);
      // The arrows go through cmdk, which then holds "Zoë" …
      key("ArrowDown");
      await waitFor(() => expect(highlighted()).toHaveTextContent("Zoë"));
      key("ArrowUp");
      await waitFor(() => expect(highlighted()).toHaveTextContent("Bart"));
      // … and typing puts the highlight back on the first row each time.
      type("/mute Z");
      await waitFor(() => expect(highlighted()).toHaveTextContent("Zoë"));
      type("/mute ");
      await waitFor(() => expect(highlighted()).toHaveTextContent("Bart"));
      await waitFor(() => expect(line()).toHaveAttribute("aria-activedescendant", highlighted()!.id));
      // Let anything still pending settle: it must hold.
      await act(() => new Promise<void>((resolve) => setTimeout(resolve, 20)));
      expect(line()).toHaveAttribute("aria-activedescendant", highlighted()!.id);

      // Closed, the line points at nothing.
      key("Escape");
      await waitFor(() => expect(line()).not.toHaveAttribute("aria-activedescendant"));
    });

    it("narrows to the actions the typed name matches", async () => {
      mount();
      focusLine();
      type("/mu");
      await option(/^\/mute\b/);
      const names = within(list())
        .getAllByRole("option")
        .map((o) => o.querySelector(".gx-action-row__title")?.textContent);
      expect(names).toEqual(["/mute", "/muteall"]);
    });

    it("says so when nothing is called that — as text, not as a row to choose", () => {
      mount();
      focusLine();
      type("/dance");
      expect(list()).toHaveTextContent("No table action is called “/dance”.");
      expect(within(list()).queryAllByRole("option")).toHaveLength(0);
    });

    it("lists an action that cannot run now with the reason, and never disables it", async () => {
      mount();
      focusLine();
      type("/say");
      const row = await option(/^\/say/);
      expect(row).toHaveAttribute("data-unavailable", "true");
      expect(row).toHaveTextContent("Needs a live session.");
      expect(row).not.toHaveAttribute("aria-disabled", "true");
    });

    it("closes when focus leaves the line, and keeps the draft", async () => {
      mount();
      focusLine();
      type("/ro");
      await option(/^\/roll/);
      fireEvent.blur(line(), { relatedTarget: screen.getByRole("button", { name: "More" }) });
      expect(line()).toHaveAttribute("aria-expanded", "false");
      expect(line()).toHaveValue("/ro");
    });

    it("a press on a row takes it into the line", async () => {
      mount();
      focusLine();
      type("/ro");
      fireEvent.click(await option(/^\/roll/));
      expect(line()).toHaveValue("/roll ");
      expect(line()).toHaveFocus();
    });
  });

  describe("Enter", () => {
    it("takes a highlighted name into the line instead of running anything", async () => {
      const h = mount();
      focusLine();
      type("/ro");
      await option(/^\/roll/);
      key("Enter");
      expect(line()).toHaveValue("/roll ");
      expect(h.of("rollDice")).toHaveLength(0);
    });

    it("accepts a highlighted completion first, and runs on the next Enter", async () => {
      const h = await mountLive();
      focusLine();
      type("/mute Ba");
      await option(/^Bart/);
      await waitFor(() => expect(highlighted()).toHaveTextContent("Bart"));
      key("Enter");
      expect(line()).toHaveValue("/mute Bart ");
      expect(h.of("setAgentMute")).toHaveLength(0);

      await option("Mute Bart");
      key("Enter");
      await waitFor(() => expect(h.of("setAgentMute")).toEqual([{ agentId: "a-bart", muted: true }]));
      await waitFor(() => expect(said()).toHaveTextContent("Bart is muted."));
      // Done: the line is free for the next one.
      expect(line()).toHaveValue("");
      // Inline, on the bar: never a toast as well.
      expect(toast.success).not.toHaveBeenCalled();
      expect(toast).not.toHaveBeenCalled();
    });

    it("rolls, shows the dice in the status region and keeps the line for the next roll", async () => {
      const h = mount({ roll: () => ({ count: 2, sides: 6, rolls: [4, 2], total: 6 }) });
      focusLine();
      type("/roll 2d6");
      await option("Roll 2d6");
      key("Enter");
      await waitFor(() => expect(h.of("rollDice")).toEqual([{ expression: "2d6" }]));
      const bar = screen.getByRole("group", { name: "Table actions" });
      await waitFor(() =>
        expect(within(bar).getAllByRole("status").map((s) => s.textContent)).toContain("Rolled 2d6: 4, 2. Total 6."),
      );
      expect(bar.querySelectorAll(".gx-roll__die")).toHaveLength(2);
      expect(line()).toHaveValue("/roll 2d6");
      expect(toast.success).not.toHaveBeenCalled();

      key("Enter");
      await waitFor(() => expect(h.of("rollDice")).toHaveLength(2));
    });

    it("the Run button does what Enter does", async () => {
      const h = mount();
      type("/roll d20");
      const run = screen.getByRole("button", { name: "Run" });
      expect(run).toBeEnabled();
      fireEvent.click(run);
      await waitFor(() => expect(h.of("rollDice")).toEqual([{ expression: "d20" }]));
    });

    it("on an action that cannot run now says why, with the way out, and calls nothing", async () => {
      const h = mount();
      focusLine();
      type("/say Bart Hello there");
      await option(/Say as Bart/);
      key("Enter");
      const alert = await screen.findByRole("alert");
      expect(alert).toHaveTextContent("Needs a live session.");
      expect(h.of("say")).toHaveLength(0);
      expect(h.wire).not.toContain("Say");
      // What the GM typed stays, to be run once the session is live.
      expect(line()).toHaveValue("/say Bart Hello there");
      expect(toast.error).not.toHaveBeenCalled();
    });

    it("a refusal goes away when the line is edited", async () => {
      mount();
      focusLine();
      type("/mute Bart");
      await option(/Mute Bart/);
      key("Enter");
      await screen.findByRole("alert");
      type("/mute Bar");
      expect(screen.queryByRole("alert")).toBeNull();
    });

    it("on an unknown name says so and runs nothing", async () => {
      const h = mount();
      focusLine();
      type("/dance wildly");
      key("Enter");
      expect(await screen.findByRole("alert")).toHaveTextContent("No table action is called “/dance”.");
      expect(h.wire.filter((rpc) => !/^(Get|List)/.test(rpc))).toEqual([]);
    });

    it("on an incomplete /say opens the Say form with what was typed, and empties the line", async () => {
      const h = await mountLive();
      focusLine();
      type("/say Bart");
      await option(/Say form/);
      key("Enter");
      const panel = await screen.findByRole("dialog", { name: "Say" });
      await waitFor(() => expect(within(panel).getByRole("button", { name: "Who" })).toHaveTextContent("Bart"));
      expect(line()).toHaveValue("");
      expect(h.of("say")).toHaveLength(0);
      // The request was taken over: the host no longer holds it.
      expect(h.host().formRequest).toBeNull();
    });

    it("says what an NPC was made to say nowhere: not in the status, the history or the line", async () => {
      const h = await mountLive();
      focusLine();
      type("/say Bart The vault is under the well");
      await option(/Say as Bart/);
      key("Enter");
      await waitFor(() => expect(h.of("say")).toEqual([{ agentId: "a-bart", text: "The vault is under the well" }]));
      await waitFor(() => expect(said()).toHaveTextContent("Bart is saying it."));
      // The target stays for the next line; the words are gone.
      expect(line()).toHaveValue("/say Bart ");
      expect(h.host().history).toEqual(["/say Bart "]);
      expect(document.body.textContent).not.toContain("under the well");
      expect(JSON.stringify({ ...localStorage })).not.toContain("under the well");
      expect(toast.success).not.toHaveBeenCalled();
    });

    it("hands /search to the screen's transcript search", async () => {
      const h = mount();
      const onSearch = vi.fn();
      act(() => {
        h.host().registerSearch(onSearch);
      });
      focusLine();
      type("/search dragon");
      await option("Search the transcripts for “dragon”");
      key("Enter");
      await waitFor(() => expect(onSearch).toHaveBeenCalledWith("dragon"));
      expect(screen.queryByRole("alert")).toBeNull();
      expect(toast).not.toHaveBeenCalled();
    });

    it("is not ours while an input method composes a character", async () => {
      const h = mount();
      focusLine();
      type("/roll 2d6");
      await option("Roll 2d6");
      key("Enter", { isComposing: true });
      key("Enter", { keyCode: 229 });
      await act(() => new Promise<void>((resolve) => setTimeout(resolve, 20)));
      expect(h.of("rollDice")).toHaveLength(0);
      expect(line()).toHaveAttribute("aria-expanded", "true");
    });

    it("a bare /start joins the voice channel the screen's picker shows", async () => {
      const h = mount({
        voiceChannels: [
          { id: "v-tavern", name: "The Tavern" },
          { id: "v-cellar", name: "The Cellar" },
        ],
      });
      // What the Session screen does with its picker's selection.
      act(() => void h.host().registerStartChannel("v-cellar"));
      focusLine();
      type("/start");
      await option(/Start the session/);
      key("Enter");
      await waitFor(() => expect(h.of("startSession")).toEqual([{ voiceChannelId: "v-cellar" }]));
      await waitFor(() => expect(h.host().history).toEqual(["/start"]));
    });

    it("a /start with no channel to join asks for one and sends the GM to the picker", async () => {
      const focusPicker = vi.fn();
      const h = mount({
        voiceChannels: [
          { id: "v-tavern", name: "The Tavern" },
          { id: "v-cellar", name: "The Cellar" },
        ],
      });
      act(() => void h.host().registerStartChannel("", focusPicker));
      focusLine();
      type("/start");
      await option(/Start the session/);
      key("Enter");
      await waitFor(() => expect(said()).toHaveTextContent("Pick a voice channel."));
      expect(focusPicker).toHaveBeenCalledTimes(1);
      // The next step, not a failure.
      expect(screen.queryByRole("alert")).toBeNull();
      expect(h.of("startSession")).toHaveLength(0);
    });

    it("says a failure in the bar, in the app's words", async () => {
      const h = mount({
        fail: {
          rollDice: new ConnectError("SERVER ENGLISH", Code.InvalidArgument, {
            "Glyphoxa-Error-Reason": "dice_out_of_range",
          }),
        },
      });
      focusLine();
      type("/roll 2d6");
      await option("Roll 2d6");
      key("Enter");
      const alert = await screen.findByRole("alert");
      expect(alert).toHaveTextContent("Roll 1 to 100 dice with 2 to 1000 sides.");
      expect(alert).not.toHaveTextContent("SERVER ENGLISH");
      expect(h.of("rollDice")).toHaveLength(1);
      expect(toast.error).not.toHaveBeenCalled();
      // Dismissed, it is gone.
      fireEvent.click(within(alert).getByRole("button"));
      expect(screen.queryByRole("alert")).toBeNull();
    });
  });

  describe("Tab", () => {
    it("completes a highlighted name or value, and keeps focus in the line", async () => {
      await mountLive();
      focusLine();
      type("/mu");
      await option(/^\/mute\b/);
      expect(key("Tab")).toBe(false);
      expect(line()).toHaveValue("/mute ");

      type("/mute Zo");
      await option(/^Zoë/);
      await waitFor(() => expect(highlighted()).toHaveTextContent("Zoë"));
      expect(key("Tab")).toBe(false);
      expect(line()).toHaveValue("/mute Zoë ");
      expect(line()).toHaveFocus();
    });

    it("moves on like in any other field when there is nothing to complete", async () => {
      mount();
      focusLine();
      // The list is closed.
      expect(key("Tab")).toBe(true);
      // The run row is highlighted: Tab does not run it.
      type("/roll 2d6");
      await option("Roll 2d6");
      expect(key("Tab")).toBe(true);
      expect(line()).toHaveValue("/roll 2d6");
    });

    it("never takes Shift+Tab", async () => {
      mount();
      focusLine();
      type("/ro");
      await option(/^\/roll/);
      expect(key("Tab", { shiftKey: true })).toBe(true);
      expect(line()).toHaveValue("/ro");
    });
  });

  describe("Escape", () => {
    it("closes the list, then leaves the field — and never throws the draft away", async () => {
      mount();
      focusLine();
      type("/roll 2d");
      await within(list()).findAllByRole("option");
      expect(key("Escape")).toBe(false);
      expect(line()).toHaveAttribute("aria-expanded", "false");
      expect(line()).toHaveFocus();
      expect(line()).toHaveValue("/roll 2d");

      key("Escape");
      expect(line()).not.toHaveFocus();
      expect(line()).toHaveValue("/roll 2d");
    });
  });

  describe("the arrows", () => {
    it("ArrowDown opens the list again; inside it the arrows move the highlight", async () => {
      mount();
      focusLine();
      type("/mu");
      await option(/^\/mute\b/);
      key("Escape");
      key("ArrowDown");
      expect(line()).toHaveAttribute("aria-expanded", "true");
      await waitFor(() => expect(highlighted()).toHaveTextContent("/mute"));
      key("ArrowDown");
      await waitFor(() => expect(highlighted()).toHaveTextContent("/muteall"));
      // The highlighted option is the one assistive technology is pointed at.
      expect(line()).toHaveAttribute("aria-activedescendant", highlighted()!.id);
    });

    it("ArrowUp in an empty line walks back through what was run — without what was said", async () => {
      const h = await mountLive();
      focusLine();
      type("/say Bart Hello there");
      await option(/Say as Bart/);
      key("Enter");
      await waitFor(() => expect(h.of("say")).toHaveLength(1));
      await waitFor(() => expect(line()).toHaveValue("/say Bart "));
      type("/roll d20");
      await option("Roll d20");
      key("Enter");
      await waitFor(() => expect(h.of("rollDice")).toHaveLength(1));

      type("");
      key("ArrowUp");
      expect(line()).toHaveValue("/roll d20");
      key("ArrowUp");
      expect(line()).toHaveValue("/say Bart ");
      // The oldest: it stays.
      key("ArrowUp");
      expect(line()).toHaveValue("/say Bart ");
      key("ArrowDown");
      expect(line()).toHaveValue("/roll d20");
      key("ArrowDown");
      expect(line()).toHaveValue("");
      // Recalled, never run.
      expect(h.of("say")).toHaveLength(1);
      expect(h.of("rollDice")).toHaveLength(1);
    });

    it("ArrowUp leaves a line with text in it alone", () => {
      mount();
      focusLine();
      type("/roll");
      key("Escape");
      expect(key("ArrowUp")).toBe(true);
      expect(line()).toHaveValue("/roll");
    });
  });

  describe("the tiles", () => {
    it("open the action's form in a panel, and a roll made there is announced in it", async () => {
      const h = mount();
      fireEvent.click(screen.getByRole("button", { name: "Roll" }));
      const panel = await screen.findByRole("dialog", { name: "Roll" });
      fireEvent.click(within(panel).getByRole("button", { name: "Roll a d20" }));
      await waitFor(() => expect(h.of("rollDice")).toEqual([{ expression: "d20" }]));
      await waitFor(() => expect(within(panel).getAllByRole("status")[0]).toHaveTextContent("Rolled d20: 3."));
      expect(toast.success).not.toHaveBeenCalled();
    });

    it("are never disabled: an action that cannot run says why, with the way out", async () => {
      mount();
      const say = screen.getByRole("button", { name: "Say" });
      expect(say).toBeEnabled();
      fireEvent.click(say);
      const panel = await screen.findByRole("dialog", { name: "Say" });
      expect(panel).toHaveTextContent("Needs a live session.");
      expect(within(panel).queryByLabelText("What they say")).toBeNull();
    });

    it("the Where tile names where the party is", async () => {
      const h = await mountLive();
      focusLine();
      type("/where Saltmarsh Docks");
      await option("Move the party to Saltmarsh, at Docks");
      key("Enter");
      await waitFor(() => expect(h.of("setPartyMarker")).toEqual([{ mapId: "m-salt", pinId: "p-docks" }]));
      await waitFor(() => expect(said()).toHaveTextContent("The party is on Saltmarsh, at Docks."));
      expect(within(screen.getByRole("button", { name: /^Where/ })).getByText("Saltmarsh · Docks")).toBeInTheDocument();
    });

    // After a reload nothing was set from here: the place comes with GetSession.
    it("the Where tile names the place the session already has, in full in its title", async () => {
      const place = "The Rusty Anchor — ground floor";
      const h = await mountLive({ partyMarker: { mapId: "m-anchor", mapName: place } });
      const tile = await screen.findByRole("button", { name: `Where ${place}` });
      // The tile cuts a long place short (actionBar.css); the title does not.
      expect(within(tile).getByText(place)).toHaveAttribute("title", place);
      expect(h.of("setPartyMarker")).toHaveLength(0);

      fireEvent.click(tile);
      const panel = await screen.findByRole("dialog", { name: "Where" });
      expect(await within(panel).findByText(`The party is on ${place}.`)).toBeInTheDocument();
      expect(h.of("setPartyMarker")).toHaveLength(0);
    });

    it("the Where tile is only its name while the party is nowhere", async () => {
      await mountLive();
      expect(screen.getByRole("button", { name: "Where" }).querySelector(".gx-actionbar__tile-note")).toBeNull();
    });

    it("More runs an action with nothing to fill in at once", async () => {
      const h = await mountLive();
      fireEvent.keyDown(screen.getByRole("button", { name: "More" }), { key: "Enter" });
      fireEvent.click(await screen.findByRole("menuitem", { name: /Mute all/ }));
      await waitFor(() => expect(h.of("setAllMute")).toEqual([{ muted: true }]));
      await waitFor(() => expect(said()).toHaveTextContent("All NPCs are muted."));
    });

    it("More starts one that needs a target on the line, with the list of who it can be", async () => {
      const h = await mountLive();
      fireEvent.keyDown(screen.getByRole("button", { name: "More" }), { key: "Enter" });
      const items = await screen.findAllByRole("menuitem");
      // The eleven actions without a tile, each with what to type for it.
      expect(items).toHaveLength(11);
      fireEvent.click(screen.getByRole("menuitem", { name: /^Mute\b(?! all)/ }));
      await waitFor(() => expect(line()).toHaveValue("/mute "));
      expect(await option(/^Bart/)).toBeInTheDocument();
      expect(h.of("setAgentMute")).toHaveLength(0);
    });
  });

  it("says when the session runs in another campaign, with the way there", async () => {
    const h = mount({ liveElsewhere: true });
    await untilLiveAnywhere(h);
    const bar = screen.getByRole("group", { name: "Table actions" });
    expect(await within(bar).findByText("The session is running in another campaign.")).toBeInTheDocument();
    fireEvent.click(within(bar).getByRole("button", { name: "Go to that campaign" }));
    expect(h.locations.at(-1)).toMatchObject({ campaignId: "c2", screen: "session" });
  });

  it("opens a form the host was asked for — from the palette — and withdraws the request", async () => {
    const h = await mountLive();
    act(() => h.host().openForm("direct", { as: "a-zoe" }));
    const panel = await screen.findByRole("dialog", { name: "Direct" });
    await waitFor(() => expect(within(panel).getByRole("button", { name: "Who" })).toHaveTextContent("Zoë"));
    await waitFor(() => expect(h.host().formRequest).toBeNull());
  });

  describe("on a phone", () => {
    beforeEach(stubPhone);

    const sheet = () => screen.findByRole("dialog", { name: "Table actions" });

    it("is one button that opens the line and the tiles in a sheet", async () => {
      mount();
      expect(screen.queryByRole("combobox", { name: "Table action" })).toBeNull();
      fireEvent.click(screen.getByRole("button", { name: "Table actions" }));
      const dialog = await sheet();
      expect(within(dialog).getByRole("combobox", { name: "Table action" })).toBeInTheDocument();
      for (const name of ["Roll", "Say", "Direct", "Where", "More"]) {
        expect(within(dialog).getByRole("button", { name })).toBeInTheDocument();
      }
    });

    it('"/" opens the sheet', async () => {
      mount();
      fireEvent.keyDown(document.body, { key: "/" });
      expect(await sheet()).toBeInTheDocument();
    });

    it("a tile opens its form inline below the tiles, and closes it again", async () => {
      const h = mount();
      fireEvent.click(screen.getByRole("button", { name: "Table actions" }));
      const dialog = await sheet();
      const roll = within(dialog).getByRole("button", { name: "Roll" });
      expect(roll).toHaveAttribute("aria-expanded", "false");
      fireEvent.click(roll);
      expect(roll).toHaveAttribute("aria-expanded", "true");
      const form = within(dialog).getByRole("group", { name: "Roll" });
      // In the sheet itself, not in a panel of its own.
      expect(document.getElementById(roll.getAttribute("aria-controls")!)).toContainElement(form);
      expect(screen.getAllByRole("dialog")).toHaveLength(1);
      fireEvent.click(within(form).getByRole("button", { name: "Roll a d6" }));
      await waitFor(() => expect(h.of("rollDice")).toEqual([{ expression: "d6" }]));

      fireEvent.click(roll);
      expect(within(dialog).queryByRole("group", { name: "Roll" })).toBeNull();
    });

    it("says a refusal as an Alert in the sheet, never as a toast behind it", async () => {
      const h = mount();
      fireEvent.click(screen.getByRole("button", { name: "Table actions" }));
      const dialog = await sheet();
      const field = within(dialog).getByRole("combobox", { name: "Table action" });
      act(() => field.focus());
      fireEvent.change(field, { target: { value: "/mute Bart" } });
      await within(dialog).findByRole("option", { name: /Mute Bart/ });
      fireEvent.keyDown(field, { key: "Enter" });
      expect(await within(dialog).findByRole("alert")).toHaveTextContent("Needs a live session.");
      expect(h.of("setAgentMute")).toHaveLength(0);
      expect(toast.error).not.toHaveBeenCalled();
    });

    it("a form asked for from the line takes focus, in view", async () => {
      const scrolled = vi.spyOn(Element.prototype, "scrollIntoView");
      await mountLive();
      fireEvent.click(screen.getByRole("button", { name: "Table actions" }));
      const dialog = await sheet();
      const field = within(dialog).getByRole("combobox", { name: "Table action" });
      act(() => field.focus());
      fireEvent.change(field, { target: { value: "/say" } });
      fireEvent.keyDown(field, { key: "Escape" });
      fireEvent.keyDown(field, { key: "Enter" });
      const form = await within(dialog).findByRole("group", { name: "Say" });
      const holder = form.closest(".gx-actionbar__inline-form")!;
      await waitFor(() => expect(holder).toContainElement(document.activeElement as HTMLElement));
      expect(scrolled.mock.contexts).toContain(holder);
    });

    // The question is a second modal over the sheet. As it goes, the sheet's
    // focus scope takes focus back — onto the sheet itself, not the line.
    it("after a question asked over the sheet, the caret is back in the line", async () => {
      await mountLive();
      fireEvent.click(screen.getByRole("button", { name: "Table actions" }));
      const dialog = await sheet();
      const field = within(dialog).getByRole("combobox", { name: "Table action" });
      act(() => field.focus());
      fireEvent.change(field, { target: { value: "/standin Kira" } });
      await within(dialog).findByRole("option", { name: /stand-in.*Kira|Kira.*stand-in/i });
      fireEvent.keyDown(field, { key: "Enter" });
      const question = await screen.findByRole("alertdialog");
      await waitFor(() => expect(question).toContainElement(document.activeElement as HTMLElement));
      fireEvent.click(within(question).getByRole("button", { name: "Cancel" }));
      await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
      await waitFor(() => expect(field).toHaveFocus());
    });

    it("a form does not outlive the sheet it was opened in", async () => {
      mount();
      fireEvent.click(screen.getByRole("button", { name: "Table actions" }));
      const dialog = await sheet();
      fireEvent.click(within(dialog).getByRole("button", { name: "Roll" }));
      expect(within(dialog).getByRole("group", { name: "Roll" })).toBeInTheDocument();
      fireEvent.keyDown(dialog, { key: "Escape" });
      await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

      // Opened again, the sheet is as it starts: no form.
      fireEvent.click(screen.getByRole("button", { name: "Table actions" }));
      expect(within(await sheet()).queryByRole("group", { name: "Roll" })).toBeNull();
    });

    it("keeps the draft when the sheet is closed and opened again", async () => {
      mount();
      fireEvent.click(screen.getByRole("button", { name: "Table actions" }));
      const dialog = await sheet();
      const field = within(dialog).getByRole("combobox", { name: "Table action" });
      fireEvent.change(field, { target: { value: "/roll 2d" } });
      fireEvent.keyDown(field, { key: "Escape" });
      fireEvent.keyDown(dialog, { key: "Escape" });
      await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
      fireEvent.click(screen.getByRole("button", { name: "Table actions" }));
      expect(within(await sheet()).getByRole("combobox", { name: "Table action" })).toHaveValue("/roll 2d");
    });
  });

  // One state drives the sheet's inline form and the wide bar's popover: a
  // form left open as the window was widened opened as a popover by itself.
  it("a form opened on a phone does not reappear as a panel when the window is widened", async () => {
    let narrow = true;
    const listeners = new Set<(event: { matches: boolean }) => void>();
    vi.stubGlobal("matchMedia", (query: string) => ({
      get matches() {
        return narrow && query.includes("640px");
      },
      addEventListener: (_: string, fn: (event: { matches: boolean }) => void) => {
        if (query.includes("640px")) listeners.add(fn);
      },
      removeEventListener: (_: string, fn: (event: { matches: boolean }) => void) => listeners.delete(fn),
    }));
    mount();
    fireEvent.click(screen.getByRole("button", { name: "Table actions" }));
    const dialog = await screen.findByRole("dialog", { name: "Table actions" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Roll" }));
    expect(within(dialog).getByRole("group", { name: "Roll" })).toBeInTheDocument();

    narrow = false;
    act(() => listeners.forEach((fn) => fn({ matches: false })));
    await waitFor(() => expect(screen.getByRole("combobox", { name: "Table action" })).toBeInTheDocument());
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.queryByRole("group", { name: "Roll" })).toBeNull();
  });

  describe("a finished run's result", () => {
    it("can be put away, and the caret goes to the line", async () => {
      mount({ roll: () => ({ count: 4, sides: 6, rolls: [3, 3, 3, 3], total: 12 }) });
      focusLine();
      type("/roll 4d6");
      await option(/Roll 4d6/);
      key("Enter");
      const bar = screen.getByRole("group", { name: "Table actions" });
      await waitFor(() => expect(bar.querySelectorAll(".gx-roll__die")).toHaveLength(4));
      act(() => (document.activeElement as HTMLElement).blur());

      fireEvent.click(within(bar).getByRole("button", { name: "Dismiss" }));
      expect(bar.querySelectorAll(".gx-roll__die")).toHaveLength(0);
      expect(within(bar).queryByRole("button", { name: "Dismiss" })).toBeNull();
      expect(line()).toHaveFocus();
    });

    it("has nothing to put away while a run is under way or nothing was run", async () => {
      let release!: () => void;
      const gate = new Promise<void>((resolve) => (release = resolve));
      const h = mount({ hold: { rollDice: gate } });
      const bar = screen.getByRole("group", { name: "Table actions" });
      expect(within(bar).queryByRole("button", { name: "Dismiss" })).toBeNull();
      focusLine();
      type("/roll d6");
      await option(/Roll d6/);
      key("Enter");
      await waitFor(() => expect(h.of("rollDice")).toHaveLength(1));
      expect(within(bar).queryByRole("button", { name: "Dismiss" })).toBeNull();
      await act(async () => release());
      expect(await within(bar).findByRole("button", { name: "Dismiss" })).toBeInTheDocument();
    });
  });
});

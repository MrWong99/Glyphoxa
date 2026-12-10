import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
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
import { mountHost, untilLive, type HostOpts } from "@/actions/hostTestKit";
import { ActionBar } from "@/screens/session/ActionBar";
import { CommandPalette } from "./CommandPalette";

// The palette's action mode (ADR-0070): a query that starts with "/" is a
// Table Action typed on a line, over the same engine as the Session screen's
// Action bar. These tests mount the palette inside a real Table Action host on
// another screen (Configuration), which is where the palette earns its keep.
// The palette without a host — a Campaign Guest's — is in
// CommandPalette.test.tsx.

function mount(opts: HostOpts = {}) {
  const h = mountHost({
    initial: { screen: "configuration" },
    ...opts,
    children: (
      <>
        <button type="button">somewhere on the page</button>
        <CommandPalette />
      </>
    ),
  });
  fireEvent.keyDown(document, { key: "k", ctrlKey: true });
  return h;
}

async function mountLive(opts: HostOpts = {}) {
  const h = mount({ live: true, ...opts });
  await untilLive(h);
  return h;
}

const input = () => screen.getByPlaceholderText<HTMLInputElement>("Search or jump to…");
const dialog = () => screen.getByTestId("command-palette");
const type = (text: string) => fireEvent.change(input(), { target: { value: text } });
const key = (k: string, init: KeyboardEventInit = {}) => fireEvent.keyDown(input(), { key: k, ...init });
const option = (name: RegExp | string) => within(dialog()).findByRole("option", { name });
const highlighted = () => dialog().querySelector('[cmdk-item][data-selected="true"]');
const headings = () => [...dialog().querySelectorAll("[cmdk-group-heading]")].map((h) => h.textContent);
/** The palette's own status sentence. */
const said = () => dialog().querySelector(".gx-palette__result-text")!;
const SEARCHES = ["SearchNodes", "SearchTranscripts", "SearchHighlights"];
const pause = (ms: number) => act(() => new Promise<void>((resolve) => setTimeout(resolve, ms)));

beforeEach(() => localStorage.clear());
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("CommandPalette action mode", () => {
  it("tells a GM how to get to the Table Actions, under the usual hint", () => {
    mount();
    expect(within(dialog()).getByText("Type / for table actions, like /roll 2d6.")).toBeInTheDocument();
    // The field says what it always said.
    expect(input()).toHaveAttribute("placeholder", "Search or jump to…");
  });

  it("points aria-activedescendant at the highlighted row as the line is typed", async () => {
    await mountLive();
    for (const text of ["/", "/mu", "/mute ", "/mute Zo"]) {
      type(text);
      await waitFor(() => expect(highlighted(), text).not.toBeNull());
      await waitFor(() => expect(input().getAttribute("aria-activedescendant"), text).toBe(highlighted()!.id));
    }
    expect(highlighted()).toHaveTextContent("Zoë");
    // Back to a search: cmdk's own highlight, and the attribute follows it.
    type("cast");
    await waitFor(() => expect(highlighted()).not.toBeNull());
    await waitFor(() => expect(input()).toHaveAttribute("aria-activedescendant", highlighted()!.id));
  });

  it('"/" turns the list into the Table Actions and nothing else', async () => {
    mount();
    expect(headings()).toContain("Go to");
    type("/");
    await option(/^\/roll/);
    expect(headings()).toEqual(["Table actions"]);
    expect(within(dialog()).getAllByRole("option")).toHaveLength(12);
    expect(highlighted()).toHaveTextContent("/roll");
    expect(within(dialog()).queryByText(/Type to search/)).toBeNull();
    // The keys this mode answers to.
    const footer = dialog().querySelector(".gx-palette__footer")!;
    expect(footer).toHaveTextContent("run");
    expect(footer).toHaveTextContent("Tabcomplete");
    expect(footer).toHaveTextContent("close");
    expect(input()).toHaveAttribute("placeholder", "Search or jump to…");

    // Back to a search: everything is where it was.
    type("wiki");
    await waitFor(() => expect(headings()).toContain("Go to"));
    expect(headings()).not.toContain("Table actions");
  });

  it("searches nothing while the query starts with a slash", async () => {
    const h = mount();
    type("/say Bart the vault is under the well");
    // Well past the search debounce.
    await pause(350);
    for (const rpc of SEARCHES) expect(h.wire).not.toContain(rpc);
    expect(h.wire).not.toContain("SearchTranscriptLines");
    // Nor right after the line is cleared, while the debounce still runs.
    type("");
    await pause(350);
    for (const rpc of SEARCHES) expect(h.wire).not.toContain(rpc);
    // What was to be said is in no query's key, fetched or not.
    const keys = JSON.stringify(h.queryClient.getQueryCache().getAll().map((query) => query.queryKey));
    expect(keys).not.toContain("under the well");
    // An ordinary query still searches.
    type("vault");
    await waitFor(() => expect(h.wire).toEqual(expect.arrayContaining(SEARCHES)));
  });

  it("lists an action that cannot run now with the reason, and never disables it", async () => {
    mount();
    type("/say");
    const row = await option(/^\/say/);
    expect(row).toHaveAttribute("data-unavailable", "true");
    expect(row).toHaveTextContent("Needs a live session.");
    expect(row).not.toHaveAttribute("aria-disabled", "true");
  });

  it("Enter on a name writes it into the field", async () => {
    const h = mount();
    type("/ro");
    await option(/^\/roll/);
    key("Enter");
    expect(input()).toHaveValue("/roll ");
    expect(h.of("rollDice")).toHaveLength(0);
    expect(dialog()).toBeInTheDocument();
  });

  it("a roll keeps the palette open and shows the dice in its status region — no toast", async () => {
    const h = mount({ roll: () => ({ count: 2, sides: 6, rolls: [5, 1], total: 6 }) });
    // The region is there before there is anything to say.
    expect(said()).toHaveAttribute("role", "status");
    expect(said()).toBeEmptyDOMElement();

    type("/roll 2d6");
    await option("Roll 2d6");
    key("Enter");
    await waitFor(() => expect(h.of("rollDice")).toEqual([{ expression: "2d6" }]));
    await waitFor(() =>
      expect(within(dialog()).getAllByRole("status").map((s) => s.textContent)).toContain("Rolled 2d6: 5, 1. Total 6."),
    );
    expect(dialog().querySelectorAll(".gx-roll__die")).toHaveLength(2);
    expect(screen.getByTestId("command-palette")).toBeInTheDocument();
    // The line stays: Enter rolls again.
    expect(input()).toHaveValue("/roll 2d6");
    key("Enter");
    await waitFor(() => expect(h.of("rollDice")).toHaveLength(2));
    expect(toast.success).not.toHaveBeenCalled();
    expect(toast).not.toHaveBeenCalled();

    // The dice stay while the line is still a roll, and go with it.
    type("/roll 3d6");
    expect(dialog().querySelectorAll(".gx-roll__die")).toHaveLength(2);
    type("/mute");
    expect(dialog().querySelectorAll(".gx-roll__die")).toHaveLength(0);
  });

  it("anything else closes the palette first and reports as a toast — once", async () => {
    const h = await mountLive();
    const origin = screen.getByRole("button", { name: "somewhere on the page" });
    type("/mute Bart");
    await option("Mute Bart");
    key("Enter");
    await waitFor(() => expect(screen.queryByTestId("command-palette")).toBeNull());
    await waitFor(() => expect(h.of("setAgentMute")).toEqual([{ agentId: "a-bart", muted: true }]));
    await waitFor(() => expect(toast.success).toHaveBeenCalledTimes(1));
    expect(vi.mocked(toast.success).mock.calls[0][0]).toBe("Bart is muted.");
    expect(origin).toBeInTheDocument();
  });

  it("never puts what an NPC was made to say into a toast", async () => {
    const h = await mountLive();
    type("/say Bart The vault is under the well");
    await option(/Say as Bart/);
    key("Enter");
    await waitFor(() => expect(h.of("say")).toEqual([{ agentId: "a-bart", text: "The vault is under the well" }]));
    await waitFor(() => expect(toast.success).toHaveBeenCalledTimes(1));
    expect(JSON.stringify(vi.mocked(toast.success).mock.calls)).not.toContain("under the well");
    expect(h.host().history).toEqual(["/say Bart "]);
  });

  it("a line that cannot run says why in the palette, stays open and calls nothing", async () => {
    const h = mount();
    type("/mute Bart");
    await option(/Mute Bart/);
    key("Enter");
    await waitFor(() => expect(said()).toHaveTextContent("Needs a live session."));
    expect(screen.getByTestId("command-palette")).toBeInTheDocument();
    expect(h.of("setAgentMute")).toHaveLength(0);
    expect(toast.error).not.toHaveBeenCalled();
    // It was about the line as it stood.
    type("/mute Bar");
    expect(said()).toBeEmptyDOMElement();
  });

  it("a name nobody has is said in the palette, and nothing runs", async () => {
    const h = await mountLive();
    type("/mute Nobody");
    await option(/No NPC called “Nobody”/);
    key("Enter");
    await waitFor(() => expect(said()).toHaveTextContent("No NPC called “Nobody”."));
    expect(h.of("setAgentMute")).toHaveLength(0);
    expect(screen.getByTestId("command-palette")).toBeInTheDocument();
  });

  it("an incomplete /say opens the Say form on the Session screen, with what was typed", async () => {
    const h = await mountLive();
    type("/say Bart");
    await option(/Say form/);
    key("Enter");
    await waitFor(() => expect(screen.queryByTestId("command-palette")).toBeNull());
    expect(h.locations.at(-1)).toMatchObject({ screen: "session" });
    await waitFor(() => expect(h.host().formRequest).toMatchObject({ form: "say", prefill: { as: "a-bart" } }));
    expect(h.of("say")).toHaveLength(0);
  });

  describe("Tab", () => {
    it("completes a highlighted value inside the dialog's Tab trap, and keeps the caret in the field", async () => {
      const h = await mountLive();
      type("/mute Ba");
      await option(/^Bart/);
      // The NPCs arrived after the last keystroke: the highlight is on the match.
      await waitFor(() => expect(highlighted()).toHaveTextContent("Bart"));
      expect(key("Tab")).toBe(false);
      expect(input()).toHaveValue("/mute Bart ");
      expect(input()).toHaveFocus();
      expect(h.of("setAgentMute")).toHaveLength(0);

      // And the next Enter runs it.
      await option("Mute Bart");
      key("Enter");
      await waitFor(() => expect(h.of("setAgentMute")).toEqual([{ agentId: "a-bart", muted: true }]));
    });

    it("completes a highlighted name", async () => {
      mount();
      type("/mu");
      await option(/^\/mute\b/);
      key("Tab");
      expect(input()).toHaveValue("/mute ");
    });

    // An input method uses Tab to pick a candidate: that is its key.
    it("is not taken while an input method is composing", async () => {
      mount();
      type("/mu");
      await option(/^\/mute\b/);
      key("Tab", { isComposing: true });
      expect(input()).toHaveValue("/mu");
      key("Tab", { keyCode: 229 });
      expect(input()).toHaveValue("/mu");
    });

    it("is left to the dialog when there is nothing to complete: nothing runs, focus stays inside", async () => {
      const h = mount();
      type("/roll 2d6");
      await option("Roll 2d6");
      key("Tab");
      expect(input()).toHaveValue("/roll 2d6");
      expect(h.of("rollDice")).toHaveLength(0);
      expect(dialog()).toContainElement(document.activeElement as HTMLElement);
      // Shift+Tab is never taken.
      type("/mu");
      await option(/^\/mute\b/);
      key("Tab", { shiftKey: true });
      expect(input()).toHaveValue("/mu");
    });
  });

  it("Escape closes the palette as it always did", async () => {
    mount();
    type("/roll 2d6");
    await option("Roll 2d6");
    key("Escape");
    expect(screen.queryByTestId("command-palette")).toBeNull();
  });

  describe("/search", () => {
    const HITS = [
      { sessionId: "vs-old", lineId: "u:3", who: "Bart", kind: "npc", text: "The dragon sleeps under the well" },
      { sessionId: "vs-new", lineId: "a:7", who: "Lena", kind: "player", text: "Which dragon?" },
    ];

    it("lists the matching lines as it is typed, and a line opens in its session", async () => {
      const h = mount({ lineHits: HITS });
      type("/search dragon");
      const hit = await option(/The dragon sleeps under the well/);
      expect(h.of("searchTranscriptLines")).toEqual([{ query: "dragon" }]);
      expect(headings()).toEqual(["Table actions", "Transcripts"]);
      for (const rpc of SEARCHES) expect(h.wire).not.toContain(rpc);

      fireEvent.click(hit);
      await waitFor(() => expect(screen.queryByTestId("command-palette")).toBeNull());
      expect(h.locations.at(-1)).toMatchObject({ screen: "session", search: { session: "vs-old", line: "u:3" } });
    });

    it("Enter hands the search to the Session screen's transcript search", async () => {
      const h = mount({ lineHits: HITS });
      const onSearch = vi.fn();
      type("/search dragon");
      await option("Search the transcripts for “dragon”");
      key("Enter");
      await waitFor(() => expect(screen.queryByTestId("command-palette")).toBeNull());
      await waitFor(() => expect(h.locations.at(-1)).toMatchObject({ screen: "session" }));
      // The screen takes it as soon as it is there.
      h.host().registerSearch(onSearch);
      await waitFor(() => expect(onSearch).toHaveBeenCalledWith("dragon"));
      expect(toast).not.toHaveBeenCalled();
      expect(toast.success).not.toHaveBeenCalled();
    });

    it("says so when no line matches", async () => {
      mount({ lineHits: [] });
      type("/search owlbear");
      expect(await within(dialog()).findByText("No results for “owlbear”.")).toBeInTheDocument();
    });
  });
});

// The palette is modal: while it is open, focus stays in it. The Action bar is
// the reason this needs saying — it is a second cmdk instance on the page, and
// cmdk focuses "its own" input whenever its highlight changes while ANY cmdk
// input has focus. Closing the bar's list as the palette opens does exactly
// that.
describe("CommandPalette over the Action bar", () => {
  const barLine = () => document.querySelector<HTMLInputElement>(".gx-actionbar__input")!;
  const paletteInput = () => screen.findByPlaceholderText<HTMLInputElement>("Search or jump to…");

  function mountBoth() {
    return mountHost({
      initial: { screen: "session" },
      children: (
        <>
          <ActionBar />
          <CommandPalette />
        </>
      ),
    });
  }

  it("Ctrl+K with the bar's list open leaves focus in the palette, and Escape closes it", async () => {
    mountBoth();
    act(() => barLine().focus());
    // One row, highlighted: the case in which cmdk reselects as it goes away.
    fireEvent.change(barLine(), { target: { value: "/roll 2d6" } });
    const barList = barLine().closest(".gx-actionbar__line")!.querySelector<HTMLElement>('[role="listbox"]')!;
    await waitFor(() => expect(within(barList).getAllByRole("option")).toHaveLength(1));

    fireEvent.keyDown(barLine(), { key: "k", ctrlKey: true });
    const field = await paletteInput();
    // Whatever the bar's cmdk does as its list closes has happened by now.
    await pause(30);
    expect(field).toHaveFocus();
    // The bar keeps its draft; nothing was run.
    expect(barLine()).toHaveValue("/roll 2d6");

    fireEvent.keyDown(document.activeElement!, { key: "Escape" });
    await waitFor(() => expect(screen.queryByTestId("command-palette")).toBeNull());
  });

  it("sends focus back to its field when something behind it takes it", async () => {
    mountBoth();
    fireEvent.keyDown(document, { key: "k", ctrlKey: true });
    const field = await paletteInput();
    expect(field).toHaveFocus();
    act(() => barLine().focus());
    expect(field).toHaveFocus();
  });
});

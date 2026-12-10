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

import { mountHost, untilLive, type HostOpts } from "@/actions/hostTestKit";
import { Session } from "./Session";

// The Session screen with a Table Action host above it (ADR-0070): where the
// Action bar sits, what the screen does for it — lifting the sticky top while
// the bar's list is open, lending `/start` its channel picker, taking a
// `/search` into its own transcript search — and what it leaves alone. The
// bar's own keys are in ActionBar.test.tsx; the screen without a host is in
// Session.test.tsx.

const CONNECTED = { lines: [], status: "live", connection: "connected", typing: { active: false, label: "" } };

function mount(opts: HostOpts = {}) {
  return mountHost({ ...opts, children: <Session /> });
}

const bar = () => screen.findByRole("group", { name: "Table actions" });
const line = () => screen.getByRole<HTMLInputElement>("combobox", { name: "Table action" });
/** Puts the caret into the line — in act(): taking focus is a state change. */
const focusLine = () => act(() => line().focus());
const type = (text: string) => fireEvent.change(line(), { target: { value: text } });
const top = () => document.querySelector<HTMLElement>(".gx-session__top")!;

const TWO_CHANNELS = [
  { id: "v-tavern", name: "The Tavern" },
  { id: "v-cellar", name: "The Cellar" },
];

beforeEach(() => {
  localStorage.clear();
  globalThis.fetch = (async () =>
    new Response(JSON.stringify(CONNECTED), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    })) as typeof fetch;
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("Session with Table Actions", () => {
  it("docks the Action bar under the control card while idle", async () => {
    mount();
    const group = await bar();
    // The last thing in the top of the screen: under the card, outside it.
    expect(top().lastElementChild).toBe(group);
    expect(group.closest(".gx-card")).toBeNull();
    expect(await screen.findByRole("button", { name: /start session/i })).toBeInTheDocument();
  });

  it("keeps the bar in the sticky top while the session is live", async () => {
    const h = mount({ live: true });
    await untilLive(h);
    expect(await screen.findByRole("button", { name: /stop session/i })).toBeInTheDocument();
    const group = await bar();
    expect(top().lastElementChild).toBe(group);
    // The sticky rule is `.gx-session-screen[data-live] .gx-session__top`.
    await waitFor(() => expect(top().closest("[data-live]")).not.toBeNull());
  });

  it("lifts the top of the screen for as long as the bar's list is open", async () => {
    mount();
    await bar();
    expect(top()).not.toHaveAttribute("data-popup-open");
    focusLine();
    type("/ro");
    await waitFor(() => expect(top()).toHaveAttribute("data-popup-open", "true"));
    fireEvent.keyDown(line(), { key: "Escape" });
    await waitFor(() => expect(top()).not.toHaveAttribute("data-popup-open"));
    // The draft is still there.
    expect(line()).toHaveValue("/ro");
  });

  it("takes /search into the transcript search: filled in, searched, on the Transcript tab, with focus", async () => {
    const h = mount();
    await bar();
    // On another tab: the search belongs to the transcript.
    const tabs = screen.getByRole("group", { name: "Session view" });
    fireEvent.click(within(tabs).getByRole("button", { name: /^Highlights/ }));
    expect(within(tabs).getByRole("button", { name: "Transcript" })).toHaveAttribute("aria-pressed", "false");
    focusLine();
    type("/search dragon");
    await within(await bar()).findByRole("option", { name: "Search the transcripts for “dragon”" });
    fireEvent.keyDown(line(), { key: "Enter" });

    const search = await screen.findByRole("searchbox", { name: "Search the transcript" });
    await waitFor(() => expect(search).toHaveValue("dragon"));
    await waitFor(() => expect(search).toHaveFocus());
    expect(within(tabs).getByRole("button", { name: "Transcript" })).toHaveAttribute("aria-pressed", "true");
    await waitFor(() => expect(h.wire).toContain("SearchTranscriptLines"));
    // The line keeps the search, to be refined and run again.
    expect(line()).toHaveValue("/search dragon");
  });

  it("the transcript search still works by hand", async () => {
    mount();
    await bar();
    const search = await screen.findByRole("searchbox", { name: "Search the transcript" });
    fireEvent.change(search, { target: { value: "vault" } });
    expect(search).toHaveValue("vault");
    fireEvent.click(screen.getByRole("button", { name: /clear/i }));
    expect(search).toHaveValue("");
  });

  it("a bare /start with no voice channel picked sends the GM to the picker", async () => {
    const h = mount({ voiceChannels: TWO_CHANNELS });
    await bar();
    const picker = await screen.findByRole("combobox", { name: "Voice channel" });
    focusLine();
    type("/start");
    await within(await bar()).findByRole("option", { name: /Start the session/ });
    fireEvent.keyDown(line(), { key: "Enter" });
    await waitFor(() => expect(picker).toHaveFocus());
    expect(await bar()).toHaveTextContent("Pick a voice channel.");
    expect(h.of("startSession")).toHaveLength(0);
  });

  it("a bare /start joins the channel picked on the screen", async () => {
    const h = mount({ voiceChannels: TWO_CHANNELS });
    await bar();
    const picker = await screen.findByRole("combobox", { name: "Voice channel" });
    await waitFor(() => expect(picker).toBeEnabled());
    fireEvent.keyDown(picker, { key: "Enter" });
    fireEvent.click(await screen.findByRole("option", { name: "The Cellar" }));
    await waitFor(() => expect(picker).toHaveTextContent("The Cellar"));

    focusLine();
    type("/start");
    await within(await bar()).findByRole("option", { name: /Start the session/ });
    fireEvent.keyDown(line(), { key: "Enter" });
    await waitFor(() => expect(h.of("startSession")).toEqual([{ voiceChannelId: "v-cellar" }]));
  });
});

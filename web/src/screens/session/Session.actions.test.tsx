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

import { Code, ConnectError } from "@connectrpc/connect";
import { toast } from "sonner";

import { mountHost, SESSION_NEW, SESSION_OLD, untilLive, type Harness, type HostOpts } from "@/actions/hostTestKit";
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

  it("the Start session button of a tile that needs a live session joins the picked channel too", async () => {
    // The last session was in the Tavern; the pick below is not remembered
    // until a start succeeds — and it is what the GM sees.
    localStorage.setItem("gx-voice-channel:g1", "v-tavern");
    const h = mount({ voiceChannels: TWO_CHANNELS });
    await bar();
    const picker = await screen.findByRole("combobox", { name: "Voice channel" });
    await waitFor(() => expect(picker).toHaveTextContent("The Tavern"));
    fireEvent.keyDown(picker, { key: "Enter" });
    fireEvent.click(await screen.findByRole("option", { name: "The Cellar" }));
    await waitFor(() => expect(picker).toHaveTextContent("The Cellar"));

    fireEvent.click(within(await bar()).getByRole("button", { name: "Say" }));
    const panel = await screen.findByRole("dialog", { name: "Say" });
    expect(panel).toHaveTextContent("Needs a live session.");
    fireEvent.click(within(panel).getByRole("button", { name: "Start session" }));
    await waitFor(() => expect(h.of("startSession")).toEqual([{ voiceChannelId: "v-cellar" }]));
  });
});

// The recap card's two deliveries (ADR-0070): the buttons run the Recap Table
// Action for the session on screen, so what a typed `/recap aloud` or `/recap
// post` guarantees — the written recap is reused, posting asks first — holds
// for a click as well.
describe("Session recap deliveries", () => {
  const recapText = (id: string) => `Recap of ${id}`;
  const card = () => screen.findByTestId("recap-result");
  const speak = async () => within(await card()).getByRole("button", { name: "Read aloud" });
  const post = async () => within(await card()).getByRole("button", { name: "Post to Discord…" });

  /** Has the host write the recap of one session and show it, as `/recap` does. */
  async function writeRecap(h: Harness, sessionId = SESSION_NEW.id) {
    await act(async () => {
      await h.host().run(
        { action: "recap", sessionId, delivery: "me", channelId: "" },
        { pending: () => {}, settle: () => {} },
        "bar",
      );
    });
    expect(await card()).toHaveTextContent(recapText(sessionId));
  }

  it("a typed /recap puts the recap on screen with both deliveries", async () => {
    const h = mount();
    await bar();
    focusLine();
    type("/recap");
    await within(await bar()).findByRole("option", { name: /Write a recap and show it here/ });
    fireEvent.keyDown(line(), { key: "Enter" });

    expect(await card()).toHaveTextContent(recapText(SESSION_NEW.id));
    expect(h.of("generateRecap")).toEqual([{ sessionIds: [SESSION_NEW.id] }]);
    expect(await speak()).toBeInTheDocument();
    expect(await post()).toBeInTheDocument();
    // Writing it delivered nothing.
    expect(h.of("speakRecap")).toEqual([]);
    expect(h.of("postRecap")).toEqual([]);
  });

  it("Read aloud has the Butler read the recap on screen, without writing it again", async () => {
    const h = mount({ live: true });
    await untilLive(h);
    await writeRecap(h);
    expect(h.of("generateRecap")).toHaveLength(1);
    const button = await speak();
    await waitFor(() => expect(button).not.toHaveAttribute("aria-disabled"));

    fireEvent.click(button);
    await waitFor(() => expect(h.of("speakRecap")).toEqual([{ text: recapText(SESSION_NEW.id) }]));
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("The Butler is reading the recap.", expect.anything()));
    expect(h.of("generateRecap")).toHaveLength(1);
    expect(h.of("postRecap")).toEqual([]);
  });

  it("reads the recap of the session on screen, not of the newest one", async () => {
    const h = mount({ live: true });
    await untilLive(h);
    await writeRecap(h, SESSION_OLD.id);
    fireEvent.click(await speak());
    await waitFor(() => expect(h.of("speakRecap")).toEqual([{ text: recapText(SESSION_OLD.id) }]));
    expect(h.of("generateRecap")).toEqual([{ sessionIds: [SESSION_OLD.id] }]);
  });

  it("with no live session Read aloud runs nothing and says why", async () => {
    const h = mount();
    await bar();
    await writeRecap(h);
    const button = await speak();
    expect(button).toHaveAttribute("aria-disabled", "true");
    expect(button).toHaveAccessibleDescription("Needs a live session.");

    fireEvent.click(button);
    expect(screen.getByTestId("recap-speak-reason")).toHaveTextContent("Needs a live session.");
    expect(h.of("speakRecap")).toEqual([]);
    expect(toast.error).not.toHaveBeenCalled();
    // Posting needs no live session.
    expect(await post()).not.toHaveAttribute("aria-disabled");
  });

  it("a reading nobody confirmed is reported once, as unconfirmed, and not tried again", async () => {
    const h = mount({ live: true, fail: { speakRecap: new ConnectError("gone", Code.Unavailable) } });
    await untilLive(h);
    await writeRecap(h);
    fireEvent.click(await speak());
    await waitFor(() =>
      expect(toast.warning).toHaveBeenCalledWith(
        "That is not confirmed yet. It may still take effect.",
        expect.anything(),
      ),
    );
    expect(h.of("speakRecap")).toHaveLength(1);
    expect(toast.success).not.toHaveBeenCalled();
    expect(toast.error).not.toHaveBeenCalled();
  });

  it("Post to Discord asks first: cancelling posts nothing", async () => {
    const h = mount();
    await bar();
    await writeRecap(h);
    fireEvent.click(await post());
    const dialog = await screen.findByRole("dialog", { name: "Post the recap to Discord" });
    await waitFor(() => expect(dialog).toHaveTextContent("Everyone in #general can read it."));
    // The recap is already written: no allowance is spent, and the dialog does not warn of it.
    expect(dialog).not.toHaveTextContent("Uses your AI allowance");
    expect(h.of("postRecap")).toEqual([]);

    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(h.of("postRecap")).toEqual([]);
    expect(toast.success).not.toHaveBeenCalled();
    expect(toast.error).not.toHaveBeenCalled();
  });

  it("Post to Discord posts the recap on screen to the confirmed channel, and says so once", async () => {
    const h = mount({ lastShareChannelId: "t-recaps" });
    await bar();
    await writeRecap(h);
    fireEvent.click(await post());
    const dialog = await screen.findByRole("dialog", { name: "Post the recap to Discord" });
    await waitFor(() => expect(dialog).toHaveTextContent("Everyone in #recaps can read it."));
    fireEvent.click(within(dialog).getByRole("button", { name: "Post recap" }));

    await waitFor(() =>
      expect(h.of("postRecap")).toEqual([{ text: recapText(SESSION_NEW.id), channelId: "t-recaps" }]),
    );
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Recap posted to #recaps.", expect.anything()));
    expect(toast.success).toHaveBeenCalledTimes(1);
    expect(h.of("generateRecap")).toHaveLength(1);
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    // The outcome is the toast; the Action bar reports nothing for a run it did not make.
    expect(await bar()).not.toHaveTextContent("Recap posted");
  });

  it("a post Discord refused is reported with its own sentence", async () => {
    const refusedByDiscord = new ConnectError("SERVER ENGLISH", Code.Unavailable, {
      "Glyphoxa-Error-Reason": "discord_post_failed",
    });
    const h = mount({ fail: { postRecap: refusedByDiscord } });
    await bar();
    await writeRecap(h);
    fireEvent.click(await post());
    const dialog = await screen.findByRole("dialog", { name: "Post the recap to Discord" });
    await waitFor(() => expect(within(dialog).getByRole("button", { name: "Post recap" })).toBeEnabled());
    fireEvent.click(within(dialog).getByRole("button", { name: "Post recap" }));
    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith(
        "Discord did not take the recap. Nothing was posted.",
        expect.anything(),
      ),
    );
    expect(h.of("postRecap")).toHaveLength(1);
  });
});

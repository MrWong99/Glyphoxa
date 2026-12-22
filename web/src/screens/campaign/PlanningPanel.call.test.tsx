import { afterEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { Code, ConnectError } from "@connectrpc/connect";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";

import {
  GuestRight,
  PlanningCallActivity,
  PlanningCallState,
  type PlanningCall,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { AsGuest } from "@/test/guest";
import { CALL_THREAD_REFETCH_MS, PlanningPanel } from "./PlanningPanel";
import { CAMPAIGN_ID, message, mockChat, planningCall, renderPanel, thread, type CallOptions } from "./planningTestKit";
import { resetPlanningStreams } from "./planningStream";
import { ACTIVITY_FRESH_MS, RUNNING_CALL_REFETCH_MS } from "./usePlanningCall";

// The Planning Call in the Planning panel (ADR-0074): the bar between the
// messages and the composer that starts a voice conversation with the Butler
// about the open conversation, shows what the call is doing and ends it — and
// what the panel does differently while a call writes into the conversation.

const MINUTE = 60 * 1000;
const recent = () => thread("t-recent", "Harbour heist prep", new Date(Date.now() - MINUTE));
const older = () => thread("t-older", "Act two loose ends", new Date(Date.now() - 3 * 24 * 60 * MINUTE));

const TAVERN = { id: "111111111111111111", name: "The Tavern" };
const LIBRARY = { id: "222222222222222222", name: "The Library" };

const answered = () => [
  message("m-a", "user", "What did the players learn at the lighthouse?"),
  message("m-b", "assistant", "They learned the keeper is a smuggler."),
];

// A table that can run a call, with two voice channels and "The Tavern" as its
// Default Voice Channel. `call` is what the server holds when the panel mounts.
function table(call?: PlanningCall, over: Partial<CallOptions> = {}, messages = answered()) {
  return mockChat({
    threads: [recent(), older()],
    messages: { "t-recent": messages },
    planningCall: { available: true, channels: [TAVERN, LIBRARY], defaultChannelId: TAVERN.id, call, ...over },
  });
}

const startButton = () => screen.findByRole("button", { name: "Talk to the Butler" });
const endButton = () => screen.findByRole("button", { name: "End call" });
const composer = () => screen.getByRole("textbox", { name: "Message to the Butler" }) as HTMLTextAreaElement;
const sendButton = () => screen.getByRole("button", { name: "Send" });
// The sentence that says a call is live, in the bar's status region. It is in
// the page for as long as the call is live; while the Butler is thinking or
// answering it is there for a screen reader only.
const liveSentence = () => screen.getByText("In a call in The Tavern");

// A refusal as the server marks it: the reason rides the error's metadata.
function refusal(code: Code, reason: string, text: string) {
  return new ConnectError(text, code, new Headers({ "Glyphoxa-Error-Reason": reason }));
}

// For a test that counts reads against the clock: under vi.useFakeTimers()
// without shouldAdvanceTime, time passes only when the test moves it. This
// lets what is due about now happen (a read's answer, its render) until
// `check` holds. A round moves the clock by one millisecond, because a
// zero-delay timer set from inside a timer is due one millisecond later; the
// whole wait is SETTLE_MS at most, however long the machine takes over it.
const SETTLE_MS = 50;
async function settled(check: () => void) {
  for (let ms = 0; ms < SETTLE_MS; ms++) {
    try {
      check();
      return;
    } catch {
      await act(() => vi.advanceTimersByTimeAsync(1));
    }
  }
  check();
}

afterEach(() => {
  vi.useRealTimers();
  resetPlanningStreams();
  sessionStorage.clear();
});

describe("PlanningPanel call bar: who sees it", () => {
  it("is not there where the deployment cannot run a call", async () => {
    const chat = mockChat({ threads: [recent()], messages: { "t-recent": answered() } });
    renderPanel(chat);
    expect(await screen.findByText("They learned the keeper is a smuggler.")).toBeInTheDocument();
    await waitFor(() => expect(chat.calls.getCall).toBeGreaterThan(0));
    expect(screen.queryByRole("button", { name: "Talk to the Butler" })).not.toBeInTheDocument();
  });

  // The call is the Game Master's (ADR-0065): a guest's panel neither shows the
  // bar nor asks the server about a call it would be refused.
  it("is not there for a Campaign Guest, who does not even read the call", async () => {
    const chat = table(planningCall());
    render(
      <Providers transport={chat.transport} queryClient={makeQueryClient()}>
        <AsGuest rights={[GuestRight.PLANNING_USE]}>
          <PlanningPanel campaignId={CAMPAIGN_ID} />
        </AsGuest>
      </Providers>,
    );
    expect(await screen.findByText("They learned the keeper is a smuggler.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Talk to the Butler" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "End call" })).not.toBeInTheDocument();
    expect(chat.calls.getCall).toBe(0);
    // And the composer is not held by a call the guest cannot see.
    fireEvent.change(composer(), { target: { value: "Who runs the docks?" } });
    expect(sendButton()).toBeEnabled();
  });
});

describe("PlanningPanel call bar: starting a call", () => {
  it("asks for the voice channel and who is heard, then starts the call on the open conversation", async () => {
    const chat = table();
    renderPanel(chat);
    fireEvent.click(await startButton());

    const dialog = await screen.findByRole("dialog", { name: "Start a voice call" });
    fireEvent.click(within(dialog).getByRole("radio", { name: /Discord voice channel/i }));
    // The Tenant's Default Voice Channel is preselected, as on the Session screen.
    const channel = await within(dialog).findByRole("combobox", { name: "Voice channel" });
    expect(channel).toHaveTextContent("The Tavern");
    // Only the GM is heard unless the GM says otherwise, and the switch says
    // what "everyone" means, and when the Butler still prepares a scene then.
    const everyone = within(dialog).getByRole("switch", { name: "Let everyone in the channel talk to the Butler" });
    expect(everyone).not.toBeChecked();
    expect(everyone).toHaveAccessibleDescription(/only you are heard/i);
    expect(everyone).toHaveAccessibleDescription(/GM-only entries included/);
    expect(everyone).toHaveAccessibleDescription(
      /While the call is open to everyone, the Butler prepares a scene only when you alone asked for it\./,
    );

    fireEvent.keyDown(channel, { key: "Enter" });
    fireEvent.click(await screen.findByRole("option", { name: "The Library" }));
    fireEvent.click(everyone);
    fireEvent.click(within(dialog).getByRole("button", { name: "Start call" }));

    await waitFor(() => expect(chat.callStarts).toHaveLength(1));
    expect(chat.callStarts[0]).toMatchObject({
      campaignId: CAMPAIGN_ID,
      threadId: "t-recent",
      voiceChannelId: LIBRARY.id,
      openToAll: true,
    });
    // No conversation had to be made for it.
    expect(chat.calls.create).toBe(0);
    // The dialog is gone and the bar says what the call is doing.
    expect(await screen.findByText("Joining The Library…")).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    // The button that opened the dialog is gone with the idle bar: focus moves
    // on to End call, not to <body>.
    await waitFor(() => expect(screen.getByRole("button", { name: "End call" })).toHaveFocus());
  });

  it("says the same about scenes in German", async () => {
    localStorage.setItem("gx-lang", "de");
    try {
      renderPanel(table());
      fireEvent.click(await screen.findByRole("button", { name: "Mit dem Butler sprechen" }));
      const dialog = await screen.findByRole("dialog", { name: "Sprachanruf starten" });
      fireEvent.click(within(dialog).getByRole("radio", { name: /Discord-Sprachkanal/i }));
      expect(
        within(dialog).getByRole("switch", { name: "Alle im Kanal dürfen mit dem Butler sprechen" }),
      ).toHaveAccessibleDescription(
        /Solange der Anruf für alle offen ist, bereitet der Butler eine Szene nur vor, wenn du allein darum gebeten hast\./,
      );
    } finally {
      localStorage.removeItem("gx-lang");
    }
  });

  it("starts with only the GM heard when the switch is left alone", async () => {
    const chat = table();
    renderPanel(chat);
    fireEvent.click(await startButton());
    const dialog = await screen.findByRole("dialog", { name: "Start a voice call" });
    fireEvent.click(within(dialog).getByRole("radio", { name: /Discord voice channel/i }));
    await within(dialog).findByRole("combobox", { name: "Voice channel" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Start call" }));

    await waitFor(() => expect(chat.callStarts).toHaveLength(1));
    expect(chat.callStarts[0]).toMatchObject({ voiceChannelId: TAVERN.id, openToAll: false });
  });

  it("waits for a channel pick when neither a default nor a remembered channel is known", async () => {
    const chat = table(undefined, { defaultChannelId: "" });
    renderPanel(chat);
    fireEvent.click(await startButton());
    const dialog = await screen.findByRole("dialog", { name: "Start a voice call" });
    fireEvent.click(within(dialog).getByRole("radio", { name: /Discord voice channel/i }));
    const channel = await within(dialog).findByRole("combobox", { name: "Voice channel" });
    // Joining whichever channel Discord lists first would put the Bot in the
    // wrong room: Start is held until the GM has picked.
    expect(within(dialog).getByRole("button", { name: "Start call" })).toBeDisabled();

    fireEvent.keyDown(channel, { key: "Enter" });
    fireEvent.click(await screen.findByRole("option", { name: "The Tavern" }));
    expect(within(dialog).getByRole("button", { name: "Start call" })).toBeEnabled();
  });

  // "New conversation" writes nothing until something is said in it. A call
  // needs a conversation to answer, so it makes one the way a first message does.
  it("creates the conversation first when none is open, and keeps what was typed", async () => {
    const chat = mockChat({
      threads: [],
      planningCall: { available: true, channels: [TAVERN], defaultChannelId: TAVERN.id },
    });
    renderPanel(chat);
    const start = await startButton();
    fireEvent.change(composer(), { target: { value: "Ask about the harbour master" } });
    fireEvent.click(start);
    const dialog = await screen.findByRole("dialog", { name: "Start a voice call" });
    fireEvent.click(within(dialog).getByRole("radio", { name: /Discord voice channel/i }));
    await within(dialog).findByRole("combobox", { name: "Voice channel" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Start call" }));

    await waitFor(() => expect(chat.callStarts).toHaveLength(1));
    expect(chat.calls.create).toBe(1);
    expect(chat.callStarts[0]).toMatchObject({ campaignId: CAMPAIGN_ID, threadId: "t-new-1", voiceChannelId: TAVERN.id });
    // The new conversation is the open one, so the call is shown as running here.
    expect(await screen.findByText("Joining The Tavern…")).toBeInTheDocument();
    expect(composer().value).toBe("Ask about the harbour master");
    // Nothing was sent as a typed message.
    expect(chat.exchanges).toHaveLength(0);
  });

  it("holds the button, and says why, while a Voice Session is live", async () => {
    const chat = table(undefined, { sessionLiveIn: CAMPAIGN_ID });
    renderPanel(chat);
    const button = await startButton();
    await waitFor(() => expect(button).toBeDisabled());
    expect(button).toHaveAccessibleDescription("A Voice Session is live. End it before starting a call.");
    expect(screen.getByText("A Voice Session is live. End it before starting a call.")).toBeInTheDocument();
  });

  it.each([
    [
      "session_active",
      refusal(Code.AlreadyExists, "session_active", "session: a voice session is already running"),
      "Couldn't start the call: A Voice Session is already running.",
    ],
    [
      "planning_call_active",
      refusal(Code.AlreadyExists, "planning_call_active", "session: a planning call is already running"),
      "Couldn't start the call: A planning call with the Butler is running. End it under Planning first.",
    ],
    [
      "allowance_exhausted",
      refusal(Code.ResourceExhausted, "allowance_exhausted", "billing: allowance exhausted"),
      "Couldn't start the call: This month's included usage is used up. AI generation is paused until it resets at the start of next month.",
    ],
    [
      "thread_guest_owned",
      refusal(Code.FailedPrecondition, "thread_guest_owned", "thread was created by a campaign guest"),
      "Couldn't start the call: This conversation belongs to a guest. Start the call from one of your own.",
    ],
  ])("says a start refused with %s in the GM's language, in the dialog", async (_reason, startRefuse, sentence) => {
    const chat = table(undefined, { startRefuse });
    renderPanel(chat);
    fireEvent.click(await startButton());
    const dialog = await screen.findByRole("dialog", { name: "Start a voice call" });
    fireEvent.click(within(dialog).getByRole("radio", { name: /Discord voice channel/i }));
    await within(dialog).findByRole("combobox", { name: "Voice channel" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Start call" }));

    const alert = await within(dialog).findByRole("alert");
    expect(alert).toHaveTextContent(sentence);
    // The dialog stays for another try; nothing is shown as running.
    expect(within(dialog).getByRole("button", { name: "Start call" })).toBeEnabled();
    expect(screen.queryByRole("button", { name: "End call" })).not.toBeInTheDocument();
  });

  it("shows a refusal the server did not classify as the server wrote it", async () => {
    const chat = table(undefined, {
      startRefuse: new ConnectError("that voice channel is not in your linked Discord server", Code.InvalidArgument),
    });
    renderPanel(chat);
    fireEvent.click(await startButton());
    const dialog = await screen.findByRole("dialog", { name: "Start a voice call" });
    fireEvent.click(within(dialog).getByRole("radio", { name: /Discord voice channel/i }));
    await within(dialog).findByRole("combobox", { name: "Voice channel" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Start call" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent(
      "Couldn't start the call: that voice channel is not in your linked Discord server",
    );
  });
});

describe("PlanningPanel call bar: a call on the open conversation", () => {
  it.each([
    ["joining", PlanningCallState.CONNECTING, false, "Joining The Tavern…"],
    ["waiting for the GM", PlanningCallState.WAITING, false, "Waiting for you in The Tavern"],
    ["waiting for anyone", PlanningCallState.WAITING, true, "Waiting for someone in The Tavern"],
    ["live", PlanningCallState.LIVE, false, "In a call in The Tavern"],
  ])("says what a %s call is doing, and where", async (_name, state, openToAll, sentence) => {
    renderPanel(table(planningCall({ state, openToAll, voiceChannelId: TAVERN.id })));
    const status = await screen.findByText(sentence);
    expect(status).toHaveAttribute("role", "status");
    expect(screen.getByText("Voice call")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "End call" })).toBeInTheDocument();
    // One voice presence per Tenant: no second call can be started.
    expect(screen.queryByRole("button", { name: "Talk to the Butler" })).not.toBeInTheDocument();
    if (openToAll) expect(screen.getByText("Everyone in the channel can talk to the Butler.")).toBeInTheDocument();
    else expect(screen.queryByText("Everyone in the channel can talk to the Butler.")).not.toBeInTheDocument();
  });

  it("still reads as a sentence when the channel is not in the list", async () => {
    renderPanel(table(planningCall({ voiceChannelId: "999999999999999999" })));
    expect(await screen.findByText("In a call in the voice channel")).toBeInTheDocument();
  });

  // Silence in the channel while the answer is worked out: the bar says the
  // Butler has heard the question. The server reports it.
  it("says the Butler is thinking while the server reports it", async () => {
    renderPanel(table(planningCall({ voiceChannelId: TAVERN.id, activity: PlanningCallActivity.THINKING })));
    const label = await screen.findByText("The Butler is thinking…");
    // The label takes the sentence's place on screen; the sentence stays for
    // a screen reader, in the status region it has been in all along.
    expect(liveSentence()).toHaveClass("gx-visually-hidden");
    expect(label).not.toHaveClass("gx-visually-hidden");
    // It flips with every exchange: a screen reader is not made to read it.
    expect(label).not.toHaveAttribute("role");
    expect(label.closest('[role="status"], [aria-live]')).toBeNull();
  });

  // The Butler is audible in Discord: a screen reader announcing the line
  // would talk over the answer.
  it("says the Butler is answering, without announcing it", async () => {
    renderPanel(table(planningCall({ voiceChannelId: TAVERN.id, activity: PlanningCallActivity.ANSWERING })));
    const label = await screen.findByText("The Butler is answering…");
    expect(liveSentence()).toHaveClass("gx-visually-hidden");
    expect(screen.queryByText("The Butler is thinking…")).not.toBeInTheDocument();
    expect(label).not.toHaveAttribute("role");
    expect(label.closest('[role="status"], [aria-live]')).toBeNull();
  });

  it.each([
    ["idle", PlanningCallActivity.IDLE],
    ["no activity (an older server)", PlanningCallActivity.UNSPECIFIED],
    ["an activity it does not know", 99 as PlanningCallActivity],
  ])("shows neither label for %s", async (_name, activity) => {
    renderPanel(table(planningCall({ voiceChannelId: TAVERN.id, activity })));
    const status = await screen.findByText("In a call in The Tavern");
    expect(status).toHaveAttribute("role", "status");
    expect(status).not.toHaveClass("gx-visually-hidden");
    expect(screen.queryByText("The Butler is thinking…")).not.toBeInTheDocument();
    expect(screen.queryByText("The Butler is answering…")).not.toBeInTheDocument();
  });

  // An exchange that failed or was cut leaves the question as the last row
  // for good. The label follows the server, never the rows.
  it("does not read 'thinking' out of a conversation that ends on a question", async () => {
    const asked = [...answered(), message("m-c", "user", "And who was involved?", new Date())];
    renderPanel(table(planningCall({ voiceChannelId: TAVERN.id }), {}, asked));
    expect(await screen.findByText("And who was involved?")).toBeInTheDocument();
    expect(await screen.findByText("In a call in The Tavern")).toBeInTheDocument();
    expect(screen.queryByText("The Butler is thinking…")).not.toBeInTheDocument();
  });

  it.each([
    ["joining", PlanningCallState.CONNECTING, "Joining The Tavern…"],
    ["waiting", PlanningCallState.WAITING, "Waiting for you in The Tavern"],
  ])("shows neither label on a %s call, whatever activity it carries", async (_name, state, sentence) => {
    renderPanel(table(planningCall({ state, voiceChannelId: TAVERN.id, activity: PlanningCallActivity.THINKING })));
    expect(await screen.findByText(sentence)).toHaveAttribute("role", "status");
    expect(screen.queryByText("The Butler is thinking…")).not.toBeInTheDocument();
  });

  // A screen reader announces a change inside a status region that is already
  // there; one that arrives together with its text is left to the browser.
  // The Butler's greeting makes a call live and answering in one status read,
  // and every exchange after it flips the label twice.
  it("keeps one status region whose text changes with the call's state only", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const waiting = planningCall({ state: PlanningCallState.WAITING, voiceChannelId: TAVERN.id });
    const chat = table(waiting);
    renderPanel(chat);
    const status = await screen.findByText("Waiting for you in The Tavern");
    expect(status).toHaveAttribute("role", "status");
    expect(status).not.toHaveClass("gx-visually-hidden");
    const said: string[] = [];
    const listener = new MutationObserver(() => said.push(status.textContent ?? ""));
    listener.observe(status, { childList: true, characterData: true, subtree: true });

    const live = { ...waiting, state: PlanningCallState.LIVE };
    chat.setCall(planningCall({ ...live, activity: PlanningCallActivity.ANSWERING }));
    await act(() => vi.advanceTimersByTimeAsync(RUNNING_CALL_REFETCH_MS + 50));
    const label = await screen.findByText("The Butler is answering…");
    // The live sentence is in the region that was there before the call went live.
    expect(liveSentence()).toBe(status);
    expect(status).toHaveAttribute("role", "status");
    expect(status).toHaveClass("gx-visually-hidden");
    expect(label.closest('[role="status"], [aria-live]')).toBeNull();

    chat.setCall(planningCall({ ...live, activity: PlanningCallActivity.IDLE }));
    await act(() => vi.advanceTimersByTimeAsync(RUNNING_CALL_REFETCH_MS + 50));
    await waitFor(() => expect(screen.queryByText("The Butler is answering…")).not.toBeInTheDocument());
    expect(liveSentence()).toBe(status);
    expect(status).toHaveAttribute("role", "status");
    expect(status).not.toHaveClass("gx-visually-hidden");

    // One thing was said in the region: the call went live. The exchange that
    // ended changed nothing in it.
    listener.disconnect();
    expect(said).toEqual(["In a call in The Tavern"]);
  });

  it("follows the activity from one status read to the next", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const running = planningCall({ voiceChannelId: TAVERN.id });
    const chat = table(running);
    renderPanel(chat);
    await screen.findByText("In a call in The Tavern");

    chat.setCall(planningCall({ ...running, activity: PlanningCallActivity.THINKING }));
    await act(() => vi.advanceTimersByTimeAsync(RUNNING_CALL_REFETCH_MS + 50));
    expect(await screen.findByText("The Butler is thinking…")).toBeInTheDocument();

    chat.setCall(planningCall({ ...running, activity: PlanningCallActivity.ANSWERING }));
    await act(() => vi.advanceTimersByTimeAsync(RUNNING_CALL_REFETCH_MS + 50));
    expect(await screen.findByText("The Butler is answering…")).toBeInTheDocument();

    chat.setCall(running);
    await act(() => vi.advanceTimersByTimeAsync(RUNNING_CALL_REFETCH_MS + 50));
    await waitFor(() => expect(liveSentence()).not.toHaveClass("gx-visually-hidden"));
    expect(screen.queryByText("The Butler is answering…")).not.toBeInTheDocument();
  });

  // A failed read keeps the last answer so the bar does not flicker away. What
  // the Butler was doing then says nothing about now.
  it("drops the label while the status reads fail, and keeps the bar", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const chat = table(planningCall({ voiceChannelId: TAVERN.id, activity: PlanningCallActivity.THINKING }));
    renderPanel(chat);
    await screen.findByText("The Butler is thinking…");

    chat.failCallReads(new ConnectError("server restarting", Code.Unavailable));
    await act(() => vi.advanceTimersByTimeAsync(RUNNING_CALL_REFETCH_MS + 50));
    await waitFor(() => expect(liveSentence()).not.toHaveClass("gx-visually-hidden"));
    expect(screen.queryByText("The Butler is thinking…")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "End call" })).toBeInTheDocument();

    // The server answers again: the label is back with its answer.
    chat.failCallReads(null);
    await act(() => vi.advanceTimersByTimeAsync(RUNNING_CALL_REFETCH_MS + 50));
    expect(await screen.findByText("The Butler is thinking…")).toBeInTheDocument();
  });

  // A read that neither answers nor fails (a dead connection, a browser gone
  // offline) leaves the last answer on screen with no error to go by.
  it("drops the label once the status is too old to describe the moment", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const chat = table(planningCall({ voiceChannelId: TAVERN.id, activity: PlanningCallActivity.ANSWERING }));
    renderPanel(chat);
    await screen.findByText("The Butler is answering…");

    const answerAgain = chat.holdCallReads();
    await act(() => vi.advanceTimersByTimeAsync(ACTIVITY_FRESH_MS + 500));
    await waitFor(() => expect(liveSentence()).not.toHaveClass("gx-visually-hidden"));
    expect(screen.queryByText("The Butler is answering…")).not.toBeInTheDocument();

    answerAgain();
    expect(await screen.findByText("The Butler is answering…")).toBeInTheDocument();
  });

  // A typed exchange is lined up against the saved rows by position; spoken
  // turns landing in between would misplace it.
  it("holds Send, and says why, while the call runs here", async () => {
    const chat = table(planningCall({ voiceChannelId: TAVERN.id }));
    renderPanel(chat);
    await screen.findByText("In a call in The Tavern");
    // The composer itself stays editable: the draft is the GM's.
    fireEvent.change(composer(), { target: { value: "Who runs the docks?" } });
    expect(composer().value).toBe("Who runs the docks?");
    expect(sendButton()).toBeDisabled();
    expect(sendButton()).toHaveAccessibleDescription("Sending is paused while the call runs in this conversation.");
    fireEvent.keyDown(composer(), { key: "Enter" });
    expect(chat.exchanges).toHaveLength(0);

    // Another conversation is not the call's: typing works there.
    fireEvent.click(screen.getByText("Act two loose ends"));
    await screen.findByText("A voice call is running in another conversation.");
    fireEvent.change(composer(), { target: { value: "Who runs the docks?" } });
    expect(sendButton()).toBeEnabled();
    expect(sendButton()).not.toHaveAccessibleDescription();
  });

  it("ends the call, says it ended, and offers the next one", async () => {
    const chat = table(planningCall({ voiceChannelId: TAVERN.id }));
    const view = renderPanel(chat);
    fireEvent.click(await endButton());

    await waitFor(() => expect(chat.callStops).toHaveLength(1));
    expect(chat.callStops[0]).toMatchObject({ campaignId: CAMPAIGN_ID });
    // An end the GM asked for is a status, not an alert.
    const ended = await screen.findByText("Call ended.");
    expect(ended.closest('[role="status"]')).not.toBeNull();
    expect(await startButton()).toBeEnabled();
    // Typing is back.
    fireEvent.change(composer(), { target: { value: "Who runs the docks?" } });
    expect(sendButton()).toBeEnabled();

    // The line goes when dismissed, and stays gone across a visit elsewhere.
    fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));
    expect(screen.queryByText("Call ended.")).not.toBeInTheDocument();
    view.remount();
    expect(await startButton()).toBeInTheDocument();
    expect(screen.queryByText("Call ended.")).not.toBeInTheDocument();
  });

  it("re-reads the conversation while the call runs, so what is said appears", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const chat = table(planningCall({ voiceChannelId: TAVERN.id }));
    renderPanel(chat);
    await screen.findByText("In a call in The Tavern");
    const listsBefore = chat.calls.list;

    // The GM asks out loud; the server writes the question into the conversation.
    chat.speak("t-recent", "user", "And who was involved?");
    await act(() => vi.advanceTimersByTimeAsync(CALL_THREAD_REFETCH_MS + 50));
    expect(await screen.findByText("And who was involved?")).toBeInTheDocument();
    // A new row re-reads the rail too: the first thing said titles a new
    // conversation, and any row moves it to the top.
    await waitFor(() => expect(chat.calls.list).toBeGreaterThan(listsBefore));

    chat.speak("t-recent", "assistant", "The harbour master and two of his clerks.");
    await act(() => vi.advanceTimersByTimeAsync(CALL_THREAD_REFETCH_MS + 50));
    expect(await screen.findByText("The harbour master and two of his clerks.")).toBeInTheDocument();
  });

  // The answer's row is stored by the time the Butler has finished speaking:
  // the end of an exchange reads it without waiting for the next tick.
  it("re-reads the conversation at once when the Butler is done answering", async () => {
    vi.useFakeTimers();
    const running = planningCall({ voiceChannelId: TAVERN.id, activity: PlanningCallActivity.ANSWERING });
    const chat = table(running);
    renderPanel(chat);
    await settled(() => {
      expect(screen.getByText("The Butler is answering…")).toBeInTheDocument();
      expect(screen.getByText("They learned the keeper is a smuggler.")).toBeInTheDocument();
    });
    const readsBefore = chat.calls.get;

    chat.speak("t-recent", "assistant", "The harbour master and two of his clerks.");
    chat.setCall(planningCall({ ...running, activity: PlanningCallActivity.IDLE }));
    // The clock goes as far as the next status read and stops short of the
    // conversation's own tick, so a read of the conversation in that time is
    // the status's doing.
    expect(RUNNING_CALL_REFETCH_MS + 2 * SETTLE_MS).toBeLessThan(CALL_THREAD_REFETCH_MS);
    await act(() => vi.advanceTimersByTimeAsync(RUNNING_CALL_REFETCH_MS));
    await settled(() =>
      expect(screen.getByText("The harbour master and two of his clerks.")).toBeInTheDocument(),
    );
    expect(chat.calls.get).toBe(readsBefore + 1);
  });

  it("does not re-read the conversation when 'thinking' turns into 'answering'", async () => {
    vi.useFakeTimers();
    const running = planningCall({ voiceChannelId: TAVERN.id, activity: PlanningCallActivity.THINKING });
    const chat = table(running);
    renderPanel(chat);
    await settled(() => {
      expect(screen.getByText("The Butler is thinking…")).toBeInTheDocument();
      expect(screen.getByText("They learned the keeper is a smuggler.")).toBeInTheDocument();
    });
    const readsBefore = chat.calls.get;

    chat.setCall(planningCall({ ...running, activity: PlanningCallActivity.ANSWERING }));
    // The same stretch of time: one status read, and not yet the
    // conversation's own tick. This test moves the clock through three settle
    // stretches: the two settled() waits and the fixed one at the end.
    expect(RUNNING_CALL_REFETCH_MS + 3 * SETTLE_MS).toBeLessThan(CALL_THREAD_REFETCH_MS);
    await act(() => vi.advanceTimersByTimeAsync(RUNNING_CALL_REFETCH_MS));
    await settled(() => expect(screen.getByText("The Butler is answering…")).toBeInTheDocument());
    // A read the new label had set off would have gone out by now.
    await act(() => vi.advanceTimersByTimeAsync(SETTLE_MS));
    expect(chat.calls.get).toBe(readsBefore);
  });

  // The mark is set by the first thing an open call writes, while the panel
  // is looking at the conversation.
  it("shows the open-call mark as soon as the call has written to the conversation", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const chat = table(planningCall({ voiceChannelId: TAVERN.id, openToAll: true }));
    renderPanel(chat);
    await screen.findByText("In a call in The Tavern");
    expect(screen.queryByText("From an open call")).not.toBeInTheDocument();
    expect(screen.queryByText(/holds speech from a voice call that was open to everyone/)).not.toBeInTheDocument();

    chat.threads.find((th) => th.id === "t-recent")!.openCallSpeech = true;
    chat.speak("t-recent", "user", "And who was involved?");
    await act(() => vi.advanceTimersByTimeAsync(CALL_THREAD_REFETCH_MS + 50));
    expect(await screen.findByText(/holds speech from a voice call that was open to everyone/)).toBeInTheDocument();
    // The new row re-reads the rail, which carries the mark too.
    expect(await screen.findByText("From an open call")).toBeInTheDocument();
  });

  it("does not poll the conversation when no call runs on it", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const chat = table();
    renderPanel(chat);
    await startButton();
    await screen.findByText("They learned the keeper is a smuggler.");
    const readsBefore = chat.calls.get;
    await act(() => vi.advanceTimersByTimeAsync(3 * CALL_THREAD_REFETCH_MS));
    expect(chat.calls.get).toBe(readsBefore);
  });

  it("notices a call that ended by itself, says why, and reads the last rows once more", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const running = planningCall({ voiceChannelId: TAVERN.id });
    const chat = table(running);
    renderPanel(chat);
    await screen.findByText("In a call in The Tavern");

    // The answer lands and the call idles out between two reads.
    chat.speak("t-recent", "assistant", "That is everything on the lighthouse.");
    chat.setCall(
      planningCall({
        ...running,
        state: PlanningCallState.ENDED,
        endedAt: timestampFromDate(new Date()),
        endReason: "idle_no_audio: the Planning Call processed no audio for the idle close window",
      }),
    );
    await act(() => vi.advanceTimersByTimeAsync(RUNNING_CALL_REFETCH_MS + 50));

    const ended = await screen.findByText("Call ended: nobody spoke for a while.");
    // An end nobody asked for is a warning to the eye, announced at the next
    // pause: the panel remounts on every return to this view, and an alert
    // would interrupt with the same sentence each time until dismissed.
    expect(ended.closest('[role="status"]')).not.toBeNull();
    expect(ended.closest('[role="alert"]')).toBeNull();
    expect(ended.closest(".gx-alert--warning")).not.toBeNull();
    expect(await screen.findByText("That is everything on the lighthouse.")).toBeInTheDocument();
    expect(await startButton()).toBeEnabled();
  });
});

describe("PlanningPanel call bar: a call somewhere else", () => {
  it("says a call runs in another conversation and lets the GM end it", async () => {
    const chat = table(planningCall({ threadId: "t-older" }));
    renderPanel(chat);
    expect(await screen.findByText("A voice call is running in another conversation.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Talk to the Butler" })).not.toBeInTheDocument();
    // This conversation is not the call's: its composer works.
    fireEvent.change(composer(), { target: { value: "Who runs the docks?" } });
    expect(sendButton()).toBeEnabled();

    fireEvent.click(await endButton());
    await waitFor(() => expect(chat.callStops).toHaveLength(1));
    // It ended on another conversation: no line here, just the way to start one.
    expect(await startButton()).toBeInTheDocument();
    expect(screen.queryByText("Call ended.")).not.toBeInTheDocument();
  });

  it("says a call runs in another campaign when it was started from one", async () => {
    renderPanel(table(planningCall({ campaignId: "c-other", threadId: "t-far" })));
    expect(await screen.findByText("A voice call is running in another campaign.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "End call" })).toBeInTheDocument();
  });
});

describe("PlanningPanel call bar: a call that has ended", () => {
  const ended = (over: Parameters<typeof planningCall>[0] = {}) =>
    planningCall({
      state: PlanningCallState.ENDED,
      endedAt: timestampFromDate(new Date(Date.now() - MINUTE)),
      endReason: "stopped",
      ...over,
    });

  it("maps the end reason to a sentence", async () => {
    renderPanel(table(ended({ endReason: "spend_cap_hard: estimated spend crossed the hard cap" })));
    expect(await screen.findByText("Call ended: the estimated spend reached your spending limit.")).toBeInTheDocument();
    expect(screen.queryByText(/estimated spend crossed/)).not.toBeInTheDocument();
  });

  // A code from a newer server: shown as a failure with what the server wrote.
  it("shows an end reason it does not know as a failure with the raw reason", async () => {
    renderPanel(table(ended({ endReason: "gateway_meltdown: shard 3 went away" })));
    expect(
      await screen.findByText("Call ended with an error: gateway_meltdown: shard 3 went away"),
    ).toBeInTheDocument();
  });

  it("says nothing about a call that ended on another conversation", async () => {
    renderPanel(table(ended({ threadId: "t-older" })));
    expect(await startButton()).toBeInTheDocument();
    expect(screen.queryByText("Call ended.")).not.toBeInTheDocument();
  });

  it("says nothing about a call that ended more than ten minutes ago", async () => {
    renderPanel(table(ended({ endedAt: timestampFromDate(new Date(Date.now() - 11 * MINUTE)) })));
    expect(await startButton()).toBeInTheDocument();
    expect(screen.queryByText("Call ended.")).not.toBeInTheDocument();
  });

  it("reads in German too", async () => {
    localStorage.setItem("gx-lang", "de");
    try {
      renderPanel(table(ended({ endReason: "idle_no_audio: nothing was said" })));
      expect(await screen.findByText("Anruf beendet: Eine Weile hat niemand gesprochen.")).toBeInTheDocument();
      expect(await screen.findByRole("button", { name: "Mit dem Butler sprechen" })).toBeInTheDocument();
    } finally {
      localStorage.removeItem("gx-lang");
    }
  });
});

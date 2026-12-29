import { afterEach, describe, it, expect, vi } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";

import { GuestRight, UserSchema } from "@gen/glyphoxa/management/v1/management_pb";
import type { CurrentUser } from "@/app/currentUser";
import { Providers } from "@/app/Providers";
import { MemoryScreenNav, type ScreenLocation } from "@/app/screenNav";
import { ENTRY_SCOPE, type ShellScope } from "@/app/shellPaths";
import { makeQueryClient } from "@/lib/queryClient";
import { GUEST_CAMPAIGN_ID, guestUser } from "@/test/guest";
import { AssistantBar, isAssistantChord, quickPrompts } from "./AssistantBar";
import { resetUiRequests } from "./assistantEvents";
import { resetAssistant } from "./assistantStore";
import type { AssistantRequest, AssistantStreamEvent, AssistantTransport, UIDirective } from "./assistantTypes";
import { GuideSpotlight, dismissSpotlight } from "./GuideSpotlight";
import { capabilitiesFor } from "@/app/capabilities";
import * as audioMod from "@/lib/audio";
import { setAudioRecorderFactory, type RecordedAudio } from "@/lib/audioRecorder";
import { stopReadAloud } from "@/lib/readAloud";
import { setVoiceApiClient } from "@/lib/voiceApi";

// The App Assistant bar (ADR-0080): collapsed / expanded / minimized, the
// conversation, and what the assistant asks the app to do.

afterEach(() => {
  act(() => {
    resetAssistant();
    dismissSpotlight();
    stopReadAloud();
  });
  setAudioRecorderFactory(null);
  setVoiceApiClient(null);
  vi.restoreAllMocks();
  resetUiRequests();
  sessionStorage.clear();
  document.querySelectorAll("[data-test-target]").forEach((el) => el.remove());
});

function gmUser(over: Partial<CurrentUser> = {}): CurrentUser {
  return {
    ...create(UserSchema, { id: "u-mira", name: "Mira", role: "", avatar: "" }),
    isPlatformAdmin: false,
    hasOwnTenant: true,
    guestWorkspaces: [],
    tenantId: "t-mira",
    ...over,
  };
}

/**
 * A scripted AssistantTransport. Without `hold` it plays `events` and ends;
 * with it, the test pushes frames itself (push / end / fail).
 */
function scripted(events: AssistantStreamEvent[] = [], opts: { error?: unknown; hold?: boolean } = {}) {
  const requests: AssistantRequest[] = [];
  const signals: AbortSignal[] = [];
  const queue: ({ ev: AssistantStreamEvent } | { end: true } | { err: unknown })[] = events.map((ev) => ({ ev }));
  if (!opts.hold) queue.push(opts.error !== undefined ? { err: opts.error } : { end: true });
  let wake: (() => void) | null = null;
  const put = (item: (typeof queue)[number]) => {
    queue.push(item);
    wake?.();
    wake = null;
  };
  const transport: AssistantTransport = async function* (request, signal) {
    requests.push(request);
    signals.push(signal);
    for (;;) {
      while (queue.length === 0) await new Promise<void>((r) => (wake = r));
      const item = queue.shift()!;
      if ("end" in item) return;
      if ("err" in item) throw item.err;
      yield item.ev;
    }
  };
  return {
    transport,
    requests,
    signals,
    push: (...evs: AssistantStreamEvent[]) => evs.forEach((ev) => put({ ev })),
    end: () => put({ end: true }),
  };
}

const done = (fullText: string): AssistantStreamEvent => ({ type: "done", fullText });

function directive(over: Partial<UIDirective>): AssistantStreamEvent {
  return {
    type: "uiDirective",
    directive: { kind: "", screen: "", view: "", campaignId: "", targetId: "", title: "", description: "", uiAction: "", ...over },
  };
}

function renderBar(
  opts: {
    user?: CurrentUser;
    screen?: string;
    view?: string;
    transport?: AssistantTransport;
    scope?: ShellScope;
  } = {},
) {
  const user = opts.user ?? gmUser();
  const campaignId = user.guest ? GUEST_CAMPAIGN_ID : "c1";
  const scope = opts.scope ?? { kind: "campaign", campaignId };
  const screenName = opts.screen ?? "campaign";
  const view = opts.view ?? (screenName === "campaign" ? "overview" : undefined);
  const navigations: ScreenLocation[] = [];
  const onNavigate = vi.fn((loc: ScreenLocation) => navigations.push(loc));
  const props = {
    onOpenPalette: vi.fn(),
    onOpenAppearance: vi.fn(),
    onNewCampaign: vi.fn(),
    onModeChange: vi.fn(),
  };
  const transport = opts.transport ?? scripted([done("ok")]).transport;
  render(
    <Providers transport={createRouterTransport(() => {})} queryClient={makeQueryClient()}>
      <MemoryScreenNav initial={{ campaignId, screen: screenName as ScreenLocation["screen"], view: view as ScreenLocation["view"] }} onNavigate={onNavigate}>
        <AssistantBar
          user={user}
          scope={scope}
          screen={screenName}
          view={view}
          campaignName="The Sunless Citadel"
          transport={transport}
          {...props}
        />
        <GuideSpotlight />
      </MemoryScreenNav>
    </Providers>,
  );
  return { ...props, onNavigate, navigations };
}

const input = () => screen.getByRole("textbox", { name: "Ask the Glyphoxa Assistant" });
const sheetOpen = () => screen.queryByRole("heading", { name: "Glyphoxa Assistant" }) !== null;
const region = () => screen.getByRole("region", { name: "Glyphoxa Assistant" });

function ask(text: string) {
  fireEvent.change(input(), { target: { value: text } });
  fireEvent.submit(input().closest("form")!);
}

describe("modes", () => {
  it("starts collapsed with the shortcut shown, and a submit opens the sheet with the answer", async () => {
    const s = scripted([{ type: "textDelta", text: "Open the **Cast** view." }, done("")]);
    const { onModeChange } = renderBar({ transport: s.transport });
    expect(sheetOpen()).toBe(false);
    expect(region()).toHaveAttribute("data-mode", "collapsed");
    expect(screen.getByText("Ctrl+Shift+A")).toBeInTheDocument();

    ask("How do I add an NPC?");
    expect(sheetOpen()).toBe(true);
    expect(input()).toHaveValue("");
    expect(within(screen.getByRole("list", { name: "Conversation with the assistant" })).getByText("How do I add an NPC?")).toBeInTheDocument();
    // The reply is markdown.
    const strong = await screen.findByText("Cast");
    expect(strong.tagName).toBe("STRONG");
    expect(onModeChange).toHaveBeenLastCalledWith("expanded");
    expect(s.requests[0]).toMatchObject({ message: "How do I add an NPC?", campaignId: "c1" });
    expect(s.requests[0]!.pageContext).toMatchObject({ screen: "campaign", view: "overview", campaignId: "c1", displayLanguage: "en" });
  });

  it("opens and collapses with the expand button", () => {
    renderBar();
    fireEvent.click(screen.getByRole("button", { name: "Open the assistant" }));
    expect(sheetOpen()).toBe(true);
    expect(screen.getByText("How can I help?")).toBeInTheDocument();
    // The toggle on the bar (the head has a collapse button too).
    const toggle = screen.getAllByRole("button", { name: "Collapse the assistant" }).find((b) => b.hasAttribute("aria-expanded"))!;
    expect(toggle).toHaveAttribute("aria-expanded", "true");
    fireEvent.click(toggle);
    expect(sheetOpen()).toBe(false);
  });

  it("tucks away into a pill and comes back", async () => {
    const { onModeChange } = renderBar();
    fireEvent.click(screen.getByRole("button", { name: "Tuck the assistant away" }));
    expect(region()).toHaveAttribute("data-mode", "minimized");
    expect(screen.queryByRole("textbox")).not.toBeInTheDocument();
    const pill = screen.getByRole("button", { name: "Show the assistant" });
    await waitFor(() => expect(pill).toHaveFocus());
    expect(onModeChange).toHaveBeenLastCalledWith("minimized");

    // No conversation yet: back to the plain bar.
    fireEvent.click(pill);
    expect(region()).toHaveAttribute("data-mode", "collapsed");
    expect(input()).toBeInTheDocument();
  });

  it("restores straight into the conversation when there is one", async () => {
    renderBar();
    ask("hello");
    await screen.findByText("ok");
    fireEvent.click(screen.getByRole("button", { name: "Tuck the assistant away" }));
    fireEvent.click(screen.getByRole("button", { name: "Show the assistant" }));
    expect(region()).toHaveAttribute("data-mode", "expanded");
    expect(screen.getByText("hello")).toBeInTheDocument();
  });

  it("toggles with Ctrl+Shift+A from anywhere and focuses the input", async () => {
    renderBar();
    fireEvent.keyDown(document.body, { key: "A", ctrlKey: true, shiftKey: true });
    expect(sheetOpen()).toBe(true);
    await waitFor(() => expect(input()).toHaveFocus());
    fireEvent.keyDown(document.body, { key: "a", ctrlKey: true, shiftKey: true });
    expect(sheetOpen()).toBe(false);
    // ⌘ works too; a plain Ctrl+A (select all) does nothing.
    fireEvent.keyDown(document.body, { key: "a", metaKey: true, shiftKey: true });
    expect(sheetOpen()).toBe(true);
    fireEvent.keyDown(document.body, { key: "a", metaKey: true, shiftKey: true });
    fireEvent.keyDown(document.body, { key: "a", ctrlKey: true });
    expect(sheetOpen()).toBe(false);
  });

  it("collapses on Escape inside it", () => {
    renderBar();
    fireEvent.click(screen.getByRole("button", { name: "Open the assistant" }));
    fireEvent.keyDown(input(), { key: "Escape" });
    expect(sheetOpen()).toBe(false);
  });

  it("knows its chord", () => {
    const k = (init: KeyboardEventInit) => new KeyboardEvent("keydown", init);
    expect(isAssistantChord(k({ key: "A", ctrlKey: true, shiftKey: true }))).toBe(true);
    expect(isAssistantChord(k({ key: "a", metaKey: true, shiftKey: true }))).toBe(true);
    expect(isAssistantChord(k({ key: "a", ctrlKey: true }))).toBe(false);
    expect(isAssistantChord(k({ key: "a", ctrlKey: true, shiftKey: true, altKey: true }))).toBe(false);
    expect(isAssistantChord(k({ key: "b", ctrlKey: true, shiftKey: true }))).toBe(false);
  });
});

describe("quick prompts", () => {
  it("offers the GM on the Session screen a session start, and sends a picked prompt", async () => {
    const s = scripted([done("Sure.")]);
    renderBar({ screen: "session", transport: s.transport });
    fireEvent.click(screen.getByRole("button", { name: "Open the assistant" }));
    const chips = within(screen.getByRole("group", { name: "Suggestions" }));
    fireEvent.click(chips.getByRole("button", { name: "Help me start a Voice Session" }));
    await screen.findByText("Sure.");
    expect(s.requests[0]!.message).toBe("Help me start a Voice Session");
    expect(s.requests[0]!.pageContext.screen).toBe("session");
  });

  it("offers a guest only guest prompts", () => {
    renderBar({ user: guestUser([GuestRight.WIKI_READ]), screen: "campaign", view: "knowledge" });
    fireEvent.click(screen.getByRole("button", { name: "Open the assistant" }));
    const chips = within(screen.getByRole("group", { name: "Suggestions" }))
      .getAllByRole("button")
      .map((b) => b.textContent);
    expect(chips).toEqual([
      "What can I see in this campaign?",
      "How do I find something in the wiki?",
      "How do I change the theme?",
    ]);
    expect(screen.getByText("Ask me where to find something in this campaign or how a feature works.")).toBeInTheDocument();
  });

  it("never offers a guest a GM prompt, wherever they are", () => {
    const all = [GuestRight.WIKI_READ, GuestRight.TRANSCRIPTS_READ, GuestRight.PLANNING_USE, GuestRight.MAPS_READ];
    const can = capabilitiesFor({ ...guestUser(all).guest!, hasCharacter: true });
    for (const [scr, view] of [["session", undefined], ["campaign", "planning"], ["campaign", "character"], ["configuration", undefined]] as const) {
      const keys = quickPrompts(scr, view, can);
      expect(keys.length).toBeGreaterThan(0);
      expect(keys.length).toBeLessThanOrEqual(4);
      for (const key of keys) expect(key === "assistant.promptTheme" || key.startsWith("assistant.promptGuest"), key).toBe(true);
    }
  });
});

describe("the conversation", () => {
  it("shows tool chips while it streams, and Stop ends the reply", async () => {
    const s = scripted([], { hold: true });
    renderBar({ transport: s.transport });
    ask("Which NPCs do I have?");
    expect(await screen.findByText("Thinking…")).toBeInTheDocument();

    act(() => {
      s.push({ type: "toolCall", toolName: "list_npcs", isError: false }, { type: "toolCall", toolName: "find_node", isError: true });
      s.push({ type: "textDelta", text: "You have Bart" });
    });
    expect(await screen.findByText("Looked up: list_npcs")).toBeInTheDocument();
    expect(screen.getByText("Lookup failed: find_node")).toHaveAttribute("data-error", "true");
    expect(await screen.findByText("You have Bart")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Stop answering" }));
    expect(await screen.findByText("Stopped")).toBeInTheDocument();
    expect(s.signals[0]!.aborted).toBe(true);
    expect(screen.getByRole("button", { name: "Send" })).toBeInTheDocument();
  });

  it("starts a new chat", async () => {
    renderBar();
    ask("hello");
    await screen.findByText("ok");
    fireEvent.click(screen.getByRole("button", { name: "New chat" }));
    expect(screen.queryByText("hello")).not.toBeInTheDocument();
    expect(screen.getByText("How can I help?")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "New chat" })).toBeDisabled();
  });
});

describe("errors", () => {
  async function failWith(err: unknown, user?: CurrentUser) {
    const r = renderBar({ transport: scripted([], { error: err }).transport, user });
    ask("help");
    await screen.findByText("The assistant couldn't answer");
    return r;
  }

  it("says when the plan's allowance is used up", async () => {
    await failWith(new ConnectError("allowance", Code.ResourceExhausted, { "Glyphoxa-Error-Reason": "allowance_exhausted" }));
    expect(screen.getByText("Your plan's monthly AI allowance is used up. The assistant is back when it renews.")).toBeInTheDocument();
  });

  it("sends the GM to Setup when no model is set up", async () => {
    const { navigations } = await failWith(new ConnectError("no key", Code.FailedPrecondition));
    expect(screen.getByText("No AI model is set up for the assistant yet.")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Open Setup" }));
    expect(navigations.at(-1)).toMatchObject({ screen: "configuration" });
  });

  it("tells a guest the GM has to set it up, with no way to Setup", async () => {
    await failWith(new ConnectError("no key", Code.FailedPrecondition), guestUser([GuestRight.WIKI_READ]));
    expect(screen.getByText("The game master hasn't set up an AI model yet.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Open Setup" })).not.toBeInTheDocument();
  });

  it("says when the server has no assistant", async () => {
    await failWith(new ConnectError("unimplemented", Code.Unimplemented));
    expect(screen.getByText("The assistant isn't available on this server yet.")).toBeInTheDocument();
  });
});

describe("UI directives", () => {
  it("navigates the GM", async () => {
    const { navigations } = renderBar({ transport: scripted([directive({ kind: "navigate", screen: "setup" }), done("There.")]).transport });
    ask("take me to setup");
    await screen.findByText("There.");
    await waitFor(() => expect(navigations.at(-1)).toMatchObject({ screen: "configuration" }));
  });

  it("blocks a guest's navigate to Setup and says so", async () => {
    const { onNavigate } = renderBar({
      user: guestUser([GuestRight.WIKI_READ]),
      view: "knowledge",
      transport: scripted([directive({ kind: "navigate", screen: "configuration" }), done("There.")]).transport,
    });
    ask("take me to setup");
    await screen.findByText("There.");
    expect(
      await screen.findByText("The assistant suggested something that isn't available to you, so it was skipped."),
    ).toBeInTheDocument();
    expect(onNavigate).not.toHaveBeenCalled();
  });

  it("spotlights a target, and Show me shows it again", async () => {
    const target = document.createElement("button");
    target.setAttribute("data-guide-target", "cast.new-npc");
    target.setAttribute("data-test-target", "");
    target.textContent = "Add NPC";
    document.body.appendChild(target);

    const { onNavigate } = renderBar({
      view: "cast",
      transport: scripted([
        directive({ kind: "highlight", targetId: "cast.new-npc", title: "Add an NPC", description: "Start here." }),
        done("Click Add NPC."),
      ]).transport,
    });
    ask("how do I add an NPC?");
    const spot = await screen.findByRole("dialog", { name: "Add an NPC" });
    expect(within(spot).getByText("Start here.")).toBeInTheDocument();
    // Already on Cast: nowhere to go.
    expect(onNavigate).not.toHaveBeenCalled();

    fireEvent.click(within(spot).getByRole("button", { name: "Got it" }));
    expect(screen.queryByRole("dialog", { name: "Add an NPC" })).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Show me: Add an NPC" }));
    expect(await screen.findByRole("dialog", { name: "Add an NPC" })).toBeInTheDocument();
  });

  it("goes to the target's view first when it is elsewhere", async () => {
    const { navigations } = renderBar({
      view: "overview",
      transport: scripted([directive({ kind: "highlight", targetId: "scenes.new", title: "New scene" }), done("ok")]).transport,
    });
    ask("scenes?");
    await waitFor(() => expect(navigations.at(-1)).toMatchObject({ screen: "campaign", view: "scenes" }));
  });

  it("opens the command palette, appearance and New campaign for the GM", async () => {
    const r = renderBar({
      transport: scripted([
        directive({ kind: "open_ui", uiAction: "command_palette" }),
        directive({ kind: "open_ui", uiAction: "appearance" }),
        directive({ kind: "open_ui", uiAction: "new_campaign" }),
        done("ok"),
      ]).transport,
    });
    ask("open things");
    await screen.findByText("ok");
    await waitFor(() => expect(r.onNewCampaign).toHaveBeenCalledTimes(1));
    expect(r.onOpenPalette).toHaveBeenCalledTimes(1);
    expect(r.onOpenAppearance).toHaveBeenCalledTimes(1);
  });

  it("opens New NPC on the Cast view, going there first", async () => {
    const { navigations } = renderBar({
      view: "overview",
      transport: scripted([directive({ kind: "open_ui", uiAction: "new_npc" }), done("ok")]).transport,
    });
    ask("new npc");
    await waitFor(() => expect(navigations.at(-1)).toMatchObject({ screen: "campaign", view: "cast" }));
  });

  it("never opens New campaign for a guest", async () => {
    const r = renderBar({
      user: guestUser([GuestRight.WIKI_READ]),
      view: "knowledge",
      transport: scripted([
        directive({ kind: "open_ui", uiAction: "new_campaign" }),
        directive({ kind: "open_ui", uiAction: "appearance" }),
        done("ok"),
      ]).transport,
    });
    ask("new campaign");
    await screen.findByText("ok");
    await waitFor(() => expect(r.onOpenAppearance).toHaveBeenCalledTimes(1));
    expect(r.onNewCampaign).not.toHaveBeenCalled();
    expect(screen.getByText("The assistant suggested something that isn't available to you, so it was skipped.")).toBeInTheDocument();
  });
});

function installFakeRecorder(
  recorded: RecordedAudio = {
    audio: new Uint8Array([1, 2, 3, 4]),
    durationMs: 1000,
    peakLevel: 0.4,
  },
) {
  const cancelSpy = vi.fn();
  const stopSpy = vi.fn(async () => recorded);
  setAudioRecorderFactory(async () => ({
    stop: stopSpy,
    cancel: cancelSpy,
  }));
  return { cancelSpy, stopSpy };
}

describe("voice dictation and read-aloud (ADR-0077)", () => {
  it("inserts dictated text at the cursor position with campaignId, restores caret and focus, and never auto-submits", async () => {
    const rec = installFakeRecorder();
    const transcribeSpy = vi.fn(async () => ({
      text: "brave",
      language: "en",
      provider: "elevenlabs",
      durationMs: 900,
    }));
    setVoiceApiClient({ transcribeAudio: transcribeSpy, readAloud: vi.fn() });
    const s = scripted([done("ok")]);

    renderBar({ transport: s.transport });
    const field = input() as HTMLInputElement;
    fireEvent.change(field, { target: { value: "Hello world" } });
    field.setSelectionRange(5, 5);

    const form = field.closest("form")!;
    const mic = within(form).getByRole("button", { name: "Dictate with microphone" });
    fireEvent.click(mic);
    await waitFor(() =>
      expect(within(form).getByRole("button", { name: "Stop dictating" })).toHaveAttribute("aria-pressed", "true"),
    );

    fireEvent.click(within(form).getByRole("button", { name: "Stop dictating" }));

    await waitFor(() => expect(field).toHaveValue("Hello brave world"));
    expect(rec.stopSpy).toHaveBeenCalledTimes(1);
    expect(transcribeSpy).toHaveBeenCalledWith(
      expect.objectContaining({ campaignId: "c1", language: "en", format: "pcm_s16le_16" }),
      expect.any(Object),
    );
    expect(field).toHaveFocus();
    expect(field.selectionStart).toBe(11);
    expect(field.selectionEnd).toBe(11);
    // Dictation inserts into the input without auto-submitting.
    expect(s.requests).toHaveLength(0);
    expect(sheetOpen()).toBe(false);
  });

  it("works on campaign-less screens with undefined campaignId", async () => {
    installFakeRecorder();
    const transcribeSpy = vi.fn(async () => ({
      text: "How do I connect Discord?",
      language: "en",
      provider: "elevenlabs",
      durationMs: 1100,
    }));
    setVoiceApiClient({ transcribeAudio: transcribeSpy, readAloud: vi.fn() });

    renderBar({ scope: ENTRY_SCOPE, screen: "configuration", view: undefined });
    fireEvent.click(screen.getByRole("button", { name: "Dictate with microphone" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Stop dictating" })).toBeInTheDocument());
    fireEvent.click(screen.getByRole("button", { name: "Stop dictating" }));

    await waitFor(() => expect(input()).toHaveValue("How do I connect Discord?"));
    expect(transcribeSpy).toHaveBeenCalledWith(
      expect.objectContaining({ campaignId: undefined, language: "en" }),
      expect.any(Object),
    );
  });

  it("clamps dictated insertion to the 4000-character maxLength and keeps focus", async () => {
    installFakeRecorder();
    const transcribeSpy = vi.fn(async () => ({
      text: "extra words that overflow",
      language: "en",
      provider: "elevenlabs",
      durationMs: 800,
    }));
    setVoiceApiClient({ transcribeAudio: transcribeSpy, readAloud: vi.fn() });

    renderBar();
    const field = input() as HTMLInputElement;
    const prefix = "a".repeat(3995);
    fireEvent.change(field, { target: { value: prefix } });
    field.setSelectionRange(prefix.length, prefix.length);

    fireEvent.click(screen.getByRole("button", { name: "Dictate with microphone" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Stop dictating" })).toBeInTheDocument());
    fireEvent.click(screen.getByRole("button", { name: "Stop dictating" }));

    await waitFor(() => expect(field.value).toHaveLength(4000));
    expect(field.value).toBe(`${prefix} extr`);
    expect(field).toHaveFocus();
    expect(field.selectionStart).toBe(4000);
  });

  it("cancels active recording on Escape without collapsing the expanded sheet, then collapses on a second Escape", async () => {
    const rec = installFakeRecorder();
    const transcribeSpy = vi.fn();
    setVoiceApiClient({ transcribeAudio: transcribeSpy, readAloud: vi.fn() });

    renderBar();
    fireEvent.click(screen.getByRole("button", { name: "Open the assistant" }));
    expect(sheetOpen()).toBe(true);

    fireEvent.click(screen.getByRole("button", { name: "Dictate with microphone" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Stop dictating" })).toBeInTheDocument());

    // First Escape cancels dictation only; sheet stays open.
    fireEvent.keyDown(input(), { key: "Escape" });
    await waitFor(() => expect(screen.getByRole("button", { name: "Dictate with microphone" })).toBeInTheDocument());
    expect(rec.cancelSpy).toHaveBeenCalledTimes(1);
    expect(transcribeSpy).not.toHaveBeenCalled();
    expect(sheetOpen()).toBe(true);

    // Second Escape (now idle) collapses the sheet.
    fireEvent.keyDown(input(), { key: "Escape" });
    expect(sheetOpen()).toBe(false);
  });

  it("shows ReadAloudButton only on finished non-empty assistant replies and invokes readAloud with reply text and campaignId", async () => {
    vi.spyOn(audioMod, "playAudioBlob").mockImplementation(async () => {});
    const readAloudSpy = vi.fn(async () => ({
      audio: new Uint8Array([1, 2, 3]),
      contentType: "audio/wav",
      provider: "elevenlabs",
      durationMs: 600,
    }));
    setVoiceApiClient({ transcribeAudio: vi.fn(), readAloud: readAloudSpy });

    const s = scripted([], { hold: true });
    renderBar({ transport: s.transport });
    ask("How do I add an NPC?");

    // While streaming (empty and with partial text), ReadAloudButton must not appear.
    expect(await screen.findByText("Thinking…")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Listen in browser" })).not.toBeInTheDocument();

    act(() => {
      s.push({ type: "textDelta", text: "Open the **Cast** view and click Add NPC." });
    });
    expect(await screen.findByText("Cast")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Listen in browser" })).not.toBeInTheDocument();

    // Once finished, exactly one ReadAloudButton appears (on the assistant reply, not the user message).
    act(() => {
      s.push(done(""));
      s.end();
    });
    const listenBtn = await screen.findByRole("button", { name: "Listen in browser" });
    expect(screen.getAllByRole("button", { name: "Listen in browser" })).toHaveLength(1);

    fireEvent.click(listenBtn);
    await waitFor(() => expect(readAloudSpy).toHaveBeenCalledTimes(1));
    expect(readAloudSpy).toHaveBeenCalledWith(
      expect.objectContaining({
        text: "Open the **Cast** view and click Add NPC.",
        campaignId: "c1",
        language: "en",
      }),
      expect.any(Object),
    );
  });

  it("omits ReadAloudButton on empty replies", async () => {
    const empty = scripted([done("   ")]);
    renderBar({ scope: ENTRY_SCOPE, screen: "campaigns", view: undefined, transport: empty.transport });
    ask("empty?");
    await waitFor(() => expect(screen.getByRole("button", { name: "Send" })).toBeInTheDocument());
    expect(screen.queryByRole("button", { name: "Listen in browser" })).not.toBeInTheDocument();
  });

  it("invokes readAloud with undefined campaignId on campaign-less screens", async () => {
    vi.spyOn(audioMod, "playAudioBlob").mockImplementation(async () => {});
    const readAloudSpy = vi.fn(async () => ({
      audio: new Uint8Array([1, 2]),
      contentType: "audio/wav",
      provider: "elevenlabs",
      durationMs: 400,
    }));
    setVoiceApiClient({ transcribeAudio: vi.fn(), readAloud: readAloudSpy });

    const tenantStream = scripted([done("Create a campaign from the Campaigns screen.")]);
    renderBar({ scope: ENTRY_SCOPE, screen: "campaigns", view: undefined, transport: tenantStream.transport });
    ask("how?");

    const listenBtn = await screen.findByRole("button", { name: "Listen in browser" });
    fireEvent.click(listenBtn);
    await waitFor(() => expect(readAloudSpy).toHaveBeenCalledTimes(1));
    expect(readAloudSpy).toHaveBeenCalledWith(
      expect.objectContaining({
        text: "Create a campaign from the Campaigns screen.",
        campaignId: undefined,
        language: "en",
      }),
      expect.any(Object),
    );
  });

  it("passes guest campaignId on ReadAloudButton and shows it for stopped replies with partial text", async () => {
    vi.spyOn(audioMod, "playAudioBlob").mockImplementation(async () => {});
    const readAloudSpy = vi.fn(async () => ({
      audio: new Uint8Array([1, 2]),
      contentType: "audio/wav",
      provider: "elevenlabs",
      durationMs: 400,
    }));
    setVoiceApiClient({ transcribeAudio: vi.fn(), readAloud: readAloudSpy });

    const s = scripted([], { hold: true });
    renderBar({
      user: guestUser([GuestRight.WIKI_READ]),
      view: "knowledge",
      transport: s.transport,
    });
    ask("Where is the wiki?");
    await screen.findByText("Thinking…");

    act(() => {
      s.push({ type: "textDelta", text: "You can browse shared entries here." });
    });
    await screen.findByText("You can browse shared entries here.");

    fireEvent.click(screen.getByRole("button", { name: "Stop answering" }));
    expect(await screen.findByText("Stopped")).toBeInTheDocument();

    const listenBtn = screen.getByRole("button", { name: "Listen in browser" });
    fireEvent.click(listenBtn);
    await waitFor(() => expect(readAloudSpy).toHaveBeenCalledTimes(1));
    expect(readAloudSpy).toHaveBeenCalledWith(
      expect.objectContaining({
        text: "You can browse shared entries here.",
        campaignId: GUEST_CAMPAIGN_ID,
      }),
      expect.any(Object),
    );
  });
});

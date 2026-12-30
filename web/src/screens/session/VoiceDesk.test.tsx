import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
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

import { AgentSchema } from "@gen/glyphoxa/management/v1/management_pb";
import { BART, BUTLER, KIRA, ZOE, mountHost, untilLive } from "@/actions/hostTestKit";
import { Providers } from "@/app/Providers";
import { MemoryScreenNav } from "@/app/screenNav";
import {
  VoiceRecorderError,
  setAudioRecorderFactory,
  type AudioRecorderCallbacks,
  type RecordedAudio,
} from "@/lib/audioRecorder";
import { makeQueryClient } from "@/lib/queryClient";
import { setVoiceApiClient } from "@/lib/voiceApi";
import { ActionBar } from "./ActionBar";
import { AUTO_SEND_STORAGE_KEY, VoiceDesk } from "./VoiceDesk";

function installFakeRecorder(
  recorded: RecordedAudio = {
    audio: new Uint8Array([1, 2, 3, 4]),
    durationMs: 900,
    peakLevel: 0.45,
  },
) {
  const cancelSpy = vi.fn();
  const stopSpy = vi.fn(async () => recorded);
  let lastCallbacks: AudioRecorderCallbacks | undefined;

  setAudioRecorderFactory(async (callbacks) => {
    lastCallbacks = callbacks;
    return {
      stop: stopSpy,
      cancel: cancelSpy,
    };
  });

  return {
    cancelSpy,
    stopSpy,
    getCallbacks: () => lastCallbacks,
  };
}

function installFakeStt(text: string) {
  const transcribeAudio = vi.fn(async () => ({
    text,
    language: "en",
    provider: "elevenlabs",
    durationMs: 900,
  }));
  setVoiceApiClient({ transcribeAudio, readAloud: vi.fn() });
  return transcribeAudio;
}

function desk() {
  return screen.getByRole("region", { name: "GM Voice Desk" });
}

function cmdButton() {
  return within(desk()).getByRole("button", { name: /Push-to-talk command|Stop command recording/i });
}

function whisperButton() {
  return within(desk()).getByRole("button", { name: /Push-to-talk private whisper|Stop whisper recording/i });
}

function speakButton() {
  return within(desk()).getByRole("button", { name: /Push-to-talk verbatim NPC speech|Stop speech recording/i });
}

function targetSelect() {
  return within(desk()).getByRole<HTMLSelectElement>("combobox", { name: "Voice target NPC" });
}

function autoSendSwitch() {
  return within(desk()).getByRole("switch", { name: "Auto-send" });
}

async function speakViaButton(button: HTMLElement) {
  fireEvent.click(button);
  await waitFor(() => expect(button).toHaveAttribute("aria-pressed", "true"));
  await act(async () => {
    fireEvent.click(button);
    await Promise.resolve();
  });
}

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
});

afterEach(() => {
  cleanup();
  setAudioRecorderFactory(null);
  setVoiceApiClient(null);
  vi.useRealTimers();
  vi.clearAllMocks();
});

describe("VoiceDesk", () => {
  it("renders nothing without a Table Action host (Campaign Guests never see it)", () => {
    const { container } = render(
      <Providers transport={createRouterTransport(() => {})} queryClient={makeQueryClient()}>
        <MemoryScreenNav initial={{ campaignId: "c1", screen: "session" }}>
          <VoiceDesk />
        </MemoryScreenNav>
      </Providers>,
    );
    expect(container).toBeEmptyDOMElement();
  });

  it("populates target selector with NPCs + active Stand-ins and disables Whisper/Speak when none exist", async () => {
    const h = mountHost({ live: true, standins: [KIRA.id], children: <VoiceDesk /> });
    await untilLive(h);

    await waitFor(() => expect(targetSelect()).toBeEnabled());
    const options = Array.from(targetSelect().options).map((o) => o.textContent);
    expect(options).toContain("Bart");
    expect(options).toContain("Zoë");
    expect(options.some((o) => o?.includes("Kira"))).toBe(true);

    // Selecting a target persists in sessionStorage for the campaign.
    fireEvent.change(targetSelect(), { target: { value: ZOE.id } });
    expect(targetSelect().value).toBe(ZOE.id);
    expect(sessionStorage.getItem("gx-voice-desk-target:c1")).toBe(ZOE.id);

    cleanup();

    // Campaign with no Character NPCs (only Butler): Whisper & Speak are disabled with clear tooltip; Command stays enabled.
    const empty = mountHost({ live: true, roster: [BUTLER], children: <VoiceDesk /> });
    await untilLive(empty);
    await waitFor(() => expect(targetSelect()).toBeDisabled());
    expect(whisperButton()).toBeDisabled();
    expect(whisperButton()).toHaveAttribute("title", "No NPCs or active Stand-ins in this campaign");
    expect(speakButton()).toBeDisabled();
    expect(cmdButton()).toBeEnabled();
  });

  it("supports hold-to-talk with pointer capture release outside the button without swallowing the next click", async () => {
    vi.useFakeTimers();
    const rec = installFakeRecorder();
    installFakeStt("roll 2d6");

    mountHost({ children: <VoiceDesk /> });
    const btn = cmdButton();

    fireEvent.pointerDown(btn, { pointerType: "mouse", button: 0, pointerId: 7 });
    await act(async () => {
      vi.advanceTimersByTime(300);
      await Promise.resolve();
    });
    expect(btn).toHaveAttribute("aria-pressed", "true");

    // Pointer drifts outside button and releases on document.body.
    await act(async () => {
      fireEvent.pointerUp(document.body, { pointerId: 7 });
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(rec.stopSpy).toHaveBeenCalledTimes(1);
    expect(screen.getByRole("region", { name: "Voice command preview" })).toBeInTheDocument();

    // Next normal click immediately starts recording (not swallowed).
    await act(async () => {
      fireEvent.click(btn);
      await Promise.resolve();
    });
    expect(btn).toHaveAttribute("aria-pressed", "true");
  });

  it("handles Alt+Space hold-to-talk globally and ignores it while typing in an input, textarea, select, or contentEditable", async () => {
    const rec = installFakeRecorder();
    installFakeStt("roll d20");

    mountHost({
      children: (
        <>
          <input aria-label="Text input" />
          <textarea aria-label="Text area" />
          <select aria-label="Select box">
            <option>A</option>
          </select>
          <div aria-label="Rich editor" contentEditable suppressContentEditableWarning />
          <VoiceDesk />
        </>
      ),
    });

    // Ignored when focused inside form/editable elements.
    for (const label of ["Text input", "Text area", "Select box", "Rich editor"]) {
      const el = screen.getByLabelText(label);
      const notPrevented = fireEvent.keyDown(el, { key: " ", code: "Space", altKey: true });
      expect(notPrevented, label).toBe(true);
      expect(cmdButton()).toHaveAttribute("aria-pressed", "false");
    }

    // Works globally on document.body: hold Alt+Space starts, releasing Space stops and transcribes.
    const notPrevented = fireEvent.keyDown(document.body, { key: " ", code: "Space", altKey: true });
    expect(notPrevented).toBe(false);
    await waitFor(() => expect(cmdButton()).toHaveAttribute("aria-pressed", "true"));

    fireEvent.keyUp(window, { key: " ", code: "Space", altKey: true });
    await waitFor(() => expect(rec.stopSpy).toHaveBeenCalledTimes(1));
    expect(await screen.findByRole("region", { name: "Voice command preview" })).toHaveTextContent("Roll · 1d20");
  });

  it("Auto-Send defaults OFF: always opens Safe Preview with Execute (Enter), Dismiss (Esc), and Edit in form", async () => {
    installFakeRecorder();
    installFakeStt("flüstere Bart lass dir nichts anmerken");

    const h = mountHost({ live: true, children: <ActionBar /> });
    await untilLive(h);
    await waitFor(() => expect(targetSelect()).toBeEnabled());

    expect(autoSendSwitch()).toHaveAttribute("aria-checked", "false");

    await speakViaButton(cmdButton());

    const preview = await screen.findByRole("region", { name: "Voice command preview" });
    expect(preview).toHaveTextContent("Whisper · Bart");
    expect(preview).toHaveTextContent("lass dir nichts anmerken");
    // Auto-Send is OFF: nothing executed yet!
    expect(h.of("direct")).toHaveLength(0);

    // Dismiss via Escape closes preview without executing.
    fireEvent.keyDown(window, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("region", { name: "Voice command preview" })).toBeNull());
    expect(h.of("direct")).toHaveLength(0);

    // Speak again and click "Edit in form" -> opens ActionBar's DirectForm pre-filled with Bart + note!
    await speakViaButton(cmdButton());
    const preview2 = await screen.findByRole("region", { name: "Voice command preview" });
    fireEvent.click(within(preview2).getByRole("button", { name: "Edit in form" }));

    const dialog = await screen.findByRole("dialog", { name: "Direct" });
    await waitFor(() => expect(within(dialog).getByRole("button", { name: "Who" })).toHaveTextContent("Bart"));
    expect(within(dialog).getByLabelText("Stage note")).toHaveValue("lass dir nichts anmerken");
    fireEvent.keyDown(dialog, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Direct" })).toBeNull());

    // Speak again and press Enter -> executes Direct RPC!
    await speakViaButton(cmdButton());
    await screen.findByRole("region", { name: "Voice command preview" });
    fireEvent.keyDown(window, { key: "Enter" });

    await waitFor(() =>
      expect(h.of("direct")).toEqual([{ agentId: BART.id, note: "lass dir nichts anmerken", turns: 0 }]),
    );
    await waitFor(() => expect(screen.queryByRole("region", { name: "Voice command preview" })).toBeNull());
  });

  it("Auto-Send ON executes high-confidence commands immediately, but still previews ambiguous and unknown commands", async () => {
    const dupAgents = [
      create(AgentSchema, { id: "a-g1", campaignId: "c1", role: "character", name: "Guard Alpha", voice: "v1" }),
      create(AgentSchema, { id: "a-g2", campaignId: "c1", role: "character", name: "Guard Beta", voice: "v1" }),
    ];

    installFakeRecorder();
    const h = mountHost({ live: true, roster: [BUTLER, BART, ...dupAgents], children: <VoiceDesk /> });
    await untilLive(h);
    await waitFor(() => expect(targetSelect()).toBeEnabled());

    // Turn Auto-Send ON and verify localStorage persistence.
    fireEvent.click(autoSendSwitch());
    expect(autoSendSwitch()).toHaveAttribute("aria-checked", "true");
    expect(localStorage.getItem(AUTO_SEND_STORAGE_KEY)).toBe("true");

    // 1. High-confidence command runs immediately without opening preview.
    installFakeStt("mute Bart");
    await speakViaButton(cmdButton());
    await waitFor(() => expect(h.of("setAgentMute")).toEqual([{ agentId: BART.id, muted: true }]));
    expect(screen.queryByRole("region", { name: "Voice command preview" })).toBeNull();

    // 2. Ambiguous command STILL opens Safe Preview with candidate buttons and does NOT auto-execute!
    installFakeStt("mute Guard");
    await speakViaButton(cmdButton());
    const ambigPreview = await screen.findByRole("region", { name: "Voice command preview" });
    expect(ambigPreview).toHaveAttribute("data-confidence", "ambiguous");
    expect(h.of("setAgentMute")).toHaveLength(1);

    // Picking a candidate promotes it to ready; Execute then runs it.
    fireEvent.click(within(ambigPreview).getByRole("button", { name: "Guard Beta" }));
    expect(ambigPreview).toHaveAttribute("data-confidence", "high");
    fireEvent.click(within(ambigPreview).getByRole("button", { name: "Execute" }));
    await waitFor(() =>
      expect(h.of("setAgentMute")).toEqual([
        { agentId: BART.id, muted: true },
        { agentId: "a-g2", muted: true },
      ]),
    );

    // 3. Unknown command STILL opens Safe Preview and executes nothing.
    installFakeStt("nice weather we are having");
    await speakViaButton(cmdButton());
    const unknownPreview = await screen.findByRole("region", { name: "Voice command preview" });
    expect(unknownPreview).toHaveAttribute("data-confidence", "unknown");
    expect(within(unknownPreview).queryByRole("button", { name: "Execute" })).toBeNull();
  });

  it("enforces live-session vs idle gating: roll works while idle, direct/say/clip refuse cleanly", async () => {
    installFakeRecorder();
    const h = mountHost({
      live: false,
      roll: () => ({ count: 2, sides: 20, rolls: [14, 7], total: 21 }),
      children: <VoiceDesk />,
    });
    await waitFor(() => expect(targetSelect()).toBeEnabled());

    // Roll works while idle (including advantage/modifier calculation).
    installFakeStt("würfle 2W20 plus 5");
    await speakViaButton(cmdButton());
    const rollPreview = await screen.findByRole("region", { name: "Voice command preview" });
    expect(rollPreview).toHaveTextContent("Roll · 2d20+5");
    fireEvent.click(within(rollPreview).getByRole("button", { name: "Execute" }));
    await waitFor(() => expect(h.of("rollDice")).toEqual([{ expression: "2d20" }]));
    await waitFor(() =>
      expect(within(desk()).getByRole("status")).toHaveTextContent("Rolled 2d20+5: 14, 7. Total 26."),
    );

    // Whisper (/direct) while idle refuses cleanly without making an RPC.
    installFakeStt("Keep quiet about the map");
    await speakViaButton(whisperButton());
    const whisperPreview = await screen.findByRole("region", { name: "Voice command preview" });
    fireEvent.click(within(whisperPreview).getByRole("button", { name: "Execute" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Needs a live session.");
    expect(h.of("direct")).toHaveLength(0);

    // Clip while idle also refuses cleanly.
    installFakeStt("clip epic moment");
    await speakViaButton(cmdButton());
    const clipPreview = await screen.findByRole("region", { name: "Voice command preview" });
    fireEvent.click(within(clipPreview).getByRole("button", { name: "Execute" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Needs a live session.");
    expect(h.of("clipHighlight")).toHaveLength(0);
  });

  it("executes Speak PTT and Clip/Scene/Where commands in a live session", async () => {
    installFakeRecorder();
    const h = mountHost({ live: true, children: <VoiceDesk /> });
    await untilLive(h);
    await waitFor(() => expect(targetSelect()).toBeEnabled());

    // Speak PTT routes to selected target.
    fireEvent.change(targetSelect(), { target: { value: BART.id } });
    installFakeStt("Welcome to the tavern!");
    await speakViaButton(speakButton());
    const sayPreview = await screen.findByRole("region", { name: "Voice command preview" });
    expect(sayPreview).toHaveTextContent("Speak · Bart");
    fireEvent.click(within(sayPreview).getByRole("button", { name: "Execute" }));
    await waitFor(() =>
      expect(h.of("say")).toEqual([{ agentId: BART.id, text: "Welcome to the tavern!" }]),
    );

    // Clip highlight works live.
    installFakeStt("Moment merken Drachenatem");
    await speakViaButton(cmdButton());
    const clipPreview = await screen.findByRole("region", { name: "Voice command preview" });
    expect(clipPreview).toHaveTextContent("Clip · Drachenatem");
    fireEvent.click(within(clipPreview).getByRole("button", { name: "Execute" }));
    await waitFor(() => expect(h.of("clipHighlight")).toEqual([{ seconds: 0 }]));
  });

  it("surfaces microphone permission and STT errors inline cleanly", async () => {
    setAudioRecorderFactory(async () => {
      throw new VoiceRecorderError("permission_denied");
    });
    mountHost({ children: <VoiceDesk /> });

    fireEvent.click(cmdButton());
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("Microphone access was denied.");

    // Dismiss error alert.
    fireEvent.click(within(alert).getByRole("button"));
    expect(screen.queryByRole("alert")).toBeNull();

    // Server FailedPrecondition (STT not configured) surfaces cleanly too.
    installFakeRecorder();
    setVoiceApiClient({
      transcribeAudio: vi.fn(async () => {
        throw new ConnectError("not configured", Code.FailedPrecondition);
      }),
      readAloud: vi.fn(),
    });
    await speakViaButton(cmdButton());
    expect(await screen.findByRole("alert")).toHaveTextContent("Speech-to-text is not configured for this table yet.");
  });

  it("ignores Alt+Space while a Whisper recording or transcription is active so mode never flips or stops", async () => {
    const rec = installFakeRecorder();
    let resolveStt!: (res: { text: string; language: string; provider: string; durationMs: number }) => void;
    const sttPromise = new Promise<{ text: string; language: string; provider: string; durationMs: number }>(
      (resolve) => {
        resolveStt = resolve;
      },
    );
    setVoiceApiClient({
      transcribeAudio: vi.fn(() => sttPromise),
      readAloud: vi.fn(),
    });

    const h = mountHost({ live: true, children: <VoiceDesk /> });
    await untilLive(h);
    await waitFor(() => expect(targetSelect()).toBeEnabled());

    // Start private Whisper recording.
    fireEvent.click(whisperButton());
    await waitFor(() => expect(whisperButton()).toHaveAttribute("aria-pressed", "true"));

    // Pressing and releasing Alt+Space during active Whisper recording must NOT stop it or flip mode.
    const duringRec = fireEvent.keyDown(document.body, { key: " ", code: "Space", altKey: true });
    expect(duringRec).toBe(true);
    fireEvent.keyUp(window, { key: " ", code: "Space", altKey: true });
    expect(rec.stopSpy).toHaveBeenCalledTimes(0);
    expect(whisperButton()).toHaveAttribute("aria-pressed", "true");

    // Stop Whisper recording so it enters "transcribing".
    fireEvent.click(whisperButton());
    await waitFor(() => expect(rec.stopSpy).toHaveBeenCalledTimes(1));

    // Pressing Alt+Space while transcribing must NOT overwrite activeModeRef to "command".
    const duringTranscribe = fireEvent.keyDown(document.body, { key: " ", code: "Space", altKey: true });
    expect(duringTranscribe).toBe(true);
    fireEvent.keyUp(window, { key: " ", code: "Space", altKey: true });

    // Resolve STT with text that would otherwise look like a command; must still route as Whisper!
    await act(async () => {
      resolveStt({ text: "roll 2d6", language: "en", provider: "elevenlabs", durationMs: 900 });
      await Promise.resolve();
    });

    const preview = await screen.findByRole("region", { name: "Voice command preview" });
    expect(preview).toHaveTextContent("Whisper · Bart");
    expect(preview).toHaveTextContent("roll 2d6");
  });

  it("never lets a Stand-in-only campaign target a Stand-in for mute while still allowing Whisper and Speak", async () => {
    installFakeRecorder();
    const h = mountHost({
      live: true,
      roster: [BUTLER],
      standins: [KIRA.id],
      children: <VoiceDesk />,
    });
    await untilLive(h);
    await waitFor(() => expect(targetSelect()).toBeEnabled());

    // Attempting "mute Kira" must NOT match Kira as high confidence (Stand-ins are never mute targets).
    installFakeStt("mute Kira");
    await speakViaButton(cmdButton());
    const mutePreview = await screen.findByRole("region", { name: "Voice command preview" });
    expect(mutePreview).not.toHaveAttribute("data-confidence", "high");
    expect(within(mutePreview).queryByRole("button", { name: "Execute" })).toBeNull();
    expect(h.of("setAgentMute")).toHaveLength(0);

    // Whisper (/direct) still targets Stand-in Kira cleanly.
    installFakeStt("Stay alert near the door");
    await speakViaButton(whisperButton());
    const directPreview = await screen.findByRole("region", { name: "Voice command preview" });
    expect(directPreview).toHaveAttribute("data-confidence", "high");
    expect(directPreview).toHaveTextContent("Whisper · Kira");
    fireEvent.click(within(directPreview).getByRole("button", { name: "Execute" }));
    await waitFor(() =>
      expect(h.of("direct")).toEqual([{ agentId: KIRA.id, note: "Stay alert near the door", turns: 0 }]),
    );

    // Speak (/say) also targets Stand-in Kira cleanly.
    installFakeStt("I watch the hallway.");
    await speakViaButton(speakButton());
    const sayPreview = await screen.findByRole("region", { name: "Voice command preview" });
    expect(sayPreview).toHaveAttribute("data-confidence", "high");
    expect(sayPreview).toHaveTextContent("Speak · Kira");
  });

  it("does not hijack Enter in Safe Preview when focus is on a link or ARIA switch", async () => {
    installFakeRecorder();
    installFakeStt("roll d20");

    const h = mountHost({
      live: false,
      children: (
        <>
          <a href="#help">Help link</a>
          <VoiceDesk />
        </>
      ),
    });

    await speakViaButton(cmdButton());
    await screen.findByRole("region", { name: "Voice command preview" });

    // Enter on a link or switch must not execute the previewed command.
    fireEvent.keyDown(screen.getByRole("link", { name: "Help link" }), { key: "Enter" });
    fireEvent.keyDown(autoSendSwitch(), { key: "Enter" });
    expect(h.of("rollDice")).toHaveLength(0);
  });

  it("previews and executes start/stop session recording voice commands (EN + DE)", async () => {
    installFakeRecorder();
    installFakeStt("start recording");
    const h = mountHost({ live: true, children: <VoiceDesk /> });
    await untilLive(h);

    await speakViaButton(cmdButton());
    const startPreview = await screen.findByRole("region", { name: "Voice command preview" });
    expect(startPreview).toHaveAttribute("data-confidence", "high");
    expect(startPreview).toHaveTextContent("Record · Start");
    fireEvent.click(within(startPreview).getByRole("button", { name: "Execute" }));
    await waitFor(() => expect(h.of("startRecording")).toHaveLength(1));

    installFakeStt("Aufnahme stoppen");
    await speakViaButton(cmdButton());
    const stopPreview = await screen.findByRole("region", { name: "Voice command preview" });
    expect(stopPreview).toHaveAttribute("data-confidence", "high");
    expect(stopPreview).toHaveTextContent("Record · Stop");
    fireEvent.click(within(stopPreview).getByRole("button", { name: "Execute" }));
    await waitFor(() => expect(h.of("stopRecording")).toHaveLength(1));
  });
});

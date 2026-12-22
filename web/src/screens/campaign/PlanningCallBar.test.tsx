import { afterEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { Code, ConnectError } from "@connectrpc/connect";

import { PlanningCallState } from "@gen/glyphoxa/management/v1/management_pb";
import { VoiceRecorderError } from "@/lib/audioRecorder";
import {
  WS_OPEN,
  setBrowserPlanningCallFactories,
  type AudioBufferLike,
  type AudioBufferSourceNodeLike,
  type AudioContextLike,
  type MicCaptureCallbacks,
  type MicCaptureSession,
  type WebSocketLike,
} from "@/lib/browserPlanningCall";
import {
  CAMPAIGN_ID,
  message,
  mockChat,
  planningCall,
  renderPanel,
  thread,
} from "./planningTestKit";
import { resetPlanningStreams } from "./planningStream";

// Integration tests for PlanningCallBar + StartCallDialog + PlanningPanel
// covering Live Browser Planning Calls (ADR-0079): starting with NO linked
// Discord server, switching between Browser and Discord when Discord IS linked,
// Mute/Unmute (button + M shortcut), manual Barge-in while answering, live
// thread refresh on final transcript, remote browser call polling, and hangup.

class FakeSource implements AudioBufferSourceNodeLike {
  buffer: AudioBufferLike | null = null;
  onended: ((this: unknown, ev?: Event) => void) | null = null;
  stopped = false;
  disconnected = false;
  connect(): unknown {
    return null;
  }
  disconnect(): void {
    this.disconnected = true;
  }
  start(): void {}
  stop(): void {
    this.stopped = true;
  }
}

class FakeAudioCtx implements AudioContextLike {
  currentTime = 0;
  sampleRate = 48_000;
  state: AudioContextState = "running";
  destination = {};
  closed = false;
  readonly sources: FakeSource[] = [];
  async resume(): Promise<void> {}
  async close(): Promise<void> {
    this.closed = true;
  }
  createBuffer(_ch: number, length: number, sampleRate: number): AudioBufferLike {
    const data = new Float32Array(length);
    return { duration: length / sampleRate, length, sampleRate, getChannelData: () => data };
  }
  createBufferSource(): AudioBufferSourceNodeLike {
    const s = new FakeSource();
    this.sources.push(s);
    return s;
  }
}

class FakeWS implements WebSocketLike {
  readonly url: string;
  readyState = 0;
  binaryType: BinaryType = "blob";
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;
  readonly sentText: string[] = [];
  readonly sentBinary: Uint8Array[] = [];
  closed = false;

  constructor(url: string) {
    this.url = url;
  }

  send(data: string | ArrayBufferLike | Blob | ArrayBufferView): void {
    if (typeof data === "string") this.sentText.push(data);
    else if (data instanceof Uint8Array) this.sentBinary.push(data.slice());
  }

  close(): void {
    this.readyState = 3;
    this.closed = true;
  }

  emitOpen(): void {
    this.readyState = WS_OPEN;
    this.onopen?.(new Event("open"));
  }

  emitJson(payload: unknown): void {
    this.onmessage?.(new MessageEvent("message", { data: JSON.stringify(payload) }));
  }

  emitBinary(bytes: Uint8Array): void {
    const ab = bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
    this.onmessage?.(new MessageEvent("message", { data: ab }));
  }

  emitClose(code: number, reason = ""): void {
    this.readyState = 3;
    this.onclose?.(new CloseEvent("close", { code, reason }));
  }
}

function installFakeBrowserCall(opts: {
  fetch?: (input: string, init?: RequestInit) => Promise<Response>;
} = {}) {
  const sockets: FakeWS[] = [];
  const audioCtxs: FakeAudioCtx[] = [];
  let micCallbacks: MicCaptureCallbacks | null = null;
  let micMuted = false;
  let micStopped = false;

  setBrowserPlanningCallFactories({
    createWebSocket: (url) => {
      const ws = new FakeWS(url);
      sockets.push(ws);
      return ws;
    },
    createAudioContext: () => {
      const ctx = new FakeAudioCtx();
      audioCtxs.push(ctx);
      return ctx;
    },
    createMicCapture: async (cb): Promise<MicCaptureSession> => {
      micCallbacks = cb;
      micMuted = false;
      micStopped = false;
      return {
        setMuted: (m) => {
          micMuted = m;
        },
        stop: () => {
          micStopped = true;
        },
      };
    },
    fetch: opts.fetch,
  });

  const openNextWs = async (prevCount: number) => {
    await waitFor(() => expect(sockets.length).toBeGreaterThan(prevCount));
    act(() => {
      sockets[sockets.length - 1]!.emitOpen();
    });
  };

  return {
    sockets,
    openNextWs,
    latestWs: () => sockets[sockets.length - 1],
    latestAudioCtx: () => audioCtxs[audioCtxs.length - 1],
    emitLevel: (level: number) => micCallbacks?.onLevel(level),
    emitFrame: (frame = new Uint8Array(1024)) => micCallbacks?.onPcmFrame(frame),
    isMicMuted: () => micMuted,
    isMicStopped: () => micStopped,
  };
}

const MINUTE = 60 * 1000;
const recent = () => thread("t-recent", "Harbour heist prep", new Date(Date.now() - MINUTE));
const answered = () => [
  message("m-a", "user", "What did the players learn at the lighthouse?"),
  message("m-b", "assistant", "They learned the keeper is a smuggler."),
];

afterEach(() => {
  setBrowserPlanningCallFactories(null);
  vi.useRealTimers();
  resetPlanningStreams();
  sessionStorage.clear();
});

describe("PlanningCallBar: Live Browser Planning Call (ADR-0079)", () => {
  it("starts a Browser Planning Call with 1 click even when NO Discord server is linked", async () => {
    const fake = installFakeBrowserCall();
    const chat = mockChat({
      threads: [recent()],
      messages: { "t-recent": answered() },
      planningCall: {
        available: true,
        // No Discord server linked: listSessionVoiceChannels fails with FailedPrecondition.
        channelsError: new ConnectError("no Discord server is linked", Code.FailedPrecondition),
      },
    });
    renderPanel(chat);

    fireEvent.click(await screen.findByRole("button", { name: "Talk to the Butler" }));
    const dialog = await screen.findByRole("dialog", { name: "Start a voice call" });

    // Browser is selected by default and ready immediately with 1 click.
    const browserRadio = within(dialog).getByRole("radio", { name: /In browser \(mic\)/i });
    const discordRadio = within(dialog).getByRole("radio", { name: /Discord voice channel/i });
    expect(browserRadio).toHaveAttribute("aria-checked", "true");
    expect(discordRadio).toBeDisabled();

    const startConfirm = within(dialog).getByRole("button", { name: "Start call" });
    expect(startConfirm).toBeEnabled();
    fireEvent.click(startConfirm);

    // WebSocket handshake completes before dialog closes, then the active Browser Call Bar shows Connecting state.
    await fake.openNextWs(0);
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(screen.getByText("Browser")).toBeInTheDocument();
    expect(screen.getByText("Connecting…")).toBeInTheDocument();
    expect(fake.latestWs().url).toContain(
      `/api/v1/planning-calls/ws?campaign=${CAMPAIGN_ID}&thread=t-recent`,
    );

    // Server sends ready + listening state.
    act(() => {
      fake.latestWs().emitJson({
        type: "ready",
        thread_id: "t-recent",
        butler_name: "Archivist",
        input_sample_rate: 16000,
        output_sample_rate: 24000,
      });
      fake.latestWs().emitJson({ type: "state", state: "listening" });
    });

    expect(screen.getByText("Archivist")).toBeInTheDocument();
    expect(screen.getByText("Listening")).toBeInTheDocument();
    // Sending typed messages is paused while the browser call runs on this thread.
    expect(screen.getByRole("button", { name: "Send" })).toBeDisabled();
  });

  it("allows switching cleanly between Browser and Discord transports when Discord IS linked", async () => {
    installFakeBrowserCall();
    const chat = mockChat({
      threads: [recent()],
      messages: { "t-recent": answered() },
      planningCall: {
        available: true,
        channels: [
          { id: "111", name: "The Tavern" },
          { id: "222", name: "The Library" },
        ],
        defaultChannelId: "111",
      },
    });
    renderPanel(chat);

    fireEvent.click(await screen.findByRole("button", { name: "Talk to the Butler" }));
    const dialog = await screen.findByRole("dialog", { name: "Start a voice call" });

    const browserRadio = within(dialog).getByRole("radio", { name: /In browser \(mic\)/i });
    const discordRadio = within(dialog).getByRole("radio", { name: /Discord voice channel/i });
    expect(browserRadio).toHaveAttribute("aria-checked", "true");
    expect(discordRadio).toBeEnabled();
    expect(within(dialog).queryByRole("combobox", { name: "Voice channel" })).not.toBeInTheDocument();

    // Switch to Discord -> shows voice channel selector and open-to-all switch.
    fireEvent.click(discordRadio);
    expect(discordRadio).toHaveAttribute("aria-checked", "true");
    expect(await within(dialog).findByRole("combobox", { name: "Voice channel" })).toHaveTextContent(
      "The Tavern",
    );
    expect(
      within(dialog).getByRole("switch", { name: "Let everyone in the channel talk to the Butler" }),
    ).toBeInTheDocument();

    // Switch back to Browser -> hides Discord options and keeps Start enabled.
    fireEvent.click(browserRadio);
    expect(browserRadio).toHaveAttribute("aria-checked", "true");
    expect(within(dialog).queryByRole("combobox", { name: "Voice channel" })).not.toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "Start call" })).toBeEnabled();
  });

  it("supports Mute/Unmute via button and M shortcut, manual Barge-in while answering, live thread refresh on final transcript, and clean hangup", async () => {
    const fake = installFakeBrowserCall();
    const chat = mockChat({
      threads: [recent()],
      messages: { "t-recent": answered() },
      planningCall: { available: true, channels: [] },
    });
    renderPanel(chat);

    fireEvent.click(await screen.findByRole("button", { name: "Talk to the Butler" }));
    const dialog = await screen.findByRole("dialog", { name: "Start a voice call" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Start call" }));
    await fake.openNextWs(0);
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

    act(() => {
      fake.latestWs().emitJson({
        type: "ready",
        thread_id: "t-recent",
        butler_name: "Archivist",
        input_sample_rate: 16000,
        output_sample_rate: 24000,
      });
      fake.latestWs().emitJson({ type: "state", state: "listening" });
      fake.emitLevel(0.75);
    });

    // Mic level meter reflects live level.
    expect(screen.getByRole("meter", { name: "Microphone level" })).toHaveAttribute(
      "aria-valuenow",
      "75",
    );

    // Mute via button.
    const muteBtn = screen.getByRole("button", { name: "Mute microphone (M)" });
    expect(muteBtn).toHaveAttribute("aria-pressed", "false");
    fireEvent.click(muteBtn);

    expect(fake.isMicMuted()).toBe(true);
    expect(fake.latestWs().sentText.map((s) => JSON.parse(s))).toContainEqual({
      type: "mute",
      muted: true,
    });
    const unmuteBtn = screen.getByRole("button", { name: "Unmute microphone (M)" });
    expect(unmuteBtn).toHaveAttribute("aria-pressed", "true");
    expect(screen.getByRole("meter", { name: "Microphone level" })).toHaveAttribute(
      "aria-valuenow",
      "0",
    );

    // Pressing `m` inside the composer textarea does NOT toggle mute.
    const composer = screen.getByRole("textbox", { name: "Message to the Butler" });
    fireEvent.keyDown(composer, { key: "m" });
    expect(fake.isMicMuted()).toBe(true);

    // Pressing `m` outside inputs DOES toggle mute back off.
    fireEvent.keyDown(window, { key: "m" });
    expect(fake.isMicMuted()).toBe(false);
    expect(fake.latestWs().sentText.map((s) => JSON.parse(s))).toContainEqual({
      type: "mute",
      muted: false,
    });

    // Final transcript triggers live PlanningPanel thread refresh!
    const readsBefore = chat.calls.get;
    chat.speak("t-recent", "user", "Who guards the harbour gate?");
    act(() => {
      fake.latestWs().emitJson({
        type: "transcript",
        role: "user",
        text: "Who guards the harbour gate?",
        final: true,
      });
    });
    await waitFor(() => expect(chat.calls.get).toBeGreaterThan(readsBefore));
    expect(await screen.findByText("Who guards the harbour gate?", { selector: ".gx-planning__bubble" })).toBeInTheDocument();

    // Butler starts answering -> Stop speaking (barge-in) button appears!
    expect(screen.queryByRole("button", { name: "Interrupt the Butler" })).not.toBeInTheDocument();
    act(() => {
      fake.latestWs().emitJson({ type: "state", state: "answering" });
      fake.latestWs().emitJson({ type: "audio_start", turn_id: "turn-1", sample_rate: 24000, channels: 1 });
      fake.latestWs().emitBinary(new Uint8Array(2400 * 2));
    });
    expect(screen.getByText("Answering")).toBeInTheDocument();
    const interruptBtn = screen.getByRole("button", { name: "Interrupt the Butler" });
    fireEvent.click(interruptBtn);

    expect(fake.latestWs().sentText.map((s) => JSON.parse(s))).toContainEqual({ type: "barge_in" });
    expect(fake.latestAudioCtx().sources[0].stopped).toBe(true);

    // Hang up cleanly.
    fireEvent.click(screen.getByRole("button", { name: "End call" }));
    expect(fake.latestWs().sentText.map((s) => JSON.parse(s))).toContainEqual({ type: "stop" });
    expect(fake.isMicStopped()).toBe(true);
    expect(fake.latestAudioCtx().closed).toBe(true);
    expect(await screen.findByText("Call ended.")).toBeInTheDocument();
    expect(await screen.findByRole("button", { name: "Talk to the Butler" })).toBeEnabled();
  });

  it("shows an active Browser Planning Call running in another tab and allows stopping it via StopPlanningCall", async () => {
    const chat = mockChat({
      threads: [recent()],
      messages: { "t-recent": answered() },
      planningCall: {
        available: true,
        call: planningCall({
          voiceChannelId: "browser",
          state: PlanningCallState.LIVE,
        }),
      },
    });
    renderPanel(chat);

    expect(await screen.findByText("Browser")).toBeInTheDocument();
    expect(screen.getByText("In a browser call (active in another tab)")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "End call" }));
    await waitFor(() => expect(chat.callStops).toHaveLength(1));
    expect(chat.callStops[0]).toMatchObject({ campaignId: CAMPAIGN_ID });
  });

  it("shows localized 409 conflict and server-ended (spend_cap) notices in the bar", async () => {
    // First attempt: pre-open 1006 refusal with 409 voice_session_active keeps StartCallDialog open with localized error!
    const fake409 = installFakeBrowserCall({
      fetch: vi.fn(async () =>
        new Response(
          JSON.stringify({ code: "voice_session_active", message: "a voice session is already running" }),
          { status: 409, headers: { "Content-Type": "application/json" } },
        ),
      ),
    });
    const chat = mockChat({
      threads: [recent()],
      messages: { "t-recent": answered() },
      planningCall: { available: true, channels: [] },
    });
    renderPanel(chat);

    fireEvent.click(await screen.findByRole("button", { name: "Talk to the Butler" }));
    let dialog = await screen.findByRole("dialog", { name: "Start a voice call" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Start call" }));
    await waitFor(() => expect(fake409.sockets.length).toBe(1));
    act(() => {
      fake409.latestWs().emitClose(1006, "");
    });

    expect(await within(dialog).findByRole("alert")).toHaveTextContent(
      "Another voice session or planning call is already active. End it first.",
    );
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

    // Second attempt: server ends call on spend_cap after opening.
    const fake = installFakeBrowserCall();
    fireEvent.click(screen.getByRole("button", { name: "Talk to the Butler" }));
    dialog = await screen.findByRole("dialog", { name: "Start a voice call" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Start call" }));
    await fake.openNextWs(0);
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

    act(() => {
      fake.latestWs().emitJson({ type: "ready", thread_id: "t-recent", butler_name: "Butler" });
      fake.latestWs().emitJson({ type: "ended", reason: "spend_cap" });
    });

    expect(
      await screen.findByText("Call ended: the estimated spend reached your spending limit."),
    ).toBeInTheDocument();
  });

  it("shows microphone permission denied inside StartCallDialog and clears on Cancel", async () => {
    setBrowserPlanningCallFactories({
      createAudioContext: () => new FakeAudioCtx(),
      createWebSocket: (url) => new FakeWS(url),
      createMicCapture: async () => {
        throw new VoiceRecorderError("permission_denied", "denied");
      },
    });
    const chat = mockChat({
      threads: [recent()],
      messages: { "t-recent": answered() },
      planningCall: { available: true, channels: [] },
    });
    renderPanel(chat);

    fireEvent.click(await screen.findByRole("button", { name: "Talk to the Butler" }));
    const dialog = await screen.findByRole("dialog", { name: "Start a voice call" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Start call" }));

    expect(await within(dialog).findByRole("alert")).toHaveTextContent(
      /Microphone access was denied/,
    );

    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("renders browser planning call controls in German", async () => {
    localStorage.setItem("gx-lang", "de");
    try {
      const fake = installFakeBrowserCall();
      const chat = mockChat({
        threads: [recent()],
        messages: { "t-recent": answered() },
        planningCall: { available: true, channels: [] },
      });
      renderPanel(chat);

      fireEvent.click(await screen.findByRole("button", { name: "Mit dem Butler sprechen" }));
      const dialog = await screen.findByRole("dialog", { name: "Sprachanruf starten" });
      expect(
        within(dialog).getByRole("radio", { name: /Im Browser \(Mikrofon\)/i }),
      ).toHaveAttribute("aria-checked", "true");
      fireEvent.click(within(dialog).getByRole("button", { name: "Anruf starten" }));
      await fake.openNextWs(0);
      await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

      act(() => {
        fake.latestWs().emitJson({ type: "ready", thread_id: "t-recent", butler_name: "Butler" });
        fake.latestWs().emitJson({ type: "state", state: "answering" });
      });

      expect(screen.getByText("Antwortet")).toBeInTheDocument();
      expect(screen.getByRole("button", { name: "Mikrofon stummschalten (M)" })).toBeInTheDocument();
      expect(screen.getByRole("button", { name: "Den Butler unterbrechen" })).toBeInTheDocument();
    } finally {
      localStorage.removeItem("gx-lang");
    }
  });
});

import { afterEach, describe, expect, it, vi } from "vitest";

import { VoiceRecorderError } from "./audioRecorder";
import {
  BROWSER_CALL_FRAME_BYTES,
  BROWSER_CALL_FRAME_SAMPLES,
  BROWSER_CALL_KEEPALIVE_MS,
  BROWSER_CALL_SCHEDULE_LEAD_SEC,
  BrowserPlanningCallClient,
  PcmFrameChunker,
  PcmStreamPlayer,
  WS_OPEN,
  buildBrowserPlanningCallUrl,
  pcm16LeToFloat32,
  type AudioBufferLike,
  type AudioBufferSourceNodeLike,
  type AudioContextLike,
  type BrowserCallActivity,
  type BrowserCallEnded,
  type BrowserCallError,
  type BrowserCallStatus,
  type BrowserCallTranscript,
  type MicCaptureCallbacks,
  type MicCaptureSession,
  type WebSocketLike,
} from "./browserPlanningCall";

// ── Deterministic fakes for Web Audio, WebSocket, and Mic capture ────────────

interface FakeSourceNode extends AudioBufferSourceNodeLike {
  startedAt: number | null;
  stopped: boolean;
  disconnected: boolean;
  triggerEnded: () => void;
}

class FakeAudioContext implements AudioContextLike {
  currentTime = 1.0;
  sampleRate = 48_000;
  state: AudioContextState = "suspended";
  destination = { kind: "destination" };
  resumeCount = 0;
  closed = false;
  readonly sources: FakeSourceNode[] = [];

  async resume(): Promise<void> {
    this.resumeCount++;
    this.state = "running";
  }

  async close(): Promise<void> {
    this.closed = true;
    this.state = "closed";
  }

  createBuffer(_channels: number, length: number, sampleRate: number): AudioBufferLike {
    const data = new Float32Array(length);
    return {
      duration: length / sampleRate,
      length,
      sampleRate,
      getChannelData: () => data,
    };
  }

  createBufferSource(): FakeSourceNode {
    const node: FakeSourceNode = {
      buffer: null,
      onended: null,
      startedAt: null,
      stopped: false,
      disconnected: false,
      connect: () => this.destination,
      disconnect: () => {
        node.disconnected = true;
      },
      start: (when = 0) => {
        node.startedAt = when;
      },
      stop: () => {
        node.stopped = true;
      },
      triggerEnded: () => {
        node.onended?.call(node);
      },
    };
    this.sources.push(node);
    return node;
  }
}

class FakeWebSocket implements WebSocketLike {
  readonly url: string;
  readyState = 0;
  binaryType: BinaryType = "blob";
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  readonly sentText: string[] = [];
  readonly sentBinary: Uint8Array[] = [];
  closedWith: { code?: number; reason?: string } | null = null;

  constructor(url: string) {
    this.url = url;
  }

  send(data: string | ArrayBufferLike | Blob | ArrayBufferView): void {
    if (typeof data === "string") {
      this.sentText.push(data);
    } else if (data instanceof Uint8Array) {
      this.sentBinary.push(data.slice());
    } else if (ArrayBuffer.isView(data)) {
      this.sentBinary.push(new Uint8Array(data.buffer, data.byteOffset, data.byteLength).slice());
    } else if (data instanceof ArrayBuffer) {
      this.sentBinary.push(new Uint8Array(data).slice());
    }
  }

  close(code?: number, reason?: string): void {
    this.readyState = 3;
    this.closedWith = { code, reason };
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

  emitClose(code = 1006, reason = ""): void {
    this.readyState = 3;
    this.onclose?.({ code, reason } as CloseEvent);
  }
}

function makePcm16Bytes(samples: number[]): Uint8Array {
  const buf = new Uint8Array(samples.length * 2);
  const view = new DataView(buf.buffer);
  for (let i = 0; i < samples.length; i++) {
    view.setInt16(i * 2, samples[i], true);
  }
  return buf;
}

afterEach(() => {
  vi.useRealTimers();
});

describe("buildBrowserPlanningCallUrl", () => {
  it("builds ws:// and wss:// same-origin URLs with encoded query parameters", () => {
    expect(
      buildBrowserPlanningCallUrl("camp/1", "thread 2&3", {
        protocol: "http:",
        host: "localhost:5173",
      }),
    ).toBe("ws://localhost:5173/api/v1/planning-calls/ws?campaign=camp%2F1&thread=thread%202%263");

    expect(
      buildBrowserPlanningCallUrl("c-1", "t-1", {
        protocol: "https:",
        host: "glyphoxa.example",
      }),
    ).toBe("wss://glyphoxa.example/api/v1/planning-calls/ws?campaign=c-1&thread=t-1");
  });
});

describe("PcmFrameChunker", () => {
  it("buffers arbitrary resampled chunks into exact 512-sample (1024-byte) frames", () => {
    const chunker = new PcmFrameChunker(BROWSER_CALL_FRAME_BYTES);
    expect(BROWSER_CALL_FRAME_SAMPLES).toBe(512);
    expect(BROWSER_CALL_FRAME_BYTES).toBe(1024);

    // Feed 300 + 300 + 500 = 1100 bytes => 1 exact 1024-byte frame + 76 leftover bytes.
    const a = new Uint8Array(300).fill(1);
    const b = new Uint8Array(300).fill(2);
    const c = new Uint8Array(500).fill(3);

    expect(chunker.push(a)).toHaveLength(0);
    expect(chunker.push(b)).toHaveLength(0);
    const first = chunker.push(c);
    expect(first).toHaveLength(1);
    expect(first[0].byteLength).toBe(1024);
    expect(first[0][0]).toBe(1);
    expect(first[0][300]).toBe(2);
    expect(first[0][600]).toBe(3);

    // Feed 948 + 1024 = 1972 bytes => 2 exact 1024-byte frames (76 + 948 = 1024, plus 1024).
    const d = new Uint8Array(948 + 1024).fill(4);
    const next = chunker.push(d);
    expect(next).toHaveLength(2);
    expect(next[0].byteLength).toBe(1024);
    expect(next[0][0]).toBe(3);
    expect(next[0][75]).toBe(3);
    expect(next[0][76]).toBe(4);
    expect(next[1].byteLength).toBe(1024);
    expect(next[1][0]).toBe(4);
  });

  it("drops partial buffered bytes on reset()", () => {
    const chunker = new PcmFrameChunker(1024);
    expect(chunker.push(new Uint8Array(500).fill(9))).toHaveLength(0);
    chunker.reset();
    expect(chunker.push(new Uint8Array(600).fill(7))).toHaveLength(0);
    const frames = chunker.push(new Uint8Array(424).fill(8));
    expect(frames).toHaveLength(1);
    expect(frames[0][0]).toBe(7);
    expect(frames[0][600]).toBe(8);
  });
});

describe("PcmStreamPlayer", () => {
  it("decodes signed int16 LE PCM to Float32 accurately", () => {
    const bytes = makePcm16Bytes([-32768, 0, 16384, 32767]);
    const floats = pcm16LeToFloat32(bytes);
    expect(floats.length).toBe(4);
    expect(floats[0]).toBeCloseTo(-1, 5);
    expect(floats[1]).toBe(0);
    expect(floats[2]).toBeCloseTo(16384 / 32767, 4);
    expect(floats[3]).toBeCloseTo(1, 5);
  });

  it("schedules consecutive PCM chunks gaplessly back-to-back at the active sample rate", () => {
    const ctx = new FakeAudioContext();
    ctx.currentTime = 2.0;
    const player = new PcmStreamPlayer(ctx, { sampleRate: 24_000 });

    // Each chunk is 2400 samples @ 24 kHz = 0.1s duration.
    const chunkA = new Uint8Array(2400 * 2);
    const chunkB = new Uint8Array(2400 * 2);
    const chunkC = new Uint8Array(4800 * 2); // 0.2s

    player.enqueue(chunkA);
    player.enqueue(chunkB);
    player.enqueue(chunkC);

    expect(ctx.sources).toHaveLength(3);
    expect(player.activeCount).toBe(3);

    const t0 = 2.0 + BROWSER_CALL_SCHEDULE_LEAD_SEC;
    expect(ctx.sources[0].startedAt).toBeCloseTo(t0, 6);
    expect(ctx.sources[1].startedAt).toBeCloseTo(t0 + 0.1, 6);
    expect(ctx.sources[2].startedAt).toBeCloseTo(t0 + 0.2, 6);
    expect(ctx.sources[0].buffer?.sampleRate).toBe(24_000);

    // When a node finishes naturally, it removes itself and disconnects.
    ctx.sources[0].triggerEnded();
    expect(ctx.sources[0].disconnected).toBe(true);
    expect(player.activeCount).toBe(2);
  });

  it("immediately stops & disconnects all active AudioBufferSourceNodes and resets playhead on flush()", () => {
    const ctx = new FakeAudioContext();
    ctx.currentTime = 5.0;
    const player = new PcmStreamPlayer(ctx, { sampleRate: 24_000 });

    player.enqueue(new Uint8Array(2400 * 2));
    player.enqueue(new Uint8Array(2400 * 2));
    expect(player.activeCount).toBe(2);

    player.flush();
    expect(player.activeCount).toBe(0);
    expect(ctx.sources[0].stopped).toBe(true);
    expect(ctx.sources[0].disconnected).toBe(true);
    expect(ctx.sources[1].stopped).toBe(true);
    expect(ctx.sources[1].disconnected).toBe(true);

    // After flush, the next chunk schedules relative to currentTime + leadSec (not the old future playhead).
    ctx.currentTime = 5.05;
    player.enqueue(new Uint8Array(2400 * 2));
    expect(ctx.sources[2].startedAt).toBeCloseTo(5.05 + BROWSER_CALL_SCHEDULE_LEAD_SEC, 6);
  });
});

describe("BrowserPlanningCallClient", () => {
  function setupClient(
    opts: {
      micError?: Error;
      keepaliveMs?: number;
      fetch?: (input: string, init?: RequestInit) => Promise<Response>;
    } = {},
  ) {
    let ws!: FakeWebSocket;
    let audioCtx!: FakeAudioContext;
    let micCallbacks!: MicCaptureCallbacks;
    let micMuted = false;
    let micStopped = false;

    const statuses: BrowserCallStatus[] = [];
    const activities: BrowserCallActivity[] = [];
    const transcripts: BrowserCallTranscript[] = [];
    const levels: number[] = [];
    const mutedChanges: boolean[] = [];
    const endedEvents: BrowserCallEnded[] = [];
    const errors: BrowserCallError[] = [];
    const readyInfos: Array<{
      threadId: string;
      butlerName: string;
      inputSampleRate: number;
      outputSampleRate: number;
    }> = [];

    const client = new BrowserPlanningCallClient({
      campaignId: "c-1",
      threadId: "t-1",
      keepaliveMs: opts.keepaliveMs ?? BROWSER_CALL_KEEPALIVE_MS,
      location: { protocol: "https:", host: "table.example" },
      callbacks: {
        onStatusChange: (s) => statuses.push(s),
        onActivityChange: (a) => activities.push(a),
        onReady: (info) => readyInfos.push(info),
        onTranscript: (tr) => transcripts.push(tr),
        onLevel: (lv) => levels.push(lv),
        onMutedChange: (m) => mutedChanges.push(m),
        onEnded: (e) => endedEvents.push(e),
        onError: (e) => errors.push(e),
      },
      factories: {
        createWebSocket: (url) => {
          ws = new FakeWebSocket(url);
          return ws;
        },
        createAudioContext: () => {
          audioCtx = new FakeAudioContext();
          return audioCtx;
        },
        createMicCapture: async (cb): Promise<MicCaptureSession> => {
          if (opts.micError) throw opts.micError;
          micCallbacks = cb;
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
      },
    });

    const startAndOpen = async () => {
      const p = client.start();
      await Promise.resolve();
      ws.emitOpen();
      await p;
    };

    return {
      client,
      startAndOpen,
      getWs: () => ws,
      getAudioCtx: () => audioCtx,
      getMicCallbacks: () => micCallbacks,
      isMicMuted: () => micMuted,
      isMicStopped: () => micStopped,
      statuses,
      activities,
      transcripts,
      levels,
      mutedChanges,
      endedEvents,
      errors,
      readyInfos,
    };
  }

  it("streams 512-sample binary frames only after ready, handles state/audio/transcript, and flushes playback on barge_in", async () => {
    const h = setupClient();
    const startPromise = h.client.start();
    await Promise.resolve();

    expect(h.client.currentStatus).toBe("connecting");
    expect(h.getAudioCtx().resumeCount).toBe(1);
    expect(h.getWs().url).toBe(
      "wss://table.example/api/v1/planning-calls/ws?campaign=c-1&thread=t-1",
    );
    expect(h.getWs().binaryType).toBe("arraybuffer");

    h.getWs().emitOpen();
    await startPromise;

    // Frames emitted while still "connecting" (before server ready) are NOT sent yet.
    const frame = new Uint8Array(BROWSER_CALL_FRAME_BYTES).fill(0x2a);
    h.getMicCallbacks().onPcmFrame(frame);
    expect(h.getWs().sentBinary).toHaveLength(0);

    h.getWs().emitJson({
      type: "ready",
      thread_id: "t-1",
      butler_name: "Archivist",
      input_sample_rate: 16000,
      output_sample_rate: 24000,
    });

    expect(h.client.currentStatus).toBe("active");
    expect(h.readyInfos).toEqual([
      {
        threadId: "t-1",
        butlerName: "Archivist",
        inputSampleRate: 16000,
        outputSampleRate: 24000,
      },
    ]);

    // Mic emits 512-sample (1024-byte) frames -> sent as binary frames on WS.
    h.getMicCallbacks().onLevel(0.6);
    h.getMicCallbacks().onPcmFrame(frame);
    expect(h.getWs().sentBinary).toHaveLength(1);
    expect(h.getWs().sentBinary[0].byteLength).toBe(1024);
    expect(h.levels).toContain(0.6);

    // State & transcript events.
    h.getWs().emitJson({ type: "state", state: "listening" });
    h.getWs().emitJson({ type: "transcript", role: "user", text: "Recap the docks", final: true });
    h.getWs().emitJson({ type: "state", state: "thinking" });
    h.getWs().emitJson({ type: "state", state: "answering" });
    expect(h.activities).toEqual(["listening", "thinking", "answering"]);
    expect(h.transcripts).toEqual([{ role: "user", text: "Recap the docks", final: true }]);

    // Server starts audio at a custom sample_rate (22050) and streams two PCM chunks.
    h.getWs().emitJson({ type: "audio_start", turn_id: "turn-1", sample_rate: 22050, channels: 1 });
    h.getWs().emitBinary(new Uint8Array(2205 * 2));
    h.getWs().emitBinary(new Uint8Array(2205 * 2));
    expect(h.getAudioCtx().sources).toHaveLength(2);
    expect(h.getAudioCtx().sources[0].buffer?.sampleRate).toBe(22050);

    // Server barge_in immediately stops & disconnects all scheduled nodes!
    h.getWs().emitJson({ type: "barge_in", turn_id: "turn-1" });
    expect(h.getAudioCtx().sources[0].stopped).toBe(true);
    expect(h.getAudioCtx().sources[0].disconnected).toBe(true);
    expect(h.getAudioCtx().sources[1].stopped).toBe(true);
    expect(h.getAudioCtx().sources[1].disconnected).toBe(true);

    // Manual barge_in sends {"type":"barge_in"} AND flushes local audio.
    h.getWs().emitBinary(new Uint8Array(2205 * 2));
    h.client.bargeIn();
    expect(h.getAudioCtx().sources[2].stopped).toBe(true);
    expect(h.getWs().sentText.map((s) => JSON.parse(s))).toContainEqual({ type: "barge_in" });
  });

  it("drops mic frames and sends mute/unmute control messages without closing the call", async () => {
    const h = setupClient();
    await h.startAndOpen();
    h.getWs().emitJson({ type: "ready", thread_id: "t-1", butler_name: "Butler" });

    h.client.setMuted(true);
    expect(h.client.isMuted).toBe(true);
    expect(h.isMicMuted()).toBe(true);
    expect(h.mutedChanges).toEqual([true]);
    expect(h.getWs().sentText.map((s) => JSON.parse(s))).toEqual([{ type: "mute", muted: true }]);

    // Frames emitted while muted are dropped cleanly and level reports 0.
    h.getMicCallbacks().onPcmFrame(new Uint8Array(1024));
    h.getMicCallbacks().onLevel(0.8);
    expect(h.getWs().sentBinary).toHaveLength(0);
    expect(h.levels[h.levels.length - 1]).toBe(0);

    // Unmuting resumes sending frames.
    h.client.setMuted(false);
    expect(h.client.isMuted).toBe(false);
    expect(h.isMicMuted()).toBe(false);
    expect(h.getWs().sentText.map((s) => JSON.parse(s))).toEqual([
      { type: "mute", muted: true },
      { type: "mute", muted: false },
    ]);
    h.getMicCallbacks().onPcmFrame(new Uint8Array(1024));
    expect(h.getWs().sentBinary).toHaveLength(1);
  });

  it("sends keepalive ping every 25s and resets the timer on incoming traffic", async () => {
    vi.useFakeTimers();
    const h = setupClient({ keepaliveMs: 25_000 });
    await h.startAndOpen();

    // Advance 20s then receive traffic -> timer resets, no ping yet.
    await vi.advanceTimersByTimeAsync(20_000);
    expect(h.getWs().sentText).toHaveLength(0);
    h.getWs().emitJson({ type: "state", state: "listening" });

    // Another 20s -> still no ping.
    await vi.advanceTimersByTimeAsync(20_000);
    expect(h.getWs().sentText).toHaveLength(0);

    // 5 more seconds (25s since last traffic) -> ping sent!
    await vi.advanceTimersByTimeAsync(5_000);
    expect(h.getWs().sentText.map((s) => JSON.parse(s))).toEqual([{ type: "ping" }]);

    // Pong arrives -> next ping waits another 25s.
    h.getWs().emitJson({ type: "pong" });
    await vi.advanceTimersByTimeAsync(24_999);
    expect(h.getWs().sentText).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(h.getWs().sentText).toHaveLength(2);
  });

  it.each(["idle_no_audio", "spend_cap", "stopped"] as const)(
    "handles server ended reason %s with complete teardown of WS, mic, and AudioContext",
    async (reason) => {
      const h = setupClient();
      await h.startAndOpen();
      h.getWs().emitJson({ type: "ready", thread_id: "t-1", butler_name: "Butler" });
      h.getWs().emitBinary(new Uint8Array(2400 * 2));

      h.getWs().emitJson({ type: "ended", reason, message: `ended: ${reason}` });

      expect(h.client.currentStatus).toBe("idle");
      expect(h.endedEvents).toEqual([{ reason, message: `ended: ${reason}` }]);
      expect(h.isMicStopped()).toBe(true);
      expect(h.getAudioCtx().closed).toBe(true);
      expect(h.getAudioCtx().sources[0].stopped).toBe(true);
      expect(h.getWs().closedWith?.code).toBe(1000);
      expect(h.errors).toHaveLength(0);
    },
  );

  it("handles 409 voice-presence conflict and unexpected close cleanly", async () => {
    const h = setupClient();
    await h.startAndOpen();
    h.getWs().emitJson({
      type: "error",
      code: "conflict",
      message: "409 another planning call is active",
    });

    expect(h.client.currentStatus).toBe("error");
    expect(h.errors).toEqual([
      {
        code: "conflict",
        serverCode: "conflict",
        message: "409 another planning call is active",
      },
    ]);
    expect(h.isMicStopped()).toBe(true);
    expect(h.getAudioCtx().closed).toBe(true);

    // Unexpected close with 4009 also classifies as conflict.
    const h2 = setupClient();
    await h2.startAndOpen();
    h2.getWs().emitClose(4009, "conflict");
    expect(h2.client.currentStatus).toBe("error");
    expect(h2.errors[0].code).toBe("conflict");
    expect(h2.isMicStopped()).toBe(true);
    expect(h2.getAudioCtx().closed).toBe(true);
  });

  it("recovers exact HTTP 409/402/412/403 refusal on pre-open 1006 close via diagnostic fetch", async () => {
    const cases: Array<{ status: number; code: string; message: string; expected: BrowserCallError["code"] }> = [
      { status: 409, code: "voice_session_active", message: "a voice session is already running", expected: "conflict" },
      { status: 402, code: "allowance_exhausted", message: "allowance used up", expected: "allowance_exhausted" },
      { status: 412, code: "key_required", message: "missing API key", expected: "not_configured" },
      { status: 403, code: "thread_guest_owned", message: "guest thread", expected: "forbidden" },
    ];

    for (const tc of cases) {
      const h = setupClient({
        fetch: vi.fn(async () =>
          new Response(JSON.stringify({ code: tc.code, message: tc.message }), {
            status: tc.status,
            headers: { "Content-Type": "application/json" },
          }),
        ),
      });
      const startP = h.client.start();
      await Promise.resolve();
      h.getWs().emitClose(1006, "");
      await expect(startP).rejects.toThrow(tc.message);
      expect(h.client.currentStatus).toBe("error");
      expect(h.errors).toEqual([{ code: tc.expected, serverCode: tc.code, message: tc.message }]);
      expect(h.isMicStopped()).toBe(true);
      expect(h.getAudioCtx().closed).toBe(true);
    }
  });

  it("keeps effective activity answering while local audio plays after server idle, and flushes prior turn on new audio_start", async () => {
    const h = setupClient();
    await h.startAndOpen();
    h.getWs().emitJson({ type: "ready", thread_id: "t-1", butler_name: "Butler" });
    h.getWs().emitJson({ type: "state", state: "answering" });
    h.getWs().emitJson({ type: "audio_start", turn_id: "turn-1", sample_rate: 24000, channels: 1 });
    h.getWs().emitBinary(new Uint8Array(2400 * 2));
    h.getWs().emitJson({ type: "audio_end", turn_id: "turn-1" });
    // Server finished streaming fast and sends state: idle while browser audio is still playing.
    h.getWs().emitJson({ type: "state", state: "idle" });

    expect(h.client.currentActivity).toBe("answering");

    // A new audio_start for turn-2 immediately flushes turn-1's still-playing node!
    h.getWs().emitJson({ type: "audio_start", turn_id: "turn-2", sample_rate: 24000, channels: 1 });
    expect(h.getAudioCtx().sources[0].stopped).toBe(true);
    expect(h.client.currentActivity).toBe("idle");

    // Enqueue turn-2 audio and let its last AudioBufferSourceNode end naturally.
    h.getWs().emitBinary(new Uint8Array(2400 * 2));
    expect(h.client.currentActivity).toBe("answering");
    h.getAudioCtx().sources[1].onended?.(new Event("ended"));
    expect(h.client.currentActivity).toBe("idle");
  });

  it("cleans up playback AudioContext and surfaces permission_denied if mic capture fails", async () => {
    const h = setupClient({
      micError: new VoiceRecorderError("permission_denied", "Permission denied"),
    });
    await expect(h.client.start()).rejects.toThrow("Permission denied");
    expect(h.client.currentStatus).toBe("error");
    expect(h.errors).toEqual([{ code: "permission_denied", message: "Permission denied" }]);
    expect(h.getAudioCtx().closed).toBe(true);
  });

  it("gracefully hangs up on stop() sending stop control frame and releasing all resources", async () => {
    const h = setupClient();
    await h.startAndOpen();
    h.getWs().emitJson({ type: "ready", thread_id: "t-1", butler_name: "Butler" });
    h.getWs().emitBinary(new Uint8Array(2400 * 2));

    h.client.stop();

    expect(h.getWs().sentText.map((s) => JSON.parse(s))).toContainEqual({ type: "stop" });
    expect(h.getWs().closedWith?.code).toBe(1000);
    expect(h.isMicStopped()).toBe(true);
    expect(h.getAudioCtx().closed).toBe(true);
    expect(h.getAudioCtx().sources[0].stopped).toBe(true);
    expect(h.client.currentStatus).toBe("idle");
    expect(h.endedEvents).toEqual([{ reason: "stopped" }]);
    expect(h.errors).toHaveLength(0);
  });
});

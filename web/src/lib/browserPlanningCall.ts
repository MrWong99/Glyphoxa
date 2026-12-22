// Live 1-to-1 Browser Planning Call WebSocket & Web Audio client (ADR-0079).
//
// Streams continuous 16 kHz mono signed-16-bit LE PCM microphone frames
// (512 samples = 32 ms = 1024 bytes) over a same-origin WebSocket and plays
// back the Butler's raw PCM16 response chunks gaplessly via scheduled Web Audio
// `AudioBufferSourceNode`s with instant barge-in flushing.

import {
  StreamingPcmResampler,
  TARGET_SAMPLE_RATE,
  VoiceRecorderError,
  computeRmsLevel,
} from "./audioRecorder";

export const BROWSER_CALL_INPUT_SAMPLE_RATE = TARGET_SAMPLE_RATE;
/** Exact binary frame size sent to the server: 512 samples = 32 ms at 16 kHz. */
export const BROWSER_CALL_FRAME_SAMPLES = 512;
export const BROWSER_CALL_FRAME_BYTES = BROWSER_CALL_FRAME_SAMPLES * 2;
export const BROWSER_CALL_DEFAULT_OUTPUT_SAMPLE_RATE = 24_000;
/** Keepalive ping cadence when no server traffic arrives. */
export const BROWSER_CALL_KEEPALIVE_MS = 25_000;
/** Lead time when starting a fresh playback schedule to avoid underrun clicks. */
export const BROWSER_CALL_SCHEDULE_LEAD_SEC = 0.02;

export type BrowserCallStatus = "idle" | "connecting" | "active" | "ending" | "error";

export type BrowserCallActivity = "idle" | "listening" | "thinking" | "answering";

export type BrowserCallErrorCode =
  | "insecure_context"
  | "unsupported"
  | "permission_denied"
  | "no_device"
  | "device_error"
  | "conflict"
  | "unauthorized"
  | "forbidden"
  | "not_configured"
  | "spend_cap"
  | "allowance_exhausted"
  | "connection_lost"
  | "server_error";

export interface BrowserCallError {
  code: BrowserCallErrorCode;
  serverCode?: string;
  message: string;
}

/** Error rejected by `BrowserPlanningCallClient.start()` on pre-open refusal. */
export class BrowserCallStartError extends Error {
  readonly callError: BrowserCallError;

  constructor(callError: BrowserCallError) {
    super(callError.message);
    this.name = "BrowserCallStartError";
    this.callError = callError;
  }
}

export interface BrowserCallReadyInfo {
  threadId: string;
  butlerName: string;
  inputSampleRate: number;
  outputSampleRate: number;
}

export interface BrowserCallTranscript {
  role: "user" | "assistant";
  text: string;
  final: boolean;
}

export interface BrowserCallEnded {
  reason: string;
  message?: string;
}

export type BrowserCallClientMessage =
  | { type: "mute"; muted: boolean }
  | { type: "barge_in" }
  | { type: "stop" }
  | { type: "ping" };

export type BrowserCallServerEvent =
  | {
      type: "ready";
      thread_id?: string;
      butler_name?: string;
      input_sample_rate?: number;
      output_sample_rate?: number;
    }
  | { type: "state"; state: BrowserCallActivity }
  | { type: "audio_start"; turn_id?: string; sample_rate?: number; channels?: number }
  | { type: "audio_end"; turn_id?: string }
  | { type: "barge_in"; turn_id?: string }
  | { type: "transcript"; role: "user" | "assistant"; text: string; final: boolean }
  | { type: "ended"; reason?: string; message?: string }
  | { type: "error"; code?: string; message?: string }
  | { type: "pong" };

// ── Minimal structural interfaces for deterministic unit testing ─────────────

export interface AudioBufferLike {
  readonly duration: number;
  readonly length: number;
  readonly sampleRate: number;
  getChannelData(channel: number): Float32Array;
}

export interface AudioBufferSourceNodeLike {
  buffer: AudioBufferLike | null;
  onended: ((this: unknown, ev?: Event) => void) | null;
  connect(destination: unknown): unknown;
  disconnect(): void;
  start(when?: number): void;
  stop(when?: number): void;
}

export interface AudioContextLike {
  readonly currentTime: number;
  readonly sampleRate: number;
  readonly state: AudioContextState;
  readonly destination: unknown;
  resume(): Promise<void>;
  close(): Promise<void>;
  createBuffer(numberOfChannels: number, length: number, sampleRate: number): AudioBufferLike;
  createBufferSource(): AudioBufferSourceNodeLike;
}

export interface WebSocketLike {
  readonly readyState: number;
  binaryType: BinaryType;
  onopen: ((ev: Event) => void) | null;
  onmessage: ((ev: MessageEvent) => void) | null;
  onerror: ((ev: Event) => void) | null;
  onclose: ((ev: CloseEvent) => void) | null;
  send(data: string | ArrayBufferLike | Blob | ArrayBufferView): void;
  close(code?: number, reason?: string): void;
}

export const WS_OPEN = 1;

export interface MicCaptureCallbacks {
  onPcmFrame: (frame: Uint8Array) => void;
  onLevel: (level: number) => void;
}

export interface MicCaptureSession {
  setMuted(muted: boolean): void;
  stop(): void;
}

export type CreateWebSocketFn = (url: string) => WebSocketLike;
export type CreateAudioContextFn = () => AudioContextLike;
export type CreateMicCaptureFn = (callbacks: MicCaptureCallbacks) => Promise<MicCaptureSession>;
export type FetchFn = (input: string, init?: RequestInit) => Promise<Response>;

export interface BrowserPlanningCallFactories {
  createWebSocket?: CreateWebSocketFn;
  createAudioContext?: CreateAudioContextFn;
  createMicCapture?: CreateMicCaptureFn;
  fetch?: FetchFn;
}

export interface BrowserPlanningCallCallbacks {
  onStatusChange?: (status: BrowserCallStatus) => void;
  onActivityChange?: (activity: BrowserCallActivity) => void;
  onReady?: (info: BrowserCallReadyInfo) => void;
  onTranscript?: (transcript: BrowserCallTranscript) => void;
  onLevel?: (level: number) => void;
  onMutedChange?: (muted: boolean) => void;
  onEnded?: (ended: BrowserCallEnded) => void;
  onError?: (error: BrowserCallError) => void;
}

export interface BrowserPlanningCallOptions {
  campaignId: string;
  threadId: string;
  callbacks?: BrowserPlanningCallCallbacks;
  factories?: BrowserPlanningCallFactories;
  keepaliveMs?: number;
  location?: Pick<Location, "protocol" | "host">;
}

// ── Helpers ──────────────────────────────────────────────────────────────────

/** Builds the same-origin WebSocket URL for a Browser Planning Call. */
export function buildBrowserPlanningCallUrl(
  campaignId: string,
  threadId: string,
  loc: Pick<Location, "protocol" | "host"> = typeof window !== "undefined"
    ? window.location
    : { protocol: "http:", host: "localhost" },
): string {
  const proto = loc.protocol === "https:" ? "wss:" : "ws:";
  const params = `campaign=${encodeURIComponent(campaignId)}&thread=${encodeURIComponent(threadId)}`;
  return `${proto}//${loc.host}/api/v1/planning-calls/ws?${params}`;
}

/** Converts signed 16-bit little-endian PCM bytes to mono Float32 samples in [-1, 1]. */
export function pcm16LeToFloat32(pcmBytes: Uint8Array): Float32Array {
  const sampleCount = Math.floor(pcmBytes.byteLength / 2);
  const out = new Float32Array(sampleCount);
  if (sampleCount === 0) return out;
  const view = new DataView(pcmBytes.buffer, pcmBytes.byteOffset, sampleCount * 2);
  for (let i = 0; i < sampleCount; i++) {
    const sample = view.getInt16(i * 2, true);
    out[i] = sample < 0 ? sample / 0x8000 : sample / 0x7fff;
  }
  return out;
}

/**
 * Accumulates arbitrary-sized PCM16 byte chunks and emits exact fixed-size
 * frames (default 1024 bytes = 512 samples = 32 ms at 16 kHz).
 */
export class PcmFrameChunker {
  private readonly frameBytes: number;
  private pending: Uint8Array;
  private pendingLen = 0;

  constructor(frameBytes: number = BROWSER_CALL_FRAME_BYTES) {
    this.frameBytes = frameBytes;
    this.pending = new Uint8Array(frameBytes);
  }

  push(chunk: Uint8Array): Uint8Array[] {
    if (chunk.byteLength === 0) return [];
    const frames: Uint8Array[] = [];
    let offset = 0;

    while (offset < chunk.byteLength) {
      const need = this.frameBytes - this.pendingLen;
      const take = Math.min(need, chunk.byteLength - offset);
      this.pending.set(chunk.subarray(offset, offset + take), this.pendingLen);
      this.pendingLen += take;
      offset += take;

      if (this.pendingLen === this.frameBytes) {
        frames.push(this.pending.slice());
        this.pendingLen = 0;
      }
    }

    return frames;
  }

  reset(): void {
    this.pendingLen = 0;
  }
}

// ── Gapless Web Audio PCM16 Playback Queue ───────────────────────────────────

/**
 * Schedules incoming signed-16-bit LE mono PCM chunks back-to-back on an
 * AudioContext for click-free, gapless speech playback, and supports instant
 * cancellation (`flush()`) on barge-in or hangup.
 */
export class PcmStreamPlayer {
  private readonly ctx: AudioContextLike;
  private readonly ownsContext: boolean;
  private readonly leadSec: number;
  private readonly onPlaybackChange?: (playing: boolean) => void;
  private sampleRate: number;
  private nextPlayTime = 0;
  private readonly activeSources = new Set<AudioBufferSourceNodeLike>();
  private playing = false;
  private closed = false;

  constructor(
    ctx: AudioContextLike,
    opts: {
      sampleRate?: number;
      leadSec?: number;
      ownsContext?: boolean;
      onPlaybackChange?: (playing: boolean) => void;
    } = {},
  ) {
    this.ctx = ctx;
    this.sampleRate =
      opts.sampleRate && opts.sampleRate > 0
        ? opts.sampleRate
        : BROWSER_CALL_DEFAULT_OUTPUT_SAMPLE_RATE;
    this.leadSec = opts.leadSec ?? BROWSER_CALL_SCHEDULE_LEAD_SEC;
    this.ownsContext = opts.ownsContext ?? false;
    this.onPlaybackChange = opts.onPlaybackChange;
  }

  private notifyPlayback(next: boolean): void {
    if (this.playing === next) return;
    this.playing = next;
    this.onPlaybackChange?.(next);
  }

  get isPlaying(): boolean {
    return this.playing;
  }

  get activeCount(): number {
    return this.activeSources.size;
  }

  get currentSampleRate(): number {
    return this.sampleRate;
  }

  setSampleRate(sampleRate: number): void {
    if (Number.isFinite(sampleRate) && sampleRate > 0) {
      this.sampleRate = sampleRate;
    }
  }

  /** Resumes the underlying AudioContext (call within a user gesture on start). */
  async resume(): Promise<void> {
    if (this.closed) return;
    if (this.ctx.state === "suspended") {
      await this.ctx.resume();
    }
  }

  /** Decodes a PCM16 LE mono chunk and schedules it seamlessly after previous chunks. */
  enqueue(pcmBytes: Uint8Array, sampleRate?: number): void {
    if (this.closed || pcmBytes.byteLength < 2) return;
    const rate = sampleRate && sampleRate > 0 ? sampleRate : this.sampleRate;
    const floatSamples = pcm16LeToFloat32(pcmBytes);
    if (floatSamples.length === 0) return;

    const buffer = this.ctx.createBuffer(1, floatSamples.length, rate);
    buffer.getChannelData(0).set(floatSamples);

    const source = this.ctx.createBufferSource();
    source.buffer = buffer;
    source.connect(this.ctx.destination);

    const startAt = Math.max(this.ctx.currentTime + this.leadSec, this.nextPlayTime);
    this.nextPlayTime = startAt + buffer.duration;

    this.activeSources.add(source);
    this.notifyPlayback(true);
    source.onended = () => {
      this.activeSources.delete(source);
      try {
        source.disconnect();
      } catch {
        // ignore disconnect errors during teardown
      }
      if (this.activeSources.size === 0) {
        this.notifyPlayback(false);
      }
    };

    source.start(startAt);
  }

  /** Immediately stops and disconnects every scheduled/playing audio buffer node. */
  flush(): void {
    const sources = Array.from(this.activeSources);
    this.activeSources.clear();
    this.nextPlayTime = 0;

    for (const source of sources) {
      source.onended = null;
      try {
        source.stop();
      } catch {
        // already stopped or not started
      }
      try {
        source.disconnect();
      } catch {
        // ignore
      }
    }
    this.notifyPlayback(false);
  }

  /** Flushes all playback and closes the AudioContext if owned. */
  async close(): Promise<void> {
    if (this.closed) return;
    this.closed = true;
    this.flush();
    if (this.ownsContext) {
      try {
        await this.ctx.close();
      } catch {
        // ignore close errors
      }
    }
  }
}

// ── Default Browser Mic Capture (AudioWorklet + ScriptProcessor fallback) ────

const CAPTURE_WORKLET_SOURCE = `
class GxBrowserCallCaptureProcessor extends AudioWorkletProcessor {
  process(inputs) {
    const input = inputs[0];
    if (input && input[0] && input[0].length > 0) {
      this.port.postMessage(new Float32Array(input[0]));
    }
    return true;
  }
}
registerProcessor("gx-browser-call-capture", GxBrowserCallCaptureProcessor);
`;

function resolveAudioContextCtor(): typeof AudioContext | undefined {
  if (typeof window === "undefined") return undefined;
  return (
    window.AudioContext ||
    (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
  );
}

function classifyMediaError(err: unknown): VoiceRecorderError {
  if (err instanceof VoiceRecorderError) return err;
  const name = (err as { name?: string } | null)?.name ?? "";
  const message = (err as { message?: string } | null)?.message ?? String(err);
  if (name === "NotAllowedError" || name === "PermissionDeniedError" || name === "SecurityError") {
    return new VoiceRecorderError("permission_denied", message);
  }
  if (name === "NotFoundError" || name === "DevicesNotFoundError") {
    return new VoiceRecorderError("no_device", message);
  }
  return new VoiceRecorderError("device_error", message);
}

const defaultCreateAudioContext: CreateAudioContextFn = () => {
  const Ctor = resolveAudioContextCtor();
  if (!Ctor) {
    throw new VoiceRecorderError("unsupported");
  }
  return new Ctor() as unknown as AudioContextLike;
};

const defaultCreateWebSocket: CreateWebSocketFn = (url) => {
  if (typeof WebSocket === "undefined") {
    throw new VoiceRecorderError("unsupported", "WebSocket is not supported");
  }
  return new WebSocket(url) as unknown as WebSocketLike;
};

const defaultCreateMicCapture: CreateMicCaptureFn = async (callbacks) => {
  if (typeof window !== "undefined" && window.isSecureContext === false) {
    throw new VoiceRecorderError("insecure_context");
  }
  if (typeof navigator === "undefined" || !navigator.mediaDevices?.getUserMedia) {
    throw new VoiceRecorderError("unsupported");
  }
  const AudioCtx = resolveAudioContextCtor();
  if (!AudioCtx) {
    throw new VoiceRecorderError("unsupported");
  }

  let stream: MediaStream;
  try {
    stream = await navigator.mediaDevices.getUserMedia({
      audio: {
        echoCancellation: true,
        noiseSuppression: true,
        autoGainControl: true,
        channelCount: 1,
      },
    });
  } catch (err) {
    throw classifyMediaError(err);
  }

  let ctx: AudioContext | null = null;
  let source: MediaStreamAudioSourceNode | null = null;
  let workletNode: AudioWorkletNode | null = null;
  let legacyNode: ScriptProcessorNode | null = null;
  let sinkGain: GainNode | null = null;
  let workletUrl: string | null = null;
  let resampler: StreamingPcmResampler | null = null;
  const chunker = new PcmFrameChunker(BROWSER_CALL_FRAME_BYTES);
  let muted = false;
  let stopped = false;

  const cleanup = () => {
    if (workletNode) {
      try {
        workletNode.port.onmessage = null;
        workletNode.port.close();
      } catch {
        // ignore
      }
      try {
        workletNode.disconnect();
      } catch {
        // ignore
      }
      workletNode = null;
    }
    if (legacyNode) {
      try {
        legacyNode.onaudioprocess = null;
        legacyNode.disconnect();
      } catch {
        // ignore
      }
      legacyNode = null;
    }
    try {
      source?.disconnect();
    } catch {
      // ignore
    }
    try {
      sinkGain?.disconnect();
    } catch {
      // ignore
    }
    source = null;
    sinkGain = null;
    resampler = null;
    chunker.reset();

    for (const track of stream.getTracks()) {
      try {
        track.stop();
      } catch {
        // ignore
      }
    }
    if (workletUrl) {
      URL.revokeObjectURL(workletUrl);
      workletUrl = null;
    }
    if (ctx) {
      const closing = ctx;
      ctx = null;
      void closing.close().catch(() => {});
    }
  };

  const handleSamples = (floatSamples: Float32Array) => {
    if (stopped || !resampler) return;
    if (muted) {
      callbacks.onLevel(0);
      return;
    }
    callbacks.onLevel(computeRmsLevel(floatSamples));
    const pcm = resampler.push(floatSamples);
    if (pcm.byteLength === 0) return;
    const frames = chunker.push(pcm);
    for (const frame of frames) {
      callbacks.onPcmFrame(frame);
    }
  };

  try {
    ctx = new AudioCtx();
    if (ctx.state === "suspended") {
      await ctx.resume();
    }
    const sampleRate = ctx.sampleRate || 48_000;
    resampler = new StreamingPcmResampler(sampleRate);
    source = ctx.createMediaStreamSource(stream);
    sinkGain = ctx.createGain();
    sinkGain.gain.value = 0;
    sinkGain.connect(ctx.destination);

    let attachedWorklet = false;
    if (
      ctx.audioWorklet &&
      typeof AudioWorkletNode !== "undefined" &&
      typeof URL?.createObjectURL === "function"
    ) {
      try {
        const blob = new Blob([CAPTURE_WORKLET_SOURCE], { type: "application/javascript" });
        workletUrl = URL.createObjectURL(blob);
        await ctx.audioWorklet.addModule(workletUrl);
        const worklet = new AudioWorkletNode(ctx, "gx-browser-call-capture");
        worklet.port.onmessage = (event: MessageEvent<Float32Array>) => {
          if (event.data instanceof Float32Array) {
            handleSamples(event.data);
          }
        };
        source.connect(worklet);
        worklet.connect(sinkGain);
        workletNode = worklet;
        attachedWorklet = true;
      } catch {
        if (workletUrl) {
          URL.revokeObjectURL(workletUrl);
          workletUrl = null;
        }
      }
    }

    if (!attachedWorklet) {
      const legacy = ctx.createScriptProcessor(4096, 1, 1);
      legacy.onaudioprocess = (event: AudioProcessingEvent) => {
        const channel = event.inputBuffer.getChannelData(0);
        handleSamples(new Float32Array(channel));
      };
      source.connect(legacy);
      legacy.connect(sinkGain);
      legacyNode = legacy;
    }
  } catch (err) {
    cleanup();
    throw classifyMediaError(err);
  }

  return {
    setMuted(nextMuted: boolean) {
      muted = nextMuted;
      if (muted) {
        chunker.reset();
        callbacks.onLevel(0);
      }
      for (const track of stream.getAudioTracks()) {
        track.enabled = !muted;
      }
    },
    stop() {
      if (stopped) return;
      stopped = true;
      cleanup();
    },
  };
};

// Module-level injectable factories for integration/component tests.
let globalFactories: BrowserPlanningCallFactories | null = null;

/** Overrides default WebSocket/AudioContext/mic factories (for tests); pass null to restore. */
export function setBrowserPlanningCallFactories(
  factories: BrowserPlanningCallFactories | null,
): void {
  globalFactories = factories;
}

// ── Error Classification ─────────────────────────────────────────────────────

function mapServerErrorCode(rawCode: string, message: string): BrowserCallErrorCode {
  const code = rawCode.trim().toLowerCase();
  if (
    code === "conflict" ||
    code === "409" ||
    code === "session_active" ||
    code === "voice_session_active" ||
    code === "planning_call_active" ||
    code === "already_exists" ||
    /\b409\b|conflict|already active|already running/i.test(message)
  ) {
    return "conflict";
  }
  if (code === "unauthorized" || code === "unauthenticated" || code === "401") {
    return "unauthorized";
  }
  if (
    code === "forbidden" ||
    code === "permission_denied" ||
    code === "gm_only" ||
    code === "thread_guest_owned" ||
    code === "origin_denied" ||
    code === "403"
  ) {
    return "forbidden";
  }
  if (code === "spend_cap" || code === "spend_cap_soft" || code === "spend_cap_hard") {
    return "spend_cap";
  }
  if (code === "allowance_exhausted" || code === "platform_budget_exhausted") {
    return "allowance_exhausted";
  }
  if (
    code === "not_configured" ||
    code === "key_required" ||
    code === "unsupported_provider" ||
    code === "stt_not_configured" ||
    code === "tts_not_configured" ||
    code === "stt_unavailable" ||
    code === "tts_unavailable" ||
    code === "speech_unavailable" ||
    code === "vad_unavailable" ||
    code === "voice_unavailable" ||
    code === "campaign_archived"
  ) {
    return "not_configured";
  }
  return "server_error";
}

function mapHttpRefusalToError(
  status: number,
  rawCode: string,
  message: string,
): BrowserCallError | null {
  if (status === 426 || (status >= 200 && status < 300)) {
    return null;
  }
  const fromCode = rawCode ? mapServerErrorCode(rawCode, message) : "server_error";
  let code: BrowserCallErrorCode = fromCode;
  if (code === "server_error") {
    switch (status) {
      case 401:
        code = "unauthorized";
        break;
      case 402:
      case 429:
        code = "allowance_exhausted";
        break;
      case 403:
        code = "forbidden";
        break;
      case 409:
        code = "conflict";
        break;
      case 412:
      case 503:
        code = "not_configured";
        break;
      default:
        code = "server_error";
    }
  }
  return {
    code,
    serverCode: rawCode || undefined,
    message: message || `HTTP ${status}`,
  };
}

function wsUrlToHttpUrl(wsUrl: string): string {
  if (wsUrl.startsWith("wss://")) return `https://${wsUrl.slice(6)}`;
  if (wsUrl.startsWith("ws://")) return `http://${wsUrl.slice(5)}`;
  return wsUrl;
}

function mapCloseErrorCode(code: number, reason: string): BrowserCallErrorCode {
  if (code === 4009 || /\b409\b|conflict|already/i.test(reason)) return "conflict";
  if (code === 4001 || code === 4401) return "unauthorized";
  if (code === 4003 || code === 4403) return "forbidden";
  if (code === 4002 || /spend_cap/i.test(reason)) return "spend_cap";
  return "connection_lost";
}

const FATAL_SERVER_ERROR_CODES = new Set<BrowserCallErrorCode>([
  "conflict",
  "unauthorized",
  "forbidden",
  "not_configured",
  "spend_cap",
  "allowance_exhausted",
]);

function isValidActivity(value: unknown): value is BrowserCallActivity {
  return value === "idle" || value === "listening" || value === "thinking" || value === "answering";
}

// ── BrowserPlanningCallClient ────────────────────────────────────────────────

export class BrowserPlanningCallClient {
  private readonly campaignId: string;
  private threadId: string;
  private readonly callbacks: BrowserPlanningCallCallbacks;
  private readonly factories: BrowserPlanningCallFactories;
  private readonly keepaliveMs: number;
  private readonly loc?: Pick<Location, "protocol" | "host">;

  private status: BrowserCallStatus = "idle";
  private activity: BrowserCallActivity = "idle";
  private serverActivity: BrowserCallActivity = "idle";
  private localPlaying = false;
  private activeAudioTurnId: string | null = null;
  private muted = false;
  private ws: WebSocketLike | null = null;
  private mic: MicCaptureSession | null = null;
  private player: PcmStreamPlayer | null = null;
  private keepaliveTimer: ReturnType<typeof setTimeout> | null = null;
  private beforeUnloadHandler: (() => void) | null = null;
  private pendingStartSettle: { resolve: () => void; reject: (err: unknown) => void } | null = null;
  private endedReceived = false;
  private clientStopped = false;
  private fatalErrorReceived = false;
  private disposed = false;

  constructor(options: BrowserPlanningCallOptions) {
    this.campaignId = options.campaignId;
    this.threadId = options.threadId;
    this.callbacks = options.callbacks ?? {};
    this.factories = options.factories ?? {};
    this.keepaliveMs = options.keepaliveMs ?? BROWSER_CALL_KEEPALIVE_MS;
    this.loc = options.location;
  }

  get currentStatus(): BrowserCallStatus {
    return this.status;
  }

  get currentActivity(): BrowserCallActivity {
    return this.activity;
  }

  get isMuted(): boolean {
    return this.muted;
  }

  private resolveFactories(): {
    createWebSocket: CreateWebSocketFn;
    createAudioContext: CreateAudioContextFn;
    createMicCapture: CreateMicCaptureFn;
    fetch?: FetchFn;
  } {
    return {
      createWebSocket:
        this.factories.createWebSocket ?? globalFactories?.createWebSocket ?? defaultCreateWebSocket,
      createAudioContext:
        this.factories.createAudioContext ??
        globalFactories?.createAudioContext ??
        defaultCreateAudioContext,
      createMicCapture:
        this.factories.createMicCapture ??
        globalFactories?.createMicCapture ??
        defaultCreateMicCapture,
      fetch:
        this.factories.fetch ??
        globalFactories?.fetch ??
        (typeof globalThis.fetch === "function" ? globalThis.fetch.bind(globalThis) : undefined),
    };
  }

  private setStatus(next: BrowserCallStatus): void {
    if (this.status === next) return;
    this.status = next;
    this.callbacks.onStatusChange?.(next);
    this.syncActivity();
  }

  private setActivity(next: BrowserCallActivity): void {
    if (this.activity === next) return;
    this.activity = next;
    this.callbacks.onActivityChange?.(next);
  }

  private setServerActivity(next: BrowserCallActivity): void {
    this.serverActivity = next;
    this.syncActivity();
  }

  private syncActivity(): void {
    // Keep effective activity "answering" while scheduled Web Audio chunks are
    // still playing after faster-than-realtime TTS streaming completes so the
    // Interrupt button remains visible for the entire audible reply.
    const effective: BrowserCallActivity =
      this.status === "active" && this.serverActivity === "idle" && this.localPlaying
        ? "answering"
        : this.serverActivity;
    this.setActivity(effective);
  }

  private settlePendingStart(err?: unknown): void {
    const pending = this.pendingStartSettle;
    if (!pending) return;
    this.pendingStartSettle = null;
    if (err !== undefined) pending.reject(err);
    else pending.resolve();
  }

  private async probeHandshakeError(
    wsUrl: string,
    closeEvent: CloseEvent,
    fetchFn?: FetchFn,
  ): Promise<BrowserCallError> {
    const fallback: BrowserCallError = {
      code: mapCloseErrorCode(closeEvent.code, closeEvent.reason ?? ""),
      message: closeEvent.reason || `WebSocket closed (${closeEvent.code})`,
    };
    if (closeEvent.code !== 1006 || closeEvent.reason || !fetchFn) {
      return fallback;
    }
    try {
      const resp = await fetchFn(wsUrlToHttpUrl(wsUrl), {
        method: "GET",
        credentials: "same-origin",
        headers: { Accept: "application/json" },
      });
      let rawCode = "";
      let message = "";
      try {
        const body = (await resp.json()) as { code?: unknown; message?: unknown };
        if (typeof body?.code === "string") rawCode = body.code;
        if (typeof body?.message === "string") message = body.message;
      } catch {
        // non-JSON refusal body: still classify by HTTP status below
      }
      return mapHttpRefusalToError(resp.status, rawCode, message) ?? fallback;
    } catch {
      return fallback;
    }
  }

  private sendJson(msg: BrowserCallClientMessage): void {
    if (!this.ws || this.ws.readyState !== WS_OPEN) return;
    try {
      this.ws.send(JSON.stringify(msg));
    } catch {
      // ignore send failure on closing socket
    }
  }

  private clearKeepalive(): void {
    if (this.keepaliveTimer !== null) {
      clearTimeout(this.keepaliveTimer);
      this.keepaliveTimer = null;
    }
  }

  private scheduleKeepalive(): void {
    this.clearKeepalive();
    if (this.disposed || this.keepaliveMs <= 0) return;
    if (!this.ws || this.ws.readyState !== WS_OPEN) return;
    this.keepaliveTimer = setTimeout(() => {
      this.keepaliveTimer = null;
      if (this.disposed || !this.ws || this.ws.readyState !== WS_OPEN) return;
      this.sendJson({ type: "ping" });
      this.scheduleKeepalive();
    }, this.keepaliveMs);
  }

  private detachBeforeUnload(): void {
    if (this.beforeUnloadHandler && typeof window !== "undefined") {
      window.removeEventListener("beforeunload", this.beforeUnloadHandler);
      this.beforeUnloadHandler = null;
    }
  }

  private teardownResources(closeWsCode?: number, closeWsReason?: string): void {
    this.clearKeepalive();
    this.detachBeforeUnload();

    if (this.mic) {
      const m = this.mic;
      this.mic = null;
      try {
        m.stop();
      } catch {
        // ignore
      }
    }

    if (this.player) {
      const p = this.player;
      this.player = null;
      void p.close();
    }

    if (this.ws) {
      const socket = this.ws;
      this.ws = null;
      socket.onopen = null;
      socket.onmessage = null;
      socket.onerror = null;
      socket.onclose = null;
      try {
        socket.close(closeWsCode ?? 1000, closeWsReason);
      } catch {
        // ignore
      }
    }
  }

  /**
   * Starts microphone capture, prepares Web Audio playback (resuming inside
   * the user gesture), and opens the Planning Call WebSocket.
   */
  async start(): Promise<void> {
    if (this.status === "connecting" || this.status === "active" || this.status === "ending") {
      return;
    }

    this.disposed = false;
    this.endedReceived = false;
    this.clientStopped = false;
    this.fatalErrorReceived = false;
    this.muted = false;
    this.localPlaying = false;
    this.activeAudioTurnId = null;
    this.serverActivity = "idle";
    this.setActivity("idle");
    this.setStatus("connecting");

    const { createAudioContext, createMicCapture, createWebSocket, fetch: fetchFn } =
      this.resolveFactories();

    // Create and resume playback AudioContext synchronously within the user
    // gesture before awaiting getUserMedia so Safari/Chrome allow playback.
    let player: PcmStreamPlayer;
    try {
      const playbackCtx = createAudioContext();
      player = new PcmStreamPlayer(playbackCtx, {
        sampleRate: BROWSER_CALL_DEFAULT_OUTPUT_SAMPLE_RATE,
        ownsContext: true,
        onPlaybackChange: (playing) => {
          if (this.disposed) return;
          this.localPlaying = playing;
          this.syncActivity();
        },
      });
      this.player = player;
      void player.resume().catch(() => {});
    } catch (err) {
      const recErr = classifyMediaError(err);
      const callErr: BrowserCallError = { code: recErr.code, message: recErr.message };
      this.teardownResources();
      this.setStatus("error");
      this.callbacks.onError?.(callErr);
      throw recErr;
    }

    // Start continuous 32 ms PCM16 mic capture.
    try {
      const mic = await createMicCapture({
        onPcmFrame: (frame) => {
          if (this.disposed || this.muted || this.clientStopped) return;
          if (this.status !== "active") return;
          if (!this.ws || this.ws.readyState !== WS_OPEN) return;
          try {
            this.ws.send(frame);
          } catch {
            // ignore send failure on closing socket
          }
        },
        onLevel: (level) => {
          if (this.disposed) return;
          this.callbacks.onLevel?.(this.muted ? 0 : level);
        },
      });
      // If stop()/dispose() ran while getUserMedia was pending, tear down immediately.
      if (this.disposed || this.clientStopped) {
        mic.stop();
        this.teardownResources();
        return;
      }
      this.mic = mic;
    } catch (err) {
      const recErr = classifyMediaError(err);
      const callErr: BrowserCallError = { code: recErr.code, message: recErr.message };
      this.teardownResources();
      this.setStatus("error");
      this.callbacks.onError?.(callErr);
      throw recErr;
    }

    // Open same-origin WebSocket and await handshake completion before resolving.
    const url = buildBrowserPlanningCallUrl(this.campaignId, this.threadId, this.loc);
    let socket: WebSocketLike;
    try {
      socket = createWebSocket(url);
      socket.binaryType = "arraybuffer";
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      const callErr: BrowserCallError = { code: "connection_lost", message };
      this.teardownResources();
      this.setStatus("error");
      this.callbacks.onError?.(callErr);
      throw new BrowserCallStartError(callErr);
    }

    this.ws = socket;

    if (typeof window !== "undefined") {
      this.beforeUnloadHandler = () => {
        this.dispose();
      };
      window.addEventListener("beforeunload", this.beforeUnloadHandler);
    }

    let opened = false;
    await new Promise<void>((resolve, reject) => {
      this.pendingStartSettle = { resolve, reject };

      socket.onopen = () => {
        if (this.disposed || this.ws !== socket) return;
        opened = true;
        this.scheduleKeepalive();
        if (this.muted) {
          this.sendJson({ type: "mute", muted: true });
        }
        this.settlePendingStart();
      };

      socket.onmessage = (event: MessageEvent) => {
        if (this.disposed || this.ws !== socket) return;
        this.scheduleKeepalive();
        this.handleMessage(event.data);
      };

      socket.onerror = () => {
        // Browsers always follow WebSocket errors with onclose, where we have
        // close code & reason (and probe HTTP refusal on pre-open 1006).
      };

      socket.onclose = (event: CloseEvent) => {
        if (this.disposed || this.ws !== socket) return;
        if (this.endedReceived || this.clientStopped || this.fatalErrorReceived) {
          this.teardownResources();
          this.settlePendingStart();
          return;
        }
        if (!opened) {
          this.teardownResources();
          void this.probeHandshakeError(url, event, fetchFn).then((err) => {
            if (this.disposed || this.clientStopped) {
              this.settlePendingStart();
              return;
            }
            this.localPlaying = false;
            this.activeAudioTurnId = null;
            this.serverActivity = "idle";
            this.setActivity("idle");
            this.setStatus("error");
            this.callbacks.onError?.(err);
            this.settlePendingStart(new BrowserCallStartError(err));
          });
          return;
        }
        const code = mapCloseErrorCode(event.code, event.reason ?? "");
        const err: BrowserCallError = {
          code,
          message: event.reason || `WebSocket closed (${event.code})`,
        };
        this.teardownResources();
        this.localPlaying = false;
        this.activeAudioTurnId = null;
        this.serverActivity = "idle";
        this.setActivity("idle");
        this.setStatus("error");
        this.callbacks.onError?.(err);
      };
    });
  }

  private handleMessage(data: unknown): void {
    if (typeof data === "string") {
      let msg: BrowserCallServerEvent;
      try {
        msg = JSON.parse(data) as BrowserCallServerEvent;
      } catch {
        return;
      }
      this.handleServerEvent(msg);
      return;
    }

    if (data instanceof ArrayBuffer) {
      this.player?.enqueue(new Uint8Array(data));
      return;
    }

    if (ArrayBuffer.isView(data)) {
      this.player?.enqueue(new Uint8Array(data.buffer, data.byteOffset, data.byteLength));
      return;
    }

    if (typeof Blob !== "undefined" && data instanceof Blob) {
      void data.arrayBuffer().then((buf) => {
        if (!this.disposed) {
          this.player?.enqueue(new Uint8Array(buf));
        }
      });
    }
  }

  private handleServerEvent(msg: BrowserCallServerEvent): void {
    switch (msg.type) {
      case "ready": {
        const outputRate =
          msg.output_sample_rate && msg.output_sample_rate > 0
            ? msg.output_sample_rate
            : BROWSER_CALL_DEFAULT_OUTPUT_SAMPLE_RATE;
        const inputRate =
          msg.input_sample_rate && msg.input_sample_rate > 0
            ? msg.input_sample_rate
            : BROWSER_CALL_INPUT_SAMPLE_RATE;
        if (msg.thread_id) this.threadId = msg.thread_id;
        this.player?.setSampleRate(outputRate);
        this.setStatus("active");
        this.callbacks.onReady?.({
          threadId: this.threadId,
          butlerName: msg.butler_name || "Butler",
          inputSampleRate: inputRate,
          outputSampleRate: outputRate,
        });
        return;
      }
      case "state": {
        if (isValidActivity(msg.state)) {
          this.setServerActivity(msg.state);
        }
        return;
      }
      case "audio_start": {
        if (msg.turn_id && this.activeAudioTurnId !== null && msg.turn_id !== this.activeAudioTurnId) {
          this.player?.flush();
        }
        this.activeAudioTurnId = msg.turn_id ?? null;
        if (msg.sample_rate && msg.sample_rate > 0) {
          this.player?.setSampleRate(msg.sample_rate);
        }
        return;
      }
      case "audio_end": {
        return;
      }
      case "barge_in": {
        this.activeAudioTurnId = null;
        this.player?.flush();
        return;
      }
      case "transcript": {
        if (
          (msg.role === "user" || msg.role === "assistant") &&
          typeof msg.text === "string"
        ) {
          this.callbacks.onTranscript?.({
            role: msg.role,
            text: msg.text,
            final: Boolean(msg.final),
          });
        }
        return;
      }
      case "ended": {
        this.endedReceived = true;
        this.activeAudioTurnId = null;
        this.localPlaying = false;
        this.serverActivity = "idle";
        this.player?.flush();
        this.teardownResources(1000, "ended");
        this.setActivity("idle");
        this.setStatus("idle");
        this.settlePendingStart();
        this.callbacks.onEnded?.({
          reason: msg.reason || "stopped",
          message: msg.message,
        });
        return;
      }
      case "error": {
        const rawCode = msg.code ?? "";
        const message = msg.message ?? (rawCode || "Unknown error");
        const mapped = mapServerErrorCode(rawCode, message);
        const err: BrowserCallError = {
          code: mapped,
          serverCode: rawCode || undefined,
          message,
        };
        if (this.status === "connecting" || FATAL_SERVER_ERROR_CODES.has(mapped)) {
          this.fatalErrorReceived = true;
          this.activeAudioTurnId = null;
          this.localPlaying = false;
          this.serverActivity = "idle";
          this.teardownResources(1000, "error");
          this.setActivity("idle");
          this.setStatus("error");
          this.settlePendingStart(new BrowserCallStartError(err));
        }
        this.callbacks.onError?.(err);
        return;
      }
      case "pong": {
        return;
      }
    }
  }

  /** Mutes or unmutes the local microphone without closing the call. */
  setMuted(muted: boolean): void {
    if (this.muted === muted) return;
    this.muted = muted;
    this.mic?.setMuted(muted);
    if (muted) {
      this.callbacks.onLevel?.(0);
    }
    this.sendJson({ type: "mute", muted });
    this.callbacks.onMutedChange?.(muted);
  }

  toggleMute(): boolean {
    this.setMuted(!this.muted);
    return this.muted;
  }

  /** Immediately flushes local playback and asks the server to stop speaking. */
  bargeIn(): void {
    this.activeAudioTurnId = null;
    this.player?.flush();
    this.sendJson({ type: "barge_in" });
  }

  /** Gracefully hangs up the active call and releases all browser resources. */
  stop(): void {
    if (this.status === "idle" && !this.ws && !this.mic && !this.player) return;
    this.clientStopped = true;
    this.setStatus("ending");
    this.activeAudioTurnId = null;
    this.localPlaying = false;
    this.serverActivity = "idle";
    this.player?.flush();
    this.sendJson({ type: "stop" });
    this.teardownResources(1000, "client_stop");
    this.setActivity("idle");
    this.setStatus("idle");
    this.settlePendingStart();
    if (!this.endedReceived) {
      this.endedReceived = true;
      this.callbacks.onEnded?.({ reason: "stopped" });
    }
  }

  /** Unconditional silent cleanup for component unmount or `beforeunload`. */
  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.clientStopped = true;
    this.activeAudioTurnId = null;
    this.localPlaying = false;
    this.serverActivity = "idle";
    this.player?.flush();
    this.sendJson({ type: "stop" });
    this.teardownResources(1000, "dispose");
    this.status = "idle";
    this.activity = "idle";
    this.settlePendingStart();
  }
}

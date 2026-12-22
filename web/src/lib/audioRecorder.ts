// Browser microphone capture producing 16 kHz mono signed-16-bit LE PCM
// (`pcm_s16le_16`) suitable for VoiceService.TranscribeAudio.
//
// Zero external dependencies: uses Web Audio API (`getUserMedia` +
// `AudioWorkletNode` with a clean `ScriptProcessorNode` fallback) and a
// stateful streaming resampler (boxcar anti-aliasing when downsampling, linear
// interpolation otherwise) so arbitrary render quanta (such as 128-sample
// AudioWorklet blocks at 48 kHz or 44.1 kHz) produce contiguous, drift-free
// 16 kHz mono PCM across Chrome, Firefox, Safari, and mobile browsers.

export const TARGET_SAMPLE_RATE = 16_000;
/** Hard cap matching the 2 MiB server Field Cap (60s * 16kHz * 2B = 1.92 MB). */
export const MAX_RECORDING_MS = 60_000;
export const MAX_PCM_BYTES = TARGET_SAMPLE_RATE * 2 * (MAX_RECORDING_MS / 1000);
/** Minimum normalized peak RMS below which audio is treated as silence. */
export const SILENCE_PEAK_THRESHOLD = 0.002;

export type RecorderErrorCode =
  | "insecure_context"
  | "unsupported"
  | "permission_denied"
  | "no_device"
  | "device_error";

export class VoiceRecorderError extends Error {
  readonly code: RecorderErrorCode;
  constructor(code: RecorderErrorCode, message?: string) {
    super(message ?? code);
    this.name = "VoiceRecorderError";
    this.code = code;
  }
}

export interface RecordedAudio {
  /** Raw 16 kHz mono signed-16-bit little-endian PCM bytes. */
  audio: Uint8Array;
  /** Captured duration in milliseconds. */
  durationMs: number;
  /** Peak normalized RMS level observed during capture (0..1). */
  peakLevel: number;
}

export interface AudioRecorderCallbacks {
  onLevel?: (level: number) => void;
  onDuration?: (durationMs: number) => void;
  onAutoStop?: (recorded: RecordedAudio) => void;
}

export interface AudioRecorderSession {
  stop(): Promise<RecordedAudio>;
  cancel(): void;
}

/**
 * Computes normalized RMS amplitude (0..1) of a Float32 PCM buffer.
 * Scaled slightly so normal conversational speech reaches ~0.3-0.8.
 */
export function computeRmsLevel(samples: Float32Array): number {
  if (samples.length === 0) return 0;
  let sum = 0;
  for (let i = 0; i < samples.length; i++) {
    const s = samples[i];
    sum += s * s;
  }
  const rms = Math.sqrt(sum / samples.length);
  return Math.min(1, rms * 3.5);
}

function floatToInt16(sample: number): number {
  const clamped = Math.max(-1, Math.min(1, sample));
  const int16 = clamped < 0 ? Math.round(clamped * 0x8000) : Math.round(clamped * 0x7fff);
  return Math.max(-0x8000, Math.min(0x7fff, int16));
}

/**
 * Stateful streaming mono resampler producing 16 kHz signed-16-bit LE PCM.
 *
 * Carries leftover input samples and fractional source phase across incoming
 * chunks (e.g. 128-sample AudioWorklet render quanta at 48 kHz or 44.1 kHz) so
 * streaming chunk-by-chunk output matches contiguous resampling with zero
 * boundary drops or pitch drift. Uses fractional boxcar averaging (anti-alias
 * integration over each output sample's input span) when downsampling and
 * linear interpolation when upsampling.
 */
export class StreamingPcmResampler {
  private readonly ratio: number;
  private readonly inputRate: number;
  private carry: Float32Array = new Float32Array(0);
  private pos = 0;

  constructor(inputSampleRate: number) {
    this.inputRate = inputSampleRate;
    this.ratio = inputSampleRate > 0 ? inputSampleRate / TARGET_SAMPLE_RATE : 0;
  }

  /** Pushes one block of mono Float32 samples and returns complete 16 kHz PCM16 bytes. */
  push(samples: Float32Array): Uint8Array {
    if (samples.length === 0 || this.inputRate <= 0) {
      return new Uint8Array(0);
    }

    if (this.inputRate === TARGET_SAMPLE_RATE) {
      const out = new Uint8Array(samples.length * 2);
      const view = new DataView(out.buffer);
      for (let i = 0; i < samples.length; i++) {
        view.setInt16(i * 2, floatToInt16(samples[i]), true);
      }
      return out;
    }

    let buf: Float32Array;
    if (this.carry.length === 0) {
      buf = samples;
    } else {
      buf = new Float32Array(this.carry.length + samples.length);
      buf.set(this.carry, 0);
      buf.set(samples, this.carry.length);
    }

    const outSamples: number[] = [];
    const ratio = this.ratio;

    if (ratio > 1) {
      // Downsampling: integrate (fractional boxcar average) over [pos, pos + ratio).
      while (this.pos + ratio <= buf.length) {
        const start = this.pos;
        const end = start + ratio;
        const firstIdx = Math.floor(start);
        const lastIdx = Math.floor(end);
        let acc = 0;

        if (firstIdx === lastIdx) {
          acc = buf[firstIdx] * ratio;
        } else {
          const firstWeight = firstIdx + 1 - start;
          acc += buf[firstIdx] * firstWeight;
          for (let i = firstIdx + 1; i < lastIdx; i++) {
            acc += buf[i];
          }
          const lastWeight = end - lastIdx;
          if (lastWeight > 0 && lastIdx < buf.length) {
            acc += buf[lastIdx] * lastWeight;
          }
        }

        outSamples.push(floatToInt16(acc / ratio));
        this.pos = end;
      }
    } else {
      // Upsampling: linear interpolation while both neighbors exist in buf.
      while (this.pos + 1 < buf.length) {
        const low = Math.floor(this.pos);
        const frac = this.pos - low;
        const sample = buf[low] * (1 - frac) + buf[low + 1] * frac;
        outSamples.push(floatToInt16(sample));
        this.pos += ratio;
      }
    }

    // Drop fully consumed input samples and keep the unconsumed tail + fractional offset.
    const consumed = Math.floor(this.pos);
    this.pos -= consumed;
    this.carry = consumed < buf.length ? buf.slice(consumed) : new Float32Array(0);

    if (outSamples.length === 0) {
      return new Uint8Array(0);
    }
    const out = new Uint8Array(outSamples.length * 2);
    const view = new DataView(out.buffer);
    for (let i = 0; i < outSamples.length; i++) {
      view.setInt16(i * 2, outSamples[i], true);
    }
    return out;
  }
}

/**
 * Resamples one contiguous mono Float32 buffer (`-1..1`) from `inputSampleRate`
 * to 16 kHz and encodes it as signed 16-bit little-endian PCM (`Uint8Array`).
 */
export function resampleTo16kPcm16(
  samples: Float32Array,
  inputSampleRate: number,
): Uint8Array {
  if (samples.length === 0 || inputSampleRate <= 0) {
    return new Uint8Array(0);
  }
  return new StreamingPcmResampler(inputSampleRate).push(samples);
}

/** Concatenates PCM chunks while enforcing a hard byte ceiling. */
export function concatenatePcmChunks(
  chunks: readonly Uint8Array[],
  maxBytes: number = MAX_PCM_BYTES,
): Uint8Array {
  let total = 0;
  for (const chunk of chunks) {
    total += chunk.byteLength;
    if (total >= maxBytes) {
      total = maxBytes;
      break;
    }
  }
  // Keep 2-byte int16 sample alignment.
  total = total - (total % 2);
  const out = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    if (offset >= total) break;
    const take = Math.min(chunk.byteLength, total - offset);
    out.set(chunk.subarray(0, take), offset);
    offset += take;
  }
  return out;
}

function classifyGetUserMediaError(err: unknown): VoiceRecorderError {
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

// Inline AudioWorkletProcessor that forwards mono float32 blocks to the main thread.
const WORKLET_SOURCE = `
class GxPcmCaptureProcessor extends AudioWorkletProcessor {
  process(inputs) {
    const input = inputs[0];
    if (input && input[0] && input[0].length > 0) {
      this.port.postMessage(new Float32Array(input[0]));
    }
    return true;
  }
}
registerProcessor("gx-pcm-capture", GxPcmCaptureProcessor);
`;

export type StartRecorderFn = (
  callbacks?: AudioRecorderCallbacks,
  maxDurationMs?: number,
) => Promise<AudioRecorderSession>;

const defaultStartRecorder: StartRecorderFn = async (
  callbacks = {},
  maxDurationMs = MAX_RECORDING_MS,
) => {
  if (typeof window !== "undefined" && window.isSecureContext === false) {
    throw new VoiceRecorderError("insecure_context");
  }
  if (typeof navigator === "undefined" || !navigator.mediaDevices?.getUserMedia) {
    throw new VoiceRecorderError("unsupported");
  }
  const AudioCtx =
    typeof window !== "undefined"
      ? window.AudioContext ||
        (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
      : undefined;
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
    throw classifyGetUserMediaError(err);
  }

  let ctx: AudioContext | null = null;
  let source: MediaStreamAudioSourceNode | null = null;
  let workletNode: AudioWorkletNode | null = null;
  let legacyNode: ScriptProcessorNode | null = null;
  let sinkGain: GainNode | null = null;
  let workletUrl: string | null = null;
  let timerId: ReturnType<typeof setInterval> | null = null;
  let resampler: StreamingPcmResampler | null = null;
  let stopped = false;

  const chunks: Uint8Array[] = [];
  let totalBytes = 0;
  let peakLevel = 0;
  const startedAt = Date.now();
  const maxBytes = Math.min(
    MAX_PCM_BYTES,
    Math.floor((TARGET_SAMPLE_RATE * 2 * maxDurationMs) / 1000),
  );

  const cleanup = () => {
    if (timerId !== null) {
      clearInterval(timerId);
      timerId = null;
    }
    if (workletNode) {
      try {
        workletNode.port.onmessage = null;
        workletNode.port.close();
      } catch {
        // ignore port teardown errors
      }
      try {
        workletNode.disconnect();
      } catch {
        // ignore disconnect errors during teardown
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

  const finalize = (): RecordedAudio => {
    const durationMs = Math.min(maxDurationMs, Math.max(0, Date.now() - startedAt));
    const audio = concatenatePcmChunks(chunks, maxBytes);
    cleanup();
    return { audio, durationMs, peakLevel };
  };

  const handleSamples = (floatSamples: Float32Array) => {
    if (stopped || !resampler) return;
    const level = computeRmsLevel(floatSamples);
    if (level > peakLevel) peakLevel = level;
    callbacks.onLevel?.(level);

    const pcm = resampler.push(floatSamples);
    if (pcm.byteLength > 0) {
      chunks.push(pcm);
      totalBytes += pcm.byteLength;
    }
    if (totalBytes >= maxBytes) {
      stopped = true;
      callbacks.onAutoStop?.(finalize());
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
    // Zero-gain sink keeps the Web Audio pull graph active without echoing the mic.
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
        const blob = new Blob([WORKLET_SOURCE], { type: "application/javascript" });
        workletUrl = URL.createObjectURL(blob);
        await ctx.audioWorklet.addModule(workletUrl);
        const worklet = new AudioWorkletNode(ctx, "gx-pcm-capture");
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
        // Fall back to ScriptProcessorNode below (e.g. strict CSP blocking Blob worklets).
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

    timerId = setInterval(() => {
      if (stopped) return;
      const elapsed = Date.now() - startedAt;
      callbacks.onDuration?.(Math.min(maxDurationMs, elapsed));
      if (elapsed >= maxDurationMs) {
        stopped = true;
        callbacks.onAutoStop?.(finalize());
      }
    }, 100);
  } catch (err) {
    cleanup();
    throw classifyGetUserMediaError(err);
  }

  return {
    async stop() {
      if (stopped) {
        return {
          audio: concatenatePcmChunks(chunks, maxBytes),
          durationMs: Math.min(maxDurationMs, Date.now() - startedAt),
          peakLevel,
        };
      }
      stopped = true;
      return finalize();
    },
    cancel() {
      if (stopped) return;
      stopped = true;
      chunks.length = 0;
      cleanup();
    },
  };
};

let activeStartRecorder: StartRecorderFn = defaultStartRecorder;

/** Replaces the recorder factory (for unit tests); pass null to restore default. */
export function setAudioRecorderFactory(fn: StartRecorderFn | null): void {
  activeStartRecorder = fn ?? defaultStartRecorder;
}

export function startAudioRecorder(
  callbacks?: AudioRecorderCallbacks,
  maxDurationMs?: number,
): Promise<AudioRecorderSession> {
  return activeStartRecorder(callbacks, maxDurationMs);
}

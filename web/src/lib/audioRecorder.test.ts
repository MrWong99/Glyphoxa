import { describe, expect, it } from "vitest";

import {
  MAX_PCM_BYTES,
  StreamingPcmResampler,
  TARGET_SAMPLE_RATE,
  computeRmsLevel,
  concatenatePcmChunks,
  resampleTo16kPcm16,
} from "./audioRecorder";

describe("audioRecorder PCM utilities", () => {
  it("converts 16 kHz float32 samples directly to signed int16 LE PCM with clamping", () => {
    const input = new Float32Array([-1.5, -1, 0, 0.5, 1, 1.5]);
    const pcm = resampleTo16kPcm16(input, TARGET_SAMPLE_RATE);
    expect(pcm.byteLength).toBe(input.length * 2);

    const view = new DataView(pcm.buffer);
    expect(view.getInt16(0, true)).toBe(-32768);
    expect(view.getInt16(2, true)).toBe(-32768);
    expect(view.getInt16(4, true)).toBe(0);
    expect(view.getInt16(6, true)).toBe(Math.round(0.5 * 0x7fff));
    expect(view.getInt16(8, true)).toBe(32767);
    expect(view.getInt16(10, true)).toBe(32767);
  });

  it("downsamples 48 kHz mono float32 cleanly to 16 kHz (3:1 ratio)", () => {
    // 480 samples at 48 kHz = 10 ms => 160 samples at 16 kHz = 320 bytes.
    const input = new Float32Array(480);
    input.fill(0.25);
    const pcm = resampleTo16kPcm16(input, 48_000);
    expect(pcm.byteLength).toBe(160 * 2);

    const view = new DataView(pcm.buffer);
    const expected = Math.round(0.25 * 0x7fff);
    expect(view.getInt16(0, true)).toBe(expected);
    expect(view.getInt16(pcm.byteLength - 2, true)).toBe(expected);
  });

  it("streams 128-sample AudioWorklet quanta at 48 kHz and 44.1 kHz without dropping samples or drifting", () => {
    for (const rate of [48_000, 44_100]) {
      // 100 ms of a 440 Hz sine wave, fed both contiguously and in 128-sample quanta.
      const totalIn = rate / 10;
      const full = new Float32Array(totalIn);
      for (let i = 0; i < totalIn; i++) {
        full[i] = 0.6 * Math.sin((2 * Math.PI * 440 * i) / rate);
      }

      const contiguous = resampleTo16kPcm16(full, rate);
      const resampler = new StreamingPcmResampler(rate);
      const streamedChunks: Uint8Array[] = [];
      for (let off = 0; off < full.length; off += 128) {
        const block = full.subarray(off, Math.min(off + 128, full.length));
        const out = resampler.push(block);
        if (out.byteLength > 0) streamedChunks.push(out);
      }
      const streamed = concatenatePcmChunks(streamedChunks);

      // Exact output sample count (1600 samples = 3200 bytes for 100 ms at 16 kHz,
      // within 1 sample for non-integer ratios) and byte-identical to contiguous.
      expect(streamed.byteLength).toBe(contiguous.byteLength);
      expect(streamed.byteLength).toBeGreaterThanOrEqual(1599 * 2);
      expect(streamed.byteLength).toBeLessThanOrEqual(1600 * 2);

      // Verify samples match contiguous resampling within +/- 1 LSB (float rounding).
      const a = new DataView(contiguous.buffer);
      const b = new DataView(streamed.buffer);
      for (let off = 0; off < contiguous.byteLength; off += 2) {
        expect(Math.abs(a.getInt16(off, true) - b.getInt16(off, true))).toBeLessThanOrEqual(1);
      }
    }
  });

  it("returns empty Uint8Array for empty input or invalid sample rate", () => {
    expect(resampleTo16kPcm16(new Float32Array(0), 48_000).byteLength).toBe(0);
    expect(resampleTo16kPcm16(new Float32Array([0.1]), 0).byteLength).toBe(0);
  });

  it("concatenates PCM chunks while enforcing byte cap and 2-byte sample alignment", () => {
    const a = new Uint8Array([1, 2, 3, 4]);
    const b = new Uint8Array([5, 6, 7, 8]);
    const full = concatenatePcmChunks([a, b], 16);
    expect(Array.from(full)).toEqual([1, 2, 3, 4, 5, 6, 7, 8]);

    // Odd maxBytes (5) rounds down to 4 so int16 samples stay aligned.
    const capped = concatenatePcmChunks([a, b], 5);
    expect(Array.from(capped)).toEqual([1, 2, 3, 4]);
    expect(MAX_PCM_BYTES).toBe(TARGET_SAMPLE_RATE * 2 * 60);
  });

  it("computes normalized RMS levels cleanly", () => {
    expect(computeRmsLevel(new Float32Array(0))).toBe(0);
    expect(computeRmsLevel(new Float32Array([0, 0, 0, 0]))).toBe(0);
    const mid = computeRmsLevel(new Float32Array([0.1, -0.1, 0.1, -0.1]));
    expect(mid).toBeGreaterThan(0.2);
    expect(mid).toBeLessThan(0.5);
    expect(computeRmsLevel(new Float32Array([1, -1, 1, -1]))).toBe(1);
  });
});

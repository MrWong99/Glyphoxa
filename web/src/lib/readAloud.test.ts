import { afterEach, describe, expect, it, vi } from "vitest";
import { Code, ConnectError } from "@connectrpc/connect";

import * as audioMod from "@/lib/audio";
import { en, type MessageKey } from "@/i18n";
import {
  MAX_READ_ALOUD_SEGMENT_RUNES,
  formatReadAloudError,
  getReadAloudSnapshot,
  playReadAloud,
  splitReadAloudSegments,
  stopReadAloud,
  stopReadAloudIfOwner,
} from "./readAloud";
import { setVoiceApiClient } from "./voiceApi";

const t = (key: MessageKey, params?: Record<string, string | number>) => {
  let out: string = en[key];
  if (params) {
    for (const [k, v] of Object.entries(params)) {
      out = out.replace(`{${k}}`, String(v));
    }
  }
  return out;
};

describe("readAloud singleton manager", () => {
  afterEach(() => {
    stopReadAloud();
    setVoiceApiClient(null);
    vi.restoreAllMocks();
  });

  it("loads, plays, and returns to idle when playback completes", async () => {
    const phases: string[] = [];
    let endPlayback: (() => void) | undefined;

    vi.spyOn(audioMod, "playAudioBlob").mockImplementation(async (_audio, _mime, opts) => {
      phases.push(getReadAloudSnapshot().phase);
      endPlayback = opts?.onEnded;
    });

    setVoiceApiClient({
      transcribeAudio: vi.fn(),
      readAloud: vi.fn(async () => {
        phases.push(getReadAloudSnapshot().phase);
        return {
          audio: new Uint8Array([1, 2, 3]),
          contentType: "audio/wav",
          provider: "elevenlabs",
          durationMs: 500,
        };
      }),
    });

    const p = playReadAloud("btn-1", { text: "Hello realm" });
    await vi.waitFor(() => expect(endPlayback).toBeDefined());
    expect(getReadAloudSnapshot()).toEqual({ ownerId: "btn-1", phase: "playing" });

    endPlayback?.();
    await expect(p).resolves.toBe(true);
    expect(phases).toEqual(["loading", "playing"]);
    expect(getReadAloudSnapshot()).toEqual({ ownerId: null, phase: "idle" });
  });

  it("aborts and stops the previous clip when a second clip starts", async () => {
    const abortedSignals: boolean[] = [];

    vi.spyOn(audioMod, "playAudioBlob").mockImplementation(async (_audio, _mime, opts) => {
      opts?.signal?.addEventListener("abort", () => abortedSignals.push(true), { once: true });
    });

    setVoiceApiClient({
      transcribeAudio: vi.fn(),
      readAloud: vi.fn(async () => ({
        audio: new Uint8Array([1, 2]),
        contentType: "audio/wav",
        provider: "elevenlabs",
        durationMs: 400,
      })),
    });

    const first = playReadAloud("btn-a", { text: "First clip" });
    await vi.waitFor(() => expect(getReadAloudSnapshot()).toEqual({ ownerId: "btn-a", phase: "playing" }));

    const second = playReadAloud("btn-b", { text: "Second clip" });
    await expect(first).resolves.toBe(false);
    expect(abortedSignals).toEqual([true]);

    await vi.waitFor(() => expect(getReadAloudSnapshot()).toEqual({ ownerId: "btn-b", phase: "playing" }));
    stopReadAloudIfOwner("btn-a"); // wrong owner: keeps playing
    expect(getReadAloudSnapshot().ownerId).toBe("btn-b");

    stopReadAloudIfOwner("btn-b"); // matching owner: stops
    await expect(second).resolves.toBe(false);
    expect(getReadAloudSnapshot()).toEqual({ ownerId: null, phase: "idle" });
  });

  it("formats autoplay, precondition, rate-limit, and allowance errors cleanly", () => {
    const autoplayErr = Object.assign(new Error("blocked"), { name: "NotAllowedError" });
    expect(formatReadAloudError(autoplayErr, t)).toBe(en["voice.errAutoplayBlocked"]);

    expect(formatReadAloudError(new ConnectError("no tts", Code.FailedPrecondition), t)).toBe(
      en["voice.errReadAloudNotConfigured"],
    );
    expect(formatReadAloudError(new ConnectError("slow down", Code.ResourceExhausted), t)).toBe(
      en["voice.errRateLimited"],
    );

    const meta = new Headers({ "Glyphoxa-Error-Reason": "allowance_exhausted" });
    expect(formatReadAloudError(new ConnectError("cap", Code.ResourceExhausted, meta), t)).toBe(
      en["voice.errSpendCap"],
    );
  });

  it("splits long prose (>4,000 runes) into bounded segments and plays them sequentially", async () => {
    // 5,000+ runes (including multi-byte emoji) exceeding the 4,000-rune server Field Cap.
    const sentence = "The ancient dragon slumbers beneath the obsidian spire! 🐉 ";
    const longText = sentence.repeat(100);
    expect(Array.from(longText).length).toBeGreaterThan(4000);

    const segments = splitReadAloudSegments(longText);
    expect(segments.length).toBeGreaterThanOrEqual(3);
    for (const seg of segments) {
      expect(Array.from(seg).length).toBeLessThanOrEqual(MAX_READ_ALOUD_SEGMENT_RUNES);
    }

    const requestedTexts: string[] = [];
    const endCallbacks: Array<() => void> = [];
    vi.spyOn(audioMod, "playAudioBlob").mockImplementation(async (_audio, _mime, opts) => {
      if (opts?.onEnded) endCallbacks.push(opts.onEnded);
    });

    setVoiceApiClient({
      transcribeAudio: vi.fn(),
      readAloud: vi.fn(async (req) => {
        requestedTexts.push(req.text);
        return {
          audio: new Uint8Array([82, 73, 70, 70]),
          contentType: "audio/wav",
          provider: "elevenlabs",
          durationMs: 300,
        };
      }),
    });

    const p = playReadAloud("long-wiki", { text: longText, campaignId: "camp-1" });

    for (let i = 0; i < segments.length; i++) {
      await vi.waitFor(() => expect(endCallbacks.length).toBe(i + 1));
      expect(Array.from(requestedTexts[i]).length).toBeLessThanOrEqual(4000);
      endCallbacks[i]();
    }

    await expect(p).resolves.toBe(true);
    expect(requestedTexts).toEqual(segments);
    expect(getReadAloudSnapshot()).toEqual({ ownerId: null, phase: "idle" });
  });
});

import { afterEach, describe, expect, it, vi } from "vitest";
import { Code, ConnectError } from "@connectrpc/connect";
import { createConnectTransport } from "@connectrpc/connect-web";

import { VoiceService } from "@gen/glyphoxa/management/v1/management_pb";
import { readCookie } from "@/lib/transport";
import {
  createVoiceApiClient,
  readAloud,
  setVoiceApiClient,
  transcribeAudio,
} from "./voiceApi";

function makeTestTransport(fetchImpl: typeof fetch) {
  return createConnectTransport({
    baseUrl: "/api",
    useBinaryFormat: false,
    fetch: fetchImpl,
    interceptors: [
      (next) => (req) => {
        const token = readCookie("glyphoxa_csrf");
        if (token) req.header.set("X-CSRF-Token", token);
        return next(req);
      },
    ],
  });
}

describe("voiceApi generated VoiceService Connect client", () => {
  afterEach(() => {
    setVoiceApiClient(null);
    document.cookie = "glyphoxa_csrf=; Max-Age=0; path=/";
  });

  it("calls VoiceService.transcribeAudio with CSRF header, signal, and PCM bytes", async () => {
    document.cookie = "glyphoxa_csrf=csrf-tok-123; path=/";
    const fetchSpy = vi.fn(async () =>
      new Response(
        JSON.stringify({
          text: "Greetings traveler",
          language: "en",
          provider: "elevenlabs",
          durationMs: 1200,
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      ),
    );
    setVoiceApiClient(createVoiceApiClient(makeTestTransport(fetchSpy as unknown as typeof fetch)));

    const ac = new AbortController();
    const audio = new Uint8Array([10, 20, 30, 40]);
    const res = await transcribeAudio(
      { audio, campaignId: "camp-1", language: "en" },
      { signal: ac.signal },
    );

    expect(res).toEqual({
      text: "Greetings traveler",
      language: "en",
      provider: "elevenlabs",
      durationMs: 1200,
    });
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    const [url, init] = fetchSpy.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe(`/api/${VoiceService.typeName}/TranscribeAudio`);
    const headers = new Headers(init.headers);
    expect(headers.get("X-CSRF-Token")).toBe("csrf-tok-123");
    expect(init.signal).toBeDefined();
    const rawBody =
      typeof init.body === "string"
        ? init.body
        : new TextDecoder().decode(init.body as Uint8Array);
    const parsed = JSON.parse(rawBody);
    expect(parsed).toEqual({
      audio: "ChQeKA==",
      format: "pcm_s16le_16",
      campaignId: "camp-1",
      language: "en",
    });
  });

  it("calls VoiceService.readAloud, decodes WAV bytes, and preserves ConnectError metadata", async () => {
    const wav = new Uint8Array([82, 73, 70, 70]); // "RIFF" -> base64 "UklGRg=="
    const okFetch = vi.fn(async () =>
      new Response(
        JSON.stringify({
          audio: "UklGRg==",
          contentType: "audio/wav",
          provider: "elevenlabs",
          durationMs: 850,
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      ),
    );
    setVoiceApiClient(createVoiceApiClient(makeTestTransport(okFetch as unknown as typeof fetch)));

    const ok = await readAloud({ text: "Beware the fog.", campaignId: "camp-1" });
    expect(ok.audio).toEqual(wav);
    expect(ok.contentType).toBe("audio/wav");
    expect(ok.provider).toBe("elevenlabs");
    expect(ok.durationMs).toBe(850);

    const errFetch = vi.fn(async () =>
      new Response(
        JSON.stringify({ code: "resource_exhausted", message: "monthly cap reached" }),
        {
          status: 429,
          headers: {
            "Content-Type": "application/json",
            "Glyphoxa-Error-Reason": "allowance_exhausted",
          },
        },
      ),
    );
    setVoiceApiClient(createVoiceApiClient(makeTestTransport(errFetch as unknown as typeof fetch)));

    let caught: unknown;
    try {
      await readAloud({ text: "Too much" });
    } catch (err) {
      caught = err;
    }
    expect(caught).toBeInstanceOf(ConnectError);
    const ce = caught as ConnectError;
    expect(ce.code).toBe(Code.ResourceExhausted);
    expect(ce.metadata.get("Glyphoxa-Error-Reason")).toBe("allowance_exhausted");
  });
});

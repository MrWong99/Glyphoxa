import { createClient, type Transport } from "@connectrpc/connect";

import { VoiceService } from "@gen/glyphoxa/management/v1/management_pb";
import { transport } from "@/lib/transport";

// Thin typed Connect client adapter for VoiceService.TranscribeAudio and
// VoiceService.ReadAloud (ADR-0077), backed by the generated protobuf-es
// VoiceService client and the shared Connect transport (CSRF + same-origin
// cookie auth).

export type AudioFormat = "pcm_s16le_16" | "wav";

export interface TranscribeAudioRequest {
  audio: Uint8Array;
  campaignId?: string;
  language?: string;
  format?: AudioFormat;
}

export interface TranscribeAudioResponse {
  text: string;
  language: string;
  provider: string;
  durationMs: number;
}

export interface ReadAloudRequest {
  text: string;
  campaignId?: string;
  agentId?: string;
  provider?: string;
  voiceId?: string;
  language?: string;
}

export interface ReadAloudResponse {
  audio: Uint8Array;
  contentType: string;
  provider: string;
  durationMs: number;
}

export interface VoiceApiCallOptions {
  signal?: AbortSignal;
}

export interface VoiceApiClient {
  transcribeAudio(
    req: TranscribeAudioRequest,
    opts?: VoiceApiCallOptions,
  ): Promise<TranscribeAudioResponse>;
  readAloud(
    req: ReadAloudRequest,
    opts?: VoiceApiCallOptions,
  ): Promise<ReadAloudResponse>;
}

/** Builds a VoiceApiClient backed by the generated VoiceService Connect client. */
export function createVoiceApiClient(rpcTransport: Transport): VoiceApiClient {
  const client = createClient(VoiceService, rpcTransport);
  return {
    async transcribeAudio(req, opts) {
      const res = await client.transcribeAudio(
        {
          audio: req.audio,
          campaignId: req.campaignId ?? "",
          language: req.language ?? "",
          format: req.format ?? "pcm_s16le_16",
        },
        { signal: opts?.signal },
      );
      return {
        text: res.text,
        language: res.language,
        provider: res.provider,
        durationMs: res.durationMs,
      };
    },

    async readAloud(req, opts) {
      const res = await client.readAloud(
        {
          text: req.text,
          campaignId: req.campaignId ?? "",
          agentId: req.agentId ?? "",
          provider: req.provider ?? "",
          voiceId: req.voiceId ?? "",
          language: req.language ?? "",
        },
        { signal: opts?.signal },
      );
      return {
        audio: res.audio,
        contentType: res.contentType || "audio/wav",
        provider: res.provider,
        durationMs: res.durationMs,
      };
    },
  };
}

const defaultClient: VoiceApiClient = createVoiceApiClient(transport);

let activeClient: VoiceApiClient = defaultClient;

/** Replaces the Voice API client (for unit tests); pass null to restore default. */
export function setVoiceApiClient(client: VoiceApiClient | null): void {
  activeClient = client ?? defaultClient;
}

export function transcribeAudio(
  req: TranscribeAudioRequest,
  opts?: VoiceApiCallOptions,
): Promise<TranscribeAudioResponse> {
  return activeClient.transcribeAudio(req, opts);
}

export function readAloud(
  req: ReadAloudRequest,
  opts?: VoiceApiCallOptions,
): Promise<ReadAloudResponse> {
  return activeClient.readAloud(req, opts);
}

import { useCallback, useEffect, useRef, useState } from "react";
import { Code, ConnectError } from "@connectrpc/connect";
import { toast } from "sonner";

import { useCampaignId } from "@/app/CampaignScope";
import { useI18n, type TFunc } from "@/i18n";
import {
  MAX_RECORDING_MS,
  SILENCE_PEAK_THRESHOLD,
  VoiceRecorderError,
  startAudioRecorder,
  type AudioRecorderSession,
  type RecordedAudio,
} from "@/lib/audioRecorder";
import {
  errorMessage,
  isAllowanceExhausted,
  isPaidCallsBusy,
  isPlatformBudgetExhausted,
} from "@/lib/connectError";
import { transcribeAudio } from "@/lib/voiceApi";

export type DictationStatus = "idle" | "requesting" | "recording" | "transcribing" | "error";

export interface UseVoiceDictationOptions {
  /** Called with the trimmed transcribed text when STT succeeds. */
  onTranscript: (text: string) => void;
  /** Override Campaign Scope ID (defaults to active /c/:campaignId scope). */
  campaignId?: string;
  /** Override BCP-47 language fallback (defaults to active Display Language). */
  language?: string;
  /** Maximum recording length in ms (defaults to 60s to stay under 2 MiB Field Cap). */
  maxDurationMs?: number;
  /** Disable dictation (also cancels any active recording). */
  disabled?: boolean;
  /** Surface errors via sonner toast (default true). */
  showToast?: boolean;
}

export interface VoiceDictationState {
  status: DictationStatus;
  /** Live normalized microphone level in [0, 1] while recording. */
  level: number;
  /** Elapsed recording duration in milliseconds. */
  durationMs: number;
  /** Maximum allowed recording duration in milliseconds. */
  maxDurationMs: number;
  /** Localized error text from the most recent failed attempt, or null. */
  error: string | null;
  start: () => Promise<void>;
  stop: () => Promise<void>;
  cancel: () => void;
  toggle: () => void;
}

export function formatDictationError(err: unknown, t: TFunc): string {
  if (err instanceof VoiceRecorderError) {
    switch (err.code) {
      case "insecure_context":
        return t("voice.errInsecureContext");
      case "unsupported":
        return t("voice.errUnsupported");
      case "permission_denied":
        return t("voice.errPermissionDenied");
      case "no_device":
        return t("voice.errNoDevice");
      default:
        return t("voice.errTranscribeFailed", { message: err.message });
    }
  }
  const ce = ConnectError.from(err);
  if (isAllowanceExhausted(ce) || isPlatformBudgetExhausted(ce)) {
    return t("voice.errSpendCap");
  }
  if (isPaidCallsBusy(ce) || ce.code === Code.ResourceExhausted) {
    return t("voice.errRateLimited");
  }
  if (ce.code === Code.FailedPrecondition) {
    return t("voice.errNotConfigured");
  }
  return t("voice.errTranscribeFailed", { message: errorMessage(ce) });
}

// Singleton coordination across multiple VoiceMicButton / useVoiceDictation
// instances: starting a new dictation cancels any previously active capture
// so two buttons can never open simultaneous getUserMedia / AudioContext loops.
let activeDictation: { id: symbol; cancel: () => void } | null = null;

export function useVoiceDictation({
  onTranscript,
  campaignId: campaignIdProp,
  language: languageProp,
  maxDurationMs = MAX_RECORDING_MS,
  disabled = false,
  showToast = true,
}: UseVoiceDictationOptions): VoiceDictationState {
  const { t, lang } = useI18n();
  const scopedCampaignId = useCampaignId();
  const campaignId = campaignIdProp ?? scopedCampaignId;
  const language = languageProp ?? lang;

  const [status, setStatus] = useState<DictationStatus>("idle");
  const [level, setLevel] = useState(0);
  const [durationMs, setDurationMs] = useState(0);
  const [error, setError] = useState<string | null>(null);

  const statusRef = useRef<DictationStatus>("idle");
  const recorderRef = useRef<AudioRecorderSession | null>(null);
  const abortRef = useRef<AbortController | null>(null);
  const mountedRef = useRef(true);
  const instanceIdRef = useRef<symbol | null>(null);
  if (instanceIdRef.current === null) {
    instanceIdRef.current = Symbol("voice-dictation");
  }
  const onTranscriptRef = useRef(onTranscript);
  onTranscriptRef.current = onTranscript;
  const tRef = useRef(t);
  tRef.current = t;

  const updateStatus = useCallback((next: DictationStatus) => {
    statusRef.current = next;
    if (mountedRef.current) setStatus(next);
  }, []);

  const fail = useCallback(
    (msg: string) => {
      if (mountedRef.current) {
        setError(msg);
        setLevel(0);
        setDurationMs(0);
      }
      updateStatus("error");
      if (showToast) toast.error(msg);
    },
    [showToast, updateStatus],
  );

  const transcribeRecorded = useCallback(
    async (recorded: RecordedAudio) => {
      if (!mountedRef.current) return;
      if (recorded.audio.byteLength === 0 || recorded.peakLevel < SILENCE_PEAK_THRESHOLD) {
        fail(tRef.current("voice.errEmptyRecording"));
        return;
      }

      updateStatus("transcribing");
      setLevel(0);

      const ctrl = new AbortController();
      abortRef.current = ctrl;
      try {
        const res = await transcribeAudio(
          {
            audio: recorded.audio,
            campaignId: campaignId || undefined,
            language: language || undefined,
            format: "pcm_s16le_16",
          },
          { signal: ctrl.signal },
        );
        if (!mountedRef.current || ctrl.signal.aborted) return;
        const text = res.text.trim();
        if (text === "") {
          fail(tRef.current("voice.errEmptyRecording"));
          return;
        }
        setError(null);
        setDurationMs(0);
        if (activeDictation?.id === instanceIdRef.current) activeDictation = null;
        updateStatus("idle");
        onTranscriptRef.current(text);
      } catch (err) {
        if (!mountedRef.current || ctrl.signal.aborted) return;
        if (activeDictation?.id === instanceIdRef.current) activeDictation = null;
        if ((err as { name?: string } | null)?.name === "AbortError") {
          updateStatus("idle");
          return;
        }
        fail(formatDictationError(err, tRef.current));
      } finally {
        if (abortRef.current === ctrl) abortRef.current = null;
      }
    },
    [campaignId, language, fail, updateStatus],
  );

  const cancel = useCallback(() => {
    if (activeDictation?.id === instanceIdRef.current) {
      activeDictation = null;
    }
    const rec = recorderRef.current;
    recorderRef.current = null;
    rec?.cancel();

    const ctrl = abortRef.current;
    abortRef.current = null;
    ctrl?.abort();

    if (mountedRef.current) {
      setLevel(0);
      setDurationMs(0);
      setError(null);
    }
    updateStatus("idle");
  }, [updateStatus]);

  const start = useCallback(async () => {
    if (disabled) return;
    if (
      statusRef.current === "requesting" ||
      statusRef.current === "recording" ||
      statusRef.current === "transcribing"
    ) {
      return;
    }

    // Cancel any other active dictation button before acquiring the mic.
    if (activeDictation && activeDictation.id !== instanceIdRef.current) {
      activeDictation.cancel();
    }
    activeDictation = { id: instanceIdRef.current!, cancel };

    setError(null);
    setLevel(0);
    setDurationMs(0);
    updateStatus("requesting");

    try {
      const session = await startAudioRecorder(
        {
          onLevel: (lvl) => {
            if (mountedRef.current && statusRef.current === "recording") {
              setLevel(lvl);
            }
          },
          onDuration: (ms) => {
            if (mountedRef.current && statusRef.current === "recording") {
              setDurationMs(ms);
            }
          },
          onAutoStop: (recorded) => {
            recorderRef.current = null;
            if (!mountedRef.current) return;
            if (showToast) {
              toast.info(
                tRef.current("voice.dictateMaxReached", {
                  seconds: Math.round(maxDurationMs / 1000),
                }),
              );
            }
            void transcribeRecorded(recorded);
          },
        },
        maxDurationMs,
      );

      // If cancelled or unmounted while waiting on getUserMedia permission prompt:
      const latestStatus = (): DictationStatus => statusRef.current;
      if (!mountedRef.current || latestStatus() !== "requesting") {
        session.cancel();
        return;
      }

      recorderRef.current = session;
      updateStatus("recording");
    } catch (err) {
      if (!mountedRef.current) return;
      if (activeDictation?.id === instanceIdRef.current) activeDictation = null;
      fail(formatDictationError(err, tRef.current));
    }
  }, [disabled, maxDurationMs, showToast, cancel, fail, transcribeRecorded, updateStatus]);

  const stop = useCallback(async () => {
    const rec = recorderRef.current;
    if (!rec) {
      if (statusRef.current === "requesting") {
        cancel();
      }
      return;
    }
    recorderRef.current = null;
    const recorded = await rec.stop();
    await transcribeRecorded(recorded);
  }, [cancel, transcribeRecorded]);

  const toggle = useCallback(() => {
    if (statusRef.current === "recording" || statusRef.current === "requesting") {
      void stop();
    } else if (statusRef.current === "idle" || statusRef.current === "error") {
      void start();
    }
  }, [start, stop]);

  // Escape cancels an active recording from anywhere on the page.
  useEffect(() => {
    if (status !== "recording" && status !== "requesting") return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        event.preventDefault();
        event.stopPropagation();
        cancel();
      }
    };
    window.addEventListener("keydown", onKeyDown, true);
    return () => window.removeEventListener("keydown", onKeyDown, true);
  }, [status, cancel]);

  // Cancel if disabled flips true mid-recording.
  useEffect(() => {
    if (disabled && statusRef.current !== "idle") {
      cancel();
    }
  }, [disabled, cancel]);

  // Always release microphone tracks and abort pending uploads on unmount.
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (activeDictation?.id === instanceIdRef.current) {
        activeDictation = null;
      }
      recorderRef.current?.cancel();
      recorderRef.current = null;
      abortRef.current?.abort();
      abortRef.current = null;
    };
  }, []);

  return {
    status,
    level,
    durationMs,
    maxDurationMs,
    error,
    start,
    stop,
    cancel,
    toggle,
  };
}

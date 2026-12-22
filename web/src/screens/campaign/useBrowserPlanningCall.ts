import { useCallback, useEffect, useRef, useState } from "react";

import type { TFunc } from "@/i18n";
import {
  BrowserPlanningCallClient,
  type BrowserCallActivity,
  type BrowserCallEnded,
  type BrowserCallError,
  type BrowserCallStatus,
  type BrowserCallTranscript,
} from "@/lib/browserPlanningCall";

import { planningCallEndCode, planningCallEndMessage } from "./planningCallReason";

// React hook wrapping BrowserPlanningCallClient for the Planning panel (ADR-0079).
// Owns the live WebSocket + mic + playback client for the active tab, surfaces
// reactive UI state (status, activity, mute, mic level, live transcript, ended
// and error notices), triggers live thread refreshes on final transcripts, and
// guarantees cleanup on unmount or campaign change.

export interface UseBrowserPlanningCallOptions {
  campaignId: string;
  /** Called whenever a final spoken transcript arrives so the thread refreshes live. */
  onTranscriptFinal?: (transcript: BrowserCallTranscript, threadId: string) => void;
  /** Called when a call becomes ready, ends, or fails so server call state refreshes. */
  onLifecycleChange?: () => void;
}

export interface BrowserCallEndedNotice {
  threadId: string;
  reason: string;
  message?: string;
}

export function browserCallErrorMessage(err: BrowserCallError, t: TFunc): string {
  switch (err.code) {
    case "permission_denied":
      return t("voice.errPermissionDenied");
    case "no_device":
      return t("voice.errNoDevice");
    case "insecure_context":
      return t("voice.errInsecureContext");
    case "unsupported":
      return t("voice.errUnsupported");
    case "device_error":
      return t("voice.browserCallErrDevice", { message: err.message });
    case "conflict":
      return t("voice.browserCallErrConflict");
    case "unauthorized":
      return t("voice.browserCallErrUnauthorized");
    case "forbidden":
      return t("voice.browserCallErrForbidden");
    case "not_configured":
      return t("voice.browserCallErrNotConfigured");
    case "spend_cap":
      return t("voice.browserCallErrSpendCap");
    case "allowance_exhausted":
      return t("voice.browserCallErrAllowance");
    case "connection_lost":
      return t("voice.browserCallErrConnectionLost");
    case "server_error":
      return t("voice.browserCallErrServer", { message: err.message });
  }
}

export function browserCallEndMessage(ended: BrowserCallEnded, t: TFunc): string {
  const code = planningCallEndCode(ended.reason);
  if (code === "error") {
    const detail = ended.message?.trim() ?? "";
    return detail !== ""
      ? t("chat.callEndedFailed", { detail })
      : t("chat.callEndedFailedBare");
  }
  return planningCallEndMessage(ended.reason, t);
}

export function useBrowserPlanningCall({
  campaignId,
  onTranscriptFinal,
  onLifecycleChange,
}: UseBrowserPlanningCallOptions) {
  const [status, setStatus] = useState<BrowserCallStatus>("idle");
  const [activeCampaignId, setActiveCampaignId] = useState<string | null>(null);
  const [activeThreadId, setActiveThreadId] = useState<string | null>(null);
  const [butlerName, setButlerName] = useState("");
  const [activity, setActivity] = useState<BrowserCallActivity>("idle");
  const [muted, setMutedState] = useState(false);
  const [micLevel, setMicLevel] = useState(0);
  const [startedMs, setStartedMs] = useState<number | null>(null);
  const [lastTranscript, setLastTranscript] = useState<BrowserCallTranscript | null>(null);
  const [ended, setEnded] = useState<BrowserCallEndedNotice | null>(null);
  const [error, setError] = useState<BrowserCallError | null>(null);

  const clientRef = useRef<BrowserPlanningCallClient | null>(null);
  const onTranscriptFinalRef = useRef(onTranscriptFinal);
  const onLifecycleChangeRef = useRef(onLifecycleChange);
  onTranscriptFinalRef.current = onTranscriptFinal;
  onLifecycleChangeRef.current = onLifecycleChange;

  const disposeClient = useCallback(() => {
    const current = clientRef.current;
    if (!current) return;
    clientRef.current = null;
    current.dispose();
  }, []);

  // Guarantee cleanup on unmount or campaign switch.
  useEffect(() => {
    return () => {
      disposeClient();
    };
  }, [campaignId, disposeClient]);

  // Reset local state when switching campaigns.
  const prevCampaignRef = useRef(campaignId);
  useEffect(() => {
    if (prevCampaignRef.current === campaignId) return;
    prevCampaignRef.current = campaignId;
    setStatus("idle");
    setActiveCampaignId(null);
    setActiveThreadId(null);
    setButlerName("");
    setActivity("idle");
    setMutedState(false);
    setMicLevel(0);
    setStartedMs(null);
    setLastTranscript(null);
    setEnded(null);
    setError(null);
  }, [campaignId]);

  const start = useCallback(
    async (threadId: string) => {
      disposeClient();
      setEnded(null);
      setError(null);
      setButlerName("");
      setActivity("idle");
      setMutedState(false);
      setMicLevel(0);
      setLastTranscript(null);
      setActiveCampaignId(campaignId);
      setActiveThreadId(threadId);
      setStartedMs(Date.now());
      setStatus("connecting");

      let resolvedThreadId = threadId;

      const client = new BrowserPlanningCallClient({
        campaignId,
        threadId,
        callbacks: {
          onStatusChange: (nextStatus) => {
            if (clientRef.current !== client) return;
            setStatus(nextStatus);
          },
          onActivityChange: (nextActivity) => {
            if (clientRef.current !== client) return;
            setActivity(nextActivity);
          },
          onReady: (info) => {
            if (clientRef.current !== client) return;
            resolvedThreadId = info.threadId || threadId;
            setActiveThreadId(resolvedThreadId);
            setButlerName(info.butlerName);
            setStartedMs(Date.now());
            onLifecycleChangeRef.current?.();
          },
          onTranscript: (transcript) => {
            if (clientRef.current !== client) return;
            setLastTranscript(transcript);
            if (transcript.final) {
              onTranscriptFinalRef.current?.(transcript, resolvedThreadId);
            }
          },
          onLevel: (level) => {
            if (clientRef.current !== client) return;
            setMicLevel((prev) => (level === 0 || Math.abs(level - prev) >= 0.02 ? level : prev));
          },
          onMutedChange: (nextMuted) => {
            if (clientRef.current !== client) return;
            setMutedState(nextMuted);
          },
          onEnded: (info) => {
            if (clientRef.current === client) {
              clientRef.current = null;
            }
            setStatus("idle");
            setActivity("idle");
            setMicLevel(0);
            setStartedMs(null);
            setEnded({ threadId: resolvedThreadId, reason: info.reason, message: info.message });
            onLifecycleChangeRef.current?.();
          },
          onError: (err) => {
            if (clientRef.current === client && client.currentStatus === "error") {
              clientRef.current = null;
              setStartedMs(null);
              setMicLevel(0);
              setActivity("idle");
            }
            setError(err);
            onLifecycleChangeRef.current?.();
          },
        },
      });

      clientRef.current = client;
      try {
        await client.start();
      } catch (err) {
        if (clientRef.current === client) {
          clientRef.current = null;
        }
        setStartedMs(null);
        throw err;
      }
    },
    [campaignId, disposeClient],
  );

  const stop = useCallback(() => {
    const client = clientRef.current;
    if (!client) return;
    client.stop();
  }, []);

  const setMuted = useCallback((nextMuted: boolean) => {
    clientRef.current?.setMuted(nextMuted);
  }, []);

  const toggleMute = useCallback(() => {
    clientRef.current?.toggleMute();
  }, []);

  const bargeIn = useCallback(() => {
    clientRef.current?.bargeIn();
  }, []);

  const dismissNotice = useCallback(() => {
    setEnded(null);
    setError(null);
    if (status === "error") {
      setStatus("idle");
    }
  }, [status]);

  const running = status === "connecting" || status === "active" || status === "ending";

  return {
    status,
    running,
    campaignId: activeCampaignId,
    threadId: activeThreadId,
    butlerName,
    activity,
    muted,
    micLevel,
    startedMs,
    lastTranscript,
    ended,
    error,
    start,
    stop,
    setMuted,
    toggleMute,
    bargeIn,
    dismissNotice,
  };
}

export type BrowserPlanningCallView = ReturnType<typeof useBrowserPlanningCall>;

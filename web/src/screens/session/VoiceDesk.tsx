import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type PointerEvent,
  type ReactNode,
} from "react";
import { createQueryOptions, useTransport } from "@connectrpc/connect-query";
import { useQueries } from "@tanstack/react-query";
import { Check, EarOff, Loader2, Lock, MessageSquareQuote, Mic, Pencil, Square, X } from "lucide-react";

import { CampaignService } from "@gen/glyphoxa/management/v1/management_pb";
import { useActionHost } from "@/actions/ActionHost";
import { inlineReporter, type InlineStatus } from "@/actions/reporters";
import type { FormName, Invocation, Outcome, Prefill, Reporter } from "@/actions/types";
import {
  pinLabel,
  useMapSource,
  useMuteTargetSource,
  usePuppetSource,
  useSceneSource,
} from "@/actions/useActionSources";
import { useCampaignId } from "@/app/CampaignScope";
import { useScreenNav } from "@/app/screenNav";
import { Alert } from "@/components/ui/Alert";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { Switch } from "@/components/ui/Switch";
import { useVoiceDictation, type DictationStatus } from "@/hooks/useVoiceDictation";
import { useI18n, type TFunc } from "@/i18n";
import {
  parseVoiceCommand,
  resolveVoiceCandidate,
  type ParsedVoiceCommand,
  type VoiceCandidate,
  type VoiceCommandAction,
  type VoiceCommandReason,
  type VoiceDeskMode,
  type VoiceEntity,
  type VoicePinEntity,
} from "./voiceCommandParser";

import "./voiceDesk.css";

// Push-to-Talk GM Voice Desk (ADR-0078):
// Ergonomic GM-only voice control strip docked inside ActionBar. Provides:
//   - Target NPC / active Stand-in selector (remembered per session)
//   - 3 Hold-to-Talk / Click-to-Toggle PTT buttons:
//       * Command (Smart bilingual EN+DE parser, hotkey Alt+Space)
//       * Whisper (/direct — private GM directive, never broadcast to room)
//       * Speak   (/say    — verbatim NPC speech)
//   - Auto-Send toggle (persisted in localStorage, default OFF for safety)
//   - Safe Preview Strip with Execute (Enter), Edit in form, Candidate chips,
//     and Dismiss (Esc)

export const AUTO_SEND_STORAGE_KEY = "gx-voice-desk-autosend";
const HOLD_THRESHOLD_MS = 250;
const MAX_PIN_MAPS = 10;

export interface VoiceDeskProps {
  /** Optional inline reporter (passed by ActionBar so outcomes appear in BarStatus). */
  report?: () => Reporter;
  /** Open an ActionBar form prefilled with parsed values (falls back to host.openForm). */
  onOpenForm?: (name: FormName, prefill: Prefill) => void;
  /** Prefill the ActionBar slash command line for non-form actions. */
  onPrefillLine?: (text: string) => void;
}

function readAutoSend(): boolean {
  try {
    return localStorage.getItem(AUTO_SEND_STORAGE_KEY) === "true";
  } catch {
    return false;
  }
}

function writeAutoSend(enabled: boolean): void {
  try {
    localStorage.setItem(AUTO_SEND_STORAGE_KEY, enabled ? "true" : "false");
  } catch {
    // storage unavailable (privacy mode)
  }
}

function readSessionTarget(key: string): string {
  try {
    return sessionStorage.getItem(key) ?? "";
  } catch {
    return "";
  }
}

function writeSessionTarget(key: string, id: string): void {
  try {
    if (id === "") sessionStorage.removeItem(key);
    else sessionStorage.setItem(key, id);
  } catch {
    // storage unavailable
  }
}

function typingElsewhere(target: EventTarget | null): boolean {
  if (!(target instanceof Element)) return false;
  return target.closest('input, textarea, select, [contenteditable]:not([contenteditable="false"])') !== null;
}

function actionToInvocation(action: VoiceCommandAction): Invocation {
  switch (action.kind) {
    case "direct":
      return { action: "direct", agentId: action.agentId, name: action.agentName, note: action.text, turns: 0 };
    case "say":
      return { action: "say", agentId: action.agentId, name: action.agentName, text: action.text };
    case "scene":
      return { action: "scene", sceneId: action.sceneId, name: action.sceneName };
    case "where":
      return {
        action: "where",
        mapId: action.mapId,
        mapName: action.mapName,
        pinId: action.pinId,
        pinLabel: action.pinLabel,
      };
    case "roll":
      return { action: "roll", expression: action.baseExpression };
    case "clip":
      return { action: "clip", seconds: action.seconds };
    case "record":
      return { action: "record", mode: action.mode };
    case "mute":
      return { action: "mute", agentId: action.agentId, name: action.agentName, muted: action.muted };
    case "muteall":
      return { action: "muteall", muted: action.muted };
  }
}

function adjustRollOutcome(action: Extract<VoiceCommandAction, { kind: "roll" }>, outcome: Outcome, t: TFunc): Outcome {
  if (outcome.kind !== "done" || !outcome.roll) return outcome;
  if (action.modifier === 0 && action.keep === undefined) return outcome;

  const rolls = outcome.roll.rolls;
  let base = outcome.roll.total;
  if (action.keep === "kh1" && rolls.length > 0) base = Math.max(...rolls);
  else if (action.keep === "kl1" && rolls.length > 0) base = Math.min(...rolls);
  const total = base + action.modifier;

  return {
    kind: "done",
    message: t("voice.deskRolledAdjusted", {
      expr: action.expression,
      rolls: rolls.join(", "),
      total,
    }),
    roll: {
      ...outcome.roll,
      expression: action.expression,
      total,
    },
  };
}

function actionBadgeLabel(parsed: ParsedVoiceCommand, t: TFunc): string | null {
  if (parsed.confidence === "unknown") return null;
  const act = parsed.action;
  if (!act) return null;
  switch (act.kind) {
    case "direct":
      return act.agentName
        ? t("voice.deskActionDirect", { name: act.agentName })
        : t("voice.deskActionDirectNoTarget");
    case "say":
      return act.agentName ? t("voice.deskActionSay", { name: act.agentName }) : t("voice.deskActionSayNoTarget");
    case "scene":
      return act.clear
        ? t("voice.deskActionSceneClear")
        : act.sceneName
          ? t("voice.deskActionScene", { name: act.sceneName })
          : t("actions.sceneTitle");
    case "where": {
      if (act.clear) return t("voice.deskActionWhereClear");
      const place = act.mapName
        ? act.pinLabel
          ? `${act.mapName} · ${act.pinLabel}`
          : act.mapName
        : "";
      return place ? t("voice.deskActionWhere", { place }) : t("actions.whereTitle");
    }
    case "roll":
      return t("voice.deskActionRoll", { expr: act.expression });
    case "clip":
      return act.label ? t("voice.deskActionClipLabel", { label: act.label }) : t("voice.deskActionClip");
    case "record":
      return t(act.mode === "start" ? "voice.deskActionRecordStart" : "voice.deskActionRecordStop");
    case "mute":
      return act.agentName
        ? t(act.muted ? "voice.deskActionMute" : "voice.deskActionUnmute", { name: act.agentName })
        : t("actions.muteTitle");
    case "muteall":
      return t(act.muted ? "voice.deskActionMuteAll" : "voice.deskActionUnmuteAll");
  }
}

function reasonText(reason: VoiceCommandReason, t: TFunc): string {
  switch (reason) {
    case "no_target_selected":
      return t("voice.deskReasonNoTarget");
    case "target_not_found":
      return t("voice.deskReasonTargetNotFound");
    case "target_ambiguous":
      return t("voice.deskReasonTargetAmbiguous");
    case "missing_text":
      return t("voice.deskReasonMissingText");
    case "scene_not_found":
      return t("voice.deskReasonSceneNotFound");
    case "scene_ambiguous":
      return t("voice.deskReasonSceneAmbiguous");
    case "location_not_found":
      return t("voice.deskReasonLocationNotFound");
    case "location_ambiguous":
      return t("voice.deskReasonLocationAmbiguous");
    case "invalid_dice":
      return t("voice.deskReasonInvalidDice");
    case "dice_out_of_range":
      return t("voice.deskReasonDiceRange");
    case "empty_transcript":
      return t("voice.errEmptyRecording");
    case "unrecognized":
      return t("voice.deskReasonUnrecognized");
  }
}

function formTargetFor(parsed: ParsedVoiceCommand): { form: FormName; prefill: Prefill } | null {
  if (parsed.confidence === "unknown") {
    if (parsed.reason === "invalid_dice" || parsed.reason === "dice_out_of_range") {
      return { form: "roll", prefill: {} };
    }
    return null;
  }
  const act = parsed.action;
  if (!act) return null;
  switch (act.kind) {
    case "direct": {
      const prefill: Prefill = {};
      if (act.agentId) prefill.as = act.agentId;
      if (act.text) prefill.note = act.text;
      return { form: "direct", prefill };
    }
    case "say": {
      const prefill: Prefill = {};
      if (act.agentId) prefill.as = act.agentId;
      if (act.text) prefill.text = act.text;
      return { form: "say", prefill };
    }
    case "roll":
      return { form: "roll", prefill: { dice: act.baseExpression } };
    case "where": {
      const prefill: Prefill = {};
      if (act.clear) prefill.map = "none";
      else if (act.mapId) prefill.map = act.mapId;
      if (act.pinId) prefill.at = act.pinId;
      return { form: "where", prefill };
    }
    default:
      return null;
  }
}

function slashLineFor(parsed: ParsedVoiceCommand): string {
  if (parsed.confidence === "unknown") return `/${parsed.transcript.trim().replace(/^\/+/, "")}`;
  const act = parsed.action;
  if (!act) return "/";
  switch (act.kind) {
    case "scene":
      if (act.clear) return "/scene none";
      return act.sceneName ? `/scene ${act.sceneName}` : "/scene ";
    case "clip":
      return act.seconds > 0 ? `/clip ${act.seconds}` : "/clip ";
    case "record":
      return `/record ${act.mode}`;
    case "mute":
      return act.agentName ? `/mute ${act.agentName}${act.muted ? "" : " off"}` : "/mute ";
    case "muteall":
      return act.muted ? "/muteall" : "/muteall off";
    default:
      return "/";
  }
}

interface PttButtonProps {
  mode: VoiceDeskMode;
  label: string;
  ariaLabel: string;
  stopLabel: string;
  title?: string;
  icon: ReactNode;
  extraIcon?: ReactNode;
  hotkeyHint?: string;
  ariaKeyshortcuts?: string;
  active: boolean;
  status: DictationStatus;
  level: number;
  disabled?: boolean;
  onActivate?: () => void;
  onStartHold: (mode: VoiceDeskMode) => boolean;
  onStopHold: () => void;
  onCancelHold: () => void;
  onToggle: (mode: VoiceDeskMode) => void;
}

function PttButton({
  mode,
  label,
  ariaLabel,
  stopLabel,
  title,
  icon,
  extraIcon,
  hotkeyHint,
  ariaKeyshortcuts,
  active,
  status,
  level,
  disabled = false,
  onActivate,
  onStartHold,
  onStopHold,
  onCancelHold,
  onToggle,
}: PttButtonProps) {
  const buttonRef = useRef<HTMLButtonElement | null>(null);
  const holdTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const holdModeRef = useRef(false);
  const activePointerIdRef = useRef<number | null>(null);
  const suppressNextClickRef = useRef(false);
  const windowCleanupRef = useRef<(() => void) | null>(null);

  const isRecording = active && status === "recording";
  const isBusy = active && (status === "requesting" || status === "transcribing");
  const isOtherBusy = !active && status === "transcribing";

  const clearHoldTimer = useCallback(() => {
    if (holdTimerRef.current !== null) {
      clearTimeout(holdTimerRef.current);
      holdTimerRef.current = null;
    }
  }, []);

  const detachWindowListeners = useCallback(() => {
    windowCleanupRef.current?.();
    windowCleanupRef.current = null;
  }, []);

  useEffect(
    () => () => {
      clearHoldTimer();
      detachWindowListeners();
    },
    [clearHoldTimer, detachWindowListeners],
  );

  const releaseCapture = useCallback(() => {
    const pid = activePointerIdRef.current;
    activePointerIdRef.current = null;
    if (pid !== null && buttonRef.current?.hasPointerCapture?.(pid)) {
      try {
        buttonRef.current.releasePointerCapture(pid);
      } catch {
        // capture already released
      }
    }
  }, []);

  const finishHold = useCallback(
    (releasedInsideButton: boolean) => {
      clearHoldTimer();
      detachWindowListeners();
      releaseCapture();
      if (holdModeRef.current) {
        holdModeRef.current = false;
        // Only suppress the synthetic click when pointerup landed inside the button.
        suppressNextClickRef.current = releasedInsideButton;
        onStopHold();
      }
    },
    [clearHoldTimer, detachWindowListeners, releaseCapture, onStopHold],
  );

  const abortHold = useCallback(() => {
    clearHoldTimer();
    detachWindowListeners();
    releaseCapture();
    if (holdModeRef.current) {
      holdModeRef.current = false;
      onCancelHold();
    }
  }, [clearHoldTimer, detachWindowListeners, releaseCapture, onCancelHold]);

  const onPointerDown = (e: PointerEvent<HTMLButtonElement>) => {
    if (disabled || isBusy || isOtherBusy) return;
    if (e.pointerType === "mouse" && e.button !== 0) return;

    onActivate?.();
    suppressNextClickRef.current = false;
    holdModeRef.current = false;
    clearHoldTimer();
    detachWindowListeners();

    if (status === "idle" || status === "error") {
      activePointerIdRef.current = e.pointerId;
      try {
        e.currentTarget.setPointerCapture?.(e.pointerId);
      } catch {
        // jsdom or unsupported browser falls back to window listeners
      }

      const onWinUp = (ev: globalThis.PointerEvent) => {
        if (activePointerIdRef.current !== null && ev.pointerId !== activePointerIdRef.current) return;
        const inside =
          buttonRef.current !== null &&
          ev.target instanceof Node &&
          buttonRef.current.contains(ev.target);
        finishHold(inside);
      };
      const onWinCancel = (ev: globalThis.PointerEvent) => {
        if (activePointerIdRef.current !== null && ev.pointerId !== activePointerIdRef.current) return;
        abortHold();
      };
      window.addEventListener("pointerup", onWinUp);
      window.addEventListener("pointercancel", onWinCancel);
      windowCleanupRef.current = () => {
        window.removeEventListener("pointerup", onWinUp);
        window.removeEventListener("pointercancel", onWinCancel);
      };

      holdTimerRef.current = setTimeout(() => {
        holdTimerRef.current = null;
        if (onStartHold(mode)) {
          holdModeRef.current = true;
        }
      }, HOLD_THRESHOLD_MS);
    }
  };

  const onPointerUp = (e: PointerEvent<HTMLButtonElement>) => {
    if (activePointerIdRef.current === null && !holdModeRef.current && holdTimerRef.current === null) return;
    const inside =
      buttonRef.current !== null &&
      e.target instanceof Node &&
      buttonRef.current.contains(e.target);
    finishHold(inside);
  };

  const onPointerCancel = () => {
    abortHold();
  };

  const onClick = () => {
    if (suppressNextClickRef.current) {
      suppressNextClickRef.current = false;
      return;
    }
    if (disabled || status === "transcribing") return;
    onToggle(mode);
  };

  const cls = [
    "gx-voice-desk__ptt",
    `gx-voice-desk__ptt--${mode}`,
    isRecording ? "gx-voice-desk__ptt--recording" : "",
    isBusy ? "gx-voice-desk__ptt--busy" : "",
  ]
    .filter(Boolean)
    .join(" ");

  const style = isRecording
    ? ({ "--gx-mic-level": level.toFixed(3) } as CSSProperties)
    : undefined;

  return (
    <button
      ref={buttonRef}
      type="button"
      className={cls}
      style={style}
      disabled={disabled || status === "transcribing"}
      aria-label={isRecording ? stopLabel : ariaLabel}
      aria-pressed={isRecording}
      aria-busy={isBusy || undefined}
      aria-keyshortcuts={ariaKeyshortcuts}
      title={title ?? ariaLabel}
      data-voice-mode={mode}
      data-voice-state={active ? status : "idle"}
      onPointerDown={onPointerDown}
      onPointerUp={onPointerUp}
      onPointerCancel={onPointerCancel}
      onClick={onClick}
    >
      {isBusy ? (
        <Loader2 size={14} className="gx-voice-desk__spin" aria-hidden="true" />
      ) : isRecording ? (
        <Square size={12} fill="currentColor" aria-hidden="true" />
      ) : (
        icon
      )}
      <span>{label}</span>
      {extraIcon}
      {hotkeyHint && !isRecording && (
        <kbd className="gx-voice-desk__kbd" aria-hidden="true">
          {hotkeyHint}
        </kbd>
      )}
    </button>
  );
}

export function VoiceDesk({ report, onOpenForm, onPrefillLine }: VoiceDeskProps) {
  const { t, lang } = useI18n();
  const host = useActionHost();
  const transport = useTransport();
  const scopedCampaignId = useCampaignId();
  const nav = useScreenNav();
  const campaignId = scopedCampaignId || nav.campaignId || "";

  const enabled = host !== null;
  const puppets = usePuppetSource(enabled);
  const muteTargets = useMuteTargetSource(enabled);
  const scenes = useSceneSource(enabled);
  const maps = useMapSource(enabled);

  // Lazily warm getMapView caches on first Voice Desk engagement (pointer down,
  // click, or Alt+Space) so idle Session screen loads issue zero GetMapView RPCs
  // while pin names ("party nach Docks") are ready by the time STT finishes.
  const [voiceActivated, setVoiceActivated] = useState(false);
  const activateVoice = useCallback(() => {
    setVoiceActivated(true);
  }, []);
  const pinMaps = useMemo(() => maps.items.slice(0, MAX_PIN_MAPS), [maps.items]);
  const mapViewQueries = useQueries({
    queries: pinMaps.map((m) => ({
      ...createQueryOptions(CampaignService.method.getMapView, { id: m.id }, { transport }),
      enabled: enabled && voiceActivated,
      staleTime: 60_000,
    })),
  });

  const targetEntities = useMemo<VoiceEntity[]>(
    () =>
      puppets.items.map((e) => ({
        id: e.id,
        name: e.label,
        aliases: e.aliases,
        hint: e.hint,
        blocked: e.blocked,
      })),
    [puppets.items],
  );

  const muteEntities = useMemo<VoiceEntity[]>(
    () =>
      muteTargets.items.map((e) => ({
        id: e.id,
        name: e.label,
        aliases: e.aliases,
        hint: e.hint,
      })),
    [muteTargets.items],
  );

  const sceneEntities = useMemo<VoiceEntity[]>(
    () => scenes.items.map((s) => ({ id: s.id, name: s.label, aliases: s.aliases })),
    [scenes.items],
  );

  const mapEntities = useMemo<VoiceEntity[]>(
    () => maps.items.map((m) => ({ id: m.id, name: m.label, aliases: m.aliases })),
    [maps.items],
  );

  const pinEntities = useMemo<VoicePinEntity[]>(() => {
    const out: VoicePinEntity[] = [];
    for (let i = 0; i < pinMaps.length; i++) {
      const m = pinMaps[i]!;
      const pins = mapViewQueries[i]?.data?.pins ?? [];
      for (const p of pins) {
        out.push({ id: p.id, mapId: m.id, label: pinLabel(p) });
      }
    }
    return out;
  }, [pinMaps, mapViewQueries]);

  // Remember last selected NPC / Stand-in target for the session.
  const targetKey = campaignId ? `gx-voice-desk-target:${campaignId}` : "gx-voice-desk-target";
  const [selectedTargetId, setSelectedTargetId] = useState<string>(() => readSessionTarget(targetKey));

  // Sync when campaign switches or targets load.
  useEffect(() => {
    const saved = readSessionTarget(targetKey);
    if (saved) setSelectedTargetId(saved);
  }, [targetKey]);

  const effectiveTargetId = useMemo(() => {
    if (targetEntities.length === 0) return "";
    if (selectedTargetId && targetEntities.some((e) => e.id === selectedTargetId)) {
      return selectedTargetId;
    }
    return targetEntities[0]!.id;
  }, [targetEntities, selectedTargetId]);

  const onTargetChange = (nextId: string) => {
    setSelectedTargetId(nextId);
    writeSessionTarget(targetKey, nextId);
  };

  // Auto-Send toggle (persisted in localStorage, default OFF for safety).
  const [autoSend, setAutoSend] = useState<boolean>(readAutoSend);
  const autoSendRef = useRef(autoSend);
  autoSendRef.current = autoSend;
  const toggleAutoSend = (checked: boolean) => {
    setAutoSend(checked);
    writeAutoSend(checked);
  };

  const [activeMode, setActiveMode] = useState<VoiceDeskMode | null>(null);
  const activeModeRef = useRef<VoiceDeskMode>("command");
  const [preview, setPreview] = useState<ParsedVoiceCommand | null>(null);
  const [executing, setExecuting] = useState(false);
  const [localStatus, setLocalStatus] = useState<InlineStatus | null>(null);
  const [announcement, setAnnouncement] = useState("");
  const [dismissedError, setDismissedError] = useState<string | null>(null);

  const mountedRef = useRef(true);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const executeAction = useCallback(
    async (action: VoiceCommandAction) => {
      if (!host) return;
      const inv = actionToInvocation(action);
      const baseReporter = report ? report() : inlineReporter(setLocalStatus, mountedRef);
      const wrappedReporter: Reporter = {
        pending: (msg) => {
          baseReporter.pending(msg);
          if (mountedRef.current) setAnnouncement(msg);
        },
        settle: (rawOutcome) => {
          const outcome = action.kind === "roll" ? adjustRollOutcome(action, rawOutcome, t) : rawOutcome;
          baseReporter.settle(outcome);
          if (mountedRef.current) {
            if (outcome.kind === "done" || outcome.kind === "refused" || outcome.kind === "unconfirmed") {
              setAnnouncement(outcome.message);
            }
          }
        },
      };

      setExecuting(true);
      try {
        const outcome = await host.run(inv, wrappedReporter, "bar");
        if (mountedRef.current && outcome.kind === "done") {
          setPreview(null);
        }
      } finally {
        if (mountedRef.current) setExecuting(false);
      }
    },
    [host, report, t],
  );

  // Latest parser context ref so onTranscript never reads stale lists.
  const parserCtxRef = useRef({
    effectiveTargetId,
    muteEntities,
    targetEntities,
    sceneEntities,
    mapEntities,
    pinEntities,
    lang,
    executeAction,
  });
  parserCtxRef.current = {
    effectiveTargetId,
    muteEntities,
    targetEntities,
    sceneEntities,
    mapEntities,
    pinEntities,
    lang,
    executeAction,
  };

  const handleTranscript = useCallback(
    (transcript: string) => {
      const ctx = parserCtxRef.current;
      const mode = activeModeRef.current;
      // Mute targets are Character NPCs; Stand-ins are the extra puppet entries.
      const muteIds = new Set(ctx.muteEntities.map((a) => a.id));
      const standIns = ctx.targetEntities.filter((e) => !muteIds.has(e.id));

      const parsed = parseVoiceCommand({
        transcript,
        mode,
        activeTargetId: ctx.effectiveTargetId || undefined,
        // Always keep agents (Character NPCs) strictly separate from standIns:
        // Stand-ins are valid /direct and /say targets via mergeTargets(), but
        // never mute targets (CONTEXT.md).
        agents: ctx.muteEntities,
        standIns,
        scenes: ctx.sceneEntities,
        maps: ctx.mapEntities,
        pins: ctx.pinEntities,
        lang: ctx.lang,
      });

      setActiveMode(null);

      // Safety rule: only Auto-Send when toggle is ON AND confidence is strictly "high".
      if (autoSendRef.current && parsed.confidence === "high") {
        setPreview(null);
        void ctx.executeAction(parsed.action);
        return;
      }

      setPreview(parsed);
      const badge = actionBadgeLabel(parsed, t);
      setAnnouncement(
        badge
          ? `${t("voice.deskPreviewLabel")}: ${badge}`
          : `${t("voice.deskPreviewLabel")}: ${t("voice.deskPreviewUnknown")}`,
      );
    },
    [t],
  );

  const dictation = useVoiceDictation({
    onTranscript: handleTranscript,
    disabled: !enabled,
    showToast: false,
  });

  // Clear activeMode badge once dictation returns to idle or error.
  useEffect(() => {
    if (dictation.status === "idle" || dictation.status === "error") {
      setActiveMode(null);
    }
  }, [dictation.status]);

  const dictationBusy =
    dictation.status === "requesting" ||
    dictation.status === "recording" ||
    dictation.status === "transcribing";
  const dictationBusyRef = useRef(dictationBusy);
  dictationBusyRef.current = dictationBusy;

  const startMode = useCallback(
    (mode: VoiceDeskMode, opts?: { force?: boolean }): boolean => {
      if (!opts?.force && dictationBusyRef.current) {
        return false;
      }
      setVoiceActivated(true);
      setDismissedError(null);
      setLocalStatus(null);
      activeModeRef.current = mode;
      setActiveMode(mode);
      void dictation.start();
      return true;
    },
    [dictation],
  );

  const stopRecording = useCallback(() => {
    void dictation.stop();
  }, [dictation]);

  const cancelRecording = useCallback(() => {
    setActiveMode(null);
    dictation.cancel();
  }, [dictation]);

  const toggleMode = useCallback(
    (mode: VoiceDeskMode) => {
      setVoiceActivated(true);
      if (dictation.status === "recording" || dictation.status === "requesting") {
        if (activeModeRef.current === mode) {
          void dictation.stop();
        } else {
          dictation.cancel();
          startMode(mode, { force: true });
        }
      } else if (dictation.status === "idle" || dictation.status === "error") {
        startMode(mode);
      }
    },
    [dictation, startMode],
  );

  // Global Alt+Space hold-to-talk hotkey for Command PTT.
  // Ignored while typing inside input/textarea/select/contentEditable, while a
  // dialog/menu is open, or while another Voice Desk mode is active/transcribing.
  const hotkeyHeldRef = useRef(false);
  useEffect(() => {
    if (!enabled) return;

    const onKeyDown = (e: globalThis.KeyboardEvent) => {
      if (e.defaultPrevented || e.repeat) return;
      if (e.isComposing || e.keyCode === 229) return;
      if (!e.altKey || e.ctrlKey || e.metaKey || e.shiftKey) return;
      if (e.code !== "Space" && e.key !== " ") return;
      if (typingElsewhere(e.target)) return;
      if (document.querySelector('[role="dialog"],[role="alertdialog"],[role="menu"]')) return;
      if (dictationBusyRef.current) return;

      e.preventDefault();
      if (startMode("command")) {
        hotkeyHeldRef.current = true;
      }
    };

    const onKeyUp = (e: globalThis.KeyboardEvent) => {
      if (!hotkeyHeldRef.current) return;
      if (e.code === "Space" || e.key === " " || e.key === "Alt") {
        hotkeyHeldRef.current = false;
        stopRecording();
      }
    };

    const onBlur = () => {
      if (!hotkeyHeldRef.current) return;
      hotkeyHeldRef.current = false;
      cancelRecording();
    };

    window.addEventListener("keydown", onKeyDown);
    window.addEventListener("keyup", onKeyUp);
    window.addEventListener("blur", onBlur);
    return () => {
      window.removeEventListener("keydown", onKeyDown);
      window.removeEventListener("keyup", onKeyUp);
      window.removeEventListener("blur", onBlur);
    };
  }, [enabled, startMode, stopRecording, cancelRecording]);

  // Keyboard shortcuts for the Safe Preview Strip: Enter executes, Escape dismisses.
  useEffect(() => {
    if (!preview) return;
    const onKeyDown = (e: globalThis.KeyboardEvent) => {
      if (e.defaultPrevented || e.isComposing || e.keyCode === 229) return;
      if (document.querySelector('[role="dialog"],[role="alertdialog"],[role="menu"]')) return;

      if (e.key === "Escape") {
        // Let active recording handle Escape first.
        if (dictation.status === "recording" || dictation.status === "requesting") return;
        e.preventDefault();
        setPreview(null);
        return;
      }

      if (e.key === "Enter" && !e.shiftKey && !e.altKey && !e.ctrlKey && !e.metaKey) {
        if (typingElsewhere(e.target)) return;
        // Don't hijack Enter if user is explicitly activating another interactive control via keyboard.
        if (
          e.target instanceof Element &&
          e.target.closest('button, a, [role="button"], [role="switch"], [role="option"], [role="menuitem"], summary') !==
            null
        ) {
          return;
        }
        if (preview.confidence === "high" && !executing) {
          e.preventDefault();
          void executeAction(preview.action);
        }
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [preview, executing, dictation.status, executeAction]);

  if (!host) return null;

  const hasTargets = targetEntities.length > 0;
  const noTargetsTip = hasTargets ? undefined : t("voice.deskNoTargets");

  const modeLabel = (mode: VoiceDeskMode): string =>
    mode === "direct" ? t("voice.deskWhisper") : mode === "say" ? t("voice.deskSpeak") : t("voice.deskCmd");

  const liveStatusText =
    dictation.status === "recording" && activeMode
      ? t("voice.deskStatusRecording", { mode: modeLabel(activeMode) })
      : dictation.status === "requesting"
        ? t("voice.deskStatusRequesting")
        : dictation.status === "transcribing"
          ? t("voice.deskStatusTranscribing")
          : announcement;

  const visibleError = dictation.error && dictation.error !== dismissedError ? dictation.error : null;

  const handleEdit = () => {
    if (!preview) return;
    const targetForm = formTargetFor(preview);
    setPreview(null);
    if (targetForm) {
      if (onOpenForm) onOpenForm(targetForm.form, targetForm.prefill);
      else host.openForm(targetForm.form, targetForm.prefill);
      return;
    }
    onPrefillLine?.(slashLineFor(preview));
  };

  const handlePickCandidate = (candidate: VoiceCandidate) => {
    if (!preview || preview.confidence !== "ambiguous") return;
    const resolved = resolveVoiceCandidate(preview, candidate);
    setPreview(resolved);
    const badge = actionBadgeLabel(resolved, t);
    if (badge) setAnnouncement(`${t("voice.deskPreviewLabel")}: ${badge}`);
  };

  const previewBadge = preview ? actionBadgeLabel(preview, t) : null;
  const previewHasForm = preview ? formTargetFor(preview) !== null : false;
  const previewPayloadText =
    preview && preview.confidence !== "unknown" && preview.action && "text" in preview.action
      ? preview.action.text
      : undefined;

  return (
    <div
      className="gx-voice-desk"
      role="region"
      aria-label={t("voice.deskLabel")}
      data-guide-target="session.voice-desk"
    >
      <div className="gx-voice-desk__row">
        <div className="gx-voice-desk__target-wrap">
          <select
            className="gx-voice-desk__target"
            aria-label={t("voice.deskTargetLabel")}
            title={noTargetsTip ?? t("voice.deskTargetLabel")}
            value={effectiveTargetId}
            disabled={!hasTargets}
            onChange={(e) => onTargetChange(e.target.value)}
          >
            {!hasTargets ? (
              <option value="">{t("voice.deskTargetPlaceholder")}</option>
            ) : (
              targetEntities.map((npc) => (
                <option key={npc.id} value={npc.id}>
                  {npc.hint ? `${npc.name} · ${npc.hint}` : npc.name}
                </option>
              ))
            )}
          </select>
        </div>

        <div className="gx-voice-desk__buttons">
          <PttButton
            mode="command"
            label={t("voice.deskCmd")}
            ariaLabel={t("voice.deskCmdAria")}
            stopLabel={t("voice.deskCmdStop")}
            icon={<Mic size={14} aria-hidden="true" />}
            hotkeyHint={t("voice.deskHotkeyHint")}
            ariaKeyshortcuts="Alt+Space"
            active={activeMode === "command"}
            status={dictation.status}
            level={dictation.level}
            onActivate={activateVoice}
            onStartHold={startMode}
            onStopHold={stopRecording}
            onCancelHold={cancelRecording}
            onToggle={toggleMode}
          />
          <PttButton
            mode="direct"
            label={t("voice.deskWhisper")}
            ariaLabel={t("voice.deskWhisperAria")}
            stopLabel={t("voice.deskWhisperStop")}
            title={noTargetsTip ?? t("voice.deskWhisperHint")}
            icon={<EarOff size={14} aria-hidden="true" />}
            extraIcon={<Lock size={11} className="gx-voice-desk__privacy-icon" aria-hidden="true" />}
            active={activeMode === "direct"}
            status={dictation.status}
            level={dictation.level}
            disabled={!hasTargets}
            onActivate={activateVoice}
            onStartHold={startMode}
            onStopHold={stopRecording}
            onCancelHold={cancelRecording}
            onToggle={toggleMode}
          />
          <PttButton
            mode="say"
            label={t("voice.deskSpeak")}
            ariaLabel={t("voice.deskSpeakAria")}
            stopLabel={t("voice.deskSpeakStop")}
            title={noTargetsTip ?? t("voice.deskSpeakAria")}
            icon={<MessageSquareQuote size={14} aria-hidden="true" />}
            active={activeMode === "say"}
            status={dictation.status}
            level={dictation.level}
            disabled={!hasTargets}
            onActivate={activateVoice}
            onStartHold={startMode}
            onStopHold={stopRecording}
            onCancelHold={cancelRecording}
            onToggle={toggleMode}
          />
        </div>

        <div className="gx-voice-desk__autosend" title={t("voice.deskAutoSendHint")}>
          <Switch
            checked={autoSend}
            onCheckedChange={toggleAutoSend}
            label={t("voice.deskAutoSend")}
            aria-label={t("voice.deskAutoSend")}
          />
        </div>
      </div>

      {/* Live status announcement region (always in DOM for screen readers). */}
      <p className="gx-voice-desk__live" role="status" aria-live="polite">
        {liveStatusText}
      </p>

      {/* Dictation error alert */}
      {visibleError && (
        <Alert
          tone="danger"
          className="gx-voice-desk__error"
          onDismiss={() => setDismissedError(visibleError)}
        >
          {visibleError}
        </Alert>
      )}

      {/* Standalone inline status/refusal when mounted outside ActionBar */}
      {!report && localStatus?.kind === "refused" && (
        <Alert
          tone="danger"
          className="gx-voice-desk__error"
          onDismiss={() => setLocalStatus(null)}
          action={
            localStatus.remedy && (
              <Button variant="secondary" size="sm" onClick={localStatus.remedy.run}>
                {localStatus.remedy.label}
              </Button>
            )
          }
        >
          {localStatus.message}
        </Alert>
      )}
      {!report && localStatus?.kind === "unconfirmed" && (
        <Alert tone="warning" className="gx-voice-desk__error" onDismiss={() => setLocalStatus(null)}>
          {localStatus.message}
        </Alert>
      )}

      {/* Safe Preview Strip */}
      {preview && (
        <div
          className="gx-voice-desk__preview"
          role="region"
          aria-label={t("voice.deskPreviewLabel")}
          data-confidence={preview.confidence}
        >
          <div className="gx-voice-desk__preview-head">
            <Badge
              variant={
                preview.confidence === "high"
                  ? "live"
                  : preview.confidence === "ambiguous"
                    ? "warning"
                    : "danger"
              }
            >
              {preview.confidence === "high"
                ? t("voice.deskPreviewReady")
                : preview.confidence === "ambiguous"
                  ? t("voice.deskPreviewAmbiguous")
                  : t("voice.deskPreviewUnknown")}
            </Badge>
            {previewBadge && <Badge variant="arcane">{previewBadge}</Badge>}
            <p className="gx-voice-desk__transcript">“{preview.transcript}”</p>
          </div>

          {previewPayloadText && previewPayloadText !== preview.transcript && (
            <p className="gx-voice-desk__payload">{previewPayloadText}</p>
          )}

          {preview.confidence !== "high" && (
            <p className="gx-voice-desk__reason">{reasonText(preview.reason, t)}</p>
          )}

          {preview.confidence === "ambiguous" && preview.candidates.length > 0 && (
            <div className="gx-voice-desk__candidates">
              <span className="gx-voice-desk__candidates-label">{t("voice.deskPickCandidate")}</span>
              {preview.candidates.map((cand) => (
                <Button
                  key={`${cand.kind}:${cand.id}`}
                  variant="secondary"
                  size="sm"
                  onClick={() => handlePickCandidate(cand)}
                >
                  {cand.label}
                </Button>
              ))}
            </div>
          )}

          <div className="gx-voice-desk__preview-actions">
            {preview.confidence === "high" && (
              <Button
                variant="primary"
                size="sm"
                iconStart={<Check size={14} />}
                loading={executing}
                onClick={() => void executeAction(preview.action)}
              >
                {t("voice.deskExecute")}
              </Button>
            )}
            {(previewHasForm || onPrefillLine !== undefined) && (
              <Button
                variant="secondary"
                size="sm"
                iconStart={<Pencil size={14} />}
                onClick={handleEdit}
              >
                {previewHasForm ? t("voice.deskEditForm") : t("voice.deskEditLine")}
              </Button>
            )}
            <Button
              variant="ghost"
              size="sm"
              iconStart={<X size={14} />}
              onClick={() => setPreview(null)}
            >
              {t("voice.deskDismiss")}
            </Button>
          </div>
        </div>
      )}
    </div>
  );
}

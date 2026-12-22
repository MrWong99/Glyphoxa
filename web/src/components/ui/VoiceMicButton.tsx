import { useCallback, useEffect, useRef, type CSSProperties, type PointerEvent } from "react";
import { Loader2, Mic, Square } from "lucide-react";

import { useI18n } from "@/i18n";
import { useVoiceDictation } from "@/hooks/useVoiceDictation";

import "./voiceControls.css";

// Universal microphone dictation button (ADR-0077).
//
// Interaction model:
//   - Click / tap (<250ms): toggle mode (press once to record, press again to stop & transcribe).
//   - Press & hold (>=250ms): push-to-talk mode (hold while speaking, release to stop & transcribe).
//   - Escape: cancel recording immediately without transcribing.
//   - Keyboard Enter/Space: toggle cleanly.
//
// `onMouseDown={(e) => e.preventDefault()}` prevents blurring the paired input
// so `selectionStart` / `selectionEnd` stay intact when the transcript lands.

const HOLD_THRESHOLD_MS = 250;

export interface VoiceMicButtonProps {
  /** Called with transcribed text once STT succeeds. */
  onTranscript: (text: string) => void;
  /** Placement styling: inline input suffix, textarea corner, or standalone compact control. */
  placement?: "input" | "textarea" | "inline";
  /** Override Campaign Scope ID. */
  campaignId?: string;
  /** Override BCP-47 language hint fallback. */
  language?: string;
  disabled?: boolean;
  className?: string;
}

export function VoiceMicButton({
  onTranscript,
  placement = "inline",
  campaignId,
  language,
  disabled = false,
  className = "",
}: VoiceMicButtonProps) {
  const { t } = useI18n();
  const { status, level, start, stop, toggle } = useVoiceDictation({
    onTranscript,
    campaignId,
    language,
    disabled,
  });

  const buttonRef = useRef<HTMLButtonElement | null>(null);
  const holdTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const holdModeRef = useRef(false);
  const pointerDownStartedRef = useRef(false);
  const suppressNextClickRef = useRef(false);
  const activePointerIdRef = useRef<number | null>(null);
  const windowCleanupRef = useRef<(() => void) | null>(null);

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

  const isBusy = status === "requesting" || status === "transcribing";
  const isRecording = status === "recording";

  const releaseHold = useCallback(
    (releasedInsideButton: boolean) => {
      clearHoldTimer();
      detachWindowListeners();
      const pid = activePointerIdRef.current;
      activePointerIdRef.current = null;
      if (pid !== null && buttonRef.current?.hasPointerCapture?.(pid)) {
        try {
          buttonRef.current.releasePointerCapture(pid);
        } catch {
          // ignore if capture was already released
        }
      }
      if (holdModeRef.current && pointerDownStartedRef.current) {
        holdModeRef.current = false;
        pointerDownStartedRef.current = false;
        // Only suppress the synthetic click when pointerup landed on the button;
        // outside releases fire no click, so suppressing there would swallow the next tap.
        suppressNextClickRef.current = releasedInsideButton;
        void stop();
      }
    },
    [clearHoldTimer, detachWindowListeners, stop],
  );

  const onPointerDown = (e: PointerEvent<HTMLButtonElement>) => {
    if (disabled || isBusy) return;
    // Only primary mouse button or touch/pen engages hold-to-talk.
    if (e.pointerType === "mouse" && e.button !== 0) return;

    suppressNextClickRef.current = false;
    holdModeRef.current = false;
    pointerDownStartedRef.current = false;
    clearHoldTimer();
    detachWindowListeners();

    if (status === "idle" || status === "error") {
      activePointerIdRef.current = e.pointerId;
      try {
        e.currentTarget.setPointerCapture?.(e.pointerId);
      } catch {
        // jsdom / unsupported environments fall back to window listeners below.
      }
      const onWinUp = (ev: globalThis.PointerEvent) => {
        if (activePointerIdRef.current !== null && ev.pointerId !== activePointerIdRef.current) {
          return;
        }
        const inside =
          buttonRef.current !== null &&
          ev.target instanceof Node &&
          buttonRef.current.contains(ev.target);
        releaseHold(inside);
      };
      const onWinCancel = () => {
        clearHoldTimer();
        detachWindowListeners();
        activePointerIdRef.current = null;
        holdModeRef.current = false;
        pointerDownStartedRef.current = false;
      };
      window.addEventListener("pointerup", onWinUp);
      window.addEventListener("pointercancel", onWinCancel);
      windowCleanupRef.current = () => {
        window.removeEventListener("pointerup", onWinUp);
        window.removeEventListener("pointercancel", onWinCancel);
      };

      holdTimerRef.current = setTimeout(() => {
        holdTimerRef.current = null;
        holdModeRef.current = true;
        pointerDownStartedRef.current = true;
        void start();
      }, HOLD_THRESHOLD_MS);
    }
  };

  const onPointerUp = (e: PointerEvent<HTMLButtonElement>) => {
    if (activePointerIdRef.current === null && !holdModeRef.current && holdTimerRef.current === null) {
      return;
    }
    const inside =
      buttonRef.current !== null &&
      e.target instanceof Node &&
      buttonRef.current.contains(e.target);
    releaseHold(inside);
  };

  const onPointerCancel = () => {
    clearHoldTimer();
    detachWindowListeners();
    activePointerIdRef.current = null;
    holdModeRef.current = false;
    pointerDownStartedRef.current = false;
  };

  const onClick = () => {
    if (suppressNextClickRef.current) {
      suppressNextClickRef.current = false;
      return;
    }
    if (disabled || status === "transcribing") return;
    toggle();
  };

  const label = isRecording
    ? t("voice.dictateStop")
    : status === "requesting"
      ? t("voice.dictateRequesting")
      : status === "transcribing"
        ? t("voice.dictateTranscribing")
        : t("voice.dictateStart");

  const title = isRecording ? t("voice.dictateRecording") : label;

  const cls = [
    "gx-voice-mic",
    `gx-voice-mic--${placement}`,
    isRecording ? "gx-voice-mic--recording" : "",
    isBusy ? "gx-voice-mic--busy" : "",
    className,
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
      aria-label={label}
      aria-pressed={isRecording}
      aria-busy={isBusy || undefined}
      title={title}
      data-voice-state={status}
      // Keep focus & caret selection inside the adjacent input when clicking the mic.
      onMouseDown={(e) => e.preventDefault()}
      onPointerDown={onPointerDown}
      onPointerUp={onPointerUp}
      onPointerCancel={onPointerCancel}
      onClick={onClick}
    >
      {isBusy ? (
        <Loader2 size={14} className="gx-voice-mic__spin" aria-hidden="true" />
      ) : isRecording ? (
        <Square size={12} fill="currentColor" aria-hidden="true" />
      ) : (
        <Mic size={14} aria-hidden="true" />
      )}
    </button>
  );
}

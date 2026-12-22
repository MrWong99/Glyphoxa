import { useEffect, useId } from "react";
import { Loader2, Square, Volume2 } from "lucide-react";
import { toast } from "sonner";

import { useCampaignId } from "@/app/CampaignScope";
import { useI18n } from "@/i18n";
import {
  formatReadAloudError,
  playReadAloud,
  stopReadAloud,
  stopReadAloudIfOwner,
  useReadAloudPhase,
} from "@/lib/readAloud";
import { Button } from "./Button";
import { IconButton } from "./IconButton";

import "./voiceControls.css";

// Browser read-aloud trigger (ADR-0077).
//
// Plays any text via VoiceService.ReadAloud through the singleton playback
// manager (`lib/readAloud.ts`), so starting one clip automatically stops any
// earlier clip on the page.

export interface ReadAloudButtonProps {
  /** Text to read aloud (markdown is stripped server-side). */
  text: string;
  /** Optional Agent ID (e.g. an NPC or the Butler); server defaults to Campaign Butler. */
  agentId?: string;
  /** Optional explicit TTS provider override. */
  provider?: string;
  /** Optional explicit voice ID override. */
  voiceId?: string;
  /** Optional Campaign Scope ID (defaults to active /c/:campaignId scope). */
  campaignId?: string;
  /** Optional language hint fallback (defaults to active Display Language). */
  language?: string;
  /** "compact" renders an IconButton; "labeled" renders a ghost Button with text. */
  variant?: "compact" | "labeled";
  size?: "sm" | "md";
  /** Custom idle label (defaults to "Listen in browser" for labeled, "Listen" for compact). */
  label?: string;
  /** Custom accessible label for idle state. */
  ariaLabel?: string;
  disabled?: boolean;
  className?: string;
}

export function ReadAloudButton({
  text,
  agentId,
  provider,
  voiceId,
  campaignId: campaignIdProp,
  language: languageProp,
  variant = "compact",
  size = "sm",
  label,
  ariaLabel,
  disabled = false,
  className = "",
}: ReadAloudButtonProps) {
  const { t, lang } = useI18n();
  const ownerId = useId();
  const scopedCampaignId = useCampaignId();
  const campaignId = campaignIdProp ?? scopedCampaignId;
  const language = languageProp ?? lang;
  const phase = useReadAloudPhase(ownerId);

  useEffect(() => () => stopReadAloudIfOwner(ownerId), [ownerId]);

  const empty = text.trim() === "";
  const isLoading = phase === "loading";
  const isPlaying = phase === "playing";
  const isActive = isLoading || isPlaying;

  const onClick = () => {
    if (disabled || empty) return;
    if (isActive) {
      stopReadAloud();
      return;
    }
    void playReadAloud(ownerId, {
      text,
      campaignId: campaignId || undefined,
      agentId: agentId || undefined,
      provider: provider || undefined,
      voiceId: voiceId || undefined,
      language: language || undefined,
    }).catch((err) => {
      toast.error(formatReadAloudError(err, t));
    });
  };

  const idleText = label ?? (variant === "labeled" ? t("voice.listenInBrowser") : t("voice.listenShort"));
  const stopText = variant === "labeled" ? t("voice.listenStop") : t("voice.listenStopShort");
  const accessibleName = isPlaying
    ? t("voice.listenStop")
    : isLoading
      ? t("voice.listenLoading")
      : (ariaLabel ?? label ?? t("voice.listenInBrowser"));

  const icon = isLoading ? (
    <Loader2 size={14} className="gx-voice-mic__spin" aria-hidden="true" />
  ) : isPlaying ? (
    <Square size={12} fill="currentColor" aria-hidden="true" />
  ) : (
    <Volume2 size={14} aria-hidden="true" />
  );

  if (variant === "labeled") {
    return (
      <Button
        type="button"
        variant="ghost"
        size={size}
        iconStart={icon}
        disabled={disabled || empty}
        aria-label={accessibleName}
        aria-pressed={isPlaying}
        aria-busy={isLoading || undefined}
        data-read-aloud-state={phase}
        className={["gx-read-aloud", isPlaying ? "gx-read-aloud--playing" : "", className]
          .filter(Boolean)
          .join(" ")}
        onClick={onClick}
      >
        {isPlaying ? stopText : isLoading ? t("voice.listenLoading") : idleText}
      </Button>
    );
  }

  return (
    <IconButton
      size={size}
      label={accessibleName}
      disabled={disabled || empty}
      aria-pressed={isPlaying}
      aria-busy={isLoading || undefined}
      data-read-aloud-state={phase}
      className={["gx-read-aloud", isPlaying ? "gx-read-aloud--playing" : "", className]
        .filter(Boolean)
        .join(" ")}
      onClick={onClick}
    >
      {icon}
    </IconButton>
  );
}

import { useId, useState } from "react";
import { Copy, RotateCw, Send, Volume2 } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/Button";
import { Card } from "@/components/ui/Card";
import { Markdown } from "@/components/ui/Markdown";
import { ReadAloudButton } from "@/components/ui/ReadAloudButton";
import { Spinner } from "@/components/ui/Spinner";
import { Tooltip } from "@/components/ui/Tooltip";
import { useI18n } from "@/i18n";
import { formatStamp, formatTime } from "./sessionFormat";
import type { Recap } from "./useRecap";

/** Copies text to the clipboard and says so; a browser that refuses is reported, not ignored. */
export async function copyText(text: string, okMessage: string, failMessage: string): Promise<void> {
  try {
    await navigator.clipboard.writeText(text);
    toast.success(okMessage);
  } catch {
    toast.error(failMessage);
  }
}

// RecapCard shows a session's recap (#274): the pending row while GenerateRecap
// is in flight — it can take two minutes, so the row says so — and the result,
// labelled with the session it covers and when it was written, with Copy and
// Regenerate. Nothing renders before the first recap of a session.
//
// A recap is kept only for as long as this tab is open (useRecap.ts); the note
// under it says that, so "Copy" reads as the way to keep it.
//
// The two deliveries of the Recap Table Action (ADR-0070) — read aloud by the
// Butler, posted to a Discord text channel — are buttons here only when the
// caller hands them in (the Session screen does where there is a Table Action
// host). Without those props the card is what it always was.
//
// Reading aloud needs the live session the Butler speaks in. While there is
// none the button says so instead of vanishing: it stays focusable
// (aria-disabled, not disabled), is described by the reason, and pressing it
// writes the reason out under the head — a touch screen has no hover.
export function RecapCard({
  recap,
  pending,
  sessionStartedMs,
  onRegenerate,
  onSpeak,
  speakDisabledReason,
  speakPending = false,
  onPost,
  postPending = false,
}: {
  recap: Recap | undefined;
  pending: boolean;
  /** When the covered session started, for the label; null when unknown. */
  sessionStartedMs: number | null;
  onRegenerate: () => void;
  /** Has the Butler read this recap aloud; the button is rendered only when given. */
  onSpeak?: () => void;
  /** Why the recap cannot be read aloud right now; the button then runs nothing and says this. */
  speakDisabledReason?: string;
  /** The Butler is being asked to read it. */
  speakPending?: boolean;
  /** Posts this recap to Discord (the caller asks first); the button is rendered only when given. */
  onPost?: () => void;
  /** The recap is being posted, or the GM is being asked where to. */
  postPending?: boolean;
}) {
  const { t, lang } = useI18n();
  const reasonId = useId();
  // The reason is written out once the GM has pressed the unavailable button,
  // and goes again as soon as reading aloud is possible.
  const [reasonAsked, setReasonAsked] = useState(false);
  const blocked = speakDisabledReason !== undefined && speakDisabledReason !== "";
  if (!blocked && reasonAsked) setReasonAsked(false);

  if (!recap && !pending) return null;

  const stamp = sessionStartedMs != null ? formatStamp(new Date(sessionStartedMs), lang) : "—";

  return (
    <Card className="gx-session__recap" data-testid={recap ? "recap-result" : undefined}>
      <div className="gx-session__recap-head">
        <div className="gx-session__recap-label">{t("session.recapLabel", { stamp })}</div>
        {recap && (
          <div className="gx-session__recap-actions">
            <Button
              variant="ghost"
              size="sm"
              iconStart={<Copy size={14} />}
              onClick={() => void copyText(recap.text, t("session.recapCopied"), t("session.copyFailed"))}
            >
              {t("session.copy")}
            </Button>
            <Button
              variant="ghost"
              size="sm"
              iconStart={<RotateCw size={14} />}
              onClick={onRegenerate}
              loading={pending}
              data-testid="recap-regenerate"
            >
              {t("session.recapRegenerate")}
            </Button>
            <ReadAloudButton text={recap.text} variant="labeled" size="sm" />
            {onSpeak && (
              // One tree whether or not it is blocked (the tooltip is only held
              // shut), so going live does not remount the button under a
              // keyboard user's focus.
              <Tooltip content={blocked ? speakDisabledReason : t("actions.readAloud")} disabled={!blocked}>
                <Button
                  variant="ghost"
                  size="sm"
                  iconStart={<Volume2 size={14} />}
                  onClick={() => (blocked ? setReasonAsked(true) : onSpeak())}
                  loading={speakPending}
                  aria-disabled={blocked || undefined}
                  aria-describedby={blocked ? reasonId : undefined}
                >
                  {t("actions.readAloud")}
                </Button>
              </Tooltip>
            )}
            {onPost && (
              <Button variant="ghost" size="sm" iconStart={<Send size={14} />} onClick={onPost} loading={postPending}>
                {t("actions.postToDiscord")}
              </Button>
            )}
          </div>
        )}
      </div>
      {recap && onSpeak && (
        <>
          {/* What a screen reader reads with the button, whether or not it was pressed. */}
          {blocked && (
            <span id={reasonId} className="gx-visually-hidden">
              {speakDisabledReason}
            </span>
          )}
          {/* Always mounted, so the reason is announced when it appears; out of
              the layout until it has something to say. */}
          <p
            className={blocked && reasonAsked ? "gx-session__recap-note" : "gx-visually-hidden"}
            role="status"
            data-testid="recap-speak-reason"
          >
            {blocked && reasonAsked ? speakDisabledReason : ""}
          </p>
        </>
      )}
      {pending && (
        <div className="gx-session__recap-pending" role="status" data-testid="recap-pending">
          <Spinner />
          <span>{t("session.generatingRecap")}</span>
          <span className="gx-session__recap-hint">{t("session.recapHint")}</span>
        </div>
      )}
      {recap && (
        <>
          {/* Recap prose is Butler output — rendered as markdown like the planning
              chat's bubbles. */}
          <Markdown text={recap.text} className="gx-session__recap-text" />
          <p className="gx-session__recap-note">
            {t("session.recapKeptNote", { time: formatTime(new Date(recap.generatedAt), lang) })}
          </p>
        </>
      )}
    </Card>
  );
}

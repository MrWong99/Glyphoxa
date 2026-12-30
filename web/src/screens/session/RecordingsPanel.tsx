import { useState } from "react";
import { AlertTriangle, Disc, Download, Trash2 } from "lucide-react";
import { toast } from "sonner";

import type { Recording } from "@gen/glyphoxa/management/v1/management_pb";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog";
import { EmptyState } from "@/components/ui/EmptyState";
import { useI18n, type Lang, type TFunc } from "@/i18n";
import { errorMessage, errorReason } from "@/lib/connectError";
import { formatStamp, tsMs } from "./sessionFormat";
import { recordingAudioURL } from "./recordingMedia";
import { recordingErrorMessage, useRecordingControls, useRecordings } from "./useRecordings";

import "./recordingsPanel.css";

const HOUR_MS = 60 * 60 * 1000;
const DAY_MS = 24 * HOUR_MS;

/** Formats a recording's duration_ms as MM:SS or H:MM:SS. */
export function formatRecordingDuration(durationMs: bigint | number): string {
  const totalSeconds = Math.max(0, Math.floor(Number(durationMs) / 1000));
  const hours = Math.floor(totalSeconds / 3600);
  const minutes = Math.floor((totalSeconds % 3600) / 60);
  const seconds = totalSeconds % 60;
  const mm = String(minutes).padStart(2, "0");
  const ss = String(seconds).padStart(2, "0");
  return hours > 0 ? `${hours}:${mm}:${ss}` : `${mm}:${ss}`;
}

/** Formats a byte size in the display language's number format (e.g. "12.4 MB" / "12,4 MB"). */
export function formatRecordingSize(bytes: bigint | number, lang: Lang): string {
  const value = Math.max(0, Number(bytes));
  const units = ["B", "KB", "MB", "GB"] as const;
  let scaled = value;
  let unitIdx = 0;
  while (scaled >= 1024 && unitIdx < units.length - 1) {
    scaled /= 1024;
    unitIdx += 1;
  }
  const maxFrac = unitIdx === 0 ? 0 : 1;
  try {
    const formatted = new Intl.NumberFormat(lang, { maximumFractionDigits: maxFrac }).format(scaled);
    return `${formatted} ${units[unitIdx]}`;
  } catch {
    return `${scaled.toFixed(maxFrac)} ${units[unitIdx]}`;
  }
}

/**
 * Renders the TTL countdown label and whether it falls inside the <24h urgent
 * warning window.
 */
export function formatRecordingExpiry(
  expiresAtMs: number,
  nowMs: number,
  t: TFunc,
): { label: string; urgent: boolean } {
  const remaining = expiresAtMs - nowMs;
  if (remaining <= 0) {
    return { label: t("session.recordingExpired"), urgent: true };
  }
  if (remaining < HOUR_MS) {
    return { label: t("session.recordingExpiresSoon"), urgent: true };
  }
  if (remaining < DAY_MS) {
    const hours = Math.max(1, Math.floor(remaining / HOUR_MS));
    return {
      label: hours === 1 ? t("session.recordingExpiresInHour") : t("session.recordingExpiresInHours", { hours }),
      urgent: true,
    };
  }
  const days = Math.max(1, Math.floor(remaining / DAY_MS));
  return {
    label: days === 1 ? t("session.recordingExpiresInDay") : t("session.recordingExpiresInDays", { days }),
    urgent: false,
  };
}

function statusBadge(status: string, t: TFunc) {
  switch (status) {
    case "recording":
      return (
        <Badge variant="danger" size="sm" dot pulse>
          {t("session.recordingStatusRecording")}
        </Badge>
      );
    case "ready":
      return (
        <Badge variant="success" size="sm">
          {t("session.recordingStatusReady")}
        </Badge>
      );
    default:
      return (
        <Badge variant="danger" size="sm">
          {t("session.recordingStatusFailed")}
        </Badge>
      );
  }
}

/**
 * RecordingsPanel lists the Campaign's Voice Session Audio Recordings
 * newest-first (ADR-0081). GM-only surface: inline Ogg/Opus playback,
 * direct `.ogg` download, TTL expiry countdown, optional error notice, and
 * confirmed deletion.
 */
export function RecordingsPanel({
  voiceSessionId,
  now,
}: {
  /** Optional Voice Session UUID filter; omitted lists all campaign recordings. */
  voiceSessionId?: string;
  /** Optional fixed reference timestamp (epoch ms) for deterministic tests. */
  now?: number;
}) {
  const { t, lang } = useI18n();
  const query = useRecordings(voiceSessionId);
  const recordings = query.data?.recordings ?? [];
  const [confirming, setConfirming] = useState<Recording | null>(null);

  const { deleteRecording } = useRecordingControls({
    onDeleteSuccess: () => toast.success(t("session.recordingDeletedToast")),
    onDeleteError: (err) => {
      const message =
        errorReason(err) === "recording_already_active"
          ? t("session.recordingDeleteWhileActive")
          : recordingErrorMessage(err, t);
      toast.error(t("session.couldntDeleteRecording", { message }));
    },
  });

  if (query.isError && !query.data) {
    return (
      <p className="gx-recordings__error" role="alert">
        {t("session.couldntLoadRecordings", { message: errorMessage(query.error) })}
      </p>
    );
  }

  if (query.isPending) {
    return <div className="gx-skeleton" data-testid="recordings-loading" />;
  }

  const staleNotice = query.isError ? (
    <p className="gx-recordings__stale" role="alert" data-testid="recordings-stale-error">
      {t("session.couldntRefreshRecordings")}
    </p>
  ) : null;

  if (recordings.length === 0) {
    return (
      <>
        {staleNotice}
        <EmptyState
          icon={<Disc size={22} />}
          title={t("session.recordingsEmptyTitle")}
          description={t("session.recordingsEmptyDesc")}
        />
      </>
    );
  }

  const nowMs = now ?? Date.now();

  return (
    <>
      {staleNotice}
      <ul className="gx-recordings__list">
        {recordings.map((r) => {
          const startedMs = tsMs(r.startedAt);
          const expiresMs = tsMs(r.expiresAt);
          const stamp = startedMs != null ? formatStamp(new Date(startedMs), lang) : t("session.recordingUnknownStamp");
          const expiry = expiresMs != null ? formatRecordingExpiry(expiresMs, nowMs, t) : null;
          const expiryTitle =
            expiresMs != null ? t("session.recordingExpiresIn", { date: formatStamp(new Date(expiresMs), lang) }) : undefined;
          const isRecording = r.status === "recording";
          const isReady = r.status === "ready";

          return (
            <li
              key={r.id}
              className="gx-recording"
              data-recording-id={r.id}
              data-status={r.status}
            >
              <div className="gx-recording__head">
                {statusBadge(r.status, t)}
                <time className="gx-recording__stamp" dateTime={startedMs != null ? new Date(startedMs).toISOString() : undefined}>
                  {stamp}
                </time>
                <div className="gx-recording__meta">
                  {(Number(r.durationMs) > 0 || isReady) && (
                    <span className="gx-recording__stat" data-testid="recording-duration">
                      {formatRecordingDuration(r.durationMs)}
                    </span>
                  )}
                  {(Number(r.sizeBytes) > 0 || isReady) && (
                    <span className="gx-recording__stat" data-testid="recording-size">
                      {formatRecordingSize(r.sizeBytes, lang)}
                    </span>
                  )}
                  {expiry && (
                    <span
                      className={`gx-recording__expiry${expiry.urgent ? " gx-recording__expiry--urgent" : ""}`}
                      data-testid="recording-expiry"
                      data-urgent={expiry.urgent ? "true" : undefined}
                      title={expiryTitle}
                    >
                      {expiry.label}
                    </span>
                  )}
                </div>
              </div>

              {r.lastError !== "" && (
                <p className="gx-recording__notice" role="note" data-testid="recording-last-error">
                  <AlertTriangle size={14} aria-hidden="true" />
                  <span>{t("session.recordingLastError", { message: r.lastError })}</span>
                </p>
              )}

              {isReady && (
                <audio
                  className="gx-recording__audio"
                  controls
                  preload="metadata"
                  aria-label={t("session.recordingAudioLabel", { stamp })}
                  src={recordingAudioURL(r)}
                />
              )}

              <div className="gx-recording__actions">
                {isReady && (
                  <a
                    className="gx-btn gx-btn--secondary gx-btn--sm gx-recording__download"
                    href={recordingAudioURL(r, { download: true })}
                    aria-label={t("session.recordingDownloadAria", { stamp })}
                    download
                  >
                    <span className="gx-btn__icon" aria-hidden="true">
                      <Download size={14} />
                    </span>
                    {t("session.recordingDownload")}
                  </a>
                )}
                <Button
                  variant="ghost"
                  size="sm"
                  iconStart={<Trash2 size={14} />}
                  aria-label={t("session.recordingDeleteAria", { stamp })}
                  onClick={() => setConfirming(r)}
                  disabled={isRecording || deleteRecording.isPending}
                >
                  {t("session.recordingDelete")}
                </Button>
              </div>
            </li>
          );
        })}
      </ul>

      {confirming && (
        <ConfirmDialog
          open
          onOpenChange={(open) => {
            if (!open) setConfirming(null);
          }}
          title={t("session.recordingDeleteConfirmTitle")}
          description={t("session.recordingDeleteConfirmDesc")}
          confirmLabel={t("session.recordingDeleteConfirmAction")}
          confirmDisabled={deleteRecording.isPending}
          onConfirm={() => {
            deleteRecording.mutate({ id: confirming.id });
            setConfirming(null);
          }}
        />
      )}
    </>
  );
}

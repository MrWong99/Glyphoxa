import { useId, useState } from "react";
import { useMutation, useQuery } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { Brain, ChevronDown, ChevronRight, Eraser, Unlink } from "lucide-react";
import { toast } from "sonner";

import { CampaignService, SessionService } from "@gen/glyphoxa/management/v1/management_pb";
import type { AgentMemoryChunk, AgentMemorySession } from "@gen/glyphoxa/management/v1/management_pb";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { Card } from "@/components/ui/Card";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog";
import { Skeleton } from "@/components/ui/Skeleton";
import { useI18n, type Lang, type TFunc } from "@/i18n";
import { errorMessage } from "@/lib/connectError";
import { invalidateMethodQueries } from "@/lib/queryClient";
import { formatDay, formatTime, tsMs } from "@/screens/session/sessionFormat";

// AgentMemorySection renders an Agent's recalled memory links (#902):
// Transcript Chunks currently linked to this Agent and eligible for Hot Context
// recall, grouped by Voice Session.
//
// - Always visible for Character NPCs (clean card with crisp summary or empty
//   state), and shown for the Butler ONLY when it actually holds linked chunks
//   (totalChunkCount > 0) so the Butler editor stays uncluttered.
// - Detach actions (single chunk, whole Voice Session, or all memory) write
//   immediately (like ToolGrants, not part of AgentEditor's Save bar) and are
//   gated behind ConfirmDialog copy explicitly stating that Transcripts are NOT
//   deleted.
// - Session groups use native <details>/<summary> (non-exclusive, no headings
//   or interactive buttons nested inside <summary>, rotating chevron marker
//   placed directly before the label).

const EXCERPT_MAX_CHARS = 220;

type PendingDetach =
  | { kind: "chunk"; chunkId: string; timeLabel: string | null }
  | { kind: "session"; voiceSessionId: string; whenLabel: string | null; chunkCount: number }
  | { kind: "all"; totalChunkCount: number };

function formatExcerpt(content: string): string {
  const normalized = content.replace(/\s+/g, " ").trim();
  if (normalized.length <= EXCERPT_MAX_CHARS) return normalized;
  return `${normalized.slice(0, EXCERPT_MAX_CHARS - 1).trimEnd()}…`;
}

function formatSessionWhen(session: AgentMemorySession, lang: Lang): string | null {
  const ms = tsMs(session.startedAt);
  if (ms == null) return null;
  const date = new Date(ms);
  return `${formatDay(date, lang)}, ${formatTime(date, lang)}`;
}

function formatChunkTime(chunk: AgentMemoryChunk, lang: Lang): string | null {
  const ms = tsMs(chunk.startedAt);
  if (ms == null) return null;
  return formatTime(new Date(ms), lang);
}

function countLabel(n: number, t: TFunc, lang: Lang): string {
  const formatted = new Intl.NumberFormat(lang).format(n);
  return n === 1 ? t("cast.memoryCountOne") : t("cast.memoryCount", { n: formatted });
}

function summaryText(totalChunks: number, sessionCount: number, t: TFunc, lang: Lang): string {
  const chunks = new Intl.NumberFormat(lang).format(totalChunks);
  const sessions = new Intl.NumberFormat(lang).format(sessionCount);
  if (totalChunks === 1 && sessionCount <= 1) return t("cast.memorySummaryOneChunk");
  if (sessionCount <= 1) return t("cast.memorySummaryOneSession", { chunks });
  return t("cast.memorySummary", { chunks, sessions });
}

export function AgentMemorySection({
  agentId,
  agentName,
  isButler,
}: {
  agentId: string;
  agentName: string;
  isButler: boolean;
}) {
  const { t, lang } = useI18n();
  const queryClient = useQueryClient();
  const [expanded, setExpanded] = useState(false);
  const [pendingDetach, setPendingDetach] = useState<PendingDetach | null>(null);
  const panelId = useId();

  const memoryQuery = useQuery(CampaignService.method.listAgentMemory, { agentId });
  const totalChunkCount = memoryQuery.data?.totalChunkCount ?? 0;
  const sessionCount = memoryQuery.data?.sessionCount ?? 0;
  const sessions = memoryQuery.data?.sessions ?? [];

  const detach = useMutation(CampaignService.method.detachAgentMemory, {
    onSuccess: (res) => {
      const n = res.detachedCount;
      toast.success(
        n === 1
          ? t("cast.memoryDetachedOne", { name: agentName })
          : t("cast.memoryDetached", { n: new Intl.NumberFormat(lang).format(n), name: agentName }),
      );
      void invalidateMethodQueries(
        queryClient,
        CampaignService.method.listAgentMemory,
        SessionService.method.listSessions,
        SessionService.method.getSession,
      );
    },
    onError: (err) => {
      toast.error(t("cast.memoryDetachError", { message: errorMessage(err) }));
    },
  });

  // Never clutter the Butler editor when it has no linked memory chunks.
  if (isButler && totalChunkCount === 0) {
    return null;
  }

  const confirmDialogProps = (() => {
    if (!pendingDetach) return null;
    if (pendingDetach.kind === "chunk") {
      return {
        title: t("cast.memoryConfirmChunkTitle", { name: agentName }),
        description: t("cast.memoryConfirmChunkDesc", { name: agentName }),
        confirmLabel: t("cast.memoryConfirmDetach"),
      };
    }
    if (pendingDetach.kind === "session") {
      const count = countLabel(pendingDetach.chunkCount, t, lang);
      return {
        title: t("cast.memoryConfirmSessionTitle", { name: agentName }),
        description: pendingDetach.whenLabel
          ? t("cast.memoryConfirmSessionDesc", {
              name: agentName,
              count,
              when: pendingDetach.whenLabel,
            })
          : t("cast.memoryConfirmSessionDescUndated", { name: agentName, count }),
        confirmLabel: t("cast.memoryConfirmDetachSession"),
      };
    }
    return {
      title: t("cast.memoryConfirmAllTitle", { name: agentName }),
      description: t("cast.memoryConfirmAllDesc", {
        name: agentName,
        count: countLabel(pendingDetach.totalChunkCount, t, lang),
      }),
      confirmLabel: t("cast.memoryConfirmClearAll"),
    };
  })();

  const handleConfirm = () => {
    const target = pendingDetach;
    setPendingDetach(null);
    if (!target) return;
    if (target.kind === "chunk") {
      detach.mutate({ agentId, chunkIds: [target.chunkId] });
    } else if (target.kind === "session") {
      detach.mutate({ agentId, voiceSessionId: target.voiceSessionId });
    } else {
      detach.mutate({ agentId, detachAll: true });
    }
  };

  return (
    <Card flat className="gx-cast-memory" data-testid="agent-memory-section">
      <div className="gx-cast-memory__head">
        <div className="gx-cast-memory__meta">
          <div className="gx-cast-memory__title-row">
            <Brain size={15} className="gx-cast-memory__icon" aria-hidden="true" />
            <span className="gx-cast-memory__title">{t("cast.memoryTitle")}</span>
            {memoryQuery.status === "success" && totalChunkCount > 0 && (
              <Badge variant="neutral" size="sm" className="gx-cast-memory__summary-badge">
                {summaryText(totalChunkCount, sessionCount, t, lang)}
              </Badge>
            )}
          </div>
          <p className="gx-cast-memory__hint">{t("cast.memoryHint")}</p>
        </div>

        {memoryQuery.status === "success" && totalChunkCount > 0 && (
          <div className="gx-cast-memory__actions">
            <Button
              type="button"
              variant="secondary"
              size="sm"
              aria-expanded={expanded}
              aria-controls={panelId}
              iconStart={expanded ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
              onClick={() => setExpanded((prev) => !prev)}
            >
              {expanded ? t("cast.memoryHide") : t("cast.memoryShow")}
            </Button>
            <Button
              type="button"
              variant="danger"
              size="sm"
              iconStart={<Eraser size={14} />}
              disabled={detach.isPending}
              onClick={() => setPendingDetach({ kind: "all", totalChunkCount })}
            >
              {t("cast.memoryClearAll")}
            </Button>
          </div>
        )}
      </div>

      {memoryQuery.status === "pending" && (
        <div className="gx-cast-memory__state">
          <Skeleton lines={1} />
        </div>
      )}

      {memoryQuery.status === "error" && (
        <div className="gx-cast-memory__error" role="status">
          <span>{t("cast.memoryLoadError")}</span>
          <Button type="button" variant="ghost" size="sm" onClick={() => void memoryQuery.refetch()}>
            {t("cast.memoryRetry")}
          </Button>
        </div>
      )}

      {memoryQuery.status === "success" && totalChunkCount === 0 && (
        <p className="gx-cast-memory__empty">{t("cast.memoryEmpty")}</p>
      )}

      {memoryQuery.status === "success" && totalChunkCount > 0 && expanded && (
        <div id={panelId} className="gx-cast-memory__body">
          <ul
            className="gx-cast-memory__sessions"
            role="list"
            aria-label={t("cast.memoryListAria", { name: agentName })}
          >
            {sessions.map((session, index) => {
              const when = formatSessionWhen(session, lang);
              const whenDisplay = when ?? t("cast.memorySessionUndated");
              const sessionChunkLabel =
                session.chunkCount === 1
                  ? t("cast.memorySessionChunksOne")
                  : t("cast.memorySessionChunks", {
                      n: new Intl.NumberFormat(lang).format(session.chunkCount),
                    });

              return (
                <li key={session.voiceSessionId || `unbound-${index}`} className="gx-cast-memory__session-item">
                  <details className="gx-cast-memory__session">
                    <summary className="gx-cast-memory__session-summary">
                      <span className="gx-cast-memory__session-when">{whenDisplay}</span>
                      <Badge variant="neutral" size="sm" className="gx-cast-memory__session-count">
                        {sessionChunkLabel}
                      </Badge>
                    </summary>

                    <div className="gx-cast-memory__session-body">
                      {session.voiceSessionId !== "" && (
                        <div className="gx-cast-memory__session-bar">
                          <Button
                            type="button"
                            variant="ghost"
                            size="sm"
                            iconStart={<Unlink size={13} />}
                            disabled={detach.isPending}
                            aria-label={t("cast.memoryDetachSessionAria", {
                              when: whenDisplay,
                              name: agentName,
                            })}
                            onClick={() =>
                              setPendingDetach({
                                kind: "session",
                                voiceSessionId: session.voiceSessionId,
                                whenLabel: when,
                                chunkCount: session.chunkCount,
                              })
                            }
                          >
                            {t("cast.memoryDetachSession")}
                          </Button>
                        </div>
                      )}

                      <ul
                        className="gx-cast-memory__chunks"
                        role="list"
                        aria-label={t("cast.memoryChunkListAria", { when: whenDisplay })}
                      >
                        {session.chunks.map((chunk) => {
                          const timeLabel = formatChunkTime(chunk, lang);
                          return (
                            <li key={chunk.id} className="gx-cast-memory__chunk">
                              <div className="gx-cast-memory__chunk-content">
                                {timeLabel && <span className="gx-cast-memory__chunk-time">{timeLabel}</span>}
                                <p className="gx-cast-memory__chunk-excerpt">{formatExcerpt(chunk.content)}</p>
                              </div>
                              <Button
                                type="button"
                                variant="ghost"
                                size="sm"
                                className="gx-cast-memory__chunk-detach"
                                iconStart={<Unlink size={13} />}
                                disabled={detach.isPending}
                                aria-label={
                                  timeLabel
                                    ? t("cast.memoryDetachChunkAria", { time: timeLabel })
                                    : t("cast.memoryDetachChunkAriaUndated")
                                }
                                onClick={() =>
                                  setPendingDetach({
                                    kind: "chunk",
                                    chunkId: chunk.id,
                                    timeLabel,
                                  })
                                }
                              >
                                {t("cast.memoryDetachChunk")}
                              </Button>
                            </li>
                          );
                        })}
                      </ul>
                    </div>
                  </details>
                </li>
              );
            })}
          </ul>
        </div>
      )}

      {/* Keep ConfirmDialog mounted across open/close transitions so Radix's
          useRestoreFocus returns keyboard focus to the button that opened it. */}
      <ConfirmDialog
        open={pendingDetach !== null}
        onOpenChange={(open) => {
          if (!open) setPendingDetach(null);
        }}
        title={confirmDialogProps?.title ?? ""}
        description={confirmDialogProps?.description ?? ""}
        confirmLabel={confirmDialogProps?.confirmLabel ?? t("cast.memoryConfirmDetach")}
        confirmDisabled={detach.isPending}
        onConfirm={handleConfirm}
      />
    </Card>
  );
}

import { useEffect, useMemo, useRef, useState } from "react";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { ArrowLeft, Drama, Mic, ScrollText } from "lucide-react";

import { SessionService } from "@gen/glyphoxa/management/v1/management_pb";
import { useCan } from "@/app/capabilities";
import { useCurrentUser } from "@/app/currentUser";
import { useScreenNav, type ScreenSearch } from "@/app/screenNav";
import { Alert } from "@/components/ui/Alert";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { Card } from "@/components/ui/Card";
import { EmptyState } from "@/components/ui/EmptyState";
import { ErrorState } from "@/components/ui/ErrorState";
import { Page, PageHeader } from "@/components/ui/Page";
import { QueryBoundary } from "@/components/ui/QueryBoundary";
import { SegmentedControl } from "@/components/ui/SegmentedControl";
import { Skeleton } from "@/components/ui/Skeleton";
import { errorMessage } from "@/lib/connectError";
import { formatElapsed, useElapsedSeconds, useLiveSession } from "@/lib/useLiveSession";
import { dedupeById, useMorePages } from "@/lib/useMorePages";
import { useI18n } from "@/i18n";
import { scrollBehavior } from "@/lib/reducedMotion";
import { HighlightsStrip } from "./HighlightsStrip";
import { SessionHistory } from "./SessionHistory";
import { formatDay, formatTime, tsMs } from "./sessionFormat";
import { TranscriptPane } from "./TranscriptPane";
import { TranscriptSearch } from "./TranscriptSearch";
import { useSessionEvents } from "./useSessionEvents";

import "./session.css";

// SessionArchive is the Session screen of a Campaign Guest (ADR-0065 / ADR-0072):
// read-only past sessions plus — for guests with `transcripts.read` — the live
// Voice Session transcript and active Scene name/backdrop in real time.
//
// It stays a separate screen from the GM's Session desk so GM-only controls
// (Start/Stop, VoicePanel/mute/stand-in, SceneSwitcher, ActionBar, Preflight,
// spend, Recaps, SessionBoard, and NPC lineup / GM notes) are never imported,
// rendered, or requested on a guest's behalf.
//
//   transcripts.read   live session transcript + active scene + past sessions & search
//   highlights.read    past sessions' promoted Session Highlights (never candidates)
//
// It shares the same URL vocabulary (?session=, ?line=, ?highlight=) so deep
// links work identically for GMs and Campaign Guests.

type Tab = "transcript" | "highlights";

// The transcript pane names speakers from the cast; a guest has no cast to
// read, and lines carry their own speaker names.
const NO_ROSTER = [] as const;

function GuestSessionClock({ startMs }: { startMs: number | null }) {
  const elapsed = useElapsedSeconds(startMs);
  return (
    <span className="gx-session__timer" data-testid="elapsed">
      {formatElapsed(elapsed)}
    </span>
  );
}

export function SessionArchive() {
  const { t, lang } = useI18n();
  const nav = useScreenNav();
  const can = useCan();
  const guest = useCurrentUser()?.guest;

  // Live session signal: enabled inside useLiveSession ONLY when can.transcriptsRead
  // (or can.manage). A highlights.read-only guest never calls GetSession.
  const liveSession = useLiveSession();
  const live = can.transcriptsRead && liveSession.live;
  const liveId = live ? (liveSession.session?.id ?? null) : null;

  const sessionTransport = useTransport();
  const sessionClient = useMemo(() => createClient(SessionService, sessionTransport), [sessionTransport]);
  const sessionsQ = useQuery(SessionService.method.listSessions, {}, { retry: false });
  const sessionsPager = useMorePages({
    firstToken: sessionsQ.data?.nextPageToken,
    resetKey: sessionsQ.dataUpdatedAt,
    fetchPage: async (pageToken) => {
      const res = await sessionClient.listSessions({ pageToken });
      return { page: res.sessions, nextPageToken: res.nextPageToken };
    },
  });
  // Past (ended/failed) sessions for browsing history.
  const pastSessions = useMemo(
    () =>
      dedupeById([...(sessionsQ.data?.sessions ?? []), ...sessionsPager.extraPages.flat()]).filter(
        (s) => s.status !== "running",
      ),
    [sessionsQ.data, sessionsPager.extraPages],
  );
  // Sessions offered to TranscriptSearch (includes the live session when active
  // so hits from the running session resolve to its row).
  const searchableSessions = useMemo(
    () => (live && liveSession.session ? dedupeById([liveSession.session, ...pastSessions]) : pastSessions),
    [live, liveSession.session, pastSessions],
  );

  // The session on screen: explicit ?session= wins, else the live session when
  // one is running (for transcripts.read), else the most recent past session.
  const explicitId = nav.search.session ?? null;
  const viewedId = explicitId ?? (live && liveId ? liveId : (pastSessions[0]?.id ?? null));
  const viewingLive = live && viewedId !== null && viewedId === liveId;
  const viewingPast = viewedId !== null && !viewingLive;
  const viewed = viewingLive ? liveSession.session : pastSessions.find((s) => s.id === viewedId);
  const startedMs = tsMs(viewed?.startedAt);

  const tabs = useMemo<Tab[]>(
    () => [
      ...(can.transcriptsRead ? (["transcript"] as const) : []),
      ...(can.highlightsRead ? (["highlights"] as const) : []),
    ],
    [can.transcriptsRead, can.highlightsRead],
  );
  const [picked, setPicked] = useState<Tab>("transcript");
  const tab = tabs.includes(picked) ? picked : tabs[0];

  // Open the live SSE tail strictly while viewing the live session; browsing a
  // past session closes the stream and fetches its immutable snapshot only.
  const transcript = useSessionEvents(
    can.transcriptsRead ? (viewedId ?? undefined) : undefined,
    viewingLive,
    viewingPast,
  );

  // ── deep links: a line, a highlight ──
  const [highlightedLineId, setHighlightedLineId] = useState<string | null>(null);
  useEffect(() => setHighlightedLineId(null), [viewedId]);
  const lineIds = useMemo(() => new Set(transcript.lines.map((l) => l.id)), [transcript.lines]);
  // Line ids restart per session, so a jump is always a (session, line) pair.
  const [pendingJump, setPendingJump] = useState<{ sessionId: string; lineId: string } | null>(null);
  useEffect(() => {
    if (!pendingJump || viewedId !== pendingJump.sessionId || !lineIds.has(pendingJump.lineId)) return;
    setHighlightedLineId(pendingJump.lineId);
    try {
      document
        .querySelector<HTMLElement>(`[data-line-id="${pendingJump.lineId}"]`)
        ?.scrollIntoView?.({ block: "center", behavior: scrollBehavior() });
    } catch {
      // jsdom / older browsers: the highlight still applies.
    }
    setPendingJump(null);
  }, [pendingJump, viewedId, lineIds]);
  const [focusHighlight, setFocusHighlight] = useState<{ sessionId: string; highlightId: string } | null>(null);

  const { setSearch } = nav;
  const viewSession = (id: string | null) => {
    setPendingJump(null);
    setFocusHighlight(null);
    setSearch({ session: id == null || id === liveId ? undefined : id, line: undefined, highlight: undefined });
  };
  const openHit = (sessionId: string, lineId: string) => {
    setPicked("transcript");
    setPendingJump({ sessionId, lineId });
    if (sessionId !== viewedId) {
      setSearch({ session: sessionId === liveId ? undefined : sessionId, line: undefined, highlight: undefined });
    }
  };

  // Return keyboard focus to the transcript pane after clicking "Back to live".
  const focusPaneOnReturn = useRef(false);
  useEffect(() => {
    if (!focusPaneOnReturn.current || viewingPast) return;
    focusPaneOnReturn.current = false;
    document.querySelector<HTMLElement>('[data-testid="transcript-pane"]')?.focus({ preventScroll: true });
  });

  const dlSession = nav.search.session;
  const dlLine = nav.search.line;
  const dlHighlight = nav.search.highlight;
  const applied = useRef("");
  useEffect(() => {
    const patch: ScreenSearch = {};
    let strip = false;
    if (dlLine || dlHighlight) {
      const signature = `${dlSession ?? ""}|${dlLine ?? ""}|${dlHighlight ?? ""}`;
      if (dlSession && applied.current !== signature) {
        applied.current = signature;
        // A link to something the guest's rights do not cover is just dropped.
        if (dlLine && can.transcriptsRead) {
          setPendingJump({ sessionId: dlSession, lineId: dlLine });
          setPicked("transcript");
        }
        if (dlHighlight && can.highlightsRead) {
          setFocusHighlight({ sessionId: dlSession, highlightId: dlHighlight });
          if (!dlLine || !can.transcriptsRead) setPicked("highlights");
        }
      }
      patch.line = undefined;
      patch.highlight = undefined;
      strip = true;
    } else {
      applied.current = "";
    }
    if (dlSession && dlSession === liveId) {
      patch.session = undefined;
      strip = true;
    }
    if (strip) setSearch(patch, { replace: true });
    // The params are the trigger; setSearch and the rights are read as of the run.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [dlSession, dlLine, dlHighlight, liveId]);

  const paneLabel = viewingLive ? t("session.liveTranscript") : t("session.sessionTranscript");
  const showHistoryPicker = live ? pastSessions.length > 0 : pastSessions.length > 1 || sessionsPager.hasMore;

  const content = (
    <div className="gx-session__main">
      {live && (
        <Card accent className="gx-session__control gx-session__guest-live" data-testid="guest-live-bar">
          <div className="gx-session__bar">
            <div className="gx-session__status">
              <Badge variant="live" dot pulse>
                {t("session.statusLive")}
              </Badge>
              <GuestSessionClock startMs={liveSession.startedMs} />
              {liveSession.activeScene?.name && (
                <span
                  className="gx-session__scene-pill"
                  data-testid="active-scene-pill"
                  title={t("scenes.activeSceneLabel", { name: liveSession.activeScene.name })}
                >
                  <Drama size={13} aria-hidden="true" />
                  <span className="gx-session__scene-pill-name">{liveSession.activeScene.name}</span>
                </span>
              )}
            </div>
          </div>
        </Card>
      )}

      {viewingPast && live ? (
        <div data-testid="viewing-past">
          <Alert
            tone="info"
            role="status"
            action={
              <Button
                variant="secondary"
                size="sm"
                iconStart={<ArrowLeft size={14} />}
                onClick={() => {
                  focusPaneOnReturn.current = true;
                  viewSession(null);
                }}
              >
                {t("session.backToLive")}
              </Button>
            }
          >
            {startedMs != null
              ? t("session.viewingPast", {
                  date: formatDay(new Date(startedMs), lang),
                  time: formatTime(new Date(startedMs), lang),
                })
              : t("session.viewingPastUnknown")}
          </Alert>
        </div>
      ) : viewingPast ? (
        <p className="gx-session__archive-when" role="status">
          {startedMs != null
            ? t("session.viewingPast", {
                date: formatDay(new Date(startedMs), lang),
                time: formatTime(new Date(startedMs), lang),
              })
            : t("session.viewingPastUnknown")}
        </p>
      ) : null}

      {tabs.length > 1 && (
        <div className="gx-session__tabs">
          <SegmentedControl<Tab>
            label={t("session.tabsLabel")}
            value={tab}
            onChange={setPicked}
            options={[
              { value: "transcript", label: t("session.tabTranscript") },
              { value: "highlights", label: t("session.tabHighlights") },
            ]}
          />
        </div>
      )}

      {can.transcriptsRead && viewedId && (
        <section className="gx-session__panel" hidden={tab !== "transcript"}>
          <div className="gx-session__panel-head">
            <h2 className="gx-session__panel-title">{paneLabel}</h2>
          </div>
          <TranscriptSearch sessions={searchableSessions} currentSessionId={viewedId} onOpen={openHit} />
          {transcript.snapshotFailed ? (
            <ErrorState
              title={t("session.transcriptLoadFailedTitle")}
              description={
                viewingPast
                  ? t("session.transcriptLoadFailedPastInline")
                  : t("session.transcriptLoadFailedCurrent")
              }
              onRetry={transcript.retrySnapshot}
            />
          ) : transcript.snapshotLoading ? (
            <Card className="gx-session__pane-loading">
              <Skeleton lines={5} />
            </Card>
          ) : (
            <TranscriptPane
              key={viewedId}
              lines={transcript.lines}
              typing={transcript.typing}
              live={viewingLive}
              visible={tab === "transcript"}
              roster={NO_ROSTER}
              highlightedLineId={highlightedLineId}
              label={paneLabel}
              empty={
                <EmptyState
                  size="inline"
                  icon={viewingLive ? <Mic size={16} /> : undefined}
                  title={viewingLive ? t("session.listening") : t("session.noTranscriptLines")}
                />
              }
            />
          )}
        </section>
      )}

      {can.highlightsRead && viewedId && (
        <section
          className="gx-session__panel gx-session__highlights"
          hidden={tab !== "highlights"}
          aria-label={t("session.highlightsTitle")}
        >
          <h2 className="gx-session__panel-title">{t("session.highlightsTitle")}</h2>
          <HighlightsStrip
            sessionId={viewedId}
            live={viewingLive}
            sessionEndedMs={tsMs(viewed?.endedAt)}
            focusHighlightId={
              focusHighlight && focusHighlight.sessionId === viewedId ? focusHighlight.highlightId : null
            }
            onFocusHandled={() => setFocusHighlight(null)}
          />
        </section>
      )}
    </div>
  );

  return (
    <Page className="gx-session-screen gx-session-archive" data-live={live || undefined}>
      <PageHeader
        eyebrow={guest?.campaignName}
        title={t("access.archiveTitle")}
        description={t("access.archiveLede")}
        actions={
          showHistoryPicker && (
            <SessionHistory
              sessions={pastSessions}
              viewedSessionId={viewedId}
              onPick={viewSession}
              hasMore={sessionsPager.hasMore}
              loadingMore={sessionsPager.loadingMore}
              loadMoreError={sessionsPager.loadMoreError ? errorMessage(sessionsPager.loadMoreError) : null}
              onLoadMore={() => void sessionsPager.loadMore()}
            />
          )
        }
      />

      {viewingLive ? (
        content
      ) : (
        <QueryBoundary
          query={sessionsQ}
          skeleton={<Skeleton.Row count={4} avatar={false} />}
          errorTitle={t("access.archiveLoadError")}
        >
          {pastSessions.length === 0 || !viewedId ? (
            <EmptyState
              icon={<ScrollText size={22} />}
              title={t("access.archiveEmptyTitle")}
              description={t("access.archiveEmptyDesc")}
            />
          ) : (
            content
          )}
        </QueryBoundary>
      )}
    </Page>
  );
}

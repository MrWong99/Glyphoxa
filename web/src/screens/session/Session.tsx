import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties } from "react";
import { createClient } from "@connectrpc/connect";
import { useQuery, useMutation, useTransport } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { ArrowLeft, Circle, Copy, Download, Drama, Eraser, Mic, Play, Scissors, ScrollText, Square, TriangleAlert } from "lucide-react";
import { toast } from "sonner";

import { SessionService, CampaignService, ProviderService } from "@gen/glyphoxa/management/v1/management_pb";
import type { VoiceSession } from "@gen/glyphoxa/management/v1/management_pb";
import { Alert } from "@/components/ui/Alert";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { Card } from "@/components/ui/Card";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog";
import { EmptyState } from "@/components/ui/EmptyState";
import { ErrorState } from "@/components/ui/ErrorState";
import { Page, PageHeader } from "@/components/ui/Page";
import { SegmentedControl } from "@/components/ui/SegmentedControl";
import { Select } from "@/components/ui/Select";
import { Skeleton } from "@/components/ui/Skeleton";
import { FirstCampaignCTA } from "@/components/FirstCampaignCTA";
import { scrollBehavior } from "@/lib/reducedMotion";
import { useActionHost } from "@/actions/ActionHost";
import { invocationAvailability } from "@/actions/availability";
import { pendingKey } from "@/actions/executors";
import { actionById } from "@/actions/registry";
import { toastReporter } from "@/actions/reporters";
import type { Invocation } from "@/actions/types";
import { useScreenNav, type ScreenSearch } from "@/app/screenNav";
import { errorMessage, errorReason, isNotFound } from "@/lib/connectError";
import { downloadBlob } from "@/lib/download";
import { invalidateMethodQueries } from "@/lib/queryClient";
import { dedupeById, useMorePages } from "@/lib/useMorePages";
import { formatElapsed, useElapsedSeconds } from "@/lib/useLiveSession";
import { useI18n, type Lang, type MessageKey, type TFunc } from "@/i18n";
import { ActionBar } from "./ActionBar";
import { failureText, reasonNeedsSetup } from "./failureText";
import { HighlightsStrip } from "./HighlightsStrip";
import { Preflight, discordCheck } from "./Preflight";
import { RecapCard, copyText } from "./RecapCard";
import { RecordingsPanel } from "./RecordingsPanel";
import { SessionBindAffordance, type BindPrefill } from "./SessionBindAffordance";
import { SessionBoard } from "./SessionBoard";
import { SessionHistory } from "./SessionHistory";
import { formatDay, formatDuration, formatStamp, formatTime, formatUsd, sessionDurationMs, tsMs } from "./sessionFormat";
import { ShareHighlightDialog } from "./ShareHighlightDialog";
import { speakingAgentName } from "./speakers";
import { sessionActionErrorMessage } from "./startStopError";
import { transcriptFilename, transcriptMarkdown } from "./transcriptMarkdown";
import { TranscriptPane } from "./TranscriptPane";
import { TranscriptSearch } from "./TranscriptSearch";
import { UnlinkedVoiceNotice } from "./UnlinkedVoiceNotice";
import { useHighlights } from "./useHighlights";
import { useGenerateRecap, useRecapResult, useRecapsInFlight } from "./useRecap";
import { recordingErrorMessage, useRecordingControls, useRecordings } from "./useRecordings";
import { STOP_CONFIRM_AFTER_S, useSessionControls } from "./useSessionControls";
import { useSessionEvents } from "./useSessionEvents";
import { VoicePanel } from "./VoicePanel";

import "./session.css";

// The Session screen (#72) drives the live Voice Session on the live
// SessionService (ADR-0039): Start/Stop call the in-process SessionManager, the
// status badge and elapsed timer reflect the running session, and an idle screen
// summarizes the last one that ended.
//
// It is laid out for the table, not for a settings page:
//
//   - while live, the control bar (status, clock, Stop) sticks to the top of
//     the content area and the voice rail stays beside it, so Stop and mute are
//     always one move away;
//   - the transcript scrolls in its OWN bounded pane, following the newest
//     line, so the page under those controls never moves;
//   - Transcript, Highlights and the prep Board are tabs over one pane instead
//     of three sections stacked down a page;
//   - idle, the control card answers "will tonight work?" before Start is
//     pressed (pre-flight), and afterwards says why a session ended;
//   - under the control card sits the Action bar (ADR-0070): the Table Actions
//     as tiles and as a typed line. It is part of the sticky top, so it stays
//     in reach while live. Only where there is a Table Action host — a
//     Campaign Guest, and a screen under test without one, get none.
//
// Which session is on screen is the URL's ?session= (useScreenNav, ADR-0063
// amendment): Back steps through the sessions the GM looked at and a reload
// restores the view. ?line= and ?highlight= are one-shot deep links into that
// session, applied once and stripped.

export { formatElapsed, STOP_CONFIRM_AFTER_S };

// SESSION_REFETCH_MS is the getSession poll cadence while a session is live —
// belt and suspenders for #144: even if the SSE terminal frame is missed, a
// session that dies server-side flips the badge within one interval.
export const SESSION_REFETCH_MS = 5000;

// sessionRefetchInterval is the getSession refetchInterval policy: poll while
// the last read said active, stop polling when idle. Exported so the config is
// pinned by a unit test.
export function sessionRefetchInterval(query: { state: { data?: { active?: boolean } } }): number | false {
  return query.state.data?.active ? SESSION_REFETCH_MS : false;
}

type Tab = "transcript" | "highlights" | "recordings" | "board";

function isTab(value: string | undefined): value is Tab {
  return value === "transcript" || value === "highlights" || value === "recordings" || value === "board";
}

// lastSummary renders the idle "Last session ended …" line from an ended session.
// The clock follows the display language rather than a hand-rolled 24-hour stamp,
// so an English reader gets "09:00 PM" where a German one gets "21:00".
function lastSummary(session: VoiceSession, t: TFunc, lang: Lang): string {
  const endedMs = tsMs(session.endedAt);
  const ended = endedMs != null ? new Date(endedMs) : null;

  // Time-only for a session that ended today; older sessions carry the date
  // (and the year once it differs) — a bare "ended 11:59 PM" days later reads
  // as tonight.
  const when = ended
    ? ended.toDateString() === new Date().toDateString()
      ? formatTime(ended, lang)
      : formatStamp(ended, lang)
    : "—";

  const duration = formatDuration(sessionDurationMs(session) ?? 0, t);
  return session.lineCount === 1
    ? t("session.lastSummaryOne", { when, duration })
    : t("session.lastSummary", { when, duration, n: session.lineCount });
}

// SessionClock is the live count-up. Its own component because it re-renders
// every second, and the screen around it should not.
function SessionClock({ startMs }: { startMs: number | null }) {
  const elapsed = useElapsedSeconds(startMs);
  return (
    <span className="gx-session__timer" data-testid="elapsed">
      {formatElapsed(elapsed)}
    </span>
  );
}

// RecordingClock is the active recording's live elapsed counter, isolated from
// Session so the 1s tick never re-renders the whole screen.
function RecordingClock({ startMs }: { startMs: number | null }) {
  const elapsed = useElapsedSeconds(startMs);
  return (
    <span className="gx-session__rec-timer" data-testid="recording-elapsed">
      {formatElapsed(elapsed)}
    </span>
  );
}

export function Session() {
  const { t, lang } = useI18n();
  const nav = useScreenNav();
  const queryClient = useQueryClient();
  const { data, isPending: sessionPending } = useQuery(
    SessionService.method.getSession,
    {},
    { refetchInterval: sessionRefetchInterval },
  );
  // retry:false matches every other observer of this shared cache entry (the
  // topbar switcher, Configuration): a fresh install's CodeNotFound settles at
  // once whichever observer triggers the fetch, instead of retry semantics
  // depending on mount order. The header renders from retained data, so a
  // transient blip costs nothing visible here.
  const campaignQ = useQuery(CampaignService.method.getActiveCampaign, {}, { retry: false });
  const campaign = campaignQ.data?.campaign;
  const campaignName = campaign?.name;
  const activeCampaignId = campaign?.id ?? null;

  // The campaign's Agents: the voice rail lists them, the pre-flight counts
  // them, and the transcript draws each NPC in its rail colour. One cache
  // entry, shared with the rail's own observer.
  const rosterQ = useQuery(CampaignService.method.getCampaignRoster, {});
  const roster = useMemo(() => rosterQ.data?.roster ?? [], [rosterQ.data]);

  const active = data?.active ?? false;
  const session = data?.session;
  const currentId = session?.id ?? null;

  // ---- which session is on screen ------------------------------------------
  //
  // ListSessions returns a keyset-paginated slice of the campaign's sessions
  // newest-first (server-scoped, never a client id). retry:false keeps the
  // history a soft feature — a server without the RPC just shows none.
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
  const pastSessions = useMemo(
    () => dedupeById([...(sessionsQ.data?.sessions ?? []), ...sessionsPager.extraPages.flat()]),
    [sessionsQ.data, sessionsPager.extraPages],
  );

  // ?session= is the session being VIEWED; absent means the current one — the
  // live feed stays the default (#270 AC5). Until getSession has settled there
  // is no "current" to compare against, so nothing is rendered as past yet: a
  // link to the LIVE session must not flash the past-session view (#591).
  const viewedId = nav.search.session ?? null;
  const viewingPast = !sessionPending && viewedId != null && viewedId !== currentId;
  const renderedSessionId = sessionPending ? null : (viewedId ?? currentId);
  const viewedSession = viewingPast ? pastSessions.find((s) => s.id === viewedId) : undefined;
  // The session on screen, when its row is known: the viewed past one, else
  // the current one.
  const renderedSession = viewingPast ? viewedSession : session;
  const renderedLive = active && !viewingPast;

  // Spend-cap-reached state (#130, ADR-0046): the live reload truth is GetSession
  // (spend_cap_state + estimated_spend_usd); the SSE "spendcap" frame patches the
  // same cache so it appears without waiting for the interval refetch. Every
  // surfaced figure is labelled an ESTIMATE.
  const spendCapState = active ? data?.spendCapState : undefined;
  const estimatedSpendUsd = data?.estimatedSpendUsd ?? 0;

  // Start, Stop and the voice channel a Start joins live in useSessionControls,
  // shared with the Start / End Table Actions. A failing Start/Stop must not be
  // swallowed (#144): surface it (ADR-0017: sonner); the hook invalidates the
  // read, so a Stop that hits "no active session" snaps the badge off Live.
  // The reasons the server marks are translated (startStopError.ts); any other
  // message stays verbatim, interpolated into the localized template.
  const onError = (key: MessageKey) => (err: Error) => {
    toast.error(t(key, { message: sessionActionErrorMessage(err, t) }));
  };
  const startedMs = active ? tsMs(session?.startedAt) : null;
  const {
    start,
    stop,
    requestStop,
    confirmingStop,
    setConfirmingStop,
    channelsLoading,
    channels,
    defaultChannelId,
    channelsUnsupported,
    channelsError,
    setPickedChannelId,
    selectedChannelId,
    channelPickNeeded,
  } = useSessionControls({
    readsEnabled: true,
    active,
    startedMs,
    onStartError: onError("session.couldntStart"),
    onStopError: onError("session.couldntStop"),
  });

  const discord = discordCheck(
    {
      loading: channelsLoading,
      error: channelsError,
      unsupported: channelsUnsupported,
      channelCount: channels.length,
      selectedChannelName: channels.find((c) => c.id === selectedChannelId)?.name ?? null,
    },
    t,
  );

  // "Set as default" persists the current pick as the guild's Default Voice
  // Channel (SaveDiscordSettings with only voice_channel_id on the wire — the
  // guild stays untouched). Refresh the picker read so the default marker and
  // the Configuration read both follow.
  const saveDefaultChannel = useMutation(ProviderService.method.saveDiscordSettings, {
    onSuccess: () => {
      void invalidateMethodQueries(
        queryClient,
        SessionService.method.listSessionVoiceChannels,
        ProviderService.method.listProviderConfigs,
      );
    },
    onError: (err: Error) => toast.error(t("session.couldntSaveDefaultChannel", { message: errorMessage(err) })),
  });

  // ---- transcript --------------------------------------------------------------
  //
  // Snapshot + SSE tail into the query cache (#73). The live tail opens only
  // when the rendered session IS the running one; a past session replays its
  // persisted snapshot with no stream (#270, AC5).
  const transcript = useSessionEvents(renderedSessionId ?? undefined, renderedLive, viewingPast);
  const hasLines = transcript.lines.length > 0;
  // The RUNNING session's transcript, whichever session is on screen: the
  // control bar describes the live session, and a past session's snapshot
  // carries no connection state. While a past one is viewed, a second,
  // stream-less read holds the live session's entry: the state its stream last
  // reported, or its snapshot when the page opened straight onto a past one.
  const liveWhileBrowsing = useSessionEvents(active && viewingPast ? (currentId ?? undefined) : undefined, false);
  const liveTranscript = viewingPast ? liveWhileBrowsing : transcript;
  const liveConnection = liveTranscript.connection;
  const liveHasLines = liveTranscript.lines.length > 0;

  // Gateway connection state (#123): a fatal rejection is failed from EITHER the
  // durable session status (the reload/poll truth: status "failed" + end_reason) OR
  // the live SSE "connection" frame (immediate, with its detail).
  const sessionFailed = session?.status === "failed";
  const liveFailed = active && liveConnection === "failed";
  const failed = sessionFailed || liveFailed;
  const failureReason = sessionFailed ? session?.endReason : liveTranscript.connectionDetail;
  // "Live" is a claim that the Bot is in the channel, so the badge only makes
  // it once the relay reports the gateway connected — until then it reads
  // "Connecting…". A transcript line is proof of the same thing, for a relay
  // that reports no connection state.
  const connected =
    active && !failed && (liveConnection === "connected" || (liveConnection === undefined && liveHasLines));

  // ---- tabs --------------------------------------------------------------------
  //
  // One pane, four views. A view is mounted the first time it is opened and
  // then kept (hidden) — a clip or recording keeps playing while the GM reads
  // the transcript, and the board does not refetch on every glance.
  const initialTab: Tab = isTab(nav.search.tab) ? nav.search.tab : "transcript";
  const [tab, setTab] = useState<Tab>(initialTab);
  const [visited, setVisited] = useState<ReadonlySet<Tab>>(() => new Set<Tab>([initialTab]));
  const showTab = (next: Tab) => {
    setTab(next);
    setVisited((prev) => (prev.has(next) ? prev : new Set([...prev, next])));
  };
  const dlTab = nav.search.tab;
  useEffect(() => {
    if (isTab(dlTab)) showTab(dlTab);
  }, [dlTab]);

  // ---- recordings (ADR-0081, GM-only) ----------------------------------------
  const activeRecording = active ? data?.activeRecording : undefined;
  const activeRecordingId = activeRecording?.id;
  const recordingActive = Boolean(activeRecordingId);
  const recordingStartedMs = recordingActive ? tsMs(activeRecording?.startedAt) : null;
  const recordingsQ = useRecordings();
  const recordingsCount = recordingsQ.data ? recordingsQ.data.recordings.length : undefined;
  // In split mode (or while browsing a past session when the live EventSource
  // is closed), GetSession's 5s poll is what observes external start/stop
  // transitions from Discord /record, Butler set_recording, or quota auto-stop.
  // Invalidate ListRecordings whenever activeRecording?.id transitions.
  const prevActiveRecordingId = useRef<string | undefined | null>(null);
  useEffect(() => {
    if (sessionPending) return;
    if (prevActiveRecordingId.current === null) {
      prevActiveRecordingId.current = activeRecordingId;
      return;
    }
    if (prevActiveRecordingId.current !== activeRecordingId) {
      prevActiveRecordingId.current = activeRecordingId;
      void invalidateMethodQueries(queryClient, SessionService.method.listRecordings);
    }
  }, [sessionPending, activeRecordingId, queryClient]);
  const { startRecording, stopRecording } = useRecordingControls({
    onStartSuccess: () => toast.success(t("session.recordingStartedToast")),
    onStartError: (err) =>
      toast.error(t("session.couldntStartRecording", { message: recordingErrorMessage(err, t) })),
    onStopSuccess: () => toast.success(t("session.recordingStoppedToast")),
    onStopError: (err) =>
      toast.error(t("session.couldntStopRecording", { message: recordingErrorMessage(err, t) })),
  });

  // ---- deep links: jump to a line, focus a highlight ---------------------------
  //
  // Clicking a search hit highlights (and scrolls to) that line. Relay line ids
  // RESTART per session ("u:<n>"/"a:<turn>"), so both "in view" and the pending
  // jump key on the hit's SESSION too — otherwise an older session's "u:3"
  // would collide with the rendered "u:3" (#270).
  const [highlightedLineId, setHighlightedLineId] = useState<string | null>(null);
  const renderedLineIds = useMemo(() => new Set(transcript.lines.map((l) => l.id)), [transcript.lines]);
  const jumpToLine = (lineId: string) => {
    setHighlightedLineId(lineId);
    const el = document.querySelector(`[data-line-id="${lineId}"]`);
    try {
      (el as HTMLElement | null)?.scrollIntoView?.({ block: "center", behavior: scrollBehavior() });
    } catch {
      // jsdom / older browsers: scrollIntoView is a no-op; the highlight still applies.
    }
  };
  // A stale highlight must not carry across a session switch — the same id in
  // the newly-viewed session is a different line.
  useEffect(() => setHighlightedLineId(null), [renderedSessionId]);

  // Manual GM highlight clip (#694): cuts the last 45s of consented Rollover
  // Tape audio as a Highlight Candidate and refreshes the Highlights strip.
  const clipHighlight = useMutation(SessionService.method.clipHighlight, {
    onSuccess: (res) => {
      toast.success(t("session.clippedToast", { seconds: res.seconds }));
      void invalidateMethodQueries(queryClient, SessionService.method.listHighlights);
    },
    onError: (err: Error) => {
      const reason = errorReason(err);
      if (reason === "tape_disabled") {
        toast.error(t("actions.errTapeDisabled"));
      } else if (reason === "no_consented_audio") {
        toast.error(t("actions.errNoConsentedAudio"));
      } else {
        toast.error(t("session.couldntClip", { message: errorMessage(err) }));
      }
    },
  });

  // A jump to a line of a session that is not on screen yet waits here until
  // that session's snapshot has loaded (#270 AC4).
  const [pendingJump, setPendingJump] = useState<{ sessionId: string; lineId: string } | null>(null);
  useEffect(() => {
    if (!pendingJump) return;
    if (renderedSessionId === pendingJump.sessionId && renderedLineIds.has(pendingJump.lineId)) {
      jumpToLine(pendingJump.lineId);
      setPendingJump(null);
    }
  }, [pendingJump, renderedSessionId, renderedLineIds]);

  // A palette Highlight hit: once the strip renders THAT session's rows it
  // scrolls to the highlight and reports back (#591).
  const [focusHighlight, setFocusHighlight] = useState<{ sessionId: string; highlightId: string } | null>(null);

  // viewSession is the ONE way the viewed session changes by hand: it always
  // drops a queued jump or focus, so a manual pick never inherits a stale one
  // from an earlier search click (#270 finding 3). null returns to current/live.
  const { setSearch } = nav;
  const viewSession = (id: string | null) => {
    setPendingJump(null);
    setFocusHighlight(null);
    setSearch({ session: id == null || id === currentId ? undefined : id, line: undefined, highlight: undefined });
  };

  // openHit routes a clicked search hit: if its line is on screen, highlight it
  // at once; otherwise view that session and queue the jump (#270 AC4).
  const openHit = (sessionId: string, lineId: string) => {
    showTab("transcript");
    if (sessionId === renderedSessionId && renderedLineIds.has(lineId)) {
      jumpToLine(lineId);
      return;
    }
    setFocusHighlight(null);
    setPendingJump({ sessionId, lineId });
    if (sessionId !== renderedSessionId) {
      setSearch({ session: sessionId === currentId ? undefined : sessionId, line: undefined, highlight: undefined });
    }
  };

  // The one-shot URL keys. ?line= and ?highlight= name something INSIDE
  // ?session= (always the pair — line ids restart per session): they are
  // applied once getSession has settled and then stripped (replace, no history
  // entry), so a later jump to the same target fires again. ?session= itself
  // stays — it is the view — unless it names the current session, where it is
  // only noise. All of it is ONE patch: two setSearch calls in a tick would
  // race each other.
  const dlSession = nav.search.session;
  const dlLine = nav.search.line;
  const dlHighlight = nav.search.highlight;
  const appliedLink = useRef("");
  useEffect(() => {
    if (sessionPending) return;
    const patch: ScreenSearch = {};
    let strip = false;
    if (dlLine || dlHighlight) {
      const signature = `${dlSession ?? ""}|${dlLine ?? ""}|${dlHighlight ?? ""}`;
      // line/highlight are meaningless without their session half: strays are
      // only stripped.
      if (dlSession && appliedLink.current !== signature) {
        appliedLink.current = signature;
        if (dlLine) {
          setPendingJump({ sessionId: dlSession, lineId: dlLine });
          showTab("transcript");
        }
        if (dlHighlight) {
          setFocusHighlight({ sessionId: dlSession, highlightId: dlHighlight });
          if (!dlLine) showTab("highlights");
        }
      }
      patch.line = undefined;
      patch.highlight = undefined;
      strip = true;
    } else {
      appliedLink.current = "";
    }
    if (dlSession && dlSession === currentId) {
      patch.session = undefined;
      strip = true;
    }
    if (strip) setSearch(patch, { replace: true });
    // The params and the settle gate are the triggers; setSearch is read as of
    // the run.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [dlSession, dlLine, dlHighlight, sessionPending, currentId]);

  // Active-Campaign switch (#270 finding 1): the switcher sweeps the
  // Active-Campaign-scoped caches, but ?session= names a session of the
  // PREVIOUS campaign — without this the old campaign's transcript keeps
  // rendering under the new campaign's name. Drop the view when the resolved
  // campaign id CHANGES from one campaign to another. The initial null→id
  // arrival (a cold load) is not a switch: resetting there would throw away a
  // deep link, for no gain.
  const prevCampaignRef = useRef<string | null>(null);
  useEffect(() => {
    const prev = prevCampaignRef.current;
    prevCampaignRef.current = activeCampaignId;
    if (prev != null && prev !== activeCampaignId) {
      setPendingJump(null);
      setFocusHighlight(null);
      setSearch({ session: undefined, line: undefined, highlight: undefined, tab: undefined }, { replace: true });
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [activeCampaignId]);

  // A failed transcript snapshot (#270 finding 4) must NOT masquerade as the
  // empty state — "start a session" reads as a lost archive, "Listening…" as a
  // mute table. It is an inline error with a retry, and a toast once.
  const snapshotFailed = transcript.snapshotFailed;
  useEffect(() => {
    if (snapshotFailed) {
      toast.error(viewingPast ? t("session.transcriptLoadFailedPastToast") : t("session.transcriptLoadFailedCurrent"));
    }
    // t is stable per language; re-toasting on a language switch would be noise.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [snapshotFailed, viewingPast]);

  // ---- recap -------------------------------------------------------------------
  //
  // Recaps live in the query cache, keyed by the session they cover
  // (useRecap.ts), so the one on screen is simply the rendered session's.
  const generateRecap = useGenerateRecap();
  const recap = useRecapResult(renderedSessionId);
  const recapsInFlight = useRecapsInFlight();
  const recapPending = renderedSessionId != null && recapsInFlight.has(renderedSessionId);
  // A recap needs an ended session's persisted lines.
  // A session with no lines (a false start) has nothing to recap.
  const canRecap = renderedSession != null && renderedSession.status !== "running" && renderedSession.lineCount > 0;

  // ---- forget session memory for NPCs (#902, GM-only) ------------------------
  //
  // Past (non-running) Voice Sessions with recallable Transcript Chunks can be
  // excluded from NPC and Stand-in Hot Context recall without touching the
  // persisted Transcript, Recaps, or human Transcript Search.
  const [confirmForgetSessionId, setConfirmForgetSessionId] = useState<string | null>(null);
  useEffect(() => setConfirmForgetSessionId(null), [renderedSessionId]);
  const forgetSessionMemory = useMutation(SessionService.method.forgetSessionMemory, {
    onSuccess: () => {
      toast.success(t("session.forgottenToast"));
      void invalidateMethodQueries(
        queryClient,
        SessionService.method.listSessions,
        SessionService.method.getSession,
        CampaignService.method.listAgentMemory,
      );
    },
    onError: (err: Error) => {
      toast.error(t("session.couldntForget", { message: errorMessage(err) }));
    },
  });

  // ---- highlights --------------------------------------------------------------
  //
  // The strip reads this same cache entry; observing it here too gives the tab
  // its count and lets a highlight captured mid-session announce itself while
  // the GM is on another tab.
  const highlightsQ = useHighlights(renderedSessionId ?? undefined, renderedLive);
  const highlights = useMemo(() => highlightsQ.data?.highlights ?? [], [highlightsQ.data]);
  const seenHighlights = useRef<{ sessionId: string | null; ids: Set<string> | null }>({ sessionId: null, ids: null });
  useEffect(() => {
    const seen = seenHighlights.current;
    if (seen.sessionId !== renderedSessionId) {
      seen.sessionId = renderedSessionId;
      seen.ids = null;
    }
    if (!highlightsQ.data) return;
    const ids = new Set(highlights.map((h) => h.id));
    // The first load is what was already there, not news.
    if (seen.ids && renderedLive) {
      const fresh = highlights.filter((h) => !seen.ids!.has(h.id));
      if (fresh.length > 0) {
        toast(t("session.highlightCaptured"), {
          action: { label: t("session.highlightShow"), onClick: () => showTab("highlights") },
        });
      }
    }
    seen.ids = ids;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [highlights, highlightsQ.data, renderedSessionId, renderedLive]);

  // ---- the end of a session ----------------------------------------------------
  //
  // live → idle is an event the GM may not have caused (the idle watchdog, a
  // spending limit, a dead gateway), so it is announced once, with the reason
  // when there is one, and with the obvious next step: the recap.
  const wasActive = useRef<boolean | null>(null);
  useEffect(() => {
    const prev = wasActive.current;
    wasActive.current = sessionPending ? null : active;
    if (prev !== true || active || !session) return;
    const reason = failureText(session.endReason, t);
    // A false start with no lines has nothing to recap.
    const recapAction =
      session.status === "ended" && session.lineCount > 0
        ? { action: { label: t("session.generateRecap"), onClick: () => generateRecap(session.id) } }
        : {};
    if (session.status === "failed") {
      toast.error(reason ? t("session.endedFailedToast", { reason }) : t("session.connectionFailed"));
    } else if (reason) {
      toast.warning(t("session.endedAutoToast", { reason }), { duration: 15_000, ...recapAction });
    } else {
      toast(t("session.endedToast"), recapAction);
    }
    // The active edge is the trigger; the session row is read as of that edge.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active, sessionPending]);

  // Start and Stop swap places when the session flips, and a button that goes
  // busy is disabled — either way a keyboard user's focus would be left on
  // <body>. Hand it to the button that took the old one's place.
  const primaryRef = useRef<HTMLButtonElement | null>(null);
  const flipped = useRef<boolean | null>(null);
  useLayoutEffect(() => {
    const prev = flipped.current;
    flipped.current = sessionPending ? null : active;
    if (prev == null || prev === active) return;
    const focused = document.activeElement;
    if (focused === null || focused === document.body) primaryRef.current?.focus();
  }, [active, sessionPending]);

  // The sticky bar's height feeds the voice rail's sticky offset (the bar wraps
  // on a narrow screen, so it is measured, not assumed).
  // The bar is held in state (a callback ref), not a ref object: the first
  // render can be the zero-campaign card, and the observer must attach when
  // the bar mounts later.
  const [bar, setBar] = useState<HTMLDivElement | null>(null);
  const [barHeight, setBarHeight] = useState<number | null>(null);
  useLayoutEffect(() => {
    if (!bar || typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(() => setBarHeight(Math.round(bar.getBoundingClientRect().height)));
    observer.observe(bar);
    return () => observer.disconnect();
  }, [bar]);

  // ---- the Action bar (ADR-0070) ------------------------------------------------
  //
  // Its height is measured too, into a second variable: the transcript pane's
  // height is "the viewport minus the chrome above it", that chrome is a
  // literal in session.css, and the bar (which grows by a row when it has a
  // result to show) is added to it there. Without a bar the variable is unset
  // and the pane is exactly as tall as it always was.
  const host = useActionHost();
  const [actionBar, setActionBar] = useState<HTMLDivElement | null>(null);
  const [actionBarHeight, setActionBarHeight] = useState<number | null>(null);
  useLayoutEffect(() => {
    if (!actionBar || typeof ResizeObserver === "undefined") {
      setActionBarHeight(null);
      return;
    }
    const measure = () => {
      // The bar's block size plus the gap that separates it from the card.
      const gap = parseFloat(getComputedStyle(actionBar).marginTop) || 0;
      setActionBarHeight(Math.round(actionBar.getBoundingClientRect().height + gap));
    };
    const observer = new ResizeObserver(measure);
    observer.observe(actionBar);
    return () => observer.disconnect();
  }, [actionBar]);
  // While the bar's suggestion list is open the sticky top is lifted above the
  // sticky voice strip (session.css, data-popup-open).
  const [actionListOpen, setActionListOpen] = useState(false);

  // While idle the picker beside the Start button says which voice channel a
  // session would join. The host is told (and told again whenever it changes),
  // so a Start with no channel typed — on the bar's line, in the palette, or
  // from the "Start session" button a live-only tile offers — joins the one
  // the GM sees here; one that still needs a pick puts focus on the picker.
  const channelPicker = useRef<HTMLDivElement | null>(null);
  const focusChannelPicker = useCallback(() => {
    channelPicker.current?.querySelector<HTMLElement>('[role="combobox"]')?.focus();
  }, []);
  const registerStartChannel = host?.registerStartChannel;
  useEffect(() => {
    if (!registerStartChannel || active) return;
    return registerStartChannel(selectedChannelId, focusChannelPicker);
  }, [registerStartChannel, active, selectedChannelId, focusChannelPicker]);

  // The Search Table Action fills the transcript search box: the screen holds
  // the box's text and announces itself to the host, which hands a `/search`
  // here — also one run from the palette on another screen, which is delivered
  // as soon as this one has mounted.
  const [searchText, setSearchText] = useState("");
  const searchInput = useRef<HTMLInputElement | null>(null);
  const focusSearch = useRef(false);
  const registerSearch = host?.registerSearch;
  useEffect(() => {
    if (!registerSearch) return;
    return registerSearch((query) => {
      setSearchText(query);
      showTab("transcript");
      focusSearch.current = true;
    });
    // showTab only calls state setters, so the one captured here never goes stale.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [registerSearch]);
  useEffect(() => {
    const input = searchInput.current;
    if (!focusSearch.current || !input) return;
    focusSearch.current = false;
    input.scrollIntoView?.({ block: "nearest" });
    input.focus();
  });

  // ---- the recap's deliveries (ADR-0070) ---------------------------------------
  //
  // "Read aloud" and "Post to Discord…" on the recap card are the Recap Table
  // Action run for the session on screen: the same run a typed `/recap aloud`
  // makes, so the recap already written is reused, posting asks first (the
  // host's dialog), and one run at a time is in flight. The card has no status
  // region of its own and the post dialog closes before anything is posted, so
  // the outcome is a toast, like the card's Copy.
  const recapInvocation = (delivery: "aloud" | "post"): Invocation => ({
    action: "recap",
    sessionId: renderedSessionId ?? "",
    delivery,
    channelId: "",
  });
  const deliverRecap = (delivery: "aloud" | "post") => {
    if (!host || !renderedSessionId) return;
    void host.run(recapInvocation(delivery), toastReporter(), "form");
  };
  const recapDelivering = (delivery: "aloud" | "post") =>
    host != null && renderedSessionId != null && host.isPending(pendingKey(recapInvocation(delivery)));
  // Reading aloud needs the live session the Butler speaks in; the card's
  // button gives the action's own reason while there is none.
  const speakAvailability = host
    ? invocationAvailability(actionById("recap"), recapInvocation("aloud"), host.env, t)
    : null;
  const speakBlocked = speakAvailability && !speakAvailability.ok ? speakAvailability.reason : undefined;

  // ---- in-flight player bind ---------------------------------------------------
  const [bindOpen, setBindOpen] = useState(false);
  const [bindPrefill, setBindPrefill] = useState<BindPrefill | null>(null);

  // What belongs to the running session goes with it when it ends, whoever
  // ended it (the idle watchdog, a spending limit): an open Stop confirm would
  // otherwise send a Stop to nothing, and the bind form would greet the next
  // evening already open, seeded with tonight's person.
  useEffect(() => {
    if (active) return;
    setConfirmingStop(false);
    setBindOpen(false);
    setBindPrefill(null);
  }, [active]);

  // "Back to live" unmounts itself; the transcript it returned to takes the
  // keyboard focus instead of <body>.
  const focusPaneOnReturn = useRef(false);
  useEffect(() => {
    if (!focusPaneOnReturn.current || viewingPast) return;
    focusPaneOnReturn.current = false;
    document.querySelector<HTMLElement>('[data-testid="transcript-pane"]')?.focus({ preventScroll: true });
  });

  // Zero campaigns (#267): GetActiveCampaign is CodeNotFound and a session can't
  // start, so the create-first-campaign card replaces the screen instead of
  // surfacing raw "no active campaign" errors. Creating swaps the live screen in.
  if (!campaignQ.data && campaignQ.isError && isNotFound(campaignQ.error)) {
    return (
      <Page className="gx-session-screen">
        <PageHeader title={t("session.title")} />
        <Card accent>
          <FirstCampaignCTA />
        </Card>
      </Page>
    );
  }

  const exportable = !renderedLive && hasLines;
  const renderedStartedMs = tsMs(renderedSession?.startedAt);
  const exportMarkdown = () =>
    transcriptMarkdown({
      campaignName,
      startedAt: renderedStartedMs != null ? new Date(renderedStartedMs) : null,
      lines: transcript.lines,
      t,
      lang,
    });

  const viewedStartedMs = tsMs(viewedSession?.startedAt);
  const paneLabel = renderedLive ? t("session.liveTranscript") : t("session.sessionTranscript");

  const recapButton = canRecap && renderedSession && !recap && (
    <Button
      variant="secondary"
      size="sm"
      iconStart={<ScrollText size={15} />}
      onClick={() => generateRecap(renderedSession.id)}
      disabled={recapPending}
      data-testid="recap-button"
    >
      {t("session.recap")}
    </Button>
  );

  // Resolve memory status from the rendered VoiceSession (and fall back to the
  // matching ListSessions row so idle latest-session view stays in sync too).
  const renderedSessionFromList = renderedSessionId
    ? pastSessions.find((s) => s.id === renderedSessionId)
    : undefined;
  const memoryChunkCount =
    (renderedSession?.memoryChunkCount || renderedSessionFromList?.memoryChunkCount) ?? 0;
  const memoryForgotten = Boolean(
    renderedSession?.memoryForgotten || renderedSessionFromList?.memoryForgotten,
  );
  const isPastSession =
    renderedSessionId != null &&
    !renderedLive &&
    (renderedSession ? renderedSession.status !== "running" : viewingPast);
  const canForgetMemory = isPastSession && memoryChunkCount > 0 && !memoryForgotten;
  const forgetMemoryControl = canForgetMemory ? (
    <Button
      variant="ghost"
      size="sm"
      iconStart={<Eraser size={14} />}
      onClick={() => setConfirmForgetSessionId(renderedSessionId)}
      loading={
        forgetSessionMemory.isPending &&
        forgetSessionMemory.variables?.sessionId === renderedSessionId
      }
      data-testid="forget-session-memory-button"
    >
      {t("session.forgetForNpcs")}
    </Button>
  ) : isPastSession && memoryForgotten ? (
    <Badge
      variant="neutral"
      size="sm"
      className="gx-session__memory-badge"
      data-testid="session-memory-forgotten-badge"
    >
      {t("session.forgottenByNpcs")}
    </Badge>
  ) : null;
  const renderedInLastBanner = !active && !viewingPast && session && session.status === "ended";

  return (
    <Page
      className="gx-session-screen"
      data-live={active || undefined}
      style={
        barHeight != null || actionBarHeight != null
          ? ({
              ...(barHeight != null ? { "--gx-session-bar-h": `${barHeight}px` } : {}),
              ...(actionBarHeight != null ? { "--gx-session-actionbar-h": `${actionBarHeight}px` } : {}),
            } as CSSProperties)
          : undefined
      }
    >
      <PageHeader
        eyebrow={campaignName}
        title={t("session.title")}
        actions={
          pastSessions.length > 0 && (
            <SessionHistory
              sessions={pastSessions}
              viewedSessionId={renderedSessionId}
              onPick={viewSession}
              hasMore={sessionsPager.hasMore}
              loadingMore={sessionsPager.loadingMore}
              loadMoreError={sessionsPager.loadMoreError ? errorMessage(sessionsPager.loadMoreError) : null}
              onLoadMore={() => void sessionsPager.loadMore()}
            />
          )
        }
      />

      <div className="gx-session__layout">
        {/* The sticky element is this wrapper, not the card: its page-coloured
            padding is what keeps a scrolling line from showing above the card
            or around its rounded corners. */}
        <div className="gx-session__top" ref={setBar} data-popup-open={actionListOpen ? "true" : undefined}>
        <Card accent className="gx-session__control">
          <div className="gx-session__bar">
            <div className="gx-session__status">
              {sessionPending ? (
                <Skeleton lines={1} className="gx-session__status-loading" />
              ) : failed ? (
                <Badge variant="danger" dot>
                  {t("session.statusFailed")}
                </Badge>
              ) : active && connected ? (
                <Badge variant="live" dot pulse>
                  {t("session.statusLive")}
                </Badge>
              ) : active ? (
                <Badge variant="warning" dot pulse data-testid="connection-state">
                  {t("session.connecting")}
                </Badge>
              ) : (
                <Badge variant="neutral" dot>
                  {t("session.statusIdle")}
                </Badge>
              )}
              {/* The clock only means something while a session runs; idle, a
                  frozen 00:00:00 reads as a stuck timer. */}
              {active && <SessionClock startMs={startedMs} />}
              {active && recordingActive && (
                <span className="gx-session__rec-status">
                  <Badge variant="danger" dot pulse data-testid="recording-indicator">
                    {t("session.recordingBadge")}
                  </Badge>
                  <RecordingClock startMs={recordingStartedMs} />
                </span>
              )}
              {active && data?.activeScene?.name && (
                <span
                  className="gx-session__scene-pill"
                  data-testid="active-scene-pill"
                  title={t("scenes.activeSceneLabel", { name: data.activeScene.name })}
                >
                  <Drama size={13} aria-hidden="true" />
                  <span className="gx-session__scene-pill-name">{data.activeScene.name}</span>
                </span>
              )}
              {active && estimatedSpendUsd > 0 && (
                <span className="gx-session__spend" data-testid="spend-inline">
                  {t("session.spendInline", { usd: formatUsd(estimatedSpendUsd, lang) })}
                </span>
              )}
            </div>

            <div className="gx-session__actions">
              {active ? (
                <>
                  {recordingActive ? (
                    <Button
                      key="record-stop"
                      variant="danger"
                      iconStart={<Square size={14} />}
                      onClick={() => stopRecording.mutate({})}
                      loading={stopRecording.isPending}
                      data-testid="record-stop-button"
                    >
                      {stopRecording.isPending ? t("session.recordingStopping") : t("session.recordStop")}
                    </Button>
                  ) : (
                    <Button
                      key="record-start"
                      variant="secondary"
                      iconStart={<Circle size={13} className="gx-session__rec-dot" />}
                      onClick={() => startRecording.mutate({})}
                      loading={startRecording.isPending}
                      data-testid="record-start-button"
                    >
                      {startRecording.isPending ? t("session.recordingStarting") : t("session.recordStart")}
                    </Button>
                  )}
                  <Button
                    key="clip-highlight"
                    variant="secondary"
                    iconStart={<Scissors size={15} />}
                    onClick={() => clipHighlight.mutate({ seconds: 45 })}
                    loading={clipHighlight.isPending}
                    data-testid="clip-highlight-button"
                  >
                    {t("session.clipButton")}
                  </Button>
                  <Button
                    key="stop-session"
                    ref={primaryRef}
                    variant="danger"
                    iconStart={<Square size={15} />}
                    onClick={requestStop}
                    loading={stop.isPending}
                    data-guide-target="session.stop"
                  >
                    {stop.isPending ? t("session.stopping") : t("session.stopSession")}
                  </Button>
                </>
              ) : (
                <>
                  {channels.length > 0 && (
                    <div
                      className="gx-session__channel"
                      data-testid="channel-picker"
                      data-guide-target="session.channel-select"
                      ref={channelPicker}
                    >
                      <Select
                        aria-label={t("session.voiceChannel")}
                        placeholder={t("session.voiceChannelPlaceholder")}
                        options={channels.map((c) => ({ value: c.id, label: c.name }))}
                        value={selectedChannelId || undefined}
                        onValueChange={setPickedChannelId}
                      />
                      {selectedChannelId !== "" && selectedChannelId !== defaultChannelId && (
                        <Button
                          variant="ghost"
                          size="sm"
                          onClick={() => saveDefaultChannel.mutate({ voiceChannelId: selectedChannelId })}
                          loading={saveDefaultChannel.isPending}
                          data-testid="set-default-channel"
                        >
                          {t("session.setAsDefault")}
                        </Button>
                      )}
                    </div>
                  )}
                  <Button
                    key="start-session"
                    ref={primaryRef}
                    variant="primary"
                    iconStart={<Play size={15} />}
                    onClick={() => start.mutate({ voiceChannelId: selectedChannelId })}
                    loading={start.isPending}
                    data-guide-target="session.start"
                    // Held while the session read or the channel list is still
                    // loading (a click then would send no channel), while a
                    // loaded list waits for a pick, and while Discord is not
                    // set up at all — the pre-flight row below says which, and
                    // where to fix it.
                    disabled={
                      sessionPending || channelsLoading || channelPickNeeded || discord.tone === "block"
                    }
                  >
                    {start.isPending ? t("session.starting") : t("session.startSession")}
                  </Button>
                </>
              )}
            </div>
          </div>

          {!active && !sessionPending && (
            <Preflight
              discord={discord}
              roster={roster}
              rosterState={rosterQ.isPending ? "pending" : rosterQ.isError && !rosterQ.data ? "error" : "ready"}
              tapeArmed={campaign?.tapeArmed}
            />
          )}
        </Card>
        {/* The last child of the sticky top: outside the control card and the
            pre-flight, and so in reach for as long as the session is live. */}
        {host && (
          <ActionBar ref={setActionBar} onListOpenChange={setActionListOpen} />
        )}
        </div>

        <VoicePanel
          active={active}
          mutedIds={data?.mutedAgentIds ?? []}
          standinIds={data?.standinCharacterIds ?? []}
          offSceneIds={data?.offSceneAgentIds ?? []}
          activeSceneId={data?.activeScene?.id ?? ""}
          activeSceneName={data?.activeScene?.name ?? ""}
          speakingName={speakingAgentName(transcript.typing, renderedLive)}
        />

        <div className="gx-session__main">
          {failed && (
            <div data-testid="connection-failed">
              <Alert
                tone="danger"
                title={t("session.connectionFailed")}
                action={
                  reasonNeedsSetup(failureReason) && (
                    <Button variant="secondary" size="sm" onClick={() => nav.goScreen("configuration")}>
                      {t("session.preflightOpenSetup")}
                    </Button>
                  )
                }
              >
                {/* A known cause is a sentence with the next step; an unknown
                    one is the server's own words, verbatim (i18n rule 3). */}
                {failureReason ? failureText(failureReason, t) : t("session.connectionFailedNoReason")}
              </Alert>
            </div>
          )}

          {(spendCapState === "soft" || spendCapState === "hard") && (
            <div data-testid="spend-cap">
              <Alert tone="warning">
                {spendCapState === "hard" ? t("session.spendCapHard") : t("session.spendCapSoft")}{" "}
                {t("session.spendEstimate", { usd: formatUsd(estimatedSpendUsd, lang) })}
              </Alert>
            </div>
          )}

          {active && session && activeCampaignId && (
            <UnlinkedVoiceNotice
              sessionId={session.id}
              campaignId={activeCampaignId}
              connected={connected}
              onLink={(person) => {
                setBindPrefill(person);
                setBindOpen(true);
              }}
            />
          )}

          {/* In-flight bind affordance (#279): while a session is live the GM
              can link a player to a Character without leaving or restarting it. */}
          {active && (
            <SessionBindAffordance
              open={bindOpen}
              prefill={bindPrefill}
              onOpenChange={(open) => {
                setBindOpen(open);
                if (!open) setBindPrefill(null);
              }}
            />
          )}

          {renderedInLastBanner && (
            <div className="gx-session__last">
              <div className="gx-session__last-text">
                <span>{lastSummary(session, t, lang)}</span>
                {session.endReason !== "" && (
                  <span className="gx-session__last-reason" role="status" data-testid="end-reason">
                    <TriangleAlert size={14} aria-hidden="true" />
                    {failureText(session.endReason, t)}
                  </span>
                )}
              </div>
              {(forgetMemoryControl || recapButton) && (
                <div className="gx-session__last-actions">
                  {forgetMemoryControl}
                  {recapButton}
                </div>
              )}
            </div>
          )}

          {viewingPast && (
            <div data-testid="viewing-past">
              <Alert
                tone="info"
                role="status"
                action={
                  <>
                    {forgetMemoryControl}
                    {recapButton}
                    <Button
                      variant="secondary"
                      size="sm"
                      iconStart={active ? <Mic size={14} /> : <ArrowLeft size={14} />}
                      onClick={() => {
                        focusPaneOnReturn.current = true;
                        viewSession(null);
                      }}
                    >
                      {active ? t("session.backToLive") : t("session.backToLatest")}
                    </Button>
                  </>
                }
              >
                {viewedStartedMs != null
                  ? t("session.viewingPast", {
                      date: formatDay(new Date(viewedStartedMs), lang),
                      time: formatTime(new Date(viewedStartedMs), lang),
                    })
                  : t("session.viewingPastUnknown")}
              </Alert>
            </div>
          )}

          {renderedSessionId && (
            <RecapCard
              recap={recap}
              pending={recapPending}
              sessionStartedMs={renderedStartedMs}
              onRegenerate={() => generateRecap(renderedSessionId)}
              // The Recap Table Action's two deliveries, where there is a host.
              onSpeak={host ? () => deliverRecap("aloud") : undefined}
              speakDisabledReason={speakBlocked}
              speakPending={recapDelivering("aloud")}
              onPost={host ? () => deliverRecap("post") : undefined}
              postPending={recapDelivering("post")}
            />
          )}

          <div className="gx-session__tabs">
            <SegmentedControl<Tab>
              label={t("session.tabsLabel")}
              value={tab}
              onChange={(next) => {
                showTab(next);
                if (nav.search.tab) setSearch({ tab: undefined }, { replace: true });
              }}
              options={[
                { value: "transcript", label: t("session.tabTranscript") },
                {
                  value: "highlights",
                  label: t("session.tabHighlights"),
                  count: highlightsQ.data ? highlights.length : undefined,
                },
                {
                  value: "recordings",
                  label: t("session.tabRecordings"),
                  count: recordingsCount,
                },
                { value: "board", label: t("session.tabBoard") },
              ]}
            />
          </div>

          {/* No accessible name on the section: the scrolling pane inside is the
              "Live transcript" region, and two nested regions of one name read twice. */}
          <section className="gx-session__panel" hidden={tab !== "transcript"}>
            <div className="gx-session__panel-head">
              <h2 className="gx-session__panel-title">{paneLabel}</h2>
              {(exportable || (!renderedInLastBanner && !viewingPast && forgetMemoryControl)) && (
                <div className="gx-session__export">
                  {!renderedInLastBanner && !viewingPast && forgetMemoryControl}
                  {exportable && (
                    <>
                      <Button
                        variant="ghost"
                        size="sm"
                        iconStart={<Copy size={14} />}
                        onClick={() =>
                          void copyText(exportMarkdown(), t("session.transcriptCopied"), t("session.copyFailed"))
                        }
                      >
                        {t("session.copy")}
                      </Button>
                      <Button
                        variant="ghost"
                        size="sm"
                        iconStart={<Download size={14} />}
                        onClick={() =>
                          downloadBlob(
                            new Blob([exportMarkdown()], { type: "text/markdown;charset=utf-8" }),
                            transcriptFilename(
                              campaignName,
                              renderedStartedMs != null ? new Date(renderedStartedMs) : null,
                            ),
                          )
                        }
                        data-testid="transcript-download"
                      >
                        {t("session.downloadMarkdown")}
                      </Button>
                    </>
                  )}
                </div>
              )}
            </div>
            <TranscriptSearch
              sessions={pastSessions}
              currentSessionId={renderedSessionId}
              onOpen={openHit}
              query={searchText}
              onQueryChange={setSearchText}
              inputRef={searchInput}
            />
            {snapshotFailed ? (
              <div data-testid="snapshot-error">
                <ErrorState
                  title={t("session.transcriptLoadFailedTitle")}
                  description={
                    viewingPast
                      ? t("session.transcriptLoadFailedPastInline")
                      : t("session.transcriptLoadFailedCurrent")
                  }
                  onRetry={transcript.retrySnapshot}
                />
              </div>
            ) : sessionPending || transcript.snapshotLoading ? (
              <Card className="gx-session__pane-loading">
                <Skeleton lines={5} />
              </Card>
            ) : (
              <TranscriptPane
                // One pane per session: a switch starts at that session's own
                // position (a live one at its tail and following, a past one at
                // its top), not at the scroll offset the previous one left.
                key={renderedSessionId ?? ""}
                lines={transcript.lines}
                typing={transcript.typing}
                live={renderedLive}
                visible={tab === "transcript"}
                roster={roster}
                highlightedLineId={highlightedLineId}
                label={paneLabel}
                empty={
                  <EmptyState
                    size="inline"
                    icon={<Mic size={16} />}
                    title={
                      renderedLive
                        ? t("session.listening")
                        : viewingPast || renderedSessionId
                          ? t("session.noTranscriptLines")
                          : t("session.startToCapture")
                    }
                  />
                }
              />
            )}
          </section>

          {visited.has("highlights") && (
            <section
              className="gx-session__panel gx-session__highlights"
              hidden={tab !== "highlights"}
              data-guide-target="session.highlights"
              aria-label={t("session.highlightsTitle")}
            >
              <h2 className="gx-session__panel-title">{t("session.highlightsTitle")}</h2>
              {renderedSessionId ? (
                <HighlightsStrip
                  sessionId={renderedSessionId}
                  live={renderedLive}
                  sessionEndedMs={tsMs(renderedSession?.endedAt)}
                  tapeArmed={campaign?.tapeArmed}
                  onOpenSettings={() => nav.goCampaignView("settings")}
                  focusHighlightId={
                    focusHighlight && focusHighlight.sessionId === renderedSessionId
                      ? focusHighlight.highlightId
                      : null
                  }
                  onFocusHandled={() => setFocusHighlight(null)}
                  renderActions={(h) =>
                    h.status === "promoted" ? <ShareHighlightDialog highlight={h} sessionLive={active} /> : null
                  }
                />
              ) : (
                // No session has run yet, so there is nothing to list — but the
                // tab still says what would fill it.
                <EmptyState
                  size="inline"
                  title={
                    campaign?.tapeArmed === false
                      ? t("session.highlightsOffTitle")
                      : t("session.highlightsNoneTitle")
                  }
                  description={
                    campaign?.tapeArmed === false
                      ? t("session.highlightsOffDesc")
                      : t("session.highlightsNoSessionDesc")
                  }
                  action={
                    campaign?.tapeArmed === false && (
                      <Button variant="secondary" size="sm" onClick={() => nav.goCampaignView("settings")}>
                        {t("session.openCampaignSettings")}
                      </Button>
                    )
                  }
                />
              )}
            </section>
          )}

          {/* Voice Session Audio Recordings (ADR-0081, GM-only). */}
          {visited.has("recordings") && (
            <section
              className="gx-session__panel gx-session__recordings"
              hidden={tab !== "recordings"}
              aria-label={t("session.recordingsTitle")}
            >
              <h2 className="gx-session__panel-title">{t("session.recordingsTitle")}</h2>
              <RecordingsPanel />
            </section>
          )}

          {/* Session prep board (#543): the GM's own running order for tonight.
              It belongs HERE, not only in the wiki, because at the table the
              board IS the session — and it is read-only here for the same
              reason: a reference, not an editor to fall into mid-scene. */}
          {visited.has("board") && (
            <section className="gx-session__panel" hidden={tab !== "board"} aria-label={t("session.boardTitle")}>
              <h2 className="gx-session__panel-title">{t("session.boardTitle")}</h2>
              <SessionBoard campaignId={activeCampaignId ?? ""} />
            </section>
          )}
        </div>
      </div>

      <ConfirmDialog
        open={confirmForgetSessionId !== null}
        onOpenChange={(open) => {
          if (!open) setConfirmForgetSessionId(null);
        }}
        title={t("session.forgetConfirmTitle")}
        description={t("session.forgetConfirmDesc")}
        confirmLabel={t("session.forgetConfirmAction")}
        confirmDisabled={forgetSessionMemory.isPending}
        onConfirm={() => {
          const id = confirmForgetSessionId;
          setConfirmForgetSessionId(null);
          if (id) forgetSessionMemory.mutate({ sessionId: id });
        }}
      />

      <ConfirmDialog
        open={confirmingStop}
        onOpenChange={setConfirmingStop}
        title={t("session.stopConfirmTitle")}
        description={t("session.stopConfirmDesc", {
          duration: formatDuration(startedMs != null ? Date.now() - startedMs : 0, t),
        })}
        confirmLabel={t("session.stopSession")}
        cancelLabel={t("session.stopConfirmKeep")}
        onConfirm={() => {
          setConfirmingStop(false);
          stop.mutate({});
        }}
      />
    </Page>
  );
}

import { useEffect, useRef } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";

import { toast } from "sonner";

import { SessionService } from "@gen/glyphoxa/management/v1/management_pb";
import { useI18n } from "@/i18n";
import { invalidateMethodQueries } from "@/lib/queryClient";
import { useMuteCache, type RecordingFrame, type SceneFrame } from "./muteCache";

// useSessionEvents is the SSE transcript client (#73, ADR-0014 Hop-B). When a
// voice session is live it seeds a TanStack query from the JSON snapshot
// (GET /api/v1/sessions/:id) then keeps it fresh by amending the SAME cache
// entry from an EventSource (ADR-0018: no parallel React state tree). The
// EventSource closes on unmount / when the session ends.

// "standin" is a line an AI Stand-in spoke for an absent player's Character
// (ADR-0066): `who` is the Character's bare name, the kind and pill mark it.
export type LineKind = "gm" | "player" | "npc" | "butler" | "standin";

// TranscriptLine mirrors the relay's Line JSON. id is stable so a turn's
// coalescing NPC reply upserts in place; ts is RFC3339.
export interface TranscriptLine {
  id: string;
  who: string;
  tag?: string;
  kind: LineKind;
  ts: string;
  text: string;
}

// TypingState is the relay's derived "is speaking" / "listening" indicator.
// `state` and `who` are its structured form (#695): what the indicator means and,
// while an Agent speaks, which one — the screen renders its own localized
// sentence from them. `label` is the relay's English sentence, kept as the
// fallback for a relay that sends no state.
export interface TypingState {
  active: boolean;
  label: string;
  state?: "listening" | "speaking" | (string & {});
  who?: string;
}

// ConnectionState is the Voice Session's Discord gateway connection lifecycle as
// the Session screen renders it (#123): connecting → connected on a normal start,
// or failed with a readable reason on a fatal rejection.
export type ConnectionState = "connecting" | "connected" | "failed";

// Transcript is the cached view the screen renders: the lines plus status/typing
// and the live gateway connection state (#123).
export interface Transcript {
  lines: TranscriptLine[];
  status: "live" | "idle";
  typing: TypingState;
  // connection is the latest gateway connection state, undefined before the first
  // transition; connectionDetail is the readable reason on a failed connection.
  connection?: ConnectionState;
  connectionDetail?: string;
}

const EMPTY: Transcript = { lines: [], status: "idle", typing: { active: false, label: "" } };

// transcriptKey is the cache key for one session's live transcript.
function transcriptKey(id: string) {
  return ["sessionTranscript", id] as const;
}

// upsertLine replaces a line with the same id (the turn's coalescing reply) or
// appends a new one, preserving arrival order.
function upsertLine(prev: Transcript | undefined, line: TranscriptLine): Transcript {
  const base = prev ?? EMPTY;
  const lines = base.lines.slice();
  const i = lines.findIndex((l) => l.id === line.id);
  if (i >= 0) lines[i] = line;
  else lines.push(line);
  return { ...base, lines };
}

// SessionTranscript is the cached Transcript plus a transport signal the screen
// needs but the cache must not carry: snapshotFailed is true when the DB-backed
// snapshot fetch failed with nothing cached, so the screen — a picked past session
// AND the current/live one — can surface an error instead of masquerading as the
// empty "start a session" / "Listening…" state (#270). snapshotLoading is the
// read still being in flight — a skeleton, not "no lines" — and retrySnapshot
// re-runs a failed one.
type SessionTranscript = Transcript & {
  snapshotFailed: boolean;
  snapshotLoading: boolean;
  retrySnapshot: () => void;
};

// The highest SSE id of a "standin" frame this tab has acted on, per session.
// A replayed line or mute lands on the same state again, but a replayed
// stand-down would raise its toast again — minutes later, about a Stand-in
// that may be live once more.
//
// The relay keeps most of that away by itself: a fresh attach (a page load, a
// reload — no Last-Event-ID) gets its ring replayed WITHOUT the "standin"
// frames. What is left is the reconnect of such a stream. It resumes from the
// last id it saw, and that can lie below a stand-in frame the relay held back
// as history — the newest frame in the ring, or one behind a connection that
// dropped mid-replay — which the relay now sends as missed. After a reload
// this tab has already said it once. A frame at or below the cursor is such a
// replay and is skipped whole; the live set comes from GetSession either way.
// Kept in sessionStorage so a reload keeps it, with the map covering a browser
// that refuses storage.
const standInSeq = new Map<string, number>();
const standInSeqKey = (sessionId: string) => `gx-standin-seq:${sessionId}`;

function standInCursor(sessionId: string): number {
  const held = standInSeq.get(sessionId);
  if (held !== undefined) return held;
  try {
    const stored = Number(sessionStorage.getItem(standInSeqKey(sessionId)));
    return Number.isFinite(stored) ? stored : 0;
  } catch {
    return 0;
  }
}

function advanceStandInCursor(sessionId: string, seq: number) {
  standInSeq.set(sessionId, seq);
  try {
    sessionStorage.setItem(standInSeqKey(sessionId), String(seq));
  } catch {
    // Storage is unavailable: the map still covers this page's life.
  }
}

// Patch is one stream frame's edit to the cached Transcript.
type Patch = (prev: Transcript | undefined) => Transcript;

// The live tail's re-creation backoff once the browser has given up on the
// EventSource: 1s, 2s, 4s … capped at 30s, reset by a successful open.
const RECONNECT_BASE_MS = 1_000;
const RECONNECT_MAX_MS = 30_000;
// EventSource.CLOSED, spelled out: the constant is read off the instance's
// readyState, and test doubles do not all carry the static.
const SOURCE_CLOSED = 2;

export function useSessionEvents(
  sessionId: string | undefined,
  active: boolean,
  viewingPast = false,
): SessionTranscript {
  const queryClient = useQueryClient();
  // The SSE "mute" frame patches the SHARED getSession cache (not the transcript
  // cache), so the Voice panel reflects a mute from EITHER surface without a
  // reload (#211, AC5). patchOne is referentially stable, so it is a safe effect dep.
  const { patchOne, patchSpendCap, patchStandIn, patchScene, patchRecording } = useMuteCache();
  // The standin frame raises a toast; a ref keeps the stream from being torn
  // down and reopened when the display language changes.
  const { t } = useI18n();
  const tRef = useRef(t);
  tRef.current = t;
  // Sessions whose live stream this hook has already opened at least once — the
  // reopen-after-browse resync (#270) keys off it. A ref so it survives re-renders
  // and effect re-runs without itself triggering one.
  const streamedBefore = useRef<Set<string>>(new Set());
  // One recording per snapshot read currently in flight (see the queryFn): the
  // stream handlers append every cache patch they apply to each of them.
  const inflight = useRef<Set<Patch[]>>(new Set());
  // Fetch the snapshot for ANY session that exists — live OR ended. A reload of
  // an ended session replays its persisted history from the DB-backed snapshot
  // (#74); the live stream below only opens while the session is active.
  const haveSession = !!sessionId;

  // Snapshot seed: the initial state the live stream then tails (live), or the
  // persisted history (ended). staleTime is Infinity because the EventSource —
  // not refetching — keeps a live session current, and an ended one is immutable.
  const { data, isError, refetch } = useQuery<Transcript>({
    queryKey: transcriptKey(sessionId ?? ""),
    enabled: haveSession,
    staleTime: Infinity,
    refetchOnWindowFocus: false,
    // Retry policy splits by view (#270): for a PAST session, retry:false surfaces
    // a failed snapshot at once (the screen shows an error) instead of masking it
    // behind backoff. For the CURRENT/live session, KEEP retries so a transient 500
    // is absorbed — else isSuccess never flips, the SSE tail never opens, and the
    // live screen is stuck on "Listening…" forever (staleTime Infinity, no refocus
    // refetch); a failure that outlasts the budget surfaces the same snapshot
    // error. A reopen resync or manual re-pick re-fetches either way.
    retry: viewingPast ? false : 2,
    queryFn: async () => {
      // Every stream frame applied while this read is in flight is recorded
      // and replayed over the result: the snapshot was captured server-side
      // BEFORE those frames, and react-query replaces the cache entry with
      // whatever this returns — so without the replay a resync silently drops
      // the newest lines (and rolls a coalescing reply back to a shorter text).
      const during: Patch[] = [];
      inflight.current.add(during);
      try {
        const res = await fetch(`/api/v1/sessions/${sessionId}`, { credentials: "same-origin" });
        if (!res.ok) throw new Error(`session snapshot failed: ${res.status}`);
        // Normalize lines defensively: a zero-line snapshot must never surface as
        // null or the screen's .length reads crash (#248) — the server contract is
        // "lines":[], but the screen should survive an older/other server too.
        const t = (await res.json()) as Transcript;
        return during.reduce<Transcript>((acc, patch) => patch(acc), { ...t, lines: t.lines ?? [] });
      } finally {
        inflight.current.delete(during);
      }
    },
  });

  const hasSnapshot = data !== undefined;
  useEffect(() => {
    // The live tail is only meaningful while the session is active; an ended
    // session has no stream, just the persisted snapshot above.
    // Gate the stream on snapshot success (FIX 4): if the snapshot resolved AFTER
    // an SSE line write it would clobber the cache and drop that line. Opening
    // only once the snapshot has landed makes that ordering impossible; the
    // first-connect ring replay (idempotent upsert) re-covers the small window
    // between the snapshot capture and the stream opening.
    // The gate is "a snapshot has landed", not the query's success status: a
    // FAILED resync refetch flips the status to error while the lines stay
    // cached, and tearing the tail down on that would freeze a live transcript.
    if (!active || !sessionId || !hasSnapshot) return;
    const key = transcriptKey(sessionId);

    // Reopen-after-browse resync (#270): browsing a past session closes this
    // stream; returning re-runs the effect with a fresh everConnected=false, so the
    // reconnect-invalidate below never fires for the first open. If we have streamed
    // THIS session before (in this hook's life), the browse may have skipped more
    // than the ring's 500-frame replay can recover, so re-fetch the authoritative
    // snapshot on reopen. upsert-by-id makes the refetch + replay overlap idempotent.
    if (streamedBefore.current.has(sessionId)) {
      void queryClient.invalidateQueries({ queryKey: key });
    }
    streamedBefore.current.add(sessionId);

    // Every transcript frame goes through apply: it patches the cache AND is
    // recorded for any snapshot read in flight, which replays it over its
    // (older) result instead of overwriting it.
    const apply = (patch: Patch) => {
      queryClient.setQueryData<Transcript>(key, patch);
      for (const recording of inflight.current) recording.push(patch);
    };

    let es: EventSource | undefined;
    let retryTimer: ReturnType<typeof setTimeout> | undefined;
    let retryDelay = RECONNECT_BASE_MS;
    let disposed = false;
    // Re-sync the authoritative snapshot on a RECONNECT (any "open" after the
    // first, FIX 3): the Last-Event-ID ring replay covers bounded lag, this
    // covers an unbounded gap. upsert-by-id makes the refetch + replay overlap
    // idempotent. The flag spans re-created sources too.
    let everConnected = false;
    // The highest SSE id any source of this effect has delivered. The browser
    // resumes a dropped connection from it by itself (Last-Event-ID), but a
    // source we re-create starts without one — and the relay takes an attach
    // with no cursor for a page that was never open: it replays its whole ring
    // and holds the "standin" frames back as history. So a replacement names
    // the cursor in the URL (the relay reads ?last_event_id= when the header is
    // absent) and gets what it missed, stand-in announcements included.
    let lastSeenId = 0;
    const seen = (e: Event) => {
      const id = Number((e as MessageEvent).lastEventId);
      if (Number.isFinite(id) && id > lastSeenId) lastSeenId = id;
    };

    const connect = () => {
      const url = `/api/v1/sessions/${sessionId}/events`;
      const source = new EventSource(lastSeenId > 0 ? `${url}?last_event_id=${lastSeenId}` : url);
      es = source;

      source.addEventListener("open", () => {
        retryDelay = RECONNECT_BASE_MS;
        if (everConnected) void queryClient.invalidateQueries({ queryKey: key });
        everConnected = true;
      });

      // A dropped connection is the browser's to retry (readyState goes back to
      // CONNECTING and it reconnects by itself). But a reconnect the server
      // answers with anything other than a 200 event stream — a 502/503 while
      // the web tier restarts, a 401 after the cookie lapsed — makes the browser
      // give up for good: readyState CLOSED, no further events, and the
      // transcript would sit frozen on a session that is still live. Re-create
      // the source ourselves, backing off so a down server is not hammered.
      source.addEventListener("error", () => {
        if (disposed || source.readyState !== SOURCE_CLOSED) return;
        source.close();
        retryTimer = setTimeout(connect, retryDelay);
        retryDelay = Math.min(retryDelay * 2, RECONNECT_MAX_MS);
      });

      source.addEventListener("line", (e) => {
        seen(e);
        const line = JSON.parse((e as MessageEvent).data) as TranscriptLine;
        apply((prev) => upsertLine(prev, line));
      });
      source.addEventListener("status", (e) => {
        seen(e);
        const s = JSON.parse((e as MessageEvent).data) as { status: "live" | "idle"; typing: TypingState };
        apply((prev) => ({ ...(prev ?? EMPTY), status: s.status, typing: s.typing }));
      });
      source.addEventListener("mute", (e) => {
        seen(e);
        const m = JSON.parse((e as MessageEvent).data) as { agent_id: string; muted: boolean };
        patchOne(m.agent_id, m.muted);
      });
      source.addEventListener("standin", (e) => {
        seen(e);
        // A Stand-in went live or stepped back (ADR-0066): flip it on the
        // shared getSession cache, like a mute. One that left for a reason the
        // GM did not cause is said aloud — the player spoke, or the consent,
        // the binding or the Character itself is gone.
        //
        // A frame this tab has already acted on is not news when a reconnect
        // replays it (see standInCursor). Should the relay ever restart
        // mid-session and count from 1 again, a live frame is skipped here too
        // — then the session poll moves the row and the Voice panel says the
        // stand-in stepped back.
        const seq = Number((e as MessageEvent).lastEventId);
        if (Number.isFinite(seq) && seq > 0) {
          if (seq <= standInCursor(sessionId)) return;
          advanceStandInCursor(sessionId, seq);
        }
        const s = JSON.parse((e as MessageEvent).data) as {
          character_id: string;
          name: string;
          active: boolean;
          reason?: string;
        };
        patchStandIn(s.character_id, s.active);
        if (s.active) return;
        if (s.reason === "player_spoke") toast(tRef.current("session.standinPlayerSpoke", { name: s.name }));
        else if (s.reason === "withdrawn") toast(tRef.current("session.standinWithdrawn", { name: s.name }));
      });
      source.addEventListener("scene", (e) => {
        seen(e);
        // The GM switched the Scene (ADR-0072) — here, in another tab, or with
        // `/scene` in Discord: the switcher and the off-scene rows follow on
        // the shared getSession cache, like a mute. A replay lands on the same
        // state again.
        patchScene(JSON.parse((e as MessageEvent).data) as SceneFrame);
      });
      source.addEventListener("recording", (e) => {
        seen(e);
        // A Voice Session Recording started or stopped (ADR-0081): patch
        // activeRecording on the shared getSession cache and refresh the
        // recordings list on both start and stop transitions.
        const r = JSON.parse((e as MessageEvent).data) as RecordingFrame;
        patchRecording(r);
        void invalidateMethodQueries(queryClient, SessionService.method.listRecordings);
      });
      source.addEventListener("spendcap", (e) => {
        seen(e);
        // The session's estimated spend crossed a cap (#130): flip the spend-cap
        // state on the shared getSession cache so the Session screen shows the
        // spend-cap-reached badge immediately; the interval refetch fills in the
        // estimated spend the frame does not carry.
        const s = JSON.parse((e as MessageEvent).data) as { level: string };
        patchSpendCap(s.level);
      });
      source.addEventListener("connection", (e) => {
        seen(e);
        // The gateway connection state moved (#123): reflect connecting → connected
        // live, or failed with its readable reason — no page reload.
        const c = JSON.parse((e as MessageEvent).data) as { state: ConnectionState; detail?: string };
        apply((prev) => ({
          ...(prev ?? EMPTY),
          connection: c.state,
          connectionDetail: c.detail ?? "",
        }));
      });
    };
    connect();

    return () => {
      disposed = true;
      clearTimeout(retryTimer);
      es?.close();
    };
  }, [active, sessionId, hasSnapshot, queryClient, patchOne, patchSpendCap, patchStandIn, patchScene, patchRecording]);

  // snapshotFailed only counts for a session that exists — a null id is the
  // never-run state, not a failure — and only when the snapshot NEVER landed (no
  // cached data): a failed resync refetch keeps rendering the retained lines
  // instead of swapping a visible transcript for an error card.
  return {
    ...(data ?? EMPTY),
    snapshotFailed: haveSession && isError && !data,
    // A retry of a failed read with nothing cached goes back to "pending", so
    // this covers both the first load and a retry in flight.
    snapshotLoading: haveSession && !data && !isError,
    retrySnapshot: () => void refetch(),
  };
}

// formatClockShort renders an RFC3339 instant as zero-padded HH:MM — the stamp
// that heads a speaker's run in the transcript — or "" when unparseable.
export function formatClockShort(iso: string): string {
  return formatClock(iso).slice(0, 5);
}

// formatClock renders an RFC3339 instant as zero-padded HH:MM:SS (the design's
// per-line timestamp), or "" when unparseable.
export function formatClock(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return [d.getHours(), d.getMinutes(), d.getSeconds()]
    .map((n) => String(n).padStart(2, "0"))
    .join(":");
}

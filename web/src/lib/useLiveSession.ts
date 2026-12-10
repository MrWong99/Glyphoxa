import { useEffect, useState } from "react";
import { useQuery } from "@connectrpc/connect-query";
import { timestampMs } from "@bufbuild/protobuf/wkt";

import {
  SessionService,
  type ActiveScene,
  type PartyMarker,
  type VoiceSession,
} from "@gen/glyphoxa/management/v1/management_pb";
import { useCan } from "@/app/capabilities";

// useLiveSession is the app-wide "is a Voice Session live right now" signal.
// The shell mounts it on every screen, so the sidebar's Session item and the
// topbar pill can say Live from the wiki or Setup, not only from the Session
// screen itself.
//
// It observes the SAME cache entry the Session screen reads (getSession with an
// empty request), which matters twice over:
//
//   - one answer: the Session screen's own poll, its SSE patches (mute, spend
//     cap) and this hook all read and write one entry, so the sidebar can never
//     disagree with the screen;
//   - watchVoiceSessionEnd (lib/campaignCache) watches that entry for the
//     active true→false edge to re-run the Active-Campaign sweep. Before this
//     hook the entry was only polled while the Session screen was open, so a
//     campaign switch deferred by a live session never "came due" on any other
//     screen. Polling here makes the promise hold everywhere.
//
// Cadence: brisk while live (an ended session should drop its marker within
// seconds), slow while idle (a session started from Discord's /session start or
// another tab should still surface without a reload). React Query pauses both
// while the tab is hidden.

/** getSession poll cadence while a Voice Session is live. */
export const LIVE_SESSION_REFETCH_MS = 5_000;
/** getSession poll cadence while idle. */
export const IDLE_SESSION_REFETCH_MS = 30_000;

/** The refetchInterval policy, exported so the cadence is pinned by a test. */
export function liveSessionRefetchInterval(query: {
  state: { data?: { active?: boolean; liveCampaignId?: string } };
}): number {
  const data = query.state.data;
  return data?.active || data?.liveCampaignId ? LIVE_SESSION_REFETCH_MS : IDLE_SESSION_REFETCH_MS;
}

// Two scopes of "live" (#692). Under a Campaign Scope the server answers
// `active` for THIS tab's campaign only — the Session screen of campaign B
// must never render campaign A's controls — while `live_campaign_id` names the
// Tenant's live session wherever it runs. Cues about this campaign (the
// sidebar's Session marker, the Overview) read `live`; cues about the Tenant
// (the logout confirmation, the topbar pill, the Campaigns list) read
// `liveAnywhere` / `liveCampaignId`.
export type LiveSession = {
  /** True exactly while a Voice Session runs in this tab's Campaign Scope. */
  live: boolean;
  /** The campaign of the Tenant's live Voice Session; "" when none is live. */
  liveCampaignId: string;
  /** True while a Voice Session runs in any campaign of the Tenant. */
  liveAnywhere: boolean;
  /** The running session while `live`; undefined otherwise. */
  session: VoiceSession | undefined;
  /** When the live session started, in epoch milliseconds; null unless `live`. */
  startedMs: number | null;
  /**
   * Where the party is in the live session (ADR-0060); undefined unless `live`
   * and a Party Marker is placed.
   */
  partyMarker: PartyMarker | undefined;
  /** The Agents muted in the live session; empty unless `live`. */
  mutedAgentIds: readonly string[];
  /** The Characters an AI Stand-in speaks for in the live session (ADR-0066); empty unless `live`. */
  standinCharacterIds: readonly string[];
  /** The Scene the live session is switched to (ADR-0072); undefined unless `live` with a Scene. */
  activeScene: ActiveScene | undefined;
  /** The Character NPCs the active Scene leaves out; empty unless `live` with a Scene. */
  offSceneAgentIds: readonly string[];
};

const NO_IDS: readonly string[] = [];

export function useLiveSession(): LiveSession {
  // The live Voice Session is the GM's to see and run: no Guest Right covers
  // it (ADR-0065), so a Campaign Guest's shell does not poll for it and always
  // reads "not live".
  const { manage } = useCan();
  const { data } = useQuery(
    SessionService.method.getSession,
    {},
    { refetchInterval: liveSessionRefetchInterval, enabled: manage },
  );
  // Rendered from retained data: a failed background refetch keeps the last
  // known answer instead of flickering the marker off.
  const live = data?.active ?? false;
  const liveCampaignId = data?.liveCampaignId ?? "";
  const session = live ? data?.session : undefined;
  const startedMs = session?.startedAt ? Number(timestampMs(session.startedAt)) : null;
  const partyMarker = live ? data?.partyMarker : undefined;
  return {
    live,
    liveCampaignId,
    liveAnywhere: live || liveCampaignId !== "",
    session,
    startedMs,
    partyMarker,
    mutedAgentIds: (live && data?.mutedAgentIds) || NO_IDS,
    standinCharacterIds: (live && data?.standinCharacterIds) || NO_IDS,
    activeScene: live ? data?.activeScene : undefined,
    offSceneAgentIds: (live && data?.offSceneAgentIds) || NO_IDS,
  };
}

// useElapsedSeconds ticks once a second from a start instant (epoch ms) and
// rests at 0 while there is none. Call it in the SMALLEST component that shows
// the clock — it re-renders its caller every second.
export function useElapsedSeconds(startMs: number | null): number {
  const [elapsed, setElapsed] = useState(() => secondsSince(startMs));
  useEffect(() => {
    if (startMs == null) {
      setElapsed(0);
      return;
    }
    const tick = () => setElapsed(secondsSince(startMs));
    tick();
    const id = setInterval(tick, 1000);
    return () => clearInterval(id);
  }, [startMs]);
  return elapsed;
}

function secondsSince(startMs: number | null): number {
  return startMs == null ? 0 : Math.max(0, Math.floor((Date.now() - startMs) / 1000));
}

// formatElapsed renders a second count as zero-padded HH:MM:SS — the format the
// Session screen's own clock uses. Restated here rather than imported from the
// Session screen: that would pull the Session chunk into the entry bundle the
// shell lives in.
export function formatElapsed(totalSeconds: number): string {
  const s = Math.max(0, Math.floor(totalSeconds));
  return [Math.floor(s / 3600), Math.floor((s % 3600) / 60), s % 60]
    .map((n) => String(n).padStart(2, "0"))
    .join(":");
}

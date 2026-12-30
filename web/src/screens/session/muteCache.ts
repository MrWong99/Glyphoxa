import { useCallback, useMemo } from "react";
import { createConnectQueryKey, useTransport } from "@connectrpc/connect-query";
import { useQueryClient, type QueryClient } from "@tanstack/react-query";

import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";

import { ActiveRecordingSchema, ActiveSceneSchema, SessionService } from "@gen/glyphoxa/management/v1/management_pb";
import type { ActiveRecording, ActiveScene, GetSessionResponse, PartyMarker } from "@gen/glyphoxa/management/v1/management_pb";

/** The live session's `scene` SSE frame (ADR-0072): scene_id "" = the Scene ended. */
export type SceneFrame = {
  scene_id: string;
  name: string;
  agent_ids: string[];
  off_scene_agent_ids: string[];
  has_backdrop?: boolean;
  backdrop_rev?: string;
};

/** The live session's `recording` SSE frame (ADR-0081): active false = recording stopped. */
export type RecordingFrame = {
  recording_id: string;
  active: boolean;
  started_at?: string;
};

// The Stand-ins whose leaving the live set is already accounted for: the GM
// switched it off here, or an SSE frame said why. The Voice panel tells the GM
// about every OTHER Stand-in that disappears between two session reads (split
// mode has no frame), so the patchers below note what needs no such toast.
// Per QueryClient, because that is the cache the note describes.
const explainedStandIns = new WeakMap<QueryClient, Set<string>>();

function explained(queryClient: QueryClient): Set<string> {
  let set = explainedStandIns.get(queryClient);
  if (!set) explainedStandIns.set(queryClient, (set = new Set()));
  return set;
}

// useMuteCache patches the muted-Agent set on the SHARED getSession connect-query
// cache — the single source of truth the Voice control panel reads (ADR-0018: no
// parallel React state tree). Both mute surfaces converge here without a reload
// (#211, AC5): a mute mutation `replace`s the set from its authoritative response,
// and an SSE "mute" frame (a Discord/web mute reaching this browser) flips ONE
// Agent via `patchOne`. The interval getSession refetch reconciles against the
// server's true set, so a patch is only an instant-update optimisation.
export function useMuteCache() {
  const transport = useTransport();
  const queryClient = useQueryClient();

  // The EXACT key useQuery(getSession, {}) writes — transport + empty input +
  // finite cardinality — so setQueryData hits that same cache entry. Memoised on
  // the (stable) transport so the returned setters stay referentially stable and
  // never re-run the SSE effect that depends on patchOne.
  const key = useMemo(
    () =>
      createConnectQueryKey({
        schema: SessionService.method.getSession,
        transport,
        input: {},
        cardinality: "finite",
      }),
    [transport],
  );

  const replace = useCallback(
    (mutedAgentIds: string[]) =>
      queryClient.setQueryData<GetSessionResponse>(key, (prev) => (prev ? { ...prev, mutedAgentIds } : prev)),
    [queryClient, key],
  );

  const patchOne = useCallback(
    (agentId: string, muted: boolean) =>
      queryClient.setQueryData<GetSessionResponse>(key, (prev) => {
        if (!prev) return prev;
        const set = new Set(prev.mutedAgentIds);
        if (muted) set.add(agentId);
        else set.delete(agentId);
        return { ...prev, mutedAgentIds: [...set] };
      }),
    [queryClient, key],
  );

  // patchSpendCap flips the live spend-cap state on the same getSession cache from
  // an SSE "spendcap" frame (#130), so the Session screen shows the
  // spend-cap-reached state instantly. The interval getSession refetch reconciles
  // the exact state AND the estimated_spend_usd figure the frame does not carry, so
  // this is an instant-update optimisation over the authoritative reload truth.
  const patchSpendCap = useCallback(
    (level: string) =>
      queryClient.setQueryData<GetSessionResponse>(key, (prev) =>
        prev ? { ...prev, spendCapState: level } : prev,
      ),
    [queryClient, key],
  );

  // The live Stand-in set (ADR-0066) lives on the same getSession entry and
  // converges the same way: replaceStandIns takes a SetStandIn response's
  // authoritative set, patchStandIn flips ONE Character from an SSE "standin"
  // frame, and the interval refetch reconciles. `changed` is the Character the
  // GM just switched — if it left the set, that needs no explaining.
  const replaceStandIns = useCallback(
    (standinCharacterIds: string[], changed: string) => {
      const notes = explained(queryClient);
      if (standinCharacterIds.includes(changed)) notes.delete(changed);
      else notes.add(changed);
      queryClient.setQueryData<GetSessionResponse>(key, (prev) => (prev ? { ...prev, standinCharacterIds } : prev));
    },
    [queryClient, key],
  );

  const patchStandIn = useCallback(
    (characterId: string, active: boolean) => {
      const notes = explained(queryClient);
      if (active) notes.delete(characterId);
      else notes.add(characterId);
      queryClient.setQueryData<GetSessionResponse>(key, (prev) => {
        if (!prev) return prev;
        const set = new Set(prev.standinCharacterIds);
        if (active) set.add(characterId);
        else set.delete(characterId);
        return { ...prev, standinCharacterIds: [...set] };
      });
    },
    [queryClient, key],
  );

  // takeStandInExplained reports — once — whether a Stand-in that has left the
  // set was accounted for by one of the two patchers above.
  const takeStandInExplained = useCallback(
    (characterId: string) => explained(queryClient).delete(characterId),
    [queryClient],
  );

  // patchPartyMarker sets where the party is (ADR-0060) on the same getSession
  // entry, from a SetPartyMarker response: the marker as it now stands, or
  // undefined when the party was taken off the map. The interval refetch
  // reconciles a move made from Discord's /where.
  const patchPartyMarker = useCallback(
    (partyMarker: PartyMarker | undefined) =>
      queryClient.setQueryData<GetSessionResponse>(key, (prev) => (prev ? { ...prev, partyMarker } : prev)),
    [queryClient, key],
  );

  // The live Scene (ADR-0072) lives on the same getSession entry too:
  // replaceScene takes a SetScene response's authoritative state (undefined =
  // no Scene, everyone present), patchScene the relay's `scene` frame — a
  // `/scene` run in Discord — and the interval refetch reconciles.
  //
  // Where the refetch cannot know the Scene (scene_known false: a web tier
  // split from the voice worker) these two are the only word there is, and
  // watchSceneLayer (lib/sceneLayer.ts) keeps what they wrote across it.
  const replaceScene = useCallback(
    (activeScene: ActiveScene | undefined, offSceneAgentIds: string[]) =>
      queryClient.setQueryData<GetSessionResponse>(key, (prev) =>
        prev ? { ...prev, activeScene, offSceneAgentIds } : prev,
      ),
    [queryClient, key],
  );

  const patchScene = useCallback(
    (frame: SceneFrame) =>
      replaceScene(
        frame.scene_id
          ? create(ActiveSceneSchema, {
              id: frame.scene_id,
              name: frame.name,
              agentIds: frame.agent_ids ?? [],
              hasBackdrop: Boolean(frame.has_backdrop),
              backdropRev: frame.backdrop_rev ?? "",
            })
          : undefined,
        frame.scene_id ? (frame.off_scene_agent_ids ?? []) : [],
      ),
    [replaceScene],
  );

  // The live Voice Session Recording (ADR-0081) lives on the same getSession
  // entry: replaceRecording takes a StartRecording / StopRecording response's
  // authoritative activeRecording (or undefined), and patchRecording applies
  // an SSE "recording" frame (e.g. from Discord /record or the Butler tool).
  const replaceRecording = useCallback(
    (activeRecording: ActiveRecording | undefined) =>
      queryClient.setQueryData<GetSessionResponse>(key, (prev) =>
        prev ? { ...prev, activeRecording } : prev,
      ),
    [queryClient, key],
  );

  const patchRecording = useCallback(
    (frame: RecordingFrame) => {
      if (!frame.active || !frame.recording_id) {
        replaceRecording(undefined);
        return;
      }
      const parsed = frame.started_at ? new Date(frame.started_at) : null;
      const startedAt = parsed && !Number.isNaN(parsed.getTime()) ? timestampFromDate(parsed) : undefined;
      replaceRecording(
        create(ActiveRecordingSchema, {
          id: frame.recording_id,
          startedAt,
        }),
      );
    },
    [replaceRecording],
  );

  return {
    replace,
    patchOne,
    replaceScene,
    patchScene,
    replaceRecording,
    patchRecording,
    patchSpendCap,
    replaceStandIns,
    patchStandIn,
    takeStandInExplained,
    patchPartyMarker,
  };
}

import { useMemo, useRef, useState } from "react";
import { useMutation, useQuery } from "@connectrpc/connect-query";
import { Code, ConnectError } from "@connectrpc/connect";
import { useQueryClient } from "@tanstack/react-query";

import { ProviderService, SessionService } from "@gen/glyphoxa/management/v1/management_pb";
import { invalidateMethodQueries } from "@/lib/queryClient";
import { readLastVoiceChannel, rememberVoiceChannel } from "./lastVoiceChannel";

// Starting and stopping the Voice Session, as the Session screen's buttons and
// the Start / End Table Actions both do it: the two mutations with their cache
// invalidations, the voice-channel choice a Start joins, and the "ask before
// ending an evening" rule.
//
// `readsEnabled` decides whether the hook READS anything. The Session screen
// passes true and gets exactly the reads it always issued (the voice-channel
// list while idle, the provider config that carries the guild id). The Table
// Action host is mounted on every screen and passes false: it then issues no
// query at all, and only observes what the cache already holds.
//
// What a failed Start or Stop says is the caller's: the screen toasts, the host
// reports the rejected mutateAsync where the GM typed. The cache invalidation
// that follows a failure happens here either way.

// STOP_CONFIRM_AFTER_S is how long a session must have run before Stop asks
// first. Under a minute a Stop is a false start being corrected; after it, the
// button ends an evening for a whole table, so a slip must not.
export const STOP_CONFIRM_AFTER_S = 60;

/** True when stopping a session that started at `startedMs` should ask first. */
export function stopNeedsConfirm(startedMs: number | null): boolean {
  const ranSeconds = startedMs != null ? (Date.now() - startedMs) / 1000 : 0;
  return ranSeconds >= STOP_CONFIRM_AFTER_S;
}

/**
 * The channel a Start joins, by precedence: what the GM picked → the channel
 * the last session was started in → the Tenant's Default Voice Channel → none
 * (""). A remembered or default id that is no longer among the guild's
 * channels (deleted in Discord) must not ride a Start invisibly, so each of
 * those rungs only counts when the list still has it.
 */
export function startChannel(input: {
  channels: readonly { id: string }[];
  picked: string | null;
  lastChannelId: string | null;
  defaultChannelId: string;
}): string {
  const inList = (id: string | null | undefined) => !!id && input.channels.some((c) => c.id === id);
  return (
    input.picked ??
    (inList(input.lastChannelId)
      ? input.lastChannelId!
      : inList(input.defaultChannelId)
        ? input.defaultChannelId
        : "")
  );
}

export function useSessionControls({
  readsEnabled,
  active,
  startedMs,
  onStartError,
  onStopError,
}: {
  /** False: issue no query (see above). */
  readsEnabled: boolean;
  /** A Voice Session runs in this tab's Campaign Scope. */
  active: boolean;
  /** When that session started, epoch ms; null while idle. */
  startedMs: number | null;
  onStartError?: (err: Error) => void;
  onStopError?: (err: Error) => void;
}) {
  const queryClient = useQueryClient();
  const invalidate = () => invalidateMethodQueries(queryClient, SessionService.method.getSession);
  // The history list goes stale on a Start: the new running row must appear
  // without waiting for a window refocus. Stop's stale is covered by the
  // end-sweep (campaignCache watchVoiceSessionEnd).
  const invalidateSessions = () => invalidateMethodQueries(queryClient, SessionService.method.listSessions);

  // A failing Start/Stop must not be swallowed (#144): the caller surfaces it,
  // and the read is invalidated — a Stop that hits "no active session" means
  // the loop already died server-side, and the refetch snaps the badge off
  // Live.
  const guildIdRef = useRef("");
  const defaultChannelIdRef = useRef("");
  const start = useMutation(SessionService.method.startSession, {
    onSuccess: (_res, req) => {
      // Remember where this session joined, so the next visit pre-selects it.
      // Only on success: a channel the Bot could not join is not worth keeping.
      rememberVoiceChannel(guildIdRef.current, req.voiceChannelId ?? "");
      void invalidate();
      void invalidateSessions();
      // When no Default Voice Channel was saved yet, the server auto-saves the
      // first started channel as the guild default; mark the channel/config
      // caches stale so the picker and Configuration screen reflect it once
      // idle again.
      if (defaultChannelIdRef.current === "") {
        void invalidateMethodQueries(
          queryClient,
          SessionService.method.listSessionVoiceChannels,
          ProviderService.method.listProviderConfigs,
        );
      }
    },
    onError: (err) => {
      onStartError?.(err);
      void invalidate();
    },
  });
  const stop = useMutation(SessionService.method.stopSession, {
    onSuccess: () => void invalidate(),
    onError: (err) => {
      onStopError?.(err);
      void invalidate();
    },
  });
  const [confirmingStop, setConfirmingStop] = useState(false);
  const requestStop = () => {
    if (stopNeedsConfirm(startedMs)) setConfirmingStop(true);
    else stop.mutate({});
  };

  // ---- voice channel ---------------------------------------------------------
  //
  // The session joins the picked channel; the last-used channel, else the
  // stored Default Voice Channel, pre-selects it. retry:false keeps the read
  // cheap — a precondition (unlinked guild / missing Bot token) fails once and
  // becomes the pre-flight's Discord row. Fetched while idle: the pick is a
  // START-time input, and a live session's channel can't change.
  const channelsQ = useQuery(
    SessionService.method.listSessionVoiceChannels,
    {},
    { retry: false, enabled: readsEnabled && !active },
  );
  const channels = useMemo(() => channelsQ.data?.channels ?? [], [channelsQ.data]);
  const defaultChannelId = channelsQ.data?.defaultChannelId ?? "";
  defaultChannelIdRef.current = defaultChannelId;
  const channelsUnsupported =
    channelsQ.error != null && ConnectError.from(channelsQ.error).code === Code.Unimplemented;
  // The raw server message without the "[failed_precondition]" prefix; null
  // when there is nothing to surface (loaded fine, or no such RPC).
  const channelsError =
    channelsQ.error != null && !channelsUnsupported ? ConnectError.from(channelsQ.error).rawMessage : null;
  const [pickedChannelId, setPickedChannelId] = useState<string | null>(null);
  // Selection precedence: what the GM picked on this visit → the channel the
  // last session was started in (remembered per Discord server in this
  // browser, lastVoiceChannel.ts) → the Tenant's Default Voice Channel → none.
  // The guild id keys the memory; it rides the Tenant's provider config read
  // (shared with Configuration, campaign-invariant). retry:false: without it
  // the memory is simply skipped.
  const guildId =
    useQuery(ProviderService.method.listProviderConfigs, {}, { retry: false, enabled: readsEnabled }).data
      ?.guildId ?? "";
  guildIdRef.current = guildId;
  const lastChannelId = useMemo(() => readLastVoiceChannel(guildId), [guildId]);
  // With nothing known the Select shows its placeholder and Start waits for a
  // pick — silently joining whichever channel Discord happens to list first
  // put the Bot in the wrong room.
  const selectedChannelId = startChannel({ channels, picked: pickedChannelId, lastChannelId, defaultChannelId });
  // Only a LOADED, non-empty list can demand a pick: an empty list still starts
  // with no channel and lets the server report its precondition.
  const channelPickNeeded = channels.length > 0 && selectedChannelId === "";

  return {
    start,
    stop,
    requestStop,
    confirmingStop,
    setConfirmingStop,
    /** True while the voice-channel list is being read for the first time. */
    channelsLoading: channelsQ.isLoading,
    channels,
    defaultChannelId,
    channelsUnsupported,
    channelsError,
    setPickedChannelId,
    selectedChannelId,
    channelPickNeeded,
    guildId,
  };
}

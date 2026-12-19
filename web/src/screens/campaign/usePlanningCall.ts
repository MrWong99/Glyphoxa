import { useMemo } from "react";
import { createConnectQueryKey, useMutation, useQuery, useTransport } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { create } from "@bufbuild/protobuf";

import {
  ChatService,
  GetPlanningCallResponseSchema,
  PlanningCallState,
  type GetPlanningCallResponse,
  type PlanningCall,
} from "@gen/glyphoxa/management/v1/management_pb";
import { useCan } from "@/app/capabilities";
import { invalidateMethodQueries } from "@/lib/queryClient";

// usePlanningCall is the Planning panel's view of the Tenant's Planning Call
// (ADR-0074): the Bot's presence in a voice channel in which the Butler
// answers one planning conversation by voice.
//
// A call lives in the server's memory and has no event stream, so its state is
// polled: briskly while one runs (joining, waiting, live — the bar's text
// follows these within a moment, and an ended call drops its controls quickly),
// slowly otherwise (a call started in another tab still surfaces without a
// reload). React Query pauses both while the tab is hidden.
//
// The call is the Game Master's (ADR-0065): a Campaign Guest's panel issues no
// read and always sees "not available". So does a deployment that cannot run
// one (`available` false: the web tier has no voice of its own), and a server
// that does not answer the read at all. A poll that fails LATER keeps the last
// answer instead: a server restarting under a live call must not flicker the
// bar away and hand the composer back for a few seconds.

/** GetPlanningCall poll cadence while a call is joining, waiting or live. */
export const RUNNING_CALL_REFETCH_MS = 2_000;
/** GetPlanningCall poll cadence while no call runs. */
export const IDLE_CALL_REFETCH_MS = 20_000;

/** True while the call holds the Tenant's voice presence: any state but ended. */
export function planningCallRunning(call: Pick<PlanningCall, "state"> | undefined): boolean {
  return (
    call?.state === PlanningCallState.CONNECTING ||
    call?.state === PlanningCallState.WAITING ||
    call?.state === PlanningCallState.LIVE
  );
}

/** The refetchInterval policy, exported so the cadence is pinned by a test. */
export function planningCallRefetchInterval(query: {
  state: { data?: { call?: Pick<PlanningCall, "state"> } };
}): number {
  return planningCallRunning(query.state.data?.call) ? RUNNING_CALL_REFETCH_MS : IDLE_CALL_REFETCH_MS;
}

export function usePlanningCall(campaignId: string) {
  const { manage } = useCan();
  const queryClient = useQueryClient();
  const transport = useTransport();

  const query = useQuery(
    ChatService.method.getPlanningCall,
    { campaignId },
    // retry:false: a server without the procedure (or without voice) answers
    // once, and the bar is simply not there.
    { enabled: manage, retry: false, refetchInterval: planningCallRefetchInterval },
  );

  // The EXACT key that read writes, so a Start's or Stop's answer is on screen
  // at once instead of at the next poll.
  const key = useMemo(
    () =>
      createConnectQueryKey({
        schema: ChatService.method.getPlanningCall,
        transport,
        input: { campaignId },
        cardinality: "finite",
      }),
    [transport, campaignId],
  );
  const put = (call: PlanningCall | undefined) => {
    if (!call) return;
    queryClient.setQueryData<GetPlanningCallResponse>(key, create(GetPlanningCallResponseSchema, { call, available: true }));
  };
  // Every other campaign's entry of the same Tenant-wide call, and this one's
  // after a refusal (a Start refused with "already running" means the cache is
  // behind the server).
  const refresh = () => invalidateMethodQueries(queryClient, ChatService.method.getPlanningCall);

  const start = useMutation(ChatService.method.startPlanningCall, {
    onSuccess: (res) => put(res.call),
    onSettled: () => void refresh(),
  });
  const stop = useMutation(ChatService.method.stopPlanningCall, {
    onSuccess: (res) => put(res.call),
    onSettled: () => void refresh(),
  });

  const data = manage ? query.data : undefined;
  const call = data?.call;
  return {
    /** False for a guest, a deployment without voice, or a read that never answered. */
    available: data?.available ?? false,
    /** The Tenant's running call, or one that ended a few minutes ago. */
    call,
    /** True while `call` is joining, waiting or live. */
    running: planningCallRunning(call),
    start,
    stop,
  };
}

export type PlanningCallView = ReturnType<typeof usePlanningCall>;

import { useMutation, useQuery } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { create } from "@bufbuild/protobuf";

import {
  ActiveRecordingSchema,
  SessionService,
  type Recording,
} from "@gen/glyphoxa/management/v1/management_pb";
import type { MessageKey, TFunc } from "@/i18n";
import { errorReason } from "@/lib/connectError";
import { invalidateMethodQueries } from "@/lib/queryClient";
import { useMuteCache } from "./muteCache";
import { sessionActionErrorMessage } from "./startStopError";

// Server reason codes for StartRecording / StopRecording / DeleteRecording
// (ADR-0081). Shared between the Session screen buttons and Table Actions.
const RECORDING_REASON_KEYS: ReadonlyMap<string, MessageKey> = new Map<string, MessageKey>([
  ["recording_already_active", "actions.errAlreadyRecording"],
  ["no_active_recording", "actions.errNotRecording"],
  ["recording_unavailable", "actions.errRecordingUnavailable"],
  ["recording_quota_exceeded", "actions.errRecordingQuotaExceeded"],
  ["control_pending", "actions.unconfirmed"],
]);

/**
 * Translates a recording RPC error using its structured Glyphoxa-Error-Reason
 * when known, falling back to sessionActionErrorMessage / raw server message.
 */
export function recordingErrorMessage(err: unknown, t: TFunc): string {
  const key = RECORDING_REASON_KEYS.get(errorReason(err));
  return key ? t(key) : sessionActionErrorMessage(err, t);
}

/**
 * Loads the Campaign's Voice Session Audio Recordings newest-first, optionally
 * narrowed to one Voice Session. Uses retry:false so load errors surface
 * inline instead of silently backing off behind a false empty state.
 */
export function useRecordings(voiceSessionId?: string, opts?: { enabled?: boolean }) {
  return useQuery(
    SessionService.method.listRecordings,
    { voiceSessionId: voiceSessionId ?? "" },
    {
      enabled: opts?.enabled ?? true,
      retry: false,
    },
  );
}

export type RecordingControlCallbacks = {
  onStartSuccess?: (recording: Recording | undefined) => void;
  onStartError?: (err: Error) => void;
  onStopSuccess?: (recording: Recording | undefined) => void;
  onStopError?: (err: Error) => void;
  onDeleteSuccess?: () => void;
  onDeleteError?: (err: Error) => void;
};

/**
 * Mutations for starting, stopping, and deleting Voice Session Audio
 * Recordings (ADR-0081). Patches GetSessionResponse.activeRecording on the
 * shared getSession cache and invalidates ListRecordings so the control bar,
 * Recordings panel, Table Actions, and Voice Desk stay in sync without reload.
 */
export function useRecordingControls(callbacks: RecordingControlCallbacks = {}) {
  const queryClient = useQueryClient();
  const { replaceRecording } = useMuteCache();

  const invalidateRecordings = () =>
    void invalidateMethodQueries(queryClient, SessionService.method.listRecordings);
  const invalidateSession = () =>
    void invalidateMethodQueries(queryClient, SessionService.method.getSession);

  const startRecording = useMutation(SessionService.method.startRecording, {
    onSuccess: (res) => {
      if (res.recording?.id) {
        replaceRecording(
          create(ActiveRecordingSchema, {
            id: res.recording.id,
            startedAt: res.recording.startedAt,
          }),
        );
      }
      invalidateRecordings();
      callbacks.onStartSuccess?.(res.recording);
    },
    onError: (err) => {
      callbacks.onStartError?.(err);
      invalidateSession();
    },
  });

  const stopRecording = useMutation(SessionService.method.stopRecording, {
    onSuccess: (res) => {
      replaceRecording(undefined);
      invalidateRecordings();
      callbacks.onStopSuccess?.(res.recording);
    },
    onError: (err) => {
      callbacks.onStopError?.(err);
      invalidateSession();
    },
  });

  const deleteRecording = useMutation(SessionService.method.deleteRecording, {
    onSuccess: () => {
      invalidateRecordings();
      callbacks.onDeleteSuccess?.();
    },
    onError: (err) => {
      callbacks.onDeleteError?.(err);
    },
  });

  return { startRecording, stopRecording, deleteRecording };
}

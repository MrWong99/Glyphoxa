import type { ReactNode } from "react";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { useQuery } from "@connectrpc/connect-query";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";

import {
  ActiveRecordingSchema,
  DeleteRecordingResponseSchema,
  GetSessionResponseSchema,
  ListRecordingsResponseSchema,
  RecordingSchema,
  SessionService,
  StartRecordingResponseSchema,
  StopRecordingResponseSchema,
  type Recording,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { tEn, tDe } from "@/actions/testKit";
import { recordingErrorMessage, useRecordingControls, useRecordings } from "./useRecordings";

afterEach(cleanup);

function makeRecording(over: Partial<Omit<Recording, "$typeName" | "$unknown">> = {}) {
  return create(RecordingSchema, {
    id: "rec-1",
    voiceSessionId: "vs-1",
    campaignId: "camp-1",
    status: "ready",
    contentType: "audio/ogg",
    sizeBytes: BigInt(1024 * 512),
    durationMs: BigInt(90_000),
    startedAt: timestampFromDate(new Date("2026-12-30T19:00:00Z")),
    expiresAt: timestampFromDate(new Date("2027-01-06T19:00:00Z")),
    ...over,
  });
}

describe("useRecordings & useRecordingControls", () => {
  it("lists recordings and passes optional voiceSessionId filter", async () => {
    const received: string[] = [];
    const transport = createRouterTransport(({ service }) => {
      service(SessionService, {
        listRecordings: (req) => {
          received.push(req.voiceSessionId);
          return create(ListRecordingsResponseSchema, {
            recordings: [makeRecording({ id: "rec-2" }), makeRecording({ id: "rec-1" })],
          });
        },
      });
    });

    const queryClient = makeQueryClient();
    const wrapper = ({ children }: { children: ReactNode }) => (
      <Providers transport={transport} queryClient={queryClient}>
        {children}
      </Providers>
    );

    const { result } = renderHook(() => useRecordings("vs-42"), { wrapper });
    await waitFor(() => expect(result.current.data?.recordings).toHaveLength(2));
    expect(received).toEqual(["vs-42"]);
    expect(result.current.data?.recordings.map((r) => r.id)).toEqual(["rec-2", "rec-1"]);
  });

  it("patches getSession.activeRecording and invalidates listRecordings on start and stop", async () => {
    let listCalls = 0;
    const startedAt = new Date("2026-12-30T20:00:00Z");
    let rows = [makeRecording({ id: "rec-old" })];

    const transport = createRouterTransport(({ service }) => {
      service(SessionService, {
        getSession: () =>
          create(GetSessionResponseSchema, {
            active: true,
          }),
        listRecordings: () => {
          listCalls += 1;
          return create(ListRecordingsResponseSchema, { recordings: rows });
        },
        startRecording: () => {
          const active = makeRecording({
            id: "rec-live",
            status: "recording",
            startedAt: timestampFromDate(startedAt),
          });
          rows = [active, ...rows];
          return create(StartRecordingResponseSchema, { recording: active });
        },
        stopRecording: () => {
          const finalized = makeRecording({
            id: "rec-live",
            status: "ready",
            startedAt: timestampFromDate(startedAt),
          });
          rows = [finalized, makeRecording({ id: "rec-old" })];
          return create(StopRecordingResponseSchema, { recording: finalized });
        },
        deleteRecording: (req) => {
          rows = rows.filter((r) => r.id !== req.id);
          return create(DeleteRecordingResponseSchema, {});
        },
      });
    });

    const queryClient = makeQueryClient();
    const wrapper = ({ children }: { children: ReactNode }) => (
      <Providers transport={transport} queryClient={queryClient}>
        {children}
      </Providers>
    );

    const onStartSuccess = vi.fn();
    const onStopSuccess = vi.fn();
    const onDeleteSuccess = vi.fn();

    const { result } = renderHook(
      () => ({
        session: useQuery(SessionService.method.getSession, {}),
        list: useRecordings(),
        controls: useRecordingControls({ onStartSuccess, onStopSuccess, onDeleteSuccess }),
      }),
      { wrapper },
    );

    await waitFor(() => expect(result.current.session.data?.active).toBe(true));
    await waitFor(() => expect(result.current.list.data?.recordings).toHaveLength(1));
    expect(result.current.session.data?.activeRecording).toBeUndefined();

    // Start recording -> patches activeRecording & refetches listRecordings
    await act(async () => {
      await result.current.controls.startRecording.mutateAsync({});
    });
    expect(onStartSuccess).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(result.current.session.data?.activeRecording?.id).toBe("rec-live"));
    await waitFor(() => expect(result.current.list.data?.recordings).toHaveLength(2));
    expect(listCalls).toBeGreaterThanOrEqual(2);

    // Stop recording -> clears activeRecording & refetches listRecordings
    await act(async () => {
      await result.current.controls.stopRecording.mutateAsync({});
    });
    expect(onStopSuccess).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(result.current.session.data?.activeRecording).toBeUndefined());
    await waitFor(() => expect(result.current.list.data?.recordings[0]?.status).toBe("ready"));

    // Delete recording -> refetches listRecordings
    await act(async () => {
      await result.current.controls.deleteRecording.mutateAsync({ id: "rec-live" });
    });
    expect(onDeleteSuccess).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(result.current.list.data?.recordings.map((r) => r.id)).toEqual(["rec-old"]));
  });

  it("refetches getSession on start/stop error to reconcile stale state", async () => {
    let getSessionCalls = 0;
    const transport = createRouterTransport(({ service }) => {
      service(SessionService, {
        getSession: () => {
          getSessionCalls += 1;
          return create(GetSessionResponseSchema, {
            active: true,
            activeRecording: create(ActiveRecordingSchema, { id: "rec-existing" }),
          });
        },
        startRecording: () => {
          throw new ConnectError("already active", Code.AlreadyExists, {
            "Glyphoxa-Error-Reason": "recording_already_active",
          });
        },
      });
    });

    const queryClient = makeQueryClient();
    const wrapper = ({ children }: { children: ReactNode }) => (
      <Providers transport={transport} queryClient={queryClient}>
        {children}
      </Providers>
    );

    const onStartError = vi.fn();
    const { result } = renderHook(
      () => ({
        session: useQuery(SessionService.method.getSession, {}),
        controls: useRecordingControls({ onStartError }),
      }),
      { wrapper },
    );

    await waitFor(() => expect(getSessionCalls).toBe(1));
    await act(async () => {
      await result.current.controls.startRecording.mutateAsync({}).catch(() => {});
    });
    expect(onStartError).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(getSessionCalls).toBeGreaterThanOrEqual(2));
  });
});

describe("recordingErrorMessage", () => {
  const errWithReason = (reason: string, code: Code = Code.FailedPrecondition) =>
    new ConnectError("RAW SERVER", code, { "Glyphoxa-Error-Reason": reason });

  it("translates all recording error reasons in EN and DE", () => {
    const reasons = [
      ["recording_already_active", Code.AlreadyExists],
      ["no_active_recording", Code.FailedPrecondition],
      ["recording_unavailable", Code.Unavailable],
      ["recording_quota_exceeded", Code.ResourceExhausted],
    ] as const;

    for (const [reason, code] of reasons) {
      const en = recordingErrorMessage(errWithReason(reason, code), tEn);
      const de = recordingErrorMessage(errWithReason(reason, code), tDe);
      expect(en).not.toContain("RAW SERVER");
      expect(de).not.toContain("RAW SERVER");
      expect(de).not.toBe(en);
    }
  });
});

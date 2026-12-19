import { describe, expect, it } from "vitest";

import { PlanningCallActivity, PlanningCallState } from "@gen/glyphoxa/management/v1/management_pb";
import {
  ACTIVITY_FRESH_MS,
  IDLE_CALL_REFETCH_MS,
  RUNNING_CALL_REFETCH_MS,
  planningCallActivity,
  planningCallRefetchInterval,
  planningCallRunning,
} from "./usePlanningCall";

// The Planning Call has no event stream: its state reaches the panel by poll.
// What the hook does with the answers is pinned through the panel
// (PlanningPanel.call.test); this pins the cadence and how the reported
// activity is read.

const withState = (state: PlanningCallState) => ({ state: { data: { call: { state } } } });

describe("planningCallRunning", () => {
  it("counts joining, waiting and live as running, and nothing else", () => {
    expect(planningCallRunning({ state: PlanningCallState.CONNECTING })).toBe(true);
    expect(planningCallRunning({ state: PlanningCallState.WAITING })).toBe(true);
    expect(planningCallRunning({ state: PlanningCallState.LIVE })).toBe(true);
    expect(planningCallRunning({ state: PlanningCallState.ENDED })).toBe(false);
    expect(planningCallRunning({ state: PlanningCallState.UNSPECIFIED })).toBe(false);
    expect(planningCallRunning(undefined)).toBe(false);
  });
});

describe("planningCallRefetchInterval", () => {
  it("polls briskly while a call runs and slowly otherwise", () => {
    expect(planningCallRefetchInterval(withState(PlanningCallState.CONNECTING))).toBe(RUNNING_CALL_REFETCH_MS);
    expect(planningCallRefetchInterval(withState(PlanningCallState.WAITING))).toBe(RUNNING_CALL_REFETCH_MS);
    expect(planningCallRefetchInterval(withState(PlanningCallState.LIVE))).toBe(RUNNING_CALL_REFETCH_MS);
    // An ended call is only a line on screen: nothing to follow closely.
    expect(planningCallRefetchInterval(withState(PlanningCallState.ENDED))).toBe(IDLE_CALL_REFETCH_MS);
    expect(planningCallRefetchInterval({ state: { data: {} } })).toBe(IDLE_CALL_REFETCH_MS);
    // Before the first answer it is the idle cadence, never "off": a call
    // started in another tab still surfaces.
    expect(planningCallRefetchInterval({ state: {} })).toBe(IDLE_CALL_REFETCH_MS);
    expect(RUNNING_CALL_REFETCH_MS).toBe(2_000);
    expect(IDLE_CALL_REFETCH_MS).toBe(20_000);
  });
});

describe("planningCallActivity", () => {
  const live = (activity: PlanningCallActivity) => ({ state: PlanningCallState.LIVE, activity });

  it("passes on thinking and answering from a live call's fresh status", () => {
    expect(planningCallActivity(live(PlanningCallActivity.THINKING), true)).toBe(PlanningCallActivity.THINKING);
    expect(planningCallActivity(live(PlanningCallActivity.ANSWERING), true)).toBe(PlanningCallActivity.ANSWERING);
  });

  // UNSPECIFIED is a server that reports no activity; a value this build does
  // not know is a newer server.
  it("reads idle, no activity and an unknown activity as idle", () => {
    expect(planningCallActivity(live(PlanningCallActivity.IDLE), true)).toBe(PlanningCallActivity.IDLE);
    expect(planningCallActivity(live(PlanningCallActivity.UNSPECIFIED), true)).toBe(PlanningCallActivity.IDLE);
    expect(planningCallActivity(live(99 as PlanningCallActivity), true)).toBe(PlanningCallActivity.IDLE);
    expect(planningCallActivity(undefined, true)).toBe(PlanningCallActivity.IDLE);
  });

  it("is idle unless the call is live", () => {
    for (const state of [
      PlanningCallState.UNSPECIFIED,
      PlanningCallState.CONNECTING,
      PlanningCallState.WAITING,
      PlanningCallState.ENDED,
    ]) {
      expect(planningCallActivity({ state, activity: PlanningCallActivity.THINKING }, true)).toBe(PlanningCallActivity.IDLE);
      expect(planningCallActivity({ state, activity: PlanningCallActivity.ANSWERING }, true)).toBe(PlanningCallActivity.IDLE);
    }
  });

  // A status whose read failed, or that is older than a few polls, is still
  // shown as the call's state, but it does not say what the Butler does now.
  it("is idle when the status is not fresh", () => {
    expect(planningCallActivity(live(PlanningCallActivity.THINKING), false)).toBe(PlanningCallActivity.IDLE);
    expect(planningCallActivity(live(PlanningCallActivity.ANSWERING), false)).toBe(PlanningCallActivity.IDLE);
  });

  it("calls a status fresh for three polls", () => {
    expect(ACTIVITY_FRESH_MS).toBe(3 * RUNNING_CALL_REFETCH_MS);
  });
});

import { describe, expect, it } from "vitest";

import { PlanningCallState } from "@gen/glyphoxa/management/v1/management_pb";
import {
  IDLE_CALL_REFETCH_MS,
  RUNNING_CALL_REFETCH_MS,
  planningCallRefetchInterval,
  planningCallRunning,
} from "./usePlanningCall";

// The Planning Call has no event stream: its state reaches the panel by poll.
// What the hook does with the answers is pinned through the panel
// (PlanningPanel.call.test); this pins the cadence.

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

import { describe, expect, it } from "vitest";
import { Code, ConnectError } from "@connectrpc/connect";

import { isSceneGone, sceneError } from "./sceneError";
import { tEn as t } from "./testT";

// What a refused SetScene (ADR-0072) says: the reason header first, the
// server's own words only when it gave none.

const reason = (r: string) => ({ "Glyphoxa-Error-Reason": r });

describe("sceneError", () => {
  it("says a deleted Scene is gone, by reason", () => {
    const err = new ConnectError("scene not found", Code.NotFound, reason("scene_not_found"));
    expect(sceneError(err, t)).toBe("That scene no longer exists.");
    expect(isSceneGone(err)).toBe(true);
  });

  it("says the same for a NotFound that carries no reason", () => {
    const err = new ConnectError("scene not found", Code.NotFound);
    expect(sceneError(err, t)).toBe("That scene no longer exists.");
    expect(isSceneGone(err)).toBe(true);
  });

  it("does not call another refusal a gone Scene", () => {
    const err = new ConnectError("no voice session is active", Code.FailedPrecondition, reason("no_active_session"));
    expect(isSceneGone(err)).toBe(false);
    expect(sceneError(err, t)).toMatch(/^Couldn't switch the scene: /);
    expect(isSceneGone(new ConnectError("no campaign", Code.NotFound, reason("no_campaign")))).toBe(false);
  });

  it("keeps the unconfirmed sentence", () => {
    const err = new ConnectError("pending", Code.Unavailable, reason("control_pending"));
    expect(sceneError(err, t)).toBe("The scene switch was not confirmed yet. It may still take effect.");
  });
});

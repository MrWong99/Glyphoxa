import { Code, ConnectError } from "@connectrpc/connect";

import type { TFunc } from "@/i18n";
import { errorMessage, errorReason, isNotFound } from "@/lib/connectError";
import { REASON_KEYS } from "./startStopError";

// What the Voice panel's Scene switcher and the Scenes view say when a live
// Scene switch (SetScene, ADR-0072) was refused. The same shapes the mute and
// Stand-in calls answer with: the reason header first (no_active_session …),
// an Unavailable the voice worker has not confirmed (control_pending), a Scene
// that is gone, and otherwise the server's own words.
export function sceneError(err: unknown, t: TFunc): string {
  if (isSceneGone(err)) return t("scenes.errSceneGone");
  const reason = errorReason(err);
  if (reason === "control_pending" || (reason === "" && ConnectError.from(err).code === Code.Unavailable)) {
    return t("scenes.errUnconfirmed");
  }
  const shared = REASON_KEYS.get(reason);
  if (shared) return t("scenes.couldntSwitch", { message: t(shared) });
  return t("scenes.couldntSwitch", { message: errorMessage(err) });
}

// isSceneGone reports a refusal because the Scene asked for no longer exists
// (deleted in another tab, or by the planning chat's hand): the server's
// scene_not_found, or a NotFound that names no reason. The list that still
// offered it is stale, so callers read it again.
export function isSceneGone(err: unknown): boolean {
  const reason = errorReason(err);
  return reason === "scene_not_found" || (reason === "" && isNotFound(err));
}

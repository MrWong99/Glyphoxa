import type { TFunc } from "@/i18n";
import type { ActionDef, Availability, Invocation } from "./types";

// Whether a Table Action can run right now, and — when it cannot — the reason
// a row shows instead of being hidden (a GM who types `/say` while idle should
// read "Needs a live session", not wonder where the action went).
//
// This is the check in code, not only by hiding: a Campaign Guest gets no
// Table Action at all (ADR-0070 decision 4), and the server refuses each of
// them again (the guest gate).

export type ActionEnv = {
  /** What the signed-in principal may do (app/capabilities). */
  can: { guest: boolean; manage: boolean };
  /** A Voice Session runs in this tab's Campaign Scope. */
  live: boolean;
  /** A Voice Session runs in any campaign of the Tenant. */
  liveAnywhere: boolean;
  /** The campaign of the Tenant's live Voice Session; "" when none is live. */
  liveCampaignId: string;
  /** False when the Tenant has no campaign yet. */
  hasCampaign: boolean;
  /** Opens the campaign the live session runs in; offered as a remedy when given. */
  goToLive?: () => void;
  /** Starts a session; offered as the remedy of "Needs a live session" when given. */
  startSession?: () => void;
};

/** True when this principal may use the action at all. */
export function allowed(def: ActionDef, can: ActionEnv["can"]): boolean {
  return def.capability === "member" ? !can.guest : can.manage;
}

function needsLive(env: ActionEnv, t: TFunc): Availability {
  if (env.live) return { ok: true };
  if (env.liveAnywhere) {
    return {
      ok: false,
      reason: t("actions.liveElsewhere"),
      ...(env.goToLive ? { remedy: { label: t("actions.goToLive"), run: env.goToLive } } : {}),
    };
  }
  return {
    ok: false,
    reason: t("actions.needsLive"),
    ...(env.startSession && env.can.manage && env.hasCampaign
      ? { remedy: { label: t("session.startSession"), run: env.startSession } }
      : {}),
  };
}

export function availability(def: ActionDef, env: ActionEnv, t: TFunc): Availability {
  if (!allowed(def, env.can)) return { ok: false, reason: t("actions.gmOnly") };
  if (def.needs === "none") return { ok: true };
  if (!env.hasCampaign) return { ok: false, reason: t("actions.needsCampaign") };
  switch (def.needs) {
    case "live":
      return needsLive(env, t);
    case "idle":
      if (env.live) return { ok: false, reason: t("actions.alreadyLive") };
      if (env.liveAnywhere) {
        return {
          ok: false,
          reason: t("actions.alreadyLiveElsewhere"),
          ...(env.goToLive ? { remedy: { label: t("actions.goToLive"), run: env.goToLive } } : {}),
        };
      }
      return { ok: true };
    case "campaign":
      return { ok: true };
  }
}

/**
 * availability for one concrete run: the action's own, plus what only this
 * invocation needs — a recap read aloud needs the live session the Butler
 * speaks in, while showing or posting one does not.
 */
export function invocationAvailability(
  def: ActionDef,
  invocation: Invocation,
  env: ActionEnv,
  t: TFunc,
): Availability {
  const base = availability(def, env, t);
  if (!base.ok) return base;
  if (invocation.action === "recap" && invocation.delivery === "aloud") return needsLive(env, t);
  return base;
}

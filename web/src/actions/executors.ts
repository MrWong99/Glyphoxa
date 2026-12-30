import { Code, ConnectError } from "@connectrpc/connect";

import type { PartyMarker } from "@gen/glyphoxa/management/v1/management_pb";
import type { MessageKey, TFunc } from "@/i18n";
import { apiErrorMessage, errorReason, isNotFound } from "@/lib/connectError";
import { isUnreachableError } from "@/lib/connectionStatus";
import { standInError } from "@/screens/session/standIn";
import { REASON_KEYS } from "@/screens/session/startStopError";
import type { ActionId, Invocation, Outcome, RollEntry } from "./types";

// What a Table Action says when it is over: the sentence of each success, and
// the one table that turns a failed call into an Outcome. Pure — the host
// (ActionHost) makes the calls and asks here what to report.
//
// Privacy: nothing in this file is ever handed what an NPC was made to say or
// what a GM Directive read. Sentences are built from names, counts and the
// server's reason codes only.

/** How many dice a result sentence spells out before it summarises. */
export const ROLL_SENTENCE_DICE = 20;

/** "Rolled 2d6: 4, 3. Total 7." — one die needs no sum: "Rolled d20: 17." */
export function rollSentence(entry: RollEntry, t: TFunc): string {
  if (entry.rolls.length <= 1) return t("actions.rolledOne", { expr: entry.expression, total: entry.total });
  const shown = entry.rolls.slice(0, ROLL_SENTENCE_DICE).join(", ");
  const more = entry.rolls.length - ROLL_SENTENCE_DICE;
  const rolls = more > 0 ? `${shown} ${t("actions.moreDice", { n: more })}` : shown;
  return t("actions.rolled", { expr: entry.expression, rolls, total: entry.total });
}

/** What setting or clearing a GM Directive reports. Never the note. */
export function directSentence(name: string, cleared: boolean, turns: number, t: TFunc): string {
  if (cleared) return t("actions.directionCleared", { name });
  if (turns === 0) return t("actions.directedSticky", { name });
  if (turns === 1) return t("actions.directedOne", { name });
  return t("actions.directed", { name, n: turns });
}

/** How long a GM Directive lasts, as the Direct form words it. */
export function turnsLabel(turns: number, t: TFunc): string {
  if (turns === 0) return t("actions.turnsUntilCleared");
  if (turns === 1) return t("actions.turnsReply");
  return t("actions.turnsReplies", { n: turns });
}

/** Where the party is, as a sentence about the present. */
export function placeSentence(marker: PartyMarker | undefined, t: TFunc): string {
  if (!marker || marker.mapId === "") return t("actions.whereNowNone");
  return marker.pinLabel !== ""
    ? t("actions.whereNowAt", { map: marker.mapName, pin: marker.pinLabel })
    : t("actions.whereNow", { map: marker.mapName });
}

/** What moving the Party Marker reports, from the marker as the server now holds it. */
export function whereSentence(marker: PartyMarker | undefined, t: TFunc): string {
  if (!marker || marker.mapId === "") return t("actions.partyNowhere");
  const placed =
    marker.pinLabel !== ""
      ? t("actions.partyAt", { map: marker.mapName, pin: marker.pinLabel })
      : t("actions.partyOn", { map: marker.mapName });
  // A GM-only place is kept out of what the NPCs are told (ADR-0060).
  return marker.mapGmPrivate || marker.pinHidden ? `${placed} ${t("actions.partyGmOnly")}` : placed;
}

/** "Recap posted to #general." — with the count once Discord needed more than one message. */
export function postedSentence(channel: string, messages: number, t: TFunc): string {
  const name = channel.replace(/^#/, "");
  return messages > 1
    ? t("actions.recapPostedMany", { channel: name, n: messages })
    : t("actions.recapPosted", { channel: name });
}

/**
 * The key of the one run that may be in flight at a time: a second identical
 * run while the first is pending is refused ("Still working on that."), while
 * different actions — and the same action on another target — run side by
 * side.
 */
export function pendingKey(inv: Invocation): string {
  switch (inv.action) {
    case "say":
    case "direct":
    case "mute":
      return `${inv.action}:${inv.agentId}`;
    case "standin":
      return `standin:${inv.characterId}`;
    case "recap":
      return `recap:${inv.sessionId}:${inv.delivery}`;
    default:
      return inv.action;
  }
}

const WHAT: Record<ActionId, MessageKey> = {
  roll: "actions.whatRoll",
  say: "actions.whatSay",
  direct: "actions.whatDirect",
  where: "actions.whatWhere",
  scene: "actions.whatScene",
  clip: "actions.whatClip",
  record: "actions.whatRecord",
  standin: "actions.whatStandin",
  use: "actions.whatUse",
  start: "actions.whatStart",
  end: "actions.whatEnd",
  mute: "actions.whatMute",
  muteall: "actions.whatMute",
  recap: "actions.whatRecap",
  search: "actions.whatSearch",
};

// The refusals a Table Action has its own sentence for. Start and Stop share
// theirs with the Session screen's buttons (REASON_KEYS). A Map, so a reason
// that happens to name an Object.prototype member is not taken for a known one.
const REASONS: ReadonlyMap<string, MessageKey> = new Map<string, MessageKey>([
  ["dice_out_of_range", "actions.errDiceRange"],
  ["butler_voiceless", "actions.errButlerVoiceless"],
  ["channel_not_linked", "actions.errChannelNotLinked"],
  ["not_guild_member", "actions.errNotGuildMember"],
  ["discord_post_failed", "actions.errPostFailed"],
  ["discord_post_partial", "actions.errPostPartial"],
  ["tape_disabled", "actions.errTapeDisabled"],
  ["no_consented_audio", "actions.errNoConsentedAudio"],
  ["recording_already_active", "actions.errAlreadyRecording"],
  ["no_active_recording", "actions.errNotRecording"],
  ["recording_unavailable", "actions.errRecordingUnavailable"],
  ["recording_quota_exceeded", "actions.errRecordingQuotaExceeded"],
]);

/** The actions whose call names one NPC or Character that may be gone by now. */
const TARGETED: ReadonlySet<ActionId> = new Set<ActionId>(["say", "direct", "mute", "standin"]);

/**
 * A failed call as the Outcome a surface reports. By the server's reason
 * first, then by the code.
 *
 * `name` is who or what the call was about: the NPC or Character, and for a
 * roll the expression. `voice` marks a call whose effect is something spoken
 * in the live session (a recap read aloud): like Say and Direct, a call nobody
 * answered may still take effect, so it is reported as unconfirmed and no
 * retry is offered — a second try could say it twice.
 *
 * "Nobody answered" is not one code: the server's own Unavailable (the control
 * relay gave up waiting), a deadline, and everything the browser makes of a
 * connection that dropped or a tunnel that answered in the server's place —
 * Unknown around fetch's TypeError, Unknown with a bare HTTP 520
 * (isUnreachableError). An error the server itself worded stays a refusal.
 */
export function errorOutcome(
  err: unknown,
  action: ActionId,
  name: string,
  t: TFunc,
  opts: { voice?: boolean } = {},
): Outcome {
  const reason = errorReason(err);
  const code = ConnectError.from(err).code;
  const refused = (message: string): Outcome => ({ kind: "refused", message });
  const unconfirmed: Outcome = { kind: "unconfirmed", message: t("actions.unconfirmed") };
  const unanswered =
    reason === "" && (code === Code.Unavailable || code === Code.DeadlineExceeded || isUnreachableError(err));

  if (reason === "control_pending") return unconfirmed;
  if (reason === "agent_voiceless") return refused(t("actions.errVoiceless", { name }));
  if (reason === "dice_invalid") return refused(t("actions.errDiceInvalid", { expr: name }));
  const own = REASONS.get(reason);
  if (own) return refused(t(own));
  const shared = REASON_KEYS.get(reason);
  if (shared) return refused(t(shared));

  if (action === "standin") {
    // standInError knows the Stand-in refusals; a switch nobody answered is
    // the Voice panel's own "not confirmed" case.
    if (reason === "" && isNotFound(err)) return refused(t("actions.errTargetGone", { name }));
    if (unanswered) return { kind: "unconfirmed", message: t("session.standinErrUnconfirmed") };
    return refused(standInError(err, name, t));
  }

  if (unanswered && (action === "say" || action === "direct" || opts.voice)) return unconfirmed;
  if (isNotFound(err)) {
    if (TARGETED.has(action)) return refused(t("actions.errTargetGone", { name }));
    if (action === "where") return refused(t("actions.errPlaceGone"));
    if (action === "scene") return refused(t("actions.errSceneGone"));
  }
  return refused(t("actions.couldnt", { what: t(WHAT[action]), message: apiErrorMessage(err, t) }));
}

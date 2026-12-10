import { Code, ConnectError } from "@connectrpc/connect";

import type { Character } from "@gen/glyphoxa/management/v1/management_pb";
import { errorMessage, errorReason } from "@/lib/connectError";
import type { TFunc } from "@/i18n";

// What the Voice panel and the Stand-in Table Action both say about a Stand-in
// (ADR-0066): the notice an activation posts, what a Character still needs, and
// why a change was refused. One home, so the two surfaces cannot drift.

// standInNotice is the public notice an activation posts in the voice
// channel's chat, as internal/standin NoticeOnFor writes it — which says WHO
// allowed it: the player, or the GM on behalf of a player without an account.
// It is quoted, not translated: the table reads it in English whatever language
// the GM's UI is in.
export function standInNotice(name: string, consentByGm: boolean): string {
  const who = consentByGm ? "the GM has allowed it on their behalf" : "has allowed it";
  return `${name} is voiced by an AI stand-in for this session — ${name}'s player is away and ${who}. Say ${name}'s name to talk to them. Stand-in lines are marked in the transcript.`;
}

/**
 * The first thing a Character still needs before it can have a Stand-in, or
 * null when ready. The server counts a linked entry only if a stand-in may
 * read it (entry_readable — linked AND NOT gm_private), so a hidden one is not
 * "ready" here either. A Character bound to no Discord user (only an import
 * can make one) has nobody who could have consented.
 */
export function standInBlocker(c: Character, t: TFunc): string | null {
  if (c.discordUserId === "") return t("session.standinUnbound");
  if (!c.standinAllowed) return t("session.standinNoConsent");
  if (c.standinVoice === "") return t("session.standinNoVoice");
  if (c.nodeId === "") return t("session.standinNoEntry");
  if (!c.entryReadable) return t("session.standinEntryPrivate");
  return null;
}

// standInError turns a refused SetStandIn into a sentence with its remedy. The
// server names the refusal in the reason header; an Unavailable is a change
// the voice worker has not confirmed (the mute handler's mapping), not a no.
export function standInError(err: unknown, name: string, t: TFunc): string {
  switch (errorReason(err)) {
    case "standin_no_consent":
      return t("session.standinErrNoConsent", { name });
    case "standin_voiceless":
      return t("session.standinErrVoiceless", { name });
    case "standin_no_entry":
      return t("session.standinErrNoEntry", { name });
    case "standin_name_collision":
      return t("session.standinErrNameCollision", { name });
    case "standin_notice_failed":
      return t("session.standinErrNoticeFailed");
  }
  if (ConnectError.from(err).code === Code.Unavailable) return t("session.standinErrUnconfirmed");
  return t("session.couldntSetStandIn", { message: errorMessage(err) });
}

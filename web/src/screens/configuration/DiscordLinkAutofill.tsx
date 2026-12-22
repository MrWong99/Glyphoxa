import { useEffect, useRef, useState, type ReactNode } from "react";
import { useMutation } from "@connectrpc/connect-query";
import { Code, ConnectError } from "@connectrpc/connect";
import { Link as LinkIcon, Check } from "lucide-react";

import { ProviderService } from "@gen/glyphoxa/management/v1/management_pb";
import { Input } from "@/components/ui/Input";
import { useI18n, type TFunc } from "@/i18n";
import { parseDiscordLink } from "@/lib/discordLink";

// DiscordLinkAutofill — the Configuration Discord card's "Paste a Discord link"
// field (#101/#105, ADR-0047). It parses the paste client-side (no network) and
// takes one of two paths:
//   - a channel deep-link carries the guild snowflake in the URL, so it fills
//     the Guild ID field directly via onFill;
//   - an invite link carries only a code, which it resolves server-side
//     (ResolveGuildInvite, with the decrypted Bot token) to the guild, fills the
//     Guild ID via onFill, and shows the resolved guild name as confirmation.
// The voice channel is no longer picked here: sessions choose their channel on
// the Session screen (where the Default Voice Channel is also set), so this
// field only ever fills the guild. onFill MUST be the Discord card's
// dirty-tracking edit path — a raw setState would let a config refetch clobber
// the fill. A failed resolve leaves the field and any previously-resolved
// confirmation untouched.

// config.addBotHint points a not-a-member precondition failure back at the
// Add-Glyphoxa action, which renders at the FOOT of this card (below the Save
// button) — so the direction word must match its placement. It is appended ONLY
// to the not-a-member message; the no-token precondition ("save the token
// first") is already complete guidance and adding "add the Bot" there would be
// wrong (the token, not membership, is what's missing).

// NOT_A_MEMBER_MARK picks the not-a-member precondition out of the two messages
// that share the FailedPrecondition code (ADR-0047): only that one earns the
// add-bot hint. Matched as a substring so minor server rewording still routes it.
const NOT_A_MEMBER_MARK = /not a member/i;

// RESOLVE_DEBOUNCE_MS delays the authed invite resolve so editing/typing a
// discord.gg URL does not fire a bot-token GET /invites per keystroke (mostly
// 404s that burn Discord's rate budget, #245). A single paste settles after one
// tick; the channel-link fill stays instant (it needs no round-trip).
const RESOLVE_DEBOUNCE_MS = 400;

export function DiscordLinkAutofill({
  onFill,
  onClear,
}: {
  /** The server the pasted link names; the name only when an invite resolved it. */
  onFill: (guildId: string, guildName?: string) => void;
  /**
   * The box no longer names a known server: it was cleared, holds no link,
   * or holds an invite still being resolved. The card's Link button must not
   * keep offering the server an earlier paste named.
   */
  onClear?: () => void;
}) {
  const { t } = useI18n();
  const [link, setLink] = useState("");
  const [linkError, setLinkError] = useState<ReactNode>(null);
  // The resolved-guild confirmation is held in local state, not read off the
  // mutation's `data` (react-query clears `data` on the next mutate).
  // onSuccess is the only writer; any newer paste clears it, because the Link
  // button beside it now waits for that paste (#695: linking is explicit, so
  // the confirmation must name what Link would link, or nothing).
  const [resolvedGuild, setResolvedGuild] = useState<string | null>(null);

  // currentCode is the invite code the input parses to RIGHT NOW — null when it
  // is empty, a channel link, or unparseable. Mutation callbacks land in
  // completion order, so a slow resolve for a superseded paste can arrive after a
  // newer one; the callbacks bail unless their request code still matches this
  // ref (latest-wins, #245). Without it a stale success overwrites a newer fill
  // (the WRONG guild) or wipes a current parse error, and a stale error paints
  // over a valid confirmation.
  const currentCode = useRef<string | null>(null);
  // debounceTimer holds the pending resolve; every change clears it first, so a
  // burst of keystrokes collapses to one resolve of the final value (#245).
  const debounceTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  useEffect(() => () => clearTimeout(debounceTimer.current), []);

  const resolve = useMutation(ProviderService.method.resolveGuildInvite, {
    onSuccess: (res, variables) => {
      if (variables.inviteCode !== currentCode.current) return; // superseded
      onFill(res.guildId, res.guildName);
      setResolvedGuild(res.guildName);
      setLinkError(null);
    },
    onError: (err, variables) => {
      if (variables.inviteCode !== currentCode.current) return; // superseded
      setLinkError(inviteErrorMessage(err, t));
    },
  });

  const onPaste = (value: string) => {
    setLink(value);
    // Every change cancels a still-pending resolve so typing does not fire one
    // GET /invites per keystroke.
    clearTimeout(debounceTimer.current);
    if (!value.trim()) {
      currentCode.current = null;
      setLinkError(null);
      // The link the confirmation described is gone from the box.
      setResolvedGuild(null);
      onClear?.();
      return;
    }
    const parsed = parseDiscordLink(value);
    if (!parsed) {
      currentCode.current = null;
      setLinkError(t("config.linkUnreadable"));
      setResolvedGuild(null);
      onClear?.();
      return;
    }
    if (parsed.kind === "channel") {
      // Self-describing: the guild id is in the URL, fill locally with no round-trip.
      currentCode.current = null;
      setLinkError(null);
      // The id now comes from THIS link, not from the invite resolved earlier:
      // leaving "Server ID filled in from <that server>" up would name the
      // wrong server beside a different id.
      setResolvedGuild(null);
      onFill(parsed.guildId);
      return;
    }
    // Invite: only the code is known; the guild resolves server-side.
    // currentCode updates NOW (before the debounce) so a still-in-flight earlier
    // resolve is recognised as superseded when it lands.
    const code = parsed.code;
    currentCode.current = code;
    setLinkError(null);
    setResolvedGuild(null);
    onClear?.();
    debounceTimer.current = setTimeout(
      () => resolve.mutate({ inviteCode: code }),
      RESOLVE_DEBOUNCE_MS,
    );
  };

  return (
    <div className="gx-discord__link">
      <Input
        label={t("config.linkPasteLabel")}
        placeholder={t("config.linkPastePlaceholder")}
        icon={<LinkIcon size={15} />}
        hint={t("config.linkPasteHint")}
        error={linkError}
        value={link}
        voiceInput={false}
        onChange={(e) => onPaste(e.target.value)}
      />
      {resolve.isPending && (
        <p className="gx-discord__resolving">{t("config.resolvingInvite")}</p>
      )}
      {resolvedGuild && (
        <p className="gx-discord__resolved" data-testid="resolved-guild">
          <Check size={13} aria-hidden="true" />{" "}
          {t("config.inviteFound", { guild: resolvedGuild })}
        </p>
      )}
    </div>
  );
}

// inviteErrorMessage maps a ResolveGuildInvite failure onto the inline message.
// NotFound is a plain invalid/expired line; FailedPrecondition renders the SERVER
// message verbatim (no-token vs not-a-member share the code and differ only by
// message, ADR-0047). The add-bot hint is appended ONLY to the not-a-member
// message — the no-token message stands alone as its own complete guidance.
// `t` rides in from the component so the copy follows the display language.
function inviteErrorMessage(err: unknown, t: TFunc): ReactNode {
  const code = err instanceof ConnectError ? err.code : undefined;
  const raw =
    err instanceof ConnectError ? err.rawMessage : err instanceof Error ? err.message : String(err);
  if (code === Code.NotFound) {
    return t("config.inviteInvalid");
  }
  if (code === Code.FailedPrecondition) {
    if (NOT_A_MEMBER_MARK.test(raw)) {
      return (
        <>
          <span>{raw}</span> <span>{t("config.addBotHint")}</span>
        </>
      );
    }
    return <span>{raw}</span>;
  }
  return t("config.inviteFailed");
}

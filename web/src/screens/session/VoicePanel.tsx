import { useEffect, useId, useMemo, useRef, useState, type CSSProperties } from "react";
import { useQuery, useMutation } from "@connectrpc/connect-query";
import { Code, ConnectError } from "@connectrpc/connect";
import { toast } from "sonner";
import { ChevronDown, ChevronUp, Volume2, VolumeX } from "lucide-react";

import { SessionService, CampaignService } from "@gen/glyphoxa/management/v1/management_pb";
import type { Agent, AgentReadiness, Character } from "@gen/glyphoxa/management/v1/management_pb";
import { useScreenNav } from "@/app/screenNav";
import { Avatar } from "@/components/ui/Avatar";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog";
import { Switch } from "@/components/ui/Switch";
import { errorMessage, errorReason } from "@/lib/connectError";
import { useI18n, type TFunc } from "@/i18n";
import { useMuteCache } from "./muteCache";
import { agentIndex, speakerVar } from "./speakers";

// The Voice control panel (#211): the Session screen's rail listing every
// Agent of the Active Campaign (Butler first, then Character NPCs, from the
// getCampaignRoster read — NOT the voiced wirenpc Roster). Each Character NPC row
// toggles that Agent's mute in the live Voice Session; the Address-Only Butler is
// never voiced (ADR-0009), so its row carries no mute toggle and neither the count
// nor the mute-all button reckons with it. The mute-all button mutes every
// voiceable NPC while any is voicing (unmuted), else unmutes them all. With no live
// Voice Session the toggles are disabled — mute is only actionable while a session
// is live, mirroring the /glyphoxa mute commands.
//
// Three things make it usable DURING play:
//
//   - it stays on screen: a sticky rail beside the transcript on a wide screen,
//     and at 900px and below a strip directly under the control bar that the GM
//     can fold open (Mute all stays on the strip itself);
//   - the Agent that is speaking right now is marked, in its own colour, so
//     the mute target is the row that is lit — not a name to find in a list;
//   - idle, each NPC says whether it is actually ready (GetRosterReadiness, the
//     same figures the voice loop injects) instead of a uniform "Ready" that
//     was true of nobody in particular.

//
// Under the NPC rows sits "Stand-ins" (ADR-0066): one row per Character of the
// campaign, with a switch that lets an AI voice speak for a player who is
// away. The switch works only while a session is live and only for a Character
// that is ready (consent that counts, a stand-in voice, a wiki entry the
// stand-in can read — linked and not GM-only) — the server holds those rails; a row that is not ready says which one is missing
// and opens Players, where it is fixed. Switching ON asks first and quotes the
// notice the whole channel will read; switching off never asks.

// standInNotice is the public notice an activation posts in the voice
// channel's chat, as internal/standin NoticeOnFor writes it — which says WHO
// allowed it: the player, or the GM on behalf of a player without an account.
// It is quoted, not translated: the table reads it in English whatever language
// the GM's UI is in.
function standInNotice(name: string, consentByGm: boolean): string {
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
function standInBlocker(c: Character, t: TFunc): string | null {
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
function standInError(err: unknown, name: string, t: TFunc): string {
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

function isButler(a: Agent): boolean {
  return a.role === "butler";
}

type Idle = { text: string; warn: boolean };

/** What an NPC's row says while no session is live. */
function idleState(
  agent: Agent,
  readiness: AgentReadiness | undefined,
  readinessState: "pending" | "error" | "ready",
  t: TFunc,
): Idle {
  if (agent.voice === "") return { text: t("session.stateNoVoice"), warn: true };
  if (!readiness) {
    // Still loading, or the read failed: say only what is known.
    return {
      text: readinessState === "pending" ? t("session.stateChecking") : t("session.stateVoiceSet"),
      warn: false,
    };
  }
  if (!readiness.linked) return { text: t("session.stateNoEntry"), warn: true };
  if (readiness.factCount === 0) return { text: t("session.stateNoFacts"), warn: true };
  return {
    text:
      readiness.factCount === 1
        ? t("session.stateReadyFactsOne")
        : t("session.stateReadyFacts", { n: readiness.factCount }),
    warn: false,
  };
}

const NO_STANDINS: string[] = [];

export function VoicePanel({
  active,
  mutedIds,
  standinIds = NO_STANDINS,
  speakingName = "",
}: {
  active: boolean;
  mutedIds: string[];
  /** The Characters with a live Stand-in (GetSessionResponse.standin_character_ids). */
  standinIds?: string[];
  /** The name the relay says is speaking right now ("" when nobody is). */
  speakingName?: string;
}) {
  const { t } = useI18n();
  const nav = useScreenNav();
  const { replace, replaceStandIns, takeStandInExplained } = useMuteCache();
  const bodyId = useId();
  const rosterQuery = useQuery(CampaignService.method.getCampaignRoster, {});
  const roster = useMemo(() => rosterQuery.data?.roster ?? [], [rosterQuery.data]);
  const muted = useMemo(() => new Set(mutedIds), [mutedIds]);

  // Readiness is a pre-session question; while live the rows show mute state.
  // A soft read: retry:false, and a failure only costs the detail.
  const readinessQuery = useQuery(
    CampaignService.method.getRosterReadiness,
    {},
    { enabled: !active, retry: false },
  );
  const readinessByAgent = useMemo(() => {
    const m = new Map<string, AgentReadiness>();
    for (const r of readinessQuery.data?.agents ?? []) m.set(r.agentId, r);
    return m;
  }, [readinessQuery.data]);
  const readinessState = readinessQuery.isPending ? "pending" : readinessQuery.isError ? "error" : "ready";

  // The strip is folded by default where it is a strip (900px and below); on a
  // wide screen the rail is always open and this state is not consulted.
  const [collapsed, setCollapsed] = useState(true);

  // Both mutations patch the SHARED getSession cache from their authoritative
  // response, so the panel (and any other reader) reflects the new set instantly.
  // A failed flip surfaces (ADR-0017: sonner) — a GM muting an NPC mid-scene
  // must know the NPC is still speaking, not read silence as success.
  const setAgentMute = useMutation(SessionService.method.setAgentMute, {
    onSuccess: (res) => replace(res.mutedAgentIds),
    onError: (err) => toast.error(t("session.couldntSetMute", { message: errorMessage(err) })),
  });
  const setAllMute = useMutation(SessionService.method.setAllMute, {
    onSuccess: (res) => replace(res.mutedAgentIds),
    onError: (err) => toast.error(t("session.couldntSetMute", { message: errorMessage(err) })),
  });

  // The Address-Only Butler is never voiced and never a mute target (ADR-0009); the
  // server's mute surface (voicedAgents) excludes it, so it never appears in
  // mutedIds. The panel mirrors that: it counts and flips over the VOICEABLE
  // Character NPCs only — otherwise the always-unmuted Butler would keep anyVoicing
  // pinned true and the mute-all button could never flip to "Unmute all".
  const voiceable = useMemo(() => roster.filter((a) => !isButler(a)), [roster]);
  const total = voiceable.length;
  // "voicing" is the panel's label for unmuted; the count reflects live voicing,
  // so it is 0 while idle (no session is producing audio).
  const voicing = active ? voiceable.filter((a) => !muted.has(a.id)).length : 0;
  const anyVoicing = voicing > 0;
  const pending = setAgentMute.isPending || setAllMute.isPending;

  // ---- Stand-ins ---------------------------------------------------------------
  //
  // A soft read: it is the GM's (a guest is refused it), and a failure only
  // costs the section.
  const charactersQuery = useQuery(CampaignService.method.listCharacters, {}, { retry: false });
  const characters = useMemo(() => charactersQuery.data?.characters ?? [], [charactersQuery.data]);
  const standins = useMemo(() => new Set(standinIds), [standinIds]);
  // The Character whose activation is waiting on the confirm dialog.
  const [confirming, setConfirming] = useState<Character | null>(null);

  const setStandIn = useMutation(SessionService.method.setStandIn, {
    onSuccess: (res, vars) => replaceStandIns(res.standinCharacterIds, vars.characterId ?? ""),
    onError: (err, vars) => {
      const name = characters.find((c) => c.id === vars.characterId)?.name ?? "";
      toast.error(standInError(err, name, t));
    },
  });

  // A Stand-in can leave without the GM's doing — the player spoke, or the
  // consent was withdrawn. Where the relay's frame reaches this browser it says
  // so itself (useSessionEvents); in split mode only the session poll shows it,
  // so a Character that drops out of the live set between two reads, with
  // nothing here having accounted for it, is announced without a reason.
  const seenStandIns = useRef<{ active: boolean; ids: Set<string> }>({ active, ids: standins });
  const standInBusy = setStandIn.isPending;
  useEffect(() => {
    const prev = seenStandIns.current;
    seenStandIns.current = { active, ids: standins };
    // The session ending takes every Stand-in with it; that needs no toast.
    if (!prev.active || !active) return;
    for (const id of prev.ids) {
      if (standins.has(id) || takeStandInExplained(id) || standInBusy) continue;
      const name = characters.find((c) => c.id === id)?.name;
      if (name) toast(t("session.standinSteppedBack", { name }));
    }
  }, [active, standins, standInBusy, characters, takeStandInExplained, t]);

  // The relay names the speaker by its label, so it is matched the way a
  // transcript line is: by name or alias.
  const speaking = useMemo(
    () => (active && speakingName ? agentIndex(roster).get(speakingName.trim().toLocaleLowerCase()) : undefined),
    [active, speakingName, roster],
  );

  const muteToggle = (a: Agent, isMuted: boolean) => (
    <button
      type="button"
      className="gx-voice-row__toggle"
      data-muted={isMuted || undefined}
      disabled={!active || pending}
      aria-label={isMuted ? t("session.unmuteAgent", { name: a.name }) : t("session.muteAgent", { name: a.name })}
      onClick={() => setAgentMute.mutate({ agentId: a.id, muted: !isMuted })}
    >
      {isMuted ? <Volume2 size={15} /> : <VolumeX size={15} />}
    </button>
  );

  return (
    <aside
      className="gx-voice-panel"
      aria-label={t("session.voiceControl")}
      data-collapsed={collapsed || undefined}
    >
      <div className="gx-voice-panel__head">
        <div className="gx-voice-panel__titles">
          <span className="gx-overline">{t("session.voiceControl")}</span>
          <h2 className="gx-voice-panel__title">{t("session.npcVoices")}</h2>
          <p className="gx-voice-panel__count" data-testid="voicing-count">
            {voicing === 1
              ? t("session.voicingCountOne", { voicing, total })
              : t("session.voicingCount", { voicing, total })}
          </p>
        </div>

        <button
          type="button"
          className="gx-voice-panel__all"
          disabled={!active || pending}
          onClick={() => setAllMute.mutate({ muted: anyVoicing })}
        >
          {anyVoicing ? <VolumeX size={15} /> : <Volume2 size={15} />}
          {anyVoicing ? t("session.muteAll") : t("session.unmuteAll")}
        </button>

        {/* Shown only where the panel is a strip (CSS). */}
        <button
          type="button"
          className="gx-voice-panel__fold"
          aria-expanded={!collapsed}
          aria-controls={bodyId}
          onClick={() => setCollapsed((c) => !c)}
        >
          {collapsed ? <ChevronDown size={16} aria-hidden="true" /> : <ChevronUp size={16} aria-hidden="true" />}
          <span className="gx-visually-hidden">
            {collapsed ? t("session.voicesShow") : t("session.voicesHide")}
          </span>
        </button>
      </div>

      {/* Who is speaking, for a screen reader. A live region announces a change
          to content it already holds, so this one is always mounted while the
          session runs and only its text follows the speaker. */}
      {active && (
        <div className="gx-visually-hidden" role="status" aria-live="polite" data-testid="voice-announcer">
          {speaking && !isButler(speaking) ? t("session.typingSpeaking", { name: speaking.name }) : ""}
        </div>
      )}

      {/* The folded strip still names — and can mute — whoever is speaking: on
          a phone that is the one control the GM reaches for mid-scene. Hidden
          wherever the rows themselves are on screen (CSS). */}
      {speaking && !isButler(speaking) && (
        <div
          className="gx-voice-panel__now"
          style={{ "--gx-speaker": speakerVar(speaking.speakerColor) } as CSSProperties}
          data-testid="voice-now"
        >
          <span className="gx-voice-row__dot" data-speaking aria-hidden />
          <span className="gx-voice-panel__now-name">{t("session.typingSpeaking", { name: speaking.name })}</span>
          {muteToggle(speaking, muted.has(speaking.id))}
        </div>
      )}

      <div className="gx-voice-panel__body" id={bodyId}>
        {rosterQuery.isError && (
          <div className="gx-voice-panel__error" role="alert">
            <p>{t("session.rosterLoadFailed", { message: errorMessage(rosterQuery.error) })}</p>
            <button type="button" className="gx-voice-panel__retry" onClick={() => void rosterQuery.refetch()}>
              {t("session.retry")}
            </button>
          </div>
        )}

        <ul className="gx-voice-panel__rows">
          {roster.map((a) => {
            const butler = isButler(a);
            const isMuted = active && !butler && muted.has(a.id);
            const isSpeaking = speaking?.id === a.id;
            // The Butler is Address-Only: it never voices, so it carries a neutral
            // state and no mute toggle (muting it would hit ErrAgentNotInCampaign →
            // a silently swallowed CodeNotFound), while Character NPCs toggle mute.
            // "address-only" is internal vocabulary — users see plain language.
            // An unmuted NPC reads "Voice on", never "Speaking", unless the relay
            // says it is producing audio right now: unmuted only means it MAY speak.
            const idle = !active && !butler ? idleState(a, readinessByAgent.get(a.id), readinessState, t) : null;
            const state = isSpeaking
              ? t("session.stateSpeaking")
              : butler
                ? t("session.butlerState")
                : idle
                  ? idle.text
                  : isMuted
                    ? t("session.stateMuted")
                    : t("session.stateVoiceOn");
            return (
              <li
                key={a.id}
                className="gx-voice-row"
                data-muted={isMuted || undefined}
                data-speaking={isSpeaking || undefined}
                data-testid="voice-row"
                style={butler ? undefined : ({ "--gx-speaker": speakerVar(a.speakerColor) } as CSSProperties)}
              >
                {butler ? (
                  <Avatar name={a.name} size="sm" />
                ) : (
                  <span className="gx-voice-row__dot" data-speaking={isSpeaking || undefined} aria-hidden />
                )}
                <span className="gx-voice-row__meta">
                  <span className="gx-voice-row__name">{a.name}</span>
                  <span
                    className="gx-voice-row__state"
                    data-warn={idle?.warn || undefined}
                    // The speaking marker changes under the GM's eyes; the
                    // panel's own status region above says it aloud.
                  >
                    {state}
                  </span>
                </span>
                {!butler && muteToggle(a, isMuted)}
              </li>
            );
          })}
        </ul>

        <p className="gx-voice-panel__hint">{t("session.mutedHint")}</p>

        {characters.length > 0 && (
          <section className="gx-voice-panel__standins" aria-labelledby={`${bodyId}-standins`}>
            <h3 className="gx-voice-panel__subtitle" id={`${bodyId}-standins`}>
              {t("session.standins")}
            </h3>
            <ul className="gx-voice-panel__rows">
              {characters.map((c) => {
                const on = active && standins.has(c.id);
                const blocker = standInBlocker(c, t);
                return (
                  <li key={c.id} className="gx-voice-row" data-on={on || undefined} data-testid="standin-row">
                    <span className="gx-voice-row__meta">
                      <span className="gx-voice-row__name">{c.name}</span>
                      {on ? (
                        <span className="gx-voice-row__state">{t("session.standinStateOn")}</span>
                      ) : blocker ? (
                        <button
                          type="button"
                          className="gx-voice-row__fix"
                          aria-label={t("session.standinFix", { reason: blocker })}
                          onClick={() => nav.goCampaignView("players")}
                        >
                          {blocker}
                        </button>
                      ) : (
                        <span className="gx-voice-row__state">{t("session.standinStateReady")}</span>
                      )}
                    </span>
                    <Switch
                      checked={on}
                      // A live Stand-in can always be switched off, whatever has
                      // lapsed since it went on.
                      disabled={!active || standInBusy || (!on && blocker !== null)}
                      aria-label={t("session.standinSwitch", { name: c.name })}
                      onCheckedChange={(next) => {
                        if (next) setConfirming(c);
                        else setStandIn.mutate({ characterId: c.id, active: false });
                      }}
                    />
                  </li>
                );
              })}
            </ul>
            <p className="gx-voice-panel__hint">{t("session.standinsHint")}</p>
          </section>
        )}
      </div>

      <ConfirmDialog
        open={confirming !== null}
        onOpenChange={(open) => {
          if (!open) setConfirming(null);
        }}
        title={t("session.standinConfirmTitle", { name: confirming?.name ?? "" })}
        description={
          <>
            {t("session.standinConfirmDesc")}
            <span className="gx-standin-notice">{standInNotice(confirming?.name ?? "", confirming?.standinConsentBy === "gm")}</span>
          </>
        }
        confirmLabel={t("session.standinConfirm")}
        destructive={false}
        onConfirm={() => {
          if (confirming) setStandIn.mutate({ characterId: confirming.id, active: true });
          setConfirming(null);
        }}
      />
    </aside>
  );
}

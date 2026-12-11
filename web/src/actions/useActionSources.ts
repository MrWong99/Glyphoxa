import { useMemo } from "react";
import { useQuery } from "@connectrpc/connect-query";
import { timestampDate } from "@bufbuild/protobuf/wkt";

import {
  CampaignService,
  ProviderService,
  SessionService,
} from "@gen/glyphoxa/management/v1/management_pb";
import type { Agent, Character, Pin } from "@gen/glyphoxa/management/v1/management_pb";
import { useI18n } from "@/i18n";
import { isNotFound } from "@/lib/connectError";
import { useLiveSession } from "@/lib/useLiveSession";
import { readLastVoiceChannel } from "@/screens/session/lastVoiceChannel";
import { formatStamp, linesLabel } from "@/screens/session/sessionFormat";
import { standInBlocker } from "@/screens/session/standIn";
import type { ActionDef, ArgKind, Entity, Lookup, LookupState } from "./types";

// Where the values a Table Action completes and binds come from: the NPCs,
// Characters, campaigns, maps, pins, Scenes, channels and sessions the server holds.
//
// Two rules keep this cheap:
//
//   - every read is the SAME query — input object and options — as the screen
//     that already issues it (the Voice panel's roster and Characters, Maps,
//     the share dialog's channels, the Session screen's lists), so the cache
//     entry is shared and a list the GM has open is not fetched twice;
//   - nothing is read until a surface is open AND the action being typed has
//     an argument of that kind (`enabled`). A host mounted on every screen
//     therefore fetches nothing at all.

export type Source = { state: LookupState; items: Entity[] };

function stateOf(query: { data: unknown; isError: boolean }, enabled: boolean): LookupState {
  // Rendered from retained data: a failed background refetch keeps the list.
  if (query.data !== undefined) return "ready";
  if (!enabled) return "idle";
  return query.isError ? "error" : "loading";
}

// The palette's own retry rule for the roster (CommandPalette.tsx): a missing
// campaign is an answer, not a blip. Restated rather than imported — the
// palette imports this module.
const rosterRetry = (count: number, err: unknown) => !isNotFound(err) && count < 3;

/** The Address-Only Butler is never puppeteered, directed or muted (ADR-0009). */
function isButler(agent: Agent): boolean {
  return agent.role === "butler";
}

/** A pin as the map labels it: its own label, else the entry it marks. */
export function pinLabel(pin: Pin): string {
  return pin.labelOverride || pin.nodeName;
}

function useRoster(enabled: boolean) {
  return useQuery(CampaignService.method.getCampaignRoster, {}, { retry: rosterRetry, enabled });
}

function useCharacters(enabled: boolean) {
  return useQuery(CampaignService.method.listCharacters, {}, { retry: false, enabled });
}

/**
 * Who Say and Direct can speak through: every Character NPC, and every
 * Character an AI Stand-in is speaking for right now. One with no voice picked
 * is listed and flagged — the run row then says why it cannot speak.
 */
export function usePuppetSource(enabled: boolean): Source {
  const { t } = useI18n();
  const { standinCharacterIds } = useLiveSession();
  const rosterQ = useRoster(enabled);
  // Only read when a Stand-in is live: without one no Character is a puppet.
  const wantCharacters = enabled && standinCharacterIds.length > 0;
  const charactersQ = useCharacters(wantCharacters);
  const state = stateOf(rosterQ, enabled);
  return useMemo(() => {
    const noVoice = t("actions.blockedNoVoice");
    const items: Entity[] = (rosterQ.data?.roster ?? [])
      .filter((a) => !isButler(a))
      .map((a) => ({ id: a.id, label: a.name, aliases: a.aliases, blocked: a.voice === "" ? noVoice : undefined }));
    const standIns = new Set(standinCharacterIds);
    for (const c of charactersQ.data?.characters ?? []) {
      if (!standIns.has(c.id)) continue;
      items.push({
        id: c.id,
        label: c.name,
        aliases: c.aliases,
        hint: t("actions.hintStandin"),
        blocked: c.standinVoice === "" ? noVoice : undefined,
      });
    }
    return { state, items };
  }, [rosterQ.data, charactersQ.data, standinCharacterIds, state, t]);
}

/** Who can be muted: every Character NPC, with the ones muted right now marked. */
export function useMuteTargetSource(enabled: boolean): Source {
  const { t } = useI18n();
  const { mutedAgentIds } = useLiveSession();
  const rosterQ = useRoster(enabled);
  const state = stateOf(rosterQ, enabled);
  return useMemo(() => {
    const muted = new Set(mutedAgentIds);
    const items: Entity[] = (rosterQ.data?.roster ?? [])
      .filter((a) => !isButler(a))
      .map((a) => ({
        id: a.id,
        label: a.name,
        aliases: a.aliases,
        hint: muted.has(a.id) ? t("actions.hintMuted") : undefined,
      }));
    return { state, items };
  }, [rosterQ.data, mutedAgentIds, state, t]);
}

/** The campaign's Characters as the server returned them (the Stand-in checks need the whole record). */
export function useCharacterRecords(enabled: boolean): Character[] {
  const charactersQ = useCharacters(enabled);
  return useMemo(() => charactersQ.data?.characters ?? [], [charactersQ.data]);
}

/** Whose Stand-in can be switched: every Character, flagged with what it still needs. */
export function useCharacterSource(enabled: boolean): Source {
  const { t } = useI18n();
  const { standinCharacterIds } = useLiveSession();
  const charactersQ = useCharacters(enabled);
  const state = stateOf(charactersQ, enabled);
  return useMemo(() => {
    const on = new Set(standinCharacterIds);
    const items: Entity[] = (charactersQ.data?.characters ?? []).map((c) => ({
      id: c.id,
      label: c.name,
      aliases: c.aliases,
      hint: on.has(c.id) ? t("actions.hintStandinOn") : undefined,
      blocked: standInBlocker(c, t) ?? undefined,
    }));
    return { state, items };
  }, [charactersQ.data, standinCharacterIds, state, t]);
}

function useCampaignSource(enabled: boolean): Source {
  const { t } = useI18n();
  // The palette's two campaign reads, with its inputs and options.
  const campaignsQ = useQuery(CampaignService.method.listCampaigns, { includeArchived: false }, { enabled });
  const activeQ = useQuery(CampaignService.method.getActiveCampaign, {}, { retry: false, enabled });
  const currentId = activeQ.data?.campaign?.id ?? "";
  const state = stateOf(campaignsQ, enabled);
  return useMemo(() => {
    const items: Entity[] = (campaignsQ.data?.campaigns ?? [])
      .filter((c) => !c.archivedAt)
      .map((c) => ({ id: c.id, label: c.name, hint: c.id === currentId ? t("actions.hintCurrent") : undefined }));
    return { state, items };
  }, [campaignsQ.data, currentId, state, t]);
}

/** The campaign's maps. (The `none` keyword is the completion list's own first row.) */
export function useMapSource(enabled: boolean): Source {
  const { t } = useI18n();
  const mapsQ = useQuery(CampaignService.method.listMaps, {}, { enabled });
  const state = stateOf(mapsQ, enabled);
  return useMemo(() => {
    const items: Entity[] = (mapsQ.data?.maps ?? []).map((m) => ({
      id: m.id,
      label: m.name,
      hint: m.gmPrivate ? t("actions.hintGmOnly") : undefined,
    }));
    return { state, items };
  }, [mapsQ.data, state, t]);
}

/** The campaign's Scenes (ADR-0072), the live one marked. (`none` is the completion list's own first row.) */
export function useSceneSource(enabled: boolean): Source {
  const { t } = useI18n();
  const { activeScene } = useLiveSession();
  const scenesQ = useQuery(CampaignService.method.listScenes, {}, { enabled });
  const state = stateOf(scenesQ, enabled);
  const activeId = activeScene?.id ?? "";
  return useMemo(() => {
    const items: Entity[] = (scenesQ.data?.scenes ?? []).map((s) => ({
      id: s.id,
      label: s.name,
      hint: s.id === activeId ? t("actions.hintSceneActive") : undefined,
    }));
    return { state, items };
  }, [scenesQ.data, activeId, state, t]);
}

/** The pins of one map; idle until a map is chosen. */
export function usePinSource(mapId: string, enabled: boolean): Source {
  const { t } = useI18n();
  const on = enabled && mapId !== "";
  const viewQ = useQuery(CampaignService.method.getMapView, { id: mapId }, { enabled: on });
  const state = stateOf(viewQ, on);
  return useMemo(() => {
    const items: Entity[] = (viewQ.data?.pins ?? []).map((p) => ({
      id: p.id,
      label: pinLabel(p),
      hint: p.gmPrivate || p.nodeGmPrivate ? t("actions.hintGmOnly") : undefined,
    }));
    return { state, items };
  }, [viewQ.data, state, t]);
}

function useVoiceChannelSource(enabled: boolean): Source {
  const { t } = useI18n();
  const channelsQ = useQuery(SessionService.method.listSessionVoiceChannels, {}, { retry: false, enabled });
  // The guild id keys the "last used" memory (lastVoiceChannel.ts).
  const guildId =
    useQuery(ProviderService.method.listProviderConfigs, {}, { retry: false, enabled }).data?.guildId ?? "";
  const state = stateOf(channelsQ, enabled);
  return useMemo(() => {
    const last = readLastVoiceChannel(guildId);
    const fallback = channelsQ.data?.defaultChannelId ?? "";
    const items: Entity[] = (channelsQ.data?.channels ?? []).map((c) => ({
      id: c.id,
      label: c.name,
      hint: c.id === last ? t("actions.hintLastUsed") : c.id === fallback ? t("actions.hintDefault") : undefined,
    }));
    return { state, items };
  }, [channelsQ.data, guildId, state, t]);
}

function useTextChannelSource(enabled: boolean): Source {
  const { t } = useI18n();
  const channelsQ = useQuery(SessionService.method.listShareChannels, {}, { enabled });
  const state = stateOf(channelsQ, enabled);
  return useMemo(() => {
    const last = channelsQ.data?.lastShareChannelId ?? "";
    const items: Entity[] = (channelsQ.data?.channels ?? []).map((c) => ({
      id: c.id,
      // As Discord writes a channel; the bare name binds too.
      label: `#${c.name}`,
      aliases: [c.name],
      hint: c.id === last ? t("actions.hintLastUsed") : undefined,
    }));
    return { state, items };
  }, [channelsQ.data, state, t]);
}

/** The sessions a recap can be written of: ended, with a transcript. */
function useSessionSource(enabled: boolean): Source {
  const { t, lang } = useI18n();
  const sessionsQ = useQuery(SessionService.method.listSessions, {}, { retry: false, enabled });
  const state = stateOf(sessionsQ, enabled);
  return useMemo(() => {
    const items: Entity[] = (sessionsQ.data?.sessions ?? [])
      .filter((s) => s.status === "ended" && s.lineCount > 0 && s.startedAt)
      .map((s) => ({
        id: s.id,
        label: formatStamp(timestampDate(s.startedAt!), lang),
        hint: linesLabel(s.lineCount, t),
      }));
    return { state, items };
  }, [sessionsQ.data, state, t, lang]);
}

/**
 * The Lookup for the action being typed. `enabled` is "a surface is open";
 * each list is then read only if `def` has an argument of its kind.
 *
 * Pins belong to one map, which the line names: `mapIdFrom` is handed the
 * Lookup without pins and returns the id of the map it resolves to ("" while
 * there is none).
 */
export function useActionSources(
  def: ActionDef | null,
  { enabled, mapIdFrom }: { enabled: boolean; mapIdFrom?: (lookup: Lookup) => string },
): Lookup {
  const wants = (kind: ArgKind) => enabled && def !== null && def.args.some((a) => a.kind === kind);
  const puppet = usePuppetSource(wants("puppet"));
  const muteTarget = useMuteTargetSource(wants("muteTarget"));
  const character = useCharacterSource(wants("character"));
  const campaign = useCampaignSource(wants("campaign"));
  const map = useMapSource(wants("map"));
  const scene = useSceneSource(wants("scene"));
  const voiceChannel = useVoiceChannelSource(wants("voiceChannel"));
  const textChannel = useTextChannelSource(wants("textChannel"));
  const session = useSessionSource(wants("session"));

  const base = useMemo<Lookup>(
    () => ({ puppet, muteTarget, character, campaign, map, scene, voiceChannel, textChannel, session }),
    [puppet, muteTarget, character, campaign, map, scene, voiceChannel, textChannel, session],
  );
  const wantsPin = wants("pin");
  const mapId = wantsPin && mapIdFrom ? mapIdFrom(base) : "";
  const pin = usePinSource(mapId, wantsPin);
  return useMemo<Lookup>(() => ({ ...base, pin }), [base, pin]);
}

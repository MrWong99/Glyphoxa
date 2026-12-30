import type { ReactNode } from "react";
import { render, waitFor } from "@testing-library/react";
import { createRouterTransport, type ConnectError } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { vi } from "vitest";

import {
  AgentSchema,
  CampaignSchema,
  CampaignService,
  CharacterSchema,
  ClipHighlightResponseSchema,
  GenerateRecapResponseSchema,
  GetActiveCampaignResponseSchema,
  GetCampaignRosterResponseSchema,
  GetMapViewResponseSchema,
  GetSessionResponseSchema,
  ListCampaignsResponseSchema,
  ListCharactersResponseSchema,
  ListMapsResponseSchema,
  ListProviderConfigsResponseSchema,
  ListSessionVoiceChannelsResponseSchema,
  ListSessionsResponseSchema,
  ListShareChannelsResponseSchema,
  MapSchema,
  PartyMarkerSchema,
  PinSchema,
  PostRecapResponseSchema,
  ProviderService,
  RecordingSchema,
  RollDiceResponseSchema,
  SearchTranscriptLinesResponseSchema,
  SessionService,
  SetAgentMuteResponseSchema,
  SetAllMuteResponseSchema,
  SetPartyMarkerResponseSchema,
  SetStandInResponseSchema,
  StartRecordingResponseSchema,
  StopRecordingResponseSchema,
  TextChannelSchema,
  TranscriptLineMatchSchema,
  VoiceChannelSchema,
  VoiceSessionSchema,
  type Agent,
  type Character,
  type VoiceSession,
  ActiveSceneSchema,
  ListScenesResponseSchema,
  SceneSchema,
  SetSceneResponseSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { MemoryScreenNav, type ScreenLocation } from "@/app/screenNav";
import { makeQueryClient } from "@/lib/queryClient";
import { useLiveSession, type LiveSession } from "@/lib/useLiveSession";
import { ActionHost, useActionHost } from "./ActionHost";
import type { ActionHostApi, Outcome, Reporter } from "./types";

// Test-only: a Table Action host over a mocked server — a small campaign with
// NPCs, Characters, maps and channels — with every call recorded, so a test
// reads "this run made exactly these RPCs with these ids".

const agent = (id: string, name: string, over: { role?: string; voice?: string; aliases?: string[] } = {}) =>
  create(AgentSchema, { id, campaignId: "c1", role: "character", name, voice: "voice-1", ...over });

export const BUTLER = agent("a-butler", "Butler", { role: "butler" });
export const BART = agent("a-bart", "Bart");
export const ZOE = agent("a-zoe", "Zoë");
/** An NPC with no voice picked. */
export const WHISPER = agent("a-whisper", "Whisper", { voice: "" });

const character = (id: string, name: string, over: Partial<Omit<Character, "$typeName" | "$unknown">> = {}) =>
  create(CharacterSchema, {
    id,
    name,
    nodeId: `node-${id}`,
    entryReadable: true,
    discordUserId: `1000${id.length}`,
    standinConsent: true,
    standinConsentBy: "player",
    standinVoice: "voice-1",
    standinAllowed: true,
    ...over,
  });

/** Ready for a Stand-in. */
export const KIRA = character("ch-kira", "Kira");
/** Has not allowed one. */
export const THORN = character("ch-thorn", "Thorn", {
  standinConsent: false,
  standinConsentBy: "",
  standinAllowed: false,
});

export const SALTMARSH = create(MapSchema, { id: "m-salt", name: "Saltmarsh" });
export const UNDERCITY = create(MapSchema, { id: "m-under", name: "The Undercity", gmPrivate: true });
export const DOCKS = create(PinSchema, { id: "p-docks", mapId: "m-salt", nodeName: "Docks" });
export const VAULT = create(PinSchema, { id: "p-vault", mapId: "m-salt", labelOverride: "The Vault", gmPrivate: true });

const ended = (id: string, startedAt: string, lineCount: number) =>
  create(VoiceSessionSchema, {
    id,
    campaignId: "c1",
    status: "ended",
    startedAt: timestampFromDate(new Date(startedAt)),
    endedAt: timestampFromDate(new Date(startedAt)),
    lineCount,
  });

/** The older of the two finished sessions with a transcript. */
export const SESSION_OLD = ended("vs-old", "2025-08-03T19:30:00Z", 42);
export const SESSION_NEW = ended("vs-new", "2025-08-10T19:30:00Z", 7);
/** Finished, but nobody said anything: nothing to recap. */
export const SESSION_EMPTY = ended("vs-empty", "2025-08-17T19:30:00Z", 0);

/** The campaign's Scenes (ADR-0072): Bart alone in the pub, nobody in the cellar. */
export const HOST_SCENES = [
  { id: "sc-pub", name: "The Pub", note: "", agentIds: ["a-bart"] },
  { id: "sc-cellar", name: "The Cellar", note: "", agentIds: [] as string[] },
];

export type HostOpts = {
  /** A Voice Session runs in this campaign. */
  live?: boolean;
  /** How long it has been running. */
  startedSecondsAgo?: number;
  /** The session runs in another campaign of the Tenant. */
  liveElsewhere?: boolean;
  muted?: string[];
  standins?: string[];
  /** The Scene GetSession says the live session is in (ADR-0072); none by default. */
  sceneId?: string;
  /** Where GetSession says the party is (as after a reload: no SetPartyMarker was made). */
  partyMarker?: { mapId: string; mapName: string; pinId?: string; pinLabel?: string };
  /** The campaign's agents; by default the Butler, Bart, Zoë and the voiceless Whisper. */
  roster?: readonly Agent[];
  characters?: Character[];
  sessions?: VoiceSession[];
  voiceChannels?: { id: string; name: string }[];
  defaultChannelId?: string;
  textChannels?: { id: string; name: string }[];
  lastShareChannelId?: string;
  /** The lines SearchTranscriptLines finds, whatever is asked for. */
  lineHits?: { sessionId: string; lineId: string; who: string; kind: string; text: string }[];
  /** What RollDice answers; by default every die shows 3. */
  roll?: (expression: string) => { count: number; sides: number; rolls: number[]; total: number };
  /** Makes the named RPC fail. */
  fail?: Partial<Record<string, ConnectError>>;
  /** Holds the named RPC until the promise resolves. */
  hold?: Partial<Record<string, Promise<void>>>;
  /**
   * The answer of the named RPCs never arrives: the server handles the call,
   * and the page gets what a browser makes of a dropped connection (fetch's
   * TypeError).
   */
  lost?: string[];
  initial?: Partial<ScreenLocation>;
  /** Rendered inside the host, beside the probe. */
  children?: ReactNode;
};

export type Call = { rpc: string; req: Record<string, unknown> };

export type Harness = {
  /** Every RPC made, in order. */
  calls: Call[];
  /** The name of every RPC that left the page — answered by this mock or not. */
  wire: string[];
  /** The requests of one RPC. */
  of: (rpc: string) => Record<string, unknown>[];
  /** The host, as a component under it sees it. */
  host: () => ActionHostApi;
  live: () => LiveSession;
  locations: ScreenLocation[];
  queryClient: ReturnType<typeof makeQueryClient>;
  unmount: () => void;
};

function defaultRoll(expression: string) {
  const match = /^(\d*)d(\d+)$/.exec(expression) ?? ["", "1", "6"];
  const count = Number(match[1] || 1);
  const rolls = Array.from({ length: count }, () => 3);
  return { count, sides: Number(match[2]), rolls, total: rolls.length * 3 };
}

export function mountHost(opts: HostOpts = {}): Harness {
  const calls: Call[] = [];
  const state = {
    live: opts.live ?? false,
    muted: opts.muted ?? [],
    standins: opts.standins ?? [],
    sceneId: opts.sceneId ?? "",
  };
  // The campaign's Scenes (ADR-0072) and the session's Scene as the server holds it.
  const sceneOf = () => {
    const s = HOST_SCENES.find((x) => x.id === state.sceneId);
    return s ? create(ActiveSceneSchema, { id: s.id, name: s.name, agentIds: s.agentIds }) : undefined;
  };
  const offSceneOf = () => {
    const s = sceneOf();
    return s ? [BART.id, ZOE.id, WHISPER.id].filter((id) => !s.agentIds.includes(id)) : [];
  };
  const running = create(VoiceSessionSchema, {
    id: "vs-live",
    campaignId: "c1",
    status: "running",
    startedAt: timestampFromDate(new Date(Date.now() - (opts.startedSecondsAgo ?? 5) * 1000)),
  });
  // Records the call, waits if it is held, fails if it is meant to.
  async function on(rpc: string, req: object): Promise<void> {
    calls.push({ rpc, req: { ...req } as Record<string, unknown> });
    await opts.hold?.[rpc];
    const failure = opts.fail?.[rpc];
    if (failure) throw failure;
  }

  const wire: string[] = [];
  const transport = createRouterTransport(
    ({ service }) => {
      service(SessionService, {
        getSession: async () => {
          await on("getSession", {});
          return create(GetSessionResponseSchema, {
            session: state.live ? running : undefined,
            active: state.live,
            liveCampaignId: opts.liveElsewhere ? "c2" : state.live ? "c1" : "",
            mutedAgentIds: state.muted,
            standinCharacterIds: state.standins,
            partyMarker: opts.partyMarker ? create(PartyMarkerSchema, opts.partyMarker) : undefined,
            activeScene: state.live ? sceneOf() : undefined,
            offSceneAgentIds: state.live ? offSceneOf() : [],
          });
        },
        setScene: async (req) => {
          await on("setScene", { sceneId: req.sceneId });
          state.sceneId = req.sceneId;
          return create(SetSceneResponseSchema, { activeScene: sceneOf(), offSceneAgentIds: offSceneOf() });
        },
        clipHighlight: async (req) => {
          await on("clipHighlight", { seconds: req.seconds });
          return create(ClipHighlightResponseSchema, { seconds: req.seconds > 0 ? req.seconds : 45 });
        },
        startRecording: async () => {
          await on("startRecording", {});
          return create(StartRecordingResponseSchema, {
            recording: create(RecordingSchema, {
              id: "rec-1",
              voiceSessionId: "vs-live",
              campaignId: "c1",
              status: "recording",
              startedAt: timestampFromDate(new Date()),
            }),
          });
        },
        stopRecording: async () => {
          await on("stopRecording", {});
          return create(StopRecordingResponseSchema, {
            recording: create(RecordingSchema, {
              id: "rec-1",
              voiceSessionId: "vs-live",
              campaignId: "c1",
              status: "ready",
            }),
          });
        },
        rollDice: async (req) => {
          await on("rollDice", { expression: req.expression });
          return create(RollDiceResponseSchema, (opts.roll ?? defaultRoll)(req.expression));
        },
        say: async (req) => {
          await on("say", { agentId: req.agentId, text: req.text });
          return {};
        },
        direct: async (req) => {
          await on("direct", { agentId: req.agentId, note: req.note, turns: req.turns });
          return {};
        },
        setPartyMarker: async (req) => {
          await on("setPartyMarker", { mapId: req.mapId, pinId: req.pinId });
          if (req.mapId === "") return create(SetPartyMarkerResponseSchema, {});
          const map = [SALTMARSH, UNDERCITY].find((m) => m.id === req.mapId);
          const pin = [DOCKS, VAULT].find((p) => p.id === req.pinId);
          return create(SetPartyMarkerResponseSchema, {
            partyMarker: create(PartyMarkerSchema, {
              mapId: req.mapId,
              mapName: map?.name ?? "",
              pinId: req.pinId,
              pinLabel: pin ? pin.labelOverride || pin.nodeName : "",
              mapGmPrivate: map?.gmPrivate ?? false,
              pinHidden: pin?.gmPrivate ?? false,
            }),
          });
        },
        setAgentMute: async (req) => {
          await on("setAgentMute", { agentId: req.agentId, muted: req.muted });
          state.muted = req.muted
            ? [...new Set([...state.muted, req.agentId])]
            : state.muted.filter((id) => id !== req.agentId);
          return create(SetAgentMuteResponseSchema, { mutedAgentIds: state.muted });
        },
        setAllMute: async (req) => {
          await on("setAllMute", { muted: req.muted });
          state.muted = req.muted ? [BART.id, ZOE.id, WHISPER.id] : [];
          return create(SetAllMuteResponseSchema, { mutedAgentIds: state.muted });
        },
        setStandIn: async (req) => {
          await on("setStandIn", { characterId: req.characterId, active: req.active });
          state.standins = req.active
            ? [...new Set([...state.standins, req.characterId])]
            : state.standins.filter((id) => id !== req.characterId);
          return create(SetStandInResponseSchema, { standinCharacterIds: state.standins });
        },
        startSession: async (req) => {
          await on("startSession", { voiceChannelId: req.voiceChannelId });
          state.live = true;
          return {};
        },
        stopSession: async () => {
          await on("stopSession", {});
          state.live = false;
          return {};
        },
        listSessions: async () => {
          await on("listSessions", {});
          return create(ListSessionsResponseSchema, {
            sessions: opts.sessions ?? [SESSION_EMPTY, SESSION_NEW, SESSION_OLD],
          });
        },
        generateRecap: async (req) => {
          await on("generateRecap", { sessionIds: [...req.sessionIds] });
          return create(GenerateRecapResponseSchema, { text: `Recap of ${req.sessionIds.join(",")}` });
        },
        speakRecap: async (req) => {
          await on("speakRecap", { text: req.text });
          return {};
        },
        postRecap: async (req) => {
          await on("postRecap", { text: req.text, channelId: req.channelId });
          return create(PostRecapResponseSchema, { messages: 1 });
        },
        listShareChannels: async () => {
          await on("listShareChannels", {});
          return create(ListShareChannelsResponseSchema, {
            channels: (
              opts.textChannels ?? [
                { id: "t-general", name: "general" },
                { id: "t-recaps", name: "recaps" },
              ]
            ).map((c) => create(TextChannelSchema, c)),
            lastShareChannelId: opts.lastShareChannelId ?? "",
          });
        },
        searchTranscriptLines: async (req) => {
          await on("searchTranscriptLines", { query: req.query });
          return create(SearchTranscriptLinesResponseSchema, {
            lines: (opts.lineHits ?? []).map((hit) => create(TranscriptLineMatchSchema, hit)),
          });
        },
        listSessionVoiceChannels: async () => {
          await on("listSessionVoiceChannels", {});
          return create(ListSessionVoiceChannelsResponseSchema, {
            channels: (opts.voiceChannels ?? [{ id: "v-tavern", name: "The Tavern" }]).map((c) =>
              create(VoiceChannelSchema, c),
            ),
            defaultChannelId: opts.defaultChannelId ?? "",
          });
        },
      });
      service(CampaignService, {
        getActiveCampaign: async () => {
          await on("getActiveCampaign", {});
          return create(GetActiveCampaignResponseSchema, {
            campaign: create(CampaignSchema, { id: "c1", name: "Citadel" }),
          });
        },
        listCampaigns: async () => {
          await on("listCampaigns", {});
          return create(ListCampaignsResponseSchema, {
            campaigns: [
              create(CampaignSchema, { id: "c1", name: "Citadel" }),
              create(CampaignSchema, { id: "c2", name: "Saltmarsh Nights" }),
            ],
          });
        },
        setActiveCampaign: async (req) => {
          await on("setActiveCampaign", { campaignId: req.campaignId });
          return {};
        },
        getCampaignRoster: async () => {
          await on("getCampaignRoster", {});
          return create(GetCampaignRosterResponseSchema, {
            campaign: create(CampaignSchema, { id: "c1", name: "Citadel" }),
            roster: [...(opts.roster ?? [BUTLER, BART, ZOE, WHISPER])],
          });
        },
        listCharacters: async () => {
          await on("listCharacters", {});
          return create(ListCharactersResponseSchema, { characters: opts.characters ?? [KIRA, THORN] });
        },
        listScenes: async () => {
          await on("listScenes", {});
          return create(ListScenesResponseSchema, { scenes: HOST_SCENES.map((s) => create(SceneSchema, s)) });
        },
        listMaps: async () => {
          await on("listMaps", {});
          return create(ListMapsResponseSchema, { maps: [SALTMARSH, UNDERCITY] });
        },
        getMapView: async (req) => {
          await on("getMapView", { id: req.id });
          return create(GetMapViewResponseSchema, {
            map: [SALTMARSH, UNDERCITY].find((m) => m.id === req.id),
            pins: req.id === SALTMARSH.id ? [DOCKS, VAULT] : [],
          });
        },
      });
      service(ProviderService, {
        listProviderConfigs: async () => {
          await on("listProviderConfigs", {});
          return create(ListProviderConfigsResponseSchema, { guildId: "g1" });
        },
      });
    },
    {
      transport: {
        interceptors: [
          (next) => async (req) => {
            wire.push(req.method.name);
            const res = await next(req);
            if (opts.lost?.includes(req.method.localName)) throw new TypeError("Failed to fetch");
            return res;
          },
        ],
      },
    },
  );

  const queryClient = makeQueryClient();
  const seen: { host: ActionHostApi | null; live: LiveSession | null } = { host: null, live: null };
  function Probe() {
    seen.host = useActionHost();
    seen.live = useLiveSession();
    return null;
  }
  const locations: ScreenLocation[] = [];
  const view = render(
    <Providers transport={transport} queryClient={queryClient}>
      <MemoryScreenNav
        initial={{ campaignId: "c1", screen: "session", ...opts.initial }}
        onNavigate={(next) => locations.push(next)}
      >
        <ActionHost>
          <Probe />
          {opts.children}
        </ActionHost>
      </MemoryScreenNav>
    </Providers>,
  );

  return {
    calls,
    wire,
    of: (rpc) => calls.filter((c) => c.rpc === rpc).map((c) => c.req),
    host: () => {
      if (!seen.host) throw new Error("no Table Action host is mounted");
      return seen.host;
    },
    live: () => seen.live!,
    locations,
    queryClient,
    unmount: view.unmount,
  };
}

/** Waits until the host knows the session is live (the first getSession answered). */
export async function untilLive(h: Harness): Promise<void> {
  await waitFor(() => {
    if (!h.host().env.live) throw new Error("not live yet");
  });
}

/** Waits until the host knows a session runs somewhere in the Tenant. */
export async function untilLiveAnywhere(h: Harness): Promise<void> {
  await waitFor(() => {
    if (!h.host().env.liveAnywhere) throw new Error("not live anywhere yet");
  });
}

/** A reporter that records what it was told. */
export function spyReporter(): Reporter & { pending: ReturnType<typeof vi.fn>; settle: ReturnType<typeof vi.fn> } {
  return { pending: vi.fn<(message: string) => void>(), settle: vi.fn<(outcome: Outcome) => void>() };
}

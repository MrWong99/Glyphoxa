import { createContext, lazy, Suspense, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Code, ConnectError } from "@connectrpc/connect";
import { createQueryOptions, useMutation, useQuery, useTransport } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { timestampDate, timestampMs } from "@bufbuild/protobuf/wkt";

import {
  CampaignService,
  ProviderService,
  SessionService,
} from "@gen/glyphoxa/management/v1/management_pb";
import type {
  Character,
  GetCampaignRosterResponse,
  ListShareChannelsResponse,
  VoiceChannel,
  VoiceSession,
} from "@gen/glyphoxa/management/v1/management_pb";
import { useCan } from "@/app/capabilities";
import { useScreenNav } from "@/app/screenNav";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog";
import { useCampaignSwitch } from "@/components/useCampaignSwitch";
import { useI18n } from "@/i18n";
import { isNotFound } from "@/lib/connectError";
import { invalidateMethodQueries } from "@/lib/queryClient";
import { useLiveSession } from "@/lib/useLiveSession";
import { readLastVoiceChannel, rememberVoiceChannel } from "@/screens/session/lastVoiceChannel";
import { useMuteCache } from "@/screens/session/muteCache";
import { discordCheck } from "@/screens/session/Preflight";
import { formatDuration, formatStamp } from "@/screens/session/sessionFormat";
import { standInBlocker, standInNotice } from "@/screens/session/standIn";
import { readRecap, recapSettled, useGenerateRecapAsync, type Recap } from "@/screens/session/useRecap";
import { useRecordingControls } from "@/screens/session/useRecordings";
import { startChannel, stopNeedsConfirm, useSessionControls } from "@/screens/session/useSessionControls";
import { useVoiceControls } from "@/screens/session/useVoiceControls";
import { invocationAvailability, type ActionEnv } from "./availability";
import { diceProblem, textLength } from "./bind";
import {
  directSentence,
  errorOutcome,
  pendingKey,
  postedSentence,
  rollSentence,
  whereSentence,
} from "./executors";
import type { PostChannel } from "./forms/RecapPostDialog";

// Lazy-loaded when a GM actually posts a recap (#832) so @radix-ui/react-select
// stays out of the initial authenticated shell bundle.
const RecapPostDialog = lazy(() =>
  import("./forms/RecapPostDialog").then((m) => ({ default: m.RecapPostDialog })),
);
import { actionById, TEXT_MAX, TURNS_MAX } from "./registry";
import { toastReporter } from "./reporters";
import type {
  ActionHostApi,
  DirectRecord,
  FormName,
  Invocation,
  Outcome,
  Prefill,
  Reporter,
  RollEntry,
  Surface,
} from "./types";

// The Table Action host (ADR-0070): the one place a Table Action runs.
//
// Both surfaces — the command palette's action mode and the Session screen's
// Action bar — every form, and the recap card's two delivery buttons build an
// Invocation and hand it to `run`. The host makes the call through the same
// hooks the dedicated controls use (useVoiceControls, useSessionControls, the
// recap mutation, useMuteCache), so
// a mute typed here and a mute clicked in the Voice panel patch one cache; it
// owns the dialogs an action has to ask through (a Stand-in's notice, ending a
// long session, posting a recap), and it keeps what must survive a surface
// closing: the dice rolled and the lines typed, in memory only.
//
// Mounted in the shell for everyone who is not a Campaign Guest. It issues no
// RPC by being mounted: it observes the shell's live-session entry, and every
// other read happens when an action runs.
//
// Privacy: what an NPC is made to say and what a GM Directive reads pass
// through `run` to the server and nowhere else. They are not kept in state, in
// a ref, in the mutation cache (gcTime 0, and the observer is reset once the
// call settles), in a log, a toast or the URL; of a GM Directive the host
// remembers who, for how long and when.

/** How many dice results and typed lines are kept. */
export const HISTORY_MAX = 20;

const ActionHostContext = createContext<ActionHostApi | null>(null);

/** The Table Action host, or null where there is none (a Campaign Guest, a screen under test). */
export function useActionHost(): ActionHostApi | null {
  return useContext(ActionHostContext);
}

/**
 * Provides Table Actions to everything below. A Campaign Guest gets none
 * (ADR-0070 decision 4): no provider is mounted, so `useActionHost()` is null
 * and neither surface offers anything.
 */
export function ActionHost({ children }: { children: ReactNode }) {
  const can = useCan();
  if (can.guest || !can.manage) return <>{children}</>;
  return <Host>{children}</Host>;
}

/** A finished session with something to recap. */
function recappable(session: VoiceSession): boolean {
  return session.status !== "running" && session.lineCount > 0;
}

function startedAtMs(session: VoiceSession): number {
  return session.startedAt ? Number(timestampMs(session.startedAt)) : 0;
}

const done = (message: string): Outcome => ({ kind: "done", message });
const refused = (message: string): Outcome => ({ kind: "refused", message });
const CANCELLED: Outcome = { kind: "cancelled" };
const HANDOFF: Outcome = { kind: "handoff" };

type Directs = { sessionId: string; records: Readonly<Record<string, DirectRecord>> };
const NO_DIRECTS: Directs = { sessionId: "", records: {} };

type StandInAsk = { character: Character; resolve: (go: boolean) => void };
type StopAsk = { startedMs: number | null; resolve: (go: boolean) => void };
type PostAsk = {
  stamp: string;
  channelId: string;
  cached: boolean;
  resolve: (channel: PostChannel | null) => void;
};

function Host({ children }: { children: ReactNode }) {
  const { t, lang } = useI18n();
  const can = useCan();
  const nav = useScreenNav();
  const transport = useTransport();
  const queryClient = useQueryClient();
  const live = useLiveSession();
  const sessionId = live.session?.id ?? "";

  // ---- the calls -------------------------------------------------------------
  const { setAgentMute, setAllMute, setStandIn, setScene } = useVoiceControls();
  const { startRecording, stopRecording } = useRecordingControls();
  const controls = useSessionControls({ readsEnabled: false, active: live.live, startedMs: live.startedMs });
  const generateRecap = useGenerateRecapAsync();
  const { patchPartyMarker } = useMuteCache();
  const campaignSwitch = useCampaignSwitch();
  const rollDice = useMutation(SessionService.method.rollDice);
  // gcTime 0 and no mutation key: what was said and what a directive read are
  // not kept in the mutation cache (see `forget` below).
  const say = useMutation(SessionService.method.say, { gcTime: 0 });
  const direct = useMutation(SessionService.method.direct, { gcTime: 0 });
  const setPartyMarker = useMutation(SessionService.method.setPartyMarker);
  const speakRecap = useMutation(SessionService.method.speakRecap);
  const postRecap = useMutation(SessionService.method.postRecap);
  const clipHighlight = useMutation(SessionService.method.clipHighlight);

  // ---- what the availability of every action is judged against --------------
  //
  // Whether the Tenant has a campaign at all is read from the entry the shell
  // already keeps (getActiveCampaign): observed, never fetched from here.
  const activeQ = useQuery(CampaignService.method.getActiveCampaign, {}, { retry: false, enabled: false });
  const hasCampaign = !(activeQ.data === undefined && activeQ.isError && isNotFound(activeQ.error));
  const navRef = useRef(nav);
  navRef.current = nav;
  const runRef = useRef<ActionHostApi["run"] | null>(null);
  const liveElsewhere = !live.live && live.liveCampaignId !== "";
  const { liveCampaignId } = live;
  const env = useMemo<ActionEnv>(
    () => ({
      can: { guest: can.guest, manage: can.manage },
      live: live.live,
      liveAnywhere: live.liveAnywhere,
      liveCampaignId,
      hasCampaign,
      goToLive: liveElsewhere ? () => navRef.current.goCampaign(liveCampaignId, "session") : undefined,
      startSession: () => void runRef.current?.({ action: "start", channelId: "" }, toastReporter(), "palette"),
    }),
    [can.guest, can.manage, live.live, live.liveAnywhere, liveCampaignId, liveElsewhere, hasCampaign],
  );

  // ---- what the host keeps (memory only) -------------------------------------
  const [rolls, setRolls] = useState<readonly RollEntry[]>([]);
  const [history, setHistory] = useState<readonly string[]>([]);
  const [formRequest, setFormRequest] = useState<ActionHostApi["formRequest"]>(null);
  const [directs, setDirects] = useState<Directs>(NO_DIRECTS);
  // What was directed belongs to one session: it goes when that session does.
  useEffect(() => {
    setDirects((prev) => (prev.sessionId === sessionId ? prev : NO_DIRECTS));
  }, [sessionId]);

  const mounted = useRef(true);
  /** The recaps being written for a Table Action, by session id. */
  const writing = useRef(new Map<string, Promise<Recap>>());
  const pendingRef = useRef(new Set<string>());
  const [pendingKeys, setPendingKeys] = useState<ReadonlySet<string>>(() => new Set());
  const markPending = useCallback((key: string, on: boolean) => {
    if (on) pendingRef.current.add(key);
    else pendingRef.current.delete(key);
    if (mounted.current) setPendingKeys(new Set(pendingRef.current));
  }, []);

  // ---- the questions an action asks through a dialog -------------------------
  const [standInAsk, setStandInAsk] = useState<StandInAsk | null>(null);
  const [stopAsk, setStopAsk] = useState<StopAsk | null>(null);
  const [postAsk, setPostAsk] = useState<PostAsk | null>(null);
  // Every open question, so unmounting answers "no" instead of leaving a run
  // waiting for ever.
  const openAsks = useRef(new Set<() => void>());
  useEffect(() => {
    mounted.current = true;
    const asks = openAsks.current;
    return () => {
      mounted.current = false;
      for (const dismiss of asks) dismiss();
      asks.clear();
    };
  }, []);
  function ask<T>(open: (resolve: (answer: T) => void) => void, no: T): Promise<T> {
    return new Promise<T>((resolve) => {
      const dismiss = () => resolve(no);
      openAsks.current.add(dismiss);
      open((answer) => {
        openAsks.current.delete(dismiss);
        resolve(answer);
      });
    });
  }
  const answerStandIn = (go: boolean) => {
    standInAsk?.resolve(go);
    setStandInAsk(null);
  };
  const answerStop = (go: boolean) => {
    stopAsk?.resolve(go);
    setStopAsk(null);
  };
  const answerPost = (channel: PostChannel | null) => {
    postAsk?.resolve(channel);
    setPostAsk(null);
  };

  // ---- the transcript search hands itself in ---------------------------------
  const searchHandler = useRef<((query: string) => void) | null>(null);
  const waitingSearch = useRef<string | null>(null);
  const registerSearch = useCallback((handler: (query: string) => void) => {
    searchHandler.current = handler;
    const waiting = waitingSearch.current;
    if (waiting !== null) {
      waitingSearch.current = null;
      handler(waiting);
    }
    return () => {
      if (searchHandler.current === handler) searchHandler.current = null;
    };
  }, []);

  // ---- the Session screen's channel picker hands its selection in ------------
  const startPick = useRef<{ channelId: string; focusPicker?: () => void } | null>(null);
  const registerStartChannel = useCallback((channelId: string, focusPicker?: () => void) => {
    const pick = { channelId, focusPicker };
    startPick.current = pick;
    return () => {
      if (startPick.current === pick) startPick.current = null;
    };
  }, []);

  // ---- reads made when an action runs ----------------------------------------
  //
  // Each uses the key of the screen's own read, so a list that is already
  // cached and fresh is not fetched again.
  const read = {
    sessions: () =>
      queryClient.fetchQuery({
        ...createQueryOptions(SessionService.method.listSessions, {}, { transport }),
        retry: false,
      }),
    characters: () =>
      queryClient.fetchQuery({
        ...createQueryOptions(CampaignService.method.listCharacters, {}, { transport }),
        retry: false,
      }),
    voiceChannels: () =>
      queryClient.fetchQuery({
        ...createQueryOptions(SessionService.method.listSessionVoiceChannels, {}, { transport }),
        retry: false,
      }),
    guildId: () =>
      queryClient
        .fetchQuery({
          ...createQueryOptions(ProviderService.method.listProviderConfigs, {}, { transport }),
          retry: false,
        })
        .then(
          (res) => res.guildId,
          // Without it the "last used" memory is simply skipped.
          () => "",
        ),
    /** The roster as cached, without asking for it. */
    rosterCached: () =>
      queryClient.getQueryData<GetCampaignRosterResponse>(
        createQueryOptions(CampaignService.method.getCampaignRoster, {}, { transport }).queryKey,
      )?.roster,
  };

  // ---- the executors -----------------------------------------------------------

  async function runRoll(inv: Extract<Invocation, { action: "roll" }>): Promise<Outcome> {
    const expression = inv.expression.trim().toLowerCase();
    const problem = diceProblem(expression);
    if (problem === "invalid") return refused(t("actions.errDiceInvalid", { expr: inv.expression.trim() }));
    if (problem === "range") return refused(t("actions.errDiceRange"));
    const res = await rollDice.mutateAsync({ expression });
    const entry: RollEntry = {
      expression,
      count: res.count,
      sides: res.sides,
      rolls: res.rolls,
      total: res.total,
      at: Date.now(),
    };
    if (mounted.current) setRolls((prev) => [entry, ...prev].slice(0, HISTORY_MAX));
    return { kind: "done", message: rollSentence(entry, t), roll: entry };
  }

  // A text the GM typed is refused here before it is sent: empty, or longer
  // than the server's Field Cap (which counts characters the same way).
  function textProblem(text: string, allowEmpty: boolean): Outcome | null {
    const n = textLength(text);
    if (n > TEXT_MAX) return refused(t("actions.tooLong", { n, max: TEXT_MAX }));
    if (!allowEmpty && text.trim() === "") return refused(t("actions.errTextEmpty"));
    return null;
  }

  async function runSay(inv: Extract<Invocation, { action: "say" }>): Promise<Outcome> {
    const problem = textProblem(inv.text, false);
    if (problem) return problem;
    // An NPC with no voice cannot say anything; the server says so too.
    if (read.rosterCached()?.some((a) => a.id === inv.agentId && a.voice === "")) {
      return refused(t("actions.errVoiceless", { name: inv.name }));
    }
    try {
      await say.mutateAsync({ agentId: inv.agentId, text: inv.text });
    } finally {
      say.reset();
    }
    return done(t("actions.saying", { name: inv.name }));
  }

  async function runDirect(inv: Extract<Invocation, { action: "direct" }>): Promise<Outcome> {
    const problem = textProblem(inv.note, true);
    if (problem) return problem;
    if (!Number.isInteger(inv.turns) || inv.turns < 0 || inv.turns > TURNS_MAX) {
      return refused(t("actions.turnsRange", { max: TURNS_MAX }));
    }
    const cleared = inv.note.trim() === "";
    try {
      await direct.mutateAsync({ agentId: inv.agentId, note: cleared ? "" : inv.note, turns: inv.turns });
    } finally {
      // Detach the observer from the settled mutation: with gcTime 0 the cache
      // then drops it, and with it the only copy of the note outside the form.
      direct.reset();
    }
    const record: DirectRecord = { turns: inv.turns, cleared, at: Date.now() };
    if (mounted.current && sessionId !== "") {
      setDirects((prev) => ({
        sessionId,
        records: { ...(prev.sessionId === sessionId ? prev.records : {}), [inv.agentId]: record },
      }));
    }
    return done(directSentence(inv.name, cleared, inv.turns, t));
  }

  async function runWhere(inv: Extract<Invocation, { action: "where" }>): Promise<Outcome> {
    const res = await setPartyMarker.mutateAsync({ mapId: inv.mapId, pinId: inv.mapId === "" ? "" : inv.pinId });
    patchPartyMarker(res.partyMarker);
    return done(whereSentence(res.partyMarker, t));
  }

  // The live Scene switch (ADR-0072): the Voice panel's call, whose response
  // patches the shared getSession cache. Reported from the Scene as the server
  // now holds it.
  async function runScene(inv: Extract<Invocation, { action: "scene" }>): Promise<Outcome> {
    const res = await setScene.mutateAsync({ sceneId: inv.sceneId });
    const now = res.activeScene;
    return done(now ? t("actions.sceneOn", { name: now.name }) : t("actions.sceneOff"));
  }

  async function runStandIn(inv: Extract<Invocation, { action: "standin" }>): Promise<Outcome> {
    if (inv.active) {
      const character = (await read.characters()).characters.find((c) => c.id === inv.characterId);
      if (!character) return refused(t("actions.errTargetGone", { name: inv.name }));
      const blocker = standInBlocker(character, t);
      if (blocker) {
        return {
          kind: "refused",
          message: blocker,
          remedy: { label: t("actions.openPlayers"), run: () => navRef.current.goCampaignView("players") },
        };
      }
      // The same question, with the same notice, the Voice panel asks.
      const go = await ask<boolean>((resolve) => setStandInAsk({ character, resolve }), false);
      if (!go) return CANCELLED;
    }
    await setStandIn.mutateAsync({ characterId: inv.characterId, active: inv.active });
    return done(t(inv.active ? "actions.standinOn" : "actions.standinOff", { name: inv.name }));
  }

  function runUse(inv: Extract<Invocation, { action: "use" }>): Outcome {
    const current = navRef.current.campaignId ?? activeQ.data?.campaign?.id ?? "";
    if (current === inv.campaignId) return done(t("actions.alreadyIn", { name: inv.name }));
    // The switch asks about unsaved edits, says "Now working in …" and moves
    // the tab itself.
    campaignSwitch.switchTo({ id: inv.campaignId, name: inv.name });
    return HANDOFF;
  }

  async function runStart(inv: Extract<Invocation, { action: "start" }>, surface: Surface): Promise<Outcome> {
    let channels: VoiceChannel[] = [];
    let defaultChannelId = "";
    let error: string | null = null;
    let unsupported = false;
    try {
      const res = await read.voiceChannels();
      channels = res.channels;
      defaultChannelId = res.defaultChannelId;
    } catch (err) {
      const connectErr = ConnectError.from(err);
      if (connectErr.code === Code.Unimplemented) unsupported = true;
      else error = connectErr.rawMessage;
    }
    const guildId = await read.guildId();
    // What the GM typed; else what the Session screen's picker shows, while it
    // is on screen (never a channel the GM cannot see instead of the one they
    // can); else what that picker would pre-select; else the only channel.
    const picker = startPick.current;
    const shown = picker && channels.some((c) => c.id === picker.channelId) ? picker.channelId : "";
    const selected =
      inv.channelId ||
      shown ||
      startChannel({ channels, picked: null, lastChannelId: readLastVoiceChannel(guildId), defaultChannelId }) ||
      (channels.length === 1 ? channels[0].id : "");
    const check = discordCheck(
      {
        loading: false,
        error,
        unsupported,
        channelCount: channels.length,
        selectedChannelName: channels.find((c) => c.id === selected)?.name ?? null,
      },
      t,
    );
    if (check.tone === "block") {
      return {
        kind: "refused",
        message: check.detail,
        remedy: { label: t("session.preflightOpenSetup"), run: () => navRef.current.goScreen("configuration") },
      };
    }
    if (channels.length > 0 && selected === "") {
      // The pick is made on the Session screen's pre-flight: the GM is put on
      // its picker when it is on screen, and taken there when it is not.
      if (picker?.focusPicker) picker.focusPicker();
      else if (surface === "palette") navRef.current.goScreen("session");
      return { kind: "refused", code: "pick_channel", message: t("actions.pickVoiceChannel") };
    }
    await controls.start.mutateAsync({ voiceChannelId: selected });
    rememberVoiceChannel(guildId, selected);
    if (surface === "palette") navRef.current.goScreen("session");
    return done(t("actions.sessionStarted"));
  }

  async function runEnd(): Promise<Outcome> {
    // Under a minute a Stop corrects a false start; after it, it ends an
    // evening for a whole table and asks first — as the Stop button does.
    if (stopNeedsConfirm(live.startedMs)) {
      const go = await ask<boolean>((resolve) => setStopAsk({ startedMs: live.startedMs, resolve }), false);
      if (!go) return CANCELLED;
    }
    await controls.stop.mutateAsync({});
    return done(t("actions.sessionEnded"));
  }

  // One generation per session at a time, by the session it is FOR — however
  // it was named (`/recap`, `/recap latest`, an id) and whatever is done with
  // it (shown, read aloud, posted). A second run joins the first; so does a
  // run that finds the recap card's own Generate button already at work.
  function writeRecap(id: string): Promise<Recap> {
    const running = writing.current.get(id);
    if (running) return running;
    const written = recapSettled(queryClient, id)
      // Empty when nothing was under way, or when what was failed: write it.
      .then(() => readRecap(queryClient, id) ?? generateRecap(id))
      .finally(() => writing.current.delete(id));
    writing.current.set(id, written);
    return written;
  }

  async function runRecap(inv: Extract<Invocation, { action: "recap" }>, reporter: Reporter): Promise<Outcome> {
    const sessions = (await read.sessions()).sessions
      .filter(recappable)
      .sort((a, b) => startedAtMs(b) - startedAtMs(a));
    let target: VoiceSession | undefined;
    if (inv.sessionId !== "" && inv.sessionId !== "latest") {
      target = sessions.find((s) => s.id === inv.sessionId);
    } else {
      const onScreen =
        inv.sessionId === "" && navRef.current.screen === "session" ? navRef.current.search.session : undefined;
      target = (onScreen ? sessions.find((s) => s.id === onScreen) : undefined) ?? sessions[0];
    }
    if (!target) return refused(t("actions.errNoRecappable"));
    const id = target.id;

    // A recap already written in this tab is reused; writing one costs
    // allowance and can take a while. Read when the text is needed, not
    // before: one may have arrived while the post dialog was open.
    const cached = readRecap(queryClient, id);
    const text = async () => {
      const held = readRecap(queryClient, id);
      if (held) return held.text;
      reporter.pending(t("actions.recapWriting"));
      return (await writeRecap(id)).text;
    };

    if (inv.delivery === "post") {
      // Posting is public: it always asks first, whatever was typed.
      const stamp = target.startedAt ? formatStamp(timestampDate(target.startedAt), lang) : "";
      const channel = await ask<PostChannel | null>(
        (resolve) => setPostAsk({ stamp, channelId: inv.channelId, cached: cached !== undefined, resolve }),
        null,
      );
      if (!channel) return CANCELLED;
      const recap = await text();
      reporter.pending(t("actions.recapPosting"));
      const res = await postRecap.mutateAsync({ text: recap, channelId: channel.id });
      // The server remembers the channel for the campaign; so does the list
      // this tab holds, so the next post (and the Highlight share dialog,
      // which reads the same entry) starts on it without asking again.
      queryClient.setQueryData<ListShareChannelsResponse>(
        createQueryOptions(SessionService.method.listShareChannels, {}, { transport }).queryKey,
        (prev) => (prev ? { ...prev, lastShareChannelId: channel.id } : prev),
      );
      return done(postedSentence(channel.name, res.messages, t));
    }

    if (inv.delivery === "aloud") {
      const recap = await text();
      try {
        await speakRecap.mutateAsync({ text: recap });
      } catch (err) {
        return errorOutcome(err, "recap", "", t, { voice: true });
      }
      return done(t("actions.recapReading"));
    }

    // "me": the Session screen's recap card shows it — while it is written, too.
    const at = navRef.current;
    if (!(at.screen === "session" && at.search.session === id)) at.goScreen("session", { session: id });
    await text();
    return done(t("actions.recapReady"));
  }

  function runSearch(inv: Extract<Invocation, { action: "search" }>): Outcome {
    if (searchHandler.current) {
      searchHandler.current(inv.query);
    } else {
      // The transcript search lives on the Session screen; it picks the query
      // up when it registers.
      waitingSearch.current = inv.query;
      navRef.current.goScreen("session");
    }
    return HANDOFF;
  }

  async function execute(inv: Invocation, reporter: Reporter, surface: Surface): Promise<Outcome> {
    try {
      switch (inv.action) {
        case "roll":
          return await runRoll(inv);
        case "say":
          return await runSay(inv);
        case "direct":
          return await runDirect(inv);
        case "where":
          return await runWhere(inv);
        case "scene":
          return await runScene(inv);
        case "clip": {
          const res = await clipHighlight.mutateAsync({ seconds: inv.seconds });
          void invalidateMethodQueries(queryClient, SessionService.method.listHighlights);
          return done(t("actions.clipped", { seconds: res.seconds }));
        }
        case "record": {
          if (inv.mode === "start") {
            await startRecording.mutateAsync({});
            return done(t("actions.recordStarted"));
          }
          await stopRecording.mutateAsync({});
          return done(t("actions.recordStopped"));
        }
        case "standin":
          return await runStandIn(inv);
        case "use":
          return runUse(inv);
        case "start":
          return await runStart(inv, surface);
        case "end":
          return await runEnd();
        case "mute":
          await setAgentMute.mutateAsync({ agentId: inv.agentId, muted: inv.muted });
          return done(t(inv.muted ? "actions.muted" : "actions.unmuted", { name: inv.name }));
        case "muteall":
          await setAllMute.mutateAsync({ muted: inv.muted });
          return done(t(inv.muted ? "actions.allMuted" : "actions.allUnmuted"));
        case "recap":
          return await runRecap(inv, reporter);
        case "search":
          return runSearch(inv);
      }
    } catch (err) {
      // A target that is gone means a list this tab holds is stale.
      if (isNotFound(err)) {
        if (inv.action === "where") {
          void invalidateMethodQueries(queryClient, CampaignService.method.listMaps, CampaignService.method.getMapView);
        } else if (inv.action === "scene") {
          void invalidateMethodQueries(queryClient, CampaignService.method.listScenes);
        } else {
          void invalidateMethodQueries(
            queryClient,
            CampaignService.method.getCampaignRoster,
            CampaignService.method.listCharacters,
          );
        }
      }
      const subject = inv.action === "roll" ? inv.expression.trim() : "name" in inv ? inv.name : "";
      return errorOutcome(err, inv.action, subject, t);
    }
  }
  const executeRef = useRef(execute);
  executeRef.current = execute;
  const envRef = useRef(env);
  envRef.current = env;
  const tRef = useRef(t);
  tRef.current = t;

  const run = useCallback<ActionHostApi["run"]>(
    async (inv, reporter, surface) => {
      const settle = (outcome: Outcome) => {
        reporter.settle(outcome);
        return outcome;
      };
      // Checked here, in code, whatever the surface showed: a Table Action that
      // cannot run right now runs nothing.
      const availability = invocationAvailability(actionById(inv.action), inv, envRef.current, tRef.current);
      if (!availability.ok) {
        return settle({ kind: "refused", message: availability.reason, remedy: availability.remedy });
      }
      // One run per key at a time; there is no global lock, so the GM can roll
      // while a recap is being written.
      const key = pendingKey(inv);
      if (pendingRef.current.has(key)) {
        return settle({ kind: "cancelled", message: tRef.current("actions.stillWorking") });
      }
      markPending(key, true);
      let outcome: Outcome;
      try {
        outcome = await executeRef.current(inv, reporter, surface);
      } finally {
        markPending(key, false);
      }
      return settle(outcome);
    },
    [markPending],
  );
  runRef.current = run;

  const openForm = useCallback((form: FormName, prefill?: Prefill) => {
    setFormRequest((prev) => ({ form, prefill: prefill ?? {}, seq: (prev?.seq ?? 0) + 1 }));
  }, []);
  const closeForm = useCallback(() => setFormRequest(null), []);
  const remember = useCallback((line: string) => {
    if (line.trim() === "") return;
    setHistory((prev) => (prev[0] === line ? prev : [line, ...prev.filter((l) => l !== line)].slice(0, HISTORY_MAX)));
  }, []);
  const isPending = useCallback((key: string) => pendingKeys.has(key), [pendingKeys]);
  const lastDirect = useCallback(
    (agentId: string) => (sessionId !== "" && directs.sessionId === sessionId ? directs.records[agentId] : undefined),
    [directs, sessionId],
  );

  const api = useMemo<ActionHostApi>(
    () => ({
      run,
      openForm,
      closeForm,
      formRequest,
      rolls,
      history,
      remember,
      isPending,
      env,
      lastDirect,
      registerSearch,
      registerStartChannel,
    }),
    [
      run,
      openForm,
      closeForm,
      formRequest,
      rolls,
      history,
      remember,
      isPending,
      env,
      lastDirect,
      registerSearch,
      registerStartChannel,
    ],
  );

  const asked = standInAsk?.character;
  return (
    <ActionHostContext.Provider value={api}>
      {children}

      {/* A Stand-in speaks for a player who is away: the table is told, and the
          GM sees what it is told before switching it on — the Voice panel's
          dialog, word for word. */}
      <ConfirmDialog
        open={standInAsk !== null}
        onOpenChange={(open) => {
          if (!open) answerStandIn(false);
        }}
        title={t("session.standinConfirmTitle", { name: asked?.name ?? "" })}
        description={
          <>
            {t("session.standinConfirmDesc")}
            <span className="gx-standin-notice">
              {standInNotice(asked?.name ?? "", asked?.standinConsentBy === "gm")}
            </span>
          </>
        }
        confirmLabel={t("session.standinConfirm")}
        destructive={false}
        onConfirm={() => answerStandIn(true)}
      />

      <ConfirmDialog
        open={stopAsk !== null}
        onOpenChange={(open) => {
          if (!open) answerStop(false);
        }}
        title={t("session.stopConfirmTitle")}
        description={t("session.stopConfirmDesc", {
          duration: formatDuration(stopAsk?.startedMs != null ? Date.now() - stopAsk.startedMs : 0, t),
        })}
        confirmLabel={t("session.stopSession")}
        cancelLabel={t("session.stopConfirmKeep")}
        onConfirm={() => answerStop(true)}
      />

      {postAsk !== null && (
        <Suspense fallback={null}>
          <RecapPostDialog
            open
            stamp={postAsk.stamp}
            typedChannelId={postAsk.channelId}
            cached={postAsk.cached}
            onCancel={() => answerPost(null)}
            onConfirm={(channel) => answerPost(channel)}
          />
        </Suspense>
      )}

      {campaignSwitch.dialog}
    </ActionHostContext.Provider>
  );
}

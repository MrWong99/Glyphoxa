import {
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type KeyboardEvent as ReactKeyboardEvent,
  type ReactNode,
} from "react";
import { useQuery } from "@connectrpc/connect-query";
import { ConnectError, Code } from "@connectrpc/connect";
import { timestampMs } from "@bufbuild/protobuf/wkt";
import { toast } from "sonner";
import { Headphones, Mic, MicOff, Phone, PhoneOff, Square } from "lucide-react";

import {
  PlanningCallActivity,
  PlanningCallState,
  ProviderService,
  SessionService,
  type PlanningCall,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Alert } from "@/components/ui/Alert";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { Dialog, DialogClose } from "@/components/ui/Dialog";
import { Select } from "@/components/ui/Select";
import { Skeleton } from "@/components/ui/Skeleton";
import { Switch } from "@/components/ui/Switch";
import { useI18n, type TFunc } from "@/i18n";
import { VoiceRecorderError } from "@/lib/audioRecorder";
import { BrowserCallStartError } from "@/lib/browserPlanningCall";
import type { BrowserCallActivity, BrowserCallStatus } from "@/lib/browserPlanningCall";
import { formatElapsed, useElapsedSeconds, useLiveSession } from "@/lib/useLiveSession";
import { readLastVoiceChannel, rememberVoiceChannel } from "@/screens/session/lastVoiceChannel";
import { sessionActionErrorMessage } from "@/screens/session/startStopError";
import { startChannel } from "@/screens/session/useSessionControls";

import { planningCallEndCode, planningCallEndMessage } from "./planningCallReason";
import {
  browserCallEndMessage,
  browserCallErrorMessage,
  type BrowserPlanningCallView,
} from "./useBrowserPlanningCall";
import type { PlanningCallView } from "./usePlanningCall";

// The Planning Call bar (ADR-0074, ADR-0079) sits between the Planning panel's
// messages and its composer: the way into a voice conversation with the Butler
// about the open planning conversation — either 1-to-1 right in this browser
// tab (default, zero Discord setup required) or in a linked Discord voice
// channel — and that call's live state while it runs.
//
//   idle       "Talk to the Butler" opens a dialog: browser mic (default) or
//              linked Discord voice channel.
//   here       the call runs on the open conversation: live state, mic meter,
//              mute/interrupt/end controls (browser) or channel status (Discord).
//   elsewhere  it runs on another conversation or campaign (a Tenant has one
//              voice presence): a notice, and End call.
//   ended      it ended on this conversation a few minutes ago: one line that
//              says why, until the GM dismisses it.
//
// The bar is the Game Master's. A Campaign Guest never sees it, nor does a
// deployment that cannot run a call (usePlanningCall's `available`), and then
// it reads nothing either: the voice-channel list and the live-session signal
// are GM-only reads.

/** How long an ended call's line stays; the server drops the call after the same ten minutes. */
const ENDED_CALL_SHOWN_MS = 10 * 60 * 1000;

// The id of the ended call whose line the GM dismissed, kept for the tab so a
// visit to another view does not bring the line back.
const DISMISSED_KEY = "gx-planning-call-dismissed";

function readDismissed(): string {
  try {
    return window.sessionStorage.getItem(DISMISSED_KEY) ?? "";
  } catch {
    return "";
  }
}

function writeDismissed(callId: string): void {
  try {
    window.sessionStorage.setItem(DISMISSED_KEY, callId);
  } catch {
    // Unavailable storage: the dismissal lasts as long as the panel does.
  }
}

/** True when a server-reported PlanningCall is a browser call (not tied to a Discord channel). */
function isRemoteBrowserCall(call: PlanningCall): boolean {
  return call.voiceChannelId === "" || call.voiceChannelId === "browser";
}

type BarProps = {
  campaignId: string;
  /** The open conversation; null while a new one is being composed. */
  threadId: string | null;
  planning: PlanningCallView;
  browserCall: BrowserPlanningCallView;
  /** A typed exchange is in flight in this campaign: a call would talk over it. */
  busy: boolean;
  /** The id the "sending is paused" hint carries, so Send can point at it. */
  pausedHintId: string;
  /** The open conversation's id, creating the conversation first when there is none; null when that failed. */
  ensureThread: () => Promise<string | null>;
};

export function PlanningCallBar(props: BarProps) {
  if (!props.planning.available) return null;
  return <CallBar {...props} />;
}

function CallBar({
  campaignId,
  threadId,
  planning,
  browserCall,
  busy,
  pausedHintId,
  ensureThread,
}: BarProps) {
  const { t } = useI18n();
  const { call, running, activity, stop } = planning;
  const { liveAnywhere } = useLiveSession();
  const blockedHintId = useId();
  const [dialogOpen, setDialogOpen] = useState(false);
  const [dismissedId, setDismissedId] = useState(readDismissed);

  // The linked guild's voice channels: optional Discord transport choices and
  // the name of the channel a running Discord call sits in. retry:false: a
  // precondition (no linked server, no Bot token) fails once without blocking
  // browser calls.
  const channelsQ = useQuery(SessionService.method.listSessionVoiceChannels, {}, { retry: false });
  const channels = useMemo(() => channelsQ.data?.channels ?? [], [channelsQ.data]);

  const endCall = () =>
    stop.mutate(
      { campaignId },
      {
        onError: (err) =>
          toast.error(t("chat.callStopError", { message: sessionActionErrorMessage(err, t) })),
      },
    );

  const browserCallHere =
    browserCall.running &&
    browserCall.campaignId === campaignId &&
    browserCall.threadId === threadId;

  // Press `M` to toggle mute while an in-browser call runs on this thread
  // (ignoring keystrokes inside inputs, textareas, selects, editable areas,
  // or open dialogs/menus).
  useEffect(() => {
    if (!browserCallHere) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.defaultPrevented || e.isComposing || e.keyCode === 229) return;
      if (e.ctrlKey || e.metaKey || e.altKey || e.repeat) return;
      if (e.key.toLowerCase() !== "m") return;
      if (document.querySelector('[role="dialog"],[role="alertdialog"],[role="menu"]')) return;
      if (
        e.target instanceof Element &&
        e.target.closest('input, textarea, select, [contenteditable]:not([contenteditable="false"])') !==
          null
      ) {
        return;
      }
      e.preventDefault();
      browserCall.toggleMute();
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [browserCallHere, browserCall]);

  // A call that has just been started from the dialog: the button that opened
  // the dialog is gone, so keyboard focus moves on to End call instead of
  // falling to <body>.
  const stopRef = useRef<HTMLButtonElement | null>(null);
  const focusStopNext = useRef(false);
  useEffect(() => {
    if (!focusStopNext.current || !stopRef.current) return;
    focusStopNext.current = false;
    stopRef.current.focus();
  });

  let bar: ReactNode;
  if (browserCall.running && !browserCallHere) {
    bar = (
      <p className="gx-planning__elsewhere" role="status" data-guide-target="planning.call">
        <span>
          {t(
            browserCall.campaignId === campaignId
              ? "chat.callElsewhere"
              : "chat.callElsewhereCampaign",
          )}
        </span>
        <Button
          ref={stopRef}
          variant="ghost"
          size="sm"
          iconStart={<PhoneOff size={14} />}
          loading={browserCall.status === "ending"}
          onClick={() => browserCall.stop()}
        >
          {t("chat.callStop")}
        </Button>
      </p>
    );
  } else if (browserCallHere) {
    const butlerDisplay = browserCall.butlerName || t("chat.roleAssistant");
    const pillState = browserCallPillState(browserCall.status, browserCall.activity);
    const pillLabel = browserCallPillLabel(pillState, t);
    const effectiveLevel = browserCall.muted ? 0 : browserCall.micLevel;
    bar = (
      <div className="gx-planning__call" data-guide-target="planning.call">
        <div className="gx-planning__call-main gx-planning__call-browser">
          <div className="gx-planning__call-identity">
            <Badge variant="live" dot pulse={browserCall.status === "active"}>
              {t("voice.browserCallBadge")}
            </Badge>
            <span className="gx-planning__call-butler">{butlerDisplay}</span>
            <span
              className="gx-planning__call-pill"
              data-state={pillState}
              role="status"
              aria-live="polite"
            >
              {pillLabel}
            </span>
          </div>

          <div className="gx-planning__call-telemetry">
            <span
              className="gx-planning__call-meter"
              data-muted={browserCall.muted ? "true" : undefined}
              role="meter"
              aria-label={t("voice.browserCallMicLevelAria")}
              aria-valuemin={0}
              aria-valuemax={100}
              aria-valuenow={Math.round(effectiveLevel * 100)}
              style={{ "--gx-mic-level": effectiveLevel } as CSSProperties}
            >
              <span className="gx-planning__call-meter-fill" aria-hidden="true" />
            </span>
            <CallDuration startedMs={browserCall.startedMs} />
          </div>

          <div className="gx-planning__call-actions">
            <Button
              type="button"
              variant={browserCall.muted ? "danger" : "secondary"}
              size="sm"
              iconStart={browserCall.muted ? <MicOff size={14} /> : <Mic size={14} />}
              aria-pressed={browserCall.muted}
              aria-label={
                browserCall.muted
                  ? t("voice.browserCallUnmuteAria")
                  : t("voice.browserCallMuteAria")
              }
              onClick={() => browserCall.toggleMute()}
            >
              {browserCall.muted ? t("voice.browserCallUnmute") : t("voice.browserCallMute")}
            </Button>
            {browserCall.activity === "answering" && (
              <Button
                type="button"
                variant="secondary"
                size="sm"
                iconStart={<Square size={14} />}
                aria-label={t("voice.browserCallInterruptAria")}
                onClick={() => browserCall.bargeIn()}
              >
                {t("voice.browserCallInterrupt")}
              </Button>
            )}
            <Button
              ref={stopRef}
              type="button"
              variant="secondary"
              size="sm"
              iconStart={<PhoneOff size={14} />}
              loading={browserCall.status === "ending"}
              onClick={() => browserCall.stop()}
            >
              {t("chat.callStop")}
            </Button>
          </div>
        </div>
        {browserCall.lastTranscript && browserCall.lastTranscript.text.trim() !== "" && (
          <p className="gx-planning__call-transcript" aria-live="polite">
            <span className="gx-planning__call-transcript-role">
              {browserCall.lastTranscript.role === "user" ? t("chat.roleUser") : butlerDisplay}:
            </span>{" "}
            <span>{browserCall.lastTranscript.text}</span>
          </p>
        )}
        <p className="gx-field__hint gx-planning__call-note">
          <span id={pausedHintId}>{t("chat.callTypingPaused")}</span>
        </p>
      </div>
    );
  } else if (call && running && !(call.campaignId === campaignId && call.threadId === threadId)) {
    bar = (
      <p className="gx-planning__elsewhere" role="status" data-guide-target="planning.call">
        <span>
          {t(call.campaignId === campaignId ? "chat.callElsewhere" : "chat.callElsewhereCampaign")}
        </span>
        <Button
          ref={stopRef}
          variant="ghost"
          size="sm"
          iconStart={<PhoneOff size={14} />}
          loading={stop.isPending}
          onClick={endCall}
        >
          {t("chat.callStop")}
        </Button>
      </p>
    );
  } else if (call && running) {
    const remoteBrowser = isRemoteBrowserCall(call);
    const channel =
      channels.find((c) => c.id === call.voiceChannelId)?.name || t("chat.callChannelFallback");
    const label = activityLabel(activity, t);
    const statusSentence = remoteBrowser
      ? call.state === PlanningCallState.CONNECTING
        ? t("voice.browserCallRemoteConnecting")
        : t("voice.browserCallRemoteLive")
      : callStateText(call, channel, t);
    bar = (
      <div className="gx-planning__call" data-guide-target="planning.call">
        <div className="gx-planning__call-main">
          <Badge variant="live" dot pulse={call.state === PlanningCallState.LIVE}>
            {remoteBrowser ? t("voice.browserCallBadge") : t("chat.callBadge")}
          </Badge>
          {/* The connecting, waiting and live transitions are announced: their
              sentence sits in a status region that is there for as long as the
              call runs and changes with nothing else. The "thinking" and
              "answering" labels flip with every exchange, and a screen reader
              speaking them would talk over the Butler's answer, so they sit
              next to the region and only take its place on screen. */}
          <span
            className={label === null ? "gx-planning__call-state" : "gx-visually-hidden"}
            role="status"
          >
            {statusSentence}
          </span>
          {label !== null && <span className="gx-planning__call-state">{label}</span>}
          <Button
            ref={stopRef}
            variant="secondary"
            size="sm"
            iconStart={<PhoneOff size={14} />}
            loading={stop.isPending}
            onClick={endCall}
          >
            {t("chat.callStop")}
          </Button>
        </div>
        <p className="gx-field__hint gx-planning__call-note">
          <span id={pausedHintId}>{t("chat.callTypingPaused")}</span>
          {!remoteBrowser && call.openToAll && <span> {t("chat.callLiveOpen")}</span>}
        </p>
      </div>
    );
  } else {
    // Nothing runs. A call that ended on this conversation recently says why,
    // above the way to start the next one.
    const localError = !dialogOpen ? browserCall.error : null;
    const localEnded =
      browserCall.ended && browserCall.ended.threadId === threadId ? browserCall.ended : null;
    const remoteEnded =
      !localEnded && call && endedHere(call, campaignId, threadId) && call.id !== dismissedId
        ? call
        : null;
    const blockedHint = liveAnywhere
      ? t("chat.callSessionLive")
      : busy
        ? t("chat.callWaitReply")
        : null;
    bar = (
      <div className="gx-planning__call" data-guide-target="planning.call">
        {localError && (
          <Alert tone="danger" role="alert" onDismiss={() => browserCall.dismissNotice()}>
            {browserCallErrorMessage(localError, t)}
          </Alert>
        )}
        {localEnded && (
          <Alert
            tone={planningCallEndCode(localEnded.reason) === "stopped" ? "info" : "warning"}
            role="status"
            onDismiss={() => browserCall.dismissNotice()}
          >
            {browserCallEndMessage(localEnded, t)}
          </Alert>
        )}
        {remoteEnded && (
          <Alert
            // An end the call came to by itself is a warning to the eye. It is
            // read out at the next pause all the same: the panel remounts on
            // every return to this view, and an interrupting alert would
            // repeat itself each time until dismissed.
            tone={planningCallEndCode(remoteEnded.endReason) === "stopped" ? "info" : "warning"}
            role="status"
            onDismiss={() => {
              writeDismissed(remoteEnded.id);
              setDismissedId(remoteEnded.id);
            }}
          >
            {planningCallEndMessage(remoteEnded.endReason, t)}
          </Alert>
        )}
        <div className="gx-planning__call-idle">
          <Button
            variant="secondary"
            size="sm"
            iconStart={<Phone size={14} />}
            aria-haspopup="dialog"
            aria-describedby={blockedHint ? blockedHintId : undefined}
            disabled={blockedHint !== null}
            onClick={() => setDialogOpen(true)}
          >
            {t("chat.callStart")}
          </Button>
          {blockedHint && (
            <span className="gx-field__hint" id={blockedHintId}>
              {blockedHint}
            </span>
          )}
        </div>
      </div>
    );
  }

  return (
    <>
      {bar}
      {dialogOpen && (
        <StartCallDialog
          campaignId={campaignId}
          planning={planning}
          browserCall={browserCall}
          channels={channels}
          channelsLoading={channelsQ.isLoading}
          channelsError={channelsQ.error}
          defaultChannelId={channelsQ.data?.defaultChannelId ?? ""}
          ensureThread={ensureThread}
          onStarted={() => {
            focusStopNext.current = true;
            setDialogOpen(false);
          }}
          onClose={() => {
            if (!browserCall.running && browserCall.error) browserCall.dismissNotice();
            setDialogOpen(false);
          }}
        />
      )}
    </>
  );
}

function CallDuration({ startedMs }: { startedMs: number | null }) {
  const { t } = useI18n();
  const elapsed = useElapsedSeconds(startedMs);
  const formatted = formatElapsed(elapsed);
  return (
    <span
      className="gx-planning__call-timer"
      aria-label={t("voice.browserCallElapsedAria", { duration: formatted })}
    >
      {formatted}
    </span>
  );
}

type BrowserPillState = "connecting" | "ending" | BrowserCallActivity;

function browserCallPillState(
  status: BrowserCallStatus,
  activity: BrowserCallActivity,
): BrowserPillState {
  if (status === "connecting") return "connecting";
  if (status === "ending") return "ending";
  return activity;
}

function browserCallPillLabel(state: BrowserPillState, t: TFunc): string {
  switch (state) {
    case "connecting":
      return t("voice.browserCallStateConnecting");
    case "listening":
      return t("voice.browserCallStateListening");
    case "thinking":
      return t("voice.browserCallStateThinking");
    case "answering":
      return t("voice.browserCallStateAnswering");
    case "ending":
      return t("voice.browserCallStateEnding");
    case "idle":
      return t("voice.browserCallStateIdle");
  }
}

// endedHere reports a call that ended on the open conversation recently enough
// to still be worth a line.
function endedHere(call: PlanningCall, campaignId: string, threadId: string | null): boolean {
  if (call.state !== PlanningCallState.ENDED) return false;
  if (call.campaignId !== campaignId || call.threadId !== threadId) return false;
  return !call.endedAt || Date.now() - Number(timestampMs(call.endedAt)) < ENDED_CALL_SHOWN_MS;
}

// callStateText is the one sentence that says which state a running call is
// in, and where. It follows the call's state and the channel and nothing else:
// it is what the bar's status region reads out.
function callStateText(call: PlanningCall, channel: string, t: TFunc): string {
  switch (call.state) {
    case PlanningCallState.CONNECTING:
      return t("chat.callConnecting", { channel });
    case PlanningCallState.WAITING:
      return t(call.openToAll ? "chat.callWaitingAnyone" : "chat.callWaitingGm", { channel });
    default:
      return t("chat.callLive", { channel });
  }
}

// activityLabel is what the Butler is doing in a live call right now, or null
// when it is doing nothing. Thinking is silence in the channel until the first
// sentence of the answer; answering is the Butler talking there. `activity` is
// usePlanningCall's: it is idle unless the call is live.
function activityLabel(activity: PlanningCallActivity, t: TFunc): string | null {
  if (activity === PlanningCallActivity.THINKING) return t("chat.callThinking");
  if (activity === PlanningCallActivity.ANSWERING) return t("chat.callAnswering");
  return null;
}

type CallTransport = "browser" | "discord";

// StartCallDialog lets the GM start either a 1-to-1 browser call (default,
// works with zero Discord setup) or a Discord voice-channel call when a Discord
// guild is linked. Mounted per opening so each opening is a fresh form.
function StartCallDialog({
  campaignId,
  planning,
  browserCall,
  channels,
  channelsLoading,
  channelsError,
  defaultChannelId,
  ensureThread,
  onStarted,
  onClose,
}: {
  campaignId: string;
  planning: PlanningCallView;
  browserCall: BrowserPlanningCallView;
  channels: readonly { id: string; name: string }[];
  channelsLoading: boolean;
  channelsError: unknown;
  defaultChannelId: string;
  ensureThread: () => Promise<string | null>;
  /** The call was started: the dialog closes and focus moves on to End call. */
  onStarted: () => void;
  onClose: () => void;
}) {
  const { t } = useI18n();
  const openHintId = useId();
  const [transport, setTransport] = useState<CallTransport>("browser");
  const [picked, setPicked] = useState<string | null>(null);
  const [openToAll, setOpenToAll] = useState(false);
  const [starting, setStarting] = useState(false);
  const [startError, setStartError] = useState<string | null>(null);

  // The channel a Discord call joins, by the Session screen's own precedence:
  // picked → last channel remembered per Discord server in this browser →
  // Tenant's Default Voice Channel → none.
  const guildId =
    useQuery(ProviderService.method.listProviderConfigs, {}, { retry: false }).data?.guildId ?? "";
  const lastChannelId = useMemo(() => readLastVoiceChannel(guildId, "planning"), [guildId]);
  const selectedChannelId = startChannel({ channels, picked, lastChannelId, defaultChannelId });
  // Only a loaded, non-empty list can demand a pick: silently joining whichever
  // channel Discord lists first would put the Bot in the wrong room.
  const channelPickNeeded = channels.length > 0 && selectedChannelId === "";
  // A server without the channel list (CodeUnimplemented) is not an error to
  // show: the start then names no channel and the server answers for itself.
  const listError =
    channelsError != null && ConnectError.from(channelsError).code !== Code.Unimplemented
      ? ConnectError.from(channelsError).rawMessage
      : null;

  // Discord transport is available whenever a Discord guild is linked, voice
  // channels are present, or the channel query is still loading. When no
  // Discord server is linked, Browser mode remains immediately ready.
  const discordAvailable =
    channelsLoading ||
    guildId !== "" ||
    channels.length > 0 ||
    (channelsError != null && ConnectError.from(channelsError).code === Code.Unimplemented);

  const selectTransport = (next: CallTransport) => {
    if (starting) return;
    if (next === "discord" && !discordAvailable) return;
    setStartError(null);
    setTransport(next);
  };

  const onTransportKeyDown = (e: ReactKeyboardEvent<HTMLDivElement>) => {
    if (e.key === "ArrowRight" || e.key === "ArrowDown") {
      if (transport === "browser" && discordAvailable) {
        e.preventDefault();
        selectTransport("discord");
      }
    } else if (e.key === "ArrowLeft" || e.key === "ArrowUp") {
      if (transport === "discord") {
        e.preventDefault();
        selectTransport("browser");
      }
    }
  };

  const begin = async () => {
    if (starting) return;
    setStarting(true);
    setStartError(null);
    try {
      // A conversation not yet started is created first, the way its first
      // message would create it: the call needs a conversation to answer.
      const threadId = await ensureThread();
      if (threadId === null) return; // the create's own toast already spoke
      if (transport === "browser") {
        await browserCall.start(threadId);
        onStarted();
        return;
      }
      await planning.start.mutateAsync({
        campaignId,
        threadId,
        voiceChannelId: selectedChannelId,
        openToAll,
      });
      // Only a start that worked is worth remembering the channel of.
      rememberVoiceChannel(guildId, selectedChannelId, "planning");
      onStarted();
    } catch (err) {
      if (transport === "browser") {
        if (err instanceof BrowserCallStartError) {
          setStartError(browserCallErrorMessage(err.callError, t));
        } else if (err instanceof VoiceRecorderError) {
          setStartError(browserCallErrorMessage({ code: err.code, message: err.message }, t));
        } else {
          setStartError(
            browserCallErrorMessage(
              { code: "server_error", message: err instanceof Error ? err.message : String(err) },
              t,
            ),
          );
        }
      } else {
        setStartError(sessionActionErrorMessage(err, t));
      }
    } finally {
      setStarting(false);
    }
  };

  const confirmDisabled =
    transport === "discord" && (channelsLoading || channelPickNeeded || listError !== null);

  return (
    <Dialog
      open
      // While the start is on its way the call is as good as running: Cancel
      // and Escape wait for the answer.
      onOpenChange={(next) => {
        if (!next && !starting) onClose();
      }}
      size="sm"
      title={t("chat.callDialogTitle")}
      description={t("chat.callDialogBody")}
      footer={
        <>
          <DialogClose>
            <Button type="button" variant="ghost" disabled={starting}>
              {t("common.cancel")}
            </Button>
          </DialogClose>
          <Button
            iconStart={transport === "browser" ? <Mic size={15} /> : <Phone size={15} />}
            loading={starting}
            disabled={confirmDisabled}
            onClick={() => void begin()}
          >
            {t("chat.callStartConfirm")}
          </Button>
        </>
      }
    >
      <div className="gx-planning__call-form">
        <div
          className="gx-planning__transport-group"
          role="radiogroup"
          aria-label={t("voice.browserCallTransportLabel")}
          onKeyDown={onTransportKeyDown}
        >
          <button
            type="button"
            role="radio"
            aria-checked={transport === "browser"}
            className="gx-planning__transport-option"
            disabled={starting}
            onClick={() => selectTransport("browser")}
          >
            <span className="gx-planning__transport-head">
              <Mic size={15} aria-hidden="true" />
              <span className="gx-planning__transport-title">
                {t("voice.browserCallOptionBrowser")}
              </span>
            </span>
            <span className="gx-planning__transport-hint">
              {t("voice.browserCallOptionBrowserHint")}
            </span>
          </button>

          <button
            type="button"
            role="radio"
            aria-checked={transport === "discord"}
            className="gx-planning__transport-option"
            disabled={starting || !discordAvailable}
            onClick={() => selectTransport("discord")}
          >
            <span className="gx-planning__transport-head">
              <Headphones size={15} aria-hidden="true" />
              <span className="gx-planning__transport-title">
                {t("voice.browserCallOptionDiscord")}
              </span>
            </span>
            <span className="gx-planning__transport-hint">
              {discordAvailable
                ? t("voice.browserCallOptionDiscordHint")
                : t("voice.browserCallOptionDiscordUnlinked")}
            </span>
          </button>
        </div>

        {transport === "browser" ? (
          <p className="gx-field__hint gx-planning__call-note">
            {t("voice.browserCallDialogHint")}
          </p>
        ) : (
          <>
            {listError !== null ? (
              <Alert tone="warning">{t("chat.callChannelsError", { message: listError })}</Alert>
            ) : channelsLoading ? (
              <Skeleton lines={1} />
            ) : (
              channels.length > 0 && (
                <Select
                  label={t("session.voiceChannel")}
                  placeholder={t("session.voiceChannelPlaceholder")}
                  options={channels.map((c) => ({ value: c.id, label: c.name }))}
                  value={selectedChannelId}
                  onValueChange={setPicked}
                  disabled={starting}
                />
              )
            )}
            <div className="gx-planning__call-open">
              <Switch
                label={t("chat.callOpenToAll")}
                checked={openToAll}
                onCheckedChange={setOpenToAll}
                aria-describedby={openHintId}
                disabled={starting}
              />
              <span className="gx-field__hint" id={openHintId}>
                {t("chat.callOpenToAllHint")}
              </span>
            </div>
          </>
        )}

        {startError !== null && (
          <Alert tone="danger">{t("chat.callStartError", { message: startError })}</Alert>
        )}
      </div>
    </Dialog>
  );
}

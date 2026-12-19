import { useEffect, useId, useMemo, useRef, useState, type ReactNode } from "react";
import { useQuery } from "@connectrpc/connect-query";
import { ConnectError, Code } from "@connectrpc/connect";
import { timestampMs } from "@bufbuild/protobuf/wkt";
import { toast } from "sonner";
import { Phone, PhoneOff } from "lucide-react";

import {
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
import { useLiveSession } from "@/lib/useLiveSession";
import { readLastVoiceChannel, rememberVoiceChannel } from "@/screens/session/lastVoiceChannel";
import { sessionActionErrorMessage } from "@/screens/session/startStopError";
import { startChannel } from "@/screens/session/useSessionControls";

import { planningCallEndCode, planningCallEndMessage } from "./planningCallReason";
import type { PlanningCallView } from "./usePlanningCall";

// The Planning Call bar (ADR-0074) sits between the Planning panel's messages
// and its composer: the way into a voice conversation with the Butler about
// the open planning conversation, and that call's state while it runs.
//
//   idle       "Talk to the Butler" opens a dialog: which voice channel to
//              join, and whether everyone in it is heard or only the GM.
//   here       the call runs on the open conversation: what it is doing, in
//              which channel, and End call.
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

type BarProps = {
  campaignId: string;
  /** The open conversation; null while a new one is being composed. */
  threadId: string | null;
  planning: PlanningCallView;
  /** The role of the open conversation's last message, if it has one. */
  lastRole: string | undefined;
  /** When that last message was stored (epoch ms), if known. */
  lastAt?: number;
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

function CallBar({ campaignId, threadId, planning, lastRole, lastAt, busy, pausedHintId, ensureThread }: BarProps) {
  const { t } = useI18n();
  const { call, running, stop } = planning;
  const answerDue = useAnswerDue(lastRole, lastAt);
  const { liveAnywhere } = useLiveSession();
  const blockedHintId = useId();
  const [dialogOpen, setDialogOpen] = useState(false);
  const [dismissedId, setDismissedId] = useState(readDismissed);

  // The linked guild's voice channels: the dialog's choices, and the name of
  // the channel a running call sits in. retry:false: a precondition (no linked
  // server, no Bot token) fails once and is shown in the dialog.
  const channelsQ = useQuery(SessionService.method.listSessionVoiceChannels, {}, { retry: false });
  const channels = useMemo(() => channelsQ.data?.channels ?? [], [channelsQ.data]);

  const endCall = () =>
    stop.mutate(
      { campaignId },
      { onError: (err) => toast.error(t("chat.callStopError", { message: sessionActionErrorMessage(err, t) })) },
    );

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
  if (call && running && !(call.campaignId === campaignId && call.threadId === threadId)) {
    bar = (
      <p className="gx-planning__elsewhere" role="status">
        <span>{t(call.campaignId === campaignId ? "chat.callElsewhere" : "chat.callElsewhereCampaign")}</span>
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
    const channel = channels.find((c) => c.id === call.voiceChannelId)?.name || t("chat.callChannelFallback");
    // The conversation ends on a spoken question: the Butler is working on its
    // answer, which is silence in the channel until the first sentence.
    const thinking = call.state === PlanningCallState.LIVE && answerDue;
    bar = (
      <div className="gx-planning__call">
        <div className="gx-planning__call-main">
          <Badge variant="live" dot pulse={call.state === PlanningCallState.LIVE}>
            {t("chat.callBadge")}
          </Badge>
          {/* The connecting, waiting and live transitions are announced. The
              "thinking" line flips with every exchange, and a screen reader
              speaking it would talk over the Butler's answer in Discord. */}
          <span className="gx-planning__call-state" role={thinking ? undefined : "status"}>
            {callStateText(call, thinking, channel, t)}
          </span>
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
          {call.openToAll && <span> {t("chat.callLiveOpen")}</span>}
        </p>
      </div>
    );
  } else {
    // Nothing runs. A call that ended on this conversation a few minutes ago
    // says why, above the way to start the next one.
    const ended = call && endedHere(call, campaignId, threadId) && call.id !== dismissedId ? call : null;
    const blockedHint = liveAnywhere ? t("chat.callSessionLive") : busy ? t("chat.callWaitReply") : null;
    bar = (
      <div className="gx-planning__call">
        {ended && (
          <Alert
            // An end the call came to by itself is a warning to the eye. It is
            // read out at the next pause all the same: the panel remounts on
            // every return to this view, and an interrupting alert would
            // repeat itself each time until dismissed.
            tone={planningCallEndCode(ended.endReason) === "stopped" ? "info" : "warning"}
            role="status"
            onDismiss={() => {
              writeDismissed(ended.id);
              setDismissedId(ended.id);
            }}
          >
            {planningCallEndMessage(ended.endReason, t)}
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
          channels={channels}
          channelsLoading={channelsQ.isLoading}
          channelsError={channelsQ.error}
          defaultChannelId={channelsQ.data?.defaultChannelId ?? ""}
          ensureThread={ensureThread}
          onStarted={() => {
            focusStopNext.current = true;
            setDialogOpen(false);
          }}
          onClose={() => setDialogOpen(false)}
        />
      )}
    </>
  );
}

// endedHere reports a call that ended on the open conversation recently enough
// to still be worth a line.
function endedHere(call: PlanningCall, campaignId: string, threadId: string | null): boolean {
  if (call.state !== PlanningCallState.ENDED) return false;
  if (call.campaignId !== campaignId || call.threadId !== threadId) return false;
  return !call.endedAt || Date.now() - Number(timestampMs(call.endedAt)) < ENDED_CALL_SHOWN_MS;
}

// THINKING_SHOWN_MS is how long a spoken question may stay the conversation's
// last row and still read as "the Butler is thinking". An exchange that failed
// or was cut leaves the question last for good (the next one answers it), and
// the bar must not claim work that has stopped. Answers begin within seconds;
// one with several tool rounds is stored well inside this bound.
export const THINKING_SHOWN_MS = 90_000;

// useAnswerDue reports whether the conversation ends on a question recent
// enough that its answer is still to be expected, and re-renders when that
// stops being so (the thread poll does not re-render on unchanged rows).
function useAnswerDue(lastRole: string | undefined, lastAt: number | undefined): boolean {
  const [, setTick] = useState(0);
  const asked = lastRole === "user";
  useEffect(() => {
    if (!asked || lastAt === undefined) return;
    const left = lastAt + THINKING_SHOWN_MS - Date.now();
    if (left <= 0) return;
    const id = window.setTimeout(() => setTick((n) => n + 1), left + 50);
    return () => window.clearTimeout(id);
  }, [asked, lastAt]);
  // A row without a readable time is taken as fresh: saying "thinking" a
  // little too long beats never saying it.
  return asked && (lastAt === undefined || Date.now() - lastAt < THINKING_SHOWN_MS);
}

// callStateText is the one sentence that says what a running call is doing.
function callStateText(call: PlanningCall, thinking: boolean, channel: string, t: TFunc): string {
  switch (call.state) {
    case PlanningCallState.CONNECTING:
      return t("chat.callConnecting", { channel });
    case PlanningCallState.WAITING:
      return t(call.openToAll ? "chat.callWaitingAnyone" : "chat.callWaitingGm", { channel });
    default:
      return thinking ? t("chat.callThinking") : t("chat.callLive", { channel });
  }
}

// StartCallDialog asks the two things a call needs: the voice channel to join
// and who is heard. It is mounted per opening, so every opening is a fresh
// form — in particular "everyone is heard" is off again each time.
function StartCallDialog({
  campaignId,
  planning,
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
  const [picked, setPicked] = useState<string | null>(null);
  const [openToAll, setOpenToAll] = useState(false);
  const [starting, setStarting] = useState(false);
  const [startError, setStartError] = useState<string | null>(null);

  // The channel a call joins, by the Session screen's own precedence: picked →
  // the channel a call last started in (remembered per Discord server in this
  // browser, apart from the session's) → the Tenant's Default Voice Channel →
  // none. The guild id that
  // keys the memory rides the provider config read the panel already issues.
  const guildId = useQuery(ProviderService.method.listProviderConfigs, {}, { retry: false }).data?.guildId ?? "";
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

  const begin = async () => {
    if (starting) return;
    setStarting(true);
    setStartError(null);
    try {
      // A conversation not yet started is created first, the way its first
      // message would create it: the call needs a conversation to answer.
      const threadId = await ensureThread();
      if (threadId === null) return; // the create's own toast already spoke
      await planning.start.mutateAsync({ campaignId, threadId, voiceChannelId: selectedChannelId, openToAll });
      // Only a start that worked is worth remembering the channel of.
      rememberVoiceChannel(guildId, selectedChannelId, "planning");
      onStarted();
    } catch (err) {
      setStartError(sessionActionErrorMessage(err, t));
    } finally {
      setStarting(false);
    }
  };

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
            iconStart={<Phone size={15} />}
            loading={starting}
            disabled={channelsLoading || channelPickNeeded || listError !== null}
            onClick={() => void begin()}
          >
            {t("chat.callStartConfirm")}
          </Button>
        </>
      }
    >
      <div className="gx-planning__call-form">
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
              value={selectedChannelId || undefined}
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
        {startError !== null && <Alert tone="danger">{t("chat.callStartError", { message: startError })}</Alert>}
      </div>
    </Dialog>
  );
}

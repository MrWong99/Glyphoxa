import { type ReactNode } from "react";
import { useMutation } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { AppWindow, ArrowRightLeft, Compass, Play, Square, SquareTerminal, type LucideIcon } from "lucide-react";

import { SessionService } from "@gen/glyphoxa/management/v1/management_pb";
import { campaignDestination, SCREEN_DESTINATIONS } from "@/app/destinations";
import { useCampaignSwitch } from "@/components/useCampaignSwitch";
import { Button } from "@/components/ui/Button";
import { useI18n, type MessageKey, type TFunc } from "@/i18n";
import { errorMessage } from "@/lib/connectError";
import { invalidateMethodQueries } from "@/lib/queryClient";
import { sessionActionErrorMessage } from "@/screens/session/startStopError";
import { cardAllowed, resolveDestination, uiActionAllowed, type AssistantViewer, type Destination } from "./assistantPolicy";
import { setCardState, type CardEntry } from "./assistantStore";
import type { ActionCardKind, UIAction } from "./assistantTypes";

// The App Assistant's 1-click action cards (ADR-0080). The assistant never
// acts on the GM's behalf: it PROPOSES — "start the session in #openclaw" —
// and this card shows exactly what would happen, with one button that does
// it through the same RPC the screen's own button calls. Starting, stopping
// and switching run once (the card remembers it did); going somewhere,
// opening something or prefilling a Table Action can be repeated.
//
// The card re-checks itself on every render (cardAllowed): a GM-only card is
// never drawn for a Campaign Guest, whatever the stream said.

export type CardHandlers = {
  navigate: (dest: Destination) => void;
  openUi: (action: UIAction) => void;
  openPalette: (line?: string) => void;
};

const ICONS: Record<ActionCardKind, LucideIcon> = {
  start_session: Play,
  stop_session: Square,
  switch_campaign: ArrowRightLeft,
  navigate: Compass,
  open_ui: AppWindow,
  run_table_action: SquareTerminal,
};

const UI_LABELS: Record<UIAction, MessageKey> = {
  command_palette: "assistant.uiCommandPalette",
  appearance: "assistant.uiAppearance",
  new_campaign: "assistant.uiNewCampaign",
  new_npc: "assistant.uiNewNpc",
};

/** What a destination is called, the way the sidebar calls it. */
export function destinationLabel(dest: Destination, t: TFunc, guest: boolean): string {
  if (dest.screen === "campaign") return t(campaignDestination(dest.view).label);
  const d = SCREEN_DESTINATIONS.find((s) => s.screen === dest.screen);
  if (!d) return dest.screen;
  return t(guest && d.guestLabel ? d.guestLabel : d.label);
}

export function AssistantActionCard({
  messageId,
  entry,
  viewer,
  currentCampaignId,
  currentCampaignName,
  currentScreen,
  handlers,
}: {
  messageId: string;
  entry: CardEntry;
  viewer: AssistantViewer;
  currentCampaignId?: string;
  currentCampaignName?: string;
  currentScreen?: string;
  handlers: CardHandlers;
}) {
  if (!cardAllowed(entry.card, viewer, currentCampaignId)) return null;
  return (
    <CardBody
      messageId={messageId}
      entry={entry}
      viewer={viewer}
      currentCampaignId={currentCampaignId}
      currentCampaignName={currentCampaignName}
      currentScreen={currentScreen}
      handlers={handlers}
    />
  );
}

function CardBody({
  messageId,
  entry,
  viewer,
  currentCampaignId,
  currentCampaignName,
  currentScreen,
  handlers,
}: {
  messageId: string;
  entry: CardEntry;
  viewer: AssistantViewer;
  currentCampaignId?: string;
  currentCampaignName?: string;
  currentScreen?: string;
  handlers: CardHandlers;
}) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const { card, state } = entry;
  const kind = card.kind as ActionCardKind;
  const p = card.params;
  const guest = Boolean(viewer.guest);
  const campaignId = p.campaign_id || currentCampaignId || "";
  const campaignName = p.campaign_name || (campaignId === currentCampaignId ? currentCampaignName : "") || "";
  const otherCampaign = Boolean(p.campaign_id) && p.campaign_id !== currentCampaignId;

  const startSession = useMutation(SessionService.method.startSession);
  const stopSession = useMutation(SessionService.method.stopSession);
  const campaignSwitch = useCampaignSwitch();

  const mark = (next: CardEntry["state"], message?: string) => setCardState(messageId, card.id, next, message);

  const refreshSession = () => {
    void invalidateMethodQueries(queryClient, SessionService.method.getSession, SessionService.method.listSessions);
  };

  const destination =
    kind === "navigate" ? resolveDestination({ screen: p.screen ?? "", view: p.view, campaignId: p.campaign_id }, viewer, currentCampaignId) : null;
  const uiAction = kind === "open_ui" && uiActionAllowed(p.ui_action ?? "", viewer) ? (p.ui_action as UIAction) : null;

  // Runs once (start / stop / switch): a done card stays done.
  const once = kind === "start_session" || kind === "stop_session" || kind === "switch_campaign";

  const run = async () => {
    // The check again, at the moment of the click — never trust the render.
    if (!cardAllowed(card, viewer, currentCampaignId)) return;
    switch (kind) {
      case "start_session":
        mark("running");
        try {
          await startSession.mutateAsync({ voiceChannelId: p.voice_channel_id ?? "", campaignId });
          refreshSession();
          mark("done", t("assistant.cardStarted"));
        } catch (err) {
          refreshSession();
          mark("failed", t("assistant.cardFailed", { message: sessionActionErrorMessage(err, t) }));
        }
        return;
      case "stop_session":
        mark("running");
        try {
          await stopSession.mutateAsync({ campaignId });
          refreshSession();
          mark("done", t("assistant.cardStopped"));
        } catch (err) {
          refreshSession();
          mark("failed", t("assistant.cardFailed", { message: sessionActionErrorMessage(err, t) }));
        }
        return;
      case "switch_campaign": {
        const target = { id: p.campaign_id ?? "", name: p.campaign_name || p.campaign_id || "" };
        // Not marked running: the switch may stop to ask about unsaved edits,
        // and a "Keep editing" there must leave the card clickable.
        campaignSwitch.switchTo(target, {
          // Said before the switch navigates (the shell remounts on it); the
          // store outlives the remount, so the card still says it after.
          onSwitched: () => mark("done", t("assistant.cardSwitched", { campaign: target.name })),
          onError: (err) => mark("failed", t("assistant.cardFailed", { message: errorMessage(err) })),
        });
        return;
      }
      case "navigate":
        if (destination) handlers.navigate(destination);
        return;
      case "open_ui":
        if (uiAction) handlers.openUi(uiAction);
        return;
      case "run_table_action":
        handlers.openPalette(p.line?.trim());
        return;
    }
  };

  const Icon = ICONS[kind];
  let defaultTitle: string;
  let confirm: string;
  const facts: { label: string; value: ReactNode }[] = [];
  switch (kind) {
    case "start_session":
      defaultTitle = t("assistant.cardStart");
      confirm = t("assistant.cardStart");
      facts.push({ label: t("assistant.cardCampaign"), value: campaignName || t("assistant.cardThisCampaign") });
      facts.push({
        label: t("assistant.cardChannel"),
        value: p.voice_channel_name
          ? `#${p.voice_channel_name.replace(/^#/, "")}`
          : t("assistant.cardDefaultChannel"),
      });
      break;
    case "stop_session":
      defaultTitle = t("assistant.cardStop");
      confirm = t("assistant.cardStop");
      facts.push({ label: t("assistant.cardCampaign"), value: campaignName || t("assistant.cardThisCampaign") });
      break;
    case "switch_campaign":
      defaultTitle = t("assistant.cardSwitch");
      confirm = t("assistant.cardSwitch");
      facts.push({ label: t("assistant.cardCampaign"), value: p.campaign_name || p.campaign_id });
      break;
    case "navigate": {
      const place = destination ? destinationLabel(destination, t, guest) : "";
      defaultTitle = t("assistant.cardGo", { place });
      confirm = t("assistant.cardGo", { place });
      break;
    }
    case "open_ui": {
      const place = uiAction ? t(UI_LABELS[uiAction]) : "";
      defaultTitle = t("assistant.cardOpen", { place });
      confirm = t("assistant.cardOpen", { place });
      break;
    }
    case "run_table_action":
      defaultTitle = t("assistant.cardLine");
      confirm = t("assistant.cardRunAction");
      facts.push({ label: t("assistant.cardLine"), value: <code>{p.line}</code> });
      break;
  }
  const destructive = card.destructive || kind === "stop_session";
  const running = state === "running";
  const locked = once && state === "done";

  return (
    <div
      className="gx-assist-card"
      data-kind={kind}
      data-state={state}
      data-destructive={destructive ? "true" : undefined}
      data-testid={`assistant-card-${kind}`}
    >
      <span className="gx-assist-card__icon" aria-hidden="true">
        <Icon size={16} />
      </span>
      <div className="gx-assist-card__body">
        <p className="gx-assist-card__title">{card.title || defaultTitle}</p>
        {card.description && <p className="gx-assist-card__desc">{card.description}</p>}
        {facts.length > 0 && (
          <dl className="gx-assist-card__facts">
            {facts.map((f) => (
              <div key={f.label}>
                <dt>{f.label}</dt>
                <dd>{f.value}</dd>
              </div>
            ))}
          </dl>
        )}
        {destructive && kind === "stop_session" && state !== "done" && (
          <p className="gx-assist-card__caution">{t("assistant.cardCaution")}</p>
        )}
        <div className="gx-assist-card__actions">
          {!locked && (
            <Button
              size="sm"
              variant={destructive ? "danger" : "primary"}
              loading={running}
              disabled={running}
              onClick={() => void run()}
            >
              {card.confirmLabel || confirm}
            </Button>
          )}
          {kind === "start_session" && state === "done" && currentScreen !== "session" && (
            <Button
              size="sm"
              variant="secondary"
              onClick={() =>
                handlers.navigate(otherCampaign ? { screen: "session", campaignId } : { screen: "session" })
              }
            >
              {t("assistant.cardOpenSession")}
            </Button>
          )}
          <span className="gx-assist-card__status" role="status" data-state={state}>
            {state === "running" ? t("assistant.cardRunning") : (entry.message ?? "")}
          </span>
        </div>
      </div>
      {campaignSwitch.dialog}
    </div>
  );
}

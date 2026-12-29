import { useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState, type FormEvent, type KeyboardEvent as ReactKeyboardEvent } from "react";
import { useTransport } from "@connectrpc/connect-query";
import { ChevronDown, ChevronUp, Compass, Minus, Send, Sparkles, Square, SquarePen } from "lucide-react";

import { capabilitiesFor, type Capabilities } from "@/app/capabilities";
import type { CurrentUser } from "@/app/currentUser";
import { useScreenNav } from "@/app/screenNav";
import type { ShellScope } from "@/app/shellPaths";
import { isApplePlatform } from "@/components/paletteShortcut";
import { Alert } from "@/components/ui/Alert";
import { Button } from "@/components/ui/Button";
import { IconButton } from "@/components/ui/IconButton";
import { Markdown } from "@/components/ui/Markdown";
import { ReadAloudButton } from "@/components/ui/ReadAloudButton";
import { Spinner } from "@/components/ui/Spinner";
import { VoiceMicButton } from "@/components/ui/VoiceMicButton";
import { useI18n, type MessageKey, type TFunc } from "@/i18n";
import { computeInsertedText } from "@/lib/insertText";
import { useAtMost } from "@/lib/useAtMost";
import { AssistantActionCard, type CardHandlers } from "./AssistantActionCard";
import { requestUi } from "./assistantEvents";
import { resolveDirective, type AssistantViewer, type Destination } from "./assistantPolicy";
import {
  assistantScopeKey,
  clearAssistant,
  dismissAssistantError,
  sendAssistantMessage,
  setAssistantScope,
  stopAssistant,
  takeDirectives,
  useAssistantState,
  type AssistantError,
  type ChatMessage,
} from "./assistantStore";
import { connectAssistantTransport } from "./assistantTransport";
import type { AssistantTransport, UIAction, UIDirective } from "./assistantTypes";
import { dismissSpotlight, showSpotlight } from "./GuideSpotlight";

import "./assistantBar.css";

// The App Assistant bar (ADR-0080): a compact input anchored bottom-center of
// the main column (.gx-main — so it centres over the content, not under the
// sidebar), on every authenticated screen, for the GM and for a Campaign
// Guest alike. It has three states:
//
//   collapsed  the pill-shaped input with its shortcut key cap — type and
//              press Enter, and the sheet opens with the answer;
//   expanded   the chat sheet grows UPWARD out of the bar (at most ~60vh), the
//              rest of the app stays visible and usable around it;
//   minimized  tucked away into a tiny pill, for a phone or while the Voice
//              Desk or the Planning composer wants the bottom edge.
//
// Ctrl+Shift+A (⌘⇧A) opens and closes it from anywhere; Escape inside it
// collapses the sheet. The conversation itself lives in ./assistantStore
// (ephemeral, browser-local, per Workspace); what the assistant asks the app
// to do — navigate, point at something, open a dialog — is validated by
// ./assistantPolicy and carried out here; what it proposes for the GM to
// confirm is an action card.

export type AssistantMode = "collapsed" | "expanded" | "minimized";

const MODE_KEY = "gx-assistant-mode";
const MAX_DRAFT_LENGTH = 4000;

function readMode(): AssistantMode {
  try {
    const v = sessionStorage.getItem(MODE_KEY);
    return v === "expanded" || v === "minimized" ? v : "collapsed";
  } catch {
    return "collapsed";
  }
}

function writeMode(mode: AssistantMode) {
  try {
    if (mode === "collapsed") sessionStorage.removeItem(MODE_KEY);
    else sessionStorage.setItem(MODE_KEY, mode);
  } catch {
    // not remembered; the bar still works
  }
}

/** The assistant chord as text: "⌘⇧A", or "Ctrl+Shift+A" / "Strg+Umschalt+A". */
export function assistantShortcut(t: TFunc): string {
  return isApplePlatform() ? "⌘⇧A" : `${t("palette.keyCtrl")}+${t("assistant.keyShift")}+A`;
}

/** True for the assistant chord: Ctrl/⌘ + Shift + A, nothing else. */
export function isAssistantChord(e: KeyboardEvent): boolean {
  return (e.ctrlKey || e.metaKey) && e.shiftKey && !e.altKey && e.key.toLowerCase() === "a";
}

/** The quick prompts the empty sheet offers, for where the viewer is and what they may do. */
export function quickPrompts(screen: string | undefined, view: string | undefined, can: Capabilities): MessageKey[] {
  if (can.guest) {
    const out: MessageKey[] = ["assistant.promptGuestWhat"];
    if (view === "character" && can.myCharacter) out.push("assistant.promptGuestCharacter");
    if (view === "planning" && can.planningUse) out.push("assistant.promptGuestPlanning");
    if (can.wikiRead) out.push("assistant.promptGuestWiki");
    if (can.transcriptsRead || can.highlightsRead) out.push("assistant.promptGuestSessions");
    if (can.myCharacter && view !== "character") out.push("assistant.promptGuestCharacter");
    out.push("assistant.promptTheme");
    return [...new Set(out)].slice(0, 4);
  }
  if (screen === "session") return ["assistant.promptStartSession", "assistant.promptVoiceDesk", "assistant.promptSetupReady"];
  if (screen === "configuration") return ["assistant.promptSetupReady", "assistant.promptModels", "assistant.promptStartSession"];
  if (screen === "campaigns") return ["assistant.promptNewCampaign", "assistant.promptImport", "assistant.promptTour"];
  if (screen === "campaign") {
    switch (view) {
      case "cast":
        return ["assistant.promptNewNpc", "assistant.promptButler", "assistant.promptStartSession"];
      case "scenes":
        return ["assistant.promptScenes", "assistant.promptNewNpc", "assistant.promptStartSession"];
      case "knowledge":
        return ["assistant.promptWikiEntry", "assistant.promptSuggestions", "assistant.promptTour"];
      case "maps":
        return ["assistant.promptMaps", "assistant.promptTour"];
      case "players":
        return ["assistant.promptPlayers", "assistant.promptSharing", "assistant.promptStartSession"];
      case "proposals":
        return ["assistant.promptSuggestions", "assistant.promptWikiEntry"];
      case "planning":
        return ["assistant.promptPlanning", "assistant.promptNewNpc", "assistant.promptStartSession"];
      case "sharing":
        return ["assistant.promptSharing", "assistant.promptPlayers"];
    }
  }
  return ["assistant.promptStartSession", "assistant.promptNextStep", "assistant.promptTour"];
}

const ERROR_KEYS: Record<AssistantError["kind"], MessageKey> = {
  allowance: "assistant.errAllowance",
  platformBudget: "assistant.errPlatformBudget",
  busy: "assistant.errBusy",
  noKey: "assistant.errNoKey",
  provider: "assistant.errProvider",
  unavailable: "assistant.errUnavailable",
  denied: "assistant.errDenied",
  gone: "assistant.errGeneric",
  callLive: "assistant.errGeneric",
  generic: "assistant.errGeneric",
};

export type AssistantBarProps = {
  user: CurrentUser;
  scope: ShellScope;
  /** The route's screen and Campaign view (the shell reads them from the router). */
  screen?: string;
  view?: string;
  /** The campaign's name, for the action cards. */
  campaignName?: string;
  /** Opens the Command Palette, optionally with a Table Action line typed in. */
  onOpenPalette: (initialQuery?: string) => void;
  onOpenAppearance: () => void;
  /** Opens the New campaign dialog (the GM's; never called for a guest). */
  onNewCampaign: () => void;
  /** Reports the mode, so the shell can make room at the bottom edge. */
  onModeChange?: (mode: AssistantMode) => void;
  /** Test seam: a scripted stream instead of AppAssistantExchange. */
  transport?: AssistantTransport;
};

export function AssistantBar({
  user,
  scope,
  screen,
  view,
  campaignName,
  onOpenPalette,
  onOpenAppearance,
  onNewCampaign,
  onModeChange,
  transport: injected,
}: AssistantBarProps) {
  const { t, lang } = useI18n();
  const nav = useScreenNav();
  const base = useTransport();
  const transport = useMemo(() => injected ?? connectAssistantTransport(base), [injected, base]);
  const guest = user.guest;
  const can = capabilitiesFor(guest);
  const viewer = useMemo<AssistantViewer>(
    () => ({ isPlatformAdmin: user.isPlatformAdmin, guest }),
    [user.isPlatformAdmin, guest],
  );
  const currentCampaignId = scope.kind === "campaign" ? scope.campaignId : undefined;
  const voiceCampaignId = guest ? guest.campaignId : currentCampaignId;

  // The conversation of THIS user in THIS Workspace (before the first paint,
  // so a guest never glimpses the GM's own conversation or the reverse).
  const scopeKey = assistantScopeKey(user.id, guest?.campaignId);
  useLayoutEffect(() => setAssistantScope(scopeKey), [scopeKey]);
  const st = useAssistantState();
  const messages = st.scopeKey === scopeKey ? st.messages : [];

  const [mode, setModeState] = useState<AssistantMode>(readMode);
  const setMode = useCallback((next: AssistantMode) => {
    setModeState(next);
    writeMode(next);
  }, []);
  useEffect(() => onModeChange?.(mode), [mode, onModeChange]);

  const [draft, setDraft] = useState("");
  const [blocked, setBlocked] = useState(false);
  const inputRef = useRef<HTMLInputElement>(null);
  const pendingCaretRef = useRef<number | null>(null);
  const pillRef = useRef<HTMLButtonElement>(null);
  const logRef = useRef<HTMLDivElement>(null);
  const sheetId = useId();
  const compact = useAtMost("phone");

  // Restore focus and caret after voice dictation updates the controlled input.
  useLayoutEffect(() => {
    if (pendingCaretRef.current === null) return;
    const caret = pendingCaretRef.current;
    pendingCaretRef.current = null;
    const el = inputRef.current;
    if (!el) return;
    el.focus();
    try {
      el.setSelectionRange(caret, caret);
    } catch {
      // Non-selectable inputs in some environments.
    }
  }, [draft]);

  const onTranscript = useCallback(
    (spoken: string) => {
      const el = inputRef.current;
      let selStart: number | null = null;
      let selEnd: number | null = null;
      try {
        selStart = el?.selectionStart ?? null;
        selEnd = el?.selectionEnd ?? null;
      } catch {
        selStart = null;
        selEnd = null;
      }
      const next = computeInsertedText(draft, spoken, selStart, selEnd, MAX_DRAFT_LENGTH);
      if (next.value !== draft) {
        pendingCaretRef.current = next.caret;
        setDraft(next.value);
      } else if (el) {
        el.focus();
        try {
          el.setSelectionRange(next.caret, next.caret);
        } catch {
          // Non-selectable inputs in some environments.
        }
      }
    },
    [draft],
  );

  // Focus follows the mode the user asked for (not on mount).
  const focusNext = useRef<"input" | "pill" | null>(null);
  useEffect(() => {
    const target = focusNext.current;
    focusNext.current = null;
    if (target === "input") inputRef.current?.focus();
    else if (target === "pill") pillRef.current?.focus();
  }, [mode]);

  const expand = useCallback(() => {
    focusNext.current = "input";
    setMode("expanded");
    // Already expanded: the effect above will not run, so focus now.
    inputRef.current?.focus();
  }, [setMode]);
  const collapse = useCallback(() => {
    focusNext.current = "input";
    setMode("collapsed");
  }, [setMode]);
  const minimize = useCallback(() => {
    focusNext.current = "pill";
    setMode("minimized");
  }, [setMode]);

  // Ctrl/⌘+Shift+A from anywhere: open (and focus) or put away.
  const modeRef = useRef(mode);
  modeRef.current = mode;
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (!isAssistantChord(e)) return;
      e.preventDefault();
      if (modeRef.current === "expanded") collapse();
      else expand();
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [expand, collapse]);

  const onRootKeyDown = (e: ReactKeyboardEvent<HTMLElement>) => {
    if (e.key === "Escape" && !e.defaultPrevented && modeRef.current === "expanded") {
      e.preventDefault();
      e.stopPropagation();
      collapse();
    }
  };

  // ── What the assistant asks the app to do ─────────────────────────────────
  const goTo = useCallback(
    (dest: Destination) => {
      if (dest.campaignId) nav.goCampaign(dest.campaignId, dest.screen);
      else if (dest.screen === "campaign") nav.goCampaignView(dest.view);
      else nav.goScreen(dest.screen);
    },
    [nav],
  );
  const isHere = useCallback(
    (dest: Destination) =>
      !dest.campaignId && dest.screen === screen && (dest.screen !== "campaign" || dest.view === view),
    [screen, view],
  );

  const openUi = useCallback(
    (action: UIAction) => {
      switch (action) {
        case "command_palette":
          onOpenPalette();
          return;
        case "appearance":
          onOpenAppearance();
          return;
        case "new_campaign":
          if (!guest) onNewCampaign();
          return;
        case "new_npc":
          if (guest) return;
          if (!(screen === "campaign" && view === "cast")) nav.goCampaignView("cast");
          requestUi("new_npc");
          return;
      }
    },
    [guest, nav, onNewCampaign, onOpenAppearance, onOpenPalette, screen, view],
  );

  const runDirective = useCallback(
    (d: UIDirective) => {
      const r = resolveDirective(d, viewer, currentCampaignId);
      if (!r) {
        setBlocked(true);
        return;
      }
      switch (r.kind) {
        case "navigate":
          dismissSpotlight();
          if (!isHere(r.destination)) goTo(r.destination);
          return;
        case "highlight":
          if (r.destination && !isHere(r.destination)) goTo(r.destination);
          showSpotlight({ targetId: r.targetId, title: r.title, description: r.description });
          return;
        case "open_ui":
          openUi(r.action);
          return;
      }
    },
    [viewer, currentCampaignId, isHere, goTo, openUi],
  );

  useEffect(() => {
    if (st.directives.length === 0) return;
    for (const d of takeDirectives()) runDirective(d);
  }, [st.directives, runDirective]);

  const handlers = useMemo<CardHandlers>(
    () => ({ navigate: (dest) => (isHere(dest) ? undefined : goTo(dest)), openUi, openPalette: onOpenPalette }),
    [goTo, isHere, openUi, onOpenPalette],
  );

  // ── Sending ───────────────────────────────────────────────────────────────
  const send = (text: string) => {
    const sent = sendAssistantMessage({
      transport,
      message: text,
      campaignId: voiceCampaignId,
      pageContext: {
        screen: screen ?? "",
        view: view ?? "",
        campaignId: voiceCampaignId ?? "",
        displayLanguage: lang,
        currentPath: typeof window === "undefined" ? "" : window.location.pathname.slice(0, 256),
      },
    });
    if (!sent) return;
    setDraft("");
    setBlocked(false);
    if (modeRef.current !== "expanded") setMode("expanded");
  };

  const onSubmit = (e: FormEvent) => {
    e.preventDefault();
    if (st.streaming) return;
    send(draft);
  };

  // Follow the reply while it streams, unless the reader scrolled up.
  const last = messages[messages.length - 1];
  const lastLength = last ? last.content.length + last.cards.length + last.tools.length : 0;
  useEffect(() => {
    const log = logRef.current;
    if (!log) return;
    const nearBottom = log.scrollHeight - log.scrollTop - log.clientHeight < 80;
    if (nearBottom || last?.role === "user") log.scrollTop = log.scrollHeight;
  }, [messages.length, lastLength, last?.role, mode]);

  const shortcut = assistantShortcut(t);
  const ariaShortcut = isApplePlatform() ? "Meta+Shift+A" : "Control+Shift+A";

  if (mode === "minimized") {
    return (
      <section className="gx-assist" data-mode="minimized" aria-label={t("assistant.regionLabel")}>
        <button
          ref={pillRef}
          type="button"
          className="gx-assist__pill"
          aria-label={t("assistant.restore")}
          title={t("assistant.shortcutTitle", { shortcut })}
          aria-keyshortcuts={ariaShortcut}
          onClick={() => {
            focusNext.current = "input";
            setMode(messages.length > 0 ? "expanded" : "collapsed");
          }}
        >
          <Sparkles size={14} aria-hidden="true" />
          <span className="gx-assist__pill-label">{t("assistant.pill")}</span>
          {st.streaming && <span className="gx-assist__pill-dot" aria-hidden="true" />}
        </button>
      </section>
    );
  }

  const expanded = mode === "expanded";
  const error = st.scopeKey === scopeKey ? st.error : null;

  return (
    <section
      className="gx-assist"
      data-mode={mode}
      aria-label={t("assistant.regionLabel")}
      onKeyDown={onRootKeyDown}
    >
      {expanded && (
        <div className="gx-assist__sheet" id={sheetId}>
          <header className="gx-assist__head">
            <span className="gx-assist__sigil" aria-hidden="true">
              <Compass size={15} />
            </span>
            <h2 className="gx-assist__title">{t("assistant.title")}</h2>
            <Button
              size="sm"
              variant="ghost"
              iconStart={<SquarePen size={14} />}
              onClick={() => {
                clearAssistant();
                setBlocked(false);
                inputRef.current?.focus();
              }}
              disabled={messages.length === 0 && !st.streaming}
            >
              {t("assistant.newChat")}
            </Button>
            <IconButton size="sm" label={t("assistant.collapse")} onClick={collapse} tooltipSide="top">
              <ChevronDown size={16} />
            </IconButton>
          </header>

          <div className="gx-assist__body" ref={logRef}>
            {messages.length === 0 ? (
              <EmptyState
                guest={Boolean(guest)}
                prompts={quickPrompts(screen, view, can)}
                onPick={(key) => send(t(key))}
                disabled={st.streaming}
              />
            ) : (
              <ol className="gx-assist__log" aria-label={t("assistant.conversation")} aria-live="polite">
                {messages.map((m) => (
                  <MessageItem
                    key={m.id}
                    message={m}
                    viewer={viewer}
                    currentCampaignId={currentCampaignId}
                    voiceCampaignId={voiceCampaignId}
                    currentCampaignName={campaignName}
                    currentScreen={screen}
                    handlers={handlers}
                    onShowMe={runDirective}
                  />
                ))}
              </ol>
            )}
            {blocked && (
              <Alert tone="info" role="status" onDismiss={() => setBlocked(false)} className="gx-assist__notice">
                {t("assistant.blocked")}
              </Alert>
            )}
            {error && (
              <Alert
                tone={error.kind === "allowance" || error.kind === "noKey" ? "warning" : "danger"}
                title={t("assistant.errTitle")}
                onDismiss={dismissAssistantError}
                className="gx-assist__notice"
                action={
                  error.kind === "noKey" && !guest ? (
                    <Button size="sm" variant="secondary" onClick={() => nav.goScreen("configuration")}>
                      {t("assistant.errNoKeyAction")}
                    </Button>
                  ) : undefined
                }
              >
                {t(error.kind === "noKey" && guest ? "assistant.errNoKeyGuest" : ERROR_KEYS[error.kind])}
              </Alert>
            )}
          </div>
          <p className="gx-assist__disclaimer">{t("assistant.disclaimer")}</p>
        </div>
      )}

      <form className="gx-assist__bar" onSubmit={onSubmit} role="search" aria-label={t("assistant.inputLabel")}>
        <span className="gx-assist__spark" aria-hidden="true">
          <Sparkles size={15} />
        </span>
        <input
          ref={inputRef}
          className="gx-assist__input"
          type="text"
          value={draft}
          maxLength={MAX_DRAFT_LENGTH}
          onChange={(e) => setDraft(e.target.value)}
          onPointerDown={() => {
            if (modeRef.current === "collapsed" && messages.length > 0) setMode("expanded");
          }}
          placeholder={compact ? t("assistant.placeholderShort") : t("assistant.placeholder")}
          aria-label={t("assistant.inputLabel")}
          aria-keyshortcuts={ariaShortcut}
          aria-controls={expanded ? sheetId : undefined}
          autoComplete="off"
          enterKeyHint="send"
        />
        {!expanded && !draft && (
          <kbd className="gx-assist__kbd" aria-hidden="true">
            {shortcut}
          </kbd>
        )}
        <VoiceMicButton
          placement="inline"
          campaignId={voiceCampaignId}
          onTranscript={onTranscript}
          className="gx-assist__mic"
        />
        {st.streaming ? (
          <IconButton size="sm" label={t("assistant.stop")} onClick={stopAssistant} className="gx-assist__stop">
            <Square size={13} />
          </IconButton>
        ) : (
          <IconButton
            size="sm"
            type="submit"
            label={t("assistant.send")}
            disabled={draft.trim() === ""}
            className="gx-assist__send"
          >
            <Send size={14} />
          </IconButton>
        )}
        <IconButton
          size="sm"
          label={expanded ? t("assistant.collapse") : t("assistant.expand")}
          aria-expanded={expanded}
          aria-controls={expanded ? sheetId : undefined}
          onClick={() => (expanded ? collapse() : expand())}
          tooltip={false}
        >
          {expanded ? <ChevronDown size={16} /> : <ChevronUp size={16} />}
        </IconButton>
        <IconButton size="sm" label={t("assistant.minimize")} onClick={minimize} tooltip={false}>
          <Minus size={16} />
        </IconButton>
      </form>
    </section>
  );
}

function EmptyState({
  guest,
  prompts,
  onPick,
  disabled,
}: {
  guest: boolean;
  prompts: MessageKey[];
  onPick: (key: MessageKey) => void;
  disabled: boolean;
}) {
  const { t } = useI18n();
  return (
    <div className="gx-assist__empty">
      <p className="gx-assist__empty-title">{t("assistant.emptyTitle")}</p>
      <p className="gx-assist__empty-body">{t(guest ? "assistant.emptyBodyGuest" : "assistant.emptyBody")}</p>
      <div className="gx-assist__chips" role="group" aria-label={t("assistant.suggestions")}>
        {prompts.map((key) => (
          <button key={key} type="button" className="gx-assist__chip" onClick={() => onPick(key)} disabled={disabled}>
            {t(key)}
          </button>
        ))}
      </div>
    </div>
  );
}

function MessageItem({
  message: m,
  viewer,
  currentCampaignId,
  voiceCampaignId,
  currentCampaignName,
  currentScreen,
  handlers,
  onShowMe,
}: {
  message: ChatMessage;
  viewer: AssistantViewer;
  currentCampaignId?: string;
  voiceCampaignId?: string;
  currentCampaignName?: string;
  currentScreen?: string;
  handlers: CardHandlers;
  onShowMe: (d: UIDirective) => void;
}) {
  const { t } = useI18n();
  if (m.role === "user") {
    return (
      <li className="gx-assist__msg" data-role="user">
        <span className="gx-shell__sr">{t("assistant.you")}: </span>
        <p className="gx-assist__bubble">{m.content}</p>
      </li>
    );
  }
  const thinking = m.status === "streaming" && m.content === "";
  const canReadAloud = m.status !== "streaming" && m.content.trim() !== "";
  return (
    <li className="gx-assist__msg" data-role="assistant" data-status={m.status} aria-busy={m.status === "streaming" || undefined}>
      <span className="gx-shell__sr">{t("assistant.assistant")}: </span>
      {m.tools.length > 0 && (
        <ul className="gx-assist__tools">
          {m.tools.map((tool, i) => (
            <li key={i} className="gx-assist__tool" data-error={tool.isError ? "true" : undefined}>
              {t(tool.isError ? "assistant.toolFailed" : "assistant.toolUsed", { tool: tool.toolName })}
            </li>
          ))}
        </ul>
      )}
      {thinking ? (
        <p className="gx-assist__thinking">
          <Spinner size={12} /> {t("assistant.thinking")}
        </p>
      ) : (
        m.content !== "" && <Markdown className="gx-assist__md" text={m.content} />
      )}
      {(canReadAloud || m.status === "stopped") && (
        <div className="gx-assist__msgfoot">
          {canReadAloud && <ReadAloudButton text={m.content} campaignId={voiceCampaignId} size="sm" />}
          {m.status === "stopped" && <p className="gx-assist__stopped">{t("assistant.stopped")}</p>}
        </div>
      )}
      {m.guides.length > 0 && (
        <div className="gx-assist__guides">
          {m.guides.map((g, i) => (
            <button key={i} type="button" className="gx-assist__chip gx-assist__chip--guide" onClick={() => onShowMe(g)}>
              <Compass size={13} aria-hidden="true" /> {t("assistant.showMe")}
              {g.title ? `: ${g.title}` : ""}
            </button>
          ))}
        </div>
      )}
      {m.cards.length > 0 && (
        <div className="gx-assist__cards">
          {m.cards.map((c, i) => (
            <AssistantActionCard
              key={c.card.id || i}
              messageId={m.id}
              entry={c}
              viewer={viewer}
              currentCampaignId={currentCampaignId}
              currentCampaignName={currentCampaignName}
              currentScreen={currentScreen}
              handlers={handlers}
            />
          ))}
        </div>
      )}
    </li>
  );
}

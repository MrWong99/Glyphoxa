import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { Command } from "cmdk";
import { useQuery } from "@connectrpc/connect-query";
import { keepPreviousData } from "@tanstack/react-query";
import { timestampMs } from "@bufbuild/protobuf/wkt";
import {
  ArrowRightLeft,
  House,
  Lock,
  Plus,
  Radio,
  Search,
  ScrollText,
  Share2,
  Sparkles,
  UserRound,
} from "lucide-react";
import type { Timestamp } from "@bufbuild/protobuf/wkt";

import { CampaignService, SessionService } from "@gen/glyphoxa/management/v1/management_pb";
import { useActionHost } from "@/actions/ActionHost";
import { ActionRowView, rowReason, rowValue } from "@/actions/ActionRowView";
import { parseLine } from "@/actions/parse";
import { inlineReporter, toastReporter, type InlineStatus } from "@/actions/reporters";
import { RollResult } from "@/actions/RollResult";
import type { ActionRow } from "@/actions/types";
import { useActionLine } from "@/actions/useActionLine";
import { useActiveOption } from "@/actions/useActiveOption";
import { useCan } from "@/app/capabilities";
import { useCurrentUser } from "@/app/currentUser";
import { campaignDestinationsFor, screenDestinationsFor } from "@/app/destinations";
import { useScreenNav, type ScreenNav } from "@/app/screenNav";
import { CreateCampaignForm, useCreateCampaign } from "@/components/CreateCampaignForm";
import { useCampaignSwitch } from "@/components/useCampaignSwitch";
import { Button } from "@/components/ui/Button";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog";
import { Dialog } from "@/components/ui/Dialog";
import { stripMarkdown } from "@/components/ui/Markdown";
import { Spinner } from "@/components/ui/Spinner";
import { useI18n, type Lang, type TFunc } from "@/i18n";
import { errorMessage, isNotFound } from "@/lib/connectError";
import { matches } from "@/lib/fold";
import { hasUnsavedEdits } from "@/lib/navigationGuard";
import { useLiveSession } from "@/lib/useLiveSession";
import { metaOf, alphaBg } from "@/screens/campaign/knowledgeVocab";
import { speakerName } from "@/screens/session/speakers";

import "./commandPalette.css";

// CommandPalette — Ctrl/Cmd+K: go anywhere, and find anything in the campaign.
//
// Two layers in one list:
//
//   1. NAVIGATION, filtered here in the browser. "Go to" every screen and
//      campaign view (shown in full while the field is empty, so the palette
//      is a map of the app before a single key is pressed), "Switch campaign",
//      the cast by name, and two actions: New campaign and — while one is
//      running — Go to live session.
//   2. CAMPAIGN SEARCH (#591), ranked by the server over a shared debounced
//      query: Knowledge Graph entries (SearchNodes — keyword, name-ranked),
//      transcripts (SearchTranscripts — semantic when the server has
//      embeddings, honestly labelled keyword mode when not) and promoted
//      Highlights (SearchHighlights).
//
// cmdk provides the list/keyboard machinery (the Combobox precedent,
// ADR-0017) with shouldFilter={false}: the server ranks its hits — client-side
// re-filtering would fight ts_rank/ANN order — and the navigation layer is
// filtered by matches() below, so one rule decides what a query shows.
//
// Every move goes through the navigation seam (useScreenNav), so the palette
// knows no URL shapes; deep-link params (?node=, ?agent=, ?session=&line=)
// are read by the screen that owns them. Switching campaign
// goes through useCampaignSwitch — the one guarded way to change the Active
// Campaign — and so asks before unsaved edits are discarded.
//
// A query that starts with "/" is ACTION MODE (ADR-0070): the palette stops
// being a search and becomes a line a Table Action is typed on — `/roll 2d6`,
// `/mute Bart` — over the same engine as the Session screen's Action bar
// (useActionLine). Everything else in the list gives way to one group, "Table
// actions", and none of the three searches runs: "/say" is not something to
// look for in a transcript. A Campaign Guest gets no Table Action, so for
// them "/" is just a character to search for.
//
// The overlay is hand-rolled on the modal layer tokens rather than a Radix
// Dialog: cmdk owns the input's focus and keyboard model.

// ── Shortcut, per platform ────────────────────────────────────────────────

/** True on Apple platforms, where the palette chord is ⌘K rather than Ctrl+K. */
export function isApplePlatform(): boolean {
  if (typeof navigator === "undefined") return false;
  const uaData = (navigator as Navigator & { userAgentData?: { platform?: string } }).userAgentData;
  return /mac|iphone|ipad|ipod/i.test(uaData?.platform ?? navigator.platform ?? "");
}

/** The palette chord as text: "⌘K", "Ctrl+K" or, in German, "Strg+K". */
export function paletteShortcut(t: TFunc): string {
  return isApplePlatform() ? "⌘K" : `${t("palette.keyCtrl")}+K`;
}

/** The palette chord as a key-cap chip, for the topbar's search button. */
export function PaletteShortcut({ className = "", decorative = false }: { className?: string; decorative?: boolean }) {
  const { t } = useI18n();
  return (
    <kbd
      className={className ? `gx-palette-kbd ${className}` : "gx-palette-kbd"}
      // decorative: the control it sits in already states the chord
      // (aria-keyshortcuts), so the key cap stays out of its accessible name.
      aria-hidden={decorative || undefined}
    >
      {paletteShortcut(t)}
    </kbd>
  );
}

// ── Helpers ───────────────────────────────────────────────────────────────

// stamp renders a hit's timestamp in the display language ("Aug 3, 19:30" /
// "3. Aug., 19:30") — the session-date context the issue asks for.
function stamp(ts: Timestamp | undefined, lang: Lang): string | null {
  if (!ts) return null;
  const ms = Number(timestampMs(ts));
  if (!Number.isFinite(ms) || ms <= 0) return null;
  try {
    return new Date(ms).toLocaleString(lang, {
      month: "short",
      day: "numeric",
      hour: "2-digit",
      minute: "2-digit",
    });
  } catch {
    return new Date(ms).toISOString().slice(0, 16);
  }
}

// groupError renders one source's failure inline (role=alert) — a failed source
// must not silently vanish while the others answer (#591's honest-states AC).
function groupError(t: TFunc, group: string, err: Error | null) {
  if (!err) return null;
  return (
    <div className="gx-palette__error" role="alert">
      {t("palette.searchFailed", { group, message: errorMessage(err) })}
    </div>
  );
}

// The roster is ONE cache entry shared with the Cast view, and React Query
// runs a fetch with the options of the observer that starts it. So this
// observer must not be stricter than the view's own: a bare retry:false here
// could put the shared entry in error over one blip and cost the Cast view its
// list. Only the settled "no campaign yet" answer is not retried.
const rosterRetry = (count: number, err: unknown) => !isNotFound(err) && count < 3;

// ── The palette ───────────────────────────────────────────────────────────

export function CommandPalette({
  open: openProp,
  onOpenChange,
  platformAdmin = false,
}: {
  // Optionally controlled (the AppShell pairs it with a visible topbar search
  // button — a keyboard chord alone is undiscoverable and unreachable on
  // touch); when the pair is absent the palette owns its state, as the unit
  // tests do.
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
  // The signed-in user is a Platform Admin (ADR-0065): "Go to" then offers the
  // Admin screen. Off by default, so the palette never names a screen the
  // viewer cannot open.
  platformAdmin?: boolean;
}) {
  const { t } = useI18n();
  const [openState, setOpenState] = useState(false);
  const open = openProp ?? openState;
  const setOpen = onOpenChange ?? setOpenState;
  // The keybinding effect attaches once; it reads the live value via a ref so
  // a controlled parent's state is toggled, not a stale closure's.
  const openRef = useRef(open);
  openRef.current = open;

  // Ctrl/Cmd+K toggles anywhere in the app (the palette mounts in AppShell, so
  // "anywhere" is every authenticated screen). preventDefault beats the
  // browser's own address-bar focus shortcut. The chord is EXACT — no
  // shift/alt — so Ctrl+Shift+K (Firefox's web console) and friends stay the
  // browser's (#591 review).
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.ctrlKey || e.metaKey) && !e.shiftKey && !e.altKey && e.key.toLowerCase() === "k") {
        e.preventDefault();
        setOpen(!openRef.current);
      }
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
    // setOpen is stable in uncontrolled mode and openRef keeps the read live in
    // controlled mode; re-attaching per render would churn the listener.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // What a picked item opens AFTER the palette has closed: the "discard
  // unsaved changes?" question of a campaign switch, or the New campaign
  // dialog. Both live here, outside the list, because they must outlive it.
  const campaignSwitch = useCampaignSwitch();
  const [creating, setCreating] = useState(false);
  const [askingCreate, setAskingCreate] = useState(false);

  // Modal focus contract, hand-rolled like the row-actions menu (#338, no new
  // dependency): remember where keyboard focus was when the palette opened and
  // put it back on close — cmdk's autofocused input would otherwise drop focus
  // to <body> when it unmounts.
  //
  // A follow-up dialog is opened only AFTER that hand-back (afterClose), so it
  // sees the palette's opener as "what had focus" and returns focus there when
  // it closes in turn, instead of leaving a keyboard user on <body>.
  //
  // The opener is read while RENDERING the closed→open change, not in an
  // effect: the input's autoFocus runs as React commits the list, so by the
  // time an effect looks, "what has focus" is already the palette itself.
  const restoreRef = useRef<HTMLElement | null>(null);
  const wasOpen = useRef(false);
  if (open !== wasOpen.current) {
    wasOpen.current = open;
    if (open) {
      const active = document.activeElement;
      restoreRef.current = active instanceof HTMLElement && active !== document.body ? active : null;
    }
  }
  const afterClose = useRef<(() => void) | null>(null);
  useEffect(() => {
    if (open) return;
    if (restoreRef.current?.isConnected) restoreRef.current.focus();
    restoreRef.current = null;
    const next = afterClose.current;
    afterClose.current = null;
    next?.();
  }, [open]);

  const closeThen = (next?: () => void) => {
    afterClose.current = next ?? null;
    setOpen(false);
  };

  // Creating a campaign also makes it the Active Campaign, which remounts the
  // Campaign screen on the new id — so, like a switch, it asks before unsaved
  // edits would be lost.
  const startCreate = () => {
    if (hasUnsavedEdits()) setAskingCreate(true);
    else setCreating(true);
  };

  return (
    <>
      {open && (
        <PaletteDialog
          platformAdmin={platformAdmin}
          onClose={() => closeThen()}
          onCloseThen={closeThen}
          onSwitchCampaign={(campaign) => closeThen(() => campaignSwitch.switchTo(campaign))}
          onNewCampaign={() => closeThen(startCreate)}
        />
      )}
      {campaignSwitch.dialog}
      <ConfirmDialog
        open={askingCreate}
        onOpenChange={setAskingCreate}
        title={t("common.discardChangesTitle")}
        description={t("common.discardChangesDesc")}
        confirmLabel={t("common.discardChangesConfirm")}
        onConfirm={() => {
          setAskingCreate(false);
          setCreating(true);
        }}
      />
      {creating && <NewCampaignDialog onClose={() => setCreating(false)} />}
    </>
  );
}

// PaletteDialog is the open palette. It is mounted only while open, so a
// closed palette runs no query and holds no state — and every open starts on
// an empty field.
function PaletteDialog({
  platformAdmin,
  onClose,
  onCloseThen,
  onSwitchCampaign,
  onNewCampaign,
}: {
  platformAdmin: boolean;
  onClose: () => void;
  /** Closes the palette, hands focus back, and only then runs `next`. */
  onCloseThen: (next: () => void) => void;
  onSwitchCampaign: (campaign: { id: string; name: string }) => void;
  onNewCampaign: () => void;
}) {
  const { t, lang } = useI18n();
  const nav = useScreenNav();
  const [q, setQ] = useState("");
  const [debounced, setDebounced] = useState("");

  // What this principal may search and reach (ADR-0065). For the GM every
  // capability is true and the palette is what it always was; a Campaign Guest
  // searches only what their Guest Rights open, and none of the GM's own
  // reads below is made for them.
  const can = useCan();
  const user = useCurrentUser();
  const viewer = { isPlatformAdmin: platformAdmin, guest: user?.guest };

  // ── Action mode (ADR-0070) ────────────────────────────────────────────────
  //
  // From the LIVE field, not the debounced one: the list must be the Table
  // Actions on the very keystroke that types the "/". No host means no Table
  // Action at all (a Campaign Guest), and the slash is then ordinary text.
  const host = useActionHost();
  const slash = host !== null && !can.guest && q.trimStart().startsWith("/");

  // The 200ms debounce is the KnowledgePanel search convention; the search
  // queries fire only with a non-empty query (the server rejects empty with
  // InvalidArgument). retry:false — a typeahead re-fires on the next keystroke
  // anyway; keepPreviousData — no empty flash between keystrokes.
  //
  // A Table Action line is never searched for, and never becomes the debounced
  // text at all: that text is a query's key, and what an NPC is made to say
  // (`/say Bart …`) must not end up in one — not even in the moment after the
  // line is cleared, when the debounced copy would still hold it.
  const searchable = slash ? "" : q;
  useEffect(() => {
    const id = setTimeout(() => setDebounced(searchable), 200);
    return () => clearTimeout(id);
  }, [searchable]);
  const searching = debounced.trim() !== "";
  const queryOpts = { placeholderData: keepPreviousData, retry: false } as const;

  const line = useActionLine(q, "palette", { active: slash });
  const actionRows = slash ? line.rows : [];

  // What a run that keeps the palette open says, in the palette's own status
  // region. A run that closes it reports as a toast instead (the surface is
  // gone by then) — never both.
  const [actionStatus, setActionStatus] = useState<InlineStatus | null>(null);
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);
  const report = () => inlineReporter(setActionStatus, mounted);
  const edit = (next: string) => {
    setQ(next);
    // A refusal was about the line as it stood. A dice result stays for as
    // long as the line is still a roll (Enter rolls again, `2d6` may become
    // `3d6`), and goes once the GM moves on to something else.
    const sameAction = parseLine(next).def?.id === line.parsed.def?.id;
    setActionStatus((prev) =>
      prev !== null && (prev.kind === "refused" || prev.kind === "cancelled" || !sameAction) ? null : prev,
    );
  };

  // Enter on the run row. A run whose result is worth reading HERE keeps the
  // palette open (a dice roll; anything that did not run, with the reason);
  // everything else closes it first and reports as a toast.
  const runLine = () => {
    const run = line.runRow;
    if (!host || !run) {
      void line.submit(report());
      return;
    }
    const { bound, def } = run;
    if (!run.availability.ok || bound.state === "problem") {
      void line.submit(report());
      return;
    }
    if (bound.state === "incomplete") {
      // The forms live on the Session screen's Action bar; without a campaign
      // there is no such screen to open one on.
      const form = host.env.hasCampaign ? def.form : undefined;
      if (!form) {
        report().settle({ kind: "refused", message: run.label });
        return;
      }
      onCloseThen(() => {
        if (nav.screen !== "session") nav.goScreen("session");
        host.openForm(form, bound.partial);
      });
      return;
    }
    // A search is handed to the Session screen's transcript search, which the
    // palette would only cover; the hits listed below open one line directly.
    if (def.keepsOpen && def.id !== "search") void line.submit(report());
    else onCloseThen(() => void line.submit(toastReporter()));
  };

  // In action mode the highlighted row is held here (cmdk is controlled for as
  // long as the query starts with "/", and left to itself otherwise). Whenever
  // the rows themselves change the highlight goes back to the first: by typing
  // (cmdk does that on its own) and also when a list arrives after the last
  // keystroke — `/mute Ba`, then the NPCs load — so that Enter takes "Bart"
  // and not the "No NPC called Ba" that stood there before.
  const [selected, setSelected] = useState("");
  const rowValues = actionRows.map(rowValue);
  const firstValue = rowValues.find((_, i) => actionRows[i].kind !== "state") ?? "";
  const rowsKey = rowValues.join("\n");
  useLayoutEffect(() => {
    if (slash) setSelected(firstValue);
    // firstValue is derived from the rows the key stands for.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [slash, rowsKey]);

  // The highlighted row is what Enter and Tab take, so it is also what
  // aria-activedescendant names. cmdk refreshes that only on its own moves,
  // not when the highlight is put back on the first row from here.
  const inputRef = useRef<HTMLInputElement>(null);
  useActiveOption(inputRef);

  const pickActionRow = (row: ActionRow) => {
    if (row.kind === "run") runLine();
    else edit(line.accept(row));
  };

  // Tab completes — but only when a name or a value is highlighted. The key is
  // taken HERE, on the field, and stopped: neither cmdk nor the dialog's own
  // Tab trap sees it. In every other case Tab is left alone and cycles inside
  // the dialog as it always did; Shift+Tab is never taken.
  const completeOnTab = (e: React.KeyboardEvent<HTMLInputElement>) => {
    if (!slash || e.key !== "Tab" || e.shiftKey) return;
    if (e.nativeEvent.isComposing || e.keyCode === 229) return;
    const row = actionRows.find((r, i) => rowValue(r, i) === selected);
    if (!row || (row.kind !== "action" && row.kind !== "completion")) return;
    e.preventDefault();
    e.stopPropagation();
    edit(line.accept(row));
  };

  // `/search dragon`: the lines that match, listed as they are typed (the
  // Session screen's own search, debounced like the others).
  const runBound = slash && line.runRow?.availability.ok ? line.runRow.bound : null;
  const lineQueryNow =
    runBound?.state === "ready" && runBound.invocation.action === "search" ? runBound.invocation.query.trim() : "";
  const [lineQuery, setLineQuery] = useState("");
  useEffect(() => {
    const id = setTimeout(() => setLineQuery(lineQueryNow), 200);
    return () => clearTimeout(id);
  }, [lineQueryNow]);
  const linesQ = useQuery(
    SessionService.method.searchTranscriptLines,
    { query: lineQuery },
    { ...queryOpts, enabled: lineQueryNow !== "" && lineQuery !== "" },
  );
  const lineHits = lineQueryNow !== "" && lineQuery !== "" ? (linesQ.data?.lines ?? []) : [];

  const nodesQ = useQuery(
    CampaignService.method.searchNodes,
    { query: debounced },
    { ...queryOpts, enabled: searching && can.wikiRead && !slash },
  );
  const transcriptsQ = useQuery(
    SessionService.method.searchTranscripts,
    { query: debounced },
    { ...queryOpts, enabled: searching && can.transcriptsRead && !slash },
  );
  const highlightsQ = useQuery(
    SessionService.method.searchHighlights,
    { query: debounced },
    { ...queryOpts, enabled: searching && can.highlightsRead && !slash },
  );

  // The navigation layer's data: three reads the app already holds in its
  // cache on most screens (same requests, same cache entries), so opening the
  // palette is usually free. None of them is required — a read that fails
  // simply leaves its group out.
  const activeQ = useQuery(
    CampaignService.method.getActiveCampaign,
    {},
    { retry: false, enabled: can.manage },
  );
  const activeId = activeQ.data?.campaign?.id;
  const campaignsQ = useQuery(
    CampaignService.method.listCampaigns,
    { includeArchived: false },
    { enabled: can.manage },
  );
  const rosterQ = useQuery(
    CampaignService.method.getCampaignRoster,
    {},
    { retry: rosterRetry, enabled: can.manage },
  );
  // Tenant-wide (#692): the session may run in another campaign than this
  // tab's, and "Go to live session" takes the GM there.
  const { liveAnywhere, liveCampaignId } = useLiveSession();

  // Tab must cycle INSIDE the dialog — without a trap it walks the inert page
  // behind the overlay.
  const dialogRef = useRef<HTMLDivElement>(null);

  // And focus must STAY inside it, whoever moves it: the palette is modal, and
  // a key typed while it is open belongs to it. Something behind it can take
  // focus without any Tab — another cmdk instance does (the Action bar's line:
  // closing its list as the palette opens makes cmdk focus "its" input again),
  // and from there Enter would run a line the GM cannot see while Escape no
  // longer reaches the palette. Whatever lands outside is sent back to the
  // field. Not re-entrant: if something else insists on the focus (a focus
  // trap of its own), the two must not take turns for ever.
  useEffect(() => {
    let returning = false;
    const onFocusIn = (e: FocusEvent) => {
      const dialog = dialogRef.current;
      if (returning || !dialog || !(e.target instanceof Node) || dialog.contains(e.target)) return;
      returning = true;
      try {
        inputRef.current?.focus();
      } finally {
        returning = false;
      }
    };
    document.addEventListener("focusin", onFocusIn);
    return () => document.removeEventListener("focusin", onFocusIn);
  }, []);
  const trapTab = (e: React.KeyboardEvent) => {
    if (e.key !== "Tab") return;
    const focusables = dialogRef.current?.querySelectorAll<HTMLElement>(
      'button, [href], input, select, textarea, [tabindex]:not([tabindex="-1"])',
    );
    if (!focusables || focusables.length === 0) {
      e.preventDefault();
      return;
    }
    const first = focusables[0];
    const last = focusables[focusables.length - 1];
    if (e.shiftKey && document.activeElement === first) {
      e.preventDefault();
      last.focus();
    } else if (!e.shiftKey && document.activeElement === last) {
      e.preventDefault();
      first.focus();
    }
  };

  // go closes first, then moves. The target screen reads any deep-link param.
  const go = (move: (nav: ScreenNav) => void) => {
    onClose();
    move(nav);
  };

  // ── Navigation layer, filtered by what is typed (not debounced: it is
  //    local, so it follows every keystroke) ────────────────────────────────
  const goToLabel = t("palette.groupGoTo");
  const views = campaignDestinationsFor(viewer).filter((d) => matches(q, goToLabel, t(d.label)));
  const screens = screenDestinationsFor(viewer).filter((d) => matches(q, goToLabel, t(d.label)));

  // The other Workspaces (ADR-0065): the Campaigns shared with this user, and
  // — while acting as a guest — the way back to their own table.
  const workspacesLabel = t("access.workspaces");
  const guestCampaignId = user?.guest?.campaignId;
  const ownWorkspace =
    user?.guest && user.hasOwnTenant && matches(q, workspacesLabel, t("access.myWorkspace"));
  const sharedWorkspaces = (user?.guestWorkspaces ?? []).filter(
    (w) =>
      w.campaignId !== guestCampaignId &&
      matches(q, workspacesLabel, t("access.sharedWithMe"), w.campaignName, w.tenantName),
  );

  // The cast is offered once something is typed: with an empty field the list
  // is the map of the app, and a campaign's whole roster would bury it.
  const typed = q.trim() !== "";
  const cast = typed
    ? (rosterQ.data?.roster ?? []).filter((a) => matches(q, a.name, a.title, ...a.aliases))
    : [];

  const otherCampaigns = (campaignsQ.data?.campaigns ?? []).filter(
    (c) =>
      c.id !== activeId &&
      c.archivedAt === undefined &&
      matches(q, t("palette.switchCampaign", { name: c.name })),
  );

  const showNewCampaign = can.manage && matches(q, t("components.newCampaign"));
  const showLiveSession = liveAnywhere && matches(q, t("palette.goToLiveSession"));

  const nodes = nodesQ.data?.nodes ?? [];
  const transcriptHits = transcriptsQ.data?.hits ?? [];
  const semantic = transcriptsQ.data?.semantic ?? true; // no data yet ≠ degraded
  const highlightHits = highlightsQ.data?.hits ?? [];

  const settled = !nodesQ.isFetching && !transcriptsQ.isFetching && !highlightsQ.isFetching;
  const anyLocal =
    views.length > 0 ||
    screens.length > 0 ||
    cast.length > 0 ||
    otherCampaigns.length > 0 ||
    ownWorkspace ||
    sharedWorkspaces.length > 0 ||
    showNewCampaign ||
    showLiveSession;
  const anyResult = nodes.length > 0 || transcriptHits.length > 0 || highlightHits.length > 0;
  const anyError = nodesQ.error != null || transcriptsQ.error != null || highlightsQ.error != null;
  // "Nothing" is only said once the typed query is the one the server
  // answered — otherwise it would flash between a keystroke and its debounce.
  const caughtUp = q.trim() === debounced.trim();

  return (
    <div
      className="gx-palette__overlay"
      data-testid="command-palette"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div
        className="gx-palette"
        role="dialog"
        aria-modal="true"
        aria-label={t("palette.title")}
        ref={dialogRef}
        onKeyDown={trapTab}
      >
        <Command
          shouldFilter={false}
          label={t("palette.title")}
          value={slash ? selected : undefined}
          onValueChange={setSelected}
          onKeyDown={(e) => {
            if (e.key !== "Escape") return;
            // Marked as handled: a layer underneath that also listens for
            // Escape (the phone drawer) must not close on the same key.
            e.preventDefault();
            onClose();
          }}
        >
          <div className="gx-palette__search">
            <Search size={16} className="gx-palette__search-icon" aria-hidden="true" />
            <Command.Input
              ref={inputRef}
              className="gx-palette__input"
              placeholder={t("palette.placeholder")}
              value={q}
              onValueChange={edit}
              onKeyDown={completeOnTab}
              autoFocus
            />
          </div>
          {/* Always there for somebody who has Table Actions: a live region
              announces what changes inside it, so it exists before the first
              result does. Empty, it takes no room. */}
          {host !== null && <PaletteResult status={slash ? actionStatus : null} onRemedy={onCloseThen} />}
          <Command.List className="gx-palette__list">
            {slash && (
              <>
                {actionRows.length > 0 && (
                  <Command.Group heading={t("actions.groupHeading")}>
                    {actionRows.map((row, i) =>
                      row.kind === "state" ? (
                        <div key={rowValue(row, i)} className="gx-palette__hint">
                          {row.text}
                        </div>
                      ) : (
                        <Command.Item
                          key={rowValue(row, i)}
                          value={rowValue(row, i)}
                          className="gx-palette__item"
                          data-action-row=""
                          // Listed, never disabled: cmdk skips a disabled item,
                          // and the reason on the row is the point of it.
                          data-unavailable={rowReason(row) !== null ? "true" : undefined}
                          onSelect={() => pickActionRow(row)}
                        >
                          <ActionRowView row={row} />
                        </Command.Item>
                      ),
                    )}
                  </Command.Group>
                )}

                {lineQueryNow !== "" && groupError(t, t("palette.groupTranscripts"), linesQ.error)}
                {lineHits.length > 0 && (
                  <Command.Group heading={t("palette.groupTranscripts")}>
                    {lineHits.map((m, i) => {
                      const when = stamp(m.ts, lang);
                      return (
                        <Command.Item
                          key={`${m.sessionId}:${m.lineId}:${i}`}
                          value={`line:${m.sessionId}:${m.lineId}:${i}`}
                          className="gx-palette__item"
                          // Opens the line in its session, like a transcript
                          // hit of the ordinary search.
                          onSelect={() => go((nv) => nv.goScreen("session", { session: m.sessionId, line: m.lineId }))}
                        >
                          <span className="gx-palette__type-icon gx-palette__type-icon--plain" aria-hidden="true">
                            <ScrollText size={13} />
                          </span>
                          <span className="gx-palette__item-body">
                            <span className="gx-palette__item-title">{speakerName(m.who, m.kind, t)}</span>
                            <span className="gx-palette__snippet">{stripMarkdown(m.text)}</span>
                          </span>
                          {when != null && <span className="gx-palette__item-meta">{when}</span>}
                        </Command.Item>
                      );
                    })}
                  </Command.Group>
                )}
                {lineQueryNow !== "" &&
                  lineQueryNow === lineQuery &&
                  linesQ.isSuccess &&
                  !linesQ.isPlaceholderData &&
                  lineHits.length === 0 && (
                    <div className="gx-palette__empty">{t("palette.noResults", { query: lineQuery })}</div>
                  )}
              </>
            )}

            {!slash && (views.length > 0 || screens.length > 0) && (
              <Command.Group heading={goToLabel}>
                {views.map((d) => (
                  <Row
                    key={d.view}
                    value={`goto:view:${d.view}`}
                    icon={<d.icon size={14} />}
                    title={t(d.label)}
                    onSelect={() => go((n) => n.goCampaignView(d.view))}
                  />
                ))}
                {screens.map((d) => (
                  <Row
                    key={d.screen}
                    value={`goto:screen:${d.screen}`}
                    icon={<d.icon size={14} />}
                    title={t(d.label)}
                    onSelect={() => go((n) => n.goScreen(d.screen))}
                  />
                ))}
              </Command.Group>
            )}

            {!slash && cast.length > 0 && (
              <Command.Group heading={t("campaign.tabCast")}>
                {cast.map((a) => (
                  <Row
                    key={a.id}
                    value={`cast:${a.id}`}
                    icon={<UserRound size={14} />}
                    title={a.name}
                    meta={a.title || undefined}
                    // Lands on Cast with that NPC's editor open (?agent=).
                    onSelect={() => go((n) => n.goCampaignView("cast", { agent: a.id }))}
                  />
                ))}
              </Command.Group>
            )}

            {!slash && otherCampaigns.length > 0 && (
              <Command.Group heading={t("shell.navCampaigns")}>
                {otherCampaigns.map((c) => (
                  <Row
                    key={c.id}
                    value={`switch:${c.id}`}
                    icon={<ArrowRightLeft size={14} />}
                    title={t("palette.switchCampaign", { name: c.name })}
                    meta={c.system || undefined}
                    onSelect={() => onSwitchCampaign({ id: c.id, name: c.name })}
                  />
                ))}
              </Command.Group>
            )}

            {!slash && (ownWorkspace || sharedWorkspaces.length > 0) && (
              <Command.Group heading={workspacesLabel}>
                {ownWorkspace && (
                  <Row
                    value="workspace:own"
                    icon={<House size={14} />}
                    title={t("access.myWorkspace")}
                    onSelect={() => go((n) => n.goWorkspace(null))}
                  />
                )}
                {sharedWorkspaces.map((w) => (
                  <Row
                    key={w.campaignId}
                    value={`workspace:${w.campaignId}`}
                    icon={<Share2 size={14} />}
                    title={w.campaignName}
                    meta={w.tenantName}
                    onSelect={() => go((n) => n.goWorkspace(w.campaignId))}
                  />
                ))}
              </Command.Group>
            )}

            {!slash && (showNewCampaign || showLiveSession) && (
              <Command.Group heading={t("palette.groupActions")}>
                {showLiveSession && (
                  <Row
                    value="action:live-session"
                    icon={<Radio size={14} />}
                    title={t("palette.goToLiveSession")}
                    onSelect={() =>
                      go((n) => (liveCampaignId ? n.goCampaign(liveCampaignId, "session") : n.goScreen("session")))
                    }
                  />
                )}
                {showNewCampaign && (
                  <Row
                    value="action:new-campaign"
                    icon={<Plus size={14} />}
                    title={t("components.newCampaign")}
                    onSelect={onNewCampaign}
                  />
                )}
              </Command.Group>
            )}

            {!typed && (
              <div className="gx-palette__hint">
                {t(can.guest ? "access.paletteHint" : "palette.hint")}
                {host !== null && <span className="gx-palette__hint-line">{t("actions.paletteHint")}</span>}
              </div>
            )}

            {searching && !slash && (
              <>
                {groupError(t, t("palette.groupEntries"), nodesQ.error)}
                {groupError(t, t("palette.groupTranscripts"), transcriptsQ.error)}
                {groupError(t, t("palette.groupHighlights"), highlightsQ.error)}

                {nodes.length > 0 && (
                  <Command.Group heading={t("palette.groupEntries")}>
                    {nodes.map((n) => {
                      const meta = metaOf(n.nodeType);
                      return (
                        <Command.Item
                          key={n.id}
                          value={`node:${n.id}`}
                          className="gx-palette__item"
                          // Entry hits land on the World-wiki sub-view with
                          // ?node= naming the entry to open. The wiki keeps the
                          // param as its selection, so the entry stays linkable
                          // and Back returns to what was open before the jump.
                          onSelect={() => go((nv) => nv.goCampaignView("knowledge", { node: n.id }))}
                        >
                          <span
                            className="gx-palette__type-icon"
                            style={{ color: meta.color, background: alphaBg(meta.color) }}
                          >
                            <meta.Icon size={13} />
                          </span>
                          <span className="gx-palette__item-title">{n.name}</span>
                          <span className="gx-palette__item-meta">
                            {t(meta.labelKey)}
                            {n.gmPrivate && (
                              <span className="gx-palette__private" title={t("palette.gmPrivateBadge")}>
                                <Lock size={11} aria-label={t("palette.gmPrivateBadge")} />
                              </span>
                            )}
                          </span>
                        </Command.Item>
                      );
                    })}
                  </Command.Group>
                )}

                {transcriptHits.length > 0 && (
                  <Command.Group heading={t("palette.groupTranscripts")}>
                    {!semantic && (
                      <div className="gx-palette__degraded" data-testid="palette-degraded">
                        {t("palette.transcriptsDegraded")}
                      </div>
                    )}
                    {transcriptHits.map((h, i) => {
                      const when = stamp(h.at, lang);
                      const lead = h.who !== "" ? h.who : t("palette.transcriptAt", { when: when ?? "—" });
                      return (
                        <Command.Item
                          key={`${h.voiceSessionId}:${h.lineId}:${i}`}
                          value={`transcript:${h.voiceSessionId}:${h.lineId}:${i}`}
                          className="gx-palette__item"
                          disabled={h.voiceSessionId === ""}
                          onSelect={() => {
                            if (h.voiceSessionId === "") return;
                            go((nv) =>
                              nv.goScreen("session", {
                                session: h.voiceSessionId,
                                line: h.lineId !== "" ? h.lineId : undefined,
                              }),
                            );
                          }}
                        >
                          <span className="gx-palette__type-icon gx-palette__type-icon--plain">
                            <ScrollText size={13} />
                          </span>
                          <span className="gx-palette__item-body">
                            <span className="gx-palette__item-title">{lead}</span>
                            {/* Transcript snippets include Agent speech, which
                                can leak markdown; a one-line palette row can't
                                render it, so flatten. */}
                            <span className="gx-palette__snippet">{stripMarkdown(h.snippet)}</span>
                          </span>
                          {h.who !== "" && when != null && (
                            <span className="gx-palette__item-meta">{when}</span>
                          )}
                        </Command.Item>
                      );
                    })}
                  </Command.Group>
                )}

                {highlightHits.length > 0 && (
                  <Command.Group heading={t("palette.groupHighlights")}>
                    {highlightHits.map((h) => (
                      <Command.Item
                        key={h.id}
                        value={`highlight:${h.id}`}
                        className="gx-palette__item"
                        onSelect={() =>
                          go((nv) => nv.goScreen("session", { session: h.voiceSessionId, highlight: h.id }))
                        }
                      >
                        <span className="gx-palette__type-icon gx-palette__type-icon--plain">
                          <Sparkles size={13} />
                        </span>
                        <span className="gx-palette__item-body">
                          {/* Same flattening as the transcript snippets above:
                              the excerpt can quote Agent speech and the reason
                              is classifier output — both markdown-prone, and a
                              one-line row can't render it. */}
                          <span className="gx-palette__item-title">{stripMarkdown(h.excerpt)}</span>
                          {h.reason !== "" && (
                            <span className="gx-palette__snippet">{stripMarkdown(h.reason)}</span>
                          )}
                        </span>
                        <span className="gx-palette__item-meta">{stamp(h.startsAt, lang)}</span>
                      </Command.Item>
                    ))}
                  </Command.Group>
                )}
              </>
            )}

            {searching && !slash && caughtUp && settled && !anyResult && !anyError && !anyLocal && (
              <div className="gx-palette__empty">{t("palette.noResults", { query: debounced })}</div>
            )}
          </Command.List>

          {/* The keys the list answers to. Hidden on a touch screen (the
              stylesheet), where there are none to press. */}
          <div className="gx-palette__footer">
            <span>
              <kbd className="gx-palette-kbd">↑</kbd>
              <kbd className="gx-palette-kbd">↓</kbd>
              {t("palette.keyHintMove")}
            </span>
            <span>
              <kbd className="gx-palette-kbd">↵</kbd>
              {slash ? t("actions.keyHintRun") : t("palette.keyHintOpen")}
            </span>
            {slash && (
              <span>
                <kbd className="gx-palette-kbd">Tab</kbd>
                {t("actions.keyHintComplete")}
              </span>
            )}
            <span>
              <kbd className="gx-palette-kbd">Esc</kbd>
              {t("palette.keyHintClose")}
            </span>
          </div>
        </Command>
      </div>
    </div>
  );
}

// PaletteResult is the palette's status region in action mode: the dice a
// `/roll` showed (the field keeps the line, so Enter rolls again), a run that
// is under way, and why a line did not run. The sentence is in a role=status
// element that is always in the document; the dice tiles are decoration for it.
function PaletteResult({
  status,
  onRemedy,
}: {
  status: InlineStatus | null;
  /** A remedy leaves the palette: close first, then act. */
  onRemedy: (next: () => void) => void;
}) {
  const roll = status?.kind === "done" ? status.roll : undefined;
  const said =
    status === null || status.kind === "handoff" || (status.kind === "done" && roll) ? null : (status.message ?? null);
  const remedy = status?.kind === "refused" ? status.remedy : undefined;
  const empty = said === null && !roll;
  return (
    <div className={empty ? "gx-visually-hidden" : "gx-palette__result"} data-kind={status?.kind}>
      <p className="gx-palette__result-text" role="status">
        {status?.kind === "pending" && <Spinner size={14} />}
        {said}
      </p>
      <RollResult entry={roll} />
      {remedy && (
        <Button variant="secondary" size="sm" onClick={() => onRemedy(remedy.run)}>
          {remedy.label}
        </Button>
      )}
    </div>
  );
}

// Row is one navigation-layer item: an icon, a title, an optional quiet note.
function Row({
  value,
  icon,
  title,
  meta,
  onSelect,
}: {
  value: string;
  icon: ReactNode;
  title: string;
  meta?: string;
  onSelect: () => void;
}) {
  return (
    <Command.Item value={value} className="gx-palette__item" onSelect={onSelect}>
      <span className="gx-palette__type-icon gx-palette__type-icon--plain" aria-hidden="true">
        {icon}
      </span>
      <span className="gx-palette__item-title">{title}</span>
      {meta && <span className="gx-palette__item-meta">{meta}</span>}
    </Command.Item>
  );
}

// NewCampaignDialog is the palette's "New campaign" action: the same
// create-then-activate flow the switcher and the first-run card use
// (useCreateCampaign), in a dialog. It is mounted per use, so every open
// starts on a pristine form with no earlier attempt's error.
function NewCampaignDialog({ onClose }: { onClose: () => void }) {
  const { t } = useI18n();
  // The flow says what happened and opens the new campaign at its own URL
  // (#692) — a Voice Session live elsewhere defers nothing.
  const create = useCreateCampaign(() => onClose());

  return (
    <Dialog
      open
      onOpenChange={(next) => {
        if (!next && !create.pending) onClose();
      }}
      title={t("components.newCampaign")}
      description={t("palette.newCampaignDesc")}
      // A stray click on the backdrop must not throw away a typed name.
      closeOnOutsideClick={false}
    >
      <CreateCampaignForm
        onSubmit={(fields) => create.submit(fields)}
        pending={create.pending}
        error={create.error}
        autoFocusName
        onCancel={onClose}
      />
    </Dialog>
  );
}

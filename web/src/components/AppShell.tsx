import { Fragment, lazy, Suspense, useEffect, useId, useRef, useState, type KeyboardEvent as ReactKeyboardEvent } from "react";
import { Outlet, useParams } from "@tanstack/react-router";
import { useQuery } from "@connectrpc/connect-query";
import { Toaster } from "sonner";
import { Dices, PanelLeft, Search } from "lucide-react";

import { CampaignService } from "@gen/glyphoxa/management/v1/management_pb";

import { Button } from "./ui/Button";
import { Tooltip, TooltipProvider } from "./ui/Tooltip";
import { SidebarUser } from "./SidebarUser";
import { LegalFooter } from "./LegalFooter";
import { CampaignSwitcher } from "./CampaignSwitcher";
import { GuestWorkspaceSwitcher } from "./GuestWorkspaceSwitcher";
import { NewCampaignDialog } from "./NewCampaignDialog";
import { AssistantBar, type AssistantMode } from "./assistant/AssistantBar";
import { GuideSpotlight } from "./assistant/GuideSpotlight";
import { PaletteShortcut, isApplePlatform, paletteShortcut } from "./paletteShortcut";

// Lazy-loaded on first open (#832) so cmdk, CreateCampaignForm, Markdown, and
// @radix-ui/react-select stay out of the initial authenticated shell bundle.
const CommandPalette = lazy(() => import("./CommandPalette").then((m) => ({ default: m.CommandPalette })));
import { ConnectionBanner } from "./ConnectionBanner";
import { ThemePreviewBanner } from "./ThemePreviewBanner";
import { WallpaperLayer } from "./WallpaperLayer";
import type { CurrentUser } from "@/app/currentUser";
import { ScreenLink, type ShellScope } from "@/app/shellPaths";
import { ActionHost } from "@/actions/ActionHost";
import { capabilitiesFor } from "@/app/capabilities";
import {
  campaignDestination,
  campaignDestinationsFor,
  screenDestination,
  screenDestinationsFor,
} from "@/app/destinations";
import { useI18n } from "@/i18n";
import { isAtMost, watchBreakpoint } from "@/lib/breakpoints";
import { isNotFound } from "@/lib/connectError";
import { useAtMost } from "@/lib/useAtMost";
import {
  resolveCampaignTheme,
  resolveUserPersonalTheme,
  useAuthenticatedThemeScope,
  useTheme,
  useThemeMode,
  type WallpaperSurface,
} from "@/lib/theme";
import { useDocumentTitle } from "@/lib/useDocumentTitle";
import { formatElapsed, useElapsedSeconds, useLiveSession } from "@/lib/useLiveSession";
import { resolveSceneBackdrop } from "@/lib/sceneBackdrop";
import { isCampaignView, type CampaignView } from "@/screens/campaign/views";

import "./appShell.css";

// The persistent app shell — sidebar + topbar — ported from the handoff
// ui_kits/glyphoxa-web/shell.jsx (its inline styles lifted onto .gx-shell* /
// .gx-topbar* in styles/components.css; what the shell has grown since lives in
// ./appShell.css) and driven by TanStack Router's active route rather than page
// state (ADR-0018). The campaign lives in the path (/c/:campaignId/..., #692;
// `scope`), and every link the shell draws stays in it — except on the
// campaign-less entry tree (/t/default/...) a Tenant with no campaign yet is
// on. The sidebar
// user footer shows the real signed-in operator (ADR-0016), passed in by the
// AuthGate that wraps the shell.
//
// The sidebar is campaign-first (ADR-0063 amendment): a section labelled with
// the Active Campaign's name lists that campaign's views on EVERY screen — not
// only while the Campaign screen is open — then Session, and, pinned at the
// bottom, the Tenant-wide destinations: Campaigns and Setup — and, for a
// Platform Admin only, Admin (ADR-0065). The lists themselves are
// app/destinations.ts.
//
// For a Campaign Guest (ADR-0065: `user.guest` is set) the same shell shows
// ONLY what their Guest Rights open: the campaign section lists the shared
// views, Session becomes the read-only archive when transcripts or highlights
// are shared, and Campaigns, Setup and Admin are gone. The campaign is the one
// their Workspace names — the shell reads nothing a guest is refused (no
// Active Campaign, no suggestions count, no live-session poll) — and the
// switcher in the topbar says whose guest they are, on every screen.

// Visual chapters inside the campaign views group (Overview | World & Cast |
// Table & Prep | Manage | Guest's My character). Dividers are decorative
// (aria-hidden) and only appear when adjacent rendered items cross a boundary,
// so Campaign Guests never see stray leading, trailing, or empty dividers.
const CAMPAIGN_VIEW_GROUP: Record<CampaignView, number> = {
  overview: 0,
  cast: 1,
  scenes: 1,
  knowledge: 1,
  maps: 1,
  players: 2,
  proposals: 2,
  planning: 2,
  sharing: 3,
  settings: 3,
  character: 4,
};

// The desktop sidebar's hidden/shown choice, kept across reloads. It is a
// per-browser preference like the display language, and only the DESKTOP
// choice: on a drawer-sized viewport the sidebar always starts shut.
const SIDEBAR_PREF_KEY = "gx-sidebar-collapsed";

function readDesktopCollapsed(): boolean {
  try {
    return localStorage.getItem(SIDEBAR_PREF_KEY) === "1";
  } catch {
    return false; // storage unavailable (privacy mode): the default, shown
  }
}

function writeDesktopCollapsed(collapsed: boolean): void {
  try {
    if (collapsed) localStorage.setItem(SIDEBAR_PREF_KEY, "1");
    else localStorage.removeItem(SIDEBAR_PREF_KEY);
  } catch {
    // not persisted; the toggle still works for this visit
  }
}

// What Tab may land on inside the open drawer.
const FOCUSABLE =
  'a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), [tabindex]:not([tabindex="-1"])';

// How often the pending-suggestions count is re-read while a Voice Session is
// live — that is when the Butler and the NPCs file them. Idle, the count only
// moves when the GM reviews one (which invalidates the read) or refocuses the
// tab.
const PROPOSALS_REFETCH_MS = 60_000;

// The pending-suggestions read is ONE cache entry shared with the Suggestions
// view and the graph overlay, and React Query runs a refetch with the options
// of the observer that starts it — on a window refocus the first one
// subscribed, which is the shell. So the shell must not be stricter than they
// are: with a bare retry:false here, one failed refetch put the shared query in
// error and the Suggestions view swapped its whole list for an error line.
// Failures are retried like any other read; only the settled "this Tenant has
// no campaign yet" answer (CodeNotFound) is not — backing off on that would
// just delay the empty state.
const proposalsRetry = (count: number, err: unknown) => !isNotFound(err) && count < 3;

export function AppShell(props: { scope: ShellScope; user: CurrentUser }) {
  return (
    // One tooltip provider for the chrome: moving between neighbouring topbar
    // icons shows each tooltip at once after the first.
    <TooltipProvider>
      <Shell {...props} />
    </TooltipProvider>
  );
}

function Shell({ scope, user }: { scope: ShellScope; user: CurrentUser }) {
  const { t } = useI18n();
  const themeMode = useThemeMode();
  // Derived by hand rather than via Link activeProps so the mocked-router unit
  // test can observe it, and because the topbar needs the values anyway.
  const { screen, view } = useParams({ strict: false }) as { screen?: string; view?: string };
  const guest = user.guest;
  const can = capabilitiesFor(guest);
  // Filtered by who is signed in: a non-admin on /admin — or a guest on a view
  // that is not shared with them — gets the not-found page, and the topbar
  // must not title that page "Admin" or "Cast".
  const campaignViews = campaignDestinationsFor(user);
  const screens = screenDestinationsFor(user);
  const activeView =
    screen === "campaign" && isCampaignView(view) && campaignViews.some((d) => d.view === view)
      ? view
      : undefined;
  const activeScreen = screenDestination(screen, user);
  const activeWallpaperSurface: WallpaperSurface =
    screen === "session" ? "session" : activeView === "planning" ? "planning" : "app";
  useAuthenticatedThemeScope(scope.kind === "campaign", activeWallpaperSurface);
  const { setPersonalTheme, setCampaignTheme, setLiveSceneBackdrop } = useTheme();

  // The Active Campaign names the sidebar section, the breadcrumb and the
  // browser tab. retry:false like every other observer of this shared cache
  // entry (the switcher, Setup, Session), so a fresh install's CodeNotFound
  // settles at once whichever of them mounted first. Rendered from DATA, which
  // React Query retains through a failed background refetch — a transient blip
  // never blanks a name already shown.
  // A guest's campaign is the one their Workspace names: nothing to resolve.
  const activeQ = useQuery(
    CampaignService.method.getActiveCampaign,
    {},
    { retry: false, enabled: can.manage },
  );
  const campaignName = guest ? guest.campaignName : activeQ.data?.campaign?.name;
  const noCampaign = !guest && !activeQ.data && activeQ.isError && isNotFound(activeQ.error);

  // Hydrate ThemeProvider from live GetCurrentUser + GetActiveCampaign /
  // GuestWorkspace state (ADR-0076 §5, #874).
  useEffect(() => {
    setPersonalTheme(resolveUserPersonalTheme(user));
  }, [setPersonalTheme, user.defaultThemeId, user.defaultTheme]);

  useEffect(() => {
    setCampaignTheme(resolveCampaignTheme({ guest, campaign: activeQ.data?.campaign }));
  }, [setCampaignTheme, guest, activeQ.data?.campaign]);

  // Live and attention signals, on every screen. `live` is THIS campaign's
  // (the Session item's marker, the suggestions poll); the topbar pill is the
  // Tenant's: a session running in another campaign is shown too (#692).
  const { live, liveAnywhere, liveCampaignId, startedMs, activeScene } = useLiveSession();

  // Synchronize the live Voice Session's active Scene backdrop onto ThemeProvider
  // so WallpaperLayer displays it behind the Session and Planning screens and
  // reverts cleanly when the Scene ends or has no backdrop (ADR-0072 / ADR-0076).
  const scopedCampaignId = scope.kind === "campaign" ? scope.campaignId : (guest?.campaignId ?? activeQ.data?.campaign?.id);
  const liveSceneId = live && activeScene?.hasBackdrop ? activeScene.id : "";
  const liveSceneRev = live && activeScene?.hasBackdrop ? activeScene.backdropRev : "";
  const liveSceneName = live && activeScene?.hasBackdrop ? activeScene.name : "";
  useEffect(() => {
    if (!liveSceneId) {
      setLiveSceneBackdrop(null);
      return;
    }
    const surface = activeWallpaperSurface === "planning" ? "planning" : "session";
    setLiveSceneBackdrop(
      resolveSceneBackdrop(liveSceneId, surface, {
        rev: liveSceneRev,
        campaignId: scopedCampaignId,
        sceneName: liveSceneName,
      }),
    );
  }, [setLiveSceneBackdrop, liveSceneId, liveSceneRev, liveSceneName, scopedCampaignId, activeWallpaperSurface]);

  useEffect(() => {
    return () => setLiveSceneBackdrop(null);
  }, [setLiveSceneBackdrop]);
  // The same cache entry the Suggestions view reads, so approving or dismissing
  // one there moves this count without a second source of truth. A count that
  // cannot be read is simply not shown; a count already shown survives a failed
  // refetch (it is rendered from retained data).
  const proposalsQ = useQuery(
    CampaignService.method.listKnowledgeProposals,
    {},
    {
      staleTime: PROPOSALS_REFETCH_MS,
      retry: proposalsRetry,
      refetchInterval: live ? PROPOSALS_REFETCH_MS : false,
      // Suggestions are the GM's to review; a guest has no count to show.
      enabled: can.manage,
    },
  );
  const pendingSuggestions = proposalsQ.data?.proposals.length ?? 0;

  // What the topbar and the browser tab call this page. Campaign views and the
  // Session screen are about ONE campaign, so they carry its name; Campaigns
  // and Setup are Tenant-wide and do not.
  const pageTitle = activeView
    ? t(campaignDestination(activeView).label)
    : activeScreen
      ? t(activeScreen.title)
      : null;
  const crumbCampaign = activeView || screen === "session" ? campaignName : undefined;

  // "<View> · <Campaign> · Glyphoxa" — with several Glyphoxa tabs open, an
  // all-"Glyphoxa" tab strip is a guessing game, and two campaigns' Cast tabs
  // are no better. The hook hands the tab back to the bare product name when
  // the shell unmounts: a lapsed session leaves by an in-app navigation to
  // /login, and that page must not inherit a campaign's name.
  useDocumentTitle(pageTitle, crumbCampaign);

  // A new screen or view starts at its top. .gx-content is the scroll
  // container (the shell itself never scrolls), so without this a GM who
  // scrolled down the wiki would land halfway down Cast.
  const contentRef = useRef<HTMLElement>(null);
  useEffect(() => {
    if (contentRef.current) contentRef.current.scrollTop = 0;
  }, [screen, view]);

  // Sidebar collapse (#88 slice 4). On narrow viewports the sidebar is an
  // off-canvas drawer the topbar toggle opens; on wide viewports the toggle
  // hides it for focus. State lives on data-collapsed so the CSS breakpoints
  // (and the unit test) read it without media-query support.
  //
  // The two layouts have different defaults, and crossing the breakpoint
  // applies the one that belongs to the side just entered: the drawer starts
  // shut, the desktop sidebar as the GM last left it (remembered across
  // reloads). Without that reset a window narrowed to phone width and widened
  // again kept the drawer's "shut" as the desktop state — a sidebar gone until
  // someone found the toggle. (matchMedia is absent in jsdom → the shell is on
  // the desktop layout under test unless a test stubs it.)
  const [drawer, setDrawer] = useState(() => isAtMost("drawer"));
  const [collapsed, setCollapsed] = useState(() => (isAtMost("drawer") ? true : readDesktopCollapsed()));
  useEffect(
    () =>
      watchBreakpoint("drawer", (nowDrawer) => {
        setDrawer(nowDrawer);
        setCollapsed(nowDrawer ? true : readDesktopCollapsed());
      }),
    [],
  );
  const drawerOpen = drawer && !collapsed;

  const toggleSidebar = () => {
    const next = !collapsed;
    setCollapsed(next);
    if (!drawer) writeDesktopCollapsed(next);
  };

  // The open drawer behaves like the modal layer it looks like: focus moves
  // into it, Tab stays in it, Escape and the scrim close it, the page behind
  // is inert (see .gx-main below), and closing hands focus back to the toggle
  // that opened it. Before this a keyboard user who opened it was left on the
  // toggle, behind the scrim, tabbing through a page they could not see.
  const sidebarRef = useRef<HTMLElement>(null);
  const toggleRef = useRef<HTMLButtonElement>(null);
  const wasDrawerOpen = useRef(false);
  useEffect(() => {
    if (drawerOpen && !wasDrawerOpen.current) {
      sidebarRef.current?.querySelector<HTMLElement>(FOCUSABLE)?.focus();
    } else if (!drawerOpen && wasDrawerOpen.current) {
      // Only if focus is still in the drawer (or nowhere): a dialog the GM
      // opened from the account menu has taken it on purpose.
      const active = document.activeElement;
      if (!active || active === document.body || sidebarRef.current?.contains(active)) {
        toggleRef.current?.focus();
      }
    }
    wasDrawerOpen.current = drawerOpen;
  }, [drawerOpen]);

  useEffect(() => {
    if (!drawerOpen) return;
    const onKey = (e: KeyboardEvent) => {
      // defaultPrevented: something on top of the drawer (the account menu, a
      // dialog, the palette) took this Escape for itself.
      if (e.key === "Escape" && !e.defaultPrevented) setCollapsed(true);
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [drawerOpen]);

  const trapDrawerTab = (e: ReactKeyboardEvent<HTMLElement>) => {
    if (!drawerOpen || e.key !== "Tab") return;
    const root = sidebarRef.current;
    // A menu or dialog portalled out of the drawer reports its keys here too
    // (React events follow the component tree); those manage their own focus.
    if (!root || !root.contains(e.target as Node)) return;
    const focusables = root.querySelectorAll<HTMLElement>(FOCUSABLE);
    if (focusables.length === 0) return;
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

  // The Ctrl+K palette, lifted so the topbar's search button can open it too —
  // a keyboard chord alone is undiscoverable and unreachable on touch.
  const [paletteOpen, setPaletteOpen] = useState(false);
  const [paletteMounted, setPaletteMounted] = useState(false);
  // What the palette's field holds when it opens: empty, except when the App
  // Assistant opens it with a Table Action line typed in (ADR-0080).
  const [paletteQuery, setPaletteQuery] = useState("");
  const openPalette = (initialQuery?: string) => {
    setPaletteQuery(initialQuery ?? "");
    setPaletteMounted(true);
    setPaletteOpen(true);
  };
  const onPaletteOpenChange = (open: boolean) => {
    setPaletteOpen(open);
    if (!open) setPaletteQuery("");
  };

  // What the App Assistant can open besides the palette (ADR-0080): the
  // account menu's Appearance dialog and — for the GM — New campaign. Its
  // bar's mode decides how much room the content keeps at its bottom edge.
  const [appearanceOpen, setAppearanceOpen] = useState(false);
  const [newCampaignOpen, setNewCampaignOpen] = useState(false);
  const [assistantMode, setAssistantMode] = useState<AssistantMode>("collapsed");
  // Bootstrap Ctrl/Cmd+K listener before CommandPalette has ever mounted; once
  // mounted, CommandPalette owns its own toggle listener.
  useEffect(() => {
    if (paletteMounted) return;
    const onKey = (e: KeyboardEvent) => {
      if ((e.ctrlKey || e.metaKey) && !e.shiftKey && !e.altKey && e.key.toLowerCase() === "k") {
        e.preventDefault();
        setPaletteMounted(true);
        setPaletteOpen(true);
      }
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [paletteMounted]);
  // Below the "stack" breakpoint the search button is down to its icon, and
  // only then does it need a tooltip to say what it is.
  const searchIconOnly = useAtMost("stack");

  // On the drawer breakpoint a nav tap should navigate AND shut the drawer —
  // otherwise it keeps covering the screen it just navigated to. On wide
  // viewports this is a no-op so the sidebar stays put.
  const closeDrawerOnMobile = () => {
    if (drawer) setCollapsed(true);
  };

  const sectionLabelId = useId();
  const sidebarId = useId();

  const shell = (
    <div
      className="gx-shell"
      data-collapsed={collapsed ? "true" : undefined}
      data-drawer-open={drawerOpen ? "true" : undefined}
    >
      <WallpaperLayer />
      <button
        type="button"
        className="gx-shell__scrim"
        aria-hidden="true"
        tabIndex={-1}
        onClick={() => setCollapsed(true)}
      />
      <aside className="gx-sidebar" id={sidebarId} ref={sidebarRef} onKeyDown={trapDrawerTab}>
        {/* The brand is the way home: the tenant index, which opens the
            campaign's Overview. */}
        <ScreenLink
          className="gx-sidebar__brand"
          scope={scope}
          aria-label={t("shell.home")}
          onClick={closeDrawerOnMobile}
        >
          <span className="gx-sidebar__sigil">
            <Dices size={16} />
          </span>
          <span className="gx-sidebar__wordmark">Glyphoxa</span>
        </ScreenLink>

        <nav className="gx-nav" aria-label={t("shell.navLabel")}>
          <div className="gx-nav__main">
            {/* The campaign's views — always rendered, whatever screen is open,
                so World wiki is one click from Session or Setup (ADR-0063
                amendment). The group is named by its heading: "Campaign" plus
                the Active Campaign's name. */}
            <div className="gx-nav__section" role="group" aria-labelledby={sectionLabelId}>
              <div className="gx-nav__section-head" id={sectionLabelId}>
                <span className="gx-overline">{t("shell.navCampaign")}</span>
                {campaignName ? (
                  // title: the name ellipsizes in a fixed-width sidebar.
                  <span className="gx-nav__section-name" title={campaignName}>
                    {campaignName}
                  </span>
                ) : noCampaign ? (
                  <span className="gx-nav__section-name gx-nav__section-name--none">
                    {t("shell.noCampaign")}
                  </span>
                ) : activeQ.isPending ? (
                  <span className="gx-skeleton" data-testid="nav-campaign-loading" />
                ) : null}
                {guest && (
                  <span className="gx-nav__section-guest" title={guest.tenantName}>
                    {t("access.guestOfTenant", { tenant: guest.tenantName })}
                  </span>
                )}
              </div>
              <div className="gx-nav__sub">
                {campaignViews.map((d, index) => {
                  const Icon = d.icon;
                  const label = t(d.label);
                  const isActive = activeView === d.view;
                  const count = d.view === "proposals" ? pendingSuggestions : 0;
                  const prev = index > 0 ? campaignViews[index - 1] : undefined;
                  const showDivider =
                    prev !== undefined && CAMPAIGN_VIEW_GROUP[d.view] !== CAMPAIGN_VIEW_GROUP[prev.view];
                  return (
                    <Fragment key={d.view}>
                      {showDivider && <div className="gx-nav__subrule" aria-hidden="true" />}
                      <ScreenLink
                        className="gx-nav__subitem"
                        scope={scope}
                        screen="campaign"
                        view={d.view}
                        data-guide-target={`nav.${d.view}`}
                        data-active={isActive ? "true" : undefined}
                        aria-current={isActive ? "page" : undefined}
                        // The count rides in the accessible name ("Suggestions,
                        // 3 pending"); the pill below is its visual twin.
                        aria-label={count > 0 ? t("shell.suggestionsPending", { label, count }) : undefined}
                        onClick={closeDrawerOnMobile}
                      >
                        <Icon size={16} aria-hidden="true" />
                        <span className="gx-nav__label">{label}</span>
                        {count > 0 && (
                          <span className="gx-nav__count" aria-hidden="true">
                            {count > 99 ? "99+" : count}
                          </span>
                        )}
                      </ScreenLink>
                    </Fragment>
                  );
                })}
              </div>
            </div>

            <div className="gx-nav__rule" aria-hidden="true" />

            {screens.filter((d) => d.screen === "session").map((d) => {
              const Icon = d.icon;
              return (
                <ScreenLink
                  key={d.screen}
                  className="gx-nav__item"
                  scope={scope}
                  screen={d.screen}
                  data-guide-target={`nav.${d.screen}`}
                  data-active={screen === d.screen ? "true" : undefined}
                  aria-current={screen === d.screen ? "page" : undefined}
                  onClick={closeDrawerOnMobile}
                >
                  <Icon size={16} aria-hidden="true" />
                  <span className="gx-nav__label">{t(d.label)}</span>
                  {live && <NavLiveMarker startedMs={startedMs} />}
                </ScreenLink>
              );
            })}
          </div>

          {/* Tenant-wide destinations, pinned under the scrolling list. */}
          <div className="gx-nav__foot">
            {screens.filter((d) => d.screen !== "session").map((d) => {
              const Icon = d.icon;
              return (
                <ScreenLink
                  key={d.screen}
                  className="gx-nav__item"
                  scope={scope}
                  screen={d.screen}
                  data-guide-target={`nav.${d.screen}`}
                  data-active={screen === d.screen ? "true" : undefined}
                  aria-current={screen === d.screen ? "page" : undefined}
                  onClick={closeDrawerOnMobile}
                >
                  <Icon size={16} aria-hidden="true" />
                  <span className="gx-nav__label">{t(d.label)}</span>
                </ScreenLink>
              );
            })}
          </div>
        </nav>

        <SidebarUser
          user={user}
          campaignId={scope.kind === "campaign" ? scope.campaignId : undefined}
          appearanceOpen={appearanceOpen}
          onAppearanceOpenChange={setAppearanceOpen}
        />
      </aside>

      {/* inert while the drawer is open: it is covered by the scrim, so it
          must be out of the tab order and out of a screen reader's reach too. */}
      <div className="gx-main" inert={drawerOpen} data-assistant={assistantMode}>
        <header className="gx-topbar">
          {/* Tooltip, not title: it also shows on keyboard focus. (Not an
              IconButton: that one keeps its tooltip shut while aria-expanded
              is true, which for this toggle is whenever the sidebar is open.) */}
          <Tooltip content={t("shell.toggleSidebar")} side="bottom">
            <Button
              ref={toggleRef}
              variant="ghost"
              size="sm"
              className="gx-topbar__toggle"
              data-guide-target="topbar.sidebar-toggle"
              aria-label={t("shell.toggleSidebar")}
              aria-expanded={!collapsed}
              aria-controls={sidebarId}
              onClick={toggleSidebar}
              iconStart={<PanelLeft size={17} />}
            />
          </Tooltip>
          <div className="gx-topbar__titles">
            {pageTitle && crumbCampaign ? (
              // "<Campaign> / <View>": which campaign this page is about, then
              // where in it. The campaign crumb leads to its Overview — except
              // on the Overview itself, where a link to the current page would
              // be a dead control.
              <nav className="gx-crumbs" aria-label={t("shell.breadcrumb")}>
                <ol>
                  <li className="gx-crumbs__campaign">
                    {activeView === "overview" || guest ? (
                      // (A guest has no Overview to be led to.)
                      <span title={crumbCampaign}>{crumbCampaign}</span>
                    ) : (
                      <ScreenLink scope={scope} screen="campaign" view="overview" title={crumbCampaign}>
                        {crumbCampaign}
                      </ScreenLink>
                    )}
                  </li>
                  <li className="gx-crumbs__page" aria-current="page">
                    <span className="gx-crumbs__sep" aria-hidden="true">
                      /
                    </span>
                    <span className="gx-topbar__title">{pageTitle}</span>
                  </li>
                </ol>
              </nav>
            ) : (
              <div className="gx-topbar__title">{pageTitle ?? "Glyphoxa"}</div>
            )}
          </div>
          {/* A Voice Session is live and the GM is somewhere else — another
              screen, or another campaign of the Tenant (#692): say so, and
              offer the way there. On that session's own Session screen the
              screen's controls already do. */}
          {liveAnywhere && !(live && screen === "session") && (
            <LivePill
              scope={liveCampaignId ? { kind: "campaign", campaignId: liveCampaignId } : scope}
              startedMs={startedMs}
            />
          )}
          {/* The palette's visible door. On a wide bar it reads as a search
              field with its shortcut on a key cap; below the "stack"
              breakpoint it is down to the icon (the words are clipped, not
              removed, so its accessible name never changes) and a tooltip
              says what it is. */}
          <Tooltip
            content={t("palette.openSearch", { shortcut: paletteShortcut(t) })}
            side="bottom"
            disabled={!searchIconOnly}
          >
            <button
              type="button"
              className="gx-topbar__search"
              data-guide-target="topbar.search"
              aria-keyshortcuts={isApplePlatform() ? "Meta+K" : "Control+K"}
              aria-haspopup="dialog"
              onClick={() => openPalette()}
            >
              <Search size={14} aria-hidden="true" />
              <span className="gx-topbar__search-label">{t("palette.searchButton")}</span>
              <PaletteShortcut className="gx-topbar__search-kbd" decorative />
            </button>
          </Tooltip>
          {/* The Active-Campaign switcher lives on every screen (#266a): the
              titles' flex:1 pushes it to the topbar's right edge. The display
              language used to sit beside it; it is in the account menu now
              (sidebar footer), where a once-chosen preference belongs. */}
          {guest ? <GuestWorkspaceSwitcher user={user} /> : <CampaignSwitcher />}
        </header>

        {/* "You are offline" / "Can't reach Glyphoxa" (#695), between the bar
            and the screen so it is seen from everywhere and covers nothing. */}
        <ConnectionBanner />
        <ThemePreviewBanner />

        <main className="gx-content" ref={contentRef}>
          <Outlet />
          {/* Impressum / Datenschutz / Nutzungsbedingungen on every app screen
              (#518) — German law wants them reachable from anywhere, not
              buried in a settings page. Inside the scrolling area, after the
              screen: as a fixed strip under it, it cost every screen a row of
              height and sat on top of the last lines of a long page on a
              phone. (The account menu links the same three documents.) */}
          <LegalFooter />
        </main>

        {/* The App Assistant (ADR-0080): bottom-center of this column, so it
            centres over the content and never under the sidebar. Inside the
            shell, so a visitor who is not signed in never gets one, and inert
            with the rest of the column while the drawer is open. */}
        <AssistantBar
          user={user}
          scope={scope}
          screen={screen}
          view={view}
          campaignName={campaignName}
          onOpenPalette={openPalette}
          onOpenAppearance={() => setAppearanceOpen(true)}
          onNewCampaign={() => setNewCampaignOpen(true)}
          onModeChange={setAssistantMode}
        />
      </div>

      {/* The Interactive Guide's spotlight (ADR-0080), portalled over the page. */}
      <GuideSpotlight />
      {!guest && <NewCampaignDialog open={newCampaignOpen} onOpenChange={setNewCampaignOpen} />}

      {/* The Ctrl/Cmd+K palette (#591). Mounted in the shell like the Toaster —
          the global-overlay convention — so it is reachable from every
          authenticated screen and never renders for an unauthenticated visitor
          (the shell sits inside the AuthGate). Closed it renders nothing and
          fires no RPCs, so screen tests stay clean. */}
      {paletteMounted && (
        <Suspense fallback={null}>
          <CommandPalette
            open={paletteOpen}
            onOpenChange={onPaletteOpenChange}
            platformAdmin={user.isPlatformAdmin}
            initialQuery={paletteQuery}
          />
        </Suspense>
      )}

      {/* Single toast host for the whole app (ADR-0017: sonner). Mounted here, not
          in Providers, so the screen unit tests that render without the shell get a
          clean DOM and their deterministic inline cues instead of toast portals.
          On a drawer-sized viewport toasts come in at the top, with a close
          button: at the bottom they cover the controls a thumb is on (a chat
          composer, a Save bar), and there is no hover to pause them, so the
          GM needs a way to put one away. */}
      <Toaster
        theme={themeMode}
        richColors
        position={drawer ? "top-center" : "bottom-right"}
        // Bottom-right toasts rise above the assistant bar's row.
        offset={drawer ? undefined : { bottom: assistantMode === "minimized" ? 58 : 74 }}
        closeButton={drawer}
        toastOptions={{ closeButtonAriaLabel: t("common.dismiss") }}
      />
    </div>
  );
  // Table Actions (ADR-0070) are the GM's: the host wraps the screen and the
  // palette, the two places one can be run from. A Campaign Guest gets none —
  // no host, so neither surface offers any. Mounting it reads nothing: it
  // shares the live-session entry this shell already polls.
  return guest ? shell : <ActionHost>{shell}</ActionHost>;
}

// The clocks are their own components on purpose: useElapsedSeconds re-renders
// its caller every second, and that caller must not be the whole shell.

// NavLiveMarker is the live cue on the sidebar's Session item: a pulsing dot
// and the session's running time. The word "Live" is there for screen readers;
// sighted users read the dot.
function NavLiveMarker({ startedMs }: { startedMs: number | null }) {
  const { t } = useI18n();
  const elapsed = useElapsedSeconds(startedMs);
  return (
    <span className="gx-nav__live" data-testid="nav-live">
      <span className="gx-live-dot" aria-hidden="true" />
      <span className="gx-shell__sr">{t("shell.live")}</span>
      {startedMs != null && <span className="gx-nav__live-time">{formatElapsed(elapsed)}</span>}
    </span>
  );
}

// LivePill is the topbar's "Live 01:12:40 · Open session" link to the live
// session's Session screen — in its own campaign, which may not be this tab's
// (then there is no clock: the scoped read carries no session row for it). As
// the bar narrows it sheds its parts from the right — the words,
// then the clock, then "Live", down to the pulsing dot — but only VISUALLY
// (see the width steps in appShell.css): the link keeps its full accessible
// name at every width, and the title gives a pointer user the same on hover.
function LivePill({ scope, startedMs }: { scope: ShellScope; startedMs: number | null }) {
  const { t } = useI18n();
  const elapsed = useElapsedSeconds(startedMs);
  return (
    <ScreenLink
      className="gx-live-pill"
      scope={scope}
      screen="session"
      title={`${t("shell.live")} · ${t("shell.openSession")}`}
    >
      <span className="gx-live-dot" aria-hidden="true" />
      <span className="gx-live-pill__label">{t("shell.live")}</span>
      {startedMs != null && <span className="gx-live-pill__time">{formatElapsed(elapsed)}</span>}
      <span className="gx-live-pill__more">
        <span aria-hidden="true">·</span> {t("shell.openSession")}
      </span>
    </ScreenLink>
  );
}

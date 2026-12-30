import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from "react";

import { registerGuardedSearchKeys } from "@/lib/navigationGuard";
import { DEFAULT_CAMPAIGN_VIEW, type CampaignView } from "@/screens/campaign/views";

// The navigation seam between screens and the router (ADR-0063 amendment).
//
// Screens never import @tanstack/react-router: they ask useScreenNav() to go
// somewhere or to keep a selection in the URL, and the route layer
// (RouterScreenNav, mounted by the tenant layout) turns that into real
// navigations. (The shell's own chrome is the exception: AppShell and the
// not-found page render the router's Link — a real anchor the browser can open
// in a new tab — and the account menu calls useNavigate to leave for /login,
// which is not a screen. The command palette moves through this seam.) Two
// things fall out of that:
//
//   - a screen test needs no router and no router mock — outside a provider
//     the hook answers with an inert default (empty search, no-op moves), and
//     a test that wants to observe navigation mounts MemoryScreenNav;
//   - the URL shape stays one file's business. The campaign moved onto the
//     path (/c/:campaignId, #692) without a screen changing: a screen that
//     needs the campaign reads `campaignId`, and opening another one is
//     goCampaign — a navigation like any other.
//
// This module is deliberately router-free. The router-bound provider lives in
// ./RouterScreenNav.tsx.

/**
 * The search vocabulary a screen may read and write. Every key is an id:
 *
 *   node      a World-wiki entry (Campaign · knowledge)
 *   agent     a cast member (Campaign · cast)
 *   map       a map (Campaign · maps)
 *   thread    a planning-chat thread (Campaign · planning)
 *   session   a Voice Session (Session)
 *   line      a Transcript Line within `session` (Session; one-shot)
 *   highlight a Session Highlight within `session` (Session; one-shot)
 *   tab       a Session screen tab ("transcript" | "highlights" | "recordings" | "board")
 */
export type ScreenSearch = {
  node?: string;
  session?: string;
  line?: string;
  highlight?: string;
  tab?: string;
  map?: string;
  thread?: string;
  agent?: string;
};

export const SCREEN_SEARCH_KEYS = [
  "node",
  "session",
  "line",
  "highlight",
  "tab",
  "map",
  "thread",
  "agent",
] as const satisfies readonly (keyof ScreenSearch)[];

/**
 * The top-level screens under /c/:campaignId/ (#692). `admin` exists only for a
 * Platform Admin (ADR-0065): app/destinations.ts marks it, and the route
 * renders the not-found page for everyone else.
 */
export const SCREENS = ["campaign", "session", "campaigns", "configuration", "admin"] as const;
export type ScreenName = (typeof SCREENS)[number];

export type ScreenNav = {
  /** The campaign the URL is about (/c/:campaignId); undefined on the entry tree. */
  campaignId?: string;
  /** The screen the URL is on, when it is one of ours. */
  screen?: ScreenName;
  /** The Campaign sub-view the URL is on (only under the campaign screen). */
  view?: CampaignView;
  /** The current, validated search params. */
  search: ScreenSearch;
  /**
   * Changes search params on the CURRENT screen, keeping every key the patch
   * does not name. A key patched to `undefined` is removed. `replace` rewrites
   * the history entry instead of pushing one — use it for the one-shot
   * "consume then strip" keys; leave it off for a selection the Back button
   * should step through.
   */
  setSearch: (patch: ScreenSearch, opts?: { replace?: boolean }) => void;
  /** Goes to a top-level screen (`campaign` lands on its default view). */
  goScreen: (screen: ScreenName, search?: ScreenSearch) => void;
  /** Goes to a Campaign sub-view. */
  goCampaignView: (view: CampaignView, search?: ScreenSearch) => void;
  /**
   * Opens another campaign (#692). Without a screen it keeps the current
   * screen and view; with one it opens that screen's default (`campaign`: its
   * Overview). The search is always dropped: a selection names a row of ONE
   * campaign (ADR-0063). `discarded`: the GM already agreed to drop unsaved
   * edits (useCampaignSwitch asked), so the route guard does not ask again.
   */
  goCampaign: (campaignId: string, screen?: ScreenName, opts?: { discarded?: boolean }) => void;
  /**
   * Opens another Workspace (ADR-0065): a Campaign the user is a Campaign Guest
   * of, by its id, or — with null — their own. It is a navigation like the
   * others (the Workspace follows the campaign the path names), so unsaved
   * edits are asked about first; the WorkspaceGate then switches the session
   * and drops everything cached for the Workspace being left.
   */
  goWorkspace: (guestCampaignId: string | null, opts?: { discarded?: boolean }) => void;
};

const NOOP_NAV: ScreenNav = {
  search: {},
  setSearch: () => {},
  goScreen: () => {},
  goCampaignView: () => {},
  goCampaign: () => {},
  goWorkspace: () => {},
};

const ScreenNavContext = createContext<ScreenNav>(NOOP_NAV);

/** Hands a ScreenNav implementation to everything below. */
export function ScreenNavProvider({ value, children }: { value: ScreenNav; children: ReactNode }) {
  return <ScreenNavContext.Provider value={value}>{children}</ScreenNavContext.Provider>;
}

/**
 * The navigation seam. Inert outside a provider, so a component under test
 * renders without a router.
 */
export function useScreenNav(): ScreenNav {
  return useContext(ScreenNavContext);
}

/**
 * Declares search keys as this component's guarded selection state for as long
 * as it is mounted: while an editor reports unsaved edits, a navigation that
 * changes one of them (browser Back to the previous entry, a palette jump) asks
 * first, exactly like a navigation to another screen does.
 */
export function useGuardedSearchKeys(...keys: (keyof ScreenSearch)[]): void {
  // The keys are a call-site constant; joining them keeps the effect from
  // re-running on every render's fresh rest array.
  const signature = keys.join(",");
  useEffect(
    () => registerGuardedSearchKeys(signature === "" ? [] : signature.split(",")),
    [signature],
  );
}

/** Drops the keys whose value is undefined or empty. */
export function compactSearch(search: ScreenSearch): ScreenSearch {
  const out: ScreenSearch = {};
  for (const key of SCREEN_SEARCH_KEYS) {
    const value = search[key];
    if (typeof value === "string" && value !== "") out[key] = value;
  }
  return out;
}

export type ScreenLocation = {
  campaignId?: string;
  screen?: ScreenName;
  view?: CampaignView;
  search: ScreenSearch;
};

/**
 * An in-memory ScreenNav: the stand-in for the route layer in tests (and
 * anywhere a screen is mounted outside the router). It holds the location in
 * state and applies the same rules the router-bound provider does, so a test
 * drives real navigation semantics — setSearch keeping the other keys, a view
 * change dropping the search — without a router.
 *
 *   <MemoryScreenNav initial={{ screen: "campaign", view: "cast" }} onNavigate={spy}>
 *     {(loc) => <Campaign view={loc.view} />}
 *   </MemoryScreenNav>
 */
export function MemoryScreenNav({
  initial,
  onNavigate,
  onWorkspace,
  children,
}: {
  initial?: Partial<ScreenLocation>;
  /** Called with every location the tree navigates to. */
  onNavigate?: (next: ScreenLocation, opts: { replace: boolean; discarded?: boolean }) => void;
  /** Called with the Workspace the tree asks to open (null: the user's own). */
  onWorkspace?: (guestCampaignId: string | null, opts?: { discarded?: boolean }) => void;
  children: ReactNode | ((location: ScreenLocation) => ReactNode);
}) {
  const [location, setLocation] = useState<ScreenLocation>(() => ({
    campaignId: initial?.campaignId,
    screen: initial?.screen,
    view: initial?.view,
    search: compactSearch(initial?.search ?? {}),
  }));

  const move = useCallback(
    (next: ScreenLocation, replace: boolean, discarded?: boolean) => {
      setLocation(next);
      onNavigate?.(next, discarded === undefined ? { replace } : { replace, discarded });
    },
    [onNavigate],
  );

  const nav = useMemo<ScreenNav>(
    () => ({
      campaignId: location.campaignId,
      screen: location.screen,
      view: location.view,
      search: location.search,
      setSearch: (patch, opts) =>
        move(
          { ...location, search: compactSearch({ ...location.search, ...patch }) },
          opts?.replace ?? false,
        ),
      goScreen: (screen, search) =>
        move(
          {
            campaignId: location.campaignId,
            screen,
            // The router lands a bare /campaign on its default view.
            view: screen === "campaign" ? DEFAULT_CAMPAIGN_VIEW : undefined,
            search: compactSearch(search ?? {}),
          },
          false,
        ),
      goCampaignView: (view, search) =>
        move({ campaignId: location.campaignId, screen: "campaign", view, search: compactSearch(search ?? {}) }, false),
      goCampaign: (campaignId, screen, opts) => {
        const next = screen ?? location.screen ?? "campaign";
        const view =
          next !== "campaign" ? undefined : screen === undefined ? (location.view ?? DEFAULT_CAMPAIGN_VIEW) : DEFAULT_CAMPAIGN_VIEW;
        move({ campaignId, screen: next, view, search: {} }, false, opts?.discarded);
      },
      goWorkspace: (guestCampaignId, opts) => onWorkspace?.(guestCampaignId, opts),
    }),
    [location, move, onWorkspace],
  );

  return (
    <ScreenNavProvider value={nav}>
      {typeof children === "function" ? children(location) : children}
    </ScreenNavProvider>
  );
}

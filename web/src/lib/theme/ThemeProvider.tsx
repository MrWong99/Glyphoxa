import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";

import type { ThemeMode } from "./mode";
import { resolveActiveTheme, resolveSurfaceWallpaper, type ResolvedWallpaper } from "./resolver";
import { BUILTIN_THEMES, isSafeWallpaperUrl, type ThemeDefinition, type WallpaperSurface } from "./schema";
import {
  FORCE_PERSONAL_KEY,
  STRONG_VEIL_KEY,
  applyThemeToDocument,
  isAuthenticatedThemePath,
  readForcePersonalPref,
  readStrongVeilPref,
  resetDocumentTheme,
  syncWallpaperRootAttrs,
  writeForcePersonalPref,
  writePaintCache,
  writeStrongVeilPref,
} from "./storage";

// React ThemeProvider & useTheme() hook (ADR-0076 §§4–5, #873).
//
// Manages runtime Theme resolution (hybrid GM + Campaign Guest + Live Preview
// precedence), browser-local accessibility toggles (`gx-theme-force-personal`,
// `gx-theme-strong-veil`), paint-cache persistence, and strict unauthenticated
// route isolation (forcing Arcane Dark whenever outside AppShell).

interface AuthenticatedScopeState {
  active: boolean;
  inCampaignScope: boolean;
  surface: WallpaperSurface;
}

export interface ThemeContextValue {
  /** Resolved active Theme; always Arcane Dark when unauthenticated. */
  activeTheme: ThemeDefinition;
  /** Effective `"dark" | "light"` mode of `activeTheme`. */
  mode: ThemeMode;
  /** Current authenticated wallpaper surface (`app`, `session`, or `planning`). */
  activeSurface: WallpaperSurface;
  /** Resolved effective wallpaper for the current surface (Scene backdrop or Theme wallpaper; null when unauthenticated or none). */
  activeWallpaper: ResolvedWallpaper | null;
  /** Resolved wallpaper from the active Theme alone (used as graceful fallback if a Scene backdrop fails to load). */
  themeWallpaper: ResolvedWallpaper | null;
  /** Whether an authenticated app shell is currently active. */
  authenticated: boolean;
  /** Whether the user is currently inside a Campaign Scope (`/c/:campaignId/...`). */
  inCampaignScope: boolean;

  /** In-memory Live Preview theme (highest precedence; never persisted). */
  livePreview: ThemeDefinition | null;
  setLivePreview: (theme: ThemeDefinition | null) => void;
  clearLivePreview: () => void;

  /** User's Personal default Theme (`users.default_theme_id`). */
  personalTheme: ThemeDefinition | null;
  setPersonalTheme: (theme: ThemeDefinition | null) => void;

  /** Active Campaign's bound Theme (`campaigns.theme_id`). */
  campaignTheme: ThemeDefinition | null;
  setCampaignTheme: (theme: ThemeDefinition | null) => void;

  /** Browser-local "Force my personal theme" override (`gx-theme-force-personal`). */
  forcePersonal: boolean;
  setForcePersonal: (enabled: boolean) => void;

  /** Browser-local "Strong contrast veil" toggle (`gx-theme-strong-veil`). */
  strongVeil: boolean;
  setStrongVeil: (enabled: boolean) => void;

  /** Live Voice Session active Scene backdrop (overrides `session` and `planning` wallpapers). */
  liveSceneBackdrop: ResolvedWallpaper | null;
  setLiveSceneBackdrop: (backdrop: ResolvedWallpaper | null) => void;

  /**
   * Planning screen local Scene backdrop override (`planning` surface only):
   * - `null`: follow the live session's active Scene backdrop (or Theme default when idle)
   * - `"theme"`: explicitly show the Theme's normal `planning` wallpaper
   * - `ResolvedWallpaper`: show the GM-picked prepared Scene's backdrop
   */
  setPlanningSceneBackdrop: (backdrop: ResolvedWallpaper | "theme" | null) => void;

  /** Internal seam called by AppShell to activate/update/deactivate theming. */
  setAuthenticatedScope: (scope: AuthenticatedScopeState) => void;

  /** Internal seam called by the root router layout to report pathname changes. */
  setRoutePathname: (pathname: string) => void;
}

const DEFAULT_SCOPE: AuthenticatedScopeState = {
  active: false,
  inCampaignScope: false,
  surface: "app",
};

const noop = () => {};

const FALLBACK_CONTEXT: ThemeContextValue = {
  activeTheme: BUILTIN_THEMES["arcane-dark"],
  mode: "dark",
  activeSurface: "app",
  activeWallpaper: null,
  themeWallpaper: null,
  authenticated: false,
  inCampaignScope: false,
  livePreview: null,
  setLivePreview: noop,
  clearLivePreview: noop,
  personalTheme: null,
  setPersonalTheme: noop,
  campaignTheme: null,
  setCampaignTheme: noop,
  forcePersonal: false,
  setForcePersonal: noop,
  strongVeil: false,
  setStrongVeil: noop,
  liveSceneBackdrop: null,
  setLiveSceneBackdrop: noop,
  setPlanningSceneBackdrop: noop,
  setAuthenticatedScope: noop,
  setRoutePathname: noop,
};

const ThemeContext = createContext<ThemeContextValue>(FALLBACK_CONTEXT);

export interface ThemeProviderProps {
  children: ReactNode;
  initialPersonalTheme?: ThemeDefinition | null;
  initialCampaignTheme?: ThemeDefinition | null;
  initialLivePreview?: ThemeDefinition | null;
  initialAuthenticated?: boolean;
  initialInCampaignScope?: boolean;
  initialSurface?: WallpaperSurface;
  initialPathname?: string;
}

export function ThemeProvider({
  children,
  initialPersonalTheme = null,
  initialCampaignTheme = null,
  initialLivePreview = null,
  initialAuthenticated = false,
  initialInCampaignScope = false,
  initialSurface = "app",
  initialPathname,
}: ThemeProviderProps) {
  const [personalTheme, setPersonalTheme] = useState<ThemeDefinition | null>(initialPersonalTheme);
  const [campaignTheme, setCampaignTheme] = useState<ThemeDefinition | null>(initialCampaignTheme);
  const [livePreview, setLivePreview] = useState<ThemeDefinition | null>(initialLivePreview);
  const [liveSceneBackdrop, setLiveSceneBackdropState] = useState<ResolvedWallpaper | null>(null);
  const [planningSceneBackdrop, setPlanningSceneBackdropState] = useState<ResolvedWallpaper | "theme" | null>(null);
  const [forcePersonal, setForcePersonalState] = useState<boolean>(() => readForcePersonalPref());
  const [strongVeil, setStrongVeilState] = useState<boolean>(() => readStrongVeilPref());
  const [routePathname, setRoutePathnameState] = useState<string>(
    () => initialPathname ?? (typeof window !== "undefined" ? window.location.pathname : "/"),
  );
  const [scope, setScope] = useState<AuthenticatedScopeState>({
    active: initialAuthenticated,
    inCampaignScope: initialInCampaignScope,
    surface: initialSurface,
  });
  const wasAuthenticatedRef = useRef<boolean>(initialAuthenticated);

  const setForcePersonal = useCallback((enabled: boolean) => {
    writeForcePersonalPref(enabled);
    setForcePersonalState(enabled);
  }, []);

  const setStrongVeil = useCallback((enabled: boolean) => {
    writeStrongVeilPref(enabled);
    setStrongVeilState(enabled);
  }, []);

  const clearLivePreview = useCallback(() => {
    setLivePreview(null);
  }, []);

  const setLiveSceneBackdrop = useCallback((next: ResolvedWallpaper | null) => {
    const safe = next && isSafeWallpaperUrl(next.src) ? next : null;
    setLiveSceneBackdropState((prev) =>
      prev?.src === safe?.src &&
      prev?.surface === safe?.surface &&
      prev?.veil === safe?.veil &&
      prev?.label === safe?.label
        ? prev
        : safe,
    );
  }, []);

  const setPlanningSceneBackdrop = useCallback((next: ResolvedWallpaper | "theme" | null) => {
    const safe = next === "theme" ? "theme" : next && isSafeWallpaperUrl(next.src) ? next : null;
    setPlanningSceneBackdropState((prev) => {
      if (prev === safe) return prev;
      if (prev && safe && prev !== "theme" && safe !== "theme") {
        if (prev.src === safe.src && prev.surface === safe.surface && prev.veil === safe.veil) return prev;
      }
      return safe;
    });
  }, []);

  const setAuthenticatedScope = useCallback((next: AuthenticatedScopeState) => {
    setScope((prev) =>
      prev.active === next.active &&
      prev.inCampaignScope === next.inCampaignScope &&
      prev.surface === next.surface
        ? prev
        : next,
    );
  }, []);

  const setRoutePathname = useCallback((pathname: string) => {
    setRoutePathnameState((prev) => (prev === pathname ? prev : pathname));
  }, []);

  // Stay synchronized across tabs when local toggles change.
  useEffect(() => {
    if (typeof window === "undefined") return;
    const onStorage = (e: StorageEvent) => {
      if (e.key === null || e.key === FORCE_PERSONAL_KEY) {
        setForcePersonalState(readForcePersonalPref());
      }
      if (e.key === null || e.key === STRONG_VEIL_KEY) {
        setStrongVeilState(readStrongVeilPref());
      }
    };
    window.addEventListener("storage", onStorage);
    return () => window.removeEventListener("storage", onStorage);
  }, []);

  const activeTheme = useMemo<ThemeDefinition>(() => {
    if (!scope.active) return BUILTIN_THEMES["arcane-dark"];
    return resolveActiveTheme({
      livePreview,
      forcePersonal,
      inCampaignScope: scope.inCampaignScope,
      campaignTheme,
      personalTheme,
    });
  }, [scope.active, scope.inCampaignScope, livePreview, forcePersonal, campaignTheme, personalTheme]);

  const mode: ThemeMode = activeTheme.kind === "builtin" ? activeTheme.mode : activeTheme.manifest.mode;

  const themeWallpaper = useMemo<ResolvedWallpaper | null>(() => {
    if (!scope.active) return null;
    return resolveSurfaceWallpaper(activeTheme, scope.surface);
  }, [scope.active, activeTheme, scope.surface]);

  const activeWallpaper = useMemo<ResolvedWallpaper | null>(() => {
    if (!scope.active) return null;
    // Live Preview in Theme Studio always previews the Theme's own wallpaper.
    if (livePreview !== null) return themeWallpaper;
    if (scope.surface === "session") {
      return liveSceneBackdrop ? { ...liveSceneBackdrop, surface: "session" } : themeWallpaper;
    }
    if (scope.surface === "planning") {
      if (planningSceneBackdrop === "theme") return themeWallpaper;
      if (planningSceneBackdrop !== null) return { ...planningSceneBackdrop, surface: "planning" };
      return liveSceneBackdrop ? { ...liveSceneBackdrop, surface: "planning" } : themeWallpaper;
    }
    return themeWallpaper;
  }, [scope.active, scope.surface, livePreview, themeWallpaper, liveSceneBackdrop, planningSceneBackdrop]);

  // Apply resolved theme to `:root`, sync `<meta>` tags, and update paint cache
  // (never persisting transient Live Preview overlays).
  //
  // Boot-flash & 401-redirect contract:
  // - While waiting for async AuthGate + lazy AppShell on an authenticated path
  //   (`!scope.active && !wasAuthenticated && isAuthenticatedThemePath(pathname)`),
  //   keep the paint cache hydrated by `main.tsx` untouched so there is no
  //   Light -> Dark -> Light flash on reload.
  // - If the route is unauthenticated (initial load OR a client-side 401
  //   redirect to `/login` before AppShell ever mounts) OR `scope.active`
  //   transitions `true -> false`, reset cleanly to Arcane Dark.
  const isLivePreview = scope.active && livePreview !== null;
  useEffect(() => {
    if (!scope.active) {
      if (wasAuthenticatedRef.current || !isAuthenticatedThemePath(routePathname)) {
        wasAuthenticatedRef.current = false;
        resetDocumentTheme();
      }
      return;
    }
    wasAuthenticatedRef.current = true;
    const snapshot = applyThemeToDocument(activeTheme);
    if (!activeWallpaper) {
      syncWallpaperRootAttrs({ hasWallpaper: false });
    }
    if (!isLivePreview) {
      writePaintCache(snapshot);
    }
  }, [scope.active, routePathname, activeTheme, activeWallpaper, isLivePreview]);

  const value = useMemo<ThemeContextValue>(
    () => ({
      activeTheme,
      mode,
      activeSurface: scope.surface,
      activeWallpaper,
      themeWallpaper,
      authenticated: scope.active,
      inCampaignScope: scope.inCampaignScope,
      livePreview,
      setLivePreview,
      clearLivePreview,
      personalTheme,
      setPersonalTheme,
      campaignTheme,
      setCampaignTheme,
      forcePersonal,
      setForcePersonal,
      strongVeil,
      setStrongVeil,
      liveSceneBackdrop,
      setLiveSceneBackdrop,
      setPlanningSceneBackdrop,
      setAuthenticatedScope,
      setRoutePathname,
    }),
    [
      activeTheme,
      mode,
      scope.surface,
      activeWallpaper,
      themeWallpaper,
      scope.active,
      scope.inCampaignScope,
      livePreview,
      clearLivePreview,
      personalTheme,
      campaignTheme,
      forcePersonal,
      setForcePersonal,
      strongVeil,
      setStrongVeil,
      liveSceneBackdrop,
      setLiveSceneBackdrop,
      setPlanningSceneBackdrop,
      setAuthenticatedScope,
      setRoutePathname,
    ],
  );

  return <ThemeContext.Provider value={value}>{children}</ThemeContext.Provider>;
}

/** Reads and controls the runtime Theme Engine state. */
export function useTheme(): ThemeContextValue {
  return useContext(ThemeContext);
}

/**
 * Registers an authenticated app shell with `ThemeProvider` while mounted,
 * and reverts to unauthenticated Arcane Dark automatically on unmount (e.g.
 * navigating to `/login` or legal pages).
 */
export function useAuthenticatedThemeScope(inCampaignScope: boolean, surface: WallpaperSurface): void {
  const { setAuthenticatedScope } = useTheme();
  useEffect(() => {
    setAuthenticatedScope({ active: true, inCampaignScope, surface });
  }, [setAuthenticatedScope, inCampaignScope, surface]);

  useEffect(() => {
    return () => {
      setAuthenticatedScope(DEFAULT_SCOPE);
    };
  }, [setAuthenticatedScope]);
}

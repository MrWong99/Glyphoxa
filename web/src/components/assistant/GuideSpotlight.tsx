import { useEffect, useId, useLayoutEffect, useRef, useState, useSyncExternalStore, type CSSProperties } from "react";
import { createPortal } from "react-dom";
import { X } from "lucide-react";

import { Button } from "@/components/ui/Button";
import { useI18n } from "@/i18n";
import { scrollBehavior } from "@/lib/reducedMotion";
import { findGuideElement, type GuideTargetId } from "./guideTargets";

import "./guideSpotlight.css";

// The Interactive Guide's spotlight (ADR-0080): when the App Assistant says
// "this is where you start a session", the element carrying
// data-guide-target="session.start" gets a pulsing ring, the rest of the page
// dims, and a callout next to it says what it is.
//
// The element may not exist yet — the assistant navigates to its screen
// first, and screens load lazily — so it is looked for on every DOM change
// for up to FIND_TIMEOUT_MS. Found, it is scrolled into view and followed
// through scrolling and resizing. Not found, the callout still says what the
// assistant wanted to show, and that it is not on screen right now.
//
// Nothing is blocked: the ring and the dimming take no pointer events, so the
// highlighted control is clickable through them. A click anywhere outside the
// callout, Escape, or the Dismiss button puts the spotlight away.

export type Spotlight = { targetId: GuideTargetId; title: string; description: string };

type Shown = Spotlight & { seq: number };

let shown: Shown | null = null;
let seq = 0;
const listeners = new Set<() => void>();

function set(next: Shown | null) {
  shown = next;
  for (const l of listeners) l();
}

/** Points the spotlight at a guide target (replacing any spotlight already up). */
export function showSpotlight(spot: Spotlight) {
  set({ ...spot, seq: ++seq });
}

export function dismissSpotlight() {
  if (shown) set(null);
}

function subscribe(l: () => void) {
  listeners.add(l);
  return () => listeners.delete(l);
}

const getShown = () => shown;

/** How long a target may take to appear (a navigation, a lazy screen chunk). */
export const FIND_TIMEOUT_MS = 3_000;

/** Room around the element inside the ring, px. */
const RING_PAD = 6;
const CALLOUT_WIDTH = 320;
const GAP = 12;

export function GuideSpotlight() {
  const spot = useSyncExternalStore(subscribe, getShown, getShown);
  if (!spot) return null;
  return createPortal(<Overlay key={spot.seq} spot={spot} />, document.body);
}

type Box = { top: number; left: number; width: number; height: number };

function boxOf(el: HTMLElement): Box {
  const r = el.getBoundingClientRect();
  return { top: r.top, left: r.left, width: r.width, height: r.height };
}

function Overlay({ spot }: { spot: Shown }) {
  const { t } = useI18n();
  const titleId = useId();
  const [el, setEl] = useState<HTMLElement | null>(null);
  const [missing, setMissing] = useState(false);
  const [box, setBox] = useState<Box | null>(null);
  const calloutRef = useRef<HTMLDivElement>(null);

  // Find the element: now, then on every DOM change, until the deadline.
  useEffect(() => {
    const first = findGuideElement(spot.targetId);
    if (first) {
      setEl(first);
      return;
    }
    let done = false;
    const check = () => {
      if (done) return;
      const found = findGuideElement(spot.targetId);
      if (found) {
        done = true;
        observer.disconnect();
        clearTimeout(timer);
        setEl(found);
      }
    };
    const observer = new MutationObserver(check);
    observer.observe(document.body, { childList: true, subtree: true, attributes: true, attributeFilter: ["data-guide-target"] });
    const timer = setTimeout(() => {
      done = true;
      observer.disconnect();
      setMissing(true);
    }, FIND_TIMEOUT_MS);
    return () => {
      done = true;
      observer.disconnect();
      clearTimeout(timer);
    };
  }, [spot.targetId]);

  // Found: bring it into view and follow it.
  useLayoutEffect(() => {
    if (!el) return;
    el.scrollIntoView?.({ block: "center", inline: "nearest", behavior: scrollBehavior() });
    let frame = 0;
    const measure = () => {
      cancelAnimationFrame(frame);
      frame = requestAnimationFrame(() => {
        // The screen went away under it (a navigation): look again, or give up.
        if (!el.isConnected) {
          const again = findGuideElement(spot.targetId);
          if (again) setEl(again);
          else setMissing(true);
          return;
        }
        setBox(boxOf(el));
      });
    };
    setBox(boxOf(el));
    window.addEventListener("scroll", measure, true);
    window.addEventListener("resize", measure);
    const ro = typeof ResizeObserver === "function" ? new ResizeObserver(measure) : null;
    ro?.observe(el);
    // Smooth scrolling moves it for a moment after the call; follow that too.
    const settle = setTimeout(measure, 450);
    return () => {
      cancelAnimationFrame(frame);
      clearTimeout(settle);
      window.removeEventListener("scroll", measure, true);
      window.removeEventListener("resize", measure);
      ro?.disconnect();
    };
  }, [el, spot.targetId]);

  // Escape and click-away put it away. Escape is taken (preventDefault) so the
  // assistant bar under it does not collapse on the same key.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape" || e.defaultPrevented) return;
      e.preventDefault();
      e.stopPropagation();
      dismissSpotlight();
    };
    const onPointer = (e: PointerEvent) => {
      if (calloutRef.current?.contains(e.target as Node)) return;
      dismissSpotlight();
    };
    document.addEventListener("keydown", onKey, true);
    // The pointer listener is added a tick later: the click that asked for
    // the spotlight (a "Show me" chip) must not be the click that closes it.
    const timer = setTimeout(() => document.addEventListener("pointerdown", onPointer, true), 0);
    return () => {
      clearTimeout(timer);
      document.removeEventListener("keydown", onKey, true);
      document.removeEventListener("pointerdown", onPointer, true);
    };
  }, []);

  const searching = !el && !missing;
  const ring = box && el ? ringStyle(box) : null;
  const callout = calloutStyle(ring);

  return (
    <div className="gx-guide" data-testid="guide-spotlight" data-target={spot.targetId}>
      {ring ? (
        <div className="gx-guide__ring" style={ring} aria-hidden="true" />
      ) : (
        !searching && <div className="gx-guide__dim" aria-hidden="true" />
      )}
      {!searching && (
        <div
          ref={calloutRef}
          className="gx-guide__callout"
          style={callout}
          role="dialog"
          aria-modal="false"
          aria-labelledby={titleId}
          data-placement={ring ? undefined : "floating"}
        >
          <div className="gx-guide__head">
            <p className="gx-guide__title" id={titleId}>
              {spot.title || t("assistant.guideDefaultTitle")}
            </p>
            <button
              type="button"
              className="gx-guide__close"
              aria-label={t("common.dismiss")}
              onClick={() => dismissSpotlight()}
            >
              <X size={14} aria-hidden="true" />
            </button>
          </div>
          {spot.description && <p className="gx-guide__desc">{spot.description}</p>}
          {missing && <p className="gx-guide__missing">{t("assistant.guideNotVisible")}</p>}
          <div className="gx-guide__actions">
            <Button size="sm" variant="secondary" onClick={() => dismissSpotlight()}>
              {t("assistant.guideGotIt")}
            </Button>
          </div>
        </div>
      )}
    </div>
  );
}

function ringStyle(box: Box): Box {
  return {
    top: box.top - RING_PAD,
    left: box.left - RING_PAD,
    width: box.width + RING_PAD * 2,
    height: box.height + RING_PAD * 2,
  };
}

/** Below the ring when it fits, else above it; clamped into the viewport. Centered when there is no ring. */
function calloutStyle(ring: Box | null): CSSProperties | undefined {
  if (!ring || typeof window === "undefined") return undefined;
  const vw = window.innerWidth || 1024;
  const vh = window.innerHeight || 768;
  const width = Math.min(CALLOUT_WIDTH, vw - 2 * GAP);
  const left = Math.min(Math.max(GAP, ring.left + ring.width / 2 - width / 2), vw - width - GAP);
  const below = ring.top + ring.height + GAP;
  const roomBelow = vh - below;
  if (roomBelow >= 160 || roomBelow >= ring.top) {
    return { left, width, top: Math.min(below, vh - GAP - 120) };
  }
  return { left, width, bottom: Math.max(GAP, vh - ring.top + GAP) };
}

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { act, render, screen, fireEvent } from "@testing-library/react";

import {
  applyReduceMotionAttr,
  initReduceMotion,
  prefersReducedMotion,
  readReduceMotionPref,
  scrollBehavior,
  setReduceMotionPref,
  systemPrefersReducedMotion,
  useReduceMotion,
} from "./reducedMotion";

function stubMatchMedia(initialMatches: boolean) {
  let matches = initialMatches;
  const listeners = new Set<() => void>();
  const mql = {
    get matches() {
      return matches;
    },
    media: "(prefers-reduced-motion: reduce)",
    addEventListener: (_event: string, fn: () => void) => listeners.add(fn),
    removeEventListener: (_event: string, fn: () => void) => listeners.delete(fn),
  };
  vi.stubGlobal(
    "matchMedia",
    vi.fn((query: string) =>
      query === "(prefers-reduced-motion: reduce)"
        ? mql
        : { matches: false, media: query, addEventListener: () => {}, removeEventListener: () => {} },
    ),
  );
  return {
    setMatches(next: boolean) {
      matches = next;
      for (const fn of listeners) fn();
    },
  };
}

function Probe() {
  const { reduced, systemReduced, effectiveReduced, toggle } = useReduceMotion();
  return (
    <div>
      <span data-testid="reduced">{String(reduced)}</span>
      <span data-testid="system">{String(systemReduced)}</span>
      <span data-testid="effective">{String(effectiveReduced)}</span>
      <button type="button" onClick={toggle}>
        Toggle motion
      </button>
    </div>
  );
}

beforeEach(() => {
  localStorage.clear();
  document.documentElement.removeAttribute("data-reduce-motion");
});

afterEach(() => {
  vi.unstubAllGlobals();
  localStorage.clear();
  document.documentElement.removeAttribute("data-reduce-motion");
});

describe("reducedMotion preference (#833 / ADR-0017)", () => {
  it("defaults to off when nothing is stored and OS has no preference", () => {
    expect(readReduceMotionPref()).toBe(false);
    expect(systemPrefersReducedMotion()).toBe(false);
    expect(prefersReducedMotion()).toBe(false);
    expect(scrollBehavior()).toBe("smooth");
    expect(initReduceMotion()).toBe(false);
    expect(document.documentElement.hasAttribute("data-reduce-motion")).toBe(false);
  });

  it("initReduceMotion applies data-reduce-motion=true from stored preference before paint", () => {
    localStorage.setItem("gx-reduce-motion", "1");
    expect(initReduceMotion()).toBe(true);
    expect(document.documentElement.getAttribute("data-reduce-motion")).toBe("true");
    expect(prefersReducedMotion()).toBe(true);
    expect(scrollBehavior()).toBe("auto");
  });

  it("setReduceMotionPref persists to localStorage and toggles the root attribute", () => {
    setReduceMotionPref(true);
    expect(localStorage.getItem("gx-reduce-motion")).toBe("1");
    expect(document.documentElement.getAttribute("data-reduce-motion")).toBe("true");

    setReduceMotionPref(false);
    expect(localStorage.getItem("gx-reduce-motion")).toBeNull();
    expect(document.documentElement.hasAttribute("data-reduce-motion")).toBe(false);
  });

  it("useReduceMotion reacts to in-app toggles and live OS media query changes", () => {
    const media = stubMatchMedia(false);
    render(<Probe />);

    expect(screen.getByTestId("reduced")).toHaveTextContent("false");
    expect(screen.getByTestId("system")).toHaveTextContent("false");
    expect(screen.getByTestId("effective")).toHaveTextContent("false");
    expect(document.documentElement.hasAttribute("data-reduce-motion")).toBe(false);

    // Explicit in-app toggle flips data-reduce-motion="true" and scrollBehavior().
    fireEvent.click(screen.getByRole("button", { name: "Toggle motion" }));
    expect(screen.getByTestId("reduced")).toHaveTextContent("true");
    expect(screen.getByTestId("effective")).toHaveTextContent("true");
    expect(document.documentElement.getAttribute("data-reduce-motion")).toBe("true");
    expect(scrollBehavior()).toBe("auto");

    // Turning the explicit toggle back off removes the root attribute.
    fireEvent.click(screen.getByRole("button", { name: "Toggle motion" }));
    expect(screen.getByTestId("reduced")).toHaveTextContent("false");
    expect(screen.getByTestId("effective")).toHaveTextContent("false");
    expect(document.documentElement.hasAttribute("data-reduce-motion")).toBe(false);

    // OS prefers-reduced-motion: reduce flips effectiveReduced and scrollBehavior()
    // even when the explicit toggle is off.
    act(() => media.setMatches(true));
    expect(screen.getByTestId("system")).toHaveTextContent("true");
    expect(screen.getByTestId("effective")).toHaveTextContent("true");
    expect(scrollBehavior()).toBe("auto");

    act(() => media.setMatches(false));
    expect(screen.getByTestId("effective")).toHaveTextContent("false");
    expect(scrollBehavior()).toBe("smooth");
  });

  it("applyReduceMotionAttr cleanly sets and clears the attribute", () => {
    applyReduceMotionAttr(true);
    expect(document.documentElement.getAttribute("data-reduce-motion")).toBe("true");
    applyReduceMotionAttr(false);
    expect(document.documentElement.hasAttribute("data-reduce-motion")).toBe(false);
  });
});

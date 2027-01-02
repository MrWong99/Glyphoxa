import "@testing-library/jest-dom/vitest";
import { configure } from "@testing-library/react";
import { beforeEach } from "vitest";

// Testing Library's default 1000ms asyncUtilTimeout occasionally expires by
// 40-80ms on the first lazy-route render under 4-vCPU CI load (workspace.test).
// Raising the ceiling to 3000ms costs zero time on passing assertions and keeps
// sharded CI runs flake-free.
configure({ asyncUtilTimeout: 3000 });

import { loadCatalog } from "./src/i18n";
import { MockEventSource } from "./src/test/mockEventSource";

// The German catalog is its own lazily fetched chunk in the app (src/i18n).
// Tests that render in German expect the strings on the FIRST render, the way
// main.tsx guarantees them in production by loading the catalog before it
// mounts — so load it once up front here too.
await loadCatalog("de");

// jsdom does not implement HTMLMediaElement.play(); the Preview-voice helper
// (src/lib/audio.ts) fires it fire-and-forget. Stub it so the noise stays out of
// the test output — the observable behaviour under test is the PreviewVoice RPC
// call, not real playback.
if (typeof HTMLMediaElement !== "undefined") {
  HTMLMediaElement.prototype.play = () => Promise.resolve();
  HTMLMediaElement.prototype.pause = () => {};
}

// jsdom implements neither ResizeObserver nor Element.scrollIntoView; cmdk (the
// Voice Combobox, #88 slice 2) uses both. Stub them so the filterable popover
// mounts and highlights items under test — the observable behaviour is the
// filtering/selection, not layout measurement.
if (typeof globalThis.ResizeObserver === "undefined") {
  globalThis.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver;
}
if (typeof Element !== "undefined" && !Element.prototype.scrollIntoView) {
  Element.prototype.scrollIntoView = () => {};
}

// jsdom 31.1+ implements Pointer Capture APIs on Element.prototype, but its
// simulated mouse has no pressed buttons so setPointerCapture throws
// NotFoundError when Radix Select (the KG entry Type picker, #129) opens its
// listbox under synthetic events. Override unconditionally so the dropdown
// mounts and its options remain selectable under test — the observable
// behaviour is the chosen NodeType, not pointer capture.
if (typeof Element !== "undefined") {
  const el = Element.prototype as unknown as Record<string, unknown>;
  el.hasPointerCapture = () => false;
  el.setPointerCapture = () => {};
  el.releasePointerCapture = () => {};
}

// jsdom 31.1+ implements window.matchMedia against a fixed 1024px viewport,
// which matches BREAKPOINTS.stack (1100px) and flips desktop component tests
// into stacked/sheet mode. Default tests to a desktop viewport (matches: false);
// responsive and reduced-motion tests stub window.matchMedia explicitly.
if (typeof window !== "undefined") {
  window.matchMedia = (query: string) =>
    ({
      matches: false,
      media: query,
      onchange: null,
      addListener: () => {},
      removeListener: () => {},
      addEventListener: () => {},
      removeEventListener: () => {},
      dispatchEvent: () => false,
    }) as MediaQueryList;
}

// jsdom has no EventSource; the Session screen opens one for the live transcript
// (#73). Install the mock globally so every test renders without crashing, and a
// transcript test can drive frames via MockEventSource.last().
globalThis.EventSource = MockEventSource as unknown as typeof EventSource;

// Default snapshot fetch: a benign empty-but-live transcript so a session-active
// render never hits the network. Transcript tests override globalThis.fetch.
beforeEach(() => {
  MockEventSource.reset();
  globalThis.fetch = (async () =>
    new Response(JSON.stringify({ lines: [], status: "live", typing: { active: false, label: "" } }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    })) as typeof fetch;
});

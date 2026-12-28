import { afterEach, describe, it, expect, vi } from "vitest";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { createRouterTransport } from "@connectrpc/connect";

import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { FIND_TIMEOUT_MS, GuideSpotlight, dismissSpotlight, showSpotlight } from "./GuideSpotlight";

// The Interactive Guide's spotlight (ADR-0080).

afterEach(() => {
  act(() => dismissSpotlight());
  vi.useRealTimers();
  vi.restoreAllMocks();
  document.querySelectorAll("[data-test-target]").forEach((el) => el.remove());
});

function renderSpotlight() {
  return render(
    <Providers transport={createRouterTransport(() => {})} queryClient={makeQueryClient()}>
      <GuideSpotlight />
    </Providers>,
  );
}

/** A control carrying a guide target, outside the React tree (as a screen's would be). */
function placeTarget(id: string, label = "Add NPC"): HTMLButtonElement {
  const el = document.createElement("button");
  el.textContent = label;
  el.setAttribute("data-guide-target", id);
  el.setAttribute("data-test-target", "");
  document.body.appendChild(el);
  return el;
}

const spotlight = () => screen.queryByTestId("guide-spotlight");
const callout = () => screen.queryByRole("dialog");
/** Lets the deferred click-away listener attach (it waits one tick). */
const tick = () => act(() => new Promise<void>((r) => setTimeout(r, 0)));

describe("GuideSpotlight", () => {
  it("renders nothing until something is shown", () => {
    renderSpotlight();
    expect(spotlight()).toBeNull();
  });

  it("rings the target and says what it is", () => {
    const el = placeTarget("cast.new-npc");
    const scroll = vi.spyOn(el, "scrollIntoView");
    renderSpotlight();
    act(() => showSpotlight({ targetId: "cast.new-npc", title: "Add an NPC", description: "Click here to create one." }));

    expect(spotlight()).toHaveAttribute("data-target", "cast.new-npc");
    expect(callout()).toHaveAccessibleName("Add an NPC");
    expect(screen.getByText("Click here to create one.")).toBeInTheDocument();
    expect(document.querySelector(".gx-guide__ring")).not.toBeNull();
    expect(screen.queryByText("It isn't visible on this page right now.")).not.toBeInTheDocument();
    expect(scroll).toHaveBeenCalled();
  });

  it("uses a default title when the assistant gave none", () => {
    placeTarget("wiki.search");
    renderSpotlight();
    act(() => showSpotlight({ targetId: "wiki.search", title: "", description: "" }));
    expect(callout()).toHaveAccessibleName("Here it is");
  });

  it("waits for a target that appears later (a navigation, a lazy screen)", async () => {
    renderSpotlight();
    act(() => showSpotlight({ targetId: "scenes.new", title: "New scene", description: "" }));
    // Still looking: no callout yet, and no "not visible" claim.
    expect(spotlight()).not.toBeNull();
    expect(callout()).toBeNull();

    placeTarget("scenes.new", "New scene");
    expect(await screen.findByRole("dialog")).toHaveAccessibleName("New scene");
    expect(document.querySelector(".gx-guide__ring")).not.toBeNull();
    expect(screen.queryByText("It isn't visible on this page right now.")).not.toBeInTheDocument();
  });

  it("says the target isn't visible once the find deadline passes", () => {
    vi.useFakeTimers();
    renderSpotlight();
    act(() => showSpotlight({ targetId: "maps.new", title: "Add a map", description: "Upload one." }));
    expect(callout()).toBeNull();

    act(() => vi.advanceTimersByTime(FIND_TIMEOUT_MS - 1));
    expect(callout()).toBeNull();
    act(() => vi.advanceTimersByTime(1));
    expect(callout()).toHaveAccessibleName("Add a map");
    expect(screen.getByText("Upload one.")).toBeInTheDocument();
    expect(screen.getByText("It isn't visible on this page right now.")).toBeInTheDocument();
    expect(document.querySelector(".gx-guide__ring")).toBeNull();
    expect(document.querySelector(".gx-guide__dim")).not.toBeNull();
  });

  it("is dismissed with Escape", () => {
    placeTarget("cast.new-npc");
    renderSpotlight();
    act(() => showSpotlight({ targetId: "cast.new-npc", title: "Add an NPC", description: "" }));
    fireEvent.keyDown(document, { key: "Escape" });
    expect(spotlight()).toBeNull();
  });

  it("leaves an Escape someone else already took", () => {
    placeTarget("cast.new-npc");
    renderSpotlight();
    act(() => showSpotlight({ targetId: "cast.new-npc", title: "Add an NPC", description: "" }));
    const taken = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
    taken.preventDefault();
    act(() => {
      document.dispatchEvent(taken);
    });
    expect(spotlight()).not.toBeNull();
  });

  it("is dismissed with the close button and with Got it", () => {
    placeTarget("cast.new-npc");
    renderSpotlight();
    act(() => showSpotlight({ targetId: "cast.new-npc", title: "Add an NPC", description: "" }));
    fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));
    expect(spotlight()).toBeNull();

    act(() => showSpotlight({ targetId: "cast.new-npc", title: "Again", description: "" }));
    fireEvent.click(screen.getByRole("button", { name: "Got it" }));
    expect(spotlight()).toBeNull();
  });

  it("is dismissed by a click away, but not by a click inside the callout", async () => {
    const target = placeTarget("cast.new-npc");
    renderSpotlight();
    act(() => showSpotlight({ targetId: "cast.new-npc", title: "Add an NPC", description: "" }));
    await tick();

    fireEvent.pointerDown(screen.getByText("Add an NPC"));
    expect(spotlight()).not.toBeNull();

    // The highlighted control itself is outside the callout: clicking it
    // (doing what the guide pointed at) puts the spotlight away too.
    fireEvent.pointerDown(target);
    expect(spotlight()).toBeNull();
  });

  it("does not close on the very click that opened it", () => {
    placeTarget("cast.new-npc");
    renderSpotlight();
    act(() => showSpotlight({ targetId: "cast.new-npc", title: "Add an NPC", description: "" }));
    // Same tick as the show: the click-away listener is not attached yet.
    fireEvent.pointerDown(document.body);
    expect(spotlight()).not.toBeNull();
  });

  it("replaces a spotlight already up", () => {
    placeTarget("cast.new-npc");
    placeTarget("cast.butler", "Butler");
    renderSpotlight();
    act(() => showSpotlight({ targetId: "cast.new-npc", title: "First", description: "" }));
    act(() => showSpotlight({ targetId: "cast.butler", title: "Second", description: "" }));
    expect(screen.getAllByTestId("guide-spotlight")).toHaveLength(1);
    expect(spotlight()).toHaveAttribute("data-target", "cast.butler");
    expect(callout()).toHaveAccessibleName("Second");
  });
});

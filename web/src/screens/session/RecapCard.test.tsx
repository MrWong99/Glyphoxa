import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

vi.mock("sonner", () => ({
  toast: Object.assign(vi.fn(), { error: vi.fn(), success: vi.fn() }),
  Toaster: () => null,
}));

import { I18nProvider } from "@/i18n";
import { RecapCard } from "./RecapCard";
import type { Recap } from "./useRecap";

// The recap card and its two deliveries (ADR-0070): "Read aloud" and "Post to
// Discord…" are there only when the caller hands them in, and the card without
// them is the card it always was. What the buttons run is the host's business
// (ActionHost.test.tsx, Session.actions.test.tsx); here: when they render, what
// they call, and how "Read aloud" says why it cannot run.

const RECAP: Recap = { text: "The party crossed the **Saltmarsh**.", generatedAt: Date.UTC(2026, 6, 8, 21, 0) };
const STARTED = Date.UTC(2026, 6, 8, 19, 30);

type Props = Partial<Parameters<typeof RecapCard>[0]>;

function mount(props: Props = {}) {
  const onRegenerate = vi.fn();
  const view = render(
    <I18nProvider>
      <RecapCard recap={RECAP} pending={false} sessionStartedMs={STARTED} onRegenerate={onRegenerate} {...props} />
    </I18nProvider>,
  );
  const rerender = (next: Props) =>
    view.rerender(
      <I18nProvider>
        <RecapCard recap={RECAP} pending={false} sessionStartedMs={STARTED} onRegenerate={onRegenerate} {...next} />
      </I18nProvider>,
    );
  return { onRegenerate, rerender };
}

const card = () => screen.getByTestId("recap-result");
const speak = () => within(card()).getByRole("button", { name: "Read aloud" });
const post = () => within(card()).getByRole("button", { name: "Post to Discord…" });
const reason = () => screen.getByTestId("recap-speak-reason");

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("RecapCard", () => {
  it("renders nothing before the first recap of a session", () => {
    mount({ recap: undefined, onSpeak: vi.fn(), onPost: vi.fn() });
    expect(screen.queryByTestId("recap-result")).not.toBeInTheDocument();
    expect(screen.queryByTestId("recap-pending")).not.toBeInTheDocument();
  });

  it("without the delivery props it offers Copy, Regenerate, and browser Listen, and no Discord delivery", () => {
    const { onRegenerate } = mount();
    const buttons = within(card()).getAllByRole("button");
    expect(buttons.map((b) => b.textContent)).toEqual(["Copy", "Regenerate", "Listen in browser"]);
    expect(screen.queryByTestId("recap-speak-reason")).not.toBeInTheDocument();
    fireEvent.click(within(card()).getByRole("button", { name: "Regenerate" }));
    expect(onRegenerate).toHaveBeenCalledTimes(1);
    expect(card()).toHaveTextContent("The party crossed the Saltmarsh.");
  });

  it("offers each delivery only when its handler is given", () => {
    const { rerender } = mount({ onSpeak: vi.fn() });
    expect(speak()).toBeInTheDocument();
    expect(within(card()).queryByRole("button", { name: "Post to Discord…" })).not.toBeInTheDocument();
    rerender({ onPost: vi.fn() });
    expect(post()).toBeInTheDocument();
    expect(within(card()).queryByRole("button", { name: "Read aloud" })).not.toBeInTheDocument();
  });

  it("runs the delivery the GM pressed", () => {
    const onSpeak = vi.fn();
    const onPost = vi.fn();
    mount({ onSpeak, onPost });
    expect(speak()).not.toHaveAttribute("aria-disabled");
    fireEvent.click(speak());
    expect(onSpeak).toHaveBeenCalledTimes(1);
    expect(onPost).not.toHaveBeenCalled();
    fireEvent.click(post());
    expect(onPost).toHaveBeenCalledTimes(1);
    // Nothing to explain: the status line stays empty.
    expect(reason()).toBeEmptyDOMElement();
  });

  it("offers no delivery while the first recap is still being written", () => {
    mount({ recap: undefined, pending: true, onSpeak: vi.fn(), onPost: vi.fn() });
    expect(screen.getByTestId("recap-pending")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Read aloud" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Post to Discord…" })).not.toBeInTheDocument();
  });

  it("an unavailable Read aloud stays reachable, runs nothing and says why when pressed", () => {
    const onSpeak = vi.fn();
    mount({ onSpeak, speakDisabledReason: "Needs a live session.", onPost: vi.fn() });
    // Focusable and described by the reason, not a dead `disabled` button.
    expect(speak()).toBeEnabled();
    expect(speak()).toHaveAttribute("aria-disabled", "true");
    expect(speak()).toHaveAccessibleDescription("Needs a live session.");
    // Not written out until asked for…
    expect(reason()).toBeEmptyDOMElement();
    fireEvent.click(speak());
    expect(onSpeak).not.toHaveBeenCalled();
    // …then in a status region, in the card's own text.
    expect(reason()).toHaveAttribute("role", "status");
    expect(reason()).toHaveTextContent("Needs a live session.");
    expect(reason()).not.toHaveClass("gx-visually-hidden");
    // Posting needs no live session.
    expect(post()).not.toHaveAttribute("aria-disabled");
  });

  it("drops the reason once reading aloud is possible, on the same button", () => {
    const onSpeak = vi.fn();
    const { rerender } = mount({ onSpeak, speakDisabledReason: "Needs a live session." });
    const button = speak();
    fireEvent.click(button);
    expect(reason()).toHaveTextContent("Needs a live session.");

    rerender({ onSpeak });
    // The same element: a keyboard user's focus survives the session going live.
    expect(speak()).toBe(button);
    expect(speak()).not.toHaveAttribute("aria-disabled");
    expect(speak()).not.toHaveAccessibleDescription();
    expect(reason()).toBeEmptyDOMElement();
    fireEvent.click(speak());
    expect(onSpeak).toHaveBeenCalledTimes(1);

    // Blocked again later: the reason waits to be asked for again.
    rerender({ onSpeak, speakDisabledReason: "Needs a live session." });
    expect(reason()).toBeEmptyDOMElement();
  });

  it("shows a delivery in flight on its own button", () => {
    const { rerender } = mount({ onSpeak: vi.fn(), onPost: vi.fn(), speakPending: true });
    expect(speak()).toBeDisabled();
    expect(speak()).toHaveAttribute("aria-busy", "true");
    expect(post()).toBeEnabled();
    rerender({ onSpeak: vi.fn(), onPost: vi.fn(), postPending: true });
    expect(speak()).toBeEnabled();
    expect(post()).toBeDisabled();
    expect(post()).toHaveAttribute("aria-busy", "true");
  });
});

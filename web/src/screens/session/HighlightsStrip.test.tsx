import { describe, it, expect, vi } from "vitest";
import { render, screen, cleanup, fireEvent, waitFor, within } from "@testing-library/react";
import { createRouterTransport, ConnectError, Code } from "@connectrpc/connect";
import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";

vi.mock("sonner", () => ({
  toast: Object.assign(vi.fn(), { error: vi.fn(), success: vi.fn(), warning: vi.fn(), dismiss: vi.fn() }),
  Toaster: () => null,
}));

import { toast } from "sonner";

import {
  SessionService,
  HighlightSchema,
  ListHighlightsResponseSchema,
  PromoteHighlightResponseSchema,
  DeleteHighlightResponseSchema,
  RetryHighlightImageResponseSchema,
  type Highlight,
  type PromoteHighlightRequest,
  type DeleteHighlightRequest,
  type RetryHighlightImageRequest,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { HighlightsStrip } from "./HighlightsStrip";
import { HIGHLIGHTS_LIVE_MS } from "./useHighlights";

type HighlightInit = MessageInitShape<typeof HighlightSchema>;

// A candidate Highlight (subject to the 7-day purge) with the given overrides.
function candidate(over: HighlightInit = {}): Highlight {
  return create(HighlightSchema, {
    id: "h1",
    campaignId: "camp-1",
    voiceSessionId: "vs1",
    status: "candidate",
    startsAt: timestampFromDate(new Date("2026-07-11T20:15:30Z")),
    endsAt: timestampFromDate(new Date("2026-07-11T20:16:10Z")),
    score: 8.5,
    excerpt: "And then the dragon spoke my true name.",
    reason: "Dramatic reveal — party fell silent.",
    clipContentType: "audio/wav",
    clipSizeBytes: 12345n,
    ...over,
  });
}

function promoted(over: HighlightInit = {}): Highlight {
  return candidate({ id: "h2", status: "promoted", ...over });
}

// An in-memory Highlights store over a router transport: listHighlights returns
// the seed, promote/delete mutate the closure and record their requests so the
// tests can prove the id reaches the wire and the list refetches after invalidate.
function mockTransport(
  seed: Highlight[],
  opts: {
    failList?: boolean;
    // failListAfter: succeed for the first N listHighlights calls, then fail —
    // models a transient background-refetch blip after the initial load landed.
    failListAfter?: number;
    failPromote?: boolean;
    failDelete?: boolean;
  } = {},
) {
  let highlights = [...seed];
  let listCalls = 0;
  const promoteCalls: PromoteHighlightRequest[] = [];
  const deleteCalls: DeleteHighlightRequest[] = [];
  const retryCalls: RetryHighlightImageRequest[] = [];

  const transport = createRouterTransport(({ service }) => {
    service(SessionService, {
      listHighlights: () => {
        listCalls += 1;
        if (opts.failList) throw new ConnectError("list boom", Code.Internal);
        if (opts.failListAfter !== undefined && listCalls > opts.failListAfter) {
          throw new ConnectError("refetch boom", Code.Internal);
        }
        return create(ListHighlightsResponseSchema, { highlights });
      },
      promoteHighlight: (req) => {
        promoteCalls.push(req);
        if (opts.failPromote) throw new ConnectError("promote boom", Code.Internal);
        highlights = highlights.map((h) =>
          h.id === req.id ? create(HighlightSchema, { ...h, status: "promoted" }) : h,
        );
        return create(PromoteHighlightResponseSchema, {
          highlight: highlights.find((h) => h.id === req.id),
        });
      },
      deleteHighlight: (req) => {
        deleteCalls.push(req);
        if (opts.failDelete) throw new ConnectError("delete boom", Code.Internal);
        highlights = highlights.filter((h) => h.id !== req.id);
        return create(DeleteHighlightResponseSchema, {});
      },
      retryHighlightImage: (req) => {
        retryCalls.push(req);
        highlights = highlights.map((h) =>
          h.id === req.id ? create(HighlightSchema, { ...h, imageEnrichmentStatus: "pending" }) : h,
        );
        return create(RetryHighlightImageResponseSchema, {
          highlight: highlights.find((h) => h.id === req.id),
        });
      },
    });
  });
  return { transport, promoteCalls, deleteCalls, retryCalls, listCallCount: () => listCalls };
}

function renderStrip(
  seed: Highlight[],
  props: {
    sessionId?: string;
    live?: boolean;
    focusHighlightId?: string | null;
    onFocusHandled?: () => void;
    sessionEndedMs?: number | null;
    tapeArmed?: boolean;
    onOpenSettings?: () => void;
  } = {},
  opts?: {
    failList?: boolean;
    failListAfter?: number;
    failPromote?: boolean;
    failDelete?: boolean;
  },
) {
  const ctx = mockTransport(seed, opts);
  render(
    <Providers transport={ctx.transport} queryClient={makeQueryClient()}>
      <HighlightsStrip
        sessionId={props.sessionId ?? "vs1"}
        live={props.live ?? false}
        focusHighlightId={props.focusHighlightId}
        onFocusHandled={props.onFocusHandled}
        sessionEndedMs={props.sessionEndedMs}
        tapeArmed={props.tapeArmed}
        onOpenSettings={props.onOpenSettings}
      />
    </Providers>,
  );
  return ctx;
}

describe("HighlightsStrip (#309)", () => {
  it("renders each highlight's excerpt, reason, and a native audio element served through the clip blob path", async () => {
    renderStrip([candidate()]);
    expect(await screen.findByText(/the dragon spoke my true name/i)).toBeInTheDocument();
    expect(screen.getByText(/Dramatic reveal/i)).toBeInTheDocument();
    const audio = document.querySelector("audio");
    expect(audio).not.toBeNull();
    // It names the highlight's campaign: the byte route resolves it there (#692).
    expect(audio).toHaveAttribute("src", "/api/v1/highlights/h1/clip?campaign=camp-1");
    expect(audio).toHaveAttribute("controls");
    expect(audio).toHaveAttribute("preload", "none");
  });

  it("formats the score in the display language, not the browser's", async () => {
    renderStrip([candidate()]);
    // jsdom reports en-US, so the default render is the English decimal point.
    expect(await screen.findByText("Score 8.5")).toBeInTheDocument();

    cleanup();
    // A German operator reads a German decimal comma. The stored choice — not
    // navigator.language — is what the number has to follow, or the score reads
    // as foreign punctuation beside German copy.
    localStorage.setItem("gx-lang", "de");
    renderStrip([candidate()]);
    expect(await screen.findByText("Wertung 8,5")).toBeInTheDocument();
    localStorage.clear();
  });

  it("shows a candidate's real expiry — seven days after the SESSION ended — and a Keep action", async () => {
    // The server purges an unkept highlight 7 days after the Voice Session
    // ended (ADR-0051), not 7 days after the moment and not "in 7 days" forever.
    const ended = new Date(2026, 10, 14, 23, 30).getTime(); // Sat, Nov 14
    renderStrip([candidate()], { sessionEndedMs: ended });
    const expiry = new Date(ended + 7 * 24 * 60 * 60 * 1000).toLocaleDateString("en", {
      weekday: "short",
      year: new Date(ended).getFullYear() === new Date().getFullYear() ? undefined : "numeric",
      month: "short",
      day: "numeric",
    });
    expect(await screen.findByText(`Unsaved — deleted on ${expiry}`)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /^keep$/i })).toBeInTheDocument();
  });

  it("says the seven days have not started while the session still runs", async () => {
    renderStrip([candidate()], { live: true, sessionEndedMs: null });
    expect(await screen.findByText("Unsaved — deleted 7 days after the session")).toBeInTheDocument();
  });

  it("shows a promoted highlight's Kept badge and offers no Keep action", async () => {
    renderStrip([promoted()], { sessionEndedMs: Date.now() });
    expect(await screen.findByText(/^Kept$/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^keep$/i })).not.toBeInTheDocument();
    expect(screen.queryByText(/unsaved — deleted/i)).not.toBeInTheDocument();
  });

  it("promotes a candidate: fires PromoteHighlight with the id and the invalidated list shows it promoted", async () => {
    const ctx = renderStrip([candidate()]);
    fireEvent.click(await screen.findByRole("button", { name: /^keep$/i }));
    // The list refetches after invalidate: the candidate is now promoted, so its
    // purge hint and Keep action are gone.
    await waitFor(() => expect(screen.getByText(/^Kept$/)).toBeInTheDocument());
    expect(screen.queryByRole("button", { name: /^keep$/i })).not.toBeInTheDocument();
    expect(ctx.promoteCalls).toHaveLength(1);
    expect(ctx.promoteCalls[0].id).toBe("h1");
  });

  it("deletes only after the confirm dialog is confirmed, and cancel fires nothing", async () => {
    const ctx = renderStrip([promoted()]);
    // Cancel path first: open the dialog, dismiss it, nothing deleted.
    fireEvent.click(await screen.findByRole("button", { name: /delete/i }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: /cancel/i }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    expect(ctx.deleteCalls).toHaveLength(0);

    // Confirm path: reopen, confirm, DeleteHighlight fires with the id and the
    // invalidated list drops the row.
    fireEvent.click(screen.getByRole("button", { name: /delete/i }));
    const dialog2 = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog2).getByRole("button", { name: /^delete/i }));
    await waitFor(() => expect(ctx.deleteCalls).toHaveLength(1));
    expect(ctx.deleteCalls[0].id).toBe("h2");
    await waitFor(() =>
      expect(screen.queryByText(/the dragon spoke my true name/i)).not.toBeInTheDocument(),
    );
  });

  it("renders the AI scene image through the blob path only when a highlight has an image content type", async () => {
    renderStrip([
      promoted({ id: "h2", imageContentType: "image/png" }),
      candidate({ id: "h1", imageContentType: "" }),
    ]);
    await screen.findByText(/^Kept$/);
    const images = document.querySelectorAll("img");
    expect(images).toHaveLength(1);
    expect(images[0]).toHaveAttribute("src", "/api/v1/highlights/h2/image?campaign=camp-1");
    expect(images[0]).toHaveAttribute("alt", "Dramatic reveal — party fell silent.");
  });

  it("serves a generated sound through its campaign's blob path (#692)", async () => {
    renderStrip([promoted({ id: "h2", soundKind: "ambience", soundContentType: "audio/mpeg" })]);
    await screen.findByText(/^Kept$/);
    expect(document.querySelector("audio.gx-highlight__sound")).toHaveAttribute(
      "src",
      "/api/v1/highlights/h2/sound?campaign=camp-1",
    );
  });

  it("recording ON and nothing kept: the empty state says nothing reached the bar", async () => {
    const openSettings = vi.fn();
    renderStrip([], { tapeArmed: true, onOpenSettings: openSettings });
    expect(await screen.findByText("No highlights yet")).toBeInTheDocument();
    expect(screen.getByText(/nothing in this session was epic enough to keep/i)).toBeInTheDocument();
    // Nothing for the GM to switch on: no settings button to send them hunting.
    expect(screen.queryByRole("button", { name: "Campaign settings" })).not.toBeInTheDocument();
    expect(document.querySelector("audio")).toBeNull();
  });

  it("recording ON while live: a moment will appear as soon as one qualifies", async () => {
    renderStrip([], { tapeArmed: true, live: true });
    expect(await screen.findByText(/appears here as soon as one is epic enough/i)).toBeInTheDocument();
  });

  it("recording OFF: the empty state says so and leads to the campaign's settings (#412)", async () => {
    // "Rollover tape" is internal vocabulary; the GM reads "highlight recording",
    // the name of the switch on the campaign's Settings view — which is where
    // the button goes, instead of prose describing a menu to go and find.
    const openSettings = vi.fn();
    renderStrip([], { tapeArmed: false, onOpenSettings: openSettings });
    expect(await screen.findByText("Highlight recording is off")).toBeInTheDocument();
    expect(screen.queryByText("No highlights yet")).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Campaign settings" }));
    expect(openSettings).toHaveBeenCalledTimes(1);
  });

  it("surfaces a load failure inline as an error, not the empty state (#270 lesson)", async () => {
    renderStrip([candidate()], {}, { failList: true });
    const err = await screen.findByRole("alert");
    expect(err).toHaveTextContent(/Couldn't load the highlights/i);
    expect(screen.queryByText(/No highlights yet/i)).not.toBeInTheDocument();
  });

  it("keeps the loaded list (and its <audio>) when a background refetch fails, showing only a small inline notice", async () => {
    // The first load succeeds; the promote-triggered refetch fails. A full-replace
    // error would unmount every <audio> mid-playback (AC2) and, on a settled ended
    // session, strand the strip in error forever. Stale data must survive.
    renderStrip([promoted()], {}, { failListAfter: 1 });
    // Loaded row is on screen with its clip.
    expect(await screen.findByText(/the dragon spoke my true name/i)).toBeInTheDocument();
    expect(document.querySelector("audio")).not.toBeNull();

    // Force a refetch that fails (delete's onSuccess invalidates the list).
    fireEvent.click(screen.getByRole("button", { name: /delete/i }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: /^delete highlight/i }));

    // The stale row + its <audio> stay mounted, and a small inline notice appears —
    // never the full-replace error card.
    await waitFor(() => expect(screen.getByTestId("highlights-stale-error")).toBeInTheDocument());
    expect(screen.getByText(/the dragon spoke my true name/i)).toBeInTheDocument();
    expect(document.querySelector("audio")).not.toBeNull();
  });

  it("re-fires listHighlights on the live poll cadence (pins the refetchInterval wiring)", async () => {
    // Without this, deleting the refetchInterval option or passing !live keeps
    // every other test green. Assert a live strip fires a SECOND read one cadence
    // later — the promotions-as-they-land contract (AC1).
    vi.useFakeTimers();
    try {
      const ctx = mockTransport([promoted()]);
      render(
        <Providers transport={ctx.transport} queryClient={makeQueryClient()}>
          <HighlightsStrip sessionId="vs1" live />
        </Providers>,
      );
      await vi.waitFor(() => expect(ctx.listCallCount()).toBe(1));
      await vi.advanceTimersByTimeAsync(HIGHLIGHTS_LIVE_MS + 100);
      await vi.waitFor(() => expect(ctx.listCallCount()).toBeGreaterThanOrEqual(2));
    } finally {
      vi.useRealTimers();
    }
  });

  it("surfaces a promote failure as a toast (ADR-0017)", async () => {
    renderStrip([candidate()], {}, { failPromote: true });
    fireEvent.click(await screen.findByRole("button", { name: /^keep$/i }));
    await waitFor(() =>
      expect(
        vi.mocked(toast.error).mock.calls.some(([m]) => /couldn't keep the highlight/i.test(String(m))),
      ).toBe(true),
    );
  });

  it("surfaces a delete failure as a toast (ADR-0017)", async () => {
    renderStrip([promoted()], {}, { failDelete: true });
    fireEvent.click(await screen.findByRole("button", { name: /delete highlight/i }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: /^delete highlight/i }));
    await waitFor(() =>
      expect(
        vi.mocked(toast.error).mock.calls.some(([m]) => /couldn't delete/i.test(String(m))),
      ).toBe(true),
    );
  });

  it("resolves a palette focus once the row renders, and not for an absent id (#591)", async () => {
    // The focused row is present: the strip scrolls (a no-op in jsdom) and
    // reports back exactly once so the parent clears the pending focus.
    const handled = vi.fn();
    renderStrip([promoted()], { focusHighlightId: "h2", onFocusHandled: handled });
    expect(await screen.findByText(/the dragon spoke my true name/i)).toBeInTheDocument();
    await waitFor(() => expect(handled).toHaveBeenCalled());

    cleanup();

    // An id the rendered session doesn't contain must NOT resolve — the focus
    // stays pending (the parent keeps it until the right session renders).
    const notHandled = vi.fn();
    renderStrip([promoted()], { focusHighlightId: "h-missing", onFocusHandled: notHandled });
    expect(await screen.findByText(/the dragon spoke my true name/i)).toBeInTheDocument();
    expect(notHandled).not.toHaveBeenCalled();
  });

  it("shows status note and Retry image button for failed/skipped promoted highlights (#694)", async () => {
    const failedRow = promoted({ id: "h-fail", imageContentType: "", imageEnrichmentStatus: "failed" });
    const ctx = renderStrip([failedRow]);
    expect(await screen.findByTestId("image-failed")).toBeInTheDocument();
    const retryBtn = screen.getByTestId("retry-highlight-image");
    fireEvent.click(retryBtn);
    await waitFor(() => expect(ctx.retryCalls).toHaveLength(1));
    expect(ctx.retryCalls[0].id).toBe("h-fail");
    await waitFor(() => expect(screen.queryByTestId("image-failed")).not.toBeInTheDocument());
  });
});

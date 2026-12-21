import { describe, it, expect } from "vitest";
import { create } from "@bufbuild/protobuf";
import { timestampFromMs } from "@bufbuild/protobuf/wkt";

import { HighlightSchema } from "@gen/glyphoxa/management/v1/management_pb";
import {
  highlightsRefetchInterval,
  HIGHLIGHTS_LIVE_MS,
  HIGHLIGHTS_IMAGE_MS,
  IMAGE_WAIT_MAX_MS,
} from "./useHighlights";

const NOW = 1_800_000_000_000;

const hl = (fields: {
  id?: string;
  status: string;
  imageContentType?: string;
  imageEnrichmentStatus?: string;
  promotedMs?: number;
  soundKind?: string;
  soundContentType?: string;
  soundRequestedMs?: number;
}) =>
  create(HighlightSchema, {
    id: fields.id ?? "h1",
    status: fields.status,
    imageContentType: fields.imageContentType ?? "",
    imageEnrichmentStatus: fields.imageEnrichmentStatus ?? "",
    promotedAt: fields.promotedMs != null ? timestampFromMs(fields.promotedMs) : undefined,
    soundKind: fields.soundKind ?? "",
    soundContentType: fields.soundContentType ?? "",
    soundRequestedAt:
      fields.soundRequestedMs != null ? timestampFromMs(fields.soundRequestedMs) : undefined,
  });

describe("highlightsRefetchInterval (#309)", () => {
  it("polls the live cadence while the session is live, even with no highlights yet", () => {
    // A live session must surface the FIRST promotion without a reload, so poll
    // even on an empty list.
    expect(highlightsRefetchInterval(true, [], NOW)).toBe(HIGHLIGHTS_LIVE_MS);
    expect(highlightsRefetchInterval(true, [hl({ status: "candidate" })], NOW)).toBe(
      HIGHLIGHTS_LIVE_MS,
    );
  });

  it("polls the image cadence when an ended session has a freshly-promoted image-less highlight", () => {
    expect(
      highlightsRefetchInterval(
        false,
        [hl({ status: "promoted", imageContentType: "", promotedMs: NOW - 30_000 })],
        NOW,
      ),
    ).toBe(HIGHLIGHTS_IMAGE_MS);
  });

  it("stops polling once the image-wait window has elapsed (unconfigured enricher never fills the image)", () => {
    // Promoted-but-image-less past the window: the enricher is clearly not coming,
    // so stop rather than poll at 15s forever.
    expect(
      highlightsRefetchInterval(
        false,
        [hl({ status: "promoted", imageContentType: "", promotedMs: NOW - IMAGE_WAIT_MAX_MS - 1 })],
        NOW,
      ),
    ).toBe(false);
  });

  it("does not wait on an image-less promotion with no promotedAt", () => {
    expect(
      highlightsRefetchInterval(false, [hl({ status: "promoted", imageContentType: "" })], NOW),
    ).toBe(false);
  });

  it("stops polling an ended session once every promoted highlight has its image", () => {
    expect(
      highlightsRefetchInterval(
        false,
        [
          hl({ status: "promoted", imageContentType: "image/png", promotedMs: NOW - 30_000 }),
          hl({ status: "candidate", imageContentType: "" }),
        ],
        NOW,
      ),
    ).toBe(false);
  });

  it("does not poll an ended session with an empty highlight list", () => {
    expect(highlightsRefetchInterval(false, [], NOW)).toBe(false);
  });

  // --- Sound await-media window (#312) ---------------------------------------

  const imaged = {
    status: "promoted",
    imageContentType: "image/png",
    promotedMs: NOW - IMAGE_WAIT_MAX_MS - 1,
  };

  it("polls when a promoted highlight has a freshly-requested, unlanded sound", () => {
    expect(
      highlightsRefetchInterval(
        false,
        [hl({ ...imaged, soundKind: "sting", soundContentType: "", soundRequestedMs: NOW - 30_000 })],
        NOW,
      ),
    ).toBe(HIGHLIGHTS_IMAGE_MS);
  });

  it("stops polling once the sound-wait window has elapsed", () => {
    expect(
      highlightsRefetchInterval(
        false,
        [
          hl({
            ...imaged,
            soundKind: "music",
            soundContentType: "",
            soundRequestedMs: NOW - IMAGE_WAIT_MAX_MS - 1,
          }),
        ],
        NOW,
      ),
    ).toBe(false);
  });

  it("stops polling once the requested sound has landed", () => {
    expect(
      highlightsRefetchInterval(
        false,
        [
          hl({
            ...imaged,
            soundKind: "sting",
            soundContentType: "audio/mpeg",
            soundRequestedMs: NOW - 30_000,
          }),
        ],
        NOW,
      ),
    ).toBe(false);
  });

  it("does not wait on a highlight with no sound requested", () => {
    expect(highlightsRefetchInterval(false, [hl(imaged)], NOW)).toBe(false);
  });

  it("stops polling immediately when image enrichment is failed or skipped (#694)", () => {
    expect(
      highlightsRefetchInterval(
        false,
        [hl({ status: "promoted", imageEnrichmentStatus: "failed", promotedMs: NOW - 5_000 })],
        NOW,
      ),
    ).toBe(false);
    expect(
      highlightsRefetchInterval(
        false,
        [hl({ status: "promoted", imageEnrichmentStatus: "skipped", promotedMs: NOW - 5_000 })],
        NOW,
      ),
    ).toBe(false);
  });

  it("resumes polling after manual retry on an older promoted highlight (#694)", () => {
    const oldPromoted = hl({
      id: "h-old",
      status: "promoted",
      imageEnrichmentStatus: "pending",
      promotedMs: NOW - IMAGE_WAIT_MAX_MS - 60_000,
    });
    expect(highlightsRefetchInterval(false, [oldPromoted], NOW)).toBe(false);
    const retried = new Map([["h-old", NOW - 10_000]]);
    expect(highlightsRefetchInterval(false, [oldPromoted], NOW, retried)).toBe(HIGHLIGHTS_IMAGE_MS);
  });
});

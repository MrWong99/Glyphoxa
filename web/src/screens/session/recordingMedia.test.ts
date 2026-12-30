import { describe, expect, it } from "vitest";

import { recordingAudioURL } from "./recordingMedia";

describe("recordingAudioURL", () => {
  it("builds the campaign-scoped streaming URL for inline <audio> playback", () => {
    expect(recordingAudioURL({ id: "rec-1", campaignId: "camp-1" })).toBe(
      "/api/v1/recordings/rec-1/audio?campaign=camp-1",
    );
  });

  it("appends download=1 when download is requested", () => {
    expect(recordingAudioURL({ id: "rec-1", campaignId: "camp-1" }, { download: true })).toBe(
      "/api/v1/recordings/rec-1/audio?campaign=camp-1&download=1",
    );
  });

  it("URL-encodes campaignId and omits campaign when empty", () => {
    expect(recordingAudioURL({ id: "rec-2", campaignId: "a/b&c=1" })).toBe(
      "/api/v1/recordings/rec-2/audio?campaign=a%2Fb%26c%3D1",
    );
    expect(recordingAudioURL({ id: "rec-3", campaignId: "" })).toBe("/api/v1/recordings/rec-3/audio");
    expect(recordingAudioURL({ id: "rec-3", campaignId: "" }, { download: true })).toBe(
      "/api/v1/recordings/rec-3/audio?download=1",
    );
  });
});

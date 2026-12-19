import { beforeEach, describe, expect, it } from "vitest";

import { readLastVoiceChannel, rememberVoiceChannel } from "./lastVoiceChannel";

describe("lastVoiceChannel", () => {
  beforeEach(() => localStorage.clear());

  it("remembers the channel a session started in, per Discord server", () => {
    rememberVoiceChannel("guild-1", "tavern");
    expect(readLastVoiceChannel("guild-1")).toBe("tavern");
    expect(readLastVoiceChannel("guild-2")).toBeNull();
  });

  // A GM who preps in a private channel must not find game night aimed at it,
  // nor the next call aimed at the table (ADR-0074).
  it("keeps a Planning Call's channel apart from a session's", () => {
    rememberVoiceChannel("guild-1", "tavern");
    rememberVoiceChannel("guild-1", "gm-prep", "planning");
    expect(readLastVoiceChannel("guild-1")).toBe("tavern");
    expect(readLastVoiceChannel("guild-1", "planning")).toBe("gm-prep");
  });

  it("does nothing without a guild or a channel", () => {
    rememberVoiceChannel("", "tavern");
    rememberVoiceChannel("guild-1", "");
    expect(readLastVoiceChannel("")).toBeNull();
    expect(readLastVoiceChannel("guild-1")).toBeNull();
  });
});

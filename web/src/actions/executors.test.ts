import { describe, expect, it } from "vitest";
import { Code, ConnectError } from "@connectrpc/connect";

import { errorOutcome, pendingKey, rollSentence } from "./executors";
import { tDe, tEn } from "./testKit";
import type { RollEntry } from "./types";

describe("errorOutcome", () => {
  const reason = (r: string, code: Code = Code.FailedPrecondition) =>
    new ConnectError("SERVER ENGLISH", code, { "Glyphoxa-Error-Reason": r });

  it("reads the reason before the code", () => {
    expect(errorOutcome(reason("control_pending", Code.Unavailable), "mute", "Bart", tEn)).toEqual({
      kind: "unconfirmed",
      message: "That is not confirmed yet. It may still take effect.",
    });
    expect(errorOutcome(reason("channel_not_linked"), "recap", "", tEn)).toEqual({
      kind: "refused",
      message: "That channel is not in the linked Discord server.",
    });
    expect(errorOutcome(reason("discord_post_failed", Code.Unavailable), "recap", "", tEn)).toEqual({
      kind: "refused",
      message: "Discord did not take the recap. Nothing was posted.",
    });
    expect(errorOutcome(reason("dice_invalid", Code.InvalidArgument), "roll", "2x6", tEn)).toEqual({
      kind: "refused",
      message: "Can't roll “2x6”. Use NdM, like 2d6 or d20.",
    });
  });

  it("shares the Session screen's sentences for a refused Start or Stop", () => {
    expect(errorOutcome(reason("bot_token_missing"), "start", "", tEn).kind).toBe("refused");
    expect(errorOutcome(reason("bot_token_missing"), "start", "", tEn)).not.toHaveProperty(
      "message",
      expect.stringContaining("SERVER ENGLISH"),
    );
    expect(errorOutcome(reason("allowance_exhausted", Code.ResourceExhausted), "recap", "", tEn)).toHaveProperty(
      "message",
      tEn("common.errAllowance"),
    );
  });

  it("only what is spoken is unconfirmed on an unanswered call", () => {
    const lost = new ConnectError("gone", Code.Unavailable);
    expect(errorOutcome(lost, "say", "Bart", tEn).kind).toBe("unconfirmed");
    expect(errorOutcome(lost, "direct", "Bart", tEn).kind).toBe("unconfirmed");
    expect(errorOutcome(lost, "recap", "", tEn, { voice: true }).kind).toBe("unconfirmed");
    expect(errorOutcome(lost, "recap", "", tEn)).toEqual({
      kind: "refused",
      message: "Couldn't deliver the recap: gone",
    });
    expect(errorOutcome(lost, "mute", "Bart", tEn).kind).toBe("refused");
    // A Stand-in nobody confirmed is the Voice panel's own "not confirmed" case.
    expect(errorOutcome(lost, "standin", "Kira", tEn)).toEqual({
      kind: "unconfirmed",
      message: tEn("session.standinErrUnconfirmed"),
    });
  });

  it("speaks German", () => {
    expect(errorOutcome(new ConnectError("kaputt", Code.Internal), "where", "", tDe)).toEqual({
      kind: "refused",
      message: "Das Versetzen der Gruppe ist fehlgeschlagen: kaputt",
    });
    expect(errorOutcome(new ConnectError("x", Code.NotFound), "mute", "Bart", tDe)).toEqual({
      kind: "refused",
      message: "Bart ist nicht mehr in dieser Kampagne.",
    });
  });
});

describe("pendingKey and rollSentence", () => {
  it("keys a run by what it acts on", () => {
    expect(pendingKey({ action: "roll", expression: "2d6" })).toBe("roll");
    expect(pendingKey({ action: "say", agentId: "a1", name: "Bart", text: "secret" })).toBe("say:a1");
    expect(pendingKey({ action: "direct", agentId: "a1", name: "Bart", note: "secret", turns: 0 })).toBe("direct:a1");
    expect(pendingKey({ action: "standin", characterId: "c9", name: "Kira", active: true })).toBe("standin:c9");
    expect(pendingKey({ action: "recap", sessionId: "s1", delivery: "post", channelId: "t1" })).toBe("recap:s1:post");
    expect(pendingKey({ action: "muteall", muted: true })).toBe("muteall");
  });

  it("spells out twenty dice and counts the rest", () => {
    const entry: RollEntry = { expression: "25d6", count: 25, sides: 6, rolls: Array(25).fill(2), total: 50, at: 0 };
    expect(rollSentence(entry, tEn)).toBe(`Rolled 25d6: ${Array(20).fill(2).join(", ")} +5 more. Total 50.`);
    expect(rollSentence({ ...entry, expression: "d20", rolls: [17], total: 17 }, tDe)).toBe("d20 gewürfelt: 17.");
  });
});

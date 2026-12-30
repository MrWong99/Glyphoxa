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

  // Every reason the six Table Action procedures attach to a refusal
  // (internal/rpc/session_actions.go, the constants in allowance_error.go),
  // with the code it travels on, the action that receives it and the sentence
  // it must become. The reason is the contract between the two sides: a row
  // missing here is a refusal the GM would read in the server's English.
  const SERVER_REFUSALS = [
    ["RollDice", Code.InvalidArgument, "dice_invalid", "roll", "2x6", "refused", "actions.errDiceInvalid"],
    ["RollDice", Code.InvalidArgument, "dice_out_of_range", "roll", "500d6", "refused", "actions.errDiceRange"],
    ["Say", Code.FailedPrecondition, "no_active_session", "say", "Bart", "refused", "session.errNoActiveSession"],
    ["Say", Code.FailedPrecondition, "agent_voiceless", "say", "Bart", "refused", "actions.errVoiceless"],
    ["Say", Code.Unavailable, "control_pending", "say", "Bart", "unconfirmed", "actions.unconfirmed"],
    ["Direct", Code.FailedPrecondition, "no_active_session", "direct", "Bart", "refused", "session.errNoActiveSession"],
    ["Direct", Code.Unavailable, "control_pending", "direct", "Bart", "unconfirmed", "actions.unconfirmed"],
    [
      "SetPartyMarker",
      Code.FailedPrecondition,
      "no_active_session",
      "where",
      "",
      "refused",
      "session.errNoActiveSession",
    ],
    ["SpeakRecap", Code.FailedPrecondition, "no_active_session", "recap", "", "refused", "session.errNoActiveSession"],
    ["SpeakRecap", Code.FailedPrecondition, "butler_voiceless", "recap", "", "refused", "actions.errButlerVoiceless"],
    ["SpeakRecap", Code.Unavailable, "control_pending", "recap", "", "unconfirmed", "actions.unconfirmed"],
    ["PostRecap", Code.InvalidArgument, "channel_not_linked", "recap", "", "refused", "actions.errChannelNotLinked"],
    ["PostRecap", Code.FailedPrecondition, "bot_token_missing", "recap", "", "refused", "session.errBotTokenMissing"],
    [
      "PostRecap",
      Code.FailedPrecondition,
      "discord_not_configured",
      "recap",
      "",
      "refused",
      "session.errDiscordNotConfigured",
    ],
    ["PostRecap", Code.PermissionDenied, "not_guild_member", "recap", "", "refused", "actions.errNotGuildMember"],
    ["PostRecap", Code.Unavailable, "discord_post_failed", "recap", "", "refused", "actions.errPostFailed"],
    ["PostRecap", Code.Unavailable, "discord_post_partial", "recap", "", "refused", "actions.errPostPartial"],
    [
      "StartRecording",
      Code.AlreadyExists,
      "recording_already_active",
      "record",
      "",
      "refused",
      "actions.errAlreadyRecording",
    ],
    ["StopRecording", Code.FailedPrecondition, "no_active_recording", "record", "", "refused", "actions.errNotRecording"],
    [
      "StartRecording",
      Code.Unavailable,
      "recording_unavailable",
      "record",
      "",
      "refused",
      "actions.errRecordingUnavailable",
    ],
    [
      "StartRecording",
      Code.ResourceExhausted,
      "recording_quota_exceeded",
      "record",
      "",
      "refused",
      "actions.errRecordingQuotaExceeded",
    ],
  ] as const;

  it("translates every reason the Table Action procedures mark, in both languages", () => {
    for (const [rpc, code, r, action, name, kind, key] of SERVER_REFUSALS) {
      const params = { name, expr: name };
      const label = `${rpc} ${r}`;
      const inEnglish = errorOutcome(reason(r, code), action, name, tEn);
      expect(inEnglish, label).toEqual({ kind, message: tEn(key, params) });
      const inGerman = errorOutcome(reason(r, code), action, name, tDe);
      expect(inGerman, label).toEqual({ kind, message: tDe(key, params) });
      expect(tDe(key, params), label).not.toBe(tEn(key, params));
      expect(JSON.stringify([inEnglish, inGerman]), label).not.toContain("SERVER ENGLISH");
    }
  });

  it("keeps the server's message for a reason it does not know", () => {
    expect(errorOutcome(reason("something_new"), "where", "", tEn)).toEqual({
      kind: "refused",
      message: "Couldn't move the party: SERVER ENGLISH",
    });
    // A reason that happens to name an Object.prototype member is still unknown.
    expect(errorOutcome(reason("constructor"), "where", "", tEn)).toEqual({
      kind: "refused",
      message: "Couldn't move the party: SERVER ENGLISH",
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

  // "Nobody answered" is not one code. A dropped connection reaches the page
  // as Unknown wrapping fetch's TypeError, a tunnel's error page as Unknown
  // with a bare HTTP status, a deadline as DeadlineExceeded — and in every one
  // of them the NPC may have spoken already.
  it("a spoken call that got no answer at all is unconfirmed, whatever the code", () => {
    const unanswered = [
      ConnectError.from(new TypeError("Failed to fetch")),
      ConnectError.from(new TypeError("NetworkError when attempting to fetch resource.")),
      new ConnectError("HTTP 520", Code.Unknown),
      new ConnectError("HTTP 502", Code.Unavailable),
      new ConnectError("the deadline passed", Code.DeadlineExceeded),
    ];
    for (const lost of unanswered) {
      const label = `${Code[lost.code]} ${lost.rawMessage}`;
      const unconfirmed = { kind: "unconfirmed", message: tEn("actions.unconfirmed") };
      expect(errorOutcome(lost, "say", "Bart", tEn), label).toEqual(unconfirmed);
      expect(errorOutcome(lost, "direct", "Bart", tEn), label).toEqual(unconfirmed);
      expect(errorOutcome(lost, "recap", "", tEn, { voice: true }), label).toEqual(unconfirmed);
      // Nothing spoken, nothing to say twice: an ordinary failure.
      expect(errorOutcome(lost, "mute", "Bart", tEn).kind, label).toBe("refused");
      expect(errorOutcome(lost, "recap", "", tEn).kind, label).toBe("refused");
    }
    // A Stand-in that was switched while the line dropped is the same case.
    expect(errorOutcome(ConnectError.from(new TypeError("Failed to fetch")), "standin", "Kira", tEn)).toEqual({
      kind: "unconfirmed",
      message: tEn("session.standinErrUnconfirmed"),
    });
  });

  it("an error the server itself answered with stays a refusal", () => {
    const answered = (code: Code) => new ConnectError("boom", code, { "Content-Type": "application/json" });
    for (const code of [Code.Unknown, Code.Internal, Code.InvalidArgument]) {
      expect(errorOutcome(answered(code), "say", "Bart", tEn), Code[code]).toEqual({
        kind: "refused",
        message: "Couldn't say that: boom",
      });
    }
    // A bug in the page is not an outage either.
    expect(errorOutcome(new TypeError("x is not a function"), "say", "Bart", tEn).kind).toBe("refused");
    // The server's own Unavailable keeps meaning "not confirmed" (the control relay).
    expect(errorOutcome(answered(Code.Unavailable), "say", "Bart", tEn).kind).toBe("unconfirmed");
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

import { describe, it, expect } from "vitest";

import { en, type MsgParams, type TFunc } from "@/i18n";
import { de as chatDe } from "@/i18n/messages/chat";
import { planningCallEndCode, planningCallEndMessage } from "./planningCallReason";

// Plain translate functions: the helper takes `t` as an argument.
function format(template: string, params?: MsgParams): string {
  if (!params) return template;
  return template.replace(/\{(\w+)\}/g, (match, name: string) => (name in params ? String(params[name]) : match));
}
const tEn: TFunc = (key, params) => format(en[key], params);
const tDe: TFunc = (key, params) => format((chatDe as Record<string, string>)[key] ?? en[key], params);

// The end reasons as the server writes them: a stable code, then a detail for
// people (PlanningCall.end_reason in management.proto lists the codes).
const KNOWN: Record<string, { reason: string; en: string }> = {
  stopped: { reason: "stopped", en: "Call ended." },
  idle_no_audio: {
    reason: "idle_no_audio: the Planning Call processed no audio for the idle close window",
    en: "Call ended: nobody spoke for a while.",
  },
  spend_cap_soft: {
    reason: "spend_cap_soft: estimated spend crossed the soft cap",
    en: "Call ended: the estimated spend reached your spending limit.",
  },
  spend_cap_hard: {
    reason: "spend_cap_hard: estimated spend crossed the hard cap",
    en: "Call ended: the estimated spend reached your spending limit.",
  },
  allowance_exhausted: {
    reason: "allowance_exhausted: estimated spend crossed the plan's monthly allowance",
    en: "Call ended: this month's included usage is used up.",
  },
  platform_budget_exhausted: {
    reason: "platform_budget_exhausted: the deployment's monthly platform ceiling is spent",
    en: "Call ended: this server's AI budget for the month is used up.",
  },
  planning_model_unavailable: {
    reason: "planning_model_unavailable: no key for the planning voice model",
    en: "Call ended: the planning voice model has no usable key. Check it in Setup.",
  },
  reconnect_churn: {
    reason: "reconnect_churn: the call exceeded its reconnect-cycle ceiling",
    en: "Call ended: the voice connection to Discord was lost.",
  },
  media_path_dead: {
    reason: "media_path_dead: no audio arrived while participants kept speaking",
    en: "Call ended: the voice connection to Discord was lost.",
  },
  resource_ceiling: {
    reason: "resource_ceiling: the Voice Instance crossed its configured resource ceiling",
    en: "Call ended: the voice server ran out of headroom.",
  },
};

describe("planningCallEndCode", () => {
  it("reads the code in front of the colon, and a bare code as itself", () => {
    expect(planningCallEndCode("idle_no_audio: nothing was said")).toBe("idle_no_audio");
    expect(planningCallEndCode("stopped")).toBe("stopped");
    expect(planningCallEndCode("")).toBe("");
  });
});

describe("planningCallEndMessage", () => {
  it.each(Object.entries(KNOWN))("says why a call ended with %s, never the server's English detail", (_code, row) => {
    expect(planningCallEndMessage(row.reason, tEn)).toBe(row.en);
  });

  it("has a German sentence for every known code", () => {
    for (const row of Object.values(KNOWN)) {
      const german = planningCallEndMessage(row.reason, tDe);
      expect(german).toMatch(/^Anruf beendet/);
      expect(german).not.toBe(row.en);
    }
  });

  // The detail of a failed call is the voice loop's failure reason, the one a
  // Voice Session ends with. A code the Session screen has a sentence for reads
  // as that sentence, in the GM's language, not as a code and an English error
  // chain.
  it("says a voice-loop failure it knows in the GM's language", () => {
    const reason = "failed: voice_join_timeout: the Bot could not join the voice channel (3 attempts): wirenpc: no answer";
    expect(planningCallEndMessage(reason, tEn)).toBe(
      `Call ended with an error: ${tEn("session.reasonVoiceJoinTimeout")}`,
    );
    const german = planningCallEndMessage(reason, tDe);
    expect(german).toBe(`Anruf mit einem Fehler beendet: ${tDe("session.reasonVoiceJoinTimeout")}`);
    expect(german).not.toContain("voice_join_timeout");
    expect(german).not.toContain("wirenpc");
  });

  it("shows a failure it has no sentence for with the server's own detail", () => {
    expect(planningCallEndMessage("failed: loop_error: the pipeline stopped", tEn)).toBe(
      "Call ended with an error: loop_error: the pipeline stopped",
    );
    expect(planningCallEndMessage("failed: Discord hat die Verbindung abgelehnt", tDe)).toBe(
      "Anruf mit einem Fehler beendet: Discord hat die Verbindung abgelehnt",
    );
  });

  it("says a failure without a detail plainly, with no dangling colon", () => {
    expect(planningCallEndMessage("failed", tEn)).toBe("Call ended with an error.");
    expect(planningCallEndMessage("failed: ", tEn)).toBe("Call ended with an error.");
  });

  // A code a newer server sends and this build has no sentence for: a failure,
  // with everything the server wrote as the detail.
  it("renders an unknown code as a failure that carries the raw reason", () => {
    expect(planningCallEndMessage("gateway_meltdown: shard 3 went away", tEn)).toBe(
      "Call ended with an error: gateway_meltdown: shard 3 went away",
    );
    expect(planningCallEndMessage("gateway_meltdown", tEn)).toBe("Call ended with an error: gateway_meltdown");
    expect(planningCallEndMessage("gateway_meltdown: shard 3 went away", tDe)).toBe(
      "Anruf mit einem Fehler beendet: gateway_meltdown: shard 3 went away",
    );
  });

  it("reads an ended call with no reason as a plain end", () => {
    expect(planningCallEndMessage("", tEn)).toBe("Call ended.");
    expect(planningCallEndMessage("   ", tEn)).toBe("Call ended.");
  });
});

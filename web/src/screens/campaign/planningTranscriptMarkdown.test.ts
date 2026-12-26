import { describe, expect, it } from "vitest";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";

import { de as chatDe, en as chatEn } from "@/i18n/messages/chat";
import type { TFunc } from "@/i18n";
import { planningTranscriptMarkdown } from "./planningTranscriptMarkdown";

const makeT =
  (dict: Record<string, string>): TFunc =>
  (key) =>
    dict[key] ?? key;

describe("planningTranscriptMarkdown", () => {
  it("formats user and Butler messages with title and timestamps", () => {
    const md = planningTranscriptMarkdown({
      title: "Core Keeper Prep",
      messages: [
        {
          role: "user",
          content: "Create a Core Keeper NPC with web search.",
          createdAt: timestampFromDate(new Date("2026-12-26T10:28:00Z")),
        },
        {
          role: "assistant",
          content: "Done! I created **Kern-Gelehrter** with `web_search` enabled.",
          createdAt: timestampFromDate(new Date("2026-12-26T10:29:00Z")),
        },
      ],
      t: makeT(chatEn),
      lang: "en",
    });

    expect(md).toContain("# Core Keeper Prep\n\n");
    expect(md).toContain("**You** · ");
    expect(md).toContain("Create a Core Keeper NPC with web search.");
    expect(md).toContain("**Butler** · ");
    expect(md).toContain("Done! I created **Kern-Gelehrter** with `web_search` enabled.");
    expect(md.endsWith("\n")).toBe(true);
  });

  it("falls back to untitled thread and omits missing timestamps in German", () => {
    const md = planningTranscriptMarkdown({
      title: "",
      messages: [
        { role: "user", content: "Hallo Butler" },
        { role: "assistant", content: "Hallo Spielleitung!" },
      ],
      t: makeT(chatDe),
      lang: "de",
    });

    expect(md).toBe("# Unbenannte Unterhaltung\n\n**Du**\n\nHallo Butler\n\n**Butler**\n\nHallo Spielleitung!\n");
  });
});

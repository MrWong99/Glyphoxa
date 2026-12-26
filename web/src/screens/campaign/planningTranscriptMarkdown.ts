import { timestampDate } from "@bufbuild/protobuf/wkt";
import type { Timestamp } from "@bufbuild/protobuf/wkt";

import type { PlanningMessage } from "@gen/glyphoxa/management/v1/management_pb";
import type { Lang, TFunc } from "@/i18n";

// Formats a Planning Thread conversation as a clean Markdown document so the
// GM can copy the entire transcript (both user turns and Butler replies) with
// one click.

function formatStamp(ts: Timestamp | undefined, lang: Lang): string {
  if (!ts) return "";
  try {
    return timestampDate(ts).toLocaleString(lang, {
      month: "short",
      day: "numeric",
      hour: "2-digit",
      minute: "2-digit",
    });
  } catch {
    return "";
  }
}

export function planningTranscriptMarkdown({
  title,
  messages,
  t,
  lang,
}: {
  title?: string;
  messages: readonly Pick<PlanningMessage, "role" | "content" | "createdAt">[];
  t: TFunc;
  lang: Lang;
}): string {
  const heading = title?.trim() || t("chat.untitledThread");
  const blocks: string[] = [`# ${heading}`];

  for (const m of messages) {
    const speaker = m.role === "user" ? t("chat.roleUser") : t("chat.roleAssistant");
    const when = formatStamp(m.createdAt, lang);
    const header = when ? `**${speaker}** · ${when}` : `**${speaker}**`;
    blocks.push(`${header}\n\n${m.content.trimEnd()}`);
  }

  return blocks.join("\n\n") + "\n";
}

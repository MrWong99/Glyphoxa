import { waitFor } from "@testing-library/react";
import { create } from "@bufbuild/protobuf";

import {
  GetCurrentUserResponseSchema,
  GetUsageSummaryResponseSchema,
  UserSchema,
} from "@gen/glyphoxa/management/v1/management_pb";

// Test helpers shared by the Setup screen's tests.

// The key row (SecretRow card) of a slot by its display name — "Groq",
// "ElevenLabs", "Bot token". Pass `kind` (the card's overline, e.g. "AI model"
// or "Images") to disambiguate providers that back more than one slot (Gemini).
export function keyRow(name: string, kind?: string): Promise<HTMLElement> {
  return waitFor(() => {
    const card = Array.from(document.querySelectorAll<HTMLElement>(".gx-provider-card")).find(
      (c) =>
        c.querySelector(".gx-provider-row__name")?.firstChild?.textContent === name &&
        (kind === undefined || c.querySelector(".gx-overline")?.textContent === kind),
    );
    if (!card) throw new Error(`no key row named ${name}${kind ? ` (${kind})` : ""}`);
    return card;
  });
}

// The two reads every Setup render makes beyond the key list, answered with a
// plain table on its own keys: the plan card and "Your table".
export const usageSummary = () => create(GetUsageSummaryResponseSchema, {});

export const currentUser = () =>
  create(GetCurrentUserResponseSchema, {
    user: create(UserSchema, { id: "u", name: "Rin" }),
    tenantName: "Rin's Table",
  });

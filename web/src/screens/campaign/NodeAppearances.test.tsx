import { describe, it, expect, vi } from "vitest";
import { render, screen, cleanup, fireEvent, within } from "@testing-library/react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";

import {
  CampaignService,
  ListNodeAppearancesResponseSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { NodeAppearances } from "./NodeAppearances";

// The Appearances list (#545): "when did we last see that ogre", answered by a
// pointer to the exact Transcript Line.

function renderAppearances(appearances: unknown[]) {
  const onOpenLine = vi.fn();
  const transport = createRouterTransport(({ service }) => {
    service(CampaignService, {
      listNodeAppearances: () =>
        create(ListNodeAppearancesResponseSchema, { appearances: appearances as never }),
    });
  });
  render(
    <Providers transport={transport} queryClient={makeQueryClient()}>
      <NodeAppearances nodeID="n1" onOpenLine={onOpenLine} />
    </Providers>,
  );
  return { onOpenLine };
}

const MENTION = {
  voiceSessionId: "s1",
  lineId: "u:7",
  at: timestampFromDate(new Date("2026-08-01T20:15:00Z")),
  who: "Ilva",
  kind: "player",
  text: "we should ask Bart about the ledger",
  sessionStartedAt: timestampFromDate(new Date("2026-08-01T20:00:00Z")),
};

describe("NodeAppearances", () => {
  it("shows what was said, so the GM reads it without following anything", async () => {
    renderAppearances([MENTION]);
    expect(await screen.findByText(/we should ask Bart about the ledger/)).toBeInTheDocument();
    expect(screen.getByText("Ilva")).toBeInTheDocument();
  });

  it("links to the exact Transcript Line", async () => {
    const { onOpenLine } = renderAppearances([MENTION]);
    fireEvent.click(await screen.findByRole("button", { name: /we should ask Bart/ }));
    // Session AND line: an appearance that only named the session would make the
    // GM scroll a transcript to find the thing they searched for.
    expect(onOpenLine).toHaveBeenCalledWith("s1", "u:7");
  });

  it("marks a Stand-in's line, so an AI's words never read as the player's own (ADR-0066)", async () => {
    renderAppearances([
      MENTION,
      { ...MENTION, lineId: "a:8", who: "Kira", kind: "standin", text: "I'll take the amulet to Blackwater" },
    ]);
    const row = await screen.findByRole("button", { name: /I'll take the amulet/ });
    // Seen: the pill beside the Character's bare name.
    expect(within(row).getByText("Stand-in")).toBeInTheDocument();
    // Heard: the same word in the row's name.
    expect(row).toHaveAccessibleName(/^Kira \(Stand-in\) at /);
    // The player's own line carries no pill.
    const own = screen.getByRole("button", { name: /we should ask Bart/ });
    expect(within(own).queryByText("Stand-in")).toBeNull();
    expect(own).toHaveAccessibleName(/^Ilva at /);
  });

  it("says so plainly when an entry has not come up yet", async () => {
    renderAppearances([]);
    expect(await screen.findByText(/Not mentioned yet/)).toBeInTheDocument();
  });

  it("stamps each mention in the display language, not the browser's locale", async () => {
    // The expectations are computed from Intl rather than spelled out: the CI
    // runner's timezone is not the author's, so a literal clock would be a
    // flake. What is asserted is the LOCALE the stamp follows.
    const at = new Date("2026-08-01T20:15:00Z");
    const fmt = (lang: string) =>
      at.toLocaleString(lang, { dateStyle: "medium", timeStyle: "short" });

    renderAppearances([MENTION]);
    expect(await screen.findByText(fmt("en"))).toBeInTheDocument();

    cleanup();
    localStorage.setItem("gx-lang", "de");
    renderAppearances([MENTION]);
    expect(await screen.findByText(fmt("de"))).toBeInTheDocument();
    localStorage.clear();
  });
});

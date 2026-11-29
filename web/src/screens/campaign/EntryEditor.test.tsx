import { describe, it, expect, vi } from "vitest";
import { render, screen, fireEvent } from "@testing-library/react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";

import { CampaignService, GuestRight, NodeSchema, NodeType } from "@gen/glyphoxa/management/v1/management_pb";
import type { Node } from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { AsGuest } from "@/test/guest";
import { EntryEditor, type EditorFields } from "./EntryEditor";

// The editor on a Player Character's entry (ADR-0066). The entry's text is the
// Player Profile: the server never takes it from the wiki's save, so the editor
// must not offer a box whose typing would be thrown away without a word.

const KIRA = create(NodeSchema, {
  id: "kira",
  nodeType: NodeType.CHARACTER,
  name: "Kira",
  body: "Speaks softly.",
  characterId: "ch-1",
});
const TOWN = create(NodeSchema, { id: "town", nodeType: NodeType.LOCATION, name: "Saltmarsh", body: "A port." });

function renderEditor(node: Node, opts: { guest?: GuestRight[] } = {}) {
  const onSubmit = vi.fn<(fields: EditorFields) => void>();
  const onDelete = vi.fn();
  // The Linked group's own reads are not what is under test: they may fail.
  const transport = createRouterTransport(({ service }) => {
    service(CampaignService, {});
  });
  const queryClient = makeQueryClient();
  queryClient.setDefaultOptions({ queries: { retry: false } });
  const editor = (
    <EntryEditor node={node} pending={false} error={null} onSubmit={onSubmit} onDelete={onDelete} onCancel={() => {}} />
  );
  render(
    <Providers transport={transport} queryClient={queryClient}>
      {opts.guest ? <AsGuest rights={opts.guest}>{editor}</AsGuest> : editor}
    </Providers>,
  );
  return { onSubmit, onDelete };
}

describe("EntryEditor: a player character's entry", () => {
  it("shows the profile as the player's text, with no box to edit it in", () => {
    renderEditor(KIRA);
    expect(screen.queryByRole("textbox", { name: "Content" })).toBeNull();
    expect(screen.getByText("Player profile — written by the player")).toBeInTheDocument();
    expect(screen.getByText("Speaks softly.")).toBeInTheDocument();
    expect(screen.getByText(/the player changes it under My character/)).toBeInTheDocument();
  });

  it("still saves the rest of the entry, sending the text back untouched", () => {
    const { onSubmit } = renderEditor(KIRA);
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Kira Vance" } });
    fireEvent.click(screen.getByRole("button", { name: "Save entry" }));
    expect(onSubmit).toHaveBeenCalledTimes(1);
    expect(onSubmit.mock.calls[0][0]).toMatchObject({ name: "Kira Vance", body: "Speaks softly." });
  });

  it("a guest who may edit the wiki cannot rename, hide or delete it", () => {
    renderEditor(KIRA, { guest: [GuestRight.WIKI_READ, GuestRight.WIKI_SECRETS, GuestRight.WIKI_EDIT] });
    expect(screen.getByLabelText("Name")).toBeDisabled();
    expect(screen.getByRole("switch", { name: /GM-only/ })).toBeDisabled();
    expect(screen.queryByRole("button", { name: "Delete entry" })).toBeNull();
    expect(screen.getByText(/only the GM can rename, hide or delete it/)).toBeInTheDocument();
  });

  it("leaves an ordinary entry exactly as it was — for the GM and for a guest", () => {
    renderEditor(TOWN, { guest: [GuestRight.WIKI_READ, GuestRight.WIKI_SECRETS, GuestRight.WIKI_EDIT] });
    expect(screen.getByRole("textbox", { name: "Content" })).toHaveValue("A port.");
    expect(screen.getByLabelText("Name")).toBeEnabled();
    expect(screen.getByRole("button", { name: "Delete entry" })).toBeInTheDocument();
    expect(screen.queryByText(/Player profile/)).toBeNull();
  });
});

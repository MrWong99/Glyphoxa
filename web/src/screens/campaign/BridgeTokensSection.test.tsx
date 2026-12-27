import { afterEach, describe, expect, it } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { toast, Toaster } from "sonner";

import {
  BridgePairingCodeSchema,
  CampaignService,
  CreateBridgePairingCodeResponseSchema,
  CreateMachineTokenResponseSchema,
  ListMachineTokensResponseSchema,
  MachineTokenSchema,
  RevokeBridgePairingCodeResponseSchema,
  RevokeMachineTokenResponseSchema,
  type BridgePairingCode,
  type MachineToken,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { BridgeTokensSection } from "./BridgeTokensSection";

afterEach(() => {
  act(() => {
    toast.dismiss();
  });
});

function makeBackend(initial?: { tokens?: MachineToken[]; pairingCodes?: BridgePairingCode[] }) {
  let tokens = [...(initial?.tokens ?? [])];
  let pairingCodes = [...(initial?.pairingCodes ?? [])];
  let nextId = 1;

  const transport = createRouterTransport(({ service }) => {
    service(CampaignService, {
      listMachineTokens: () =>
        create(ListMachineTokensResponseSchema, {
          tokens,
          pairingCodes,
        }),
      createMachineToken: (req) => {
        const tok = create(MachineTokenSchema, {
          id: `tok-${nextId++}`,
          name: req.name,
          lastFour: "9f8e",
          visibility: req.visibility,
          scopes: [...req.scopes],
          createdAt: timestampFromDate(new Date("2026-12-21T00:00:00Z")),
        });
        tokens = [tok, ...tokens];
        return create(CreateMachineTokenResponseSchema, {
          token: tok,
          rawToken: "glx_minted_secret_value_9f8e",
        });
      },
      revokeMachineToken: (req) => {
        tokens = tokens.map((tok) =>
          tok.id === req.id
            ? create(MachineTokenSchema, {
                ...tok,
                revokedAt: timestampFromDate(new Date("2026-12-21T00:05:00Z")),
              })
            : tok,
        );
        return create(RevokeMachineTokenResponseSchema, {});
      },
      createBridgePairingCode: (req) => {
        const code = create(BridgePairingCodeSchema, {
          id: `pair-${nextId++}`,
          name: req.name,
          visibility: req.visibility,
          scopes: [...req.scopes],
          createdAt: timestampFromDate(new Date("2026-12-21T00:00:00Z")),
          expiresAt: timestampFromDate(new Date("2026-12-21T00:10:00Z")),
        });
        pairingCodes = [code, ...pairingCodes];
        return create(CreateBridgePairingCodeResponseSchema, {
          pairingCode: code,
          rawCode: "ABCD-EFGH-JKLM",
        });
      },
      revokeBridgePairingCode: (req) => {
        pairingCodes = pairingCodes.filter((p) => p.id !== req.id);
        return create(RevokeBridgePairingCodeResponseSchema, {});
      },
    });
  });

  return { transport };
}

function renderSection(initial?: Parameters<typeof makeBackend>[0]) {
  const { transport } = makeBackend(initial);
  return render(
    <Providers transport={transport} queryClient={makeQueryClient()}>
      <BridgeTokensSection campaignId="camp-1" />
      <Toaster />
    </Providers>,
  );
}

describe("BridgeTokensSection", () => {
  it("shows empty state, pairs a VTT client with one-time code, and cancels the pairing code", async () => {
    renderSection();
    expect(
      await screen.findByText("No machine tokens or active pairing codes for this campaign yet."),
    ).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Pair VTT…" }));
    const dialog = await screen.findByRole("dialog", { name: "Pair a VTT client" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Generate pairing code" }));

    expect(await screen.findByTestId("bridge-created-secret")).toHaveTextContent("ABCD-EFGH-JKLM");
    fireEvent.click(screen.getAllByRole("button", { name: "Close" })[0]);

    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(await screen.findByText("Foundry VTT")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Cancel code" }));
    const confirm = await screen.findByRole("alertdialog", {
      name: "Cancel pairing code for “Foundry VTT”?",
    });
    fireEvent.click(within(confirm).getByRole("button", { name: "Cancel code" }));

    expect(
      await screen.findByText("No machine tokens or active pairing codes for this campaign yet."),
    ).toBeInTheDocument();
  });

  it("creates a player-visibility machine token and revokes it", async () => {
    renderSection();
    await screen.findByText("No machine tokens or active pairing codes for this campaign yet.");

    fireEvent.click(screen.getByRole("button", { name: "Create token…" }));
    const dialog = await screen.findByRole("dialog", { name: "Create a machine token" });

    fireEvent.change(within(dialog).getByLabelText("Label"), {
      target: { value: "MCP Player Helper" },
    });
    fireEvent.click(within(dialog).getByLabelText(/Player/));
    fireEvent.click(within(dialog).getByRole("button", { name: "Create token" }));

    expect(await screen.findByTestId("bridge-created-secret")).toHaveTextContent(
      "glx_minted_secret_value_9f8e",
    );
    fireEvent.click(screen.getAllByRole("button", { name: "Close" })[0]);

    expect(await screen.findByText("MCP Player Helper")).toBeInTheDocument();
    expect(screen.getByText("glx_…9f8e")).toBeInTheDocument();
    expect(screen.getByText("Active")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Revoke" }));
    const confirm = await screen.findByRole("alertdialog", {
      name: "Revoke “MCP Player Helper”?",
    });
    fireEvent.click(within(confirm).getByRole("button", { name: "Revoke" }));

    expect(await screen.findByText("Revoked")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Revoke" })).not.toBeInTheDocument();
  });

  it("offers the new MCP scopes in pairing and token creation dialogs", async () => {
    renderSection();
    await screen.findByText("No machine tokens or active pairing codes for this campaign yet.");

    fireEvent.click(screen.getByRole("button", { name: "Pair VTT…" }));
    const pairDialog = await screen.findByRole("dialog", { name: "Pair a VTT client" });
    for (const scope of ["glyphoxa:read", "cast:write", "campaign:write", "session:write"]) {
      expect(within(pairDialog).getByLabelText(new RegExp(`^${scope}\\b`))).not.toBeChecked();
    }
    fireEvent.click(within(pairDialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

    fireEvent.click(screen.getByRole("button", { name: "Create token…" }));
    const dialog = await screen.findByRole("dialog", { name: "Create a machine token" });
    fireEvent.change(within(dialog).getByLabelText("Label"), {
      target: { value: "MCP GM Client" },
    });
    for (const scope of ["glyphoxa:read", "cast:write", "campaign:write", "session:write"]) {
      fireEvent.click(within(dialog).getByLabelText(new RegExp(`^${scope}\\b`)));
    }
    fireEvent.click(within(dialog).getByRole("button", { name: "Create token" }));

    expect(await screen.findByTestId("bridge-created-secret")).toHaveTextContent(
      "glx_minted_secret_value_9f8e",
    );
    fireEvent.click(screen.getAllByRole("button", { name: "Close" })[0]);

    const row = (await screen.findByText("MCP GM Client")).closest("li");
    expect(row).not.toBeNull();
    for (const scope of ["map:write", "kg:write", "glyphoxa:read", "cast:write", "campaign:write", "session:write"]) {
      expect(within(row!).getByText(scope)).toBeInTheDocument();
    }
  });
});

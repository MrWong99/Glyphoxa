import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, within, fireEvent, waitFor } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { toast } from "sonner";

import {
  AuthService,
  DeleteTenantResponseSchema,
  GetCurrentUserResponseSchema,
  RenameTenantResponseSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { TableCard } from "./TableCard";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), info: vi.fn() } }));

beforeEach(() => {
  vi.mocked(toast.success).mockClear();
  vi.mocked(toast.error).mockClear();
});

function mount(opts: { renames?: string[]; deletes?: string[]; deleteError?: string; onGetUser?: () => void } = {}) {
  let name = "Rin's Table";
  const transport = createRouterTransport(({ service }) => {
    service(AuthService, {
      getCurrentUser: () => {
        opts.onGetUser?.();
        return create(GetCurrentUserResponseSchema, { tenantName: name });
      },
      renameTenant: (req) => {
        opts.renames?.push(req.name);
        name = req.name;
        return create(RenameTenantResponseSchema, { tenantName: name });
      },
      deleteTenant: (req) => {
        if (opts.deleteError) {
          throw new ConnectError(opts.deleteError, Code.FailedPrecondition);
        }
        opts.deletes?.push(req.confirmTenantName);
        return create(DeleteTenantResponseSchema, {});
      },
    });
  });
  render(
    <Providers transport={transport} queryClient={makeQueryClient()}>
      <TableCard />
    </Providers>,
  );
}

describe("TableCard", () => {
  it("renames the table, with Save off until the name changed, and toasts", async () => {
    const renames: string[] = [];
    mount({ renames });
    const field = (await screen.findByLabelText("Table name")) as HTMLInputElement;
    expect(field.value).toBe("Rin's Table");
    const save = screen.getByRole("button", { name: "Rename table" });
    expect(save).toBeDisabled();

    fireEvent.change(field, { target: { value: "  Saltmarsh Crew " } });
    expect(save).toBeEnabled();
    fireEvent.click(save);

    await waitFor(() => expect(renames).toEqual(["Saltmarsh Crew"]));
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Table renamed to Saltmarsh Crew"));
    await waitFor(() => expect(screen.getByRole("button", { name: "Rename table" })).toBeDisabled());
  });

  it("keeps a blank name from being saved", async () => {
    mount();
    fireEvent.change(await screen.findByLabelText("Table name"), { target: { value: "   " } });
    expect(screen.getByRole("button", { name: "Rename table" })).toBeDisabled();
  });

  it("offers self-service table & account deletion gated behind typing the exact table name", async () => {
    const deletes: string[] = [];
    let getUserCalls = 0;
    mount({ deletes, onGetUser: () => { getUserCalls++; } });
    const trigger = await screen.findByRole("button", { name: "Delete table & account" });
    const initialCalls = getUserCalls;
    fireEvent.click(trigger);

    const dialog = await screen.findByRole("alertdialog", { name: "Delete Rin's Table permanently?" });
    const confirmBtn = within(dialog).getByRole("button", { name: "Delete permanently" });
    expect(confirmBtn).toBeDisabled();

    const input = within(dialog).getByTestId("confirm-text-input");
    fireEvent.change(input, { target: { value: "Wrong Name" } });
    expect(confirmBtn).toBeDisabled();

    fireEvent.change(input, { target: { value: "Rin's Table" } });
    expect(confirmBtn).toBeEnabled();
    fireEvent.click(confirmBtn);

    await waitFor(() => expect(deletes).toEqual(["Rin's Table"]));
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Table Rin's Table deleted"));
    // GetCurrentUser must be re-queried so AuthGate observes CodeUnauthenticated
    // and redirects to /login.
    await waitFor(() => expect(getUserCalls).toBeGreaterThan(initialCalls));
  });

  it("shows an error alert when self-service deletion is refused", async () => {
    mount({ deleteError: "a live session is still stopping" });
    fireEvent.click(await screen.findByRole("button", { name: "Delete table & account" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.change(within(dialog).getByTestId("confirm-text-input"), { target: { value: "Rin's Table" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete permanently" }));

    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("Couldn't delete the table");
    expect(alert).toHaveTextContent("a live session is still stopping");
  });
});

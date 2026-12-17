import { describe, it, expect, vi, afterEach, beforeAll, beforeEach } from "vitest";
import { render, screen } from "@testing-library/react";
import { RouterProvider, createRouter, createMemoryHistory } from "@tanstack/react-router";
import { createRouterTransport } from "@connectrpc/connect";

import { Providers } from "@/app/Providers";
import { loadCatalog } from "@/i18n";
import { makeQueryClient } from "@/lib/queryClient";
import { routeTree } from "@/app/router";
import { OPERATOR } from "./operator";

// The storage claims (encrypted disk, encrypted backups) are facts only the
// operator can vouch for, so they appear exactly when the operator declares
// them. This is the opposite of whatever operator.ts ships; legal.test.tsx
// covers the shipped value.
vi.mock("./operator", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./operator")>();
  const flipped = { ...actual.OPERATOR, encryptedStorage: !actual.OPERATOR.encryptedStorage };
  // operatorTodos' default argument binds the real module's OPERATOR, so it
  // must be re-bound to the mocked identity for LegalPage's no-arg call.
  return {
    ...actual,
    OPERATOR: flipped,
    operatorTodos: (o = flipped) => actual.operatorTodos(o),
  };
});

// This suite is about the German documents, so it runs in German. The English
// translations have translations.test.tsx.
beforeAll(() => loadCatalog("de"));
beforeEach(() => localStorage.setItem("gx-lang", "de"));
afterEach(() => localStorage.clear());

function renderAt(path: string) {
  const router = createRouter({
    routeTree,
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  render(
    <Providers transport={createRouterTransport(() => {})} queryClient={makeQueryClient()}>
      <RouterProvider router={router} />
    </Providers>,
  );
}

describe("Datenschutzerklärung storage claims", () => {
  it("follow the operator's declaration", async () => {
    renderAt("/datenschutz");
    await screen.findByRole("heading", { name: "Datenschutzerklärung", level: 1 });
    const doc = document.body.textContent ?? "";
    for (const claim of ["Datenträger, auf dem die Datenbank liegt, verschlüsselt", "ausschließlich verschlüsselt"]) {
      expect(doc.includes(claim), claim).toBe(OPERATOR.encryptedStorage);
    }
  });
});

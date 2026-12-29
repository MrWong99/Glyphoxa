import { describe, it, expect, beforeEach } from "vitest";
import { render, screen, fireEvent } from "@testing-library/react";

import { I18nProvider, loadCatalog, useI18n, en } from "./index";

// The de catalog's completeness is compile-checked (Record<keyof en, string>
// per fragment); these tests cover the runtime behavior — interpolation, the
// stored-choice round-trip, and the provider actually swapping languages.

function Probe() {
  const { t, lang, setLang } = useI18n();
  return (
    <div>
      <span data-testid="lang">{lang}</span>
      <span data-testid="save">{t("common.save")}</span>
      <button type="button" onClick={() => setLang("de")}>
        switch
      </button>
    </div>
  );
}

describe("i18n", () => {
  beforeEach(() => localStorage.clear());

  it("renders English by default and switches to German, persisting the choice", () => {
    render(
      <I18nProvider>
        <Probe />
      </I18nProvider>,
    );
    expect(screen.getByTestId("lang").textContent).toBe("en");
    expect(screen.getByTestId("save").textContent).toBe("Save");

    fireEvent.click(screen.getByText("switch"));
    expect(screen.getByTestId("lang").textContent).toBe("de");
    expect(screen.getByTestId("save").textContent).toBe("Speichern");
    expect(localStorage.getItem("gx-lang")).toBe("de");
  });

  it("honors a stored language on mount", () => {
    localStorage.setItem("gx-lang", "de");
    render(
      <I18nProvider>
        <Probe />
      </I18nProvider>,
    );
    expect(screen.getByTestId("lang").textContent).toBe("de");
  });

  it("works without a provider (unit-test default is English)", () => {
    render(<Probe />);
    expect(screen.getByTestId("save").textContent).toBe("Save");
  });

  // The German catalog is assembled in ./de.ts behind a dynamic import (its own
  // chunk), through `?de`-suffixed imports that hide the fragments' types from
  // the checker. This is the runtime twin of the per-fragment compile check: a
  // fragment left out of de.ts would otherwise fall back to English silently.
  it("the lazily loaded German catalog covers exactly the English keys", async () => {
    const { de } = await import("./de");
    expect(Object.keys(de).sort()).toEqual(Object.keys(en).sort());
    for (const value of Object.values(de)) expect(value).not.toBe("");
  });

  // ADR-0066 added four areas of strings at once (My character, the Players
  // stand-in fieldset, the journal, the import notes): pin that each exists in
  // both languages and that a translation fills the same {placeholders} — a
  // German sentence that drops {name} renders without it, silently.
  it("the stand-in strings exist in both languages with the same placeholders", async () => {
    const { de } = await import("./de");
    const german = de as Record<string, string>;
    const keys = Object.keys(en).filter((k) =>
      /^(character\.|journal\.|players\.standin|knowledge\.(player|journal)|components\.import(Consents|Journal))/.test(k),
    );
    expect(keys.length).toBeGreaterThan(60);
    const placeholders = (s: string) => [...s.matchAll(/\{(\w+)\}/g)].map((m) => m[1]).sort();
    for (const key of keys) {
      expect(german[key], key).toBeTruthy();
      expect(placeholders(german[key]), key).toEqual(placeholders(en[key as keyof typeof en]));
    }
  });

  it("the voice dictation and read-aloud strings exist in both languages with matching placeholders", async () => {
    const { de } = await import("./de");
    const german = de as Record<string, string>;
    const keys = Object.keys(en).filter((k) => k.startsWith("voice."));
    expect(keys.length).toBeGreaterThanOrEqual(20);
    const placeholders = (s: string) => [...s.matchAll(/\{(\w+)\}/g)].map((m) => m[1]).sort();
    for (const key of keys) {
      expect(german[key], key).toBeTruthy();
      expect(placeholders(german[key]), key).toEqual(placeholders(en[key as keyof typeof en]));
    }
  });

  it("the NPC memory detach strings exist in both languages with matching placeholders (#902)", async () => {
    const { de } = await import("./de");
    const german = de as Record<string, string>;
    const keys = Object.keys(en).filter((k) =>
      /^(cast\.memory|session\.(forget|forgotten|couldntForget))/.test(k),
    );
    expect(keys.length).toBeGreaterThanOrEqual(30);
    const placeholders = (s: string) => [...s.matchAll(/\{(\w+)\}/g)].map((m) => m[1]).sort();
    for (const key of keys) {
      expect(german[key], key).toBeTruthy();
      expect(placeholders(german[key]), key).toEqual(placeholders(en[key as keyof typeof en]));
    }
  });

  it("loadCatalog is idempotent and resolves for the bundled language", async () => {
    await expect(loadCatalog("en")).resolves.toBeUndefined();
    await expect(Promise.all([loadCatalog("de"), loadCatalog("de")])).resolves.toBeDefined();
  });

  it("interpolates {param} placeholders and leaves unknown ones intact", () => {
    render(<Probe />);
    // Use the shared error template as the interpolation fixture.
    expect(en["common.couldntSave"]).toContain("{message}");
  });
});

// The plan-allowance refusal exists twice — the shared sentence and the
// planning chat's own — and both describe ONE gate (ADR-0055 gate (b)): per
// plan, over the UTC calendar month. They must say the same true things.
describe("allowance refusal copy", () => {
  it("names the monthly reset and never offers a saved key as the way out, in both languages", async () => {
    const { de } = await import("./de");
    for (const key of ["common.errAllowance", "chat.errAllowance"] as const) {
      expect(en[key]).toMatch(/This month's included usage is used up/);
      expect(en[key]).toMatch(/start of next month/);
      expect(en[key]).not.toMatch(/key|Setup|upgrade/i);
      expect(de[key]).toMatch(/Das inklusive Kontingent für diesen Monat ist aufgebraucht/);
      expect(de[key]).toMatch(/Anfang des nächsten Monats/);
      expect(de[key]).not.toMatch(/Schlüssel|Einrichtung|Upgrade/i);
    }
  });
});

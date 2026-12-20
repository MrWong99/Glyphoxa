import { describe, it, expect, afterEach, beforeAll } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { RouterProvider, createRouter, createMemoryHistory } from "@tanstack/react-router";
import { createRouterTransport } from "@connectrpc/connect";

import { Providers } from "@/app/Providers";
import { routeTree } from "@/app/router";
import { loadCatalog, type Lang } from "@/i18n";
import { makeQueryClient } from "@/lib/queryClient";
import { OPERATOR, operatorIn } from "./operator";

// The English translations of the legal documents. Discord's Developer Terms
// ask for a privacy policy that clearly describes the data use to the people
// using the app, and those people are not all German readers.
//
// A translation that falls behind its original misinforms, so the suite pins
// what can be checked mechanically: the same sections under the same ids, the
// same number of list entries, and the same recipients named.

async function open(path: string, lang: Lang) {
  localStorage.setItem("gx-lang", lang);
  const router = createRouter({ routeTree, history: createMemoryHistory({ initialEntries: [path] }) });
  render(
    <Providers transport={createRouterTransport(() => {})} queryClient={makeQueryClient()}>
      <RouterProvider router={router} />
    </Providers>,
  );
  return screen.findByRole("heading", { level: 1 });
}

// shape is what the two versions of a document must have in common.
function shape() {
  return [...document.querySelectorAll(".gx-legal__section")].map((section) => ({
    id: section.id,
    number: section.querySelector("h2")?.textContent?.match(/^\d+a?\./)?.[0],
    paragraphs: section.querySelectorAll("p").length,
    items: section.querySelectorAll("li").length,
  }));
}

beforeAll(() => loadCatalog("de"));
afterEach(() => localStorage.clear());

describe("English legal documents", () => {
  it.each([
    ["/imprint", "Impressum (Legal Notice)"],
    ["/privacy", "Privacy Policy"],
    ["/terms", "Terms of Use"],
  ])("%s is in English for an English reader, and says the German text counts", async (path, title) => {
    const heading = await open(path, "en");
    expect(heading).toHaveTextContent(title);
    expect(heading).toHaveAttribute("lang", "en");
    expect(screen.getByText(/German text is the authoritative version/)).toBeInTheDocument();
    expect(screen.getByRole("navigation", { name: "Contents" })).toBeInTheDocument();
  });

  it.each(["/imprint", "/privacy", "/terms"])("%s has the same sections in both languages", async (path) => {
    await open(path, "de");
    const german = shape();
    cleanup();
    await open(path, "en");
    expect(german.length).toBeGreaterThan(3);
    expect(shape()).toEqual(german);
  });

  it("names every recipient the German privacy policy names", async () => {
    await open("/privacy", "en");
    const doc = document.body.textContent ?? "";
    for (const topic of [
      "Discord",
      "transcribed",
      "embeddings",
      "Session Highlights",
      "planning call",
      "without attributing it to the person speaking",
      "ElevenLabs",
      "Groq",
      "Anthropic",
      "Google Gemini",
      "Grounding with Google Search",
      "web search",
      OPERATOR.edgeProvider,
      "supervisory authority",
    ]) {
      expect(doc, `the privacy policy must mention ${topic}`).toContain(topic);
    }
  });

  it("says who a planning call hears and how its conversation is exported, as the German text does", async () => {
    await open("/privacy", "en");
    const text = document.getElementById("3a-planungsanruf-mit-dem-butler")?.textContent ?? "";
    for (const claim of [
      "By default only the GM is allowed to talk.",
      "Planning chat conversations are part of the campaign export",
      "even if the GM does not include the session history with the transcripts in it.",
      "However, if a conversation contains what was said in a call opened to everyone, it is exported only together with the session history.",
    ]) {
      expect(text, `section 3a must say: ${claim}`).toContain(claim);
    }
    expect(text).not.toContain("administrator");
  });

  it("words the operator's prose fields in English, falling back to the German value", async () => {
    await open("/privacy", "en");
    expect(document.body.textContent).toContain(OPERATOR.hostingLocationEn);
    expect(document.body.textContent).not.toContain(OPERATOR.hostingLocation);

    const untranslated = { ...OPERATOR, countryEn: "", hostingLocationEn: "", lastUpdatedEn: "" };
    expect(operatorIn("en", untranslated)).toEqual(untranslated);
    expect(operatorIn("de", OPERATOR)).toEqual(OPERATOR);
  });
});

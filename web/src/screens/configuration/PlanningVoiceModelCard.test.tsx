import { describe, it, expect, vi } from "vitest";
import { render, screen, fireEvent, waitFor } from "@testing-library/react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";

import {
  VoiceService,
  ChatLlmKeySource,
  ChatLlmSource,
  ChatProviderOptionSchema,
  EffectiveChatLlmSchema,
  ListModelsResponseSchema,
  type EffectiveChatLlm,
  type ListModelsRequest,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { PlanningVoiceModelCard } from "./PlanningVoiceModelCard";

// The Planning Voice Model choice on the Setup screen (ADR-0074): which model
// answers in a Planning Call. A choice like the planning chat's — "same as
// planning chat", or a provider and a model of its own — but one that stores
// no key, so a provider without a usable key cannot be chosen at all.

// The catalogs ListModels answers with for slot "planning_voice": the fast
// default first.
const CALL_MODELS: Record<string, string[]> = {
  groq: ["openai/gpt-oss-20b", "openai/gpt-oss-120b"],
  anthropic: ["claude-haiku-5-5", "claude-sonnet-5-5"],
};

// The planning chat's own model, named in the "Same as planning chat" option.
const CHAT = create(EffectiveChatLlmSchema, {
  provider: "anthropic",
  model: "claude-sonnet-5-5",
  source: ChatLlmSource.PLATFORM_DEFAULT,
  keySource: ChatLlmKeySource.PLATFORM,
});

type Opt = { keySource: ChatLlmKeySource };
// effective builds the effective_planning_voice_llm of a table with no choice
// of its own (it follows the planning chat) whose providers both ride the
// plan's key, unless a test says otherwise.
function effective(
  over: Partial<Pick<EffectiveChatLlm, "provider" | "model" | "storedModel" | "keyLast4" | "source" | "keySource">> = {},
  providers: Partial<Record<"groq" | "anthropic", Opt>> = {},
) {
  const option = (provider: "groq" | "anthropic", defaultModel: string) => {
    const keySource = providers[provider]?.keySource ?? ChatLlmKeySource.PLATFORM;
    return create(ChatProviderOptionSchema, {
      provider,
      keySource,
      available: keySource !== ChatLlmKeySource.NONE,
      defaultModel,
    });
  };
  return create(EffectiveChatLlmSchema, {
    provider: "anthropic",
    model: "claude-sonnet-5-5",
    source: ChatLlmSource.PLANNING_CHAT,
    keySource: ChatLlmKeySource.PLATFORM,
    ...over,
    providers: [option("groq", "openai/gpt-oss-20b"), option("anthropic", "claude-haiku-5-5")],
  });
}

function renderCard(
  props: Partial<Parameters<typeof PlanningVoiceModelCard>[0]> = {},
  catalogRequests: ListModelsRequest[] = [],
) {
  const transport = createRouterTransport(({ service }) => {
    service(VoiceService, {
      listModels: (req) => {
        catalogRequests.push(req);
        return create(ListModelsResponseSchema, { models: CALL_MODELS[req.provider] ?? [] });
      },
    });
  });
  const onSave = vi.fn(() => Promise.resolve());
  const onReset = vi.fn(() => Promise.resolve());
  const view = render(
    <Providers transport={transport} queryClient={makeQueryClient()}>
      <PlanningVoiceModelCard effective={effective()} chat={CHAT} onSave={onSave} onReset={onReset} {...props} />
    </Providers>,
  );
  return { ...view, onSave, onReset };
}

const providerSelect = () => screen.getByRole("combobox", { name: "Planning voice provider" });
const modelBox = () => screen.getByRole("button", { name: "Planning call model" });
const saveButton = () => screen.getByRole("button", { name: "Save planning voice model" });
const status = () => screen.getByTestId("planning-voice-model-status");

// Save is unavailable through aria-disabled, never the disabled attribute, as
// on the planning chat's card: it keeps keyboard focus across a save.
function expectSaveUnavailable() {
  expect(saveButton()).toHaveAttribute("aria-disabled", "true");
  expect(saveButton()).not.toBeDisabled();
}

async function choose(name: RegExp) {
  fireEvent.keyDown(providerSelect(), { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name }));
}

describe("PlanningVoiceModelCard", () => {
  it("shows 'Same as planning chat' with the chat's model when the table has made no choice", () => {
    renderCard();
    expect(screen.getByText("Planning voice model", { selector: ".gx-overline" })).toBeInTheDocument();
    expect(providerSelect()).toHaveTextContent("Same as planning chat (Anthropic / claude-sonnet-5-5)");
    expect(status()).toHaveTextContent("Answers with Anthropic / claude-sonnet-5-5");
    expect(status()).toHaveTextContent("Included with your plan.");
    expect(status()).toHaveTextContent(/haven't picked a separate model for calls.*planning chat's model/i);
    // Following the chat there is no model to pick and nothing to save.
    expect(screen.queryByRole("button", { name: "Planning call model" })).not.toBeInTheDocument();
    expectSaveUnavailable();
  });

  it("names a stored choice, the key it runs on, and no chain line", () => {
    renderCard({
      effective: effective(
        {
          provider: "groq",
          model: "openai/gpt-oss-20b",
          source: ChatLlmSource.CHOICE,
          keySource: ChatLlmKeySource.PROVIDER_KEY,
          keyLast4: "9876",
        },
        { groq: { keySource: ChatLlmKeySource.PROVIDER_KEY } },
      ),
    });
    expect(providerSelect()).toHaveTextContent("Groq · your key");
    expect(status()).toHaveTextContent("Answers with Groq / openai/gpt-oss-20b");
    expect(status()).toHaveTextContent("On your Groq key (ends in 9876).");
    expect(status()).not.toHaveTextContent(/haven't picked/i);
    // The model box shows the provider's default for calls without it being stored.
    expect(modelBox()).toHaveTextContent("openai/gpt-oss-20b");
    expectSaveUnavailable();
  });

  it("is not there at all when the server reports no planning voice model", () => {
    const { container } = renderCard({ effective: undefined });
    expect(container).toBeEmptyDOMElement();
  });

  it("has no key field: the choice stores no key", async () => {
    renderCard();
    await choose(/^Groq/);
    expect(document.querySelector('input[type="password"]')).toBeNull();
    expect(screen.queryByRole("button", { name: /separate key/i })).not.toBeInTheDocument();
  });

  it("saves a choice of Groq with no model: the passive default is not stored", async () => {
    const requests: ListModelsRequest[] = [];
    const { onSave, onReset } = renderCard({}, requests);
    await choose(/^Groq · included/);

    // The catalog of the chosen provider is asked for as the planning-voice
    // slot, never the chat's or the voice LLM's.
    await waitFor(() => expect(requests).toHaveLength(1));
    expect(requests[0]).toMatchObject({ provider: "groq", slot: "planning_voice" });
    expect(modelBox()).toHaveTextContent("openai/gpt-oss-20b");
    // Nothing is saved until the GM says so, and the status line still names
    // what is stored.
    expect(onSave).not.toHaveBeenCalled();
    expect(screen.getByText("Not saved yet.")).toBeInTheDocument();
    expect(status()).toHaveTextContent("Answers with Anthropic / claude-sonnet-5-5");

    fireEvent.click(saveButton());
    await waitFor(() => expect(onSave).toHaveBeenCalledTimes(1));
    expect(onSave).toHaveBeenCalledWith("groq", "");
    expect(onReset).not.toHaveBeenCalled();
  });

  it("sends an actively picked model", async () => {
    const { onSave } = renderCard();
    await choose(/^Anthropic/);
    fireEvent.click(modelBox());
    fireEvent.click(await screen.findByRole("option", { name: "claude-sonnet-5-5" }));
    expect(modelBox()).toHaveTextContent("claude-sonnet-5-5");

    fireEvent.click(saveButton());
    await waitFor(() => expect(onSave).toHaveBeenCalledWith("anthropic", "claude-sonnet-5-5"));
  });

  it("goes back to 'Same as planning chat' by removing the choice", async () => {
    const { onSave, onReset } = renderCard({
      effective: effective({
        provider: "groq",
        model: "openai/gpt-oss-20b",
        storedModel: "openai/gpt-oss-20b",
        source: ChatLlmSource.CHOICE,
      }),
    });
    await choose(/^Same as planning chat/);
    fireEvent.click(saveButton());
    await waitFor(() => expect(onReset).toHaveBeenCalledTimes(1));
    expect(onSave).not.toHaveBeenCalled();
  });

  // No key can be pasted on this card, so a provider nothing can run on is not
  // a choice: its option stays in the list, says why, and cannot be picked.
  it("disables a provider that has no usable key, and says so on the option", async () => {
    const { onSave } = renderCard({
      effective: effective({}, { groq: { keySource: ChatLlmKeySource.NONE }, anthropic: { keySource: ChatLlmKeySource.PROVIDER_KEY } }),
    });
    fireEvent.keyDown(providerSelect(), { key: "Enter" });
    const groq = await screen.findByRole("option", { name: "Groq · no key available" });
    expect(groq).toHaveAttribute("aria-disabled", "true");
    expect(groq).toHaveAttribute("data-disabled");
    const anthropic = screen.getByRole("option", { name: "Anthropic · your key" });
    expect(anthropic).not.toHaveAttribute("aria-disabled", "true");

    // Picking it does nothing: the list stays open on the same selection (the
    // page behind an open list is hidden from the accessibility tree).
    fireEvent.click(groq);
    expect(screen.getByRole("option", { name: "Groq · no key available" })).toBeInTheDocument();
    const select = screen.getByRole("combobox", { name: "Planning voice provider", hidden: true });
    expect(select).toHaveTextContent("Same as planning chat (Anthropic / claude-sonnet-5-5)");
    expect(screen.getByRole("button", { name: "Save planning voice model", hidden: true })).toHaveAttribute(
      "aria-disabled",
      "true",
    );
    expect(onSave).not.toHaveBeenCalled();
  });

  it("warns when the model that would answer has no key to run on", () => {
    renderCard({
      effective: effective(
        { provider: "groq", model: "openai/gpt-oss-20b", source: ChatLlmSource.CHOICE, keySource: ChatLlmKeySource.NONE },
        { groq: { keySource: ChatLlmKeySource.NONE } },
      ),
    });
    expect(status()).toHaveTextContent(/No Groq key is available, so the Butler can't answer in a planning call yet/);
    // The stored choice is still what the select shows.
    expect(providerSelect()).toHaveTextContent("Groq · no key available");
  });

  it("shows a refused save on the card and keeps the pending choice", async () => {
    const onSave = vi.fn(() => Promise.reject(new Error("model has no price on record")));
    renderCard({ onSave });
    await choose(/^Groq/);
    fireEvent.click(saveButton());

    expect(await screen.findByRole("alert")).toHaveTextContent(/couldn't save.*no price on record/i);
    expect(providerSelect()).toHaveTextContent("Groq · included");
    expect(status()).toHaveTextContent("Answers with Anthropic / claude-sonnet-5-5");
  });
});

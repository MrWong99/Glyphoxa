import { describe, it, expect } from "vitest";
import { render, screen, fireEvent, waitFor } from "@testing-library/react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";

import {
  AuthService,
  CampaignService,
  ProviderService,
  VoiceService,
  ChatLlmKeySource,
  ChatLlmSource,
  ChatProviderOptionSchema,
  EffectiveChatLlmSchema,
  EffectiveLlmSchema,
  GetActiveCampaignResponseSchema,
  CampaignSchema,
  ListProviderConfigsResponseSchema,
  SaveProviderConfigResponseSchema,
  DeleteProviderConfigResponseSchema,
  GetProviderHealthResponseSchema,
  ListModelsResponseSchema,
  GetSpendCapsResponseSchema,
  type SaveProviderConfigRequest,
  type DeleteProviderConfigRequest,
  type ListModelsRequest,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { Configuration } from "./Configuration";
import { currentUser, usageSummary } from "./testRows";

// The Planning Voice Model choice wired into the Setup screen (ADR-0074): what
// the screen sends to ProviderService and how it re-reads the truth
// afterwards. The card's own behaviour is pinned in PlanningVoiceModelCard.test.

type Choice = { provider: "groq" | "anthropic"; model: string } | null;

// A stateful backend for a table on the plan's keys whose planning chat runs
// the platform default: no planning-voice row means a call follows the chat.
function backend(opts: {
  voice?: Choice;
  saves?: SaveProviderConfigRequest[];
  deletes?: DeleteProviderConfigRequest[];
  catalogs?: ListModelsRequest[];
  /** A server from before the Planning Call: the read carries no planning voice model. */
  legacy?: boolean;
}) {
  let voice: Choice = opts.voice ?? null;
  const callDefaults = { groq: "openai/gpt-oss-20b", anthropic: "claude-haiku-5-5" };
  const chat = { provider: "anthropic", model: "claude-sonnet-5-5" };
  const providers = (defaults: Record<"groq" | "anthropic", string>) =>
    (["groq", "anthropic"] as const).map((provider) =>
      create(ChatProviderOptionSchema, {
        provider,
        available: true,
        keySource: ChatLlmKeySource.PLATFORM,
        defaultModel: defaults[provider],
      }),
    );
  return createRouterTransport(({ service }) => {
    service(CampaignService, {
      getActiveCampaign: () =>
        create(GetActiveCampaignResponseSchema, {
          campaign: create(CampaignSchema, { id: "c", tenantId: "t", name: "Saltmarsh", system: "5e", language: "en" }),
        }),
    });
    service(VoiceService, {
      getProviderHealth: () => create(GetProviderHealthResponseSchema, { providers: [] }),
      listModels: (req) => {
        opts.catalogs?.push(req);
        const fast = req.provider === "anthropic" ? ["claude-haiku-5-5", "claude-sonnet-5-5"] : ["openai/gpt-oss-20b"];
        return create(ListModelsResponseSchema, { models: fast });
      },
    });
    service(AuthService, { getCurrentUser: currentUser });
    service(ProviderService, {
      getUsageSummary: usageSummary,
      listProviderConfigs: () =>
        create(ListProviderConfigsResponseSchema, {
          effectiveLlm: create(EffectiveLlmSchema, { provider: "anthropic", model: "claude-haiku-5-5", platformDefault: true }),
          effectiveChatLlm: create(EffectiveChatLlmSchema, {
            ...chat,
            source: ChatLlmSource.PLATFORM_DEFAULT,
            keySource: ChatLlmKeySource.PLATFORM,
            providers: providers({ groq: "openai/gpt-oss-120b", anthropic: "claude-sonnet-5-5" }),
          }),
          effectivePlanningVoiceLlm: opts.legacy
            ? undefined
            : create(EffectiveChatLlmSchema, {
                provider: voice ? voice.provider : chat.provider,
                model: voice ? voice.model || callDefaults[voice.provider] : chat.model,
                storedModel: voice?.model ?? "",
                source: voice ? ChatLlmSource.CHOICE : ChatLlmSource.PLANNING_CHAT,
                keySource: ChatLlmKeySource.PLATFORM,
                providers: providers(callDefaults),
              }),
        }),
      saveProviderConfig: (req) => {
        opts.saves?.push(req);
        if (req.slot === "planning_voice") voice = { provider: req.provider as "groq" | "anthropic", model: req.model };
        return create(SaveProviderConfigResponseSchema, {});
      },
      deleteProviderConfig: (req) => {
        opts.deletes?.push(req);
        if (req.slot === "planning_voice") voice = null;
        return create(DeleteProviderConfigResponseSchema, {});
      },
      getSpendCaps: () => create(GetSpendCapsResponseSchema, {}),
    });
  });
}

function renderScreen(transport: ReturnType<typeof backend>) {
  return render(
    <Providers transport={transport} queryClient={makeQueryClient()}>
      <Configuration />
    </Providers>,
  );
}

const providerSelect = () => screen.findByRole("combobox", { name: "Planning voice provider" });
const status = () => screen.getByTestId("planning-voice-model-status");

async function choose(name: RegExp) {
  fireEvent.keyDown(await providerSelect(), { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name }));
}

describe("Configuration planning voice model", () => {
  it("renders the choice directly after the planning chat's card", async () => {
    renderScreen(backend({}));
    expect(await providerSelect()).toHaveTextContent("Same as planning chat (Anthropic / claude-sonnet-5-5)");
    expect(status()).toHaveTextContent("Answers with Anthropic / claude-sonnet-5-5");

    const chatCard = document.getElementById("planning-chat") as HTMLElement;
    const voiceCard = status().closest(".gx-card") as HTMLElement;
    expect(chatCard.nextElementSibling).toBe(voiceCard);
    // A choice, not a key: nothing to paste.
    expect(voiceCard.querySelector("input")).toBeNull();
  });

  it("saves a choice as slot planning_voice with no key, then names the model a call now runs", async () => {
    const saves: SaveProviderConfigRequest[] = [];
    const catalogs: ListModelsRequest[] = [];
    renderScreen(backend({ saves, catalogs }));
    await choose(/^Groq · included/);
    fireEvent.click(screen.getByRole("button", { name: "Save planning voice model" }));

    await waitFor(() => expect(saves).toHaveLength(1));
    expect(saves[0]).toMatchObject({ slot: "planning_voice", provider: "groq", model: "", secret: "", activate: false });
    // The re-read after the save is the source of the status line.
    await waitFor(() => expect(status()).toHaveTextContent("Answers with Groq / openai/gpt-oss-20b"));
    expect(await providerSelect()).toHaveTextContent("Groq · included");
    expect(catalogs.some((r) => r.provider === "groq" && r.slot === "planning_voice")).toBe(true);
    // The planning chat's own choice is untouched by it.
    expect(screen.getByTestId("chat-model-status")).toHaveTextContent("Answers with Anthropic / claude-sonnet-5-5");
  });

  it("goes back to 'Same as planning chat' through DeleteProviderConfig", async () => {
    const saves: SaveProviderConfigRequest[] = [];
    const deletes: DeleteProviderConfigRequest[] = [];
    renderScreen(backend({ voice: { provider: "groq", model: "" }, saves, deletes }));
    expect(await providerSelect()).toHaveTextContent("Groq · included");

    await choose(/^Same as planning chat/);
    fireEvent.click(screen.getByRole("button", { name: "Save planning voice model" }));

    await waitFor(() => expect(deletes).toHaveLength(1));
    expect(deletes[0]).toMatchObject({ slot: "planning_voice" });
    expect(saves).toHaveLength(0);
    await waitFor(() => expect(status()).toHaveTextContent("Answers with Anthropic / claude-sonnet-5-5"));
  });

  it("shows no planning voice card for a server that reports none", async () => {
    renderScreen(backend({ legacy: true }));
    expect(await screen.findByTestId("chat-model-status")).toBeInTheDocument();
    expect(screen.queryByRole("combobox", { name: "Planning voice provider" })).not.toBeInTheDocument();
  });
});

import { useState } from "react";
import { useQuery } from "@connectrpc/connect-query";
import { AudioLines } from "lucide-react";

import {
  VoiceService,
  ChatLlmKeySource,
  ChatLlmSource,
  type EffectiveChatLlm,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Card } from "@/components/ui/Card";
import { Select } from "@/components/ui/Select";
import { Combobox } from "@/components/ui/Combobox";
import { Button } from "@/components/ui/Button";
import { errorMessage } from "@/lib/connectError";
import { useI18n } from "@/i18n";
import { llmProviderLabel } from "./llmProviders";

// PlanningVoiceModelCard is the Planning Voice Model choice on the Setup
// screen (ADR-0074): which model answers when the GM talks to the Butler in a
// Planning Call. Like the planning chat's model it is a CHOICE and not a key
// slot — "same as planning chat", or a provider and a model of its own. A
// spoken answer is waited for in silence, so the reason to choose at all is a
// faster model than the chat's.
//
// Unlike the chat's card there is no key to paste here: the choice stores none
// (ADR-0004) and runs on a key the table already has for that provider, or the
// plan's. A provider with no such key cannot be chosen; its option says so.
//
// Everything the card says about what answers comes from the server's
// effective_planning_voice_llm, the resolution a call runs. The pending
// selection never rewrites that line: until Save, it names what is stored.

/** The select value for "no choice": a call runs the planning chat's model. */
const SAME_AS_CHAT = "chat";

/** The slot the choice is saved, removed and its model catalog listed under. */
export const PLANNING_VOICE_SLOT = "planning_voice";

export function PlanningVoiceModelCard({
  effective,
  chat,
  onSave,
  onReset,
}: {
  /**
   * The LLM a Planning Call answers with. Undefined when the Setup read
   * carries none (a server from before the Planning Call): the card is then
   * not shown at all.
   */
  effective?: EffectiveChatLlm;
  /** The planning chat's LLM in effect, named in the "Same as planning chat" option. */
  chat?: EffectiveChatLlm;
  /** Stores the choice. An empty model is the provider's default for calls. */
  onSave: (provider: string, model: string) => Promise<unknown>;
  /** Removes the choice: back to "same as planning chat". */
  onReset: () => Promise<unknown>;
}) {
  const { t } = useI18n();
  // The pending edit. Each is undefined until the GM touches the control, so a
  // refetch after a save shows the stored state without an effect to reseed it.
  const [choice, setChoice] = useState<string | undefined>(undefined);
  const [model, setModel] = useState<string | undefined>(undefined);
  const [busy, setBusy] = useState(false);
  const [saveError, setSaveError] = useState<string | null>(null);

  const stored = effective?.source === ChatLlmSource.CHOICE ? effective.provider : SAME_AS_CHAT;
  const selected = choice ?? stored;
  const provider = selected === SAME_AS_CHAT ? "" : selected;
  const option = effective?.providers.find((p) => p.provider === provider);
  const onStored = provider !== "" && provider === stored;

  // The catalog of the selected provider for calls: the fast default first.
  // The server never fails this read (it degrades to a short priced list), and
  // the combobox takes free text either way.
  const models = useQuery(
    VoiceService.method.listModels,
    { provider, slot: PLANNING_VOICE_SLOT },
    { enabled: effective !== undefined && provider !== "" },
  );
  const catalog = models.data?.models ?? [];

  if (!effective) return null;

  const storedModel = onStored ? effective.storedModel : "";
  // What the combobox shows: the GM's pick, else the stored model, else the
  // provider's default for calls — a display default that is never sent.
  const shownModel = model ?? (storedModel || undefined) ?? (option?.defaultModel || catalog[0]);
  // What a save sends: an active pick or the stored model. "" asks the server
  // for the provider's default and keeps the choice on it as it changes.
  const modelToSend = model ?? storedModel;

  const dirty = selected !== stored || (provider !== "" && modelToSend !== storedModel);
  // Save is unavailable rather than disabled (aria-disabled below): this guard
  // is what makes an activation in that state do nothing.
  const cannotSave = busy || !dirty;

  function selectChoice(next: string) {
    setChoice(next);
    // The model belongs to the provider it was picked for.
    setModel(undefined);
    setSaveError(null);
  }

  async function handleSave() {
    if (cannotSave) return;
    setBusy(true);
    setSaveError(null);
    try {
      if (provider === "") await onReset();
      else await onSave(provider, modelToSend);
      // The refetched read now carries the saved state: drop the pending edit.
      setChoice(undefined);
      setModel(undefined);
    } catch (err) {
      // A refused save must leave visible evidence that nothing was stored.
      setSaveError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  const providerLabel = llmProviderLabel(effective.provider);
  const options = [
    {
      value: SAME_AS_CHAT,
      label: chat
        ? t("chat.pvSameAsChat", { provider: llmProviderLabel(chat.provider), model: chat.model })
        : t("chat.pvSameAsChatBare"),
    },
    ...effective.providers.map((p) => {
      const name = llmProviderLabel(p.provider);
      if (!p.available) {
        // No key to run on and none can be pasted here: not a choice. The
        // option stays, saying why. (A stored choice whose key has since gone
        // is still shown as the selection; the status above says it has none.)
        return { value: p.provider, label: t("chat.pvOptionNoKey", { provider: name }), disabled: true };
      }
      return {
        value: p.provider,
        label: t(p.keySource === ChatLlmKeySource.PLATFORM ? "chat.configOptionIncluded" : "chat.configOptionOwnKey", {
          provider: name,
        }),
      };
    }),
  ];

  return (
    <Card>
      <div className="gx-chat-model">
        <div className="gx-chat-model__head">
          <span className="gx-provider-row__icon">
            <AudioLines size={19} />
          </span>
          <div className="gx-chat-model__meta">
            <div className="gx-overline">{t("chat.pvKind")}</div>
            <div className="gx-provider-row__name">{t("chat.pvSlotName")}</div>
            <div className="gx-provider-row__desc">{t("chat.pvSlotDesc")}</div>
          </div>
        </div>

        {/* What answers right now, from the server — never the pending edit.
            A status region (polite, read as a whole): after a save the new
            "Answers with …" line is announced, not only repainted. */}
        <div className="gx-chat-model__status" role="status" data-testid="planning-voice-model-status">
          <p className="gx-chat-model__answers">
            {t("chat.configAnswersWith", { provider: providerLabel, model: effective.model })}
          </p>
          {effective.keySource === ChatLlmKeySource.NONE ? (
            <p className="gx-chat-model__warning">{t("chat.pvKeyNone", { provider: providerLabel })}</p>
          ) : (
            <p className="gx-chat-model__note">
              {effective.keySource === ChatLlmKeySource.CHAT_KEY
                ? t("chat.configKeyChat", { last4: effective.keyLast4 })
                : effective.keySource === ChatLlmKeySource.PROVIDER_KEY
                  ? t("chat.configKeyProvider", { provider: providerLabel, last4: effective.keyLast4 })
                  : t("chat.configKeyPlatform")}
            </p>
          )}
          {effective.source === ChatLlmSource.PLANNING_CHAT && (
            <p className="gx-chat-model__note">{t("chat.pvChainChat")}</p>
          )}
        </div>

        <div className="gx-chat-model__controls">
          <Select
            aria-label={t("chat.pvProviderAria")}
            options={options}
            value={selected}
            onValueChange={selectChoice}
            disabled={busy}
          />
          {provider !== "" && (
            <Combobox
              aria-label={t("config.modelAria", { name: t("chat.pvSlotName") })}
              options={catalog.map((m) => ({ value: m, label: m }))}
              value={shownModel}
              onValueChange={setModel}
              placeholder={t("config.modelPlaceholder")}
              searchPlaceholder={t("config.modelSearchPlaceholder")}
              allowCustom
              disabled={busy}
            />
          )}
        </div>

        <div className="gx-chat-model__actions">
          {dirty && <span className="gx-chat-model__note">{t("chat.configUnsaved")}</span>}
          {/* aria-disabled, never disabled: a natively disabled button cannot
              hold focus, and Save turns unavailable the moment a save starts
              and stays so once it has succeeded. */}
          <Button variant="primary" size="sm" aria-disabled={cannotSave} onClick={handleSave}>
            {t("chat.pvSave")}
          </Button>
        </div>
        {saveError && (
          <p className="gx-chat-model__error" role="alert">
            {t("common.couldntSave", { message: saveError })}
          </p>
        )}
      </div>
    </Card>
  );
}

import { useEffect, useId, useMemo, useState } from "react";
import { createConnectQueryKey, useMutation, useQuery, useTransport } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { create } from "@bufbuild/protobuf";
import { toast } from "sonner";
import { UserRound } from "lucide-react";

import { CampaignService, GetMyCharacterResponseSchema } from "@gen/glyphoxa/management/v1/management_pb";
import type { GetMyCharacterResponse, MyCharacter } from "@gen/glyphoxa/management/v1/management_pb";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { Card } from "@/components/ui/Card";
import { ChipInput } from "@/components/ui/ChipInput";
import { EmptyState } from "@/components/ui/EmptyState";
import { ErrorState } from "@/components/ui/ErrorState";
import { Input } from "@/components/ui/Input";
import { Skeleton } from "@/components/ui/Skeleton";
import { Switch } from "@/components/ui/Switch";
import { Textarea } from "@/components/ui/Textarea";
import { useDirtyGuard } from "@/components/ui/useDirtyGuard";
import { useI18n, type TFunc } from "@/i18n";
import { errorMessage, errorReason } from "@/lib/connectError";
import { invalidateMethodQueries } from "@/lib/queryClient";
import { JournalSection } from "./CharacterJournal";

// "My character" (ADR-0066) is a player's own view of the Character they play:
// its name and aliases, the Player Profile a Stand-in plays from, their
// Stand-in Consent, and the Session Journal written about them.
//
// The server decides WHICH Character this is — the one bound to the caller's
// Discord account in the Campaign the session acts in — so nothing here sends
// an id, and a player can never reach another player's Character from it.
//
// Two things are deliberately separate:
//
//   the form     name, aliases and profile, saved together with Save;
//   the consent  one switch that takes effect the moment it is flipped, by a
//                call of its own. Saving the form never gives or withdraws
//                consent, and flipping the switch never saves the form.

/** The Player Profile's limit, in characters. Mirrors standin.MaxProfileRunes. */
export const MAX_PROFILE_CHARS = 3000;

// The server counts runes, so an emoji is one character here too.
const runeCount = (s: string) => [...s].length;

/** A refused save, in the player's language where the server names the reason. */
function saveErrorMessage(err: unknown, t: TFunc): string {
  switch (errorReason(err)) {
    case "character_name_taken":
      return t("character.errNameTaken");
    case "character_no_entry":
      return t("character.errNoEntry");
    case "character_save_too_soon":
      return t("character.errTooSoon");
    default:
      return t("common.couldntSave", { message: errorMessage(err) });
  }
}

export function MyCharacterPanel() {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const transport = useTransport();
  const query = useQuery(CampaignService.method.getMyCharacter, {});
  // The EXACT key that read writes, so a save's answer replaces the cached
  // Character at once instead of leaving the form "unsaved" until a re-read.
  const key = useMemo(
    () =>
      createConnectQueryKey({
        schema: CampaignService.method.getMyCharacter,
        transport,
        input: {},
        cardinality: "finite",
      }),
    [transport],
  );
  const put = (character: MyCharacter | undefined) => {
    if (character) {
      queryClient.setQueryData<GetMyCharacterResponse>(key, create(GetMyCharacterResponseSchema, { character }));
    }
  };

  const edits = useDirtyGuard();

  const removeEntry = useMutation(CampaignService.method.deleteMyJournalEntry, {
    onSuccess: () => void invalidateMethodQueries(queryClient, CampaignService.method.getMyCharacter),
    onError: (err) => toast.error(t("journal.couldntDelete", { message: errorMessage(err) })),
  });

  if (!query.data) {
    if (query.isPending) return <Skeleton.Row count={3} avatar={false} label={t("character.loading")} />;
    return (
      <ErrorState
        title={t("character.loadErrorTitle")}
        message={errorMessage(query.error)}
        onRetry={() => void query.refetch()}
        retrying={query.isFetching}
      />
    );
  }

  const character = query.data.character;
  if (!character) {
    return (
      <EmptyState
        icon={<UserRound size={22} />}
        title={t("character.noneTitle")}
        description={t("character.noneDesc")}
        titleAs="h2"
      />
    );
  }

  return (
    <div className="gx-my-character">
      <CharacterForm character={character} onSaved={put} onDirtyChange={edits.markDirty} />
      <ConsentCard character={character} onChanged={put} />
      <Card className="gx-my-character__card">
        <JournalSection
          titleAs="h2"
          entries={character.journal}
          banner={t("journal.bannerOwn")}
          empty={t("journal.emptyOwn")}
          onDelete={(id) => removeEntry.mutate({ id })}
          deleting={removeEntry.isPending}
        />
      </Card>
      {edits.dialog}
    </div>
  );
}

function CharacterForm({
  character,
  onSaved,
  onDirtyChange,
}: {
  character: MyCharacter;
  onSaved: (character: MyCharacter | undefined) => void;
  onDirtyChange: (dirty: boolean) => void;
}) {
  const { t } = useI18n();
  const [name, setName] = useState(character.name);
  const [aliases, setAliases] = useState<string[]>(character.aliases);
  const [aliasDraft, setAliasDraft] = useState("");
  // The alias field owns its typed text; remounting it is how a save empties it.
  const [aliasFieldEpoch, setAliasFieldEpoch] = useState(0);
  const [profile, setProfile] = useState(character.profile);

  const save = useMutation(CampaignService.method.updateMyCharacter, {
    onSuccess: (res) => {
      onSaved(res.character);
      // What was saved is not what was typed: the name went out trimmed and an
      // alias still in the box went out as an alias. Take both as stored, or
      // the form reads "unsaved" for ever after a save that worked.
      if (res.character) setName(res.character.name);
      setAliasDraft("");
      setAliasFieldEpoch((n) => n + 1);
    },
  });

  // Dirtiness is derived against the live Character: a save's answer replaces
  // it, so a saved form reads clean again without bookkeeping.
  const isDirty =
    name !== character.name ||
    profile !== character.profile ||
    aliasDraft.trim() !== "" ||
    aliases.join("\u0000") !== character.aliases.join("\u0000");
  useEffect(() => {
    onDirtyChange(isDirty);
  }, [isDirty, onDirtyChange]);
  useEffect(
    () => () => onDirtyChange(false), // unmount lifts the guard
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [],
  );

  const length = runeCount(profile);
  const tooLong = length > MAX_PROFILE_CHARS;
  const canSave = isDirty && name.trim() !== "" && !tooLong && !save.isPending;

  const submit = () => {
    if (!canSave) return;
    // An alias still in the draft box counts: it was typed, then Save pressed.
    const draft = aliasDraft.trim();
    const all = draft !== "" && !aliases.includes(draft) ? [...aliases, draft] : aliases;
    if (draft !== "") setAliases(all);
    save.mutate({ name: name.trim(), aliases: all, profile });
  };

  const count = (
    <span className="gx-my-character__count">
      {t("character.profileCount", { n: length, max: MAX_PROFILE_CHARS })}
    </span>
  );

  return (
    <Card accent className="gx-editor gx-my-character__card">
      <Input
        label={t("components.characterNameLabel")}
        value={name}
        onChange={(e) => setName(e.target.value)}
      />
      <ChipInput
        key={aliasFieldEpoch}
        label={t("components.aliasesLabel")}
        hint={t("character.aliasesHint")}
        values={aliases}
        onChange={setAliases}
        onDraftChange={setAliasDraft}
        commitOnBlur={false}
        max={8}
      />
      <Textarea
        label={t("character.profileLabel")}
        hint={
          character.hasEntry ? (
            <span className="gx-my-character__profile-hint">
              <span>{t("character.profileHint")}</span>
              {count}
            </span>
          ) : (
            t("character.profileNoEntry")
          )
        }
        // The Textarea shows its error in the hint's place: keep the count there.
        error={
          tooLong ? (
            <span className="gx-my-character__profile-hint">
              <span>{t("character.profileTooLong", { max: MAX_PROFILE_CHARS })}</span>
              {count}
            </span>
          ) : null
        }
        autoGrow
        rows={6}
        maxRows={24}
        value={profile}
        disabled={!character.hasEntry}
        onChange={(e) => setProfile(e.target.value)}
      />

      <div className="gx-my-character__actions">
        <Button variant="primary" onClick={submit} disabled={!canSave}>
          {save.isPending ? t("common.saving") : t("common.saveChanges")}
        </Button>
        {/* Always in the tree, so a screen reader hears it appear and go. */}
        <span role="status">
          {isDirty ? (
            <Badge variant="warning" size="sm">
              {t("common.unsavedChanges")}
            </Badge>
          ) : (
            save.isSuccess && <span className="gx-editor__status">{t("common.saved")}</span>
          )}
        </span>
        {save.isError && (
          <span className="gx-editor__status gx-editor__status--error" role="alert">
            {saveErrorMessage(save.error, t)}
          </span>
        )}
      </div>
    </Card>
  );
}

function ConsentCard({
  character,
  onChanged,
}: {
  character: MyCharacter;
  onChanged: (character: MyCharacter | undefined) => void;
}) {
  const { t } = useI18n();
  const headingId = useId();
  const explainId = useId();
  const setConsent = useMutation(CampaignService.method.setMyStandInConsent, {
    onSuccess: (res) => onChanged(res.character),
  });
  // Consent the GM gave for a player who had no account is not the player's
  // own: it stops counting once they have one, and reads as "off" here until
  // they switch it on themselves.
  const byGm = character.standinConsent && character.standinConsentBy === "gm";
  const given = character.standinConsent && !byGm;

  return (
    <Card className="gx-my-character__card">
      <section className="gx-my-character__consent" aria-labelledby={headingId}>
        <h2 className="gx-journal__title" id={headingId}>
          {t("character.standinTitle")}
        </h2>
        <p className="gx-my-character__explain" id={explainId}>
          {t("character.consentExplain")}
        </p>
        <Switch
          label={t("character.consentSwitch")}
          checked={given}
          disabled={setConsent.isPending}
          aria-describedby={explainId}
          onCheckedChange={(consent) => setConsent.mutate({ consent })}
        />
        {byGm && (
          // The switch reads "off", so it cannot SEND an off — and the GM's
          // yes is still stored. This is the player's way to say no outright,
          // which also withdraws a stand-in that is live right now.
          <div className="gx-my-character__decline">
            <p className="gx-field__hint">{t("character.consentByGm")}</p>
            <Button
              variant="secondary"
              size="sm"
              disabled={setConsent.isPending}
              onClick={() => setConsent.mutate({ consent: false })}
            >
              {t("character.consentDecline")}
            </Button>
          </div>
        )}
        {given && !character.standinVoiceSet && (
          <p className="gx-field__hint">{t("character.consentNoVoice")}</p>
        )}
        {setConsent.isError && (
          <span className="gx-editor__status gx-editor__status--error" role="alert">
            {t("character.couldntSetConsent", { message: errorMessage(setConsent.error) })}
          </span>
        )}
      </section>
    </Card>
  );
}

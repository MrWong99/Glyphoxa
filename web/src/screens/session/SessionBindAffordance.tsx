import { useMemo, useState } from "react";
import { useQuery, useMutation } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { UserPlus } from "lucide-react";
import { toast } from "sonner";

import { CampaignService } from "@gen/glyphoxa/management/v1/management_pb";
import { Card } from "@/components/ui/Card";
import { Button } from "@/components/ui/Button";
import { Select } from "@/components/ui/Select";
import { PlayerBindForm } from "@/components/PlayerBindForm";
import type { PlayerBindFields } from "@/components/PlayerBindForm";
import { invalidateCharacterWrites } from "@/screens/campaign/knowledgeCache";
import { useI18n } from "@/i18n";
import { apiErrorMessage, errorMessage } from "@/lib/connectError";

// NEW_TARGET is the sentinel Character-select value for "create a new Character"
// (Radix Select forbids an empty item value).
const NEW_TARGET = "__new__";

// SessionBindAffordance is the Session screen's in-flight "unmapped player" bind
// affordance (#279): mid-session the GM can create a Character or reassign an
// existing one to a Discord User WITHOUT leaving (or restarting) the Voice
// Session. It reuses the shared PlayerBindForm and the same CampaignService bind
// RPCs the Players panel uses, so the binding is a plain Character-row write — no
// SessionService call, no restart. With #281 the relay picks the change up on the
// speaker's next Line; this component's job stops at the RPC round-trip.

/** A Discord User to start the form with (the "not linked" notice's pick). */
export type BindPrefill = { discordUserId: string; name: string };

export function SessionBindAffordance({
  open: openProp,
  onOpenChange,
  prefill = null,
}: {
  /** Drive the form from outside; left out, the affordance keeps its own state. */
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
  /**
   * Seeds a NEW Character with this Discord User: the name is their display
   * name (the GM corrects it to the Character's), the binding is already made.
   */
  prefill?: BindPrefill | null;
} = {}) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const [ownOpen, setOwnOpen] = useState(false);
  const open = openProp ?? ownOpen;
  const setOpen = (next: boolean) => {
    setOwnOpen(next);
    onOpenChange?.(next);
  };
  // targetId is the existing Character being reassigned, or NEW_TARGET for a new
  // one (Radix Select forbids an empty-string item value). The form is keyed on it
  // so switching target reseeds the fields.
  const [targetId, setTargetId] = useState(NEW_TARGET);

  // Soft reads: retry:false + empty fallbacks so a degraded call never blocks the
  // affordance (the picker just falls back to free-text). enabled:open so nothing
  // fetches while collapsed — the reads (incl. the live GetMember fan-out behind
  // ListDiscordVoiceMembers) fire only when the GM opens the form, never repeatedly
  // on window focus during a live session.
  const charactersQuery = useQuery(
    CampaignService.method.listCharacters,
    {},
    { retry: false, enabled: open },
  );
  const characters = useMemo(() => charactersQuery.data?.characters ?? [], [charactersQuery.data]);
  const membersQuery = useQuery(
    CampaignService.method.listDiscordVoiceMembers,
    {},
    { retry: false, enabled: open },
  );
  const members = useMemo(() => membersQuery.data?.members ?? [], [membersQuery.data]);

  const target = characters.find((c) => c.id === targetId) ?? null;

  // The Character list AND the wiki entries written with it (ADR-0066): the
  // Session board keeps those entries read, and the Players view would look a
  // just-bound Character's entry up in that list.
  const invalidateCharacters = () => invalidateCharacterWrites(queryClient);

  const close = () => {
    setOpen(false);
    setTargetId(NEW_TARGET);
  };

  const createCharacter = useMutation(CampaignService.method.createCharacter, {
    onSuccess: () => {
      invalidateCharacters();
      toast.success(t("session.boundPlayer"));
      close();
    },
    onError: (err: Error) => toast.error(t("session.couldntBindPlayer", { message: apiErrorMessage(err, t) })),
  });
  const updateCharacter = useMutation(CampaignService.method.updateCharacter, {
    onSuccess: () => {
      invalidateCharacters();
      toast.success(t("session.reassignedCharacter"));
      close();
    },
    onError: (err: Error) =>
      toast.error(t("session.couldntReassignCharacter", { message: errorMessage(err) })),
  });

  const pending = createCharacter.isPending || updateCharacter.isPending;

  const submit = (fields: PlayerBindFields) => {
    if (target) {
      updateCharacter.mutate({ id: target.id, ...fields });
    } else {
      createCharacter.mutate(fields);
    }
  };

  if (!open) {
    return (
      <div className="gx-session__bind">
        <Button
          variant="secondary"
          size="sm"
          iconStart={<UserPlus size={14} />}
          onClick={() => setOpen(true)}
          data-testid="bind-player-open"
        >
          {t("session.bindPlayer")}
        </Button>
      </div>
    );
  }

  return (
    <Card accent className="gx-session__bind-form">
      <span className="gx-overline">{t("session.bindPlayer")}</span>
      {characters.length > 0 && (
        <Select
          label={t("session.character")}
          value={targetId}
          onValueChange={setTargetId}
          options={[
            { value: NEW_TARGET, label: t("session.newCharacter") },
            ...characters.map((c) => ({ value: c.id, label: c.name })),
          ]}
        />
      )}
      <PlayerBindForm
        // Re-seeded when the target changes, and when another person is picked
        // from the "not linked" notice while the form is already open.
        key={`${targetId}:${prefill?.discordUserId ?? ""}`}
        initial={
          target
            ? {
                name: target.name,
                aliases: target.aliases,
                // Reassigning to the picked person is the point of the prefill.
                discordUserId: prefill?.discordUserId ?? target.discordUserId,
              }
            : prefill
              ? { name: prefill.name, aliases: [], discordUserId: prefill.discordUserId }
              : undefined
        }
        members={members}
        submitLabel={target ? t("session.reassign") : t("session.createAndBind")}
        pending={pending}
        error={
          createCharacter.isError
            ? t("session.couldntBind", { message: apiErrorMessage(createCharacter.error, t) })
            : updateCharacter.isError
              ? t("session.couldntReassign", { message: errorMessage(updateCharacter.error) })
              : null
        }
        onSubmit={submit}
        onCancel={close}
      />
    </Card>
  );
}

import { useId, useState } from "react";
import { useMutation, useQuery } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { timestampDate } from "@bufbuild/protobuf/wkt";
import { toast } from "sonner";
import { Trash2 } from "lucide-react";

import { CampaignService } from "@gen/glyphoxa/management/v1/management_pb";
import type { CharacterJournalEntry } from "@gen/glyphoxa/management/v1/management_pb";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog";
import { ErrorState } from "@/components/ui/ErrorState";
import { IconButton } from "@/components/ui/IconButton";
import { ReadAloudButton } from "@/components/ui/ReadAloudButton";
import { Skeleton } from "@/components/ui/Skeleton";
import { useI18n, type Lang, type TFunc } from "@/i18n";
import { errorMessage } from "@/lib/connectError";
import { invalidateMethodQueries } from "@/lib/queryClient";

// The Session Journal (ADR-0066): after each session a short note per Player
// Character — where they were, what they were after, the last thing they did —
// written by a model from what the player said. A Stand-in reads it so it picks
// up where the player left off.
//
// It is NOT canon and not a wiki row, and both surfaces that show it say so:
// the player's own under "My character" (JournalSection, fed by GetMyCharacter)
// and the GM's on the Character's wiki entry (CharacterJournal). Nobody edits
// an entry; either of them may delete one.

function when(entry: CharacterJournalEntry, lang: Lang, t: TFunc): string {
  return entry.sessionStartedAt
    ? timestampDate(entry.sessionStartedAt).toLocaleString(lang, { dateStyle: "medium", timeStyle: "short" })
    : t("journal.unknownSession");
}

/**
 * JournalSection is the journal as a labelled region: the not-canon banner,
 * the entries newest first as the server sent them, and a delete per entry
 * that asks first. It holds no RPC — `onDelete` is the caller's.
 */
export function JournalSection({
  entries,
  banner,
  empty,
  onDelete,
  deleting = false,
  titleAs: Title = "h3",
}: {
  entries: readonly CharacterJournalEntry[];
  /** Says who the note was written from: "what you said" / "what the player said". */
  banner: string;
  empty: string;
  onDelete: (id: string) => void;
  deleting?: boolean;
  /** The heading's level: h3 among an entry's sections, h2 on a page of its own. */
  titleAs?: "h2" | "h3";
}) {
  const { t, lang } = useI18n();
  const headingId = useId();
  const [confirm, setConfirm] = useState<CharacterJournalEntry | null>(null);
  const rows: [label: string, value: (e: CharacterJournalEntry) => string][] = [
    [t("journal.wasAt"), (e) => e.wasAt],
    [t("journal.wanted"), (e) => e.wanted],
    [t("journal.lastDid"), (e) => e.lastDid],
  ];

  return (
    <section className="gx-journal" aria-labelledby={headingId}>
      <Title className="gx-journal__title" id={headingId}>
        {t("journal.title")}
      </Title>
      <p className="gx-journal__banner">{banner}</p>
      {entries.length === 0 ? (
        <p className="gx-field__hint">{empty}</p>
      ) : (
        <ul className="gx-journal__list">
          {entries.map((entry) => {
            const entrySpeech = rows
              .map(([label, value]) => {
                const v = value(entry).trim();
                return v ? `${label}: ${v}` : "";
              })
              .filter(Boolean)
              .join(". ");
            return (
              <li key={entry.id} className="gx-journal__entry">
                <div className="gx-journal__head">
                  <span className="gx-journal__when">{when(entry, lang, t)}</span>
                  <div className="gx-journal__actions">
                    {entrySpeech !== "" && (
                      <ReadAloudButton
                        text={entrySpeech}
                        variant="compact"
                        size="sm"
                        ariaLabel={t("voice.listenAria", { subject: when(entry, lang, t) })}
                      />
                    )}
                    <IconButton
                      tone="danger"
                      size="sm"
                      label={t("journal.deleteAria", { when: when(entry, lang, t) })}
                      disabled={deleting}
                      onClick={() => setConfirm(entry)}
                    >
                      <Trash2 size={14} />
                    </IconButton>
                  </div>
                </div>
                <dl className="gx-journal__facts">
                  {rows.map(
                    ([label, value]) =>
                      value(entry).trim() !== "" && (
                        <div key={label} className="gx-journal__row">
                          <dt>{label}</dt>
                          <dd>{value(entry)}</dd>
                        </div>
                      ),
                  )}
                </dl>
              </li>
            );
          })}
        </ul>
      )}

      {confirm && (
        <ConfirmDialog
          open
          onOpenChange={(open) => {
            if (!open) setConfirm(null);
          }}
          title={t("journal.deleteTitle")}
          description={t("journal.deleteDesc")}
          confirmLabel={t("journal.deleteConfirm")}
          onConfirm={() => {
            onDelete(confirm.id);
            setConfirm(null);
          }}
        />
      )}
    </section>
  );
}

/** The GM's view of one Character's journal, on that Character's wiki entry. */
export function CharacterJournal({ characterId }: { characterId: string }) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const journal = useQuery(CampaignService.method.listCharacterJournal, { characterId });
  const remove = useMutation(CampaignService.method.deleteCharacterJournalEntry, {
    onSuccess: () => void invalidateMethodQueries(queryClient, CampaignService.method.listCharacterJournal),
    // The confirm dialog is gone by now: a refused delete needs its own voice.
    onError: (err) => toast.error(t("journal.couldntDelete", { message: errorMessage(err) })),
  });

  if (journal.isPending) return <Skeleton lines={2} />;
  if (journal.isError) {
    return (
      <ErrorState
        size="inline"
        title={t("journal.loadError")}
        description={null}
        message={errorMessage(journal.error)}
        onRetry={() => void journal.refetch()}
        retrying={journal.isFetching}
      />
    );
  }
  return (
    <JournalSection
      entries={journal.data.entries}
      banner={t("journal.bannerGm")}
      empty={t("journal.emptyGm")}
      onDelete={(id) => remove.mutate({ id })}
      deleting={remove.isPending}
    />
  );
}

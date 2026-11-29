import { useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { FolderOpen, Upload } from "lucide-react";

import { CampaignService } from "@gen/glyphoxa/management/v1/management_pb";
import { useScreenNav } from "@/app/screenNav";
import { Alert } from "@/components/ui/Alert";
import { Button } from "@/components/ui/Button";
import { Dialog, DialogClose } from "@/components/ui/Dialog";
import { Field } from "@/components/ui/Field";
import { SegmentedControl } from "@/components/ui/SegmentedControl";
import { WorkingButton } from "@/components/WorkingButton";
import { afterEditorsSettle, useCampaignSwitch } from "@/components/useCampaignSwitch";
import { useI18n, type Lang, type MessageKey, type TFunc } from "@/i18n";
import { errorMessage } from "@/lib/connectError";
import {
  BundleRequestError,
  FOUNDRY_MAX_FILES,
  FOUNDRY_MAX_PICK_BYTES,
  FOUNDRY_MAX_UPLOAD_BYTES,
  importFoundryExport,
  isBundleBusy,
  isBundleTooLarge,
  type FoundryImportSummary,
  type FoundryVisibility,
} from "@/lib/download";
import { invalidateMethodQueries } from "@/lib/queryClient";

import "./foundryImportDialog.css";

// What the picker offers. Foundry exports are a zip of the world folder, or
// JSON from right-click → Export Data or from the Foundry CLI. YAML (the CLI's
// `unpack --yaml`) is not offered: the server does not read it, and a picker
// that lists .yml files says it does. A YAML file that arrives anyway, inside
// a zip or picked through "All files", is counted in a notice
// (foundry_yaml_skipped), and an upload of nothing else is refused with a
// sentence of its own (foundry_only_yaml), so the GM is told either way.
const ACCEPT = ".zip,.json,application/zip,application/json";

// A multi-select of exported documents can be dozens of names (one upload takes
// FOUNDRY_MAX_FILES of them); the list shows the first few and counts the rest.
const SHOWN_FILES = 6;

// The refusals (HTTP 400 with a code) that have copy of their own: the
// converter's, and the upload handler's file-count limit, which the dialog
// checks itself but a stale page or a changed limit can still run into. A code
// that is not here falls back to the server's message.
const ERROR_COPY: Record<string, MessageKey> = {
  foundry_empty: "components.foundryErrorEmpty",
  foundry_only_yaml: "components.foundryErrorOnlyYaml",
  foundry_too_many_entries: "components.foundryErrorTooManyEntries",
  foundry_too_much_text: "components.foundryErrorTooMuchText",
  foundry_too_slow: "components.foundryErrorTooSlow",
  foundry_bad_option: "components.foundryErrorBadOption",
  upload_too_many_files: "components.foundryTooManyFiles",
};

// One sentence per notice the converter can attach to a SUCCESSFUL import. A
// code that is not here is not shown: a raw key would tell the GM nothing, and
// a newer server must not break an older page.
const NOTICE_COPY: Record<string, MessageKey> = {
  foundry_pages_skipped: "components.foundryNoticePagesSkipped",
  foundry_journals_empty: "components.foundryNoticeJournalsEmpty",
  foundry_actors_skipped: "components.foundryNoticeActorsSkipped",
  foundry_actors_no_bio: "components.foundryNoticeActorsNoBio",
  foundry_scenes_skipped: "components.foundryNoticeScenesSkipped",
  foundry_images_missing: "components.foundryNoticeImagesMissing",
  foundry_images_unsupported: "components.foundryNoticeImagesUnsupported",
  foundry_images_over_budget: "components.foundryNoticeImagesOverBudget",
  foundry_pins_dropped: "components.foundryNoticePinsDropped",
  foundry_pins_approximate: "components.foundryNoticePinsApproximate",
  foundry_text_truncated: "components.foundryNoticeTextTruncated",
  foundry_module_content: "components.foundryNoticeModuleContent",
  foundry_files_ignored: "components.foundryNoticeFilesIgnored",
  foundry_links_dropped: "components.foundryNoticeLinksDropped",
  foundry_ownership_missing: "components.foundryNoticeOwnershipMissing",
  foundry_yaml_skipped: "components.foundryNoticeYamlSkipped",
  foundry_documents_dropped: "components.foundryNoticeDocumentsDropped",
  foundry_notes_private: "components.foundryNoticeNotesPrivate",
};

// formatSize says a byte count the way a file manager does: whole kilobytes
// below one megabyte, megabytes with at most one decimal above.
function formatSize(t: TFunc, lang: Lang, bytes: number): string {
  const mb = bytes / (1024 * 1024);
  if (mb < 1) {
    return t("components.foundrySizeKB", { n: Math.max(1, Math.round(bytes / 1024)).toLocaleString(lang) });
  }
  return t("components.foundrySizeMB", { n: mb.toLocaleString(lang, { maximumFractionDigits: 1 }) });
}

type Failure = { tone: "warning" | "danger"; title: string; message: string };

// failureFor picks the sentence for a refused import: the two refusals every
// bundle endpoint shares (503 busy, 413 too large), then the converter's own
// codes, then whatever the server said.
function failureFor(t: TFunc, err: unknown): Failure {
  if (isBundleBusy(err)) {
    // Not a failure of this upload: the pod reads one bundle at a time.
    return { tone: "warning", title: t("campaigns.bundleBusyTitle"), message: t("campaigns.bundleBusy") };
  }
  const title = t("components.foundryFailedTitle");
  if (isBundleTooLarge(err)) return { tone: "danger", title, message: t("components.foundryTooLarge") };
  const key = err instanceof BundleRequestError && err.code ? ERROR_COPY[err.code] : undefined;
  // {max} is the file-count limit; the other sentences take no parameters.
  return { tone: "danger", title, message: key ? t(key, { max: FOUNDRY_MAX_FILES }) : errorMessage(err) };
}

type Props = {
  open: boolean;
  onClose: () => void;
  /** Runs once the GM switched to the imported campaign (not when the switch is deferred or declined). */
  onSwitched?: () => void;
};

// FoundryImportDialog — "Foundry VTT export…" behind the Campaigns page's Import
// menu (#289). The GM picks a Foundry export, chooses how Foundry's ownership
// becomes GM-only, and the server converts it and imports the result as a NEW
// campaign. Like the bundle import it never activates that campaign by itself
// (ADR-0053 d7): the result view reports what came in — and what the converter
// left out — and offers the switch.
//
// Mounted for as long as its parent is, and told when to show: the guarded
// switch (useCampaignSwitch) may still be asking "Discard unsaved changes?"
// after this dialog has closed, so the hook has to outlive it. The form itself
// is mounted only while open, which is what resets it for the next import.
export function FoundryImportDialog({ open, onClose, onSwitched }: Props) {
  const { t } = useI18n();
  const nav = useScreenNav();
  const campaignSwitch = useCampaignSwitch();

  const switchToImported = (imported: FoundryImportSummary) => {
    onClose();
    campaignSwitch.switchTo(
      { id: imported.campaignId, name: imported.name },
      {
        onSwitched: ({ deferred }) => {
          onSwitched?.();
          // A switch deferred by a live Voice Session has not happened yet: the
          // Overview would still be the session's campaign.
          if (!deferred) afterEditorsSettle(() => nav.goCampaignView("overview"));
        },
        onError: (err) =>
          toast.error(t("components.importedCouldntSwitch", { message: errorMessage(err) })),
      },
    );
  };

  return (
    <>
      {open && (
        <FoundryImportForm
          keepActive={campaignSwitch.keepActive}
          switchPending={campaignSwitch.pending}
          onSwitch={switchToImported}
          onClose={onClose}
        />
      )}
      {/* Outside the dialog: the "Discard unsaved changes?" question has to
          outlive the result view that closes underneath it. */}
      {campaignSwitch.dialog}
    </>
  );
}

function FoundryImportForm({
  keepActive,
  switchPending,
  onSwitch,
  onClose,
}: {
  keepActive: <T>(write: () => Promise<T>) => Promise<T>;
  switchPending: boolean;
  onSwitch: (imported: FoundryImportSummary) => void;
  onClose: () => void;
}) {
  const { t, lang } = useI18n();
  const queryClient = useQueryClient();
  const inputRef = useRef<HTMLInputElement>(null);

  const [files, setFiles] = useState<File[]>([]);
  const [visibility, setVisibility] = useState<FoundryVisibility>("foundry");
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<Failure | null>(null);
  const [summary, setSummary] = useState<FoundryImportSummary | null>(null);

  // The reason for a refusal is the last thing in a body that scrolls: on a
  // phone-height sheet it would appear below the fold, under a button that
  // just stopped spinning. Bring it into view when it arrives.
  const failureRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (failure) failureRef.current?.scrollIntoView?.({ block: "nearest" });
  }, [failure]);

  const totalBytes = files.reduce((sum, file) => sum + file.size, 0);
  // Refused here, before an oversized upload has run its course only to be
  // answered with a 413 (or, for the file count, a 400). The server enforces
  // both limits regardless.
  const overLimit = totalBytes > FOUNDRY_MAX_PICK_BYTES;
  const tooManyFiles = files.length > FOUNDRY_MAX_FILES;

  const onFilesChosen = (e: React.ChangeEvent<HTMLInputElement>) => {
    const chosen = Array.from(e.target.files ?? []);
    // Reset so re-picking the SAME files still fires a change.
    e.target.value = "";
    // A cancelled picker reports no files: keep the earlier choice.
    if (chosen.length === 0) return;
    setFiles(chosen);
    setFailure(null);
  };

  const run = async () => {
    if (busy || files.length === 0 || overLimit || tooManyFiles) return;
    setBusy(true);
    setFailure(null);
    try {
      // The imported campaign is the newest one; it must not become the Active
      // Campaign by being that before the GM chose "Switch" (ADR-0053 d7).
      const result = await keepActive(() => importFoundryExport(files, { visibility }));
      // listCampaigns is sweep-invariant: invalidate it now so the new campaign
      // is in the lists whether or not the GM switches to it.
      void invalidateMethodQueries(queryClient, CampaignService.method.listCampaigns);
      setSummary(result);
      toast.success(t("components.importedTitle", { name: result.name }));
    } catch (err) {
      // Stays open with the reason: the files and the choice are still there
      // for the retry.
      const refusal = failureFor(t, err);
      setFailure(refusal);
      // And a toast, as the bundle import does (ADR-0017): the dialog holds its
      // own close while busy but cannot hold a navigation, and an alert in an
      // unmounted form reports nowhere.
      toast.error(t("components.couldntImportCampaign", { message: refusal.message }));
    } finally {
      setBusy(false);
    }
  };

  // ONE dialog for the form and for the result. Swapping in a second <Dialog>
  // would unmount the one that knows what opened it: the Import menu's trigger
  // is handed over once (useRestoreFocus), so a fresh dialog could only give
  // focus back to <body> when the GM answers "Not now".
  return (
    <Dialog
      open
      onOpenChange={(next) => {
        // The server is converting the upload; closing now would lose the answer.
        if (!next && !busy) onClose();
      }}
      title={summary ? t("components.importedTitle", { name: summary.name }) : t("components.foundryTitle")}
      description={
        summary
          ? t("components.importedSwitchPrompt", { name: summary.name })
          : t("components.foundryDesc")
      }
      // A stray click on the backdrop must not throw the chosen files away, nor
      // dismiss the result before it was read.
      closeOnOutsideClick={false}
      footer={
        summary ? (
          // Closing the result any other way is "Not now": the campaign is in
          // the list, unselected.
          <>
            <DialogClose>
              <Button variant="ghost">{t("components.importNotNow")}</Button>
            </DialogClose>
            <Button variant="primary" disabled={switchPending} onClick={() => onSwitch(summary)}>
              {t("components.importSwitch")}
            </Button>
          </>
        ) : (
          <>
            <DialogClose>
              <Button variant="ghost">{t("common.cancel")}</Button>
            </DialogClose>
            {/* Busy, not disabled, while the server converts (WorkingButton);
                fetch exposes no upload progress, so there is no percentage. */}
            <WorkingButton
              variant="primary"
              iconStart={<Upload />}
              working={busy}
              disabled={files.length === 0 || overLimit || tooManyFiles}
              onClick={() => void run()}
            >
              {busy ? t("components.importing") : t("components.foundryImportAction")}
            </WorkingButton>
          </>
        )
      }
    >
      {summary ? (
        <FoundryImportResult summary={summary} />
      ) : (
        <div className="gx-foundry-import">
          <p className="gx-foundry-import__help">
            {t("components.foundryWhatComes")} {t("components.foundryUploadHelp")}
          </p>

          <Field label={t("components.foundryFilesLabel")} group>
            {() => (
              <div className="gx-foundry-import__files">
                {/* Driven from the visible button, so it is off-screen and out of
                    the tab order rather than a second, unlabelled control. */}
                <input
                  ref={inputRef}
                  type="file"
                  multiple
                  accept={ACCEPT}
                  className="gx-visually-hidden"
                  tabIndex={-1}
                  aria-hidden="true"
                  onChange={onFilesChosen}
                />
                <Button
                  type="button"
                  variant="secondary"
                  iconStart={<FolderOpen />}
                  disabled={busy}
                  onClick={() => inputRef.current?.click()}
                >
                  {files.length === 0
                    ? t("components.foundryChooseFiles")
                    : t("components.foundryChooseOtherFiles")}
                </Button>
                {files.length === 0 ? (
                  <span className="gx-field__hint">{t("components.foundryNoFiles")}</span>
                ) : (
                  <>
                    <ul className="gx-foundry-import__file-list" aria-label={t("components.foundryChosenFiles")}>
                      {files.slice(0, SHOWN_FILES).map((file, i) => (
                        // Two picked files can share a name (different folders).
                        <li key={`${i}:${file.name}`}>{file.name}</li>
                      ))}
                      {files.length > SHOWN_FILES && (
                        <li className="gx-foundry-import__file-more">
                          {t("components.foundryMoreFiles", { n: files.length - SHOWN_FILES })}
                        </li>
                      )}
                    </ul>
                    <span className="gx-field__hint">
                      {files.length === 1
                        ? t("components.foundryFilesTotalOne", { size: formatSize(t, lang, totalBytes) })
                        : t("components.foundryFilesTotalMany", {
                            n: files.length,
                            size: formatSize(t, lang, totalBytes),
                          })}
                    </span>
                  </>
                )}
              </div>
            )}
          </Field>

          {tooManyFiles && (
            <Alert tone="danger">{t("components.foundryTooManyFiles", { max: FOUNDRY_MAX_FILES })}</Alert>
          )}

          {/* {max} is the server's cap, the number a GM can check a zip against;
              the sentence says why a pick just under it is refused too. */}
          {overLimit && (
            <Alert tone="danger">
              {t("components.foundryOverLimit", {
                size: formatSize(t, lang, totalBytes),
                max: formatSize(t, lang, FOUNDRY_MAX_UPLOAD_BYTES),
              })}
            </Alert>
          )}

          {/* Not a <Field group>: the SegmentedControl is already a group named
              "Visibility", and a second group of the same name around it would be
              announced twice. The visible label is that same name, so it is
              hidden from a screen reader; the hint follows the choice. */}
          <div className="gx-field">
            <span className="gx-field__label" aria-hidden="true">
              {t("components.foundryVisibilityLabel")}
            </span>
            <SegmentedControl
              label={t("components.foundryVisibilityLabel")}
              value={visibility}
              onChange={setVisibility}
              block
              className="gx-foundry-import__visibility"
              options={[
                { value: "foundry", label: t("components.foundryVisibilityFoundry"), disabled: busy },
                { value: "open", label: t("components.foundryVisibilityOpen"), disabled: busy },
              ]}
            />
            <span className="gx-field__hint" role="status">
              {visibility === "foundry"
                ? t("components.foundryVisibilityFoundryHint")
                : t("components.foundryVisibilityOpenHint")}
            </span>
          </div>

          <p className="gx-foundry-import__rights">{t("components.foundryRights")}</p>

          {failure && (
            <div ref={failureRef}>
              <Alert tone={failure.tone} title={failure.title}>
                {failure.message}
              </Alert>
            </div>
          )}
        </div>
      )}
    </Dialog>
  );
}

// The result view's body: what came in, and what the converter wants the GM
// to know. The switch itself is the dialog's footer.
function FoundryImportResult({ summary }: { summary: FoundryImportSummary }) {
  const { t, lang } = useI18n();

  const counts: { label: string; value: number }[] = [
    { label: t("components.foundryCountEntries"), value: summary.nodes },
    { label: t("components.foundryCountConnections"), value: summary.edges },
    { label: t("components.foundryCountMaps"), value: summary.maps },
    { label: t("components.foundryCountPins"), value: summary.pins },
  ];

  // Every sentence states a count, so a notice without a positive one has
  // nothing to say (the converter only emits notices that count something).
  const notices = summary.notices.flatMap((notice) => {
    const key = NOTICE_COPY[notice.code];
    if (!key || !notice.count || notice.count <= 0) return [];
    return [{ code: notice.code, text: t(key, { count: notice.count.toLocaleString(lang) }) }];
  });

  return (
    <div className="gx-foundry-import">
      <ul className="gx-foundry-import__counts" aria-label={t("components.foundryCountsLabel")}>
        {counts.map((count) => (
          <li key={count.label} className="gx-foundry-import__count">
            <span className="gx-foundry-import__count-value">{count.value.toLocaleString(lang)}</span>
            <span className="gx-foundry-import__count-label">{count.label}</span>
          </li>
        ))}
      </ul>

      {notices.length > 0 && (
        <section className="gx-foundry-import__notices">
          <h3 className="gx-foundry-import__notices-title">{t("components.foundryNoticesTitle")}</h3>
          <ul className="gx-foundry-import__notice-list" aria-label={t("components.foundryNoticesTitle")}>
            {notices.map((notice) => (
              <li key={notice.code}>{notice.text}</li>
            ))}
          </ul>
        </section>
      )}
    </div>
  );
}

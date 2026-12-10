import { useId, useState, type CSSProperties, type FormEvent } from "react";
import { useMutation } from "@connectrpc/connect-query";
import { Code, ConnectError } from "@connectrpc/connect";
import { useQueryClient } from "@tanstack/react-query";

import { CampaignService } from "@gen/glyphoxa/management/v1/management_pb";
import type { Agent, Scene } from "@gen/glyphoxa/management/v1/management_pb";
import { Alert } from "@/components/ui/Alert";
import { Button } from "@/components/ui/Button";
import { Dialog, DialogClose } from "@/components/ui/Dialog";
import { Input } from "@/components/ui/Input";
import { Textarea } from "@/components/ui/Textarea";
import { useI18n } from "@/i18n";
import { apiErrorMessage } from "@/lib/connectError";
import { invalidateMethodQueries } from "@/lib/queryClient";

import "./scenes.css";

// The New / Edit Scene dialog (ADR-0072): a name, a short note for the NPCs
// in it, and the checklist of the Campaign's Character NPCs that are present.
// A Scene with nobody in it is allowed — an empty room, where nobody answers.
//
// The server's caps (management.proto): name ≤ 80, note ≤ 600, ≤ 50 NPCs.
// A duplicate name (case-insensitive) is CodeAlreadyExists, a blank one
// CodeInvalidArgument; both land on the name field.

/** The server's caps on a Scene, in characters (code points). */
export const SCENE_NAME_MAX = 80;
export const SCENE_NOTE_MAX = 600;
export const SCENE_NPCS_MAX = 50;

function speakerVar(slot: number): string {
  return `var(--speaker-${(slot % 6) + 1})`;
}

const length = (s: string) => [...s].length;

export function SceneDialog({
  open,
  scene,
  npcs,
  onOpenChange,
  onSaved,
}: {
  open: boolean;
  /** The Scene being edited; null for a new one. */
  scene: Scene | null;
  /** The Campaign's Character NPCs (never the Butler), in roster order. */
  npcs: Agent[];
  onOpenChange: (open: boolean) => void;
  onSaved: (scene: Scene) => void;
}) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const formId = useId();
  const nameId = useId();
  const baseId = useId();
  const focusName = () => document.getElementById(nameId)?.focus();

  const [name, setName] = useState("");
  const [note, setNote] = useState("");
  const [agentIds, setAgentIds] = useState<string[]>([]);
  const [attempted, setAttempted] = useState(false);
  const [nameError, setNameError] = useState<string | null>(null);
  const [formError, setFormError] = useState<string | null>(null);

  const createScene = useMutation(CampaignService.method.createScene);
  const updateScene = useMutation(CampaignService.method.updateScene);
  const pending = createScene.isPending || updateScene.isPending;

  // Every opening starts from the Scene as stored (or blank). Adjusted during
  // render so the dialog never paints the last Scene's answers.
  const [seeded, setSeeded] = useState<{ open: boolean; id: string | null }>({ open: false, id: null });
  const id = scene?.id ?? null;
  if (open !== seeded.open || (open && id !== seeded.id)) {
    setSeeded({ open, id });
    if (open) {
      setName(scene?.name ?? "");
      setNote(scene?.note ?? "");
      setAgentIds(scene ? [...scene.agentIds] : []);
      setAttempted(false);
      setNameError(null);
      setFormError(null);
    }
  }

  const nameMissing = name.trim() === "";
  const noteLength = length(note);
  const noteTooLong = noteLength > SCENE_NOTE_MAX;
  const tooMany = agentIds.length > SCENE_NPCS_MAX;

  const toggle = (agentId: string, on: boolean) =>
    setAgentIds((prev) => (on ? [...prev.filter((x) => x !== agentId), agentId] : prev.filter((x) => x !== agentId)));

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (pending) return;
    setAttempted(true);
    setNameError(null);
    setFormError(null);
    if (nameMissing) {
      focusName();
      return;
    }
    if (noteTooLong || tooMany) return;
    // In roster order, whatever order the boxes were ticked in.
    const ordered = npcs.map((a) => a.id).filter((x) => agentIds.includes(x));
    const req = { name: name.trim(), note: note.trim(), agentIds: ordered };
    try {
      const res = scene ? await updateScene.mutateAsync({ id: scene.id, ...req }) : await createScene.mutateAsync(req);
      void invalidateMethodQueries(queryClient, CampaignService.method.listScenes);
      if (res.scene) onSaved(res.scene);
    } catch (err) {
      const code = ConnectError.from(err).code;
      if (code === Code.AlreadyExists) {
        setNameError(t("scenes.errNameTaken", { name: req.name }));
        focusName();
      } else if (code === Code.InvalidArgument && /\bname\b/i.test(ConnectError.from(err).rawMessage)) {
        // A name the server reads as blank (whitespace of its own reckoning).
        setNameError(t("scenes.errNameRequired"));
        focusName();
      } else if (code === Code.InvalidArgument) {
        // An NPC that was deleted meanwhile: read the cast again.
        void invalidateMethodQueries(queryClient, CampaignService.method.getCampaignRoster);
        setFormError(t("scenes.errInvalid", { message: apiErrorMessage(err, t) }));
      } else {
        setFormError(apiErrorMessage(err, t));
      }
    }
  };

  const nameShownError = nameError ?? (attempted && nameMissing ? t("scenes.errNameRequired") : null);

  const count = (
    <span className="gx-scenes__count" data-over={noteTooLong || undefined}>
      {t("scenes.noteCount", { n: noteLength, max: SCENE_NOTE_MAX })}
    </span>
  );

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next && pending) return;
        onOpenChange(next);
      }}
      title={scene ? t("scenes.editTitle") : t("scenes.newTitle")}
      description={t("scenes.dialogDesc")}
      closeOnOutsideClick={false}
      className="gx-scenes-dialog"
      footer={
        <>
          <DialogClose>
            <Button type="button" variant="ghost" disabled={pending}>
              {t("common.cancel")}
            </Button>
          </DialogClose>
          <Button type="submit" form={formId} loading={pending}>
            {scene ? t("scenes.save") : t("scenes.create")}
          </Button>
        </>
      }
    >
      <form id={formId} className="gx-scenes-dialog__form" onSubmit={(e) => void submit(e)} noValidate>
        <Input
          id={nameId}
          label={t("scenes.nameLabel")}
          value={name}
          maxLength={SCENE_NAME_MAX}
          onChange={(e) => {
            setName(e.target.value);
            setNameError(null);
          }}
          placeholder={t("scenes.namePlaceholder")}
          error={nameShownError}
          aria-required="true"
          autoComplete="off"
          autoFocus
        />
        <Textarea
          label={t("scenes.noteLabel")}
          value={note}
          onChange={(e) => setNote(e.target.value)}
          placeholder={t("scenes.notePlaceholder")}
          autoGrow
          rows={3}
          maxRows={10}
          hint={
            <span className="gx-scenes__hint-row">
              <span>{t("scenes.noteHint")}</span>
              {count}
            </span>
          }
          error={
            noteTooLong ? (
              <span className="gx-scenes__hint-row">
                <span>{t("scenes.noteTooLong", { max: SCENE_NOTE_MAX })}</span>
                {count}
              </span>
            ) : null
          }
        />
        <fieldset className="gx-scenes-dialog__npcs" aria-describedby={`${baseId}-npcs-hint`}>
          <legend className="gx-field__label">{t("scenes.npcsLabel")}</legend>
          <span id={`${baseId}-npcs-hint`} className={"gx-field__hint" + (tooMany ? " gx-field__hint--error" : "")}>
            {tooMany ? t("scenes.tooManyNpcs", { max: SCENE_NPCS_MAX }) : t("scenes.npcsHint")}
          </span>
          {npcs.map((a) => {
            const boxId = `${baseId}-${a.id}`;
            return (
              <div key={a.id} className="gx-scenes-dialog__npc">
                <input
                  id={boxId}
                  type="checkbox"
                  checked={agentIds.includes(a.id)}
                  onChange={(e) => toggle(a.id, e.target.checked)}
                />
                <label htmlFor={boxId} className="gx-scenes-dialog__npc-label">
                  <span
                    className="gx-roster__dot"
                    style={{ background: speakerVar(a.speakerColor) } as CSSProperties}
                    aria-hidden
                  />
                  {a.name}
                </label>
              </div>
            );
          })}
        </fieldset>
        {formError && (
          <Alert tone="danger" title={t("scenes.saveErrorTitle")}>
            {formError}
          </Alert>
        )}
      </form>
    </Dialog>
  );
}

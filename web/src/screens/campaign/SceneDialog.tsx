import { useId, useMemo, useState, type CSSProperties, type FormEvent } from "react";
import { useMutation, useQuery } from "@connectrpc/connect-query";
import { Code, ConnectError } from "@connectrpc/connect";
import { useQueryClient } from "@tanstack/react-query";
import { X } from "lucide-react";

import { CampaignService, NodeType } from "@gen/glyphoxa/management/v1/management_pb";
import type { Agent, Scene } from "@gen/glyphoxa/management/v1/management_pb";
import { useCampaignId } from "@/app/CampaignScope";
import { Alert } from "@/components/ui/Alert";
import { Button } from "@/components/ui/Button";
import { Combobox } from "@/components/ui/Combobox";
import { Dialog, DialogClose } from "@/components/ui/Dialog";
import { ErrorState } from "@/components/ui/ErrorState";
import { Input } from "@/components/ui/Input";
import { Textarea } from "@/components/ui/Textarea";
import { useI18n } from "@/i18n";
import { apiErrorMessage, errorMessage, errorReason } from "@/lib/connectError";
import { invalidateMethodQueries } from "@/lib/queryClient";
import { sceneBackdropURL } from "@/lib/sceneBackdrop";
import { mapImageURL } from "./mapImage";
import { portraitURL } from "./NodePortrait";

import "./scenes.css";

// The New / Edit Scene dialog (ADR-0072): a name, a short note for the NPCs
// in it, and the checklist of the Campaign's Character NPCs that are present.
// A Scene with nobody in it is allowed — an empty room, where nobody answers.
//
// The server's caps (management.proto): name ≤ 80, note ≤ 600, ≤ 50 NPCs.
// A refused save names its reason (Glyphoxa-Error-Reason): a name that is
// blank, taken (case-insensitive) or the reserved word "none" lands on the
// name field, an NPC that is no longer in the cast in the alert.
//
// The line-up is saved as the roster's ids that are ticked, so an id the
// roster cannot vouch for is dropped. That is right for an NPC deleted since,
// and wrong for a roster that is simply not there: saving then would empty
// the Scene. So nothing is saved until the roster has loaded.

/** Where the read of the Campaign's roster stands. */
export type RosterState = "loading" | "error" | "ready";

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
  rosterState = "ready",
  rosterError,
  onRetryRoster,
  rosterRetrying = false,
  onOpenChange,
  onSaved,
}: {
  open: boolean;
  /** The Scene being edited; null for a new one. */
  scene: Scene | null;
  /** The Campaign's Character NPCs (never the Butler), in roster order. */
  npcs: Agent[];
  /** Whether `npcs` is the roster as read. Anything else holds the save. */
  rosterState?: RosterState;
  /** Why the roster could not be read, while `rosterState` is "error". */
  rosterError?: unknown;
  onRetryRoster?: () => void;
  rosterRetrying?: boolean;
  onOpenChange: (open: boolean) => void;
  onSaved: (scene: Scene) => void;
}) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const campaignId = useCampaignId();
  const formId = useId();
  const nameId = useId();
  const baseId = useId();
  const focusName = () => document.getElementById(nameId)?.focus();

  const [name, setName] = useState("");
  const [note, setNote] = useState("");
  const [agentIds, setAgentIds] = useState<string[]>([]);
  const [backdropMapId, setBackdropMapId] = useState("");
  const [backdropNodeId, setBackdropNodeId] = useState("");
  const [previewFailedSrc, setPreviewFailedSrc] = useState<string | null>(null);
  const [attempted, setAttempted] = useState(false);
  const [nameError, setNameError] = useState<string | null>(null);
  const [formError, setFormError] = useState<string | null>(null);

  // Lazy-load campaign maps and wiki nodes only while the dialog is open.
  const mapsQ = useQuery(CampaignService.method.listMaps, {}, { enabled: open, retry: false });
  const nodesQ = useQuery(CampaignService.method.listNodes, {}, { enabled: open, retry: false });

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
      setBackdropMapId(scene?.backdropMapId ?? "");
      setBackdropNodeId(scene?.backdropNodeId ?? "");
      setPreviewFailedSrc(null);
      setAttempted(false);
      setNameError(null);
      setFormError(null);
    }
  }

  const mapsWithImage = useMemo(
    () => (mapsQ.data?.maps ?? []).filter((m) => m.hasImage),
    [mapsQ.data],
  );
  const nodesWithPortrait = useMemo(() => {
    const list = (nodesQ.data?.nodes ?? []).filter((n) => n.hasPortrait);
    // Prefer Location nodes first, then all other nodes alphabetically.
    return [...list].sort((a, b) => {
      const aLoc = a.nodeType === NodeType.LOCATION ? 0 : 1;
      const bLoc = b.nodeType === NodeType.LOCATION ? 0 : 1;
      if (aLoc !== bLoc) return aLoc - bLoc;
      return a.name.localeCompare(b.name);
    });
  }, [nodesQ.data]);

  const backdropValue = backdropMapId
    ? `map:${backdropMapId}`
    : backdropNodeId
      ? `node:${backdropNodeId}`
      : "";

  const backdropOptions = useMemo(() => {
    const opts: { value: string; label: string }[] = [{ value: "", label: t("scenes.backdropNone") }];
    for (const m of mapsWithImage) {
      opts.push({ value: `map:${m.id}`, label: `${m.name} (${t("scenes.backdropSourceMap")})` });
    }
    for (const n of nodesWithPortrait) {
      const kindLabel =
        n.nodeType === NodeType.LOCATION ? t("scenes.backdropSourceLocation") : t("scenes.backdropSourceWiki");
      opts.push({ value: `node:${n.id}`, label: `${n.name} (${kindLabel})` });
    }
    // Preserve an existing linked backdrop while lists load (showing a loading
    // label rather than flashing "unavailable") or if its image was removed.
    if (backdropValue !== "" && !opts.some((o) => o.value === backdropValue)) {
      const stillLoading =
        (backdropMapId !== "" && mapsQ.isPending) || (backdropNodeId !== "" && nodesQ.isPending);
      opts.push({
        value: backdropValue,
        label: stillLoading ? t("scenes.backdropLoading") : t("scenes.backdropUnavailable"),
      });
    }
    return opts;
  }, [mapsWithImage, nodesWithPortrait, backdropValue, backdropMapId, backdropNodeId, mapsQ.isPending, nodesQ.isPending, t]);

  const selectedMap = backdropMapId ? mapsWithImage.find((m) => m.id === backdropMapId) : undefined;
  const selectedNode = backdropNodeId ? nodesWithPortrait.find((n) => n.id === backdropNodeId) : undefined;

  const previewUrl = useMemo(() => {
    if (selectedMap) return mapImageURL(selectedMap, campaignId);
    if (selectedNode) return portraitURL(selectedNode);
    // While maps/nodes are loading for an existing scene that already has a backdrop,
    // use the scene backdrop route directly so the preview paints immediately.
    if (
      scene?.hasBackdrop &&
      backdropMapId === scene.backdropMapId &&
      backdropNodeId === scene.backdropNodeId
    ) {
      return sceneBackdropURL(scene.id, { rev: scene.backdropRev, campaignId });
    }
    return null;
  }, [selectedMap, selectedNode, scene, backdropMapId, backdropNodeId, campaignId]);

  const previewName = selectedMap?.name ?? selectedNode?.name ?? (name.trim() || scene?.name || "");
  const backdropListsLoading = (mapsQ.isPending || nodesQ.isPending) && mapsWithImage.length === 0 && nodesWithPortrait.length === 0;
  const noBackdropCandidates =
    !mapsQ.isPending && !nodesQ.isPending && mapsWithImage.length === 0 && nodesWithPortrait.length === 0;

  const pickBackdrop = (val: string) => {
    setPreviewFailedSrc(null);
    if (val.startsWith("map:")) {
      setBackdropMapId(val.slice(4));
      setBackdropNodeId("");
    } else if (val.startsWith("node:")) {
      setBackdropMapId("");
      setBackdropNodeId(val.slice(5));
    } else {
      setBackdropMapId("");
      setBackdropNodeId("");
    }
  };

  const nameMissing = name.trim() === "";
  const noteLength = length(note);
  const noteTooLong = noteLength > SCENE_NOTE_MAX;
  const tooMany = agentIds.length > SCENE_NPCS_MAX;
  const rosterReady = rosterState === "ready";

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
    // Without the roster the line below would save an empty line-up.
    if (!rosterReady) return;
    // In roster order, whatever order the boxes were ticked in.
    const ordered = npcs.map((a) => a.id).filter((x) => agentIds.includes(x));
    const req = {
      name: name.trim(),
      note: note.trim(),
      agentIds: ordered,
      backdropMapId,
      backdropNodeId,
    };
    try {
      const res = scene ? await updateScene.mutateAsync({ id: scene.id, ...req }) : await createScene.mutateAsync(req);
      void invalidateMethodQueries(queryClient, CampaignService.method.listScenes);
      if (res.scene) onSaved(res.scene);
    } catch (err) {
      const refusal = sceneSaveRefusal(err);
      if (refusal === "nameTaken") {
        setNameError(t("scenes.errNameTaken", { name: req.name }));
        focusName();
      } else if (refusal === "nameBlank") {
        // A name the server reads as blank (whitespace of its own reckoning).
        setNameError(t("scenes.errNameRequired"));
        focusName();
      } else if (refusal === "nameReserved") {
        setNameError(t("scenes.errNameReserved"));
        focusName();
      } else if (refusal === "agentInvalid") {
        // An NPC that was deleted meanwhile: read the cast again.
        void invalidateMethodQueries(queryClient, CampaignService.method.getCampaignRoster);
        setFormError(t("scenes.errInvalid", { message: apiErrorMessage(err, t) }));
      } else if (refusal === "backdropInvalid") {
        void invalidateMethodQueries(queryClient, CampaignService.method.listMaps, CampaignService.method.listNodes);
        setFormError(t("scenes.errBackdropInvalid"));
      } else if (refusal === "gone") {
        // The Scene was deleted meanwhile: the list that offered it is stale.
        void invalidateMethodQueries(queryClient, CampaignService.method.listScenes);
        setFormError(t("scenes.errSceneGone"));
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
          <Button type="submit" form={formId} loading={pending} disabled={!rosterReady}>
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
        <div className="gx-scenes-dialog__backdrop">
          <div className="gx-scenes-dialog__backdrop-row">
            <Combobox
              label={t("scenes.backdropLabel")}
              options={backdropOptions}
              value={backdropValue}
              onValueChange={pickBackdrop}
              placeholder={backdropListsLoading ? t("scenes.backdropLoading") : t("scenes.backdropPlaceholder")}
              searchPlaceholder={t("scenes.backdropSearchPlaceholder")}
              disabled={pending}
            />
            {backdropValue !== "" && (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                iconStart={<X size={14} />}
                onClick={() => pickBackdrop("")}
                disabled={pending}
                className="gx-scenes-dialog__backdrop-clear"
              >
                {t("scenes.backdropClear")}
              </Button>
            )}
          </div>
          <span className="gx-field__hint">
            {noBackdropCandidates ? t("scenes.backdropNoneAvailable") : t("scenes.backdropHint")}
          </span>
          {previewUrl && previewFailedSrc !== previewUrl && (
            <div className="gx-scenes-dialog__preview" data-testid="scene-backdrop-preview">
              <img
                src={previewUrl}
                alt={t("scenes.backdropPreviewAlt", { name: previewName })}
                decoding="async"
                onError={() => setPreviewFailedSrc(previewUrl)}
              />
            </div>
          )}
        </div>
        <fieldset className="gx-scenes-dialog__npcs" aria-describedby={`${baseId}-npcs-hint`}>
          <legend className="gx-field__label">{t("scenes.npcsLabel")}</legend>
          <span id={`${baseId}-npcs-hint`} className={"gx-field__hint" + (tooMany ? " gx-field__hint--error" : "")}>
            {tooMany ? t("scenes.tooManyNpcs", { max: SCENE_NPCS_MAX }) : t("scenes.npcsHint")}
          </span>
          {rosterState === "loading" && (
            <p className="gx-scenes__empty" role="status">
              {t("scenes.rosterLoading")}
            </p>
          )}
          {rosterState === "error" && (
            <ErrorState
              size="inline"
              title={t("scenes.rosterErrorTitle")}
              description={t("scenes.rosterErrorDesc")}
              message={rosterError === undefined ? undefined : errorMessage(rosterError)}
              onRetry={onRetryRoster}
              retrying={rosterRetrying}
            />
          )}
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

type SaveRefusal = "nameTaken" | "nameBlank" | "nameReserved" | "agentInvalid" | "backdropInvalid" | "gone" | null;

const SAVE_REASONS: Record<string, SaveRefusal> = {
  scene_name_taken: "nameTaken",
  scene_name_blank: "nameBlank",
  scene_name_reserved: "nameReserved",
  scene_agent_invalid: "agentInvalid",
  scene_backdrop_invalid: "backdropInvalid",
  scene_not_found: "gone",
};

// sceneSaveRefusal reads why CreateScene / UpdateScene refused. The reason
// header decides whenever there is one. Only an answer without a reason is
// read by its code, and for the blank name by its words.
function sceneSaveRefusal(err: unknown): SaveRefusal {
  const reason = errorReason(err);
  if (reason !== "") return SAVE_REASONS[reason] ?? null;
  const ce = ConnectError.from(err);
  if (ce.code === Code.AlreadyExists) return "nameTaken";
  if (ce.code === Code.NotFound) return "gone";
  if (ce.code !== Code.InvalidArgument) return null;
  return /\bname\b/i.test(ce.rawMessage) ? "nameBlank" : "agentInvalid";
}

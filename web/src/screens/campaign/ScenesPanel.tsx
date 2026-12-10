import { useMemo, useState, type CSSProperties } from "react";
import { useMutation, useQuery } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { Drama, Pencil, Plus, Trash2, Users } from "lucide-react";

import { CampaignService } from "@gen/glyphoxa/management/v1/management_pb";
import type { Agent, Scene } from "@gen/glyphoxa/management/v1/management_pb";
import { Button } from "@/components/ui/Button";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog";
import { EmptyState } from "@/components/ui/EmptyState";
import { ErrorState } from "@/components/ui/ErrorState";
import { IconButton } from "@/components/ui/IconButton";
import { Skeleton } from "@/components/ui/Skeleton";
import { useI18n, type TFunc } from "@/i18n";
import { apiErrorMessage, errorMessage } from "@/lib/connectError";
import { invalidateMethodQueries } from "@/lib/queryClient";
import { rosterRetry, useCampaignScreen } from "./campaignContext";
import { SceneDialog } from "./SceneDialog";

import "./scenes.css";

// The Scenes view of the Campaign screen (ADR-0072): the places and situations
// the GM prepares ahead of play — "the shop", "the pub" — each with a short
// note and its line-up, the Character NPCs present in it. During a live Voice
// Session the GM switches between them (here, on the Session screen, or with
// `/scene`); with a Scene active exactly its NPCs answer and every other
// Character NPC is off scene. The Butler is never part of a Scene.

function speakerVar(slot: number): string {
  return `var(--speaker-${(slot % 6) + 1})`;
}

/** What the dialog is open for: a new Scene, or an existing one. */
type Editing = { scene: Scene | null } | null;

export function ScenesPanel() {
  const { t } = useI18n();
  const { openView } = useCampaignScreen();
  const rosterQuery = useQuery(CampaignService.method.getCampaignRoster, {}, { retry: rosterRetry });
  const scenesQuery = useQuery(CampaignService.method.listScenes, {});
  const [editing, setEditing] = useState<Editing>(null);
  // The Scene a delete is asking about — confirmed in a dialog, like every
  // other destructive act.
  const [deleteTarget, setDeleteTarget] = useState<Scene | null>(null);
  const queryClient = useQueryClient();
  // A rejected delete otherwise reads as nothing happening (ADR-0017: a toast).
  const deleteScene = useMutation(CampaignService.method.deleteScene, {
    onSuccess: () => void invalidateMethodQueries(queryClient, CampaignService.method.listScenes),
    onError: (err) => toast.error(t("scenes.deleteError", { message: apiErrorMessage(err, t) })),
  });

  // The Character NPCs, in roster order: the Butler is never part of a Scene.
  const npcs = useMemo(() => (rosterQuery.data?.roster ?? []).filter((a) => a.role !== "butler"), [rosterQuery.data]);
  const npcsById = useMemo(() => new Map(npcs.map((a) => [a.id, a])), [npcs]);

  const scenes = scenesQuery.data?.scenes ?? [];
  const rosterLoaded = rosterQuery.data !== undefined;
  const newScene = () => setEditing({ scene: null });

  let body;
  if (!scenesQuery.data) {
    body = scenesQuery.isPending ? (
      <Skeleton lines={3} label={t("scenes.loading")} />
    ) : (
      <ErrorState
        size="inline"
        title={t("scenes.loadErrorTitle")}
        message={errorMessage(scenesQuery.error)}
        onRetry={() => void scenesQuery.refetch()}
        retrying={scenesQuery.isFetching}
      />
    );
  } else if (scenes.length === 0 && rosterLoaded && npcs.length === 0) {
    body = (
      <EmptyState
        icon={<Users size={22} />}
        title={t("scenes.noNpcsTitle")}
        description={t("scenes.noNpcsDesc")}
        action={
          <Button variant="secondary" onClick={() => openView("cast")}>
            {t("scenes.goToCast")}
          </Button>
        }
      />
    );
  } else if (scenes.length === 0) {
    body = (
      <EmptyState
        icon={<Drama size={22} />}
        title={t("scenes.emptyTitle")}
        description={t("scenes.emptyDesc")}
        action={
          <Button iconStart={<Plus size={15} />} onClick={newScene}>
            {t("scenes.newScene")}
          </Button>
        }
      />
    );
  } else {
    body = (
      <>
        <div className="gx-scenes__toolbar">
          <Button variant="secondary" size="sm" iconStart={<Plus size={13} />} onClick={newScene}>
            {t("scenes.newScene")}
          </Button>
        </div>
        <ul className="gx-scenes__list" role="list">
          {scenes.map((s) => (
            <li key={s.id}>
              <SceneCard
                scene={s}
                npcsById={npcsById}
                rosterLoaded={rosterLoaded}
                t={t}
                onEdit={() => setEditing({ scene: s })}
                onDelete={() => setDeleteTarget(s)}
              />
            </li>
          ))}
        </ul>
      </>
    );
  }

  return (
    <section className="gx-scenes" aria-label={t("scenes.tab")}>
      {body}
      <SceneDialog
        open={editing !== null}
        scene={editing?.scene ?? null}
        npcs={npcs}
        onOpenChange={(open) => {
          if (!open) setEditing(null);
        }}
        onSaved={() => setEditing(null)}
      />
      {deleteTarget && (
        <ConfirmDialog
          open
          onOpenChange={(open) => {
            if (!open) setDeleteTarget(null);
          }}
          title={t("scenes.deleteTitle", { name: deleteTarget.name })}
          description={t("scenes.deleteDesc")}
          confirmLabel={t("scenes.deleteConfirm")}
          onConfirm={() => {
            deleteScene.mutate({ id: deleteTarget.id });
            setDeleteTarget(null);
          }}
        />
      )}
    </section>
  );
}

function SceneCard({
  scene,
  npcsById,
  rosterLoaded,
  t,
  onEdit,
  onDelete,
}: {
  scene: Scene;
  npcsById: Map<string, Agent>;
  rosterLoaded: boolean;
  t: TFunc;
  onEdit: () => void;
  onDelete: () => void;
}) {
  return (
    <article className="gx-card gx-scenes__card" data-scene-id={scene.id}>
      <div className="gx-scenes__head">
        <h3 className="gx-scenes__name">{scene.name}</h3>
        <span className="gx-scenes__actions">
          <IconButton label={t("scenes.editAria", { name: scene.name })} size="sm" onClick={onEdit}>
            <Pencil size={14} />
          </IconButton>
          <IconButton label={t("scenes.deleteAria", { name: scene.name })} size="sm" onClick={onDelete}>
            <Trash2 size={14} />
          </IconButton>
        </span>
      </div>
      {scene.note && <p className="gx-scenes__note">{scene.note}</p>}
      {scene.agentIds.length === 0 ? (
        <p className="gx-scenes__empty">{t("scenes.emptyRoom")}</p>
      ) : (
        <ul className="gx-scenes__npcs" role="list" aria-label={t("scenes.npcsInAria", { name: scene.name })}>
          {scene.agentIds.map((id) => {
            const a = npcsById.get(id);
            return (
              <li key={id} className="gx-scenes__npc">
                <span
                  className="gx-roster__dot"
                  style={{ background: speakerVar(a?.speakerColor ?? 0) } as CSSProperties}
                  aria-hidden
                />
                {/* While the roster loads a missing name means "not resolved yet". */}
                {a?.name ?? (rosterLoaded ? t("scenes.goneNpc") : "…")}
              </li>
            );
          })}
        </ul>
      )}
    </article>
  );
}

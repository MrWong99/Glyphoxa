import { useMemo, useState, type CSSProperties } from "react";
import { useMutation, useQuery } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { Drama, Pencil, Play, Plus, Square, Trash2, Users } from "lucide-react";

import { CampaignService } from "@gen/glyphoxa/management/v1/management_pb";
import type { Agent, Scene } from "@gen/glyphoxa/management/v1/management_pb";
import { useCampaignId } from "@/app/CampaignScope";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog";
import { EmptyState } from "@/components/ui/EmptyState";
import { ErrorState } from "@/components/ui/ErrorState";
import { IconButton } from "@/components/ui/IconButton";
import { Skeleton } from "@/components/ui/Skeleton";
import { useI18n, type TFunc } from "@/i18n";
import { apiErrorMessage, errorMessage } from "@/lib/connectError";
import { invalidateMethodQueries } from "@/lib/queryClient";
import { sceneBackdropURL } from "@/lib/sceneBackdrop";
import { useLiveSession } from "@/lib/useLiveSession";
import { isSceneGone, sceneError } from "@/screens/session/sceneError";
import { useVoiceControls } from "@/screens/session/useVoiceControls";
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

/** The live session's Scene, as a card needs it; null while no session is live here. */
type Live = { activeSceneId: string; busy: boolean; switchTo: (sceneId: string) => void } | null;

/** What the dialog is open for: a new Scene, or an existing one. */
type Editing = { scene: Scene | null } | null;

export function ScenesPanel() {
  const { t } = useI18n();
  const { openView } = useCampaignScreen();
  const campaignId = useCampaignId();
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

  // A Voice Session live in THIS campaign: its Scene is marked, and every
  // other card offers the switch — the same call as the Session screen's.
  const liveSession = useLiveSession();
  const { setScene } = useVoiceControls({
    onSceneError: (err) => {
      toast.error(sceneError(err, t));
      // A Scene deleted since the list was read: stop offering it.
      if (isSceneGone(err)) void invalidateMethodQueries(queryClient, CampaignService.method.listScenes);
    },
  });
  const live: Live = liveSession.live
    ? {
        activeSceneId: liveSession.activeScene?.id ?? "",
        busy: setScene.isPending,
        switchTo: (sceneId) => {
          if (!setScene.isPending) setScene.mutate({ sceneId });
        },
      }
    : null;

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
          <Button iconStart={<Plus size={15} />} onClick={newScene} data-guide-target="scenes.new">
            {t("scenes.newScene")}
          </Button>
        }
      />
    );
  } else {
    body = (
      <>
        <div className="gx-scenes__toolbar">
          <Button
            variant="secondary"
            size="sm"
            iconStart={<Plus size={13} />}
            onClick={newScene}
            data-guide-target="scenes.new"
          >
            {t("scenes.newScene")}
          </Button>
        </div>
        <ul className="gx-scenes__list" role="list">
          {scenes.map((s) => (
            <li key={s.id}>
              <SceneCard
                scene={s}
                campaignId={campaignId}
                npcsById={npcsById}
                rosterLoaded={rosterLoaded}
                t={t}
                live={live}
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
        // The dialog saves the roster's ids that are ticked: without the
        // roster it holds the save instead of emptying the line-up.
        rosterState={rosterLoaded ? "ready" : rosterQuery.isPending ? "loading" : "error"}
        rosterError={rosterQuery.error ?? undefined}
        onRetryRoster={() => void rosterQuery.refetch()}
        rosterRetrying={rosterQuery.isFetching}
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
  campaignId,
  npcsById,
  rosterLoaded,
  t,
  live,
  onEdit,
  onDelete,
}: {
  scene: Scene;
  campaignId?: string;
  npcsById: Map<string, Agent>;
  rosterLoaded: boolean;
  t: TFunc;
  live: Live;
  onEdit: () => void;
  onDelete: () => void;
}) {
  const active = live !== null && live.activeSceneId === scene.id;
  const [thumbFailedSrc, setThumbFailedSrc] = useState<string | null>(null);
  const backdropUrl = scene.hasBackdrop
    ? sceneBackdropURL(scene.id, { rev: scene.backdropRev, campaignId })
    : null;
  const showThumb = backdropUrl !== null && thumbFailedSrc !== backdropUrl;
  return (
    <article
      className={"gx-card gx-scenes__card" + (active ? " gx-card--live" : "")}
      data-scene-id={scene.id}
      data-active={active ? "true" : undefined}
    >
      {showThumb && (
        <div className="gx-scenes__thumb" data-testid="scene-card-backdrop">
          <img
            src={backdropUrl}
            alt=""
            decoding="async"
            loading="lazy"
            onError={() => setThumbFailedSrc(backdropUrl)}
          />
        </div>
      )}
      <div className="gx-scenes__head">
        <h3 className="gx-scenes__name">{scene.name}</h3>
        {active && (
          <Badge variant="live" size="sm" dot pulse>
            {t("scenes.activeNow")}
          </Badge>
        )}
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
      {live && (
        <div className="gx-scenes__live">
          <Button
            variant={active ? "ghost" : "secondary"}
            size="sm"
            iconStart={active ? <Square size={13} /> : <Play size={13} />}
            // aria-disabled, not disabled: the pressed button keeps focus while
            // the switch is on its way.
            aria-disabled={live.busy || undefined}
            onClick={() => live.switchTo(active ? "" : scene.id)}
          >
            {active ? t("scenes.endScene") : t("scenes.switchTo")}
          </Button>
        </div>
      )}
    </article>
  );
}

import { useMemo, type CSSProperties } from "react";
import { useQuery } from "@connectrpc/connect-query";

import { CampaignService } from "@gen/glyphoxa/management/v1/management_pb";
import type { Agent, Scene } from "@gen/glyphoxa/management/v1/management_pb";
import { useI18n } from "@/i18n";
import { rosterRetry } from "./campaignContext";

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

export function ScenesPanel() {
  const { t } = useI18n();
  const rosterQuery = useQuery(CampaignService.method.getCampaignRoster, {}, { retry: rosterRetry });
  const scenesQuery = useQuery(CampaignService.method.listScenes, {});

  const npcsById = useMemo(() => {
    const m = new Map<string, Agent>();
    for (const a of rosterQuery.data?.roster ?? []) if (a.role !== "butler") m.set(a.id, a);
    return m;
  }, [rosterQuery.data]);

  const scenes = scenesQuery.data?.scenes ?? [];

  return (
    <section className="gx-scenes">
      <ul className="gx-scenes__list" role="list">
        {scenes.map((s) => (
          <li key={s.id}>
            <SceneCard scene={s} npcsById={npcsById} t={t} />
          </li>
        ))}
      </ul>
    </section>
  );
}

function SceneCard({
  scene,
  npcsById,
  t,
}: {
  scene: Scene;
  npcsById: Map<string, Agent>;
  t: ReturnType<typeof useI18n>["t"];
}) {
  return (
    <article className="gx-card gx-scenes__card" data-scene-id={scene.id}>
      <h3 className="gx-scenes__name">{scene.name}</h3>
      {scene.note && <p className="gx-scenes__note">{scene.note}</p>}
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
              {a?.name ?? "…"}
            </li>
          );
        })}
      </ul>
    </article>
  );
}

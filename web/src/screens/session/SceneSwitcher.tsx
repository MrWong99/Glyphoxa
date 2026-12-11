import { useId } from "react";
import { useQuery } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { Check } from "lucide-react";

import { CampaignService } from "@gen/glyphoxa/management/v1/management_pb";
import { useScreenNav } from "@/app/screenNav";
import { useI18n } from "@/i18n";
import { invalidateMethodQueries } from "@/lib/queryClient";
import { isSceneGone, sceneError } from "./sceneError";
import { useVoiceControls } from "./useVoiceControls";

// The Voice panel's Scene switcher (ADR-0072): while a session is live, one
// button per prepared Scene plus "Everyone" (no Scene), the active one pressed.
// One click switches; the SetScene response patches the shared getSession
// cache (useVoiceControls), and a switch made elsewhere — another tab, `/scene`
// in Discord — arrives as the relay's `scene` frame (useSessionEvents).
//
// With no Scene prepared it is one quiet line that leads to the Scenes view,
// not an empty control. Idle, it is nothing: a Scene is a live-session switch.

export function SceneSwitcher({
  active,
  activeSceneId,
  activeSceneName = "",
}: {
  active: boolean;
  /** The Scene the live session is in; "" for none (everyone present). */
  activeSceneId: string;
  /** Its name as switched to — the snapshot, which outlives an edit or a delete. */
  activeSceneName?: string;
}) {
  const { t } = useI18n();
  const nav = useScreenNav();
  const labelId = useId();
  const scenesQuery = useQuery(CampaignService.method.listScenes, {}, { enabled: active, retry: false });
  const queryClient = useQueryClient();
  const { setScene } = useVoiceControls({
    onSceneError: (err) => {
      toast.error(sceneError(err, t));
      // A Scene deleted since the list was read: stop offering it.
      if (isSceneGone(err)) void invalidateMethodQueries(queryClient, CampaignService.method.listScenes);
    },
  });

  if (!active || !scenesQuery.data) return null;
  const scenes = scenesQuery.data.scenes;

  if (scenes.length === 0 && activeSceneId === "") {
    return (
      <p className="gx-voice-panel__hint gx-scene-switch__none">
        {t("scenes.switchNone")}{" "}
        <button type="button" className="gx-voice-row__fix" onClick={() => nav.goCampaignView("scenes")}>
          {t("scenes.prepare")}
        </button>
      </p>
    );
  }

  const busy = setScene.isPending;
  // The one being asked for shows as on its way; the rest wait for the answer.
  const asked = busy ? (setScene.variables?.sceneId ?? "") : null;
  const options = [{ id: "", name: t("scenes.everyone") }, ...scenes.map((s) => ({ id: s.id, name: s.name }))];
  // The live Scene is a snapshot taken at the switch (ADR-0072): one deleted
  // since is still the Scene the session is in, so it stays on the switcher.
  if (activeSceneId !== "" && !scenes.some((s) => s.id === activeSceneId)) {
    options.push({ id: activeSceneId, name: activeSceneName || activeSceneId });
  }

  return (
    <section className="gx-scene-switch" aria-labelledby={labelId}>
      <h3 className="gx-voice-panel__subtitle" id={labelId}>
        {t("scenes.switchTitle")}
      </h3>
      <div className="gx-scene-switch__options" role="group" aria-labelledby={labelId}>
        {options.map((o) => {
          const on = o.id === activeSceneId;
          return (
            <button
              key={o.id || "everyone"}
              type="button"
              className="gx-scene-switch__option"
              data-scene-id={o.id}
              aria-pressed={on}
              // aria-disabled, not disabled: the pressed button keeps focus
              // while the switch is on its way.
              aria-disabled={busy || undefined}
              aria-busy={asked === o.id || undefined}
              onClick={() => {
                // "Everyone" is never held back for reading pressed: on a web
                // tier split from the voice worker a reload cannot know the
                // live Scene, and this click is then the only way to end it.
                if (busy || (on && o.id !== "")) return;
                setScene.mutate({ sceneId: o.id });
              }}
            >
              {on && <Check size={12} aria-hidden />}
              {o.name}
            </button>
          );
        })}
      </div>
      <p className="gx-voice-panel__hint">{t("scenes.switchHint")}</p>
    </section>
  );
}

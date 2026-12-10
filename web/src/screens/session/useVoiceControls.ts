import { useMutation } from "@connectrpc/connect-query";

import { SessionService } from "@gen/glyphoxa/management/v1/management_pb";
import { useMuteCache } from "./muteCache";

// The live voice controls — mute one Agent, mute them all, switch a
// Stand-in, switch the Scene — as the Voice panel and the Table Actions both run them.
//
// Each mutation patches the SHARED getSession cache from its authoritative
// response (useMuteCache), so the panel, the Action bar and any other reader
// show the new set instantly, whichever surface asked.
//
// What a failure says is the caller's business: the Voice panel toasts
// (ADR-0017 — a GM muting an NPC mid-scene must know the NPC is still
// speaking, not read silence as success), while the Table Action host passes
// nothing and reports the rejected mutateAsync where the GM typed.
export type VoiceControlErrors = {
  /** A SetAgentMute or SetAllMute call failed. */
  onMuteError?: (err: Error) => void;
  /** A SetStandIn call failed; `characterId` is the Character it was for. */
  onStandInError?: (err: Error, characterId: string) => void;
  /** A SetScene call failed. */
  onSceneError?: (err: Error) => void;
};

export function useVoiceControls({ onMuteError, onStandInError, onSceneError }: VoiceControlErrors = {}) {
  const { replace, replaceStandIns, replaceScene } = useMuteCache();

  const setAgentMute = useMutation(SessionService.method.setAgentMute, {
    onSuccess: (res) => replace(res.mutedAgentIds),
    onError: (err) => onMuteError?.(err),
  });
  const setAllMute = useMutation(SessionService.method.setAllMute, {
    onSuccess: (res) => replace(res.mutedAgentIds),
    onError: (err) => onMuteError?.(err),
  });
  const setStandIn = useMutation(SessionService.method.setStandIn, {
    onSuccess: (res, vars) => replaceStandIns(res.standinCharacterIds, vars.characterId ?? ""),
    onError: (err, vars) => onStandInError?.(err, vars.characterId ?? ""),
  });

  // The live Scene switch (ADR-0072). An empty scene_id ends the Scene.
  const setScene = useMutation(SessionService.method.setScene, {
    onSuccess: (res) => replaceScene(res.activeScene, res.offSceneAgentIds),
    onError: (err) => onSceneError?.(err),
  });

  return { setAgentMute, setAllMute, setStandIn, setScene };
}

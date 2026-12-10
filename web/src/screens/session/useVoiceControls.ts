import { useMutation } from "@connectrpc/connect-query";

import { SessionService } from "@gen/glyphoxa/management/v1/management_pb";
import { useMuteCache } from "./muteCache";

// The three live voice controls — mute one Agent, mute them all, switch a
// Stand-in — as the Voice panel and the Table Actions both run them.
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
};

export function useVoiceControls({ onMuteError, onStandInError }: VoiceControlErrors = {}) {
  const { replace, replaceStandIns } = useMuteCache();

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

  return { setAgentMute, setAllMute, setStandIn };
}

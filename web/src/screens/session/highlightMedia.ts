import type { Highlight } from "@gen/glyphoxa/management/v1/management_pb";

/**
 * highlightMediaURL is a Session Highlight's byte route — its clip, its
 * generated image or its generated sound (plain guarded mounts: an <audio> or
 * <img> cannot speak Connect). It names the highlight's campaign as the
 * Campaign Scope (#692), so the server resolves the highlight there and not in
 * whatever campaign is ambient.
 */
export function highlightMediaURL(h: Pick<Highlight, "id" | "campaignId">, kind: "clip" | "image" | "sound"): string {
  const scope = h.campaignId ? `?campaign=${encodeURIComponent(h.campaignId)}` : "";
  return `/api/v1/highlights/${h.id}/${kind}${scope}`;
}

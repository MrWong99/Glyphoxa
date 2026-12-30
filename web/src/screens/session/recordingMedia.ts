import type { Recording } from "@gen/glyphoxa/management/v1/management_pb";

/**
 * recordingAudioURL builds the plain cookie-authed audio route for a Voice
 * Session Recording (`GET /api/v1/recordings/{id}/audio`). It carries the
 * recording's campaign as `?campaign=...` so Campaign Scope resolves the right
 * campaign regardless of ambient state, and appends `download=1` when an
 * explicit attachment download is requested.
 */
export function recordingAudioURL(
  r: Pick<Recording, "id" | "campaignId">,
  opts?: { download?: boolean },
): string {
  const params: string[] = [];
  if (r.campaignId) {
    params.push(`campaign=${encodeURIComponent(r.campaignId)}`);
  }
  if (opts?.download) {
    params.push("download=1");
  }
  const query = params.length > 0 ? `?${params.join("&")}` : "";
  return `/api/v1/recordings/${encodeURIComponent(r.id)}/audio${query}`;
}

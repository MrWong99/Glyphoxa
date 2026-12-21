package main

import "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"

// The memory bounds' composition (ADR-0069 S2b).

// campaignUploadProcedures are the CampaignService procedures that carry binary
// uploads (ADR-0048, ADR-0060, ADR-0076): the only ones read at the 48 MiB
// upload cap. Every other CampaignService procedure reads at
// auth.MaxCampaignRequestBytes.
var campaignUploadProcedures = []string{
	managementv1connect.CampaignServiceCreateMapProcedure,
	managementv1connect.CampaignServiceReplaceMapImageProcedure,
	managementv1connect.CampaignServiceSetNodePortraitProcedure,
	managementv1connect.CampaignServiceCreateThemeProcedure,
	managementv1connect.CampaignServiceUpdateThemeProcedure,
	managementv1connect.CampaignServiceImportThemePackageProcedure,
}

// eventsMountPattern is the live SSE relay route.
const eventsMountPattern = "GET /api/v1/sessions/{id}/events"

// sseStreamsPerActor bounds the live SSE streams one user holds open: the
// relay has no subscriber cap of its own, and a token bucket counts a stream
// only when it opens. 8 covers a GM with the console open in a few tabs.
const sseStreamsPerActor = 8

// plainMountMaxStreams is a plain mount's MaxStreamsPerActor, zero meaning
// unbounded. TestPlainMountMaxStreams pins the set.
func plainMountMaxStreams(pattern string) int {
	if pattern == eventsMountPattern {
		return sseStreamsPerActor
	}
	return 0
}

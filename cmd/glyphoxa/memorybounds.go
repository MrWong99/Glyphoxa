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

// voiceAudioProcedures are the VoiceService procedures that carry short
// dictation audio payloads (ADR-0077): they read at auth.MaxAudioRequestBytes
// (3 MiB) without touching the 48 MiB image-upload semaphore. Every other
// VoiceService procedure keeps auth.MaxRequestBytes (1 MiB).
var voiceAudioProcedures = []string{
	managementv1connect.VoiceServiceTranscribeAudioProcedure,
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
	switch pattern {
	case eventsMountPattern:
		return sseStreamsPerActor
	case browserPlanningCallWSPattern:
		return browserPlanningCallMaxStreams
	default:
		return 0
	}
}

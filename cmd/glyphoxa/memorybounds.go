package main

import "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"

// The memory bounds' composition (ADR-0069 S2b).

// campaignUploadProcedures are the CampaignService procedures that carry an
// image (ADR-0048, ADR-0060): the only ones read at the 48 MiB upload cap.
// Every other CampaignService procedure reads at auth.MaxCampaignRequestBytes.
var campaignUploadProcedures = []string{
	managementv1connect.CampaignServiceCreateMapProcedure,
	managementv1connect.CampaignServiceReplaceMapImageProcedure,
	managementv1connect.CampaignServiceSetNodePortraitProcedure,
}

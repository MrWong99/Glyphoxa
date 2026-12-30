package auth

import (
	"maps"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/limits"
)

// This file is the Rate Limit Class table (ADR-0069): which bucket of the
// actor (and guest) bucket set each Connect procedure draws from. Like the
// guest gate it fails closed. Every procedure that is not NO_SIDE_EFFECTS must
// be listed — TestLimitTable_EveryMutationIsClassified fails otherwise — and
// one that slips through anyway is limited as paid, the tightest class.

// ProcedureLimit is one row of the table. Quota and Count are the Plan Limit
// half (S3): which per-Tenant maximums a call counts against, and by how much.
//
// CheckOnly marks a call that must find headroom but writes no counted row
// itself: it is checked without the Tenant's in-process lock, which a handler
// doing network I/O would otherwise hold against the Tenant's other writes.
type ProcedureLimit struct {
	Class     limits.Class
	Quota     []limits.Resource
	Count     func(proto.Message) limits.Usage
	CheckOnly bool
}

// procedureLimits classifies every state-changing procedure, plus the reads
// that are not plain reads (search). Anything else is a read.
// ApproveKnowledgeProposal lists no quota: its request names only the
// proposal, so the handler counts what the proposal's kind writes
// (rpc.CampaignServer.SetQuota).
var procedureLimits = map[string]ProcedureLimit{
	// ── paid: every call can spend provider money ──────────────────────────
	managementv1connect.CampaignServiceGeneratePersonaProcedure:      {Class: limits.ClassPaid},
	managementv1connect.CampaignServiceGenerateKnowledgeProcedure:    {Class: limits.ClassPaid},
	managementv1connect.CampaignServiceSuggestMapPinsProcedure:       {Class: limits.ClassPaid},
	managementv1connect.CampaignServiceGenerateMapImageProcedure:     {Class: limits.ClassPaid, Quota: []limits.Resource{limits.MaxBlobBytes}},
	managementv1connect.CampaignServiceGenerateNodePortraitProcedure: {Class: limits.ClassPaid, Quota: []limits.Resource{limits.MaxBlobBytes}},
	managementv1connect.CampaignServiceGenerateThemeProcedure:        {Class: limits.ClassPaid},
	managementv1connect.VoiceServicePreviewVoiceProcedure:            {Class: limits.ClassPaid},
	managementv1connect.VoiceServiceTranscribeAudioProcedure:         {Class: limits.ClassPaid},
	managementv1connect.VoiceServiceReadAloudProcedure:               {Class: limits.ClassPaid},
	managementv1connect.SessionServiceGenerateRecapProcedure:         {Class: limits.ClassPaid},
	managementv1connect.SessionServiceSetHighlightSoundProcedure:     {Class: limits.ClassPaid},
	managementv1connect.SessionServiceRetryHighlightImageProcedure:   {Class: limits.ClassPaid},
	managementv1connect.SessionServicePromoteHighlightProcedure:      {Class: limits.ClassPaid},
	managementv1connect.ChatServiceAppAssistantExchangeProcedure:     {Class: limits.ClassPaid},
	managementv1connect.ChatServicePlanningExchangeProcedure:         {Class: limits.ClassPaid, Quota: []limits.Resource{limits.MaxTextBytes}},
	// A Planning Call (ADR-0074) spends from the moment it starts, and every
	// exchange in it appends to the thread without passing this table again:
	// the start is where a Tenant over its text quota is refused. The start
	// writes no counted row itself and asks Discord about the voice channel,
	// so it only checks for headroom.
	managementv1connect.ChatServiceStartPlanningCallProcedure: {Class: limits.ClassPaid, Quota: []limits.Resource{limits.MaxTextBytes}, CheckOnly: true},

	// ── heavy: a large upload or a media render ────────────────────────────
	managementv1connect.CampaignServiceCreateMapProcedure:       {Class: limits.ClassHeavy, Quota: []limits.Resource{limits.MaxMaps, limits.MaxBlobBytes}},
	managementv1connect.CampaignServiceReplaceMapImageProcedure: {Class: limits.ClassHeavy, Quota: []limits.Resource{limits.MaxBlobBytes}},
	managementv1connect.CampaignServiceSetNodePortraitProcedure: {Class: limits.ClassHeavy, Quota: []limits.Resource{limits.MaxBlobBytes}},
	managementv1connect.SessionServiceShareHighlightProcedure:   {Class: limits.ClassHeavy},
	// A Recap read aloud is minutes of TTS; a posted one is several Discord
	// messages (ADR-0070).
	managementv1connect.SessionServiceSpeakRecapProcedure: {Class: limits.ClassHeavy},
	managementv1connect.SessionServicePostRecapProcedure:  {Class: limits.ClassHeavy},
	// GDPR Art. 17 Tenant erasure stops live sessions, enumerates/deletes blobs
	// and cascades an entire Tenant.
	managementv1connect.AuthServiceDeleteTenantProcedure: {Class: limits.ClassHeavy},
	managementv1connect.AdminServiceEraseTenantProcedure: {Class: limits.ClassHeavy},

	// ── import: archive / package imports ──────────────────────────────────
	managementv1connect.CampaignServiceImportThemePackageProcedure: {Class: limits.ClassImport, Quota: []limits.Resource{limits.MaxThemes, limits.MaxBlobBytes}, Count: countImportThemePackage},

	// ── search: reads that run full-text or vector search ──────────────────
	managementv1connect.CampaignServiceSearchNodesProcedure:          {Class: limits.ClassSearch},
	managementv1connect.CampaignServiceListSimilarKnowledgeProcedure: {Class: limits.ClassSearch},
	managementv1connect.CampaignServiceFindDuplicateEntriesProcedure: {Class: limits.ClassSearch},
	managementv1connect.SessionServiceSearchTranscriptLinesProcedure: {Class: limits.ClassSearch},
	managementv1connect.SessionServiceSearchTranscriptsProcedure:     {Class: limits.ClassSearch},
	managementv1connect.SessionServiceSearchHighlightsProcedure:      {Class: limits.ClassSearch},

	// ── write: every other mutation ────────────────────────────────────────
	managementv1connect.CampaignServiceCreateCampaignProcedure:    {Class: limits.ClassWrite, Quota: []limits.Resource{limits.MaxCampaigns}},
	managementv1connect.CampaignServiceUpdateCampaignProcedure:    {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceSetActiveCampaignProcedure: {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceCreateAgentProcedure:       {Class: limits.ClassWrite, Quota: []limits.Resource{limits.MaxAgents, limits.MaxNodes}},
	managementv1connect.CampaignServiceUpdateAgentProcedure:       {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceDeleteAgentProcedure:       {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceCreateNodeProcedure:        {Class: limits.ClassWrite, Quota: []limits.Resource{limits.MaxNodes, limits.MaxTextBytes}},
	managementv1connect.CampaignServiceUpdateNodeProcedure:        {Class: limits.ClassWrite, Quota: []limits.Resource{limits.MaxTextBytes}},
	managementv1connect.CampaignServiceDeleteNodeProcedure:        {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceCreateEdgeProcedure:        {Class: limits.ClassWrite, Quota: []limits.Resource{limits.MaxEdges}},
	managementv1connect.CampaignServiceDeleteEdgeProcedure:        {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceUpdateEdgeDetailsProcedure: {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceSetNodeAgentProcedure:      {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceSetNodeTagsProcedure:       {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceRenameTagProcedure:         {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceCreateBoardProcedure:       {Class: limits.ClassWrite, Quota: []limits.Resource{limits.MaxBoards}},
	managementv1connect.CampaignServiceUpdateBoardProcedure:       {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceDeleteBoardProcedure:       {Class: limits.ClassWrite},
	// Scenes count against no Plan Limit: a Campaign holds at most
	// storage.MaxScenesPerCampaign of them (ADR-0072).
	managementv1connect.CampaignServiceCreateSceneProcedure:                 {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceUpdateSceneProcedure:                 {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceDeleteSceneProcedure:                 {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceUpdateMapProcedure:                   {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceDeleteMapProcedure:                   {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceCreatePinProcedure:                   {Class: limits.ClassWrite, Quota: []limits.Resource{limits.MaxPins}},
	managementv1connect.CampaignServiceUpdatePinProcedure:                   {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceDeletePinProcedure:                   {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceClearNodePortraitProcedure:           {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceApplyGeneratedKnowledgeProcedure:     {Class: limits.ClassWrite, Quota: []limits.Resource{limits.MaxNodes, limits.MaxEdges, limits.MaxTextBytes}, Count: countGeneratedKnowledge},
	managementv1connect.CampaignServiceApproveKnowledgeProposalProcedure:    {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceRejectKnowledgeProposalProcedure:     {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceUpdateToolGrantProcedure:             {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceDetachAgentMemoryProcedure:           {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceArchiveCampaignProcedure:             {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceUnarchiveCampaignProcedure:           {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceDeleteCampaignProcedure:              {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceCreateCharacterProcedure:             {Class: limits.ClassWrite, Quota: []limits.Resource{limits.MaxCharacters, limits.MaxNodes}},
	managementv1connect.CampaignServiceUpdateCharacterProcedure:             {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceDeleteCharacterProcedure:             {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceUpdateMyCharacterProcedure:           {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceSetMyStandInConsentProcedure:         {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceDeleteMyJournalEntryProcedure:        {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceSetCharacterStandInProcedure:         {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceSetCharacterProfileProcedure:         {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceSetCharacterNodeProcedure:            {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceDeleteCharacterJournalEntryProcedure: {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceAddCampaignGuestProcedure:            {Class: limits.ClassWrite, Quota: []limits.Resource{limits.MaxGuests}},
	managementv1connect.CampaignServiceUpdateCampaignGuestProcedure:         {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceRemoveCampaignGuestProcedure:         {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceCreateCampaignInvitationProcedure:    {Class: limits.ClassWrite, Quota: []limits.Resource{limits.MaxGuests}, Count: countInvitation},
	managementv1connect.CampaignServiceRevokeCampaignInvitationProcedure:    {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceCreateMachineTokenProcedure:          {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceRevokeMachineTokenProcedure:          {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceCreateBridgePairingCodeProcedure:     {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceRevokeBridgePairingCodeProcedure:     {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceCreateThemeProcedure:                 {Class: limits.ClassWrite, Quota: []limits.Resource{limits.MaxThemes, limits.MaxBlobBytes}, Count: countCreateTheme},
	managementv1connect.CampaignServiceUpdateThemeProcedure:                 {Class: limits.ClassWrite, Quota: []limits.Resource{limits.MaxBlobBytes}, Count: countUpdateTheme},
	managementv1connect.CampaignServiceDeleteThemeProcedure:                 {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceSetCampaignThemeProcedure:            {Class: limits.ClassWrite},
	managementv1connect.CampaignServiceSetUserDefaultThemeProcedure:         {Class: limits.ClassWrite},
	managementv1connect.AuthServiceLogoutProcedure:                          {Class: limits.ClassWrite},
	managementv1connect.AuthServiceRenameTenantProcedure:                    {Class: limits.ClassWrite},
	managementv1connect.AuthServiceSwitchWorkspaceProcedure:                 {Class: limits.ClassWrite},
	managementv1connect.AdminServiceGrantAccessProcedure:                    {Class: limits.ClassWrite},
	managementv1connect.AdminServiceRevokeAccessProcedure:                   {Class: limits.ClassWrite},
	managementv1connect.AdminServiceCreateAccessInvitationProcedure:         {Class: limits.ClassWrite},
	managementv1connect.AdminServiceRevokeAccessInvitationProcedure:         {Class: limits.ClassWrite},
	managementv1connect.AdminServiceSetUserSuspendedProcedure:               {Class: limits.ClassWrite},
	managementv1connect.AdminServiceSetTenantPlatformKeysProcedure:          {Class: limits.ClassWrite},
	managementv1connect.ProviderServiceSaveProviderConfigProcedure:          {Class: limits.ClassWrite},
	managementv1connect.ProviderServiceDeleteProviderConfigProcedure:        {Class: limits.ClassWrite},
	managementv1connect.ProviderServiceSaveDiscordSettingsProcedure:         {Class: limits.ClassWrite},
	managementv1connect.ProviderServiceReleaseDiscordGuildProcedure:         {Class: limits.ClassWrite},
	managementv1connect.ProviderServiceSetSpendCapsProcedure:                {Class: limits.ClassWrite},
	managementv1connect.SessionServiceStartSessionProcedure:                 {Class: limits.ClassWrite},
	managementv1connect.SessionServiceStopSessionProcedure:                  {Class: limits.ClassWrite},
	managementv1connect.SessionServiceSetAgentMuteProcedure:                 {Class: limits.ClassWrite},
	managementv1connect.SessionServiceSetAllMuteProcedure:                   {Class: limits.ClassWrite},
	managementv1connect.SessionServiceSetStandInProcedure:                   {Class: limits.ClassWrite},
	managementv1connect.SessionServiceRollDiceProcedure:                     {Class: limits.ClassWrite},
	managementv1connect.SessionServiceSayProcedure:                          {Class: limits.ClassWrite},
	managementv1connect.SessionServiceDirectProcedure:                       {Class: limits.ClassWrite},
	managementv1connect.SessionServiceSetPartyMarkerProcedure:               {Class: limits.ClassWrite},
	managementv1connect.SessionServiceSetSceneProcedure:                     {Class: limits.ClassWrite},
	managementv1connect.SessionServiceClipHighlightProcedure:                {Class: limits.ClassWrite},
	managementv1connect.SessionServiceDeleteHighlightProcedure:              {Class: limits.ClassWrite},
	managementv1connect.SessionServiceForgetSessionMemoryProcedure:          {Class: limits.ClassWrite},
	managementv1connect.SessionServiceStartRecordingProcedure:               {Class: limits.ClassWrite},
	managementv1connect.SessionServiceStopRecordingProcedure:                {Class: limits.ClassWrite},
	managementv1connect.SessionServiceDeleteRecordingProcedure:              {Class: limits.ClassWrite},
	managementv1connect.ChatServiceCreatePlanningThreadProcedure:            {Class: limits.ClassWrite, Quota: []limits.Resource{limits.MaxPlanningThreads}},
	managementv1connect.ChatServiceRenamePlanningThreadProcedure:            {Class: limits.ClassWrite},
	managementv1connect.ChatServiceDeletePlanningThreadProcedure:            {Class: limits.ClassWrite},
	managementv1connect.ChatServiceStopPlanningCallProcedure:                {Class: limits.ClassWrite},
}

// countGeneratedKnowledge is what ApplyGeneratedKnowledge adds: one Node per
// draft Node, one edge per draft edge.
func countGeneratedKnowledge(m proto.Message) limits.Usage {
	req, ok := m.(*managementv1.ApplyGeneratedKnowledgeRequest)
	if !ok {
		return limits.Usage{Nodes: 1, Edges: 1}
	}
	return limits.Usage{Nodes: int64(len(req.GetNodes())), Edges: int64(len(req.GetEdges()))}
}

// countInvitation: a campaign invitation is held to max_guests against the
// live invitations, separately from the guests already in.
func countInvitation(proto.Message) limits.Usage { return limits.Usage{Invitations: 1} }

// countCreateTheme counts one Theme and requests max_blob_bytes headroom ONLY
// when wallpaper uploads are present, so a Tenant at max_blob_bytes can still
// create color-only Themes (ADR-0076 §6).
func countCreateTheme(m proto.Message) limits.Usage {
	u := limits.Usage{Themes: 1}
	if req, ok := m.(*managementv1.CreateThemeRequest); ok && len(req.GetAssets()) > 0 {
		u.BlobBytes = 1
	}
	return u
}

// countUpdateTheme requests max_blob_bytes headroom ONLY when new wallpaper
// uploads are present, so a Tenant at max_blob_bytes can still edit colors or
// remove wallpapers (remove_surfaces) to free quota.
func countUpdateTheme(m proto.Message) limits.Usage {
	if req, ok := m.(*managementv1.UpdateThemeRequest); ok && len(req.GetAssets()) > 0 {
		return limits.Usage{BlobBytes: 1}
	}
	return limits.Usage{}
}

// countImportThemePackage counts one Theme and requests max_blob_bytes headroom
// ONLY for .zip packages (color-only .json packages write zero blobs).
func countImportThemePackage(m proto.Message) limits.Usage {
	u := limits.Usage{Themes: 1}
	if req, ok := m.(*managementv1.ImportThemePackageRequest); ok {
		data := req.GetData()
		isZip := strings.HasSuffix(strings.ToLower(strings.TrimSpace(req.GetFilename())), ".zip") ||
			(len(data) >= 4 && data[0] == 'P' && data[1] == 'K' && (data[2] == 3 || data[2] == 5 || data[2] == 7))
		if isZip {
			u.BlobBytes = 1
		}
	}
	return u
}

// LimitFor returns a procedure's row. An unlisted NO_SIDE_EFFECTS procedure
// is a read; an unlisted mutation is paid, the tightest class.
func LimitFor(procedure string, idem connect.IdempotencyLevel) ProcedureLimit {
	if pl, ok := procedureLimits[procedure]; ok {
		return pl
	}
	if idem == connect.IdempotencyNoSideEffects {
		return ProcedureLimit{Class: limits.ClassRead}
	}
	return ProcedureLimit{Class: limits.ClassPaid}
}

// ProcedureLimits returns a copy of the table (for the drift tests).
func ProcedureLimits() map[string]ProcedureLimit {
	return maps.Clone(procedureLimits)
}

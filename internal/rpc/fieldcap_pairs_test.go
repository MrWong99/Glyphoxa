package rpc

import (
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/MrWong99/Glyphoxa/internal/appassist"
	"github.com/MrWong99/Glyphoxa/internal/assist"
	"github.com/MrWong99/Glyphoxa/internal/fieldcap"
	"github.com/MrWong99/Glyphoxa/internal/mapgen"
	"github.com/MrWong99/Glyphoxa/internal/planchat"
	"github.com/MrWong99/Glyphoxa/internal/portraitgen"
	"github.com/MrWong99/Glyphoxa/internal/standin"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/theme"
	"github.com/MrWong99/Glyphoxa/internal/themegen"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
)

// TestEdgeCapNotBelowHandlerCap pins the ADR-0069 rule that a Field Cap at
// the RPC edge is never tighter than the cap the handler behind it enforces:
// the handler keeps its tailored message, and the edge is only the outer bound
// for every procedure. Lowering a declared cap below a handler's, or raising a
// handler's above the declared cap, fails here.
func TestEdgeCapNotBelowHandlerCap(t *testing.T) {
	const pkg = "glyphoxa.management.v1."
	type pair struct {
		field   string
		handler int
		items   bool // compare max_items instead of max_len
	}
	pairs := []pair{
		{"NodeAspect.key", kgvocab.MaxAspectKeyRunes, false},
		{"NodeAspect.value", kgvocab.MaxAspectValueRunes, false},
		{"CreateNodeRequest.aspects", kgvocab.MaxAspectsPerNode, true},
		{"UpdateNodeRequest.aspects", kgvocab.MaxAspectsPerNode, true},
		{"UpdateEdgeDetailsRequest.note", kgvocab.MaxEdgeNoteRunes, false},
		{"PlanningExchangeRequest.message", planchat.MaxMessageRunes, false},
		{"AppAssistantExchangeRequest.message", appassist.MaxMessageRunes, false},
		{"AppAssistantExchangeRequest.history", appassist.MaxHistoryMessages, true},
		{"AppAssistantHistoryMessage.content", appassist.MaxHistoryItemRunes, false},
		{"UpdateMyCharacterRequest.profile", standin.MaxProfileRunes, false},
		{"SetCharacterProfileRequest.profile", standin.MaxProfileRunes, false},
		{"SetNodeTagsRequest.tags", storage.MaxTagRunes, false},
		{"SetNodeTagsRequest.tags", storage.MaxTagsPerNode, true},
		{"ApplyGeneratedKnowledgeRequest.nodes", assist.MaxDraftNodes, true},
		{"ApplyGeneratedKnowledgeRequest.edges", assist.MaxDraftEdges, true},
		{"RenameTagRequest.from", storage.MaxTagRunes, false},
		{"RenameTagRequest.to", storage.MaxTagRunes, false},
		{"CreateBoardRequest.name", storage.MaxBoardNameRunes, false},
		{"UpdateBoardRequest.name", storage.MaxBoardNameRunes, false},
		{"CreateSceneRequest.name", storage.MaxSceneNameRunes, false},
		{"UpdateSceneRequest.name", storage.MaxSceneNameRunes, false},
		{"CreateSceneRequest.note", storage.MaxSceneNoteRunes, false},
		{"UpdateSceneRequest.note", storage.MaxSceneNoteRunes, false},
		{"CreateSceneRequest.agent_ids", storage.MaxSceneAgents, true},
		{"UpdateSceneRequest.agent_ids", storage.MaxSceneAgents, true},
		{"CreateMapRequest.name", maxMapNameRunes, false},
		{"UpdateMapRequest.name", maxMapNameRunes, false},
		{"GeneratePersonaRequest.prompt", maxAssistPromptChars, false},
		{"GenerateKnowledgeRequest.prompt", maxAssistPromptChars, false},
		{"GenerateMapImageRequest.prompt", mapgen.MaxPromptRunes, false},
		{"GenerateMapImageRequest.prompt", maxMapPromptChars, false},
		{"GenerateNodePortraitRequest.prompt", portraitgen.MaxPromptRunes, false},
		{"GenerateNodePortraitRequest.prompt", maxPortraitPromptChars, false},
		{"CreateCharacterRequest.name", maxCharacterNameRunes, false},
		{"UpdateCharacterRequest.name", maxCharacterNameRunes, false},
		{"UpdateMyCharacterRequest.name", maxCharacterNameRunes, false},
		{"CreateCharacterRequest.aliases", maxCharacterAliases, true},
		{"UpdateCharacterRequest.aliases", maxCharacterAliases, true},
		{"UpdateMyCharacterRequest.aliases", maxCharacterAliases, true},
		{"CreateCharacterRequest.aliases", maxAliasRunes, false},
		{"UpdateCharacterRequest.aliases", maxAliasRunes, false},
		{"UpdateMyCharacterRequest.aliases", maxAliasRunes, false},
		{"GrantAccessRequest.note", maxAccessNoteRunes, false},
		{"CreateAccessInvitationRequest.label", maxInvitationLabelRunes, false},
		{"CreateCampaignInvitationRequest.label", maxInvitationLabelRunes, false},
		{"PreviewVoiceRequest.text", maxPreviewRunes, false},
		{"TranscribeAudioRequest.audio", maxTranscribeAudioBytes, false},
		{"ReadAloudRequest.text", maxReadAloudRunes, false},
		{"CreatePlanningThreadRequest.title", maxThreadTitleRunes, false},
		{"RenamePlanningThreadRequest.title", maxThreadTitleRunes, false},
		{"GenerateRecapRequest.session_ids", maxRecapSessions, true},
		{"DetachAgentMemoryRequest.chunk_ids", maxDetachChunkIDs, true},
		{"CreateThemeRequest.manifest_json", theme.MaxManifestBytes, false},
		{"UpdateThemeRequest.manifest_json", theme.MaxManifestBytes, false},
		{"ThemeAssetUpload.data", theme.MaxRasterBytes, false},
		{"ImportThemePackageRequest.data", theme.MaxZipCompressedBytes, false},
		{"ImportThemePackageRequest.name_override", theme.MaxNameRunes, false},
		{"GenerateThemeRequest.prompt", themegen.MaxPromptRunes, false},
		{"GenerateThemeRequest.base_manifest_json", themegen.MaxBaseManifestBytes, false},
	}
	for _, p := range pairs {
		maxLen, maxItems := fieldcap.MustCap(protoreflect.FullName(pkg + p.field))
		edge, what := maxLen, "max_len"
		if p.items {
			edge, what = maxItems, "max_items"
		}
		if edge < p.handler {
			t.Errorf("%s %s = %d, below the handler's cap %d", p.field, what, edge, p.handler)
		}
	}
}

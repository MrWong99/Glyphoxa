package glyphoxatools

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
)

// Store is the narrow storage surface required by Service. *storage.Store
// satisfies it structurally.
type Store interface {
	// Campaign.
	GetCampaignInTenant(ctx context.Context, tenantID, id uuid.UUID) (storage.Campaign, error)
	UpdateCampaign(ctx context.Context, c storage.CampaignUpdate) (storage.Campaign, error)

	// Agents and voice tool grants.
	ListAgents(ctx context.Context, campaignID uuid.UUID) ([]storage.Agent, error)
	GetAgent(ctx context.Context, id uuid.UUID) (storage.Agent, error)
	CreateAgentWithNPCNode(ctx context.Context, a storage.NewAgent) (uuid.UUID, error)
	UpdateAgent(ctx context.Context, a storage.AgentUpdate) (storage.Agent, error)
	RenameAgentNode(ctx context.Context, campaignID, agentID uuid.UUID, oldName, newName string) error
	DeleteAgent(ctx context.Context, campaignID, id uuid.UUID) error
	ListToolGrants(ctx context.Context, agentID uuid.UUID) ([]storage.ToolGrant, error)
	UpsertToolGrant(ctx context.Context, g storage.NewToolGrant) error
	DeleteToolGrant(ctx context.Context, agentID uuid.UUID, toolName string) error

	// Player Characters.
	ListCharacters(ctx context.Context, campaignID uuid.UUID) ([]storage.Character, error)
	GetCharacter(ctx context.Context, campaignID, id uuid.UUID) (storage.Character, error)
	CreateCharacter(ctx context.Context, n storage.NewCharacter) (uuid.UUID, error)
	UpdateCharacter(ctx context.Context, u storage.CharacterUpdate) (storage.Character, error)
	SetCharacterStandIn(ctx context.Context, u storage.CharacterStandInUpdate) (storage.Character, error)
	DeleteCharacter(ctx context.Context, campaignID, id uuid.UUID) error

	// Scenes.
	ListScenes(ctx context.Context, campaignID uuid.UUID) ([]storage.Scene, error)
	GetScene(ctx context.Context, campaignID, id uuid.UUID) (storage.Scene, error)
	SceneByName(ctx context.Context, campaignID uuid.UUID, name string) (storage.Scene, error)
	CreateScene(ctx context.Context, campaignID uuid.UUID, in storage.SceneInput) (storage.Scene, error)
	UpdateScene(ctx context.Context, campaignID, id uuid.UUID, in storage.SceneInput) (storage.Scene, error)
	DeleteScene(ctx context.Context, campaignID, id uuid.UUID) error

	// Knowledge Graph (Nodes, Aspects, Tags, Edges).
	ListNodes(ctx context.Context, campaignID uuid.UUID) ([]storage.KGNode, error)
	CreateNodeWithAspects(ctx context.Context, n storage.NewKGNode, aspects []storage.NewKGNodeAspect) (storage.KGNode, error)
	UpdateNodeWithAspects(ctx context.Context, u storage.KGNodeUpdate, w storage.KGNodeAspectWrite) (storage.KGNode, error)
	DeleteNode(ctx context.Context, campaignID, id uuid.UUID) (portraitBlobKey string, err error)
	SetNodeTags(ctx context.Context, campaignID, nodeID uuid.UUID, tags []string) error
	CreateEdge(ctx context.Context, e storage.NewKGEdge) (storage.KGEdge, error)
	UpdateEdgeDetails(ctx context.Context, campaignID, id uuid.UUID, note string, disposition int) (storage.KGEdge, error)
	DeleteEdge(ctx context.Context, campaignID, id uuid.UUID) error
	NodeEdges(ctx context.Context, campaignID, nodeID uuid.UUID) (outgoing, incoming []storage.KGEdgeWithNodes, err error)

	// Knowledge Proposals (GM review queue).
	ListPendingKnowledgeProposals(ctx context.Context, campaignID uuid.UUID) ([]storage.KnowledgeProposal, error)

	// Voice Sessions and Highlights.
	ListVoiceSessions(ctx context.Context, campaignID uuid.UUID, limit int) ([]storage.VoiceSession, error)
	GetVoiceSession(ctx context.Context, id uuid.UUID) (storage.VoiceSession, error)
	GetRunningVoiceSession(ctx context.Context, campaignID uuid.UUID) (storage.VoiceSession, error)
	GetLatestVoiceSession(ctx context.Context, campaignID uuid.UUID) (storage.VoiceSession, error)
	ListHighlights(ctx context.Context, tenantID, voiceSessionID uuid.UUID) ([]storage.Highlight, error)
	SearchPromotedHighlights(ctx context.Context, tenantID, campaignID uuid.UUID, query string, limit int) ([]storage.Highlight, error)

	// Maps, Pins, and Party Marker.
	ListMaps(ctx context.Context, campaignID uuid.UUID) ([]storage.CampaignMap, error)
	ListPlayerMaps(ctx context.Context, campaignID uuid.UUID) ([]storage.CampaignMap, error)
	GetMap(ctx context.Context, campaignID, id uuid.UUID) (storage.CampaignMap, error)
	ResolveMapByName(ctx context.Context, campaignID uuid.UUID, name string) (storage.CampaignMap, error)
	ResolveMapByExternalID(ctx context.Context, campaignID uuid.UUID, source, externalID string) (storage.CampaignMap, error)
	ListPins(ctx context.Context, campaignID, mapID uuid.UUID) ([]storage.MapPin, error)
	ListPlayerPins(ctx context.Context, campaignID, mapID uuid.UUID) ([]storage.MapPin, error)
	GetPin(ctx context.Context, campaignID, id uuid.UUID) (storage.MapPin, error)
	ResolvePinByLabel(ctx context.Context, campaignID, mapID uuid.UUID, label string) (storage.MapPin, error)
	ResolvePinByExternalID(ctx context.Context, campaignID, mapID uuid.UUID, source, externalID string) (storage.MapPin, error)
	GetPartyMarker(ctx context.Context, campaignID, sessionID uuid.UUID) (storage.PartyMarker, error)
	SetPartyMarker(ctx context.Context, campaignID, sessionID uuid.UUID, mapID, pinID uuid.NullUUID, x, y *float64) error
}

// Compile-time check that *storage.Store satisfies Store.
var _ Store = (*storage.Store)(nil)

// PartyMarkerDTO describes a live Voice Session's Party Marker.
type PartyMarkerDTO struct {
	MapID    string   `json:"map_id"`
	MapName  string   `json:"map_name"`
	PinID    string   `json:"pin_id,omitempty"`
	PinLabel string   `json:"pin_label,omitempty"`
	X        *float64 `json:"x,omitempty"`
	Y        *float64 `json:"y,omitempty"`
}

// RecordingState summarizes a live Voice Session audio recording transition.
type RecordingState struct {
	RecordingID string     `json:"recording_id,omitempty"`
	Active      bool       `json:"active"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`
	DurationMs  int64      `json:"duration_ms,omitempty"`
	SizeBytes   int64      `json:"size_bytes,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
}

// SessionState summarizes a campaign's live Voice Session state (or the last
// ended session when idle).
type SessionState struct {
	Active             bool            `json:"active"`
	SessionID          string          `json:"session_id,omitempty"`
	StartedAt          *time.Time      `json:"started_at,omitempty"`
	SceneID            string          `json:"scene_id,omitempty"`
	SceneName          string          `json:"scene_name,omitempty"`
	MutedAgentIDs      []string        `json:"muted_agent_ids,omitempty"`
	ActiveStandInIDs   []string        `json:"active_standin_ids,omitempty"`
	PartyMarker        *PartyMarkerDTO `json:"party_marker,omitempty"`
	RecordingActive    bool            `json:"recording_active,omitempty"`
	RecordingID        string          `json:"recording_id,omitempty"`
	RecordingStartedAt *time.Time      `json:"recording_started_at,omitempty"`
	LastSessionEndedAt *time.Time      `json:"last_session_ended_at,omitempty"`
	LastSessionLines   int             `json:"last_session_lines,omitempty"`
}

// SessionControl is the optional live-session control seam for reading live
// runtime state and switching scenes, muting NPCs, toggling stand-ins, or
// starting/stopping session audio recordings.
type SessionControl interface {
	GetSessionState(ctx context.Context, tenantID, campaignID uuid.UUID) (SessionState, error)
	SwitchScene(ctx context.Context, tenantID, campaignID uuid.UUID, sceneID uuid.NullUUID) (SessionState, error)
	SetAgentMute(ctx context.Context, tenantID, campaignID, agentID uuid.UUID, muted bool) error
	SetStandIn(ctx context.Context, tenantID, campaignID, characterID uuid.UUID, active bool) error
	SetRecording(ctx context.Context, tenantID, campaignID uuid.UUID, active bool) (RecordingState, error)
}

// VoiceLister lists available TTS voices for a tenant.
type VoiceLister func(ctx context.Context, tenantID uuid.UUID) ([]tts.Voice, error)

// SpeakerInvalidator drops cached speaker-to-Character resolutions after a
// Character mutation so a live Voice Session picks up changes promptly.
type SpeakerInvalidator interface {
	InvalidateCampaign(campaignID uuid.UUID)
}

// BlobDeleter releases a deleted Node's portrait bytes when a blob store is
// configured; nil-safe.
type BlobDeleter interface {
	Delete(ctx context.Context, key string) error
}

// Deps bundles the dependencies required to construct a Service.
type Deps struct {
	Store    Store
	Session  SessionControl
	Voices   VoiceLister
	Speakers SpeakerInvalidator
	Blobs    BlobDeleter
}

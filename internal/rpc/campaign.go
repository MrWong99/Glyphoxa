// Package rpc adapts the storage layer to the Connect handlers that the web
// tier serves (ADR-0039). It owns the mapping between internal storage models
// and the generated wire types in gen/glyphoxa/management/v1, and the
// translation of storage errors into Connect status codes. Handlers depend on
// narrow reader interfaces (not *storage.Store) so they unit-test keyless with
// a fake and integration-test against a real store; CampaignServer composes
// per-feature modules, each over its own 3–6-method store slice (#445).
package rpc

import (
	"context"
	"log/slog"
	"net/http"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/discordshare"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// CampaignServer implements managementv1connect.CampaignServiceHandler as a
// composition of feature modules (#445): campaign management, the archive
// lifecycle, the Agent roster, Player Characters, KG Nodes/Edges, Knowledge
// Proposals, and Tool Grants. Each module declares the minimal store slice it
// consumes (all satisfied structurally by *storage.Store) and its RPC methods
// promote onto this struct, so the wire surface — one CampaignService behind
// one interceptor stack — is unchanged while a unit test fakes only the slice
// its feature reads.
type CampaignServer struct {
	// active is the ONE live-first Active-Campaign resolution every module
	// shares (#222): SetSessions wires its live closure once at boot, and every
	// surface (header, roster/mute panel, campaign CRUD, KG wiki, review queue)
	// scopes through it, so a screen's reads and writes always agree.
	active *activeCampaignSource

	*campaignManagement
	*campaignArchive
	*agentRoster
	*characterRoster
	*kgNodes
	*nodePortraits
	*kgEdges
	*kgGraph
	*kgAppearances
	*kgPreview
	*campaignMaps
	*kgOrganize
	*campaignScenes
	*knowledgeProposals
	*toolGrants
	*agentMemory
	*campaignAssist
	*campaignAccess
	*bridgeTokens
	*tenantThemes
}

// CampaignStores groups the per-feature store slices CampaignServer composes
// (#445). One *storage.Store satisfies every field structurally — that is what
// NewCampaignServer wires — while a unit test fills ONLY the slice its feature
// under test reads (plus Active for handlers that resolve the Active Campaign)
// and leaves the rest nil.
type CampaignStores struct {
	// Active backs the shared live-first Active-Campaign resolution (#222)
	// every scoped handler walks before touching its feature slice.
	Active activeCampaignResolver
	// Secrets lists a Campaign's gm_private Nodes, for the reads that withhold
	// them from a Campaign Guest without wiki.secrets (ADR-0065). A unit test
	// that never sends a guest leaves it nil.
	Secrets privateNodeReader
	// Access backs the Campaign Guest management surface (ADR-0065).
	Access campaignAccessStore
	// Campaigns backs the campaign management surface: list/create/update and
	// the durable /glyphoxa use selection (#264).
	Campaigns campaignManagementStore
	// Archive backs the archive/hard-delete lifecycle (#269).
	Archive campaignArchiveStore
	// Agents backs the roster read and the Agent (NPC) CRUD (#71).
	Agents agentStore
	// Characters backs the Player Character CRUD (#276).
	Characters characterStore
	// KGNodes backs the Knowledge Graph Node CRUD + wiki search (#126, #131).
	KGNodes kgNodeStore
	// Portraits backs the Node portrait apply/clear surface (#590); the drafting
	// engine itself is wired separately via SetPortraitGenerator.
	Portraits nodePortraitStore
	// KGEdges backs the Knowledge Graph Edge CRUD + the voiced-by link (#132).
	KGEdges kgEdgeStore
	// KGGraph backs the whole-graph read the Graph view renders (#534).
	KGGraph kgGraphStore
	// KGPreview backs the agent-knowledge lens (#535) — the PROMPT-FACING read, so
	// the preview shows what the turn shows.
	KGPreview kgPreviewStore
	// KGAppearances backs the "where was this mentioned" retrieval read (#545).
	// Deliberately NOT on PromptKGView: an appearance is retrieval, not world truth.
	KGAppearances kgAppearanceStore
	// Maps backs the Maps and Pins surface (#538, ADR-0060).
	Maps campaignMapStore
	// Organize backs free-form tags and prep boards (#543) — GM organization
	// only; nothing here reaches a prompt.
	Organize kgOrganizeStore
	// Scenes backs the Scene CRUD (ADR-0072); the live switch is on the
	// SessionService.
	Scenes sceneStore
	// Proposals backs the Knowledge Proposal review queue + similarity hint
	// (#300, ADR-0052).
	Proposals knowledgeProposalStore
	// Grants backs the Tool Grant editor (#117).
	Grants toolGrantStore
	// AgentMemory backs the NPC memory inspection and detachment surface (#902).
	AgentMemory agentMemoryStore
	// Assist backs the on-demand LLM campaign-creation helpers' store surface
	// (#479): the persona draft's agent read and the knowledge-draft apply. The
	// drafting engine itself is wired separately via SetAssist.
	Assist assistStore
	// Bridge backs campaign-scoped machine tokens and pairing codes (ADR-0016, #729).
	Bridge bridgeTokenStore
	// Themes backs the Tenant Theme library, Theme Package import/export,
	// Campaign Theme binding, and user default Theme preference (ADR-0076, #874).
	Themes themeStore
}

// NewCampaignServer wires every feature module over the one concrete store —
// the production composition (cmd/glyphoxa) and the integration tests use it.
// The available-Tools catalog is the shared built-in Registry (ADR-0028), so
// the grants a GM can toggle are exactly the Tools a Voice Session runs;
// nothing external configures it.
func NewCampaignServer(s *storage.Store) *CampaignServer {
	return NewCampaignServerWith(CampaignStores{
		Active:        s,
		Secrets:       s,
		Access:        s,
		Campaigns:     s,
		Archive:       s,
		Agents:        s,
		Characters:    s,
		KGNodes:       s,
		Portraits:     s,
		KGEdges:       s,
		KGGraph:       s,
		KGAppearances: s,
		KGPreview:     kgPreviewStoreOf(s),
		Maps:          s,
		Organize:      s,
		Scenes:        s,
		Proposals:     s,
		Grants:        s,
		AgentMemory:   s,
		Assist:        s,
		Bridge:        s,
		Themes:        s,
	})
}

// NewCampaignServerWith composes the feature modules over per-feature store
// slices (#445), so a unit test drives one feature over the full Connect stack
// while faking only that feature's slice. A nil slice leaves that feature's
// handlers panicking on first use — fill exactly what the test exercises.
func NewCampaignServerWith(stores CampaignStores) *CampaignServer {
	active := &activeCampaignSource{store: stores.Active, secrets: stores.Secrets}
	return &CampaignServer{
		active:             active,
		campaignAccess:     newCampaignAccess(stores.Access, active),
		campaignManagement: &campaignManagement{store: stores.Campaigns, themes: stores.Themes, active: active},
		campaignArchive:    &campaignArchive{store: stores.Archive, active: active},
		agentRoster:        &agentRoster{store: stores.Agents, active: active},
		characterRoster:    &characterRoster{store: stores.Characters, active: active},
		kgNodes:            &kgNodes{store: stores.KGNodes, active: active},
		nodePortraits:      &nodePortraits{store: stores.Portraits, active: active, tenant: auth.TenantID},
		kgEdges:            &kgEdges{store: stores.KGEdges, active: active},
		kgGraph:            &kgGraph{store: stores.KGGraph, active: active},
		kgAppearances:      &kgAppearances{store: stores.KGAppearances, active: active},
		kgPreview:          &kgPreview{store: stores.KGPreview, active: active},
		campaignMaps:       &campaignMaps{store: stores.Maps, active: active, tenant: auth.TenantID},
		kgOrganize:         &kgOrganize{store: stores.Organize, active: active},
		campaignScenes:     &campaignScenes{store: stores.Scenes, active: active},
		knowledgeProposals: &knowledgeProposals{store: stores.Proposals, active: active},
		toolGrants:         &toolGrants{store: stores.Grants, active: active, tools: tool.BuiltinRegistry(tool.Deps{})},
		agentMemory:        &agentMemory{store: stores.AgentMemory, active: active},
		campaignAssist:     &campaignAssist{store: stores.Assist, active: active},
		bridgeTokens:       newBridgeTokens(stores.Bridge, active),
		tenantThemes:       &tenantThemes{store: stores.Themes, campaigns: stores.Campaigns, active: active},
	}
}

// compile-time assertion that CampaignServer satisfies the generated handler.
var _ managementv1connect.CampaignServiceHandler = (*CampaignServer)(nil)

// SetBlobs wires the blob seam Map images and Node portraits ride (ADR-0048,
// #538, #590). It is a post-construction hook like SetSessions/SetAssist
// because the seam is built by the composition root alongside the store, and a
// nil seam simply makes the WRITE paths report unavailable — the read paths
// never touch it. The node-delete path also releases the deleted entry's
// portrait bytes through it.
func (s *CampaignServer) SetBlobs(blobs blob.Store) {
	s.campaignMaps.blobs = blobs
	s.nodePortraits.blobs = blobs
	s.kgNodes.blobs = blobs
	s.tenantThemes.blobs = blobs
}

// SetOwnTenantResolver wires the own-Tenant lookup used by SetUserDefaultTheme
// so a Campaign Guest can bind a custom Theme ONLY from their OWN Tenant and
// never from the host Tenant of a Guest Workspace (ADR-0076 §5).
func (s *CampaignServer) SetOwnTenantResolver(fn func(ctx context.Context, u storage.User) (uuid.UUID, error)) {
	s.ownTenant = fn
}

// SetQuota wires the Plan Limits an approval is held to (ADR-0069 S3). The
// limit table cannot count a Knowledge Proposal approval, whose request names
// only the proposal, so the handler counts what the proposal's kind writes.
// Nil leaves approvals unlimited.
func (s *CampaignServer) SetQuota(q *limits.Quota) {
	s.quota = q
}

// SetLogger injects the CampaignService's logger: every feature module logs
// through it (they share the one activeCampaignSource). Called once at boot,
// before the server serves; unset, the modules use slog.Default.
func (s *CampaignServer) SetLogger(log *slog.Logger) {
	s.active.log = log
}

// SetSessions wires the live Voice Session source the Active Campaign resolution
// consults (#222): while a session is live, EVERY CampaignService surface (header,
// roster/mute panel, campaign CRUD, KG wiki) scopes to that session's campaign, so
// the screen's reads and writes agree even if the durable selection was changed
// mid-session. Called once at boot, after the session manager exists and before
// the server serves, so no lock is needed — mirrors VoiceServer.SetSessions.
func (s *CampaignServer) SetSessions(src activeSessionSource) {
	// Tenant-scoped live-first (#488 review item 1): resolve the CALLER's own Tenant's
	// live session, never an arbitrary one — at cap >1 a shared Snapshot would pivot
	// Tenant B's whole CampaignService onto Tenant A's live campaign (NotFound flap).
	s.active.live = func(ctx context.Context) (uuid.UUID, bool) {
		// Use the ctx's tenant (zero value when absent, exactly like
		// resolveActiveCampaign's own store reads): in prod the interceptor always
		// injects the real tenant, so this is Tenant-scoped; an unauthenticated request
		// resolves against the nil tenant and matches nothing real.
		tenantID, _ := auth.TenantID(ctx)
		vs, active, err := src.Active(ctx, tenantID)
		if err != nil || !active {
			return uuid.Nil, false
		}
		return vs.CampaignID, true
	}
	// The archive/delete guard checks ALL sessions (#488 review item 2).
	s.active.campaignLive = src.IsCampaignLive
}

// SetAssist wires the on-demand LLM campaign-creation engine (#479) the
// generate handlers draft with. Called once at boot before the server serves,
// so no lock is needed — mirrors SetSessions. Left unset (a composition that
// doesn't exercise it), GeneratePersona/GenerateKnowledge fail with
// CodeUnavailable; ApplyGeneratedKnowledge needs no engine and still works.
func (s *CampaignServer) SetAssist(engine AssistEngine) {
	s.engine = engine
}

// SetSpeakerInvalidator wires the live speaker resolver's campaign invalidation
// (#281). Called once at boot before serving, so no lock is needed; nil-safe at the
// call sites (invalidateSpeakers). A nil resolver leaves the hook off.
func (s *CampaignServer) SetSpeakerInvalidator(inv SpeakerInvalidator) {
	s.speakerInv = inv
}

// SetEmbedder wires the embeddings provider the ListSimilarKnowledge vector hint
// uses (#300). Called once at boot before serving; nil leaves the hint on the
// fulltext fallback only.
func (s *CampaignServer) SetEmbedder(e Embedder) {
	s.embedder = e
}

// SetMapGenerator wires the generated-map engine (#541). Called once at boot
// before serving; nil leaves GenerateMapImage / SuggestMapPins reporting
// CodeUnavailable, which is the honest answer for a deployment with no image
// provider — the Maps tab still uploads.
func (s *CampaignServer) SetMapGenerator(g MapGenerator) { s.campaignMaps.gen = g }

// SetMapPinSuggester wires the "which entries belong on this map" engine (#541).
// Separate from SetMapGenerator because they need different providers — an image
// model and a text model — and a deployment can legitimately have one and not the
// other.
func (s *CampaignServer) SetMapPinSuggester(g MapPinSuggester) { s.suggest = g }

// SetPortraitGenerator wires the generated-portrait engine (#590). Called once
// at boot before serving; nil leaves GenerateNodePortrait reporting
// CodeUnavailable, which is the honest answer for a deployment with no image
// provider — portraits still upload.
func (s *CampaignServer) SetPortraitGenerator(g PortraitGenerator) { s.nodePortraits.gen = g }

// TextChannelLister lists the linked guild's Discord text channels so
// UpdateCampaign can verify that scene_discord_channel_id belongs to THIS
// Tenant's linked guild (ADR-0057 central-bot-token boundary).
// *DeploymentSharer satisfies it.
type TextChannelLister interface {
	ListTextChannels(ctx context.Context) ([]discordshare.Channel, error)
}

// SetTextChannels wires the Discord text-channel membership check onto
// CampaignServer.UpdateCampaign for scene_discord_channel_id. Called once at
// boot before serving; nil skips the guild check (unit-test posture).
func (s *CampaignServer) SetTextChannels(lister TextChannelLister) {
	s.textChannels = lister
}

// SetThemeGenerator wires the shared AI Theme generator (#876, ADR-0076 §8).
// Called once at boot before serving; nil leaves GenerateTheme reporting
// CodeUnavailable while manual Theme CRUD / Theme Package import still work.
func (s *CampaignServer) SetThemeGenerator(g ThemeGenerator) { s.tenantThemes.gen = g }

// SetCampaignBlobSweeper wires the blob sweep the campaign hard delete runs
// (#308/#538): Highlight clips and Map images alike. Called once at boot before
// serving; nil leaves the sweep off (the rows still cascade, only their blobs
// would linger).
func (s *CampaignServer) SetCampaignBlobSweeper(sw CampaignBlobSweeper) {
	s.campaignBlobs = sw
}

// campaignManagement is the campaign lifecycle feature module (#264, #222): the
// Session-screen header's Active-Campaign read, the campaign list/create/update
// management surface, the durable /glyphoxa use selection, and the Campaign
// Language catalog (#268 — a pure registry read).
type campaignManagement struct {
	store        campaignManagementStore
	themes       themeStore
	textChannels TextChannelLister
	active       *activeCampaignSource
}

// campaignManagementStore is the narrow campaign-management surface the module
// needs (#264); *storage.Store satisfies it, so the handlers unit-test keyless
// with a fake.
type campaignManagementStore interface {
	// ListCampaignsInTenant is the tenant-scoped name-ordered ACTIVE-only picker
	// list; ListAllCampaignsInTenant is the archive-inclusive variant the
	// include_archived flag routes to (#269). Both scope to auth.TenantID(ctx) so the
	// picker shows only the caller's own campaigns (#473).
	ListCampaignsInTenant(ctx context.Context, tenantID uuid.UUID) ([]storage.Campaign, error)
	ListAllCampaignsInTenant(ctx context.Context, tenantID uuid.UUID) ([]storage.Campaign, error)
	// CreateCampaign is the tenant-scoped create (the ADR-0009 auto-Butler trigger
	// fires on the insert); GetCampaignInTenant backs its read-back and
	// SetActiveCampaign's pre-write validation, both scoped so a cross-tenant id
	// resolves to NotFound (#473).
	CreateCampaign(ctx context.Context, c storage.NewCampaign) (uuid.UUID, error)
	GetCampaignInTenant(ctx context.Context, tenantID, id uuid.UUID) (storage.Campaign, error)
	UpdateCampaign(ctx context.Context, c storage.CampaignUpdate) (storage.Campaign, error)
	// SetActiveCampaign records the durable /glyphoxa use selection shared with the
	// slash-command surface (migration 00014).
	SetActiveCampaign(ctx context.Context, discordUserID string, campaignID uuid.UUID) error
}

// GetActiveCampaign resolves the operator's active campaign and maps it onto the
// wire type. The Campaign is resolved live-first (the live Voice Session's
// campaign → durable /glyphoxa use selection → most-recent fallback), so the
// Session-screen header names the same campaign the roster, transcript, and Start
// do (#222). A storage.ErrNotFound (no campaign exists) becomes CodeNotFound; any
// other failure becomes CodeInternal.
func (s *campaignManagement) GetActiveCampaign(
	ctx context.Context,
	_ *connect.Request[managementv1.GetActiveCampaignRequest],
) (*connect.Response[managementv1.GetActiveCampaignResponse], error) {
	// campaignFor logs the raw cause server-side and returns a generic message:
	// the storage error can wrap query/DSN detail that should not reach an RPC
	// client.
	c, err := s.active.campaignFor(ctx, "GetActiveCampaign")
	if err != nil {
		return nil, err
	}
	pb := s.toProtoCampaignWithTheme(ctx, c)
	if _, guest := auth.Guest(ctx); guest {
		// Discord channel snowflakes are host-guild operational config, never
		// exposed to Campaign Guests.
		pb.SceneDiscordChannelId = ""
	}
	return connect.NewResponse(&managementv1.GetActiveCampaignResponse{
		Campaign: pb,
	}), nil
}

// toProtoCampaignWithTheme maps c onto managementv1.Campaign and attaches its
// resolved Theme (when theme_id is set and the theme store is wired) so both
// GMs and Campaign Guests receive the Campaign Theme automatically on read.
func (s *campaignManagement) toProtoCampaignWithTheme(ctx context.Context, c storage.Campaign) *managementv1.Campaign {
	pb := toProtoCampaign(c)
	if c.ThemeID.Valid && s.themes != nil {
		if th, err := s.themes.GetThemeByID(ctx, c.ThemeID.UUID); err == nil {
			pb.Theme = toProtoTheme(th)
		}
	}
	return pb
}

// toProtoCampaign maps a storage.Campaign onto its wire representation. The
// nullable GMMemberID is intentionally not mapped — it is not part of the
// management.v1 Campaign message (SEAM #6).
func toProtoCampaign(c storage.Campaign) *managementv1.Campaign {
	pb := &managementv1.Campaign{
		Id:        c.ID.String(),
		TenantId:  c.TenantID.String(),
		Name:      c.Name,
		System:    c.System,
		Language:  c.Language,
		CreatedAt: timestamppb.New(c.CreatedAt),
		UpdatedAt: timestamppb.New(c.UpdatedAt),
		TapeArmed: c.TapeArmed,
		// Session-Highlights tuning (#632 follow-up): 0 = engine default, mapped
		// verbatim so the settings form can distinguish "default" from an override.
		HighlightBar:            c.HighlightBar,
		HighlightConfirmWindows: int32(c.HighlightConfirmWindows),
		RecapStyle:              c.RecapStyle,
		SceneDiscordChannelId:   c.SceneDiscordChannelID,
	}
	// archived_at is left unset (nil) for an active campaign so the wire "unset =
	// active" contract holds; set only when the campaign is archived (#269).
	if c.ArchivedAt != nil {
		pb.ArchivedAt = timestamppb.New(*c.ArchivedAt)
	}
	if c.ThemeID.Valid {
		pb.ThemeId = c.ThemeID.UUID.String()
	}
	return pb
}

// Handler builds the Connect HTTP handler for CampaignService and returns the
// path on which to mount it together with the handler. Callers (the web tier)
// mount it on a mux without importing the generated managementv1connect package
// directly.
func (s *CampaignServer) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return managementv1connect.NewCampaignServiceHandler(s, opts...)
}

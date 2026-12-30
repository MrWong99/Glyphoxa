package rpc

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/recap"
	"github.com/MrWong99/Glyphoxa/internal/scenebackdrop"
	"github.com/MrWong99/Glyphoxa/internal/search"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// SessionManager is the in-process voice-loop control surface SessionServer
// drives (ADR-0039). *session.Manager satisfies it; tests use a fake so the
// handler is exercised without Discord.
type SessionManager interface {
	// Start launches the voice loop. voiceChannelID is the explicit channel THIS
	// session joins; "" falls back to the guild's Default Voice Channel
	// (deployment_config.voice_channel_id).
	Start(ctx context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string) (storage.VoiceSession, error)
	Stop(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSession, error)
	// Active reports tenantID's live Voice Session (S3, #488): the per-Tenant read
	// replacing the single-active Snapshot, so with N concurrent sessions this
	// operator sees only their own Tenant's session.
	Active(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error)
	// SetAgentMute / SetAllMute toggle tenantID's live per-Agent mute set (#211,
	// #488), returning the resulting sorted muted-id set; both fail
	// ErrNoActiveSession when that Tenant has no live session. The set is the
	// Character NPCs only — the Address-Only Butler is not a mute target (voiced
	// since the ADR-0009 #299 amendment, but mute is matcher-owned and
	// Character-only), so SetAllMute skips it and SetAgentMute fails
	// ErrAgentNotInCampaign for it, just as for an agent outside the active session's
	// Campaign (all validated atomically against that session).
	SetAgentMute(ctx context.Context, tenantID uuid.UUID, agentID string, muted bool) ([]string, error)
	SetAllMute(ctx context.Context, tenantID uuid.UUID, muted bool) ([]string, error)
	// MutedAgentIDs is the reload truth (AC5): tenantID's muted set while active, nil
	// when that Tenant has no live session.
	MutedAgentIDs(tenantID uuid.UUID) []string
	// Spend snapshots tenantID's active session spend meter (#130, ADR-0046):
	// estimated USD + cap state, the reload truth for the Session screen's spend-cap
	// badge. The zero Status when that Tenant is idle or no caps are configured.
	Spend(tenantID uuid.UUID) spend.Status
	// SetStandIn switches the AI Stand-in for one absent Player's Character on
	// or off in tenantID's live session (ADR-0066), returning the resulting
	// sorted active Character ids. Every activation rail — consent, voice, a
	// readable entry, an addressable name, the posted notice — is the
	// Manager's; each refusal is its own session sentinel.
	SetStandIn(ctx context.Context, tenantID uuid.UUID, characterID string, active bool) ([]string, error)
	// BoundCampaign reports the Campaign of tenantID's non-terminal Voice
	// Session — the SAME one Stop acts on (starting, live or winding down).
	// ok=false when the Tenant has none. The Campaign Scope guard reads it (#692).
	BoundCampaign(ctx context.Context, tenantID uuid.UUID) (campaignID uuid.UUID, ok bool, err error)
}

// SessionStore is the narrow storage surface SessionServer needs: the operator's
// durable Active Campaign selection (#108), the most-recently-created campaign as
// the fallback that scopes a session, the live Voice Session's campaign by id (the
// live-first resolution step, #222), the latest ended session for the idle
// last-session summary (#72), and the campaign-scoped transcript search (#120).
type SessionStore interface {
	// The three tenant-scoped resolver reads back the shared resolveActiveCampaign
	// policy (#473): StartSession takes tenantID from ctx and the campaign from this
	// SAME scoped resolver, so the session it starts (and meters spend to) can never
	// be a foreign tenant's campaign (self-signup design §0a).
	GetCampaignInTenant(ctx context.Context, tenantID, id uuid.UUID) (storage.Campaign, error)
	GetActiveCampaignForUserInTenant(ctx context.Context, tenantID uuid.UUID, discordUserID string) (storage.Campaign, error)
	GetActiveCampaignInTenant(ctx context.Context, tenantID uuid.UUID) (storage.Campaign, error)
	GetLatestVoiceSession(ctx context.Context, campaignID uuid.UUID) (storage.VoiceSession, error)
	ListVoiceSessionsPage(ctx context.Context, campaignID uuid.UUID, p storage.VoiceSessionPage) ([]storage.VoiceSession, error)
	SearchTranscriptLines(ctx context.Context, campaignID uuid.UUID, query string, limit int) ([]storage.TranscriptLine, error)
	// GetVoiceSession loads one Voice Session by id for the GenerateRecap ownership
	// check (#274): the resolved Active Campaign must own every requested id, else
	// CodeNotFound (existence never leaked). storage.ErrNotFound for a missing id.
	GetVoiceSession(ctx context.Context, id uuid.UUID) (storage.VoiceSession, error)
	// SessionStandInIDs is the live session's active Stand-in read model
	// (ADR-0066), sorted. It is the reload truth in every deployment mode: the
	// hosting worker writes it, so the web tier needs no relay to read it.
	SessionStandInIDs(ctx context.Context, sessionID uuid.UUID) ([]uuid.UUID, error)
	// ForgetSessionMemory excludes all Transcript Chunks of a Voice Session
	// from NPC and Stand-in Hot Context recall without deleting transcripts (#902).
	ForgetSessionMemory(ctx context.Context, campaignID, voiceSessionID uuid.UUID) (int64, error)
	// SessionMemoryCounts returns per-session recallable chunk counts and
	// forgotten state for Voice Sessions in campaignID in one batch query (#902).
	SessionMemoryCounts(ctx context.Context, campaignID uuid.UUID, sessionIDs []uuid.UUID) (map[uuid.UUID]storage.SessionMemoryStatus, error)
}

// RecapEngine regenerates a Butler-flavoured Recap over the given Voice Sessions
// (#272/#274). *recap.Engine satisfies it; tests inject a fake. It NEVER persists
// (gate #271) and spends provider money per call, so GenerateRecap is guarded like
// a mutation (ADR-0039).
type RecapEngine interface {
	Recap(ctx context.Context, sessionIDs []uuid.UUID) (recap.Result, error)
}

// errSplitMode is the static client message for a live-session control the web
// tier of a split (-mode web + -mode voice) deployment cannot serve (#491): the
// live state lives in the worker, so a control with no relay (the Highlight
// replay) degrades with CodeFailedPrecondition rather than lie (ADR-0057
// consequence). Mute, Stand-in, Say, Direct and SpeakRecap relay through the
// claim plane instead (#503).
var errSplitMode = errors.New("not available in a split deployment (the voice worker holds the live session)")

// errControlPending is the static client message for a relayed live control
// (#503) the hosting worker did not confirm within the control budget.
var errControlPending = errors.New("the voice worker has not confirmed the control yet; try again shortly")

// searchTranscriptLimit caps a transcript search result set (#120). It is a fixed
// server policy for the single-operator web tier (ADR-0039), mirroring
// searchNodesLimit; the client sends no limit.
const searchTranscriptLimit = 50

// maxRecapSessions caps how many Voice Sessions one GenerateRecap may span (#274).
// The web recaps a single session; the cap is a spend guardrail (each session is a
// money-spending LLM call, gate #271), set well above any realistic pick.
const maxRecapSessions = 20

// SessionServer implements the Connect SessionService over a SessionManager +
// SessionStore: Start/Stop drive the in-process loop, GetSession reports the live
// or last session.
type SessionServer struct {
	mgr      SessionManager
	store    SessionStore
	recapper RecapEngine
	log      *slog.Logger

	// highlights + blobs back the Session Highlights RPCs (#308); wired via
	// SetHighlights after construction so the many existing call sites keep their
	// signature. Nil (unwired, e.g. keyless tests) makes the Highlight RPCs report
	// CodeUnimplemented rather than panic.
	highlights HighlightStore
	blobs      highlightBlobs
	// enqueue schedules the image-enrichment job on promotion (#311, ADR-0049);
	// nil disables enrichment (the promote itself still succeeds).
	enqueue HighlightEnqueuer
	// soundFactory backs SetHighlightSound's is-it-configured precheck (#312);
	// wired via SetSoundEnrichment. Nil (unwired) makes SetHighlightSound
	// report CodeUnimplemented rather than enqueue jobs that can never run.
	soundFactory highlight.SoundGeneratorFactory
	// imageFactory backs RetryHighlightImage's is-it-configured precheck (#694);
	// wired via SetImageEnrichment. Nil (unwired) makes RetryHighlightImage
	// report CodeUnimplemented rather than enqueue jobs that can never run.
	imageFactory highlight.GeneratorFactory
	// metering backs SetHighlightSound's plan-allowance precheck (#658); wired
	// via SetOffSessionMetering. Nil skips the precheck (the job gates itself).
	metering *billing.OffSession

	// sharer / replayer / shareStore back the Highlight Discord-delivery RPCs (#310);
	// wired via SetSharing after construction. Nil (unwired) makes ShareHighlight /
	// ListShareChannels report CodeUnimplemented rather than panic.
	sharer     HighlightSharer
	replayer   HighlightReplayer
	shareStore ShareChannelStore

	// voiceChannels + deployments back ListSessionVoiceChannels (the Session
	// screen's channel picker); wired via SetVoiceChannels after construction.
	// Nil (unwired) makes it report CodeUnimplemented rather than panic.
	voiceChannels VoiceChannelLister
	deployments   deploymentReader

	// search backs the Ctrl+K campaign palette's SearchTranscripts /
	// SearchHighlights RPCs (#591); wired via SetSearch after construction. Nil
	// (unwired) makes them report CodeUnimplemented rather than panic.
	search *search.Engine

	// The Table Action seams (ADR-0070, session_actions.go), each wired by its
	// own setter after construction. Nil (unwired) makes the RPCs that need it
	// report CodeUnimplemented rather than panic; GetSession then reports no
	// Party Marker.
	dice         *tool.Dice       // RollDice (SetDice)
	puppets      PuppetControl    // Say, Direct, SpeakRecap (SetPuppetry)
	scenes       SceneControl     // SetScene and GetSession's scene layer (SetScenes, ADR-0072)
	clips        ClipControl      // ClipHighlight (SetClips, #694)
	puppetRoster PuppetRoster     // Say's target check (SetPuppetry)
	partyMarkers PartyMarkerStore // SetPartyMarker, GetSession (SetPartyMarkers)
	recapPoster  RecapPoster      // PostRecap (SetRecapPoster)

	// Voice Session Audio Recordings seams (ADR-0081, recording.go), wired via
	// SetRecordings after construction. Nil (unwired) makes the recording RPCs
	// report CodeUnimplemented and GetSession report no active_recording.
	recordings     RecordingControl
	recordingStore RecordingStore
	recordingBlobs RecordingBlobs
}

var _ managementv1connect.SessionServiceHandler = (*SessionServer)(nil)

// NewSessionServer wraps the manager + store + recap engine in a SessionServer.
func NewSessionServer(mgr SessionManager, store SessionStore, recapper RecapEngine, log *slog.Logger) *SessionServer {
	if log == nil {
		log = slog.Default()
	}
	return &SessionServer{mgr: mgr, store: store, recapper: recapper, log: log}
}

// Handler builds the Connect HTTP handler for SessionService and returns its
// mount path + handler, mirroring the other servers.
func (s *SessionServer) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return managementv1connect.NewSessionServiceHandler(s, opts...)
}

// tenant is [requireTenant] (kept as a method so the handlers read as before).
func (s *SessionServer) tenant(ctx context.Context) (uuid.UUID, error) { return requireTenant(ctx) }

// GetSession returns the running session when one is live, otherwise the most
// recent ended session for the active campaign (the screen's last-session
// summary), and whether voice is active. A read (NO_SIDE_EFFECTS).
//
// With a Campaign Scope (#692) the answer is per Campaign: the Session screen
// of campaign B never carries campaign A's live session or its controls
// (mutes, spend, Stand-ins, Party Marker) — it gets B's own last session, idle.
// The scope is validated (Tenant, guest pin, archive) before any session of it
// is read. live_campaign_id is the Tenant-wide live cue either way.
func (s *SessionServer) GetSession(
	ctx context.Context,
	_ *connect.Request[managementv1.GetSessionRequest],
) (*connect.Response[managementv1.GetSessionResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if guest, isGuest := auth.Guest(ctx); isGuest {
		return s.getGuestSession(ctx, tenantID, guest)
	}
	var liveCampaignID string
	if vs, active, aerr := s.mgr.Active(ctx, tenantID); aerr == nil && active {
		liveCampaignID = vs.CampaignID.String()
		if want, scoped := auth.RequestedCampaign(ctx); !scoped || want == vs.CampaignID {
			// Spend-cap reload truth while live (#130): the badge reads the meter state +
			// estimated spend the same way muted_agent_ids reads the mute set (AC5). All
			// scoped to THIS Tenant's session (#488).
			sp := s.mgr.Spend(tenantID)
			scene, sceneKnown := s.sceneLayer(tenantID)
			pbVS := toProtoVoiceSession(vs)
			s.attachSessionMemoryStatusBestEffort(ctx, vs.CampaignID, []*managementv1.VoiceSession{pbVS})
			return connect.NewResponse(&managementv1.GetSessionResponse{
				ActiveScene:         toProtoActiveScene(scene.Active),
				OffSceneAgentIds:    scene.OffAgentIDs,
				SceneKnown:          sceneKnown,
				Session:             pbVS,
				Active:              true,
				MutedAgentIds:       s.mgr.MutedAgentIDs(tenantID), // reload truth while live (AC5)
				SpendCapState:       string(sp.State),
				EstimatedSpendUsd:   sp.EstimatedUSD,
				StandinCharacterIds: s.standInIDs(ctx, vs.ID),
				LiveCampaignId:      liveCampaignID,
				PartyMarker:         s.partyMarker(ctx, vs),
				ActiveRecording:     s.activeRecording(ctx, vs.ID),
			}), nil
		}
	}

	// Idle (or live in another Campaign than the scope): surface the last session
	// for the active campaign, if any. Resolve it with the SAME profile-first
	// startCampaign StartSession binds (durable /glyphoxa use selection →
	// most-recent fallback, #216/#220) so the idle summary never describes a
	// different campaign than Start would run or search would scope to. A missing
	// (or archived, #692) campaign or no prior session is the never-run state, not
	// an error.
	idle := &managementv1.GetSessionResponse{Active: false, LiveCampaignId: liveCampaignID}
	campaign, err := s.startCampaign(ctx)
	if errors.Is(err, storage.ErrNotFound) {
		return connect.NewResponse(idle), nil
	}
	if err != nil {
		return nil, internalErr(s.log, "GetSession: get active campaign failed", err)
	}
	latest, err := s.store.GetLatestVoiceSession(ctx, campaign.ID)
	if errors.Is(err, storage.ErrNotFound) {
		return connect.NewResponse(idle), nil
	}
	if err != nil {
		return nil, internalErr(s.log, "GetSession: get latest voice session failed", err)
	}
	pbLatest := toProtoVoiceSession(latest)
	s.attachSessionMemoryStatusBestEffort(ctx, campaign.ID, []*managementv1.VoiceSession{pbLatest})
	idle.Session = pbLatest
	return connect.NewResponse(idle), nil
}

// activeSceneReadModel is the optional split-mode read-model surface on
// SessionStore (*storage.Store satisfies it). Used to resolve a live session's
// active Scene for Campaign Guests when the web tier is split from the voice
// worker and cannot read the worker's in-memory scene snapshot.
type activeSceneReadModel interface {
	GetVoiceSessionActiveScene(ctx context.Context, sessionID uuid.UUID) (uuid.NullUUID, error)
	GetScene(ctx context.Context, campaignID, id uuid.UUID) (storage.Scene, error)
}

// getGuestSession serves the strictly redacted, spoiler-free GetSession view
// for a Campaign Guest holding transcripts.read:
//   - Always pinned to guest.CampaignID (never leaks whether another Campaign
//     of the host Tenant has a live session).
//   - Blanks VoiceSession.end_reason (matching ListSessions).
//   - Omits ALL GM-only fields (muted_agent_ids, off_scene_agent_ids,
//     spend_cap_state, estimated_spend_usd, standin_character_ids,
//     party_marker, and active_scene.agent_ids).
func (s *SessionServer) getGuestSession(
	ctx context.Context,
	tenantID uuid.UUID,
	guest auth.GuestScope,
) (*connect.Response[managementv1.GetSessionResponse], error) {
	// Honor explicit Campaign Scope (ADR-0075): a guest asking about any
	// Campaign other than their own guest Campaign gets an empty idle answer
	// without touching storage or leaking whether another Campaign is live.
	if want, scoped := auth.RequestedCampaign(ctx); scoped && want != guest.CampaignID {
		return connect.NewResponse(&managementv1.GetSessionResponse{Active: false}), nil
	}
	auth.NoteResolvedCampaign(ctx, guest.CampaignID)

	if vs, active, aerr := s.mgr.Active(ctx, tenantID); aerr == nil && active && vs.CampaignID == guest.CampaignID {
		pbVS := toProtoVoiceSession(vs)
		pbVS.EndReason = ""
		scene, sceneKnown := s.sceneLayer(tenantID)
		activeScene := toProtoGuestActiveScene(scene.Active)
		if !sceneKnown {
			if rm, ok := s.store.(activeSceneReadModel); ok {
				if sid, rerr := rm.GetVoiceSessionActiveScene(ctx, vs.ID); rerr == nil {
					if !sid.Valid {
						sceneKnown = true
					} else {
						sc, serr := rm.GetScene(ctx, guest.CampaignID, sid.UUID)
						switch {
						case serr == nil:
							sceneKnown = true
							activeScene = &managementv1.ActiveScene{
								Id:          sc.ID.String(),
								Name:        sc.Name,
								HasBackdrop: sc.HasBackdrop(),
								BackdropRev: scenebackdrop.Rev(sc.BackdropBlobKey, sc.BackdropUpdatedAt),
							}
						case errors.Is(serr, storage.ErrNotFound):
							sceneKnown = true
						}
					}
				}
			}
		}
		return connect.NewResponse(&managementv1.GetSessionResponse{
			Session:        pbVS,
			Active:         true,
			ActiveScene:    activeScene,
			SceneKnown:     sceneKnown,
			LiveCampaignId: guest.CampaignID.String(),
		}), nil
	}

	idle := &managementv1.GetSessionResponse{Active: false}
	latest, err := s.store.GetLatestVoiceSession(ctx, guest.CampaignID)
	if errors.Is(err, storage.ErrNotFound) {
		return connect.NewResponse(idle), nil
	}
	if err != nil {
		return nil, internalErr(s.log, "GetSession: get latest voice session for guest failed", err)
	}
	pbVS := toProtoVoiceSession(latest)
	pbVS.EndReason = ""
	idle.Session = pbVS
	return connect.NewResponse(idle), nil
}

// StartSession launches the voice loop for the active campaign and returns the
// created running session. An optional voice_channel_id picks the channel THIS
// session joins; empty falls back to the guild's Default Voice Channel.
func (s *SessionServer) StartSession(
	ctx context.Context,
	req *connect.Request[managementv1.StartSessionRequest],
) (*connect.Response[managementv1.StartSessionResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}

	// A non-empty pick must at least be snowflake-shaped: an accidental
	// non-id string (a channel NAME, a pasted URL) fails fast here instead of
	// riding into the voice loop's Discord join.
	voiceChannelID := req.Msg.GetVoiceChannelId()
	if voiceChannelID != "" && !isSnowflake(voiceChannelID) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("voice_channel_id must be a Discord channel id"))
	}
	// The picker is the SPA's convenience, not the tenancy boundary (R9): with
	// a shared central Bot token (ADR-0057) any snowflake would be joinable, so
	// an explicit pick must be one of THIS Tenant's linked guild's voice
	// channels — the PostClip posture. Unwired (web-standalone tests) skips.
	if voiceChannelID != "" {
		if err := s.checkVoiceChannelLinked(ctx, voiceChannelID); err != nil {
			return nil, err
		}
	}

	campaign, err := s.startCampaign(ctx)
	// errCampaignArchived wraps ErrNotFound: test it first (#692).
	if errors.Is(err, errCampaignArchived) {
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonCampaignArchived, "campaign is archived")
	}
	if errors.Is(err, storage.ErrNotFound) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("no active campaign to start a session for"))
	}
	if err != nil {
		return nil, internalErr(s.log, "StartSession: resolve active campaign failed", err)
	}

	vs, err := s.mgr.Start(ctx, tenantID, campaign.ID, voiceChannelID)
	if err != nil {
		return nil, s.startError(err)
	}
	return connect.NewResponse(&managementv1.StartSessionResponse{
		Session: toProtoVoiceSession(vs),
	}), nil
}

// liveCampaign reports the CALLER's Tenant live Voice Session campaign id, if any
// — the live-first input to resolveActiveCampaign (#222, #488). It reads the
// per-Tenant [session.Manager.Active] rather than the process-wide single-active
// snapshot, so with N concurrent sessions the live-first pivot uses only this
// operator's own Tenant's session (never a foreign Tenant's).
func (s *SessionServer) liveCampaign(ctx context.Context, tenantID uuid.UUID) (uuid.UUID, bool) {
	vs, active, err := s.mgr.Active(ctx, tenantID)
	if err != nil || !active {
		return uuid.Nil, false
	}
	return vs.CampaignID, true
}

// startCampaign resolves the campaign a web Start binds to, honoring the durable
// /glyphoxa use selection so the web Start button and the slash command agree
// (ADR-0009, #108). It is the shared resolveActiveCampaign policy (live Voice
// Session → durable /glyphoxa use selection → most-recent fallback, #222) — the
// SAME resolution the header, campaign CRUD, and KG wiki scope through. In the
// idle Start/GetSession paths the live step is a no-op (no session runs yet), so
// this resolves the durable selection then the most-recent fallback.
func (s *SessionServer) startCampaign(ctx context.Context) (storage.Campaign, error) {
	tenantID, _ := auth.TenantID(ctx)
	live := func(c context.Context) (uuid.UUID, bool) { return s.liveCampaign(c, tenantID) }
	return resolveActiveCampaign(ctx, live, s.store)
}

// startError maps a manager Start failure onto its Connect status code
// ([voiceStartError]).
func (s *SessionServer) startError(err error) error {
	return voiceStartError(s.log, "StartSession", err)
}

// voiceStartError maps a failed start of the Tenant's voice presence — a Voice
// Session (StartSession) or a Planning Call (StartPlanningCall, ADR-0074),
// which share one presence and one admission — onto a Connect status code: the
// single-presence guards are AlreadyExists, the configuration/mode
// preconditions are FailedPrecondition, anything else is a logged Internal.
// Every classified refusal also carries a stable reason (allowance_error.go)
// the web translates on, since the message is English only (#695). op names
// the RPC in the log lines.
func voiceStartError(log *slog.Logger, op string, err error) error {
	switch {
	case errors.Is(err, session.ErrSessionActive):
		return reasonErr(connect.CodeAlreadyExists, reasonSessionActive, "a voice session is already active")
	case errors.Is(err, session.ErrPlanningCallActive):
		// The Tenant's one voice presence is taken by a Planning Call
		// (ADR-0074): its own reason, so each screen can say which of the two
		// has to end first.
		return reasonErr(connect.CodeAlreadyExists, reasonPlanningCallActive, "a planning call is already running")
	case errors.Is(err, session.ErrDiscordNotConfigured):
		return reasonErr(connect.CodeFailedPrecondition, reasonDiscordNotConfigured,
			"no Discord voice channel resolved — link a Discord server in Configuration, then pick a voice channel")
	case errors.Is(err, session.ErrDiscordTokenMissing):
		return reasonErr(connect.CodeFailedPrecondition, reasonBotTokenMissing, "no Discord bot token is configured")
	case errors.Is(err, session.ErrDiscordTokenUndecryptable):
		// The full decrypt detail stays in the manager/server log; the client gets a
		// static, actionable hint (no underlying error echoed).
		log.Error(op+": saved Discord bot token could not be decrypted", "err", err)
		return reasonErr(connect.CodeFailedPrecondition, reasonBotTokenUndecryptable,
			"the saved Discord bot token could not be decrypted; ensure the server $GLYPHOXA_SECRET is set correctly (ADR-0004)")
	case errors.Is(err, session.ErrVoiceUnavailable), errors.Is(err, session.ErrSplitMode):
		// ErrSplitMode is what a control answers that only the process holding
		// the voice loop can serve: to the caller, voice is not available here.
		return reasonErr(connect.CodeFailedPrecondition, reasonVoiceUnavailable, "voice is not available in this mode")
	case errors.Is(err, session.ErrAllowanceExhausted):
		// ADR-0055 gate (b): a deliberate policy refusal — the same one, with the
		// same reason, every off-session paid surface returns (#658); the
		// Platform Spend Ceiling (#685) keeps its own reason.
		ce, _ := paidRefusal(err)
		return ce
	case errors.Is(err, session.ErrSessionLimit):
		// #488: the process is at its concurrent-session cap
		// (GLYPHOXA_MAX_VOICE_SESSIONS). Distinct, user-visible, and retryable once a
		// running session ends — the ErrAllowanceExhausted ResourceExhausted precedent.
		return reasonErr(connect.CodeResourceExhausted, reasonSessionLimit,
			"the server is already running the maximum number of concurrent voice sessions; try again once one ends")
	case errors.Is(err, session.ErrManagerClosed):
		// The manager is in its terminal closed state (#157): the process is
		// shutting down. Unavailable, so the client retries the restarted process.
		return reasonErr(connect.CodeUnavailable, reasonShuttingDown, "the server is shutting down; try again shortly")
	case errors.Is(err, session.ErrIntentPending):
		// Split mode (#491): the intent was written but no -mode voice worker claimed
		// and drove it live within the Start budget, so IntentControl CANCELLED the
		// pending row before returning. Unavailable, so the operator's retry starts a
		// fresh intent rather than colliding — the worker picks it up on its next poll.
		return reasonErr(connect.CodeUnavailable, reasonWorkerPending, "voice worker has not claimed the session yet; try again shortly")
	case errors.Is(err, session.ErrIntentCancelled):
		// Split mode (#491): the queued start was stopped before any worker claimed
		// it — a distinct cancelled outcome, not a fault and not still-pending.
		return reasonErr(connect.CodeAborted, reasonStartCancelled, "the voice session start was cancelled before it began")
	default:
		return internalErr(log, op+": manager start failed", err)
	}
}

// requireSessionInScope refuses a control call whose Campaign Scope is not the
// Campaign of the Tenant's Voice Session (#692): the Session screen of
// campaign B must never stop, mute, stand in on, puppet, direct, move the
// party of or replay a Highlight into campaign A's session. An
// unscoped (ambient) call is unchanged and costs no extra read. No bound
// session lets the manager answer ErrNoActiveSession itself. The bound
// Campaign is the Tenant's own, so the scope needs no store validation here.
// Its callers are StopSession, SetAgentMute, SetAllMute, SetStandIn, the
// Highlight voice replay, Say, Direct, SetPartyMarker and SpeakRecap; every
// caller is GM-only (guest gate).
func (s *SessionServer) requireSessionInScope(ctx context.Context, tenantID uuid.UUID) error {
	want, ok := auth.RequestedCampaign(ctx)
	if !ok {
		return nil
	}
	bound, has, err := s.mgr.BoundCampaign(ctx, tenantID)
	if err != nil {
		return internalErr(s.log, "session control: read bound campaign failed", err)
	}
	if !has {
		return nil
	}
	if bound != want {
		return reasonErr(connect.CodeFailedPrecondition, reasonNoActiveSession, "no active voice session in this campaign")
	}
	auth.NoteResolvedCampaign(ctx, bound)
	return nil
}

// StopSession cancels the active voice loop and returns the ended session.
func (s *SessionServer) StopSession(
	ctx context.Context,
	_ *connect.Request[managementv1.StopSessionRequest],
) (*connect.Response[managementv1.StopSessionResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.requireSessionInScope(ctx, tenantID); err != nil {
		return nil, err
	}
	vs, err := s.mgr.Stop(ctx, tenantID)
	if errors.Is(err, session.ErrNoActiveSession) {
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonNoActiveSession, "no active voice session")
	}
	if errors.Is(err, session.ErrStopPending) {
		// Split mode (#491): the worker has not confirmed the wind-down within the
		// Stop budget. Unavailable so the operator retries — never a false success
		// carrying a still-'running' row.
		return nil, reasonErr(connect.CodeUnavailable, reasonStopPending, "the voice worker has not confirmed the stop yet; try again shortly")
	}
	if err != nil {
		return nil, internalErr(s.log, "StopSession: manager stop failed", err)
	}
	pbVS := toProtoVoiceSession(vs)
	s.attachSessionMemoryStatusBestEffort(ctx, vs.CampaignID, []*managementv1.VoiceSession{pbVS})
	return connect.NewResponse(&managementv1.StopSessionResponse{
		Session: pbVS,
	}), nil
}

// SetAgentMute mutes or unmutes one voiced Agent of the Active Campaign in the
// live Voice Session (#211). It refuses when no session is active
// (CodeFailedPrecondition) and rejects an agent_id that is not a voiced Agent of
// the active session's campaign — a foreign agent, an unparsable id, or the
// Address-Only Butler (never voiced, ADR-0009/ADR-0024) — with CodeNotFound. The
// Manager validates campaign membership atomically against the SAME session it
// writes, so a session swap can't slip a foreign agent into the new session's set.
func (s *SessionServer) SetAgentMute(
	ctx context.Context,
	req *connect.Request[managementv1.SetAgentMuteRequest],
) (*connect.Response[managementv1.SetAgentMuteResponse], error) {
	notFound := connect.NewError(connect.CodeNotFound, errors.New("no such Agent in the Active Campaign"))
	if _, err := uuid.Parse(req.Msg.GetAgentId()); err != nil {
		return nil, notFound // a non-UUID id names no Agent (session-independent)
	}
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.requireSessionInScope(ctx, tenantID); err != nil {
		return nil, err
	}

	ids, err := s.mgr.SetAgentMute(ctx, tenantID, req.Msg.GetAgentId(), req.Msg.GetMuted())
	switch {
	case errors.Is(err, session.ErrSplitMode):
		return nil, connect.NewError(connect.CodeFailedPrecondition, errSplitMode)
	case errors.Is(err, session.ErrControlPending):
		// #503: split-mode mutes relay through the claim plane; an unconfirmed
		// relay is retryable, never a false success (ADR-0012).
		return nil, connect.NewError(connect.CodeUnavailable, errControlPending)
	case errors.Is(err, session.ErrNoActiveSession):
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("no active voice session"))
	case errors.Is(err, session.ErrAgentNotInCampaign):
		return nil, notFound
	case err != nil:
		return nil, internalErr(s.log, "SetAgentMute: manager mute failed", err)
	}
	return connect.NewResponse(&managementv1.SetAgentMuteResponse{MutedAgentIds: ids}), nil
}

// standInIDs reads the live session's active Stand-in Character ids from the
// store (ADR-0066). A failed read is logged and reports none: the Session
// screen must still load, and the next poll corrects it.
func (s *SessionServer) standInIDs(ctx context.Context, sessionID uuid.UUID) []string {
	ids, err := s.store.SessionStandInIDs(ctx, sessionID)
	if err != nil {
		s.log.Warn("GetSession: read active stand-ins failed", "session_id", sessionID, "err", err)
		return nil
	}
	return mapSlice(ids, uuid.UUID.String)
}

// SetStandIn switches the AI Stand-in for one Character on or off in the live
// Voice Session (ADR-0066) and returns the resulting active set. The Manager
// owns every rail; this handler only names each refusal for the web: an id
// that is no Character of the session's Campaign is CodeNotFound; missing
// consent, voice or readable entry, a name that cannot be an address, and a
// notice that could not be posted are CodeFailedPrecondition with their own
// reason; no live session is CodeFailedPrecondition; an unconfirmed relay is
// CodeUnavailable. The request context is passed through unshortened — the
// Manager refuses an activation it cannot announce in time.
func (s *SessionServer) SetStandIn(
	ctx context.Context,
	req *connect.Request[managementv1.SetStandInRequest],
) (*connect.Response[managementv1.SetStandInResponse], error) {
	notFound := connect.NewError(connect.CodeNotFound, errors.New("no such Character in the Active Campaign"))
	characterID, err := uuid.Parse(req.Msg.GetCharacterId())
	if err != nil {
		return nil, notFound // a non-UUID id names no Character (session-independent)
	}
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.requireSessionInScope(ctx, tenantID); err != nil {
		return nil, err
	}

	// The canonical lower-case form: it is the Stand-in's id on the voice plane.
	ids, err := s.mgr.SetStandIn(ctx, tenantID, characterID.String(), req.Msg.GetActive())
	switch {
	case err == nil:
	case errors.Is(err, session.ErrSplitMode):
		return nil, connect.NewError(connect.CodeFailedPrecondition, errSplitMode)
	case errors.Is(err, session.ErrControlPending):
		return nil, connect.NewError(connect.CodeUnavailable, errControlPending)
	case errors.Is(err, session.ErrNoActiveSession):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonNoActiveSession, "no active voice session")
	case errors.Is(err, session.ErrCharacterNotInCampaign):
		return nil, notFound
	case errors.Is(err, session.ErrStandInNoConsent):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonStandInNoConsent,
			"the player has not allowed a stand-in for this character")
	case errors.Is(err, session.ErrStandInVoiceless):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonStandInVoiceless,
			"pick a stand-in voice for this character first")
	case errors.Is(err, session.ErrStandInNoEntry):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonStandInNoEntry,
			"this character has no wiki entry the stand-in can read — link one, and make sure it is not private")
	case errors.Is(err, session.ErrStandInNameCollision):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonStandInNameCollision,
			"this character's name cannot be told apart from another voice or an everyday word — rename the character")
	case errors.Is(err, session.ErrStandInNoticeFailed):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonStandInNoticeFailed,
			"the stand-in notice could not be posted to the voice channel, so the stand-in was not started")
	default:
		return nil, internalErr(s.log, "SetStandIn: manager stand-in failed", err, "character_id", characterID)
	}
	return connect.NewResponse(&managementv1.SetStandInResponse{StandinCharacterIds: ids}), nil
}

// SetAllMute mutes or unmutes every voiced Agent of the resolved Campaign Scope
// (the Character NPCs; the Address-Only Butler is excluded) in the live Voice
// Session (#211, #692). It refuses when no session is active
// (CodeFailedPrecondition) or when the live session belongs to another campaign.
func (s *SessionServer) SetAllMute(
	ctx context.Context,
	req *connect.Request[managementv1.SetAllMuteRequest],
) (*connect.Response[managementv1.SetAllMuteResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.requireSessionInScope(ctx, tenantID); err != nil {
		return nil, err
	}
	ids, err := s.mgr.SetAllMute(ctx, tenantID, req.Msg.GetMuted())
	if errors.Is(err, session.ErrSplitMode) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errSplitMode)
	}
	if errors.Is(err, session.ErrControlPending) {
		// #503: see SetAgentMute — relayed control unconfirmed, retry.
		return nil, connect.NewError(connect.CodeUnavailable, errControlPending)
	}
	if errors.Is(err, session.ErrNoActiveSession) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("no active voice session"))
	}
	if err != nil {
		return nil, internalErr(s.log, "SetAllMute: manager mute failed", err)
	}
	return connect.NewResponse(&managementv1.SetAllMuteResponse{MutedAgentIds: ids}), nil
}

// SearchTranscriptLines returns the operator's Active Campaign transcript Lines
// matching the query, ranked by relevance (#120). The Campaign is resolved
// server-side — the LIVE Voice Session's campaign first (exactly like GetSession:
// the Session screen renders that session's transcript, so search must scope to
// it, not a durable selection changed mid-session), else the same profile-first
// startCampaign StartSession uses (durable /glyphoxa use selection → most-recent
// fallback). NEVER a client-supplied id, so a search can never cross into another
// campaign's transcript (AC5). It shares ONE query path
// (storage.SearchTranscriptLines) with the `/glyphoxa search` slash command, whose
// resolveActiveCampaign is live-session-first for the same reason (AC4). An
// empty/whitespace query is CodeInvalidArgument; no Active Campaign yields an empty
// result (nothing to search, not an error); a storage failure is CodeInternal. A
// read (NO_SIDE_EFFECTS).
func (s *SessionServer) SearchTranscriptLines(
	ctx context.Context,
	req *connect.Request[managementv1.SearchTranscriptLinesRequest],
) (*connect.Response[managementv1.SearchTranscriptLinesResponse], error) {
	if strings.TrimSpace(req.Msg.GetQuery()) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("query must not be empty"))
	}

	campaignID, ok, err := s.searchCampaign(ctx)
	if err != nil {
		return nil, internalErr(s.log, "SearchTranscriptLines: resolve active campaign failed", err)
	}
	if !ok || auth.GuestLacks(ctx, auth.RightTranscriptsRead) {
		// No Active Campaign: nothing to search yet (never-run state), not an
		// error. A Campaign Guest without transcripts.read is refused by the
		// guest gate before this handler runs; should one arrive anyway, they
		// get no transcript text.
		return connect.NewResponse(&managementv1.SearchTranscriptLinesResponse{}), nil
	}

	lines, err := s.store.SearchTranscriptLines(ctx, campaignID, req.Msg.GetQuery(), searchTranscriptLimit)
	if err != nil {
		return nil, internalErr(s.log, "SearchTranscriptLines: store search failed", err, "campaign_id", campaignID)
	}

	out := mapSlice(lines, toProtoTranscriptLineMatch)
	return connect.NewResponse(&managementv1.SearchTranscriptLinesResponse{Lines: out}), nil
}

// ListSessions returns a keyset-paginated slice of Voice Sessions for the
// resolved Active Campaign, newest-first (started_at DESC, id DESC) (#270, #831).
// It backs the Session screen's past-session picker. The Campaign is resolved
// server-side with the SAME searchCampaign policy SearchTranscriptLines uses.
// No Active Campaign yields an empty list (never-run state, not an error); a
// storage failure is CodeInternal. A read (NO_SIDE_EFFECTS).
func (s *SessionServer) ListSessions(
	ctx context.Context,
	req *connect.Request[managementv1.ListSessionsRequest],
) (*connect.Response[managementv1.ListSessionsResponse], error) {
	pageSize, err := clampPageSize(req.Msg.GetPageSize(), defaultSessionsPageSize, maxSessionsPageSize)
	if err != nil {
		return nil, err
	}
	page := storage.VoiceSessionPage{Limit: pageSize + 1}
	if tok := strings.TrimSpace(req.Msg.GetPageToken()); tok != "" {
		beforeAt, beforeID, derr := decodeTimeIDCursor(tok)
		if derr != nil {
			return nil, derr
		}
		page.BeforeStartedAt = beforeAt
		page.BeforeID = beforeID
	}

	campaignID, ok, err := s.searchCampaign(ctx)
	if err != nil {
		return nil, internalErr(s.log, "ListSessions: resolve active campaign failed", err)
	}
	if !ok {
		// No Active Campaign: nothing to list yet (never-run state), not an error.
		return connect.NewResponse(&managementv1.ListSessionsResponse{}), nil
	}

	sessions, err := s.store.ListVoiceSessionsPage(ctx, campaignID, page)
	if err != nil {
		return nil, internalErr(s.log, "ListSessions: store list failed", err, "campaign_id", campaignID)
	}

	var nextToken string
	if len(sessions) > pageSize {
		sessions = sessions[:pageSize]
		last := sessions[len(sessions)-1]
		nextToken = encodeTimeIDCursor(last.StartedAt, last.ID)
	}

	out := mapSlice(sessions, toProtoVoiceSession)
	// A Campaign Guest gets the session's metadata — when, how long, how it
	// ended — but not WHY it ended (ADR-0065): end_reason is the host's
	// operational detail (raw loop and provider error text, the spend-cap or
	// allowance cause), none of which a Guest Right covers. The status still
	// says whether the session ended or failed. NPC memory management state
	// (memory_chunk_count, memory_forgotten) is likewise GM-only (#902).
	if _, guest := auth.Guest(ctx); guest {
		for _, vs := range out {
			vs.EndReason = ""
		}
	} else if len(sessions) > 0 {
		ids := make([]uuid.UUID, len(sessions))
		for i, vs := range sessions {
			ids[i] = vs.ID
		}
		counts, cerr := s.store.SessionMemoryCounts(ctx, campaignID, ids)
		if cerr != nil {
			return nil, internalErr(s.log, "ListSessions: read session memory counts failed", cerr, "campaign_id", campaignID)
		}
		applySessionMemoryStatus(out, counts)
	}
	return connect.NewResponse(&managementv1.ListSessionsResponse{
		Sessions:      out,
		NextPageToken: nextToken,
	}), nil
}

// ForgetSessionMemory excludes every Transcript Chunk of a past Voice Session
// from NPC and Stand-in Hot Context recall (participated_agent_ids='{}',
// recall_excluded=true) without deleting or modifying transcripts, recaps, or
// human Transcript Search (#902). Strictly GM-only via the guest gate; refuses
// currently running sessions with CodeFailedPrecondition.
func (s *SessionServer) ForgetSessionMemory(
	ctx context.Context,
	req *connect.Request[managementv1.ForgetSessionMemoryRequest],
) (*connect.Response[managementv1.ForgetSessionMemoryResponse], error) {
	sessionID, err := uuid.Parse(req.Msg.GetSessionId())
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session id"))
	}

	campaign, err := s.startCampaign(ctx)
	if errors.Is(err, errCampaignArchived) {
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonCampaignArchived, "campaign is archived")
	}
	if errors.Is(err, storage.ErrNotFound) {
		if _, scoped := auth.RequestedCampaign(ctx); scoped {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("campaign not found"))
		}
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no active campaign"))
	}
	if err != nil {
		return nil, internalErr(s.log, "ForgetSessionMemory: resolve active campaign failed", err, "session_id", sessionID)
	}

	notFound := connect.NewError(connect.CodeNotFound, errors.New("session not found"))
	vs, err := s.store.GetVoiceSession(ctx, sessionID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, notFound
	}
	if err != nil {
		return nil, internalErr(s.log, "ForgetSessionMemory: load voice session failed", err, "session_id", sessionID)
	}
	if vs.CampaignID != campaign.ID {
		return nil, notFound
	}
	if vs.Status == storage.VoiceSessionRunning {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot forget memory of a running voice session"))
	}

	detached, err := s.store.ForgetSessionMemory(ctx, campaign.ID, sessionID)
	if err != nil {
		return nil, internalErr(s.log, "ForgetSessionMemory: forget memory failed", err, "campaign_id", campaign.ID, "session_id", sessionID)
	}

	auth.NoteAuditTarget(ctx, "detached_chunk_count", strconv.FormatInt(detached, 10))
	return connect.NewResponse(&managementv1.ForgetSessionMemoryResponse{
		DetachedChunkCount: int32(detached),
	}), nil
}

// attachSessionMemoryStatusBestEffort populates GM-only memory_chunk_count and
// memory_forgotten on non-nil VoiceSession wire messages, logging and leaving
// them zero on store error so GetSession/StopSession never fail on secondary
// metadata.
func (s *SessionServer) attachSessionMemoryStatusBestEffort(ctx context.Context, campaignID uuid.UUID, out []*managementv1.VoiceSession) {
	ids := make([]uuid.UUID, 0, len(out))
	for _, pb := range out {
		if pb == nil || pb.GetId() == "" {
			continue
		}
		if id, err := uuid.Parse(pb.GetId()); err == nil && id != uuid.Nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}
	counts, err := s.store.SessionMemoryCounts(ctx, campaignID, ids)
	if err != nil {
		s.log.Warn("session: read memory counts failed", "campaign_id", campaignID, "err", err)
		return
	}
	applySessionMemoryStatus(out, counts)
}

// applySessionMemoryStatus writes recallable chunk count and forgotten state
// onto each matching VoiceSession wire message.
func applySessionMemoryStatus(out []*managementv1.VoiceSession, counts map[uuid.UUID]storage.SessionMemoryStatus) {
	if len(counts) == 0 {
		return
	}
	for _, pb := range out {
		if pb == nil {
			continue
		}
		id, err := uuid.Parse(pb.GetId())
		if err != nil {
			continue
		}
		if st, ok := counts[id]; ok {
			pb.MemoryChunkCount = int32(st.RecallableChunks)
			pb.MemoryForgotten = st.Forgotten
		}
	}
}

// GenerateRecap regenerates a Butler-flavoured Recap over the requested Voice
// Sessions (#274, gate #271: never persisted). The Campaign is resolved
// server-side via the SAME searchCampaign policy the reads use (live Voice
// Session first, else the profile-first durable selection / most-recent fallback)
// — no Active Campaign is CodeFailedPrecondition. Every session_id MUST belong to
// that resolved Campaign: an unparsable id, a storage.ErrNotFound, or a session
// whose CampaignID differs is CodeNotFound — the SAME never-leak-existence posture
// as SetAgentMute, so a probe can't learn whether a foreign id exists. Empty
// session_ids is CodeInvalidArgument. Recapping a RUNNING session is allowed: its
// Lines already exist and the snapshot simply grows, so the recap covers the
// transcript as of the call. recap.ErrNoTranscript (nothing to summarize) and
// recap.ErrTranscriptTooLong (a retry can never succeed) are both static
// CodeFailedPrecondition; an exhausted plan allowance is the shared
// CodeResourceExhausted refusal (allowance_error.go); any other engine error is
// logged and returned as a static CodeInternal. An over-cap session_ids count is CodeInvalidArgument (a
// spend guardrail). State-changing (spends money): auth + CSRF guard it.
func (s *SessionServer) GenerateRecap(
	ctx context.Context,
	req *connect.Request[managementv1.GenerateRecapRequest],
) (*connect.Response[managementv1.GenerateRecapResponse], error) {
	rawIDs := req.Msg.GetSessionIds()
	if len(rawIDs) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("at least one session id is required"))
	}
	// Belt-and-braces spend guard (gate #271): the web sends one id; an unreasonable
	// count would fan out that many money-spending LLM calls. Cap it well above any
	// realistic pick.
	if len(rawIDs) > maxRecapSessions {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("too many session ids to recap at once"))
	}

	// A foreign/unknown/unparsable id names no session in the Active Campaign — one
	// static NotFound for all three, so existence is never leaked (mirrors SetAgentMute).
	notFound := connect.NewError(connect.CodeNotFound, errors.New("no such session in the Active Campaign"))

	campaignID, ok, err := s.searchCampaign(ctx)
	if err != nil {
		return nil, internalErr(s.log, "GenerateRecap: resolve active campaign failed", err)
	}
	if !ok {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("no active campaign"))
	}

	sessionIDs := make([]uuid.UUID, 0, len(rawIDs))
	for _, raw := range rawIDs {
		id, perr := uuid.Parse(raw)
		if perr != nil {
			return nil, notFound // a non-UUID id names no session
		}
		vs, gerr := s.store.GetVoiceSession(ctx, id)
		if errors.Is(gerr, storage.ErrNotFound) {
			return nil, notFound
		}
		if gerr != nil {
			return nil, internalErr(s.log, "GenerateRecap: load voice session failed", gerr)
		}
		if vs.CampaignID != campaignID {
			return nil, notFound // cross-campaign id: never leak that it exists
		}
		sessionIDs = append(sessionIDs, id)
	}

	res, err := s.recapper.Recap(ctx, sessionIDs)
	if ce, ok := paidRefusal(err); ok {
		// A recap is an off-session paid call (#658): refused by the seam.
		return nil, ce
	}
	if errors.Is(err, recap.ErrNoTranscript) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("no transcript to summarize"))
	}
	if errors.Is(err, recap.ErrTranscriptTooLong) {
		// Deterministic + operator-meaningful (a retry can never succeed): a precondition,
		// not an internal fault. Name the condition without echoing internals.
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("transcript too long to recap"))
	}
	if err != nil {
		return nil, internalErr(s.log, "GenerateRecap: recap engine failed", err)
	}

	outIDs := make([]string, len(res.SessionIDs))
	for i, id := range res.SessionIDs {
		outIDs[i] = id.String()
	}
	return connect.NewResponse(&managementv1.GenerateRecapResponse{
		Text:       res.Text,
		SessionIds: outIDs,
		Windowed:   res.Windowed,
	}), nil
}

// ResolveActiveCampaign exposes the SessionServer's read-side Active-Campaign
// resolution (searchCampaign: live Voice Session first, else the profile-first
// durable selection) for out-of-band HTTP surfaces that share the posture — the
// Highlight clip byte stream (#308), a plain net/http mount that is not a Connect
// method and so cannot reach searchCampaign directly. ok is false when neither
// resolves (never-run state).
func (s *SessionServer) ResolveActiveCampaign(ctx context.Context) (uuid.UUID, bool, error) {
	return s.searchCampaign(ctx)
}

// searchCampaign resolves the campaign the web transcript search scopes to: the
// live Voice Session's campaign first (the same in-process truth GetSession uses,
// so search scopes to exactly the transcript on screen), otherwise the
// profile-first startCampaign (the operator's durable /glyphoxa use selection, else
// the most-recently-created fallback). ok is false only when neither resolves — a
// never-run state the caller answers with an empty result. A storage error other
// than ErrNotFound is returned.
//
// A Campaign Guest (ADR-0065) never takes the live shortcut: the host Tenant's
// live session may belong to ANOTHER of its Campaigns. startCampaign pins them
// to the guest Campaign (resolveActiveCampaign).
//
// An explicit Campaign Scope (#692) takes the same path: the request named its
// Campaign, so the live session's campaign must not override it. An archived
// scope wraps ErrNotFound and lands in the never-run arm (ok=false).
func (s *SessionServer) searchCampaign(ctx context.Context) (uuid.UUID, bool, error) {
	_, guest := auth.Guest(ctx)
	_, scoped := auth.RequestedCampaign(ctx)
	if guest || scoped {
		campaign, err := s.startCampaign(ctx)
		if errors.Is(err, storage.ErrNotFound) {
			return uuid.Nil, false, nil
		}
		if err != nil {
			return uuid.Nil, false, err
		}
		return campaign.ID, true, nil
	}
	if tenantID, ok := auth.TenantID(ctx); ok {
		if vs, active, err := s.mgr.Active(ctx, tenantID); err == nil && active {
			return vs.CampaignID, true, nil
		}
	}
	campaign, err := s.startCampaign(ctx)
	if errors.Is(err, storage.ErrNotFound) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, err
	}
	return campaign.ID, true, nil
}

// toProtoTranscriptLineMatch maps a storage.TranscriptLine onto the wire search
// hit: the rendered fields plus the owning session + stable line id the web
// deep-links with (#120).
func toProtoTranscriptLineMatch(l storage.TranscriptLine) *managementv1.TranscriptLineMatch {
	return &managementv1.TranscriptLineMatch{
		SessionId: l.VoiceSessionID.String(),
		LineId:    l.LineID,
		Who:       l.Who,
		Tag:       l.Tag,
		Kind:      l.Kind,
		Ts:        timestamppb.New(l.TS),
		Text:      l.Text,
	}
}

// toProtoVoiceSession maps a storage.VoiceSession onto its wire view. A zero
// value (no session) maps to nil so the screen renders the never-run state;
// ended_at is set only once the session has ended, and end_reason carries the
// readable cause of an abnormal end (a fatal "failed" session, #123, or a
// boot-orphaned row, #143) — empty for a clean stop.
func toProtoVoiceSession(v storage.VoiceSession) *managementv1.VoiceSession {
	if v.ID == uuid.Nil {
		return nil
	}
	pb := &managementv1.VoiceSession{
		Id:         v.ID.String(),
		CampaignId: v.CampaignID.String(),
		Status:     string(v.Status),
		StartedAt:  timestamppb.New(v.StartedAt),
		LineCount:  uint32(v.LineCount), //nolint:gosec // line_count is a small non-negative count
	}
	if v.EndedAt != nil {
		pb.EndedAt = timestamppb.New(*v.EndedAt)
	}
	if v.EndReason != nil {
		pb.EndReason = *v.EndReason
	}
	return pb
}

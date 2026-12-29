package storage

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// AgentRole is an Agent's archetype (ADR-0009): the agents table is polymorphic
// over this enum so one orchestrator/address-detection path serves both.
type AgentRole string

const (
	AgentRoleButler    AgentRole = "butler"
	AgentRoleCharacter AgentRole = "character"
)

// Component is a Provider category a Provider Config binds to (ADR-0004).
type Component string

const (
	ComponentLLM        Component = "llm"
	ComponentSTT        Component = "stt"
	ComponentTTS        Component = "tts"
	ComponentEmbeddings Component = "embeddings"
	ComponentS2S        Component = "s2s"
	// ComponentImage is AI image generation (#311, Epic 8, ADR-0004 amendment):
	// the enum value the 00028 migration adds. Gemini is its v1 provider.
	ComponentImage Component = "image"
	// ComponentChatLLM is the tenant-level chat-scoped LLM slot (#592,
	// ADR-0062): the Butler planning chat's resolution ladder reads it between
	// the Butler's own chat slot and the voice 'llm' config, so chat can run a
	// quality-over-latency model without re-pricing the live voice loop. The
	// 00053 migration adds the enum value.
	ComponentChatLLM Component = "chat_llm"
	// ComponentPlanningVoiceLLM is the Tenant's Planning Voice Model choice
	// (ADR-0074): the provider and model a Planning Call's exchanges run, read
	// in front of the Planning chat ladder; no row means "same as the Planning
	// chat". It is a choice only: a row of it never stores a key
	// ([Store.SavePlanningVoiceLLMChoice]), it is not a credential slot of the
	// Configuration screen, and usage is never ledgered under it (a Planning
	// Call's LLM usage is ComponentLLM like every other). The 00069 migration
	// adds the enum value.
	ComponentPlanningVoiceLLM Component = "planning_voice_llm"
)

// Tenant is the top-level isolation boundary.
type Tenant struct {
	ID   uuid.UUID
	Name string
	// SpendCapSoftUSD / SpendCapHardUSD are the two independently opt-in per-Tenant
	// spend caps (#130, ADR-0046): nil = that cap is off. They gate a Voice Session's
	// estimated spend (an approximate figure, never a billed amount).
	SpendCapSoftUSD *float64
	SpendCapHardUSD *float64
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// SpendCaps is the get/set DTO for a Tenant's two spend caps (#130, ADR-0046),
// each nil when that cap is unset. It is the storage-layer value the session
// Manager maps onto its meter and the RPC round-trips; keeping it distinct from
// spend.Caps keeps storage free of a spend-package import.
type SpendCaps struct {
	SoftUSD *float64
	HardUSD *float64
}

// Campaign is a persistent TTRPG game owned by a Tenant and GM'd by one Member.
type Campaign struct {
	ID       uuid.UUID
	TenantID uuid.UUID
	// GMMemberID references a Member (Member Role 'gm'). The members table is
	// task #6, so this is a bare nullable UUID for now (SEAM #6).
	GMMemberID uuid.NullUUID
	Name       string
	System     string
	Language   string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	// ArchivedAt is when the campaign was archived (#269), or nil when active.
	// Archived campaigns are excluded from ListCampaigns, the /glyphoxa use
	// autocomplete, and the GetActiveCampaign most-recent fallback, and cannot back
	// a Voice Session.
	ArchivedAt *time.Time
	// TapeArmed is the GM opt-in that arms the rollover tape for this Campaign's
	// Voice Sessions (#306, ADR-0051; default false, capture hard-disabled without
	// it).
	TapeArmed bool
	// HighlightBar / HighlightConfirmWindows tune the Session-Highlights detector
	// for this Campaign (#632 follow-up): the minimum classifier score (0-10) a
	// window must reach, and the consecutive at-or-above-bar windows that confirm
	// a moment into a clip. 0 means "engine default" (8.0 / 2) — the value flows
	// verbatim into highlight.Config, whose withDefaults treats non-positive as
	// unset. Appended LAST in campaignColumns/scanCampaign (column-order coupling),
	// so any new column follows them in both places.
	HighlightBar            float64
	HighlightConfirmWindows int
	// RecapStyle is optional GM-written free-text guidance shaping the tone,
	// framing, and format of this Campaign's session Recaps. Empty means the
	// default Butler recap style. Appended LAST in campaignColumns/scanCampaign.
	RecapStyle string
	// ThemeID is the optional Tenant Theme bound to this Campaign (ADR-0076,
	// migration 00080). NULL means no Campaign override (fall back to the
	// user's personal default or arcane-dark). Appended LAST in
	// campaignColumns/scanCampaign.
	ThemeID uuid.NullUUID
	// SceneDiscordChannelID is the optional Discord text channel snowflake
	// where switching a live Voice Session to a Scene with a backdrop image
	// automatically posts the scene announcement (ADR-0072 amendment,
	// migration 00082). Empty disables automatic posting. Appended LAST in
	// campaignColumns/scanCampaign.
	SceneDiscordChannelID string
}

// ProviderConfig is a Tenant-scoped, encrypted BYOK credential record binding a
// Component to a Provider (ADR-0004). Credentials are write-only after save;
// CredentialsCiphertext is AES-GCM, and only Last4 is plaintext for display.
type ProviderConfig struct {
	ID                    uuid.UUID
	TenantID              uuid.UUID
	Component             Component
	Provider              string
	Model                 string
	CredentialsCiphertext []byte
	CredentialsLast4      string
	// IsActive marks the Tenant's explicitly chosen active voice-LLM row
	// (component = 'llm', #712). Enforced unique per (tenant_id, component)
	// WHERE is_active = true (migration 00074). Always false on non-LLM
	// components.
	IsActive  bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

// KeylessLast4 is the credentials_last4 of a Provider Config that stores NO key
// of its own: the key resolution reads it as "use another key". This is the
// one definition; llmbuild.EnvPlaceholderLast4 and the rpc package's name for
// it are aliases of it (storage cannot import either). A keyless chat choice
// ([Store.SaveChatLLMChoice]) carries it, and so does every Planning Voice
// Model choice ([Store.SavePlanningVoiceLLMChoice]).
const KeylessLast4 = "env"

// ChatLLMChoice is the input to [Store.SaveChatLLMChoice]: the Tenant's
// Planning chat model choice (ADR-0062 amendment 2026-11-22), stored as its
// single chat_llm Provider Config.
type ChatLLMChoice struct {
	TenantID uuid.UUID
	// Provider is the chosen LLM provider. Any chat_llm row of the Tenant on
	// another provider is removed in the same transaction.
	Provider string
	// Model is the chosen model; "" means the provider's chat default.
	Model string
	// Ciphertext and Last4 are a chat-only key to store on the row. An empty
	// Ciphertext stores no key: an existing row keeps the credential it has, a
	// new row is created keyless ([KeylessLast4]).
	Ciphertext []byte
	Last4      string
	// KeepKey makes a key-less save an UPDATE of a row that holds a saved key:
	// when the row is missing or keyless the save fails with [ErrNotFound] and
	// writes nothing. Set when the caller validated the model against that
	// row's own key. Ignored when Ciphertext is set.
	KeepKey bool
}

// DeploymentConfig is the single-operator Discord integration the Configuration
// screen edits (#68): the deployment Bot token — a write-only secret, sealed at
// rest like a Provider Config — plus the non-secret Guild / Voice channel IDs.
// The Bot is deployment-shared (one token regardless of Tenant, CONTEXT.md), so
// this is distinct from the per-Component, Tenant-scoped provider_config
// (ADR-0004); it is keyed by tenant_id only for the MVP single operator
// (ADR-0039). DiscordBotTokenCiphertext is empty until a token is saved.
type DeploymentConfig struct {
	TenantID                  uuid.UUID
	DiscordBotTokenCiphertext []byte
	DiscordBotTokenLast4      string
	GuildID                   string
	// GuildName is the linked server's display name as read when it was
	// linked (migration 00061); "" when unknown or no server is linked.
	GuildName      string
	VoiceChannelID string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// VoiceSessionStatus is a Voice Session's lifecycle state (#72). A session is
// 'running' from Start until Stop (or loop exit), then 'ended' — or 'failed' when
// a fatal, non-retryable gateway rejection ended it (#123).
type VoiceSessionStatus string

const (
	VoiceSessionRunning VoiceSessionStatus = "running"
	VoiceSessionEnded   VoiceSessionStatus = "ended"
	// VoiceSessionFailed is the terminal state of a session whose Discord gateway
	// connection failed FATALLY — a non-retryable rejection (invalid Bot token,
	// disallowed intents, gateway reject) the reconnect loop stopped on rather than
	// backing off forever (#123). The row's end_reason carries the readable cause.
	// Like 'ended' it is terminal (never revived), but records that the session
	// never served — distinct from a clean stop.
	VoiceSessionFailed VoiceSessionStatus = "failed"
)

// VoiceSessionReasonOrphaned is the end_reason stamped by the boot-time
// reconciliation (#143): the row was still 'running' but no live loop owned it
// (crash / kill -9 / a failed end-write), so startup closed it. A NULL
// end_reason means the session ended through the normal Stop / loop-exit path.
const VoiceSessionReasonOrphaned = "orphaned: reconciled at startup"

// VoiceSession is one run of the live voice loop — the Bot's presence in one
// Discord voice channel, bound to a Campaign (CONTEXT.md "Voice Session", #72).
// EndedAt is nil while running; LineCount records transcript lines produced (0
// for this stage — the live feed is #73). EndReason is nil for a clean end, and
// set when the boot reconciliation closed an orphaned row (#143) or a fatal
// gateway rejection ended the session as 'failed' (#123, the readable cause).
type VoiceSession struct {
	ID                 uuid.UUID
	CampaignID         uuid.UUID
	StartedAt          time.Time
	EndedAt            *time.Time
	Status             VoiceSessionStatus
	LineCount          int
	EndReason          *string
	CandidatesPurgedAt *time.Time
}

// VoiceSessionIntentStatus is a Voice Session Intent's lifecycle state (#491,
// ADR-0057 (b)): the claim-plane row a web-tier Start writes and a -mode voice
// worker claims. 'pending' → 'claimed' (a worker took it) → 'live' (its loop is
// up) → 'done' (clean end) / 'failed' (loop fault) / 'dead' (the worker's
// heartbeat went stale — no takeover, ADR-0006). The three non-terminal states
// share the one-live-per-tenant partial UNIQUE index.
type VoiceSessionIntentStatus string

const (
	// VoiceIntentPending: written by Start, not yet claimed by any worker.
	VoiceIntentPending VoiceSessionIntentStatus = "pending"
	// VoiceIntentClaimed: a worker won the FOR UPDATE SKIP LOCKED claim and stamped
	// its instance_id; its loop is starting but not yet live.
	VoiceIntentClaimed VoiceSessionIntentStatus = "claimed"
	// VoiceIntentLive: the worker's voice loop is up and the voice_sessions row is
	// bound; the worker heartbeats while in this state.
	VoiceIntentLive VoiceSessionIntentStatus = "live"
	// VoiceIntentDone: terminal clean end (Stop honored, or the loop self-exited).
	VoiceIntentDone VoiceSessionIntentStatus = "done"
	// VoiceIntentDead: terminal — the owning worker's heartbeat went stale, so the
	// reaper marked it dead. No mid-session takeover (ADR-0006/0057 (e)): the Tenant
	// restarts; the session is NEVER handed to another Voice Instance.
	VoiceIntentDead VoiceSessionIntentStatus = "dead"
	// VoiceIntentFailed: terminal — the claiming worker could not run the session
	// (e.g. the Manager refused it), last_error carries the readable cause.
	VoiceIntentFailed VoiceSessionIntentStatus = "failed"
	// VoiceIntentOffered: a Planning Call start written by the web tier and not
	// yet claimed (ADR-0074). Only a row of kind planning has it. It is outside
	// the one-live-per-tenant index and in no predicate of a release that does
	// not know Planning Calls on the claim plane, so an offer holds nothing and
	// such a binary cannot claim it.
	VoiceIntentOffered VoiceSessionIntentStatus = "offered"
)

// VoiceIntentKind says what a claim-plane row asks a Voice Instance to host
// (ADR-0057): a Voice Session or a Planning Call (ADR-0074). The two share the
// table because they share the Tenant's one voice presence.
type VoiceIntentKind string

const (
	// VoiceIntentKindSession: a Voice Session. The column default, so every row
	// written by a binary that does not name the column is one.
	VoiceIntentKindSession VoiceIntentKind = "session"
	// VoiceIntentKindPlanning: a Planning Call. Such a row moves offered →
	// claimed → done / failed / dead and never backwards. It is never 'pending'
	// or 'live' and never bound to a voice_sessions row (a CHECK enforces all
	// three), which is what keeps any binary from running it as a Voice Session.
	VoiceIntentKindPlanning VoiceIntentKind = "planning"
)

// The two ages a Planning Call offer is judged by, both on the database clock.
// The claim window is the shorter one, so a Voice Instance never claims an
// offer the web tier is about to give up on.
const (
	// PlanningCallOfferClaimWindow: a Voice Instance claims only offers younger
	// than this.
	PlanningCallOfferClaimWindow = 15 * time.Second
	// PlanningCallOfferTTL: an offer older than this has expired. It is no
	// longer reported as a call, no longer counts for the Campaign guard or
	// against a Voice Session start, and is marked failed by the next sweep.
	PlanningCallOfferTTL = 20 * time.Second
)

// VoiceSessionIntent is one row of the voice-session claim plane (#491): a
// tenant-keyed intent a web Start writes and a -mode voice worker claims, runs,
// and heartbeats. VoiceSessionID is set once the worker goes live; ClaimedAt /
// HeartbeatAt / EndedAt track the claim lifecycle; LastError carries a fault's
// readable cause. Mirrors the storage.Job shape (ADR-0049).
type VoiceSessionIntent struct {
	ID         uuid.UUID
	TenantID   uuid.UUID
	CampaignID uuid.UUID
	// VoiceChannelID is the voice channel the start explicitly picked ('' = use
	// the guild's Default Voice Channel); the claiming worker passes it through
	// to Manager.Start.
	VoiceChannelID string
	Status         VoiceSessionIntentStatus
	InstanceID     string
	VoiceSessionID uuid.NullUUID
	StopRequested  bool
	LastError      string
	CreatedAt      time.Time
	ClaimedAt      *time.Time
	HeartbeatAt    *time.Time
	EndedAt        *time.Time

	// Kind is what the row asks for: a Voice Session or a Planning Call.
	Kind VoiceIntentKind
	// The fields below belong to a row of kind planning (ADR-0074) and are
	// their zero values on a session row.

	// ThreadID is the Planning Thread the call answers.
	ThreadID uuid.NullUUID
	// OpenToAll: everyone in the voice channel is heard, not only the Game
	// Master.
	OpenToAll bool
	// CallState is "" until the hosting Voice Instance reported the call
	// started, then the call's state as that instance mirrors it (connecting,
	// waiting, live). On a terminal row a non-empty value says the call had
	// started, and LastError is then its end reason and not a start refusal.
	CallState string
	// CallActivity is what the Butler is doing (idle, thinking, answering),
	// mirrored with CallState; "" before the call started.
	CallActivity string
}

// Agent is an AI-controlled persona — Butler or Character NPC (ADR-0009).
type Agent struct {
	ID         uuid.UUID
	CampaignID uuid.UUID
	Role       AgentRole
	Name       string
	// Title is the Agent's role subtitle shown in the editor (e.g. "Gruff
	// innkeeper"); free text, may be empty.
	Title string
	// Persona: markdown personality/backstory/speech style.
	Persona string
	// Voice (ADR-0022/0023): TTS provider + voice-id config, stored as JSONB.
	Voice json.RawMessage
	// VoiceProviderConfigID is the TTS Provider Config backing this Agent's Voice.
	VoiceProviderConfigID uuid.NullUUID
	// LLMProviderConfigID is the LLM Provider Config this Agent reasons with.
	// May be null; resolving a tenant default when null is a #6 concern (the
	// schema has no is_default marker yet, so no fallback is wired here).
	LLMProviderConfigID uuid.NullUUID
	// ChatLLMProviderConfigID is the Butler's chat-scoped LLM slot (ADR-0062):
	// the planning chat resolves it FIRST, so upgrading chat quality never
	// touches the voice loop's LLMProviderConfigID. May be null (the ladder
	// falls back to the tenant 'chat_llm' then 'llm' Provider Config). Written
	// by no editor surface in v1 — UpdateAgent deliberately leaves the column
	// alone, mirroring how it preserves fields the editor never sees.
	ChatLLMProviderConfigID uuid.NullUUID
	// AddressOnly: reachable only by explicit name/alias (ADR-0024). Butler true.
	AddressOnly bool
	// SpeakerColor is a server-assigned palette SLOT (not a colour value): the web
	// tier maps it onto its speaker palette so each roster member renders in a
	// stable hue across reloads (#71). Assigned round-robin per Campaign on
	// Character insert; the Butler keeps slot 0.
	SpeakerColor int
	Aliases      []string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// ToolGrant is an Agent's persisted permission to invoke one named Tool
// (ADR-0029) — the DB shape of the in-memory Grant the live loop hydrates into a
// GrantSet (#113). Config is the optional per-grant scope/config (jsonb): nil
// when the grant carries no narrowing (dice), a scope blob for a Tool granted
// differently per Agent. It reaches the Tool handler at execution time and is
// enforced there, never by the LLM.
type ToolGrant struct {
	ID       uuid.UUID
	AgentID  uuid.UUID
	ToolName string
	// Surface is which Agent surface the grant arms (#592, ADR-0062): chat
	// Tool Grants are separate rows beside the voice grants, so granting the
	// Butler a chat tool never widens what it may call in voice (ADR-0029).
	Surface   GrantSurface
	Config    json.RawMessage
	CreatedAt time.Time
	UpdatedAt time.Time
}

// GrantSurface is the Agent surface a Tool Grant arms (#592, ADR-0062): the
// live voice loop and the Butler planning chat hydrate DISJOINT grant rows, so
// the two surfaces cannot leak tools into each other.
type GrantSurface string

const (
	// GrantSurfaceVoice arms the live voice loop — the pre-0062 meaning of
	// every grant row, and the column default.
	GrantSurfaceVoice GrantSurface = "voice"
	// GrantSurfaceChat arms the Butler planning chat's tool belt (ADR-0062).
	GrantSurfaceChat GrantSurface = "chat"
)

// User is a human operator authenticated via Discord OAuth (ADR-0016). The
// Discord snowflake is the stable identity key; Name/Avatar are display-only and
// refreshed from Discord on each login.
type User struct {
	ID            uuid.UUID
	DiscordUserID string
	Name          string
	// Avatar is an absolute image URL (or empty).
	Avatar    string
	Role      string
	CreatedAt time.Time
	UpdatedAt time.Time
	// SuspendedAt, when non-nil, marks the user locked out under the
	// open-Admission-Mode revocation mechanism (ADR-0055).
	SuspendedAt *time.Time
	// AUPAcceptedAt records when the user last acknowledged the
	// Nutzungsbedingungen + Datenschutzerklärung at an open-mode OAuth start
	// (#518). nil for allowlist-mode logins (not gated) and pre-column
	// accounts. Appended LAST — userColumns/scanUser are column-order-coupled.
	AUPAcceptedAt *time.Time
	// DefaultThemeID is the user's personal default Theme (ADR-0076, migration
	// 00080): empty = unset (falls back to arcane-dark), built-in ID
	// ("arcane-dark" / "arcane-light"), or a custom Theme UUID belonging to
	// the user's own Tenant. Appended LAST — userColumns/scanUser are
	// column-order-coupled.
	DefaultThemeID string
}

// Session is a server-side login session (ADR-0016): the row is the authority
// for the opaque random secret carried in the glyphoxa_session cookie. Token is
// that secret's SHA-256 digest (base64url) — the plaintext is never stored, so a
// DB read yields no replayable credential. ExpiresAt gates validity; deleting
// the row revokes instantly.
type Session struct {
	ID         uuid.UUID
	UserID     uuid.UUID
	Token      string
	CreatedAt  time.Time
	LastSeenAt time.Time
	ExpiresAt  time.Time
	IP         string
	UA         string
}

// LoadedAgent is an Agent with its bound Provider Configs resolved — the bundle
// the orchestrator needs to bring an Agent to life (Persona, Voice, LLM/TTS
// configs). Either config may be nil if the Agent has none bound.
type LoadedAgent struct {
	Agent     Agent
	LLMConfig *ProviderConfig
	TTSConfig *ProviderConfig
}

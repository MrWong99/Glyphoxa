// Package session holds the in-process SessionManager that drives the live voice
// loop from the web tier (ADR-0039): the Session screen's Start/Stop call into a
// Manager that launches the wirenpc loop, holds its cancel func, and records the
// run in the voice_sessions table. A single-active-session guard prevents
// overlap. There is no loopback RPC or multi-replica backplane — `all` mode runs
// the loop in the same process (ADR-0005/0039); the deferred voice.v1 control
// service is explicitly NOT built here.
package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/idleclose"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/recap"
	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/tape"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// endTimeout bounds the ended_at write after the loop exits, so a Stop / shutdown
// can't hang on a slow DB while the run context is already cancelled.
const endTimeout = 5 * time.Second

// usageFlushInterval is how often a RUNNING session's Usage Ledger is flushed to
// the usage_ledger table (#660). It bounds what a crash, OOM kill or node
// restart can lose to one interval of usage, and it is the lag with which the
// plan-allowance gate and the planning chat see a live session's spend.
const usageFlushInterval = 60 * time.Second

// Sentinel errors the RPC layer maps onto Connect status codes.
var (
	// ErrSessionActive is returned by Start when THIS Tenant already has a running
	// session — the per-Tenant single-active guard (AC2, #488): a Tenant is capped
	// at one live Voice Session, so a second Start for the same Tenant (even for a
	// different Campaign) collides. Mapped to CodeAlreadyExists.
	ErrSessionActive = errors.New("session: a voice session is already active")
	// ErrSessionLimit is returned by Start when the process is already running its
	// configured maximum of concurrent Voice Sessions (Deps.MaxSessions, #488): a
	// distinct, user-visible refusal separate from the per-Tenant ErrSessionActive.
	// Mapped to CodeResourceExhausted (the ErrAllowanceExhausted precedent).
	ErrSessionLimit = errors.New("session: the process concurrent voice session limit is reached")
	// ErrNoActiveSession is returned by Stop when nothing is running. Mapped to
	// CodeFailedPrecondition.
	ErrNoActiveSession = errors.New("session: no active voice session")
	// ErrDiscordNotConfigured is returned by Start when the saved deployment
	// config has no guild/voice channel (#72). Mapped to CodeFailedPrecondition.
	ErrDiscordNotConfigured = errors.New("session: Discord guild/channel not configured")
	// ErrVoiceUnavailable is returned by Start when this process does not drive
	// voice (web-only mode, ADR-0039). Mapped to CodeFailedPrecondition.
	ErrVoiceUnavailable = errors.New("session: voice is not available in this mode")
	// ErrDiscordTokenMissing is returned by Start when neither a saved deployment
	// Bot token nor a DISCORD_BOT_TOKEN env token is available (#87). Mapped to
	// CodeFailedPrecondition, mirroring ErrDiscordNotConfigured.
	ErrDiscordTokenMissing = errors.New("session: no Discord bot token configured")
	// ErrManagerClosed is returned by Start after Shutdown: the Manager is in its
	// terminal closed state and refuses new work (#157) — no store write, no loop.
	// Mapped to CodeUnavailable.
	ErrManagerClosed = errors.New("session: the session manager is shut down")
	// ErrAllowanceExhausted is returned by Start when the Tenant's plan carries a
	// monthly usage allowance (ADR-0055 gate (b)) and the month-to-date estimate
	// has already spent it. Mapped to CodeResourceExhausted. A deliberate policy
	// refusal, not a fault — and an estimate, never billing truth (ADR-0046).
	ErrAllowanceExhausted = errors.New("session: the plan's monthly usage allowance is exhausted")
	// ErrPlatformBudgetExhausted is returned by Start when the deployment's
	// monthly Platform Spend Ceiling (#685) is reached. It wraps BOTH
	// ErrAllowanceExhausted and spend.ErrPlatformCeiling, and is the very value
	// the start fail-code table decodes to, so a split-mode refusal satisfies
	// the same errors.Is checks as an all-mode one.
	ErrPlatformBudgetExhausted = fmt.Errorf("%w: %w", ErrAllowanceExhausted, spend.ErrPlatformCeiling)
	// ErrDiscordTokenUndecryptable is returned by Start when a real saved Bot token
	// cannot be decrypted — booted without $GLYPHOXA_SECRET (nil cipher) or a
	// ciphertext the cipher won't open (#87). The underlying actionable detail is
	// wrapped in the chain. Mapped to CodeFailedPrecondition (a self-host
	// misconfig), not an opaque Internal.
	ErrDiscordTokenUndecryptable = errors.New("session: saved Discord bot token could not be decrypted")
	// ErrAgentNotInCampaign is returned by SetAgentMute when the target agent_id is
	// not a VOICED Agent of the active session's Campaign (#211) — a foreign agent,
	// an unknown id, or the Address-Only Butler, which is never voiced and so cannot
	// be muted (ADR-0009/ADR-0024). Validated atomically against the SAME session the
	// mute writes to, so a session swap can't sneak a foreign agent into the new
	// session's mute set. Mapped to CodeNotFound.
	ErrAgentNotInCampaign = errors.New("session: no such Agent in the Active Campaign")
	// ErrSceneNotFound is returned by SetScene when the scene id is not a Scene
	// of the live session's Campaign (ADR-0072). Mapped to CodeNotFound.
	ErrSceneNotFound = errors.New("session: no such Scene in the session's Campaign")
	// ErrTapeDisabled is returned by ClipHighlight when the Campaign's Rollover
	// Tape (or Highlights pipeline) is not armed for the running session (#694).
	ErrTapeDisabled = errors.New("session: rollover tape is disabled for this campaign")
	// ErrNoConsentedAudio is returned by ClipHighlight when the requested
	// Rollover Tape window contains no consented Speaker or agent audio (#694).
	ErrNoConsentedAudio = errors.New("session: no consented audio in the requested clip window")

	// ErrIntentPending is returned by IntentControl.Start when the claim plane wrote
	// the intent but no -mode voice worker claimed and drove it live within the Start
	// budget (#491, split mode): the session is queued, not failed. The RPC layer
	// maps it to CodeUnavailable ("voice worker has not claimed the session yet") so
	// the operator retries.
	ErrIntentPending = errors.New("session: voice worker has not claimed the session yet")
	// ErrIntentCancelled is returned by IntentControl.Start when the intent it was
	// waiting on went to a terminal 'done' WITHOUT ever going live (#491 review item
	// 7): a stop landed on the still-pending row, so the start was cancelled — a
	// distinct outcome from ErrIntentPending (still queued). The RPC maps it to
	// CodeAborted so the operator sees "start was cancelled", not "not claimed yet".
	ErrIntentCancelled = errors.New("session: the voice session start was cancelled before a worker claimed it")
	// ErrStopPending is returned by IntentControl.Stop when the owning worker did not
	// confirm the wind-down within the Stop budget (#491 review item 7): the session
	// may still be running, so it is surfaced as an error (→ CodeUnavailable, retry)
	// rather than a false success carrying a still-'running' row.
	ErrStopPending = errors.New("session: the voice worker has not confirmed the stop yet")
	// ErrSplitMode is returned by an IntentControl method only the in-process
	// Manager can serve and that has no relay to the hosting worker (#491): today
	// the Highlight replay. In a split (-mode web + -mode voice) deployment the web
	// tier holds no live session state, so such a method degrades rather than
	// lies; mute, say, direct, the voiced Recap and Stand-in relay instead (#503).
	// The RPC layer maps it to CodeFailedPrecondition ("not available in a split
	// deployment").
	ErrSplitMode = errors.New("session: not available in a split deployment")

	// ErrButlerVoiceless is returned by SpeakAsButler when the Active Campaign's
	// Butler has no synthesizable Voice (empty VoiceID — the default auto-Butler is
	// voiceless). Voicing it would publish a KindButler transcript line that never
	// produces audio (elevenlabs.Synthesize rejects an empty VoiceID), so the caller
	// degrades to text instead of claiming a phantom voicing (ADR-0012, #365).
	ErrButlerVoiceless = errors.New("session: the Butler has no voice to speak with")
)

// Store is the narrow storage surface the Manager needs: the saved Discord
// guild/channel (deployment config), the voice_sessions lifecycle writes, and
// the boot-time orphan reconciliation (#143). *storage.Store satisfies it;
// tests use a fake.
type Store interface {
	GetDeploymentConfig(ctx context.Context, tenantID uuid.UUID) (storage.DeploymentConfig, error)
	CreateVoiceSession(ctx context.Context, campaignID uuid.UUID) (storage.VoiceSession, error)
	// CloseVoiceSession writes the terminal row: 'ended' (NULL reason) for a clean
	// stop, or 'failed' + the readable reason for a fatal gateway rejection (#123).
	// One write preserves the #143 end-write atomicity.
	CloseVoiceSession(ctx context.Context, id uuid.UUID, status storage.VoiceSessionStatus, lineCount int, endReason *string) (storage.VoiceSession, error)
	ReconcileOrphanedVoiceSessions(ctx context.Context) (int64, error)
	// ListAgents returns the Active Campaign's full roster (Butler + Character
	// NPCs). The mute subsystem (#211) narrows it to the voiced Character NPCs via
	// voicedAgents — the Butler is voiced now (ADR-0009 #299 amendment) but stays
	// Address-Only and is not a mute target (mute is matcher-owned and
	// Character-only).
	ListAgents(ctx context.Context, campaignID uuid.UUID) ([]storage.Agent, error)
	// GetTenantSpendCaps returns the Tenant's soft/hard spend caps (#130, ADR-0046),
	// snapshot at Start to build the session's spend meter. ErrNotFound (no tenant
	// row) is treated as no caps configured — today's behavior.
	GetTenantSpendCaps(ctx context.Context, tenantID uuid.UUID) (storage.SpendCaps, error)
}

// defaultVoiceChannelSetter is the optional storage surface used to persist the
// first started voice channel as the guild's Default Voice Channel when none is
// saved yet. *storage.Store satisfies it; unit-test fakes that do not exercise
// auto-defaulting need not implement it.
type defaultVoiceChannelSetter interface {
	SaveDefaultVoiceChannelIfEmpty(ctx context.Context, tenantID uuid.UUID, guildID, voiceChannelID string) (bool, error)
}

var _ defaultVoiceChannelSetter = (*storage.Store)(nil)

// UsageWriter persists a session's accumulated Usage Ledger rows, every
// usageFlushInterval while the session runs (#660) and once more at loop exit
// (ADR-0054). It is a SEPARATE optional seam from [Store] — a deployment that
// wires no UsageWriter (voice-standalone, tests) records no durable usage, and
// nothing else changes. [*storage.Store] satisfies it (AddUsage).
type UsageWriter interface {
	AddUsage(ctx context.Context, rows []storage.UsageRow) error
}

// CampaignTenantSink learns which Tenant owns a Campaign ([Deps.SpeakerTenants]).
type CampaignTenantSink interface {
	SetCampaignTenant(campaignID, tenantID uuid.UUID)
}

// ceilingRefusalReporter is optionally implemented by AllowanceChecker
// (spend.PlanAllowance) to log once per month and count ceiling refusals (#780).
type ceilingRefusalReporter interface {
	RecordCeilingRefusal(monthUSD float64)
}

func reportCeilingRefusal(a AllowanceChecker, state spend.AllowanceState) {
	if r, ok := a.(ceilingRefusalReporter); ok {
		r.RecordCeilingRefusal(state.PlatformMonthUSD)
	}
}

// AllowanceChecker snapshots a tenant's monthly plan allowance at Start
// (ADR-0055 gate (b)). [spend.PlanAllowance] satisfies it; nil = no gate.
type AllowanceChecker interface {
	AllowanceState(ctx context.Context, tenantID uuid.UUID) (spend.AllowanceState, error)
}

// TranscriptFinalizer drains the live transcript's writer queue for a session and
// returns the authoritative persisted line_count (#74, ADR-0040). The Manager
// calls it on Stop / loop exit BEFORE CloseVoiceSession so the recorded count
// matches the persisted rows. *transcript.Relay satisfies it; defined here (not
// imported) so the manager does NOT depend on the relay — the relay already
// resolves each event's session via its Sessions seam (a [Registry], #487), and
// the reverse import would cycle. nil (not wired / persistence off) leaves
// line_count at the in-memory default.
type TranscriptFinalizer interface {
	Finalize(ctx context.Context, id uuid.UUID) (int, error)
}

// Highlighter is the Session Highlights persistence pipeline (#308, Epic 8): the
// Manager Begins it at Start (binding the session's owning ids) and receives back
// the PER-SESSION [highlight.Sink] it wires as that session's cfg.Highlights (#488),
// so N concurrent sessions each feed their own binding; the Manager Finalizes it at
// loop exit BY SESSION ID (scheduling the 7-day candidate purge) — beside
// transcript.Finalize, at EVERY exit path. *highlight.Saver satisfies it. Defined
// here (not imported as a concrete type) to keep the seam narrow; nil (highlights
// off, or a web-only Manager that drives no voice) makes Begin/Finalize no-ops.
type Highlighter interface {
	Begin(voiceSessionID, campaignID, tenantID uuid.UUID) highlight.Sink
	Finalize(ctx context.Context, voiceSessionID uuid.UUID) error
}

// ChunkFinalizer closes a session's open Transcript Chunk on Stop / loop exit
// (#104, ADR-0011): a lone trailing utterance is flushed ONLY here, at session
// end. *transcript.Chunker satisfies it; defined here (not imported) so the
// manager does NOT depend on the transcript package — the chunker already depends
// resolves each event's session via its Sessions seam (a [Registry], #487), and
// the reverse import would cycle (mirrors TranscriptFinalizer). nil (no chunking /
// voice-standalone) is a no-op.
type ChunkFinalizer interface {
	FlushSession(ctx context.Context, sessionID uuid.UUID) error
}

// ClientSource resolves a Tenant's standing Discord client from the per-tenant
// client registry (#489): every manager-started Voice Session borrows the client
// keyed by that Tenant's resolved Bot token, so a session start touches only its
// own Tenant's client (never the global-latest singleton). *presence.Clients
// satisfies it. nil (web-only, or voice standalone) leaves cfg.Client on the base
// config's provider — for the standalone bench path that dials its own client.
type ClientSource interface {
	ClientForTenant(ctx context.Context, tenantID uuid.UUID) (*bot.Client, error)
}

// LoopRunner runs the live voice loop until ctx is cancelled. Production wraps
// wirenpc.RunFromDB (which loads the campaign roster and resolves the
// credential-bridge keys, #69) bound to the app pool + cipher; tests inject a
// fake so no Discord/Postgres is touched. The Manager builds the cfg, sourcing
// guild/channel from the saved deployment config (#72).
type LoopRunner func(ctx context.Context, cfg wirenpc.Config) error

// activeSession is the Manager's record of the one running session: the cancel
// func that unwinds its loop, the voice_sessions row, and a done channel closed
// once the loop has exited and the ended_at write has landed (or failed —
// endErr carries that failure so Stop reports it instead of a stale success,
// #143 Defect A). session/endErr are written before close(done) and read only
// after <-done, so done is the synchronization point.
type activeSession struct {
	campaignID uuid.UUID
	tenantID   uuid.UUID
	// channelID is the voice channel this session actually joined (the explicit
	// Start pick or the Default Voice Channel it fell back to) — the read behind
	// ActiveVoiceChannelID, so channel-scoped consumers (the Players panel member
	// list) follow the session rather than the stored default.
	channelID string
	// sessionID is session.ID, fixed at Start. runLoop rewrites session when the
	// row closes, so the Stand-in watch and ops — which run beside the loop — read
	// the id from here.
	sessionID uuid.UUID
	session   storage.VoiceSession
	endErr    error
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	// panicReason is set atomically (first-panic-wins) by this session's
	// safego.Scope.OnPanic callback before cancelling runCtx (#828), so runLoop
	// closes the voice_sessions row as 'failed' with the panic detail without
	// taking Manager.mu on the panicking goroutine.
	panicReason atomic.Pointer[string]
	// bus is this session's OWN voiceevent.Bus (#487): the session-local reactors
	// (orchestrator, barge, mute/tape wiring, detector, observe StageSubscriber)
	// subscribe here, and every Manager control publish for this session
	// (softCap/hardCap, SayAs, mute, replay) lands here rather than on the process
	// bus. stopForward detaches the [voiceevent.Forward] bridge that republishes
	// this bus onto the process bus stamped with the session id; it is called once
	// at loop exit. Both are nil only for a session built before its bus (never in
	// practice — set in Start before the loop launches).
	bus         *voiceevent.Bus
	stopForward func()
	// ended is set true under Manager.mu the instant the loop returns — BEFORE the
	// finalizers Close the projections — so Lookup/Resolve/PublishToCampaign and
	// hardCapTrip all treat the session as gone during the multi-second end window,
	// closing the #487 resurrection race. Distinct from m.active clearing (which
	// happens only after the terminal DB write).
	ended bool
	// muted is the volatile, session-local per-Agent mute set (#211), keyed by
	// AgentID. Fresh-empty per Start, so every new Voice Session begins with all
	// Agents unmuted (AC5) — there is NO DB column and NO migration; the set dies
	// with the session. Guarded by Manager.mu.
	muted map[string]struct{}
	// scene is the live Scene (ADR-0072): a snapshot taken at the switch, nil
	// while no Scene is active (every NPC present, the state every session
	// starts in). offScene is the voiced Character NPCs it leaves out, a layer
	// separate from muted that [Manager.Muted] ORs in. Both die with the
	// session. Guarded by Manager.mu.
	scene    *ActiveScene
	offScene map[string]struct{}

	// directives is the volatile, session-local GM-directive set (ADR-0059),
	// keyed by AgentID: the private /direct steering notes the Replier folds into
	// one Agent's volatile Hot Context tail. Like muted it is fresh-empty per
	// Start and dies with the session — no DB column, no migration; a directive
	// never outlives the Voice Session it was whispered into. Guarded by
	// Manager.mu.
	directives map[string]*directiveState

	// standIns is the volatile, session-local set of active Stand-ins (ADR-0066),
	// keyed by Character id — the Stand-in's id on the voice plane. Fresh-empty
	// per Start and gone with the session; the voice_session_standin rows are its
	// read model for other processes. Guarded by Manager.mu.
	standIns map[string]wirenpc.StandIn
	// standInDrops counts, per Character id, how often its Stand-in was taken out
	// of standIns. A switch-on compares the count from when it was issued with the
	// one it finds at its turn, so a drop that overtook it wins
	// ([LiveSession.SetStandIn]). Guarded by Manager.mu.
	standInDrops map[string]uint64
	// standInStale records that a read-model row delete failed, so the reconcile
	// watch keeps reading until the row is gone even with no Stand-in left.
	// Guarded by Manager.mu.
	standInStale bool
	// standInFailedReads counts the reconcile passes in a row that could not
	// read the consent behind the live Stand-ins. At standInMaxFailedReads the
	// pass withdraws them: consent fails closed. Guarded by Manager.mu.
	standInFailedReads int
	// rosterNames are the routing names (names and aliases) of the Agents the
	// voice loop's Matcher holds, as the loop reported them when it loaded its
	// roster ([wirenpc.Config.OnRosterLoaded]). nil until then. The roster is a
	// session-start snapshot, so these — not the Agent rows — are what a Stand-in's
	// name must not collide with on the voice plane. Guarded by Manager.mu.
	rosterNames []string
	// stopStandInWatch ends the session's Stand-in watch (the STTFinal
	// subscription and the reconcile ticker). Set in Start before the loop
	// launches; runLoop calls it once the loop returns.
	stopStandInWatch func()

	// meter is the session's spend meter (#130, ADR-0046), non-nil only when the
	// Tenant configured at least one cap at Start. It is the cfg.Gate and rides the
	// teed StageMetrics, and backs Manager.Spend(). Dies with the session.
	meter *spend.Meter
	// ledger is the session's durable Usage Ledger sink (ADR-0054), non-nil only
	// when the Manager was wired a UsageWriter. It rides the teed StageMetrics
	// beside the meter (attribution only, never a gate) and is flushed into the
	// usage_ledger table every usageFlushInterval while the loop runs (#660) and
	// at loop exit.
	ledger *billing.Ledger
	// idle is this session's enrollment in the Voice Instance's Idle Close watchdog
	// (ADR-0061), non-nil only when the Manager was wired a Guard whose Policy arms
	// a check. The voice loop marks it on every processed audio frame, the GM
	// puppeteering ops mark it at their request seams, and the watchdog closes the
	// session through [Manager.policyEnd] once it breaches. runLoop releases it.
	idle *idleclose.Session
	// tape, highlightState, and highlightSink back manual GM `/clip [seconds]`
	// snapshots (#694). tape and highlightState are bound by wirenpc.RunFromDB via
	// cfg.BindTape when the Campaign's Rollover Tape is armed, and unbound on exit.
	// Guarded by Manager.mu.
	tape           *tape.Tape
	highlightState *highlight.SessionState
	highlightSink  highlight.Sink
	// recorder is this session's GM-controlled Ogg/Opus audio recorder
	// (ADR-0081), non-nil when BlobStore and RecordingStore are wired. Bound
	// onto cfg.Recorder before loop launch and finalized in runLoop teardown.
	recorder *recording.Recorder
	// consentDisclosed tracks whether Consent/Revoke buttons have already been
	// posted to Discord during this Voice Session (either at session start for
	// a tape-armed Campaign or on an earlier StartRecording).
	consentDisclosed atomic.Bool
	// postRecordingDisclosure is bound per Discord reconnect cycle via
	// cfg.OnRecordingDisclosure (nil outside an active cycle). Guarded by
	// Manager.mu.
	postRecordingDisclosure func(context.Context) error
	// recPubMu and stoppedRecordings deduplicate RecordingStateChanged{Active: false}
	// between explicit StopRecording and Recorder.WithOnStateChanged.
	recPubMu          sync.Mutex
	stoppedRecordings map[uuid.UUID]struct{}
	// endReasonOverride records a deliberate policy end_reason for a session that
	// ended cleanly (status 'ended') rather than by a fault — set by the hard-cap
	// trip before it cancels the run ctx (#130). runLoop reads it under Manager.mu
	// and stamps it onto the clean-close write. Empty for an ordinary stop.
	endReasonOverride string

	// pubMu serializes the whole write-set→publish-MuteChanged sequence across THIS
	// session's mute ops (#211), so two overlapping ops (a per-Agent toggle racing a
	// mute-all) can never publish events in the reverse order of their set writes —
	// which would let a stale event de-sync the wirenpc matcher from the
	// authoritative set. It lives PER SESSION (#488): #487 kept one global pubMu on
	// the Manager, but with N concurrent sessions the ordering guarantee is
	// per-session (each session has its own bus + mute set), so splitting it here
	// keeps two tenants' mute bursts from needlessly serializing against each other.
	// Ordered AFTER Manager.mu: an op takes pubMu, then Manager.mu for the set write,
	// drops Manager.mu, publishes while still holding pubMu, then drops pubMu.
	pubMu sync.Mutex
	// sceneAnnounceCancel cancels any in-flight asynchronous Discord Scene
	// backdrop post for this session (ADR-0072 amendment). Guarded by pubMu.
	sceneAnnounceCancel context.CancelFunc

	// standInMu serializes the SLOW work of THIS session's Stand-in ops — an
	// activation holds it from its checks through the notice to the event; a
	// deactivation and a reconcile pass across their row deletes and notices —
	// so rows and notices never interleave. It is held across database and
	// Discord round trips, which is why no roster drop waits for it — not the
	// GM's, not the player's first word, not a withdrawal the reconcile pass
	// found: that part runs under standInPubMu alone. Independent of pubMu
	// (a notice post must not hold up a mute). Ordered BEFORE standInPubMu and
	// Manager.mu.
	standInMu sync.Mutex
	// standInPubMu makes one Stand-in set write and its StandInChanged publish a
	// single step (the pubMu pattern, #211), so two overlapping ops can never
	// publish their events in the reverse order of their set writes. Held only
	// across the in-process publish, never across I/O. Ordered AFTER standInMu
	// and BEFORE Manager.mu.
	standInPubMu sync.Mutex
}

// spendHardReason is the end_reason a hard-cap-ended session records: an 'ended'
// row (a deliberate policy stop, ADR-0046 — NOT 'failed', which is reserved for
// faults) carrying WHY it stopped. Prefix 'spend_cap_hard' mirrors the classified
// prefixes #123 uses so the Session screen renders a readable cause.
const spendHardReason = "spend_cap_hard: estimated spend crossed the hard cap"

// allowanceHardReason is spendHardReason's sibling for a session ended because
// the PLAN's monthly allowance ran out mid-session (ADR-0055 gate (b)) rather
// than a tenant-set cap — a distinct prefix so operators can tell the two
// policy stops apart.
const allowanceHardReason = "allowance_exhausted: estimated spend crossed the plan's monthly allowance"

// ceilingHardReason is the end_reason when the deployment's Platform Spend
// Ceiling (#685), not the plan allowance, was the tighter bound that ended
// the session.
const ceilingHardReason = "platform_budget_exhausted: estimated spend crossed the deployment's monthly platform ceiling"

// Manager owns up to MaxSessions concurrent live Voice Sessions, at most one per
// Tenant (the per-Tenant single-active guard, #488). It is safe for concurrent use.
type Manager struct {
	store           Store
	run             LoopRunner
	base            wirenpc.Config      // Token (env fallback)/Logger/Metrics template; Guild/Channel come from saved config. Immutable after NewManager (#448), so lock-free reads (e.g. base.Bus) are safe.
	cipher          *crypto.Cipher      // decrypts the saved deployment Bot token (#87); nil without $GLYPHOXA_SECRET
	transcript      TranscriptFinalizer // finalizes persisted lines on Stop (#74); nil keeps line_count at 0
	chunker         ChunkFinalizer      // closes the open Transcript Chunk on Stop (#104); nil = no chunking
	highlights      Highlighter         // persists Session Highlights + schedules purge on Stop (#308); nil = highlights off
	blobStore       blob.Store          // encrypted blob store for per-session audio recordings (ADR-0081); nil = recordings off
	recordingStore  RecordingStore      // recording + consent persistence surface (auto-detected from store when nil)
	recordingTTL    time.Duration       // retention TTL for saved audio recordings (default recording.DefaultTTL)
	recorderOptions []recording.RecorderOption
	usage           UsageWriter      // persists the Usage Ledger at loop exit (ADR-0054); nil = no durable usage
	allowance       AllowanceChecker // the Start-time plan-allowance gate (ADR-0055 gate (b)); nil = no gate
	clients         ClientSource     // resolves the Tenant's standing Discord client per session (#489); nil = base provider
	// appearances enqueues the end-of-session KG appearance index (#545); nil off.
	appearances AppearanceIndexer
	// journals enqueues the end-of-session Session Journal (ADR-0066); nil off.
	journals JournalScheduler
	// standIns and standInNotice back the Stand-in track (ADR-0066). Either one
	// nil refuses every activation: a Stand-in is never live without its notice.
	standIns      StandInStore
	standInNotice StandInNotifier
	// scenes loads the Scene a live switch snapshots (ADR-0072); nil refuses
	// every switch to a Scene with ErrSceneNotFound.
	scenes SceneStore
	// sceneAnnouncer posts Scene backdrop announcements to Discord on live
	// switches (ADR-0072 amendment); nil disables auto-posting.
	sceneAnnouncer SceneAnnouncer
	// standInReconcileEvery is how often a session re-reads its Stand-in rows;
	// standInReconcileInterval in prod, shrunk in tests.
	standInReconcileEvery time.Duration
	// gmSpeakerForTenant overlays cfg.GMSpeaker per Start with the session's Tenant
	// (#490); nil leaves the base deployment-wide gate.
	gmSpeakerForTenant func(tenantID uuid.UUID, discordUserID string) bool
	// speakerNameForCampaign overlays cfg.SpeakerName per Start with the session's
	// Campaign (#488): agent.Config.SpeakerName carries no ctx, so a base closure
	// shared by N sessions would resolve every one against a single-active global
	// read. The Manager rebinds it here per session, pinning THIS session's Campaign.
	// nil leaves the base cfg.SpeakerName untouched (voice-standalone / test).
	speakerNameForCampaign func(campaignID uuid.UUID, speakerID string) string
	speakerTenants         CampaignTenantSink // told each session's Campaign→Tenant at Start; nil = not wired
	// idleGuard is the Voice Instance's Idle Close watchdog (ADR-0061); nil off.
	// Every Start enrolls its session in it and runLoop releases the enrollment.
	idleGuard  *idleclose.Guard
	log        *slog.Logger
	enabled    bool          // false in web-only mode: Start is rejected (ADR-0039)
	endTimeout time.Duration // per-step end budget (Finalize, end-write); endTimeout in prod, shrunk in tests
	// usageFlushEvery is the in-session Usage Ledger flush interval (#660);
	// usageFlushInterval in prod, shrunk in tests.
	usageFlushEvery time.Duration
	// maxSessions is the process-wide cap on concurrent live Voice Sessions
	// (Deps.MaxSessions, #488, ADR-0057's per-process K): a Start when
	// len(active) == maxSessions is refused with ErrSessionLimit. Always >= 1
	// (NewManager clamps a 0/negative Deps value to 1 — today's single-session
	// default, byte-identical behaviour).
	maxSessions int

	mu     sync.Mutex
	active map[uuid.UUID]*activeSession // keyed by tenantID; at most maxSessions entries
	// reservations holds the Tenants with a Start in its I/O phase (#488 review item
	// 3): Start reserves a slot under mu, RELEASES mu for the store round-trips
	// (deployment config, token, caps, allowance, CreateVoiceSession), then re-takes
	// mu only to commit — so one Tenant's slow Start never freezes Muted()/Lookup/
	// Active/Stop for the others. A reservation counts toward both guards (a reserving
	// Tenant collides ErrSessionActive; a reservation fills a cap slot), so the
	// per-Tenant-single and cap-K invariants hold even while the I/O is unlocked.
	reservations map[uuid.UUID]struct{}
	closed       bool // terminal: set by Shutdown; Start refuses with ErrManagerClosed (#157)

	// planningRun runs the voice loop of a Planning Call (ADR-0074); nil = this
	// Manager starts none. The calls themselves live in planning.go.
	planningRun PlanningRunner
	// planningGM is the Game Master predicate of a Planning Call; nil refuses
	// every call that is not open to all. See [Deps.PlanningSpeakerForTenant].
	planningGM func(tenantID uuid.UUID, discordUserID string) bool
	// planning holds the running Planning Calls, keyed by tenantID like active: a
	// Tenant has one voice presence, so it is in at most one of the two maps, and
	// both count toward maxSessions. Guarded by mu.
	planning map[uuid.UUID]*planningCall
	// lastPlanning remembers each Tenant's last ended Planning Call for
	// planningTombstoneTTL, so the web can still say why it ended. Guarded by mu.
	lastPlanning map[uuid.UUID]PlanningCall
	// externalPlanning optionally checks whether a Tenant currently holds a
	// non-Discord Planning Call (e.g. a browser WebSocket Planning Call,
	// ADR-0079) so Manager.Start and Manager.StartPlanningCall uphold the
	// one-voice-presence invariant even when invoked from Discord slash
	// commands. Must never call back into Manager. Guarded by mu.
	externalPlanning func(tenantID uuid.UUID) bool
}

// SetExternalPlanningActive registers a non-blocking predicate reporting
// whether tenantID currently holds a browser-hosted Planning Call (ADR-0079).
// Called once at boot before serving.
func (m *Manager) SetExternalPlanningActive(fn func(tenantID uuid.UUID) bool) {
	m.mu.Lock()
	m.externalPlanning = fn
	m.mu.Unlock()
}

// AppearanceIndexer schedules the Knowledge Graph appearance index for an ended
// Voice Session (#545, ADR-0008 amendment). main.go wires it over the durable job
// enqueuer, so the matching work happens on the job runner and never on a voice
// turn — the session-end path only enqueues.
type AppearanceIndexer interface {
	IndexSession(ctx context.Context, sessionID uuid.UUID) error
}

// Deps are the Manager's construction-time collaborator seams (#448): the six
// formerly post-construction setters folded into one struct, so "wired before
// the first Start" is structural — the Manager (and its base voice config) is
// immutable after NewManager returns — instead of comment-enforced call
// ordering in the composition root. Every field is optional; the zero value is
// a Manager with every collaborator off (the voice-standalone / test posture).
//
// Several collaborators themselves need to resolve the session behind a bus event
// (or the single-active read) — the old Manager ↔ projector construction cycle
// that forced the setters. The cycle breaks at its true seam: they depend only on
// a narrow [Sessions] interface, so they are constructed FIRST against a
// [Registry], and each Manager registers itself in it here at construction (#487).
type Deps struct {
	// Transcript is the finalizer that drains the live transcript's writer queue on
	// Stop / loop exit and returns the authoritative persisted line_count (#74,
	// ADR-0040). nil (not wired / persistence off) keeps line_count at the
	// in-memory default.
	Transcript TranscriptFinalizer
	// Chunker closes the session's open Transcript Chunk on Stop / loop exit
	// (#104, ADR-0011). nil = no chunking (voice-standalone, same posture as line
	// persistence).
	Chunker ChunkFinalizer
	// Highlights is the Session Highlights persistence pipeline (#308): the
	// Manager Begins/Finalizes it per session, and the SAME value flows onto the
	// base voice config as cfg.Highlights (the detector's Sink) every session
	// copies. nil = highlights off (the detector, if any, gets a nil Sink).
	Highlights Highlighter
	// Memory is the NPC memory recaller wired onto the base voice config every
	// manager-started session copies (#122): it flows through Start → RunFromDB →
	// connectAndServe → buildConversation into each NPC's Agent loop. nil (an
	// unavailable embeddings/DB path) leaves recall off (AC6).
	Memory agent.MemoryRecaller
	// Facts is the NPC KG-facts recaller wired onto the base voice config (#126),
	// filling the reserved Hot Context KG-facts slot per turn. nil leaves facts
	// off (the prompt stays byte-identical).
	Facts agent.FactsRecaller
	// Appearances enqueues the end-of-session Knowledge Graph appearance index (see
	// [AppearanceIndexer])
	// (#545). nil disables indexing entirely — the wiki simply has no "where was
	// this mentioned" list, which is what every deployment had before this slice.
	Appearances AppearanceIndexer
	// Location is the party-location recaller wired onto the base voice config
	// (#540, ADR-0060), filling the location slot of the VOLATILE Hot Context tail
	// per turn. nil leaves the clause off entirely — which is what the prompt looked
	// like before the Party Marker existed, so a deployment without it is unchanged
	// rather than broken.
	Location agent.LocationRecaller
	// Tools are the built-in knowledge Tools' backing sources wired onto the base
	// voice config (#296): the adapters behind transcript_search, kg_query, the
	// remember_knowledge proposal writer and the recap Tool, flowing through
	// buildConversation → tool.BuiltinRegistry. The zero value leaves the Tools
	// registered but unavailable at Execute (the prompt/loop still behave, the
	// model just gets an "unavailable" tool result).
	Tools tool.Deps
	// WebSearchAvailable reports whether the Butler's web search could run for a
	// Tenant (ADR-0071), wired onto the base voice config beside Tools: each
	// session start asks it once and offers web_search to the Butler only on
	// true. [*websearch.Service.Available] satisfies it. It is a func, not the
	// Service, so this package does not import internal/websearch, which reads
	// the session Identity from here. nil = never offered.
	WebSearchAvailable func(ctx context.Context, tenantID uuid.UUID) bool
	// Usage, when non-nil, persists each session's accumulated Usage Ledger rows
	// at loop exit (ADR-0054): per-Tenant durable usage for SaaS cost attribution.
	// [*storage.Store] satisfies it. nil = no durable usage (voice-standalone /
	// test posture), byte-for-byte today's behavior.
	Usage UsageWriter
	// Allowance, when non-nil, is the monthly plan-allowance gate (ADR-0055 gate
	// (b)) consulted at Start: an exhausted allowance refuses the start
	// (ErrAllowanceExhausted) and a remaining one tightens the session's hard
	// cap, riding the ADR-0046 meter wholesale. The composition root wires
	// [spend.PlanAllowance] only in `open` Admission Mode; nil (allowlist /
	// self-host / voice-standalone) is a no-op — byte-for-byte today's behavior.
	Allowance AllowanceChecker
	// Registry, when non-nil, is the process-wide index the new Manager registers
	// itself in (#487, replacing the single-bind View): process-wide bus consumers
	// Resolve this Manager's live session by the SessionID stamped on each event,
	// and control surfaces PublishToCampaign into it. Registration is additive and
	// never panics, so any number of Managers (concurrent Voice Sessions) coexist.
	Registry *Registry
	// Clients, when non-nil, is the per-tenant Discord client registry (#489):
	// every manager-started session borrows the standing client keyed by the
	// session's Tenant's resolved Bot token, so a start touches only that Tenant's
	// client. nil (web-only / voice standalone) leaves cfg.Client on the base
	// config's provider.
	Clients ClientSource
	// GMSpeakerForTenant, when non-nil, is the per-Tenant GM-address verdict wired
	// to auth.GMIdentity.IsGMInTenant (#490): Start overlays cfg.GMSpeaker with a
	// closure that pins THIS session's Tenant, so the Butler voice-address gate
	// scopes GM standing to the session's Tenant (a Tenant A operator is not GM in a
	// Tenant B session). nil (voice-standalone / test / web-only) leaves the base
	// cfg.GMSpeaker untouched.
	GMSpeakerForTenant func(tenantID uuid.UUID, discordUserID string) bool
	// SpeakerNameForCampaign, when non-nil, is the per-Campaign Speaker-Lane display
	// resolver (#488): Start overlays cfg.SpeakerName with a closure pinning THIS
	// session's Campaign, so N concurrent sessions each attribute user lines against
	// their OWN roster instead of a single-active global read. nil leaves the base
	// cfg.SpeakerName untouched (voice-standalone / test / web-only).
	SpeakerNameForCampaign func(campaignID uuid.UUID, speakerID string) string
	// SpeakerTenants, when non-nil, is told which Tenant owns each session's
	// Campaign at Start, before the loop runs. *speaker.Resolver satisfies it: the
	// transcript's GM label is scoped to that Tenant, and announcing it here means
	// the label is right from the session's first line instead of after the
	// resolver's own asynchronous lookup.
	SpeakerTenants CampaignTenantSink
	// MaxSessions is the process-wide cap on concurrent live Voice Sessions (#488,
	// ADR-0057's per-process K): a Start beyond it is refused ErrSessionLimit. The
	// zero value (unset) means 1 — today's single-session default, byte-identical
	// behaviour; the composition root reads GLYPHOXA_MAX_VOICE_SESSIONS into it.
	MaxSessions int
	// IdleGuard, when non-nil, is the Voice Instance's Idle Close watchdog
	// (ADR-0061): Start enrolls every session it launches, wires the loop's audio
	// activity mark onto the per-session config copy, and the watchdog ends a
	// session that breaches the Policy through the same endReasonOverride + cancel
	// mechanism the ADR-0046 hard cap uses. nil (or a Guard whose Policy arms no
	// check) leaves every session unenrolled and the voice loop untapped —
	// byte-for-byte the pre-Idle-Close behaviour.
	IdleGuard *idleclose.Guard
	// StandIns is the storage behind the Stand-in track (ADR-0066), and
	// StandInNotice posts its channel notices. Both are needed to switch a
	// Stand-in on; with either nil every activation is refused
	// ErrStandInNoticeFailed, because a Stand-in must never speak unannounced.
	StandIns      StandInStore
	StandInNotice StandInNotifier
	// StandInMemory and StandInFacts are the Stand-in's recallers, wired onto the
	// base voice config every session copies: memory scoped to the exchanges the
	// Character's player took part in, and the Character's own profile and
	// journal. nil leaves the Stand-in without that context.
	StandInMemory func(discordUserID string) agent.MemoryRecaller
	StandInFacts  agent.FactsRecaller
	// Journals enqueues the Session Journal at session end (see
	// [JournalScheduler]). nil writes no journal.
	Journals JournalScheduler
	// Scenes loads the Scene a live switch snapshots (ADR-0072).
	// [*storage.Store] satisfies it. nil refuses every switch to a Scene with
	// ErrSceneNotFound; ending a Scene still works.
	Scenes SceneStore
	// SceneAnnouncer posts spoiler-free Scene backdrop announcements to the
	// Campaign's configured Discord text channel on live Scene switches
	// (ADR-0072 amendment). nil disables automatic Discord posting.
	SceneAnnouncer SceneAnnouncer
	// PlanningRun runs the voice loop of a Planning Call (ADR-0074): the
	// [LoopRunner] of that second kind of voice presence. nil leaves the Manager
	// without Planning Calls: StartPlanningCall refuses with ErrVoiceUnavailable
	// and PlanningAvailable reports false.
	PlanningRun PlanningRunner
	// PlanningSpeakerForTenant is the Game Master predicate of a Planning Call
	// (ADR-0074), wired to auth.GMIdentity.IsOperatorOfTenant: the Tenant's own
	// operator and nobody else. It is deliberately not GMSpeakerForTenant, which
	// also admits the Platform Admins in every Tenant: a call writes what it
	// hears into the Tenant's planning notes and lets the speaker drive the
	// Butler's full tool belt. Only Planning Calls read it; a Voice Session's
	// Butler gate stays GMSpeakerForTenant. nil refuses every call that is not
	// open to all with ErrVoiceUnavailable (there is no wider gate to fall back
	// to), and withholds the Scene tools from every exchange of an open one.
	PlanningSpeakerForTenant func(tenantID uuid.UUID, discordUserID string) bool
	// BlobStore is the encrypted blob store backing per-session Ogg/Opus audio
	// recordings (ADR-0081). When non-nil (and a RecordingStore is available,
	// either explicitly via RecordingStore or by type-asserting store), each
	// started Voice Session constructs a *recording.Recorder and attaches it to
	// wirenpc.Config. nil disables audio recordings.
	BlobStore blob.Store
	// RecordingTTL is how long saved Voice Session audio recordings are kept
	// before automatic expiry (GLYPHOXA_RECORDING_TTL). <= 0 uses
	// [recording.DefaultTTL] (7 days).
	RecordingTTL time.Duration
	// RecordingStore overrides the recording + consent store for session audio
	// recordings. When nil, NewManager uses store automatically if it satisfies
	// [RecordingStore] (*storage.Store does).
	RecordingStore RecordingStore
	// RecorderOptions are optional [recording.RecorderOption] hooks passed when
	// constructing each session's *recording.Recorder (used in tests to inject
	// deterministic Opus codecs).
	RecorderOptions []recording.RecorderOption
}

// NewManager wraps the store, loop runner, base config and collaborator deps in
// a Manager. base carries the env-fallback Discord token, logger and metrics
// recorders; Start overlays the saved guild/channel onto a copy and resolves
// the Bot token (the saved deployment token decrypted via cipher, else the base
// env token — #87). cipher may be nil (boot without $GLYPHOXA_SECRET): the
// env-fallback path still works, but a real saved token then fails Start with a
// clear precondition (ErrDiscordTokenUndecryptable). enabled is false in
// web-only mode, where the process does not drive voice (Start fails
// ErrVoiceUnavailable).
//
// The Manager and its base config are immutable once NewManager returns (#448):
// every collaborator arrives via deps, so nothing needs a lock to read base and
// no wiring can land after the first Start.
func NewManager(store Store, run LoopRunner, base wirenpc.Config, cipher *crypto.Cipher, log *slog.Logger, enabled bool, deps Deps) *Manager {
	if log == nil {
		log = slog.Default()
	}
	maxSessions := max(deps.MaxSessions, 1) // unset / invalid ⇒ today's single-session default (byte-identical)
	recTTL := deps.RecordingTTL
	if recTTL <= 0 {
		recTTL = recording.DefaultTTL
	}
	recStore := deps.RecordingStore
	if recStore == nil {
		if rs, ok := store.(RecordingStore); ok {
			recStore = rs
		}
	}
	m := &Manager{
		store:                  store,
		run:                    run,
		base:                   base,
		cipher:                 cipher,
		transcript:             deps.Transcript,
		chunker:                deps.Chunker,
		highlights:             deps.Highlights,
		blobStore:              deps.BlobStore,
		recordingStore:         recStore,
		recordingTTL:           recTTL,
		recorderOptions:        slices.Clone(deps.RecorderOptions),
		usage:                  deps.Usage,
		allowance:              deps.Allowance,
		clients:                deps.Clients,
		gmSpeakerForTenant:     deps.GMSpeakerForTenant,
		speakerNameForCampaign: deps.SpeakerNameForCampaign,
		speakerTenants:         deps.SpeakerTenants,
		idleGuard:              deps.IdleGuard,
		journals:               deps.Journals,
		standIns:               deps.StandIns,
		standInNotice:          deps.StandInNotice,
		scenes:                 deps.Scenes,
		sceneAnnouncer:         deps.SceneAnnouncer,
		standInReconcileEvery:  standInReconcileInterval,
		log:                    log,
		enabled:                enabled,
		endTimeout:             endTimeout,
		usageFlushEvery:        usageFlushInterval,
		maxSessions:            maxSessions,
		active:                 map[uuid.UUID]*activeSession{},
		reservations:           map[uuid.UUID]struct{}{},
		planningRun:            deps.PlanningRun,
		planningGM:             deps.PlanningSpeakerForTenant,
		planning:               map[uuid.UUID]*planningCall{},
		lastPlanning:           map[uuid.UUID]PlanningCall{},
	}
	// The Manager IS the live mute view (#211): it owns the session-local mute set,
	// so wire it as the base voice config's MuteView. Every session Start copies
	// base, so each session's Conversation reads this Manager's set.
	m.base.Mutes = m
	// The Manager IS the live directive recaller too (ADR-0059, the same
	// structural pattern): it owns the session-local /direct state, so every
	// session's Repliers pull the active GM directive from here per turn.
	m.base.Directives = m
	m.base.Memory = deps.Memory
	m.base.Facts = deps.Facts
	// The location slot carries the scene clause of the live Scene (ADR-0072)
	// ahead of the Party Marker clause.
	m.base.Location = sceneLocation{m: m, marker: deps.Location}
	m.appearances = deps.Appearances
	// The Manager IS the live Stand-in view (ADR-0066, the MuteView pattern): it
	// owns the session-local set the roster is reconciled to.
	m.base.StandIns = m
	m.base.StandInMemory = deps.StandInMemory
	m.base.StandInFacts = deps.StandInFacts
	m.base.ToolDeps = deps.Tools
	m.base.WebSearchAvailable = deps.WebSearchAvailable
	// cfg.Highlights is NO LONGER wired on the base config (#488): with N concurrent
	// sessions the detector Sink must be per-session, so Start sets cfg.Highlights to
	// the session-bound Sink that Highlighter.Begin returns instead of a single
	// shared value.
	if deps.Registry != nil {
		deps.Registry.register(m)
	}
	return m
}

// ReconcileOrphans closes voice_sessions rows still marked 'running' that no
// live loop owns (#143). Called once at boot, before any session can start: at
// that point NO loop is live, so every 'running' row is an orphan — stranded by
// a crash (kill -9 / OOM) or a failed end-write — and is marked ended with the
// distinguishing storage.VoiceSessionReasonOrphaned. A web-only Manager
// (enabled=false) never owns rows and skips: another process may be driving
// voice against the same DB.
func (m *Manager) ReconcileOrphans(ctx context.Context) error {
	if !m.enabled {
		return nil
	}
	n, err := m.store.ReconcileOrphanedVoiceSessions(ctx)
	if err != nil {
		return fmt.Errorf("session: reconcile orphaned voice sessions: %w", err)
	}
	if n > 0 {
		m.log.Warn("closed orphaned voice sessions left 'running' by a previous run", "count", n)
	}
	return nil
}

// Start launches the live voice loop for a campaign and records a running
// voice_sessions row. It sources the Discord guild from the saved deployment
// config (#72); the joined voice channel is the caller's explicit
// voiceChannelID when non-empty, else the guild's stored Default Voice Channel
// (deployment_config.voice_channel_id) — neither resolving is
// ErrDiscordNotConfigured. It rejects a second concurrent start
// (ErrSessionActive) and returns the created row. The loop runs on a background
// context the Manager cancels on Stop / Shutdown — it deliberately outlives the
// request ctx.
func (m *Manager) Start(ctx context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string) (storage.VoiceSession, error) {
	if !m.enabled {
		return storage.VoiceSession{}, ErrVoiceUnavailable
	}

	// Reserve a slot under mu, then RELEASE mu for the store I/O below (#488 review
	// item 3): holding mu across the deployment/token/caps/allowance/CreateVoiceSession
	// round-trips would freeze Muted() (the voice hot path), Lookup (every bus event),
	// Active and Stop for EVERY other Tenant behind one Tenant's slow store. The
	// reservation counts toward both guards, so the per-Tenant-single and cap-K
	// invariants hold even while the I/O runs unlocked.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return storage.VoiceSession{}, ErrManagerClosed
	}
	// Per-Tenant single-active guard FIRST (#488): a Tenant already live OR reserving
	// collides with ErrSessionActive even below the cap — and even for a different
	// Campaign (decision: one live session per Tenant).
	if _, live := m.active[tenantID]; live {
		m.mu.Unlock()
		return storage.VoiceSession{}, ErrSessionActive
	}
	if _, reserving := m.reservations[tenantID]; reserving {
		m.mu.Unlock()
		return storage.VoiceSession{}, ErrSessionActive
	}
	// A Tenant has ONE voice presence (ADR-0074, ADR-0079): a running Planning
	// Call (Discord or Browser) holds it, and says so with its own sentinel.
	if _, call := m.planning[tenantID]; call {
		m.mu.Unlock()
		return storage.VoiceSession{}, ErrPlanningCallActive
	}
	if m.externalPlanning != nil && m.externalPlanning(tenantID) {
		m.mu.Unlock()
		return storage.VoiceSession{}, ErrPlanningCallActive
	}
	// Process-wide cap SECOND (#488, ADR-0057 K): live + reserving both fill
	// slots, and so does every Planning Call.
	if len(m.active)+len(m.planning)+len(m.reservations) >= m.maxSessions {
		m.mu.Unlock()
		return storage.VoiceSession{}, ErrSessionLimit
	}
	m.reservations[tenantID] = struct{}{}
	m.mu.Unlock()

	// Release the reservation on EVERY exit that has not committed it into an
	// active entry — DEFERRED, not hand-called on each early return (#483 M5): a
	// PANIC in the unlocked I/O phase below (recovered upstream by net/http's
	// handler recovery) would otherwise strand m.reservations[tenantID] forever —
	// this Tenant permanently ErrSessionActive and, at K=1, the whole worker
	// reporting HasCapacity false. committed flips at the commit point, where the
	// slot is swapped for the active entry under mu.
	committed := false
	defer func() {
		if !committed {
			m.mu.Lock()
			delete(m.reservations, tenantID)
			m.mu.Unlock()
		}
	}()

	dep, err := m.store.GetDeploymentConfig(ctx, tenantID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return storage.VoiceSession{}, fmt.Errorf("session: load deployment config: %w", err)
	}
	// The joined channel is the caller's explicit pick when one rode the Start,
	// else the guild's stored Default Voice Channel; neither resolving (or no
	// linked guild) is the same unconfigured precondition as before.
	channelID := voiceChannelID
	if channelID == "" {
		channelID = dep.VoiceChannelID
	}
	if dep.GuildID == "" || channelID == "" {
		return storage.VoiceSession{}, ErrDiscordNotConfigured
	}

	// Resolve the Bot token under the hybrid policy (#87): a real saved deployment
	// token (decrypted via cipher) overrides ENV, else the base env token. Resolve
	// before writing the row so a missing/undecryptable token leaves no stuck row,
	// mirroring the guild/channel precondition above.
	token, err := wirenpc.ResolveDiscordToken(m.cipher, dep.DiscordBotTokenLast4, dep.DiscordBotTokenCiphertext, m.base.Token)
	if err != nil {
		// A real saved token that won't decrypt: surface ErrDiscordTokenUndecryptable
		// (errors.Is at the RPC layer) while keeping the actionable detail in the chain.
		return storage.VoiceSession{}, fmt.Errorf("%w: %w", ErrDiscordTokenUndecryptable, err)
	}
	if token == "" {
		return storage.VoiceSession{}, ErrDiscordTokenMissing
	}

	// Snapshot the Tenant's spend caps for this session (#130, ADR-0046): a
	// mid-session edit applies to the NEXT session, never this one. A missing tenant
	// row (ErrNotFound) is no caps; any other error fails Start. The read has no
	// dependency on the voice_sessions row, so it happens BEFORE the insert —
	// mirroring the deployment-config precondition above — and a caps-load failure
	// can never strand a 'running' row (#433).
	storeCaps, err := m.store.GetTenantSpendCaps(ctx, tenantID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return storage.VoiceSession{}, fmt.Errorf("session: load spend caps: %w", err)
	}

	// Plan-allowance gate (ADR-0055 gate (b)), snapshot beside the caps: when a
	// checker is wired (`open` Admission Mode) and the plan carries an
	// allowance, an exhausted one refuses the start outright and a remaining
	// one tightens this session's hard cap below. Like the caps read, it runs
	// BEFORE the insert so a failure never strands a 'running' row (#433), and
	// a read failure fails the start CLOSED.
	//
	// ALLOWANCE SNAPSHOT CAVEAT (#488, narrowed by #660): the month-to-date figure
	// is the FLUSHED usage_ledger only. A session's ledger is flushed every
	// usageFlushInterval while it runs and once more at loop exit, so the figure
	// lags true spend by at most one interval, plus whatever a FAILED flush left
	// buffered (a failed flush is merged back and retried by the next one; only a
	// process death loses the unflushed remainder). The gate therefore may admit a
	// start, or tighten the hard cap slightly less than it should, on an
	// undercount of up to a minute of usage. It never OVER-refuses. The meter still
	// hard-stops this session at its own snapshot, and the estimate resets monthly
	// (ADR-0046/0055).
	var allowanceRemaining *float64
	var ceilingTighter bool
	if m.allowance != nil {
		state, err := m.allowance.AllowanceState(ctx, tenantID)
		if err != nil {
			return storage.VoiceSession{}, fmt.Errorf("session: load plan allowance: %w", err)
		}
		if state.CeilingReached() {
			reportCeilingRefusal(m.allowance, state)
			return storage.VoiceSession{}, ErrPlatformBudgetExhausted
		}
		if state.Exhausted() {
			return storage.VoiceSession{}, ErrAllowanceExhausted
		}
		allowanceRemaining = state.RemainingUSD()
		ceilingTighter = state.CeilingTighter()
	}

	vs, err := m.store.CreateVoiceSession(ctx, campaignID)
	if err != nil {
		return storage.VoiceSession{}, fmt.Errorf("session: create voice session: %w", err)
	}

	cfg := m.base
	cfg.Token = token
	cfg.Guild = dep.GuildID
	cfg.Channel = channelID
	// Carry the selected campaign into the loop (#323): the same id stamped onto the
	// voice_sessions row (CreateVoiceSession above) drives RunFromDB's campaign-scoped
	// roster/language load, so the voiced roster can never diverge from the bound
	// Active Campaign.
	cfg.TenantID = tenantID
	cfg.CampaignID = campaignID

	// Per-Tenant Butler GM-address gate (#490, ADR-0055): overlay the base's
	// deployment-wide GMSpeaker with THIS session's Tenant, so a Tenant A operator
	// is not a GM in a Tenant B session's voice channel. nil seam (voice-standalone /
	// test / web-only) leaves the base gate untouched.
	if m.gmSpeakerForTenant != nil {
		gate := m.gmSpeakerForTenant
		cfg.GMSpeaker = func(discordUserID string) bool { return gate(tenantID, discordUserID) }
	}

	// Per-Campaign Speaker-Lane display resolver (#488): agent.Config.SpeakerName
	// carries no ctx, so a base closure shared by N sessions would resolve every one
	// against a single-active global read. Rebind it here, pinning THIS session's
	// Campaign, so each concurrent session attributes user lines against its own
	// roster. nil seam (voice-standalone / test / web-only) leaves the base untouched.
	if m.speakerNameForCampaign != nil {
		resolve := m.speakerNameForCampaign
		cfg.SpeakerName = func(speakerID string) string { return resolve(campaignID, speakerID) }
	}

	// Borrow this Tenant's standing Discord client from the per-tenant registry
	// (#489): the loop resolves the client keyed by THIS Tenant's resolved Bot
	// token, so a start never touches another Tenant's client. nil registry
	// (web-only / standalone) leaves cfg.Client on the base provider.
	if m.clients != nil {
		clients := m.clients
		cfg.Client = func(cctx context.Context) (*bot.Client, error) {
			return clients.ClientForTenant(cctx, tenantID)
		}
	}

	// A background context so the loop survives the HTTP request that started it;
	// the Manager holds cancel and reaps it on Stop / Shutdown.
	runCtx, cancel := context.WithCancel(context.Background())

	// This session gets its OWN bus (#487): the session-local reactors subscribe
	// here, and a Forward bridge republishes every session event onto the process
	// bus (m.base.Bus) stamped with this session's id, so process-wide consumers
	// (relay, chunker, recall speculation) attribute it. A nil process bus (bench /
	// voice-standalone) makes Forward a no-op — the session bus still drives the
	// session-local reactors. The loop reads cfg.Bus, so point it at the session bus.
	sessionBus := voiceevent.NewBus()
	cfg.Bus = sessionBus
	stopForward := voiceevent.Forward(sessionBus, m.base.Bus, vs.ID.String())

	// Install the session Identity on the run context (#487): the per-turn consumers
	// that do NOT ride the bus (memory Recall, KG-facts) resolve their session from
	// here instead of a global snapshot, exactly as bus consumers resolve it from the
	// event's stamped SessionID.
	runCtx = NewContext(runCtx, Identity{SessionID: vs.ID, CampaignID: campaignID, TenantID: tenantID})

	// Tell the transcript's speaker resolver whose Campaign this is BEFORE the loop
	// can produce a line, so the Tenant-scoped GM label is right on the first one.
	if m.speakerTenants != nil {
		m.speakerTenants.SetCampaignTenant(campaignID, tenantID)
	}

	as := &activeSession{
		campaignID:        campaignID,
		tenantID:          tenantID,
		channelID:         channelID,
		sessionID:         vs.ID,
		session:           vs,
		cancel:            cancel,
		done:              make(chan struct{}),
		bus:               sessionBus,
		stopForward:       stopForward,
		muted:             map[string]struct{}{},        // fresh: every new session starts all-unmuted (AC5)
		directives:        map[string]*directiveState{}, // fresh: no directive survives a session boundary (ADR-0059)
		standIns:          map[string]wirenpc.StandIn{}, // fresh: a Stand-in lasts one session at most (ADR-0066)
		standInDrops:      map[string]uint64{},
		stoppedRecordings: map[uuid.UUID]struct{}{},
	}

	// Isolate panics in every goroutine spawned under runCtx to THIS Voice
	// Session (#828): record the panic reason atomically and cancel runCtx so
	// runLoop tears down only this session cleanly as 'failed', leaving sibling
	// sessions untouched.
	panicCounter := safego.CounterFrom(cfg.Metrics)
	if panicCounter == nil {
		panicCounter = safego.CounterFrom(cfg.StageMetrics)
	}
	runCtx = safego.WithScope(runCtx, safego.Scope{
		Logger:     m.log,
		CountPanic: panicCounter,
		Attrs: []slog.Attr{
			slog.String("voice_session", vs.ID.String()),
			slog.String("tenant", tenantID.String()),
			slog.String("campaign", campaignID.String()),
		},
		OnPanic: func(comp safego.Component, val any, _ []byte) {
			reason := fmt.Sprintf("panic (%s): %v", comp, val)
			as.panicReason.CompareAndSwap(nil, &reason)
			as.cancel()
		},
	})
	as.ctx = runCtx

	// Idle Close (ADR-0061): enroll this session in the Voice Instance's watchdog
	// and hand the loop the activity mark. Enroll reports the feature-off path by
	// returning nil (no Guard wired, or a Policy that arms no check), and cfg.Activity
	// then stays nil so the audio loop adds no tap at all.
	//
	// Enrolled HERE, before the loop launches, so the Idle Close Window starts at
	// session start rather than at the first sweep that happens to notice the
	// session — a session that never hears a frame ages from the moment it began.
	// The enrollment is released in runLoop, at every loop exit.
	if h := m.idleGuard.Enroll(vs.ID.String(), m.idleCloseTrip(as)); h != nil {
		as.idle = h
		cfg.Activity = h.Mark
		cfg.ConnectCycle = h.CycleStarted
		// The media watchdog's dead-path flag (#633): if its rebuilds never bring
		// audio back and the Idle Close Window breaches anyway, the end_reason
		// reads media_path_dead instead of blaming a quiet table.
		cfg.MediaSuspect = h.MediaSuspect
	}

	// Spend meter (#130, ADR-0046): only when the Tenant configured at least one
	// cap. It rides the EXISTING recorder config copy — the tee wraps cfg's
	// StageMetrics, so the meter reads the same usage calls #127 records with ZERO
	// new pipeline plumbing — and is the turn gate. No caps ⇒ nil meter, no tee, no
	// gate: byte-for-byte today's behavior.
	// The plan allowance rides the same meter (ADR-0055 gate (b)): a remaining
	// allowance below the tenant's own hard cap (or with no tenant cap at all)
	// BECOMES the hard cap, and the end_reason then names the allowance, not
	// the cap. Equal values read as the tenant's own cap.
	caps := spend.Caps{SoftUSD: storeCaps.SoftUSD, HardUSD: storeCaps.HardUSD}
	hardReason := spendHardReason
	if allowanceRemaining != nil && (caps.HardUSD == nil || *allowanceRemaining < *caps.HardUSD) {
		caps.HardUSD = allowanceRemaining
		hardReason = allowanceHardReason
		if ceilingTighter {
			hardReason = ceilingHardReason
		}
	}
	if caps.SoftUSD != nil || caps.HardUSD != nil {
		meter := spend.NewMeter(caps, m.log, m.softCapTrip(as), m.hardCapTrip(as, hardReason))
		base := cfg.StageMetrics
		if base == nil {
			base = observe.Discard{}
		}
		cfg.StageMetrics = observe.TeeUsage(base, meter)
		cfg.Gate = meter
		as.meter = meter
	}

	// Usage Ledger (ADR-0054): when a UsageWriter is wired, the session's metered
	// usage is additionally bucketed per (day, component, provider, model) for
	// durable per-Tenant cost attribution — flushed every usageFlushInterval while
	// the loop runs and at loop exit (runLoop), never a gate.
	// It tees onto whatever StageMetrics already is (the recorder, or the
	// recorder+meter tee above — TeeUsage composes), so the capture points are
	// unchanged. No UsageWriter ⇒ no ledger, byte-for-byte today's behavior.
	if m.usage != nil {
		ledger := billing.NewLedger(tenantID, nil)
		base := cfg.StageMetrics
		if base == nil {
			base = observe.Discard{}
		}
		cfg.StageMetrics = observe.TeeUsage(base, ledger)
		as.ledger = ledger
	}

	// Hand the session's metering to the recap engine through the run context
	// (the Butler's recap Tool descends from it): the engine is one process-wide
	// value built on the process recorder, so without this a recap run inside the
	// session spent LLM tokens that never reached this session's meter, hard cap
	// or Usage Ledger. cfg.StageMetrics is by now the recorder + meter + ledger
	// tee; the gate is the same meter the turn gate uses.
	if cfg.StageMetrics != nil {
		metering := recap.Metering{Rec: cfg.StageMetrics}
		if as.meter != nil {
			metering.Gate = as.meter
		}
		runCtx = recap.WithMetering(runCtx, metering)
	}

	// Bind the Highlights pipeline to this session before the loop (and its
	// detector) can fire a Trigger (#308, #488): Begin records the owning ids the
	// Saver stamps onto every candidate row + its blob key and returns THIS session's
	// Sink, which becomes cfg.Highlights (the detector's per-session sink — never a
	// shared base value now that N sessions run). Finalize (runLoop) drains + unbinds
	// this session by id and schedules the purge. A nil Highlighter (highlights off /
	// web-only) leaves cfg.Highlights nil (no detector wiring).
	if m.highlights != nil {
		sink := m.highlights.Begin(vs.ID, campaignID, tenantID)
		cfg.Highlights = sink
		as.highlightSink = sink
	}

	// Construct this session's GM-controlled Ogg/Opus audio recorder (ADR-0081)
	// when a blob store and recording store are wired. Idle until StartRecording
	// is called; taps are always attached so mid-session recording start works
	// without reconnecting Discord, and runLoop calls Finalize on every exit.
	if m.blobStore != nil && m.recordingStore != nil {
		recOpts := make([]recording.RecorderOption, 0, len(m.recorderOptions)+2)
		recOpts = append(recOpts, recording.WithLogger(m.log))
		recOpts = append(recOpts, m.recorderOptions...)
		recOpts = append(recOpts, recording.WithOnStateChanged(func(ev recording.StateChangeEvent) {
			if ev.Active {
				as.publishRecordingStarted(ev.RecordingID, ev.StartedAt)
			} else {
				as.publishRecordingStopped(ev.RecordingID)
			}
		}))
		rec := recording.NewRecorder(m.recordingStore, m.blobStore, recOpts...)
		as.recorder = rec
		cfg.Recorder = rec
	}

	// COMMIT (#488 review item 3): re-take mu only now, after all the store I/O, to
	// swap this Tenant's reservation for its live session and launch the loop. The
	// reservation blocked any concurrent same-Tenant Start and held the cap slot the
	// whole time, so no second session for this Tenant can exist here — only Shutdown
	// can have raced in, which the closed check catches.
	m.mu.Lock()
	delete(m.reservations, tenantID)
	committed = true // the deferred release must not double-delete under a re-taken slot
	if m.closed {
		m.mu.Unlock()
		// A Shutdown landed during our I/O phase: never launch a loop nothing will
		// cancel (#157). Tear down what we built and close the freshly-created row so
		// it is not left 'running' (the boot reconciliation is the backstop, #143).
		as.cancel()
		stopForward()
		// Leave the Idle Close watchdog here too (ADR-0061). runLoop's deferred
		// Release is the usual path, but this branch never launches a loop — without
		// this the Guard would sweep a session that never existed forever, holding its
		// close callback and the activeSession it captured alive. That is precisely
		// the leak class the watchdog exists to prevent.
		as.idle.Release()
		if m.highlights != nil {
			hlCtx, hlCancel := context.WithTimeout(context.Background(), m.endTimeout)
			_ = m.highlights.Finalize(hlCtx, vs.ID)
			hlCancel()
		}
		endCtx, endCancel := context.WithTimeout(context.Background(), m.endTimeout)
		if _, cerr := m.store.CloseVoiceSession(endCtx, vs.ID, storage.VoiceSessionEnded, vs.LineCount, nil); cerr != nil {
			m.log.Error("close voice session after shutdown-race Start", "err", cerr, "voice_session", vs.ID)
		}
		endCancel()
		return storage.VoiceSession{}, ErrManagerClosed
	}
	m.active[tenantID] = as
	// Admit the session to the Idle Close sweep (ADR-0061) only now that it is
	// committed. The enrollment had to happen earlier — it supplies the loop's
	// activity mark, which cfg carries — but a breach firing in that gap would find
	// no active session, no-op inside policyEnd, and latch the handle closed,
	// exempting the session from every future check for the rest of its life.
	as.idle.Activate()
	// Watch the session's Stand-ins (ADR-0066): the player speaking, and the
	// store withdrawing a row. Subscribed HERE, before the loop launches, so no
	// transcript of the session can precede the watch; runLoop stops it.
	as.stopStandInWatch = m.startStandInWatch(runCtx, as)
	// Learn the names the loop's Matcher holds (ADR-0066 name rail): the loop
	// loads its roster after this returns and reports it once.
	cfg.OnRosterLoaded = func(names []string) {
		m.mu.Lock()
		as.rosterNames = slices.Clone(names)
		m.mu.Unlock()
	}
	cfg.BindTape = func(t *tape.Tape, state *highlight.SessionState) {
		m.mu.Lock()
		as.tape = t
		as.highlightState = state
		m.mu.Unlock()
	}
	cfg.OnConsentDisclosed = func() {
		as.consentDisclosed.Store(true)
	}
	cfg.OnRecordingDisclosure = func(fn func(context.Context) error) {
		m.mu.Lock()
		as.postRecordingDisclosure = fn
		m.mu.Unlock()
	}
	go m.runLoop(runCtx, as, cfg)
	m.mu.Unlock()

	// When no Default Voice Channel is saved yet, promote the first successfully
	// started channel to the guild's default (atomic guard in SQL so a concurrent
	// explicit save or guild re-bind always wins). Best-effort: a DB hiccup here
	// must never fail the already-live session.
	if dep.VoiceChannelID == "" && channelID != "" {
		if setter, ok := m.store.(defaultVoiceChannelSetter); ok {
			if _, err := setter.SaveDefaultVoiceChannelIfEmpty(ctx, tenantID, dep.GuildID, channelID); err != nil {
				m.log.Warn("session: auto-save default voice channel failed",
					"tenant", tenantID, "guild", dep.GuildID, "channel", channelID, "err", err)
			}
		}
	}
	return vs, nil
}

// softCapTrip returns the meter's onSoft callback for session as: publish
// SpendCapReached{soft} on the shared bus (#130). The soft cap refuses NEW turns at
// the replier gate (the meter's AllowTurn already reports false by the time this
// fires); this callback only surfaces the state to the Session screen. It runs on
// the pipeline goroutine that recorded the crossing usage, never under Manager.mu,
// so publishing (the relay takes its own lock) can't deadlock.
func (m *Manager) softCapTrip(as *activeSession) func() {
	return func() {
		// Publish onto THIS session's bus (#487): Forward bridges it onto the
		// process bus stamped, so the SSE relay attributes the spendcap to the
		// right session even with a second session live.
		as.bus.Publish(voiceevent.SpendCapReached{At: time.Now(), Level: voiceevent.SpendCapSoft})
	}
}

// hardCapTrip returns the meter's onHard callback for session as: end the session
// itself cleanly (#130, ADR-0046), announcing the hard cap on the session's bus so
// the Session screen shows WHY before the row closes.
//
// The mechanics — the fresh goroutine, the end_reason override under Manager.mu,
// the publish and cancel outside it, and the already-ended guard — all live in
// [Manager.policyEnd], which this was generalised into when Idle Close (ADR-0061)
// became its second caller. Read the constraints there.
func (m *Manager) hardCapTrip(as *activeSession, reason string) func() {
	return func() {
		m.policyEnd(as, reason, func(bus *voiceevent.Bus) {
			// Onto this session's own bus (#487): Forward stamps it onto the process
			// bus so the relay attributes the hard-cap to the right session.
			bus.Publish(voiceevent.SpendCapReached{At: time.Now(), Level: voiceevent.SpendCapHard})
		})
	}
}

// idleCloseTrip returns the callback the Voice Instance's Idle Close watchdog
// (ADR-0061) ends session as with: the reason it decided on — one of
// idleclose.Reason* — becomes the row's end_reason through the same policy-stop
// path the hard cap uses.
//
// Unlike the hard cap it announces nothing on the bus. The relay already emits a
// terminal frame when the session ends, and an Idle Close is by construction a
// session with nobody listening — there is no live Session screen to tell. The
// end_reason on the row is the durable record; the watchdog logs the decision.
func (m *Manager) idleCloseTrip(as *activeSession) func(reason string) {
	return func(reason string) { m.policyEnd(as, reason, nil) }
}

// policyEnd is THE one mechanism a policy inside (or watching) a running Voice
// Session uses to end it with a deliberate end_reason (#130, ADR-0046 for the
// hard cap; ADR-0061 for Idle Close). It records the override and cancels the run
// ctx, so runLoop closes the row via the CLEAN path — status 'ended', NOT
// 'failed', because ctx.Err() is then non-nil (ADR-0043: 'failed' is reserved for
// faults) — carrying WHY it stopped. announce, when non-nil, publishes onto the
// session's own bus before the cancel.
//
// The fresh goroutine is mandatory, not stylistic (the #211 lock-order pattern):
// callers reach this from a meter callback or a watchdog sweep, and Manager.mu
// must not be held across announce — the relay's SpendCapReached handler re-enters
// Manager.Spend, which takes m.mu.
//
// The m.active[...] != as || as.ended guard makes a second call a no-op, so a
// policy that fires twice — or one that fires while another already ended the
// session, or during the multi-second finalizer window (#487) — can never clobber
// an override that already landed or publish onto a detached bus.
func (m *Manager) policyEnd(as *activeSession, reason string, announce func(*voiceevent.Bus)) {
	safego.Go(as.ctx, safego.ComponentSession, func() {
		m.mu.Lock()
		if m.active[as.tenantID] != as || as.ended {
			m.mu.Unlock()
			return // this session already ended / rolled over
		}
		as.endReasonOverride = reason
		cancel := as.cancel
		bus := as.bus
		m.mu.Unlock()

		if announce != nil {
			announce(bus)
		}
		cancel()
	})
}

// Spend returns a snapshot of tenantID's active session spend meter (#130, #488):
// estimated USD, cap state, and configured caps. No session for that Tenant, or one
// with no caps configured, reports the zero Status (no state, zero spend) — the
// feature-off surface. Per-session, so one Tenant's spend never reads another's.
func (m *Manager) Spend(tenantID uuid.UUID) spend.Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	as := m.active[tenantID]
	if as == nil || as.meter == nil {
		return spend.Status{}
	}
	return as.meter.Status()
}

// runLoop runs the voice loop to completion (cancel or self-exit), then writes
// the ended_at/status row and clears the active slot. close(done) runs last, so
// a Stop waiting on done observes both the updated session and the freed guard.
func (m *Manager) runLoop(ctx context.Context, as *activeSession, cfg wirenpc.Config) {
	defer close(as.done)
	// Leave the Idle Close watchdog (ADR-0061) at EVERY loop exit — including the
	// one the watchdog itself caused. Deferred rather than inline so no early return
	// can strand an enrollment, which would leave the Guard sweeping a session that
	// no longer exists and, worse, holding its close callback alive. Idempotent.
	defer as.idle.Release()
	// Last-resort panic safety net for teardown/finalizers (#828): guarantees
	// the Tenant's active slot is freed and the bus bridge is detached even if
	// a finalizer panics.
	defer func() {
		if val := recover(); val != nil {
			safego.RecordPanicOnly(ctx, safego.ComponentSession, val)
			as.stopForward()
			m.mu.Lock()
			as.ended = true
			if m.active[as.tenantID] == as {
				delete(m.active, as.tenantID)
			}
			m.mu.Unlock()
		}
	}()

	// Flush the Usage Ledger periodically while the loop runs (#660). The flusher
	// is stopped and awaited before the end-of-session flush below, so the two
	// never race over one batch's retry.
	stopUsageFlush := m.startUsageFlusher(ctx, as)

	var loopErr error
	safego.Call(ctx, safego.ComponentSession, func() {
		loopErr = m.run(ctx, cfg)
	})
	stopUsageFlush()
	as.stopStandInWatch() // the Stand-in watch ends with the loop (ADR-0066)
	as.pubMu.Lock()
	if as.sceneAnnounceCancel != nil {
		as.sceneAnnounceCancel()
		as.sceneAnnounceCancel = nil
	}
	as.pubMu.Unlock()

	panicReason := as.panicReason.Load()
	if panicReason != nil {
		as.bus.Publish(voiceevent.ConnectionStateChanged{
			At:     time.Now(),
			State:  voiceevent.ConnectionFailed,
			Detail: *panicReason,
		})
	}

	// End the session's bridge and resolvability IMMEDIATELY — before the
	// multi-second finalizers (transcript/highlight/chunk flush, CloseVoiceSession)
	// run and before m.active clears (#487 resurrection window). Bus.Publish is
	// synchronous, so every tail event the loop produced (final TurnEnded, …) is
	// already forwarded onto the process bus; nothing is lost by cutting here.
	//
	// Two cuts, together closing the window a straggler could resurrect a Closed
	// projection through: (1) stopForward detaches the session→process bridge, so a
	// late publish on the session bus (a tape-consent PublishToCampaign, a web
	// mute/say, a racing hardCapTrip) no longer reaches the process-wide consumers;
	// (2) ended=true makes Lookup/Resolve report this session gone at once, so even
	// a direct Resolve during the finalizer window returns false. Without this a
	// straggler arriving after relay.Finalize/chunker.FlushSession Closed their
	// entry would re-create it — a fresh "status: live" frame after the terminal
	// idle (#144 regression) and a permanently leaked entry (Close never fires
	// again). ended is written under m.mu; hardCapTrip reads it there too.
	func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		as.ended = true
	}()
	as.stopForward()

	// A non-nil loop error while ctx was NOT cancelled is a real failure, not the
	// expected Stop/Shutdown cancellation: the session ends 'failed' with a readable
	// reason instead of the clean 'ended' (#123). A fatal gateway rejection carries a
	// classified reason ("invalid_bot_token: …"); any other loop error is recorded as
	// "loop_error: …". Either way a single terminal write lands, so the row is never
	// stuck 'running' (#143).
	failed := panicReason != nil || (loopErr != nil && ctx.Err() == nil)
	if panicReason == nil && failed {
		m.log.Error("voice session loop exited with error", "err", loopErr, "voice_session", as.session.ID)
	}

	// The run ctx is cancelled on a Stop, so both end steps run on detached,
	// bounded contexts — otherwise the writes would themselves be cancelled.
	base := context.WithoutCancel(ctx)

	// END-OF-SESSION ORDER. What must not be lost goes first; what is merely nice
	// to have goes last. Each step below has its own budget, and the best-effort
	// finalizers alone can add up to several times endTimeout, more than a short
	// termination grace period allows, so a SIGKILL has to land on a convenience:
	//
	//   1. flush the Usage Ledger          (billing; needs nothing from the others)
	//   2. drain the transcript            (yields the terminal row's line_count)
	//   3. write the terminal row
	//   4. highlights, appearance index, session journal, stand-in rows,
	//      chunk flush                     (best-effort)
	//   5. flush the ledger again          (anything step 4 metered)
	//
	// The terminal row stays behind the transcript drain because one write carries
	// status and line_count together (#143 end-write atomicity) and the recap
	// surfaces read line_count; a kill inside that one bounded drain leaves the row
	// 'running', which boot reconciliation closes as orphaned.
	m.flushUsage(base, as, "flush usage ledger at session end")

	// Drain the live transcript's writer queue and read the authoritative count
	// BEFORE ending the row, so line_count matches the persisted rows (#74). A
	// finalize failure logs and falls back to the in-memory count rather than
	// blocking the session from ending. Finalize gets its OWN budget: its flush
	// barrier can queue behind slow line UPSERTs and eat the whole deadline
	// (#143 Defect B), and the end-write below must not inherit that.
	lineCount := as.session.LineCount
	if m.transcript != nil {
		finCtx, finCancel := context.WithTimeout(base, m.endTimeout)
		n, ferr := m.transcript.Finalize(finCtx, as.session.ID)
		finCancel()
		if ferr != nil {
			m.log.Error("finalize transcript before end", "err", ferr, "voice_session", as.session.ID)
		} else {
			lineCount = n
		}
	}

	// A hard-cap trip records a deliberate end_reason override before it cancels the
	// run ctx (#130): the cancel makes ctx.Err() non-nil, so the clean path below
	// runs (status 'ended', NOT 'failed' — a policy stop is not a fault, ADR-0046),
	// but the row still records WHY it stopped. Read under Manager.mu (the trip
	// writes it there) so the race detector sees the synchronization.
	var override string
	func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		override = as.endReasonOverride
	}()

	// Auto-stop and finalize any active audio recording (ADR-0081) on EVERY
	// session exit path (GM stop, /end, idle close, spend hard cap, fatal
	// disconnect, SIGTERM drain) BEFORE CloseVoiceSession stamps the session
	// ended so ReconcileOrphanedRecordings never mistakes a live teardown for
	// a crashed session. Idempotent no-op when not recording.
	if as.recorder != nil {
		recCtx, recCancel := context.WithTimeout(base, m.endTimeout)
		if err := as.recorder.Finalize(recCtx); err != nil {
			m.log.Warn("finalize audio recording before end", "err", err, "voice_session", as.session.ID)
		}
		recCancel()
	}

	// A FRESH deadline for the terminal write, regardless of what Finalize consumed
	// (#143): the row landing terminal is the invariant that matters, which is also
	// why it is written here, AHEAD of the best-effort finalizers below. One
	// CloseVoiceSession stamps 'failed' + the readable reason, 'ended' + the policy
	// override reason (hard cap), or 'ended' + NULL for a clean stop — the single
	// write preserves #143's end-write atomicity.
	status := storage.VoiceSessionEnded
	var endReason *string
	if panicReason != nil {
		status = storage.VoiceSessionFailed
		reason := *panicReason
		endReason = &reason
	} else if failed {
		status = storage.VoiceSessionFailed
		reason := failureReason(loopErr)
		endReason = &reason
	} else if override != "" {
		reason := override
		endReason = &reason
	}
	endCtx, cancel := context.WithTimeout(base, m.endTimeout)
	ended, err := m.store.CloseVoiceSession(endCtx, as.session.ID, status, lineCount, endReason)
	cancel()
	if err != nil {
		m.log.Error("close voice session", "err", err, "voice_session", as.session.ID)
	}

	// Finalize the Session Highlights pipeline beside the transcript (#308): drain
	// the Saver's worker (persisting any queued clips) and schedule the 7-day
	// candidate purge, then unbind. Its OWN budget (like Finalize/chunk flush) — a
	// slow drain / enqueue logs and never fails the session end. Runs at EVERY
	// loop exit (Stop, self-exit, Shutdown), so a session's candidates always get a
	// purge horizon (ADR-0051). nil (highlights off) is skipped.
	if m.highlights != nil {
		hlCtx, hlCancel := context.WithTimeout(base, m.endTimeout)
		if err := m.highlights.Finalize(hlCtx, as.session.ID); err != nil {
			m.log.Warn("finalize highlights before end", "err", err, "voice_session", as.session.ID)
		}
		hlCancel()
	}

	// Index this session's Transcript Lines against the Campaign's Knowledge Graph
	// (#545, ADR-0008 amendment): "when did we last see that ogre".
	//
	// AFTER the transcript Finalize above, deliberately — the job reads
	// transcript_line, and enqueuing before the drain would index a session that is
	// still missing its last lines. It is an ENQUEUE, not the work: the matching
	// runs on the job runner, so nothing here is on the voice turn's critical path.
	// Best-effort with its own budget, like its neighbours: a missing index is a
	// missing convenience, never a reason a session cannot end.
	if m.appearances != nil {
		apCtx, apCancel := context.WithTimeout(base, m.endTimeout)
		if err := m.appearances.IndexSession(apCtx, as.session.ID); err != nil {
			m.log.Warn("enqueue appearance index before end", "err", err, "voice_session", as.session.ID)
		}
		apCancel()
	}

	// Schedule the Session Journal (ADR-0066): where each player's Character left
	// off. Like the appearance index it reads transcript_line, so it too comes
	// after the transcript drain, and it too is only an enqueue with its own
	// budget — best-effort, never a reason a session cannot end.
	if m.journals != nil {
		jCtx, jCancel := context.WithTimeout(base, m.endTimeout)
		if err := m.journals.JournalSession(jCtx, as.session.ID); err != nil {
			m.log.Warn("enqueue session journal before end", "err", err, "voice_session", as.session.ID)
		}
		jCancel()
	}

	// Empty the Stand-in read model (ADR-0066): the set died with the loop, and
	// its rows must not claim a Stand-in in a session that is over. Best-effort —
	// the rows are only ever read through a running session.
	if m.standIns != nil {
		siCtx, siCancel := context.WithTimeout(base, m.endTimeout)
		if err := m.standIns.ClearSessionStandIns(siCtx, as.session.ID); err != nil {
			m.log.Warn("clear stand-ins before end", "err", err, "voice_session", as.session.ID)
		}
		siCancel()
	}

	// Close the session's open Transcript Chunk (#104, ADR-0011): a lone trailing
	// utterance is flushed ONLY here, at session end. Best-effort with its OWN
	// budget (like Finalize) — a flush failure only logs. Distinct from the line grain above (ADR-0040): the two persist
	// independently.
	if m.chunker != nil {
		chunkCtx, chunkCancel := context.WithTimeout(base, m.endTimeout)
		if err := m.chunker.FlushSession(chunkCtx, as.session.ID); err != nil {
			m.log.Warn("flush transcript chunk before end", "err", err, "voice_session", as.session.ID)
		}
		chunkCancel()
	}

	// Second ledger flush: usage the finalizers above metered after the first one
	// (a no-op when they metered nothing).
	m.flushUsage(base, as, "flush usage ledger after finalizers")

	func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if err != nil {
			// The row is still 'running' in the DB. Remember the failure so a waiting
			// Stop surfaces it (#143 Defect A); the startup reconciliation repairs the
			// row on the next boot. Still clear the active slot — the loop is gone.
			as.endErr = fmt.Errorf("session: close voice session %s: %w", as.session.ID, err)
		} else {
			as.session = ended
		}
		if m.active[as.tenantID] == as {
			delete(m.active, as.tenantID)
		}
	}()
}

// flushUsage drains as's Usage Ledger into the usage_ledger table (ADR-0054) on
// its own endTimeout budget. Best-effort: a failure logs under what and leaves
// the batch buffered (billing.Ledger merges it back) for the next flush to
// retry. A session with no ledger is a no-op.
func (m *Manager) flushUsage(base context.Context, as *activeSession, what string) {
	if as.ledger == nil {
		return
	}
	ctx, cancel := context.WithTimeout(base, m.endTimeout)
	defer cancel()
	if err := as.ledger.Flush(ctx, m.usage.AddUsage); err != nil {
		m.log.Warn(what, "err", err, "voice_session", as.session.ID)
	}
}

// startUsageFlusher flushes as's Usage Ledger every usageFlushEvery until the
// returned stop is called or ctx (the run context) is cancelled (#660). stop
// waits for an in-flight flush to finish, so the caller's own end-of-session
// flush never overlaps one. Each flush runs detached from the run context: a
// Stop that lands mid-flush must not abort a write that is already under way.
// A session with no ledger gets a no-op stop.
func (m *Manager) startUsageFlusher(ctx context.Context, as *activeSession) (stop func()) {
	if as.ledger == nil || m.usageFlushEvery <= 0 {
		return func() {}
	}
	quit := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer safego.Recover(ctx, safego.ComponentSession)
		t := time.NewTicker(m.usageFlushEvery)
		defer t.Stop()
		base := context.WithoutCancel(ctx)
		for {
			select {
			case <-quit:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				m.flushUsage(base, as, "periodic usage ledger flush")
			}
		}
	}()
	return func() {
		close(quit)
		<-done
	}
}

// failureReason renders the persisted end_reason for a failed session (#123): a
// fatal gateway rejection carries its classified "<reason>: <prose>" verbatim (so
// the Session screen shows "invalid_bot_token: …"), while any other loop error is
// tagged "loop_error: …" — distinguishing a classified fatal from an unexpected
// exit in the durable record.
func failureReason(loopErr error) string {
	var fe *wirenpc.FatalError
	if errors.As(loopErr, &fe) {
		return fe.Error()
	}
	return "loop_error: " + loopErr.Error()
}

// Stop cancels the active session's loop and waits for it to end, returning the
// ended voice_sessions row. ErrNoActiveSession when nothing is running. If the
// ended_at write failed, Stop returns the row's true (still-'running') state
// WITH the failure — never a plain success carrying status='running' (#143). If
// ctx is cancelled while waiting, it returns ctx.Err() — the loop still unwinds
// in the background.
func (m *Manager) Stop(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSession, error) {
	m.mu.Lock()
	as := m.active[tenantID]
	m.mu.Unlock()
	if as == nil {
		return storage.VoiceSession{}, ErrNoActiveSession
	}

	as.cancel()
	select {
	case <-as.done:
		// done closes after runLoop set as.session/as.endErr; safe to read.
		return as.session, as.endErr
	case <-ctx.Done():
		return storage.VoiceSession{}, ctx.Err()
	}
}

// Finalizing reports whether tenantID's session has ended its loop but is still
// inside the Manager's end window — as.ended set (Active already reports false)
// while the finalizers + CloseVoiceSession run and the active entry has not yet
// cleared (#483 L3). During that window Start still collides ErrSessionActive,
// so the claim loop defers finishing a self-exited intent until this clears —
// otherwise an instant Tenant restart lands exactly in the window and its fresh
// intent misreports 'failed'. runLoop ALWAYS deletes the entry (even on a failed
// end-write), so the window is bounded by the endTimeout budgets.
func (m *Manager) Finalizing(tenantID uuid.UUID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	as := m.active[tenantID]
	return as != nil && as.ended
}

// Active returns tenantID's live Voice Session and true, or the zero value and
// false when that Tenant has none (the S3 read backing GetSession, mute/say/end
// guards, and the slash Active-Campaign resolver, #488). It reports false the
// instant the session begins ending (as.ended, the #487 tombstone) so a caller
// never operates on a session mid-teardown. The ctx/error shape matches the S3
// contract (and #491's DB-backed sibling); this in-process impl never errors.
func (m *Manager) Active(_ context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	as := m.active[tenantID]
	if as == nil || as.ended {
		return storage.VoiceSession{}, false, nil
	}
	return as.session, true, nil
}

// BoundCampaign reports the Campaign of tenantID's non-terminal Voice Session
// — the SAME active entry Stop acts on (starting, live or winding down; the
// ended tombstone included, unlike Active). ok is false when the Tenant has
// none. It backs the web's Campaign Scope guard on session control (#692).
func (m *Manager) BoundCampaign(_ context.Context, tenantID uuid.UUID) (uuid.UUID, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	as := m.active[tenantID]
	if as == nil {
		return uuid.Nil, false, nil
	}
	return as.campaignID, true, nil
}

// ActiveVoiceChannelID reports the voice channel tenantID's live Voice Session
// actually joined (the explicit Start pick or the Default Voice Channel it fell
// back to). ok is false when the Tenant has no live session — the caller falls
// back to the stored Default Voice Channel. It keeps channel-scoped consumers
// (the Players panel member list) reading the SESSION's channel, which since
// per-start selection may differ from the stored default.
func (m *Manager) ActiveVoiceChannelID(tenantID uuid.UUID) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	as := m.active[tenantID]
	if as == nil || as.ended {
		return "", false
	}
	return as.channelID, true
}

// IsCampaignLive reports whether ANY live Voice Session across all Tenants is bound
// to campaignID (#488 review item 2). It backs the archive/delete live-guard
// (rpc/campaign_archive.go): at cap >1 the correct guard is "is this Campaign live
// in ANY session", not "is it the single active session" — so it scans the whole
// map rather than one arbitrary session. A session already ending (as.ended) no
// longer counts as live. Correct at any cap.
func (m *Manager) IsCampaignLive(campaignID uuid.UUID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, as := range m.active {
		if !as.ended && as.campaignID == campaignID {
			return true
		}
	}
	// A Planning Call holds its Campaign the same way (ADR-0074): the Butler is
	// answering from it, so it is not archived or deleted under the call.
	for _, pc := range m.planning {
		if pc.state != PlanningStateEnded && pc.campaignID == campaignID {
			return true
		}
	}
	return false
}

// HasCapacity reports whether the Manager can accept another Voice Session — its
// live + reserving count is below MaxSessions (#491). The -mode voice claim loop
// consults it before claiming an intent, so it never claims work it cannot run
// (avoiding an ErrSessionLimit strand): claim only while there is a free slot. A
// snapshot under the lock; in the single-worker interim (#492 elects the sole
// claimer) nothing else fills a slot between this read and the following Start.
func (m *Manager) HasCapacity() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.active)+len(m.planning)+len(m.reservations) < m.maxSessions
}

// Lookup returns the live Voice Session with id sessionID and true, scanning every
// Tenant's active session (session ids are globally unique), or the zero value and
// false when none matches (idle, ended, or a foreign id). It is the per-Manager
// read [Registry.Resolve] fans out to attribute a stamped bus event to its origin
// session — now scanning N concurrent sessions rather than the single-active one.
func (m *Manager) Lookup(sessionID uuid.UUID) (storage.VoiceSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, as := range m.active {
		if !as.ended && as.session.ID == sessionID {
			return as.session, true
		}
	}
	return storage.VoiceSession{}, false
}

// PublishToCampaign publishes e onto this Manager's live session bus when it is
// running campaignID, returning true, or false when idle / running a different
// Campaign. The publish runs OUTSIDE Manager.mu (the session bus's Forward bridge
// re-enters the process bus, whose consumers Resolve back through the Manager —
// holding mu across the publish would deadlock): the bus pointer is captured
// under the lock, then published unlocked. It is the per-Manager leg of
// [Registry.PublishToCampaign].
func (m *Manager) PublishToCampaign(campaignID uuid.UUID, e voiceevent.Event) bool {
	m.mu.Lock()
	var bus *voiceevent.Bus
	for _, as := range m.active {
		if !as.ended && as.campaignID == campaignID {
			bus = as.bus
			break
		}
	}
	m.mu.Unlock()
	if bus == nil {
		return false
	}
	bus.Publish(e)
	return true
}

// Shutdown moves the Manager to its terminal closed state (any later Start
// fails ErrManagerClosed, #157), then cancels any active session and waits for
// its loop to end and the ended_at write to land. The web tier calls it on
// process shutdown, before the DB pool closes, so a SIGTERM never leaves a row
// stuck 'running'. Idempotent: a second call finds no active session.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.closed = true
	sessions := make([]*activeSession, 0, len(m.active))
	for _, as := range m.active {
		sessions = append(sessions, as)
	}
	calls := make([]*planningCall, 0, len(m.planning))
	for _, pc := range m.planning {
		calls = append(calls, pc)
	}
	m.mu.Unlock()
	// Cancel every live session, then wait for each loop to end and its ended_at
	// write to land (#488): a SIGTERM must leave NO Tenant's row stuck 'running'.
	// Planning Calls (ADR-0074) drain with them: no row, but the Bot has to leave
	// the channel and the call's usage has to reach the ledger.
	for _, as := range sessions {
		as.cancel()
	}
	for _, pc := range calls {
		pc.cancel()
	}
	for _, as := range sessions {
		<-as.done
	}
	for _, pc := range calls {
		<-pc.done
	}
}

// Muted reports whether the Agent with agentID is muted in ANY live session,
// satisfying [orchestrator.MuteView] (#211). Agent ids are globally unique (a
// Campaign's roster), and the voice loop that consults this per route belongs to
// exactly one session, so scanning every Tenant's mute set (#488) is correct and
// unambiguous: a muted agent belongs to only one live session's set. It stays
// tenant-free precisely because the loop already knows which agent it is asking
// about. No live session ⇒ always unmuted (the feature is off between sessions).
func (m *Manager) Muted(agentID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, as := range m.active {
		if _, ok := as.muted[agentID]; ok {
			return true
		}
		// An NPC the active Scene leaves out is gated exactly like a muted one
		// (ADR-0072): this view is the whole enforcement on the voice path.
		if _, ok := as.offScene[agentID]; ok {
			return true
		}
	}
	return false
}

// MutedAgentIDs is a sorted snapshot of tenantID's currently-muted Agent ids, or
// nil when that Tenant has no live session. It backs GetSession's reload truth
// (AC5): a mid-session page reload reads the true current mute state from here. It
// routes through that Tenant's [LiveSession] (#448, #488).
func (m *Manager) MutedAgentIDs(tenantID uuid.UUID) []string {
	l := m.Live(tenantID)
	if l == nil {
		return nil
	}
	return l.MutedAgentIDs()
}

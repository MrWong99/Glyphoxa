package session

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/scenebackdrop"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// IntentControl is the web tier's split-mode SessionManager (#491, ADR-0057): in
// a -mode web + -mode voice deployment the web tier does NOT drive the voice loop
// in-process. Instead Start writes a voice_session_intents row and polls the
// claim plane until a -mode voice worker claims and drives it live; Stop flags
// the intent and polls until the worker winds the session down; Active reads the
// Tenant's live intent. It is a drop-in for *Manager on the web tier's RPC
// surface. The live session state lives in the worker, not here, so the live
// controls (mute, say, direct, the Butler's voiced Recap, Stand-in) relay to it
// through the voice_session_controls queue (#503). What has no relay degrades:
// the Highlight replay answers ErrSplitMode, and the muted-set and spend reads
// answer empty.

// IntentControlStore is the claim-plane + voice_sessions surface IntentControl
// needs. *storage.Store satisfies it; tests use a fake.
type IntentControlStore interface {
	CreateVoiceSessionIntent(ctx context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string) (storage.VoiceSessionIntent, error)
	RequestVoiceSessionStop(ctx context.Context, id uuid.UUID) (storage.VoiceSessionIntent, error)
	GetVoiceSessionIntent(ctx context.Context, id uuid.UUID) (storage.VoiceSessionIntent, error)
	GetLiveVoiceSessionIntentForTenant(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionIntent, error)
	GetVoiceSession(ctx context.Context, id uuid.UUID) (storage.VoiceSession, error)
	IsCampaignLiveIntent(ctx context.Context, campaignID uuid.UUID) (bool, error)
	// ReapVoiceSessionIntentIfExpired marks the given claimed/live intent dead when
	// its heartbeat is stale — the zero-worker escape (#491 review item 4): Start
	// unblocks a Tenant whose prior worker died and left a claimed/live row no tick
	// will ever sweep. Returns whether it reaped.
	ReapVoiceSessionIntentIfExpired(ctx context.Context, id uuid.UUID, expiry time.Duration) (bool, error)
	// ReconcileWorkerOrphanedVoiceSessions closes 'running' voice_sessions rows
	// behind a now-terminal intent. IntentControl runs it right after a successful
	// zero-worker reap (#483): the reap marks the intent dead but the bound row
	// would otherwise stay 'running' until some Voice Instance's own reap or boot.
	ReconcileWorkerOrphanedVoiceSessions(ctx context.Context) (int64, error)
	// The requested-control queue (#503): the requester writes a pending control
	// row, polls it to terminal, and best-effort cancels it on budget expiry.
	CreateVoiceSessionControl(ctx context.Context, c storage.VoiceSessionControl) (storage.VoiceSessionControl, error)
	GetVoiceSessionControl(ctx context.Context, id uuid.UUID) (storage.VoiceSessionControl, error)
	CancelPendingVoiceSessionControl(ctx context.Context, id uuid.UUID) (bool, error)
}

// ErrControlPending is returned when the hosting worker has not confirmed a
// relayed live control within the control budget (→ CodeUnavailable): the
// control MAY still execute (a worker mid-execute cannot be recalled), but a
// confirmation is never claimed for it (ADR-0012 — timeout is an error, never a
// claimed success). The requester best-effort cancels the pending row first.
var ErrControlPending = errors.New("session: the voice worker has not confirmed the control yet")

// IntentControlConfig carries IntentControl's poll cadence and budgets (#491). A
// non-positive value takes its default.
type IntentControlConfig struct {
	// Poll is the tick between claim-plane reads while Start/Stop wait. Default 1s.
	Poll time.Duration
	// StartBudget bounds how long Start waits for a worker to drive the intent live
	// before returning ErrIntentPending (the operator retries). Default 20s.
	StartBudget time.Duration
	// StopBudget bounds how long Stop waits for the worker to wind the session down
	// before returning ErrStopPending. Default 30s.
	StopBudget time.Duration
	// Expiry is the heartbeat-staleness horizon (matching the worker's
	// GLYPHOXA_VOICE_HEARTBEAT_EXPIRY): Start reaps a blocking claimed/live intent
	// whose heartbeat is older than this before failing ErrSessionActive — the
	// zero-worker escape (review item 4). Default 30s.
	Expiry time.Duration
	// ControlBudget bounds how long a relayed live control (mute/say/butler-say/
	// direct, #503/ADR-0059) waits for the hosting worker's confirmation before
	// ErrControlPending.
	// Default 15s (env GLYPHOXA_VOICE_CONTROL_BUDGET); it must stay comfortably
	// above the worker heartbeat (default 5s) plus one control execute, since
	// dispatch rides the heartbeat tick.
	ControlBudget time.Duration
}

// IntentControl drives voice sessions through the Postgres claim plane (#491).
type IntentControl struct {
	store IntentControlStore
	log   *slog.Logger
	cfg   IntentControlConfig
	// scenes names a relayed Scene switch's result (ADR-0072); nil reports the
	// Scene by id and off-scene ids only.
	scenes SceneRoster
	// recordings loads VoiceSessionRecording rows for relayed StartRecording /
	// StopRecording and DB-backed ActiveRecording reads (ADR-0081).
	// Auto-detected from store in NewIntentControl when store satisfies
	// [IntentRecordingReader] (*storage.Store does).
	recordings IntentRecordingReader
}

// IntentRecordingReader is the optional recording read surface used by
// IntentControl.StartRecording, StopRecording, and ActiveRecording (ADR-0081).
// *storage.Store satisfies it.
type IntentRecordingReader interface {
	GetRecording(ctx context.Context, tenantID, id uuid.UUID) (storage.VoiceSessionRecording, error)
	GetActiveRecordingForSession(ctx context.Context, voiceSessionID uuid.UUID) (storage.VoiceSessionRecording, error)
}

var _ IntentRecordingReader = (*storage.Store)(nil)

// SetRecordingReader wires the recording read surface for split-mode recording
// controls. Called automatically in NewIntentControl when store satisfies
// [IntentRecordingReader]; exposed for tests.
func (c *IntentControl) SetRecordingReader(r IntentRecordingReader) { c.recordings = r }

// SceneRoster is the read a relayed Scene switch names its result with: the
// Scene and the Campaign's Agents. *storage.Store satisfies it.
type SceneRoster interface {
	SceneStore
	ListAgents(ctx context.Context, campaignID uuid.UUID) ([]storage.Agent, error)
}

// SetScenes wires the read SetScene names its result with. Called once at
// boot, before the control serves.
func (c *IntentControl) SetScenes(s SceneRoster) { c.scenes = s }

// NewIntentControl builds the web tier's split-mode session control over the
// claim-plane store. A non-positive config duration takes its default.
func NewIntentControl(store IntentControlStore, log *slog.Logger, cfg IntentControlConfig) *IntentControl {
	if log == nil {
		log = slog.Default()
	}
	if cfg.Poll <= 0 {
		cfg.Poll = time.Second
	}
	if cfg.StartBudget <= 0 {
		cfg.StartBudget = 20 * time.Second
	}
	if cfg.StopBudget <= 0 {
		cfg.StopBudget = 30 * time.Second
	}
	if cfg.Expiry <= 0 {
		cfg.Expiry = 30 * time.Second
	}
	if cfg.ControlBudget <= 0 {
		cfg.ControlBudget = 15 * time.Second
	}
	ic := &IntentControl{store: store, log: log, cfg: cfg}
	if r, ok := store.(IntentRecordingReader); ok {
		ic.recordings = r
	}
	return ic
}

// StartBudget is how long Start waits for a worker before ErrIntentPending.
// Callers that bound Start with their own ctx size it past this, or the
// friendlier ErrIntentPending can never win the race (S7).
func (c *IntentControl) StartBudget() time.Duration { return c.cfg.StartBudget }

// StopBudget is how long Stop waits for the worker before ErrStopPending; see
// StartBudget.
func (c *IntentControl) StopBudget() time.Duration { return c.cfg.StopBudget }

// Start writes a pending intent for the Tenant's Campaign and polls the claim
// plane until a worker drives it live (returning the loaded voice_sessions row),
// it fails/dies (an error carrying the recorded last_error), or the Start budget
// elapses (ErrIntentPending → the RPC's CodeUnavailable, the operator retries).
// voiceChannelID rides the intent row across the plane so the claiming worker
// joins the picked channel; empty falls back to the Default Voice Channel. A
// duplicate live-per-tenant intent (storage.ErrIntentActive) surfaces as
// ErrSessionActive so the RPC maps it to CodeAlreadyExists exactly like the
// in-process Manager's per-Tenant guard. When what holds the Tenant's voice
// presence is a Planning Call (ADR-0074), or a call start is in flight, the
// refusal is ErrPlanningCallActive, as the Manager's is.
func (c *IntentControl) Start(ctx context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string) (storage.VoiceSession, error) {
	intent, err := c.store.CreateVoiceSessionIntent(ctx, tenantID, campaignID, voiceChannelID)
	if errors.Is(err, storage.ErrIntentActive) {
		// Zero-worker escape (review item 4): the blocking intent may be a dead
		// worker's claimed/live row that no tick will ever sweep. Reap it if its
		// heartbeat is stale, then retry the create ONCE. A still-live row (fresh
		// beat) or an in-flight pending Start is left alone → ErrSessionActive.
		// The reap is the same for a Planning Call's row: it holds the presence
		// the same way.
		blocking, reaped, rerr := c.reapBlockingIfExpired(ctx, tenantID)
		if rerr == nil && reaped {
			intent, err = c.store.CreateVoiceSessionIntent(ctx, tenantID, campaignID, voiceChannelID)
		}
		if errors.Is(err, storage.ErrIntentActive) {
			if !reaped && blocking.Kind == storage.VoiceIntentKindPlanning {
				return storage.VoiceSession{}, ErrPlanningCallActive
			}
			return storage.VoiceSession{}, ErrSessionActive
		}
	}
	if errors.Is(err, storage.ErrPlanningOfferActive) {
		// A Planning Call start of this Tenant is waiting for a worker. It holds
		// no presence yet, but it came first.
		return storage.VoiceSession{}, ErrPlanningCallActive
	}
	if err != nil {
		return storage.VoiceSession{}, fmt.Errorf("session: create voice session intent: %w", err)
	}

	deadline := time.Now().Add(c.cfg.StartBudget)
	ticker := time.NewTicker(c.cfg.Poll)
	defer ticker.Stop()
	for {
		cur, err := c.store.GetVoiceSessionIntent(ctx, intent.ID)
		if err != nil {
			// Abandoning the poll: best-effort cancel the intent (mirrors the deadline
			// path) so a worker booting later never claims a row nobody is watching.
			c.cancelAbandonedIntent(intent.ID)
			return storage.VoiceSession{}, fmt.Errorf("session: poll voice session intent: %w", err)
		}
		switch cur.Status {
		case storage.VoiceIntentLive:
			if cur.VoiceSessionID.Valid {
				vs, err := c.store.GetVoiceSession(ctx, cur.VoiceSessionID.UUID)
				if err != nil {
					return storage.VoiceSession{}, fmt.Errorf("session: load live voice session: %w", err)
				}
				return vs, nil
			}
			// live but the id has not landed yet — keep polling.
		case storage.VoiceIntentFailed, storage.VoiceIntentDead:
			// A typed worker Start refusal crosses the plane as a fail code stamped
			// into last_error (#483 M4): re-map it to the same sentinel — and so the
			// same connect code + actionable message — the -mode all path produces,
			// instead of flattening every refusal into CodeInternal.
			if sentinel, ok := DecodeStartFailure(cur.LastError); ok {
				return storage.VoiceSession{}, fmt.Errorf("session: voice worker could not start the session: %w", sentinel)
			}
			return storage.VoiceSession{}, fmt.Errorf("session: voice worker could not start the session: %s", intentReason(cur))
		case storage.VoiceIntentDone:
			// Stopped before it ever went live (an external stop hit the pending row):
			// a distinct cancelled outcome, NOT the still-queued ErrIntentPending
			// (review item 7).
			return storage.VoiceSession{}, ErrIntentCancelled
		}
		if time.Now().After(deadline) {
			// Budget spent and still not live: CANCEL the pending intent so a retry
			// does not 23505 into a dead-end AlreadyExists and a worker booting later
			// does not claim a stale row nobody is watching (review item 3). Then
			// "try again shortly" is honest. A concurrent claim turns the cancel into
			// a stop_requested the claiming worker honors — also correct.
			if _, cerr := c.store.RequestVoiceSessionStop(ctx, intent.ID); cerr != nil && !errors.Is(cerr, storage.ErrNotFound) {
				c.log.Warn("intent control: cancel pending intent after start timeout", "intent", intent.ID, "err", cerr)
			}
			return storage.VoiceSession{}, ErrIntentPending
		}
		select {
		case <-ctx.Done():
			// The caller abandoned the Start (RPC ctx cancelled): best-effort cancel
			// the intent on a detached ctx — the pending row would otherwise sit for a
			// worker to claim with nobody watching (or linger until the Start budget of
			// a retry sweeps it). A concurrent claim turns this into a stop_requested
			// the claiming worker honors — also correct (same as the deadline path).
			c.cancelAbandonedIntent(intent.ID)
			return storage.VoiceSession{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

// cancelAbandonedIntentTimeout bounds the detached best-effort cancel write when
// Start abandons its poll (ctx cancelled, or a poll error).
const cancelAbandonedIntentTimeout = 3 * time.Second

// cancelAbandonedIntent best-effort cancels an intent Start stopped watching, on
// a detached short ctx (the caller's ctx may already be cancelled). A pending row
// resolves straight to 'done'; a claimed/live one becomes a stop_requested the
// owning worker honors. ErrNotFound (already terminal) is expected and silent.
func (c *IntentControl) cancelAbandonedIntent(intentID uuid.UUID) {
	dctx, cancel := context.WithTimeout(context.Background(), cancelAbandonedIntentTimeout)
	defer cancel()
	if _, err := c.store.RequestVoiceSessionStop(dctx, intentID); err != nil && !errors.Is(err, storage.ErrNotFound) {
		c.log.Warn("intent control: cancel abandoned intent", "intent", intentID, "err", err)
	}
}

// reapBlockingIfExpired reaps the Tenant's current blocking intent when it is a
// claimed/live row whose heartbeat is stale (its worker died) — the single-row
// zero-worker escape (review item 4). A pending or fresh row is left untouched
// (false). It is best-effort: any error is returned so Start falls back to the
// plain ErrSessionActive. The blocking row is returned beside the verdict (the
// zero row when there was none to read), so Start can name what refuses it. It
// is read whatever its kind: a Planning Call's row blocks, and is reaped, like
// a session's.
func (c *IntentControl) reapBlockingIfExpired(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionIntent, bool, error) {
	blocking, err := c.store.GetLiveVoiceSessionIntentForTenant(ctx, tenantID)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.VoiceSessionIntent{}, false, nil // it already cleared — the retry will succeed
	}
	if err != nil {
		return storage.VoiceSessionIntent{}, false, err
	}
	if blocking.Status != storage.VoiceIntentClaimed && blocking.Status != storage.VoiceIntentLive {
		return blocking, false, nil // pending: an in-flight Start owns it, not a dead worker
	}
	reaped, err := c.store.ReapVoiceSessionIntentIfExpired(ctx, blocking.ID, c.cfg.Expiry)
	if err != nil || !reaped {
		return blocking, reaped, err
	}
	// The reap just made the intent terminal: close the 'running' voice_sessions
	// row it bound NOW (#483, mirroring the claim loop's after-reap reconcile) —
	// with zero healthy workers no claim tick would sweep it, so it would sit
	// 'running' until some Voice Instance's next boot. Best-effort: the reap
	// already unblocked the Tenant, and any worker's boot reconcile is the backstop.
	if _, rerr := c.store.ReconcileWorkerOrphanedVoiceSessions(ctx); rerr != nil {
		c.log.Warn("intent control: reconcile orphaned sessions after reap", "err", rerr)
	}
	return blocking, true, nil
}

// liveSessionIntent returns the Tenant's non-terminal Voice Session intent
// (pending, claimed or live), or storage.ErrNotFound when it has none. The row
// holding the Tenant's voice presence may be a Planning Call's (ADR-0074):
// that is not a Voice Session, so it reads as none here, and no stop, control
// or status of the Voice Session ever acts on a call. A call is stopped
// through the Planning Call control.
//
// Only the session kind is admitted (an empty kind is a row from before the
// column, a session's). A kind this binary does not know is one a later
// release added while this one still runs, and is left alone like a call.
func (c *IntentControl) liveSessionIntent(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionIntent, error) {
	live, err := c.store.GetLiveVoiceSessionIntentForTenant(ctx, tenantID)
	if err != nil {
		return storage.VoiceSessionIntent{}, err
	}
	if live.Kind != "" && live.Kind != storage.VoiceIntentKindSession {
		return storage.VoiceSessionIntent{}, storage.ErrNotFound
	}
	return live, nil
}

// Stop flags the Tenant's live intent for the owning worker to wind down and
// polls until the intent goes terminal (done/dead/failed) or the Stop budget
// elapses, returning the closed voice_sessions row when one is bound. No live
// intent for the Tenant is ErrNoActiveSession.
func (c *IntentControl) Stop(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSession, error) {
	live, err := c.liveSessionIntent(ctx, tenantID)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.VoiceSession{}, ErrNoActiveSession
	}
	if err != nil {
		return storage.VoiceSession{}, fmt.Errorf("session: load live intent: %w", err)
	}

	// Zero-worker escape for Stop (#483 L1, mirroring Start's review-item-4 reap):
	// the "live" intent may be a dead worker's claimed/live row whose heartbeat no
	// tick will ever sweep — a Stop against it would poll out its budget and return
	// ErrStopPending forever. Reap it if its heartbeat is already stale: the intent
	// is then terminal, its orphaned 'running' row is closed, and the Stop resolves
	// instead of dead-ending. A fresh heartbeat (a live worker) skips this and the
	// normal stop_requested handshake below proceeds.
	if live.Status == storage.VoiceIntentClaimed || live.Status == storage.VoiceIntentLive {
		if reaped, rerr := c.store.ReapVoiceSessionIntentIfExpired(ctx, live.ID, c.cfg.Expiry); rerr == nil && reaped {
			if _, rerr := c.store.ReconcileWorkerOrphanedVoiceSessions(ctx); rerr != nil {
				c.log.Warn("intent control: reconcile orphaned sessions after stop reap", "err", rerr)
			}
			cur, gerr := c.store.GetVoiceSessionIntent(ctx, live.ID)
			if gerr != nil {
				return storage.VoiceSession{}, fmt.Errorf("session: reload reaped intent on stop: %w", gerr)
			}
			return c.loadRow(ctx, cur)
		}
	}

	if _, err := c.store.RequestVoiceSessionStop(ctx, live.ID); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return storage.VoiceSession{}, fmt.Errorf("session: request voice session stop: %w", err)
	}

	deadline := time.Now().Add(c.cfg.StopBudget)
	ticker := time.NewTicker(c.cfg.Poll)
	defer ticker.Stop()
	for {
		cur, err := c.store.GetVoiceSessionIntent(ctx, live.ID)
		if err != nil {
			return storage.VoiceSession{}, fmt.Errorf("session: poll intent on stop: %w", err)
		}
		if isIntentTerminal(cur.Status) {
			return c.loadRow(ctx, cur)
		}
		if time.Now().After(deadline) {
			// The worker has not confirmed within the budget: the session may still be
			// running, so surface an error (→ CodeUnavailable, retry) rather than a
			// false success carrying a still-'running' row (review item 7).
			return storage.VoiceSession{}, ErrStopPending
		}
		select {
		case <-ctx.Done():
			return storage.VoiceSession{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

// BoundCampaign reports the Campaign of the Tenant's non-terminal intent — the
// SAME row Stop acts on (pending, claimed or live), not Active's live-only
// view — so the web's Campaign Scope guard (#692) never refuses a scoped Stop
// of a queued start. ok is false when the Tenant has none.
func (c *IntentControl) BoundCampaign(ctx context.Context, tenantID uuid.UUID) (uuid.UUID, bool, error) {
	live, err := c.liveSessionIntent(ctx, tenantID)
	if errors.Is(err, storage.ErrNotFound) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, err
	}
	return live.CampaignID, true, nil
}

// Active reports the Tenant's LIVE Voice Session (the split-mode read backing
// GetSession / searchCampaign): a live intent with its voice_sessions row loaded.
// A pending/claimed intent (not yet live) reports no active session — the screen
// shows idle until the worker joins. No intent at all is likewise not-active.
func (c *IntentControl) Active(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error) {
	live, err := c.liveSessionIntent(ctx, tenantID)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.VoiceSession{}, false, nil
	}
	if err != nil {
		return storage.VoiceSession{}, false, err
	}
	if live.Status != storage.VoiceIntentLive || !live.VoiceSessionID.Valid {
		return storage.VoiceSession{}, false, nil
	}
	vs, err := c.store.GetVoiceSession(ctx, live.VoiceSessionID.UUID)
	if err != nil {
		return storage.VoiceSession{}, false, err
	}
	return vs, true, nil
}

// IsCampaignLive reports whether campaignID has a live intent anywhere in the
// pool — the split-mode archive/delete guard (#491). Errors degrade to false
// (the guard is a safety net; a DB blip should not falsely block, and the RPC
// re-reads). ctx-free to match the *Manager seam the web servers wire.
func (c *IntentControl) IsCampaignLive(campaignID uuid.UUID) bool {
	live, err := c.store.IsCampaignLiveIntent(context.Background(), campaignID)
	if err != nil {
		c.log.Warn("intent control: campaign live-guard read", "campaign", campaignID, "err", err)
		return false
	}
	return live
}

// The live-session controls below relay through the claim plane (#503): the
// requester writes a voice_session_controls row the HOSTING worker drains on its
// heartbeat tick, and polls it to a terminal status — the stop_requested
// handshake's shape, ADR-0051's write-then-poll precedent. NOTE: ADR-0057's
// consequence "a voice pod split from the web tier … has no mute/say RPCs" is
// SUPERSEDED by this relay per the SaaS directive on #503 (see the ADR's
// Amendments); the dispatch itself still never moves the session (ADR-0006/0057
// (e)) — only the owning worker's own loop executes the row.

// SetAgentMute relays a per-Agent mute to the hosting worker (#503).
func (c *IntentControl) SetAgentMute(ctx context.Context, tenantID uuid.UUID, agentID string, muted bool) ([]string, error) {
	return c.relayControl(ctx, tenantID, storage.VoiceSessionControl{
		Kind: storage.VoiceControlMuteAgent, AgentID: agentID, Muted: muted,
	})
}

// SetAllMute relays an all-Agents mute to the hosting worker (#503).
func (c *IntentControl) SetAllMute(ctx context.Context, tenantID uuid.UUID, muted bool) ([]string, error) {
	return c.relayControl(ctx, tenantID, storage.VoiceSessionControl{
		Kind: storage.VoiceControlMuteAll, Muted: muted,
	})
}

// SayAs relays GM puppeteering to the hosting worker (#503): the queue drains in
// (created_at, id) order, so two says land in request order.
func (c *IntentControl) SayAs(ctx context.Context, tenantID uuid.UUID, agentID, text string) error {
	_, err := c.relayControl(ctx, tenantID, storage.VoiceSessionControl{
		Kind: storage.VoiceControlSay, AgentID: agentID, SayText: text,
	})
	return err
}

// SpeakAsButler relays a Butler utterance (the voiced-recap on-ramp, #503).
func (c *IntentControl) SpeakAsButler(ctx context.Context, tenantID uuid.UUID, text string) error {
	_, err := c.relayControl(ctx, tenantID, storage.VoiceSessionControl{
		Kind: storage.VoiceControlButlerSay, SayText: text,
	})
	return err
}

// DirectAs relays a GM directive set/clear to the hosting worker (ADR-0059):
// text carries the directive (” clears), turns the committed-turn bound (0 =
// sticky). Like say, the (created_at, id) drain order keeps a replace issued
// after a clear landing in request order.
func (c *IntentControl) DirectAs(ctx context.Context, tenantID uuid.UUID, agentID, text string, turns int) error {
	_, err := c.relayControl(ctx, tenantID, storage.VoiceSessionControl{
		Kind: storage.VoiceControlDirect, AgentID: agentID, SayText: text, DirectTurns: turns,
	})
	return err
}

// SetStandIn relays a Stand-in activation or deactivation to the hosting worker
// (ADR-0066) and returns the resulting active Character ids. The row carries the
// Character id in AgentID and the wanted state in Muted. A worker that predates
// the verb fails it as an unknown control kind — an honest failure.
func (c *IntentControl) SetStandIn(ctx context.Context, tenantID uuid.UUID, characterID string, active bool) ([]string, error) {
	return c.relayControl(ctx, tenantID, storage.VoiceSessionControl{
		Kind: storage.VoiceControlStandIn, AgentID: characterID, Muted: active,
	})
}

// ClipHighlight relays a manual GM `/clip [seconds]` request to the hosting
// voice worker (#694): DirectTurns carries the clamped duration in seconds and
// result_ids[0] carries back the actual clipped duration.
func (c *IntentControl) ClipHighlight(ctx context.Context, tenantID uuid.UUID, seconds int) (ClipResult, error) {
	sec := highlight.ClampClipSeconds(seconds)
	resIDs, err := c.relayControl(ctx, tenantID, storage.VoiceSessionControl{
		Kind:        storage.VoiceControlClip,
		DirectTurns: sec,
	})
	if err != nil {
		return ClipResult{}, err
	}
	if len(resIDs) > 0 {
		if n, perr := strconv.Atoi(resIDs[0]); perr == nil && n > 0 {
			sec = n
		}
	}
	return ClipResult{Seconds: sec}, nil
}

// StartRecording relays a GM recording start to the hosting voice worker
// (ADR-0081) and loads the created voice_session_recording row returned in
// result_ids[0].
func (c *IntentControl) StartRecording(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionRecording, error) {
	resIDs, err := c.relayControl(ctx, tenantID, storage.VoiceSessionControl{
		Kind: storage.VoiceControlRecordStart,
	})
	if err != nil {
		return storage.VoiceSessionRecording{}, err
	}
	return c.loadRelayedRecording(ctx, tenantID, resIDs)
}

// StopRecording relays a GM recording stop to the hosting voice worker
// (ADR-0081) and loads the finalized voice_session_recording row returned in
// result_ids[0].
func (c *IntentControl) StopRecording(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionRecording, error) {
	resIDs, err := c.relayControl(ctx, tenantID, storage.VoiceSessionControl{
		Kind: storage.VoiceControlRecordStop,
	})
	if err != nil {
		return storage.VoiceSessionRecording{}, err
	}
	return c.loadRelayedRecording(ctx, tenantID, resIDs)
}

// ActiveRecording reads the live Voice Session's active recording directly
// from durable Postgres storage (ADR-0081), so split-mode web replicas report
// the exact same active recording status as -mode all with zero degradation.
func (c *IntentControl) ActiveRecording(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionRecording, bool, error) {
	live, err := c.liveSessionIntent(ctx, tenantID)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.VoiceSessionRecording{}, false, nil
	}
	if err != nil {
		return storage.VoiceSessionRecording{}, false, fmt.Errorf("session: load live intent for active recording: %w", err)
	}
	if live.Status != storage.VoiceIntentLive || !live.VoiceSessionID.Valid || c.recordings == nil {
		return storage.VoiceSessionRecording{}, false, nil
	}
	rec, err := c.recordings.GetActiveRecordingForSession(ctx, live.VoiceSessionID.UUID)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.VoiceSessionRecording{}, false, nil
	}
	if err != nil {
		return storage.VoiceSessionRecording{}, false, fmt.Errorf("session: load active recording: %w", err)
	}
	return rec, true, nil
}

func (c *IntentControl) loadRelayedRecording(ctx context.Context, tenantID uuid.UUID, resIDs []string) (storage.VoiceSessionRecording, error) {
	if len(resIDs) == 0 {
		return storage.VoiceSessionRecording{}, fmt.Errorf("session: voice worker returned no recording id")
	}
	id, err := uuid.Parse(resIDs[0])
	if err != nil {
		return storage.VoiceSessionRecording{}, fmt.Errorf("session: invalid recording id %q from worker: %w", resIDs[0], err)
	}
	if c.recordings == nil {
		return storage.VoiceSessionRecording{ID: id, TenantID: tenantID}, nil
	}
	rec, err := c.recordings.GetRecording(ctx, tenantID, id)
	if err != nil {
		return storage.VoiceSessionRecording{}, fmt.Errorf("session: load recording %s: %w", id, err)
	}
	return rec, nil
}

// SetScene relays a Scene switch to the hosting worker (ADR-0072): the row
// carries the Scene id in AgentID (” ends the Scene) and comes back with the
// off-scene ids. The worker holds the snapshot; this side names the result
// from the Scene as stored now, which can differ from the snapshot only if the
// Scene was edited in the same instant. A worker that predates the verb fails
// it as an unknown control kind.
func (c *IntentControl) SetScene(ctx context.Context, tenantID uuid.UUID, sceneID string) (SceneState, error) {
	off, err := c.relayControl(ctx, tenantID, storage.VoiceSessionControl{
		Kind: storage.VoiceControlScene, AgentID: sceneID,
	})
	if err != nil {
		return SceneState{}, err
	}
	if sceneID == "" {
		return SceneState{}, nil
	}
	st := SceneState{Active: &ActiveScene{ID: sceneID, Members: []SceneMember{}}, OffAgentIDs: off}
	if c.scenes == nil {
		return st, nil
	}
	id, perr := uuid.Parse(sceneID)
	live, lerr := c.liveSessionIntent(ctx, tenantID)
	if perr != nil || lerr != nil {
		return st, nil
	}
	sc, err := c.scenes.GetScene(ctx, live.CampaignID, id)
	if err != nil {
		c.log.Warn("intent control: name the relayed scene", "scene", sceneID, "err", err)
		return st, nil
	}
	st.Active.Name, st.Active.Note = sc.Name, sc.Note
	st.Active.HasBackdrop = sc.HasBackdrop()
	st.Active.BackdropRev = scenebackdrop.Rev(sc.BackdropBlobKey, sc.BackdropUpdatedAt)
	offSet := make(map[string]struct{}, len(off))
	for _, o := range off {
		offSet[o] = struct{}{}
	}
	agents, err := c.scenes.ListAgents(ctx, live.CampaignID)
	if err != nil {
		// Without the roster the members cannot be named or filtered. Report
		// them by id alone; a caller that prints names sees there are none.
		c.log.Warn("intent control: name the relayed scene's members", "scene", sceneID, "err", err)
		for _, a := range sc.AgentIDs {
			if _, gone := offSet[a.String()]; !gone {
				st.Active.Members = append(st.Active.Members, SceneMember{ID: a.String()})
			}
		}
		return st, nil
	}
	// The same line-up LiveSession.loadScene snapshots: the Scene's members
	// that are voiced Character NPCs, minus the ones the worker reports off.
	names := make(map[uuid.UUID]string, len(agents))
	for _, a := range voicedAgents(agents) {
		names[a.ID] = a.Name
	}
	for _, a := range sc.AgentIDs {
		name, voiced := names[a]
		if _, gone := offSet[a.String()]; gone || !voiced {
			continue
		}
		st.Active.Members = append(st.Active.Members, SceneMember{ID: a.String(), Name: name})
	}
	slices.SortStableFunc(st.Active.Members, func(a, b SceneMember) int {
		return cmp.Or(
			cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)),
			cmp.Compare(a.ID, b.ID),
		)
	})
	return st, nil
}

// relayControl runs one control through the claim plane: find the Tenant's LIVE
// intent (anything else is ErrNoActiveSession — a control never targets a
// pending/claimed row whose session does not exist yet), write the pending row,
// and poll it to terminal within the control budget. A worker 'failed' with an
// encoded fail code re-maps to the same sentinel the -mode all path returns;
// an uncoded failure surfaces verbatim. Budget expiry best-effort cancels the
// pending row and returns ErrControlPending — never a claimed success
// (ADR-0012); a worker already mid-execute may still apply the control, which
// the honest "not confirmed" wording covers.
func (c *IntentControl) relayControl(ctx context.Context, tenantID uuid.UUID, ctrl storage.VoiceSessionControl) ([]string, error) {
	intent, err := c.liveSessionIntent(ctx, tenantID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, ErrNoActiveSession
	}
	if err != nil {
		return nil, fmt.Errorf("session: load live intent for control: %w", err)
	}
	if intent.Status != storage.VoiceIntentLive {
		return nil, ErrNoActiveSession
	}

	ctrl.IntentID = intent.ID
	ctrl.TenantID = tenantID
	row, err := c.store.CreateVoiceSessionControl(ctx, ctrl)
	if err != nil {
		return nil, fmt.Errorf("session: create voice session control: %w", err)
	}

	deadline := time.Now().Add(c.cfg.ControlBudget)
	ticker := time.NewTicker(c.cfg.Poll)
	defer ticker.Stop()
	for {
		cur, err := c.store.GetVoiceSessionControl(ctx, row.ID)
		if err != nil {
			c.cancelPendingControl(row.ID)
			return nil, fmt.Errorf("session: poll voice session control: %w", err)
		}
		switch cur.Status {
		case storage.VoiceControlDone:
			return cur.ResultIDs, nil
		case storage.VoiceControlFailed:
			if sentinel, ok := DecodeControlFailure(cur.LastError); ok {
				return nil, sentinel
			}
			return nil, fmt.Errorf("session: worker could not apply control: %s", cur.LastError)
		}
		if time.Now().After(deadline) {
			c.cancelPendingControl(row.ID)
			return nil, ErrControlPending
		}
		select {
		case <-ctx.Done():
			c.cancelPendingControl(row.ID)
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// cancelPendingControl best-effort fails a pending control the requester stopped
// watching, on a detached short ctx (the fenced write loses cleanly when the
// worker finished first — the row is settled either way).
func (c *IntentControl) cancelPendingControl(id uuid.UUID) {
	dctx, cancel := context.WithTimeout(context.Background(), cancelAbandonedIntentTimeout)
	defer cancel()
	if _, err := c.store.CancelPendingVoiceSessionControl(dctx, id); err != nil {
		c.log.Warn("intent control: cancel pending control", "control", id, "err", err)
	}
}

// ActiveVoiceChannelID reports the explicit voice-channel pick the Tenant's
// LIVE intent carried, the split-mode sibling of Manager.ActiveVoiceChannelID.
// ok is false when no intent is live or the live intent carried no pick — the
// caller then falls back to the stored Default Voice Channel, which matches the
// channel the worker joined UNLESS the default was re-saved mid-session (a
// known soft-read imprecision: the intent row records only the explicit pick,
// not the default it resolved to at claim time). Defensive today — the member
// lister that consumes this seam is wired only where presence runs in-process
// (the Manager path); it reads on a detached background ctx like the sibling
// IsCampaignLive claim-plane read, and errors degrade to false (the
// members read is a soft feature).
func (c *IntentControl) ActiveVoiceChannelID(tenantID uuid.UUID) (string, bool) {
	live, err := c.liveSessionIntent(context.Background(), tenantID)
	if err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			c.log.Warn("intent control: active voice channel read", "tenant", tenantID, "err", err)
		}
		return "", false
	}
	if live.Status != storage.VoiceIntentLive || live.VoiceChannelID == "" {
		return "", false
	}
	return live.VoiceChannelID, true
}

// MutedAgentIDs stays Manager-only (#491/#503 known gap): the web panel's muted
// set reads degrade to nil in a split deployment (out of #503's AC scope).
func (c *IntentControl) MutedAgentIDs(uuid.UUID) []string { return nil }

// Scene stays Manager-only like MutedAgentIDs (ADR-0072, the #503 known
// gap): the split web tier holds no live state, so it reports no Scene and
// says the layer is not known, which GetSession passes on as scene_known =
// false. The switch itself relays ([IntentControl.SetScene]).
func (c *IntentControl) Scene(uuid.UUID) (SceneState, bool) { return SceneState{}, false }

// Spend is Manager-only (#491): the zero Status on the web tier of a split
// deployment (the live meter rides the worker; the durable ledger is the truth).
func (c *IntentControl) Spend(uuid.UUID) spend.Status { return spend.Status{} }

// ReplayHighlight is Manager-only (#491; #503 known gap — the highlight-replay
// relay is out of AC scope): a live-channel replay needs the worker's outbound
// pump, so it is ErrSplitMode on the web tier of a split deployment.
func (c *IntentControl) ReplayHighlight(context.Context, uuid.UUID, string) error {
	return ErrSplitMode
}

// loadRow loads the voice_sessions row an intent bound, or the zero VoiceSession
// (nil id) when the intent never went live (no worker claimed it).
func (c *IntentControl) loadRow(ctx context.Context, intent storage.VoiceSessionIntent) (storage.VoiceSession, error) {
	if !intent.VoiceSessionID.Valid {
		return storage.VoiceSession{}, nil
	}
	vs, err := c.store.GetVoiceSession(ctx, intent.VoiceSessionID.UUID)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.VoiceSession{}, nil
	}
	if err != nil {
		return storage.VoiceSession{}, fmt.Errorf("session: load voice session row: %w", err)
	}
	return vs, nil
}

// isIntentTerminal reports whether a status is a settled end state.
func isIntentTerminal(s storage.VoiceSessionIntentStatus) bool {
	switch s {
	case storage.VoiceIntentDone, storage.VoiceIntentDead, storage.VoiceIntentFailed:
		return true
	default:
		return false
	}
}

// intentReason renders an intent's failure cause for the Start error: its
// recorded last_error, or a generic phrase naming the terminal status.
func intentReason(intent storage.VoiceSessionIntent) string {
	if intent.LastError != "" {
		return intent.LastError
	}
	return string(intent.Status)
}

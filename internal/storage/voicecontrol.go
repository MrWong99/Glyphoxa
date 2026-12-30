package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Cross-pod live voice controls (#503, ADR-0057): the requested-control queue
// hanging off the voice_session_intents claim plane. A requester (the presence
// owner dispatching a slash command, or the split web tier's RPC) writes a
// pending row; the worker HOSTING the intent's session drains all pending rows
// in (created_at, id) order on its heartbeat tick, executes each against its
// LOCAL Manager, and writes the terminal status (done/failed) the requester
// polls to. DB-write-then-poll only — no LISTEN/NOTIFY (ADR-0057 (b)); a
// control row never re-targets another instance (ADR-0006/0057 (e)). Terminal
// writes are fenced WHERE status='pending' so a lost race yields ErrNotFound,
// mirroring the intent-row idiom.
//
// PRIVACY: say_text carries what an NPC is made to say, a Recap the Butler
// reads, or a GM Directive note (ADR-0059: never persisted). The queue is their
// transport, so the row holds the text only while the control is in flight:
// every terminal write (Finish, Cancel, the sweep) blanks say_text in the same
// statement. The hosting worker has the text from its pending→executing claim
// (StartVoiceSessionControl) and nothing reads it from a settled row.
//
// The terminal writes only cover rows THIS binary settles. A row settled by a
// release before the rule (the relay has carried text since #503), or by a
// worker still on that release during a rolling upgrade, keeps its text; there
// is no migration for it. ScrubSettledVoiceSessionControlText is the backstop:
// the claim loop runs it at start and then periodically, so such a row is
// blanked by the first upgraded voice worker.

// VoiceSessionControlKind names one control verb.
type VoiceSessionControlKind string

const (
	// VoiceControlMuteAgent mutes/unmutes one voiced Agent (Manager.SetAgentMute).
	VoiceControlMuteAgent VoiceSessionControlKind = "mute_agent"
	// VoiceControlMuteAll mutes/unmutes every voiced Agent (Manager.SetAllMute).
	VoiceControlMuteAll VoiceSessionControlKind = "mute_all"
	// VoiceControlSay makes one voiced Agent speak SayText (Manager.SayAs).
	VoiceControlSay VoiceSessionControlKind = "say"
	// VoiceControlButlerSay makes the Butler speak SayText (Manager.SpeakAsButler)
	// — the voiced-recap relay.
	VoiceControlButlerSay VoiceSessionControlKind = "butler_say"
	// VoiceControlDirect sets/clears one Agent's GM directive (Manager.DirectAs,
	// ADR-0059): SayText carries the directive text ('' clears), DirectTurns the
	// committed-turn bound (0 = sticky until cleared/replaced/session end).
	VoiceControlDirect VoiceSessionControlKind = "direct"
	// VoiceControlStandIn activates/deactivates one Stand-in (Manager.SetStandIn,
	// ADR-0066): AgentID carries the CHARACTER id, Muted the requested state
	// (true = active), and ResultIDs the resulting active Character id set.
	VoiceControlStandIn VoiceSessionControlKind = "standin"
	// VoiceControlScene switches the live session's Scene (Manager.SetScene,
	// ADR-0072): AgentID carries the SCENE id ('' ends the Scene), and
	// ResultIDs the resulting off-scene Agent ids. The hosting worker loads the
	// Scene itself. The kind column is free text, so no migration.
	VoiceControlScene VoiceSessionControlKind = "scene"
	// VoiceControlClip cuts the last N seconds from the live session's Rollover
	// Tape into a Highlight Candidate (Manager.ClipHighlight, #694): DirectTurns
	// carries the requested duration in seconds (0 = default 45s, clamped
	// 15..120), and ResultIDs returns [clampedSeconds]. Free-text kind, no migration.
	VoiceControlClip VoiceSessionControlKind = "clip"
	// VoiceControlRecordStart begins a GM-controlled audio recording of the live
	// Voice Session (Manager.StartRecording): ResultIDs returns [recordingID].
	// Free-text kind, no migration.
	VoiceControlRecordStart VoiceSessionControlKind = "record_start"
	// VoiceControlRecordStop stops and finalizes the active audio recording of
	// the live Voice Session (Manager.StopRecording): ResultIDs returns
	// [recordingID]. Free-text kind, no migration.
	VoiceControlRecordStop VoiceSessionControlKind = "record_stop"
)

// VoiceSessionControlStatus is a control row's lifecycle state.
type VoiceSessionControlStatus string

const (
	// VoiceControlPending: written by the requester, not yet claimed.
	VoiceControlPending VoiceSessionControlStatus = "pending"
	// VoiceControlExecuting: the hosting worker fenced a pending→executing claim
	// and is running the verb. A transient finish-write failure leaves the row
	// here (never back to pending), so it can never re-dispatch (#503 FIX1 — say
	// is not idempotent); the requester treats it as non-terminal and keeps
	// polling, and the sweep retires a row stranded here.
	VoiceControlExecuting VoiceSessionControlStatus = "executing"
	// VoiceControlDone: the hosting worker executed it successfully.
	VoiceControlDone VoiceSessionControlStatus = "done"
	// VoiceControlFailed: execution failed (LastError carries the encoded cause),
	// the requester timed out, or the session ended with the row unfinished.
	VoiceControlFailed VoiceSessionControlStatus = "failed"
)

// VoiceSessionControl is one row of the requested-control queue (#503).
type VoiceSessionControl struct {
	ID       uuid.UUID
	IntentID uuid.UUID
	TenantID uuid.UUID
	Kind     VoiceSessionControlKind
	AgentID  string
	// SayText is the text of a say, butler_say or direct control. It is set
	// while the row is pending or executing and blank once the row is terminal.
	SayText string
	Muted   bool
	// DirectTurns is the 'direct' verb's committed-turn bound (ADR-0059): how
	// many of the Agent's committed turns the directive rides; 0 = sticky.
	DirectTurns int
	Status      VoiceSessionControlStatus
	ResultIDs   []string
	LastError   string
	CreatedAt   time.Time
	StartedAt   *time.Time
	EndedAt     *time.Time
}

const voiceControlColumns = `
	id, intent_id, tenant_id, kind, agent_id, say_text, muted, direct_turns,
	status, result_ids, last_error, created_at, started_at, ended_at`

func scanVoiceSessionControl(row pgx.Row) (VoiceSessionControl, error) {
	var c VoiceSessionControl
	err := row.Scan(
		&c.ID, &c.IntentID, &c.TenantID, &c.Kind, &c.AgentID, &c.SayText, &c.Muted, &c.DirectTurns,
		&c.Status, &c.ResultIDs, &c.LastError, &c.CreatedAt, &c.StartedAt, &c.EndedAt,
	)
	return c, err
}

// voiceControlNoSessionCause is the ENCODED last_error the sweep stamps on a
// control orphaned by a terminal intent (#503 FIX3): it mirrors
// session.EncodeControlFailure(ErrNoActiveSession)'s "code=<code>: <msg>" wire
// form (session.failCodePrefix + "no_active_session") so the requester's
// session.DecodeControlFailure re-maps it to ErrNoActiveSession and the GM sees
// the plain "No Voice Session is active." guard, not a raw error chain. Kept in
// sync with session's failcode vocabulary (a storage-layer sweep cannot import
// the session package); a round-trip test guards the drift.
const voiceControlNoSessionCause = "code=no_active_session: session ended"

// CreateVoiceSessionControl writes a pending control row for an intent and
// returns it. The requester then polls GetVoiceSessionControl until the hosting
// worker writes a terminal status.
func (s *Store) CreateVoiceSessionControl(ctx context.Context, c VoiceSessionControl) (VoiceSessionControl, error) {
	row := s.db.QueryRow(ctx,
		`INSERT INTO voice_session_controls (intent_id, tenant_id, kind, agent_id, say_text, muted, direct_turns)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 RETURNING `+voiceControlColumns,
		c.IntentID, c.TenantID, c.Kind, c.AgentID, c.SayText, c.Muted, c.DirectTurns)
	out, err := scanVoiceSessionControl(row)
	if err != nil {
		return VoiceSessionControl{}, fmt.Errorf("storage: create voice session control for intent %s: %w", c.IntentID, err)
	}
	return out, nil
}

// ListPendingVoiceSessionControls returns an intent's pending control rows in
// (created_at, id) order — the hosting worker's per-heartbeat drain scan. The
// order matters for 'say' (utterances must land in request order); mutes are
// idempotent so the queue is harmless for them.
func (s *Store) ListPendingVoiceSessionControls(ctx context.Context, intentID uuid.UUID) ([]VoiceSessionControl, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+voiceControlColumns+`
		   FROM voice_session_controls
		  WHERE intent_id = $1 AND status = 'pending'
		  ORDER BY created_at, id`, intentID)
	if err != nil {
		return nil, fmt.Errorf("storage: list pending voice session controls for intent %s: %w", intentID, err)
	}
	defer rows.Close()
	var out []VoiceSessionControl
	for rows.Next() {
		c, err := scanVoiceSessionControl(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan voice session control: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list pending voice session controls for intent %s: %w", intentID, err)
	}
	return out, nil
}

// StartVoiceSessionControl fences the hosting worker's pending→executing CLAIM
// before it runs the verb (#503 FIX1): a transient finish-write failure then
// leaves the row 'executing' (never back to 'pending'), so it can never be
// re-listed and re-dispatched — say publishes exactly once. Fenced WHERE
// status='pending': a second claim, a cancelled row, or a swept row matches
// nothing and yields ErrNotFound (the worker skips it). Stamps started_at for
// the stale-executing sweep.
func (s *Store) StartVoiceSessionControl(ctx context.Context, id uuid.UUID) (VoiceSessionControl, error) {
	row := s.db.QueryRow(ctx,
		`UPDATE voice_session_controls
		    SET status = 'executing', started_at = now()
		  WHERE id = $1 AND status = 'pending'
		 RETURNING `+voiceControlColumns,
		id)
	c, err := scanVoiceSessionControl(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionControl{}, ErrNotFound
	}
	if err != nil {
		return VoiceSessionControl{}, fmt.Errorf("storage: start voice session control %s: %w", id, err)
	}
	return c, nil
}

// FinishVoiceSessionControl writes a control's terminal state (done/failed) with
// its result ids / last_error and ended_at = now(). Fenced WHERE
// status='executing' (the worker must have claimed it via
// StartVoiceSessionControl first) so a lost race (the sweep won a stale
// executing row) yields ErrNotFound and the caller does not overwrite a settled
// row. It blanks say_text: the control is over, so its text goes.
func (s *Store) FinishVoiceSessionControl(ctx context.Context, id uuid.UUID, status VoiceSessionControlStatus, resultIDs []string, lastError string) (VoiceSessionControl, error) {
	if resultIDs == nil {
		resultIDs = []string{}
	}
	row := s.db.QueryRow(ctx,
		`UPDATE voice_session_controls
		    SET status = $2, result_ids = $3, last_error = $4, ended_at = now(), say_text = ''
		  WHERE id = $1 AND status = 'executing'
		 RETURNING `+voiceControlColumns,
		id, status, resultIDs, lastError)
	c, err := scanVoiceSessionControl(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionControl{}, ErrNotFound
	}
	if err != nil {
		return VoiceSessionControl{}, fmt.Errorf("storage: finish voice session control %s: %w", id, err)
	}
	return c, nil
}

// GetVoiceSessionControl loads one control row by id, or ErrNotFound — the
// requester's poll read.
func (s *Store) GetVoiceSessionControl(ctx context.Context, id uuid.UUID) (VoiceSessionControl, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+voiceControlColumns+` FROM voice_session_controls WHERE id = $1`, id)
	c, err := scanVoiceSessionControl(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionControl{}, ErrNotFound
	}
	if err != nil {
		return VoiceSessionControl{}, fmt.Errorf("storage: get voice session control %s: %w", id, err)
	}
	return c, nil
}

// CancelPendingVoiceSessionControl fails a still-pending control with
// 'requester timed out' — the requester's budget-expiry best-effort cancel.
// Fenced WHERE status='pending': a row the worker already finished is left
// untouched and false is returned (the worker won the race; the requester's
// honest "not confirmed" reply stands either way). A cancelled row is never
// executed, so its say_text is blanked with it.
func (s *Store) CancelPendingVoiceSessionControl(ctx context.Context, id uuid.UUID) (bool, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE voice_session_controls
		    SET status = 'failed', last_error = 'requester timed out', ended_at = now(), say_text = ''
		  WHERE id = $1 AND status = 'pending'`, id)
	if err != nil {
		return false, fmt.Errorf("storage: cancel pending voice session control %s: %w", id, err)
	}
	return tag.RowsAffected() > 0, nil
}

// SweepOrphanedVoiceSessionControls retires unfinished (pending/executing)
// control rows the worker will never complete (#503), run each claim-loop tick.
// Two arms:
//
//  1. Rows whose intent is already TERMINAL (done/dead/failed) — controls are
//     never dispatched during a wind-down (dispatch is gated on the session
//     being live), so a stopping session's stragglers die here with the ENCODED
//     no_active_session cause (FIX3) so the requester decodes it to
//     ErrNoActiveSession and the GM sees the plain guard.
//  2. 'executing' rows of a still-live intent stranded past executingStale (a
//     finish-write blip with the requester already gone) — the bounded recovery
//     that keeps such a row from sitting forever (FIX1). Its cause is a plain
//     stall message (uncoded, surfaced verbatim to any late poller).
//
// Both arms blank say_text with the terminal write. Returns how many rows were
// failed.
func (s *Store) SweepOrphanedVoiceSessionControls(ctx context.Context, executingStale time.Duration) (int64, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE voice_session_controls c
		    SET status = 'failed',
		        last_error = CASE
		            WHEN EXISTS (
		                  SELECT 1 FROM voice_session_intents i
		                   WHERE i.id = c.intent_id
		                     AND i.status IN ('done', 'dead', 'failed')
		            ) THEN $1
		            ELSE 'control execution stalled on the hosting worker'
		        END,
		        ended_at = now(),
		        say_text = ''
		  WHERE c.status IN ('pending', 'executing')
		    AND (
		         EXISTS (
		               SELECT 1 FROM voice_session_intents i
		                WHERE i.id = c.intent_id
		                  AND i.status IN ('done', 'dead', 'failed')
		         )
		         OR (c.status = 'executing'
		             AND c.started_at IS NOT NULL
		             AND c.started_at < now() - make_interval(secs => $2))
		    )`,
		voiceControlNoSessionCause, executingStale.Seconds())
	if err != nil {
		return 0, fmt.Errorf("storage: sweep orphaned voice session controls: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ScrubSettledVoiceSessionControlText blanks say_text on every settled
// (done/failed) control row that still holds text, and returns how many it
// blanked. It is the backstop of the PRIVACY rule above for rows the blanking
// terminal writes never touched: rows settled by a release before the rule, or
// by a worker still running one during a rolling upgrade. Rows in flight
// (pending/executing) are left alone: their text is the payload the hosting
// worker has yet to execute.
//
// Idempotent and safe to run from every worker at once. No index covers
// settled rows (the sweep index is partial over pending/executing), so this is
// a scan of the whole table: the claim loop runs it at start and at a slow
// cadence, never per tick.
func (s *Store) ScrubSettledVoiceSessionControlText(ctx context.Context) (int64, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE voice_session_controls
		    SET say_text = ''
		  WHERE status IN ('done', 'failed')
		    AND say_text <> ''`)
	if err != nil {
		return 0, fmt.Errorf("storage: scrub settled voice session control text: %w", err)
	}
	return tag.RowsAffected(), nil
}

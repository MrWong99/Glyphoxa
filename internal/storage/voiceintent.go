package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Voice-session claim-plane persistence (#491, ADR-0057 (b)): the web tier writes
// an INTENT row on Start, a -mode voice worker claims the oldest pending one with
// the FOR UPDATE SKIP LOCKED idiom the job runner proves (ADR-0049,
// internal/storage/job.go), heartbeats while its loop is live, and finishes it on
// end. No mid-session takeover (ADR-0006/0057 (e)): a stale heartbeat marks the
// row 'dead' — the Tenant restarts, the session is never handed to another
// instance. These queries mirror the job.go idiom: SKIP-LOCKED claim, instance
// fencing on every terminal/heartbeat write, ErrNotFound for a superseded caller.
//
// The table holds a second kind of row since migration 00071: the Planning
// Call of a split deployment (ADR-0074 section 11, kind 'planning', its own
// queries in planningintent.go). Such a row moves offered -> claimed -> done |
// failed | dead and never backwards. It is never 'pending' and never 'live',
// which a CHECK enforces for every writer: those are the two statuses by which
// a Voice Session is claimed and run, in this binary and in every released
// one, so no Voice Instance of any release can take a Planning Call for a
// Voice Session. 'offered' holds nothing: it is outside the one-live index,
// and this file reads it in two places only, so that a Voice Session start
// and the Campaign guard do not overlook a call start in flight. 'claimed' is
// the call's whole life on its Voice Instance and is the Tenant's voice
// presence, in the same one-live index as a Voice Session Intent.
//
// So the queries here fall into two groups. Those that ask "who holds the
// Tenant's presence" or act on whoever does (the read for a Tenant, the stop
// flag, the heartbeat, the finish, both reapers, the reconcile, the any-live
// read) see a claimed call as they see a claimed Voice Session Intent, on
// purpose: an older binary issues the same statements and must reap or stop a
// call the same way. Those that start or hand back a Voice Session (the
// insert, the claim, the release) are for rows of kind 'session' alone.

// ErrIntentActive is returned by CreateVoiceSessionIntent when the Tenant already
// has a non-terminal (pending/claimed/live) intent — the one-live-per-tenant
// partial UNIQUE index (23505). The RPC layer maps it to CodeAlreadyExists,
// mirroring session.ErrSessionActive.
var ErrIntentActive = errors.New("storage: a voice session intent is already active for this tenant")

const voiceIntentColumns = `
	id, tenant_id, campaign_id, voice_channel_id, status, instance_id, voice_session_id,
	stop_requested, last_error, created_at, claimed_at, heartbeat_at, ended_at,
	kind, thread_id, open_to_all, call_state, call_activity`

func scanVoiceSessionIntent(row pgx.Row) (VoiceSessionIntent, error) {
	var v VoiceSessionIntent
	err := row.Scan(
		&v.ID, &v.TenantID, &v.CampaignID, &v.VoiceChannelID, &v.Status, &v.InstanceID, &v.VoiceSessionID,
		&v.StopRequested, &v.LastError, &v.CreatedAt, &v.ClaimedAt, &v.HeartbeatAt, &v.EndedAt,
		&v.Kind, &v.ThreadID, &v.OpenToAll, &v.CallState, &v.CallActivity,
	)
	return v, err
}

// CreateVoiceSessionIntent writes a 'pending' claim-plane row for a Tenant's
// Campaign and returns it. voiceChannelID carries the start's explicit
// voice-channel pick across the plane; empty means the worker uses the guild's
// Default Voice Channel. A second create while the Tenant already has a non-terminal
// (pending/claimed/live) intent trips the one-live-per-tenant partial UNIQUE
// index (23505) and yields ErrIntentActive — the per-Tenant single-active
// guard, now durable in the DB rather than the in-process Manager.
//
// While the Tenant has a Planning Call start in flight (an 'offered' row
// younger than PlanningCallOfferTTL) nothing is written and the answer is
// ErrPlanningOfferActive: first come, first served, as in all Mode. An offer
// is outside the one-live index, so without this the session would always
// take the presence from a call that asked first. The check is best effort.
// Two statements that run at the same moment do not see each other, and an
// older web tier does not look for offers at all; the index then decides, the
// session wins and the call's claim is refused.
func (s *Store) CreateVoiceSessionIntent(ctx context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string) (VoiceSessionIntent, error) {
	row := s.db.QueryRow(ctx,
		`INSERT INTO voice_session_intents (tenant_id, campaign_id, voice_channel_id)
		 SELECT $1::uuid, $2::uuid, $3::text
		  WHERE NOT EXISTS (
		        SELECT 1 FROM voice_session_intents o
		         WHERE o.tenant_id = $1 AND o.status = 'offered'
		           AND o.created_at > now() - make_interval(secs => $4)
		  )
		 RETURNING `+voiceIntentColumns,
		tenantID, campaignID, voiceChannelID, PlanningCallOfferTTL.Seconds())
	v, err := scanVoiceSessionIntent(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionIntent{}, ErrPlanningOfferActive
	}
	if err != nil {
		if code, ok := pgErrCode(err); ok && code == "23505" {
			return VoiceSessionIntent{}, ErrIntentActive
		}
		return VoiceSessionIntent{}, fmt.Errorf("storage: create voice session intent for tenant %s: %w", tenantID, err)
	}
	return v, nil
}

// ClaimVoiceSessionIntent atomically claims the single oldest PENDING intent for
// instanceID and returns it in its post-claim state (status='claimed',
// instance_id set, claimed_at/heartbeat_at = now()). No pending intent yields
// ErrNotFound.
//
// The claim is ONE atomic UPDATE whose target is chosen by a `SELECT … FOR UPDATE
// SKIP LOCKED LIMIT 1` subquery, so two concurrent workers skip each other's
// locked candidates and claim two DISTINCT intents (never the same one) — exactly
// the job-runner idiom (ADR-0049). It claims 'pending' ONLY: a 'claimed'/'live'
// row whose worker crashed is NEVER re-claimed here (ADR-0006/0057 (e) — no
// mid-session takeover); ReapDeadVoiceSessionIntents marks such a row 'dead'
// instead, and the Tenant restarts.
//
// It claims rows of kind 'session' only. A Planning Call is never 'pending',
// so the status alone keeps it out; the kind predicate is for a kind this
// binary does not know yet, which it must leave alone and not run as a Voice
// Session.
func (s *Store) ClaimVoiceSessionIntent(ctx context.Context, instanceID string) (VoiceSessionIntent, error) {
	ctx = withQueryFamily(ctx, famClaimVoiceIntent) // #605
	row := s.db.QueryRow(ctx,
		`UPDATE voice_session_intents
		    SET status = 'claimed',
		        instance_id = $1,
		        claimed_at = now(),
		        heartbeat_at = now()
		  WHERE id = (
		        SELECT id FROM voice_session_intents
		         WHERE status = 'pending' AND kind = 'session'
		         ORDER BY created_at, id
		         FOR UPDATE SKIP LOCKED
		         LIMIT 1
		  )
		 RETURNING `+voiceIntentColumns,
		instanceID)
	v, err := scanVoiceSessionIntent(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionIntent{}, ErrNotFound
	}
	if err != nil {
		return VoiceSessionIntent{}, fmt.Errorf("storage: claim voice session intent: %w", err)
	}
	return v, nil
}

// MarkVoiceSessionIntentLive flips instanceID's claimed intent to 'live' and
// binds the voice_sessions row the worker created, stamping a fresh heartbeat. It
// is fenced by (id, instance_id, status='claimed'): a superseded caller (a reaper
// already marked it dead, or a different instance owns it) matches no row and
// yields ErrNotFound.
func (s *Store) MarkVoiceSessionIntentLive(ctx context.Context, id uuid.UUID, instanceID string, voiceSessionID uuid.UUID) (VoiceSessionIntent, error) {
	row := s.db.QueryRow(ctx,
		`UPDATE voice_session_intents
		    SET status = 'live',
		        voice_session_id = $3,
		        heartbeat_at = now()
		  WHERE id = $1 AND instance_id = $2 AND status = 'claimed'
		 RETURNING `+voiceIntentColumns,
		id, instanceID, voiceSessionID)
	v, err := scanVoiceSessionIntent(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionIntent{}, ErrNotFound
	}
	if err != nil {
		return VoiceSessionIntent{}, fmt.Errorf("storage: mark voice session intent %s live: %w", id, err)
	}
	return v, nil
}

// HeartbeatVoiceSessionIntent stamps heartbeat_at = now() for instanceID's live
// (or claimed) intent and reports whether a stop was requested, so the owning
// worker learns on each beat whether the web tier asked it to wind down. It is
// fenced WHERE instance_id=$2 AND status IN ('claimed','live'): a row the reaper
// already marked dead (worker declared stale), or one now owned by another
// instance, matches nothing and yields ErrNotFound — the caller reads that as
// "my claim was superseded" and kills its local session (ADR-0006: it must not
// keep running a session the plane believes is dead).
func (s *Store) HeartbeatVoiceSessionIntent(ctx context.Context, id uuid.UUID, instanceID string) (stopRequested bool, err error) {
	row := s.db.QueryRow(ctx,
		`UPDATE voice_session_intents
		    SET heartbeat_at = now()
		  WHERE id = $1 AND instance_id = $2 AND status IN ('claimed', 'live')
		 RETURNING stop_requested`,
		id, instanceID)
	if serr := row.Scan(&stopRequested); serr != nil {
		if errors.Is(serr, pgx.ErrNoRows) {
			return false, ErrNotFound
		}
		return false, fmt.Errorf("storage: heartbeat voice session intent %s: %w", id, serr)
	}
	return stopRequested, nil
}

// RequestVoiceSessionStop asks the claim plane to wind an intent down. A still
// 'pending' intent (no worker has claimed it) is taken straight to 'done' with
// ended_at set — there is no worker to honor a flag, so the stop resolves
// immediately. A claimed/live intent instead sets stop_requested=true, which the
// owning worker sees on its next heartbeat and acts on. A missing id, or an
// already-terminal intent, yields ErrNotFound. Returns the updated row.
func (s *Store) RequestVoiceSessionStop(ctx context.Context, id uuid.UUID) (VoiceSessionIntent, error) {
	row := s.db.QueryRow(ctx,
		`UPDATE voice_session_intents
		    SET status = CASE WHEN status = 'pending' THEN 'done' ELSE status END,
		        stop_requested = true,
		        ended_at = CASE WHEN status = 'pending' THEN now() ELSE ended_at END
		  WHERE id = $1 AND status IN ('pending', 'claimed', 'live')
		 RETURNING `+voiceIntentColumns,
		id)
	v, err := scanVoiceSessionIntent(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionIntent{}, ErrNotFound
	}
	if err != nil {
		return VoiceSessionIntent{}, fmt.Errorf("storage: request voice session intent %s stop: %w", id, err)
	}
	return v, nil
}

// FinishVoiceSessionIntent writes a terminal state (done/failed/dead) for
// instanceID's intent with a recorded last_error and ended_at = now(). Fenced by
// (id, instance_id) and a non-terminal current status so a superseded caller
// (the reaper already marked it dead) matches no row and yields ErrNotFound. The
// worker calls it once its local session has fully wound down.
func (s *Store) FinishVoiceSessionIntent(ctx context.Context, id uuid.UUID, instanceID string, status VoiceSessionIntentStatus, lastError string) (VoiceSessionIntent, error) {
	row := s.db.QueryRow(ctx,
		`UPDATE voice_session_intents
		    SET status = $3, last_error = $4, ended_at = now()
		  WHERE id = $1 AND instance_id = $2 AND status IN ('claimed', 'live')
		 RETURNING `+voiceIntentColumns,
		id, instanceID, status, lastError)
	v, err := scanVoiceSessionIntent(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionIntent{}, ErrNotFound
	}
	if err != nil {
		return VoiceSessionIntent{}, fmt.Errorf("storage: finish voice session intent %s: %w", id, err)
	}
	return v, nil
}

// ReleaseVoiceSessionIntent hands a 'claimed' intent that never went live back
// to 'pending', clearing its claim, so another Voice Instance claims it: the
// claiming worker is shutting down before the session started, which is not a
// failed start. Fenced by instance_id like every claim-side write, and refused
// once stop_requested is set (the GM no longer wants it started). ErrNotFound
// when no such claimed row is held by instanceID. Only a row of kind 'session'
// is handed back: a Planning Call never returns to an earlier status, and its
// CHECK would refuse 'pending' anyway.
func (s *Store) ReleaseVoiceSessionIntent(ctx context.Context, id uuid.UUID, instanceID string) error {
	tag, err := s.db.Exec(ctx,
		`UPDATE voice_session_intents
		    SET status = 'pending', instance_id = '', claimed_at = NULL, heartbeat_at = NULL
		  WHERE id = $1 AND instance_id = $2 AND kind = 'session'
		    AND status = 'claimed' AND NOT stop_requested`,
		id, instanceID)
	if err != nil {
		return fmt.Errorf("storage: release voice session intent %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ReapDeadVoiceSessionIntents marks 'dead' every claimed/live intent whose
// heartbeat is older than expiry — the owning Voice Instance is presumed crashed
// (ADR-0006/0057 (e): no takeover, so a stale claim is a death, not a hand-off).
// The Tenant sees the dead state and can restart. A fresh heartbeat (within
// expiry) is untouched. Returns how many rows were reaped. Called once per claim
// loop tick before claiming, mirroring SweepExpiredJobs (ADR-0049).
func (s *Store) ReapDeadVoiceSessionIntents(ctx context.Context, expiry time.Duration) (int64, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE voice_session_intents
		    SET status = 'dead',
		        last_error = CASE WHEN last_error = '' THEN 'worker heartbeat expired' ELSE last_error END,
		        ended_at = now()
		  WHERE status IN ('claimed', 'live')
		    AND heartbeat_at < now() - make_interval(secs => $1)`,
		expiry.Seconds())
	if err != nil {
		return 0, fmt.Errorf("storage: reap dead voice session intents: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ReconcileWorkerOrphanedVoiceSessions closes 'running' voice_sessions rows that
// a -mode voice worker left behind on a crash — NEVER a row a live worker still
// owns (#491, the reviewer-flagged process-blindness): a plain
// ReconcileOrphanedVoiceSessions is process-blind, so two workers booting would
// close each other's live 'running' rows. Two worker-safe arms:
//
//  1. Rows BOUND to a now-terminal intent (dead/done/failed) — the ordinary
//     crashed-worker leftovers.
//  2. Rows whose Campaign has NO non-terminal intent at all (#483 M2): a worker
//     dying between CreateVoiceSession and MarkVoiceSessionIntentLive leaves a
//     'running' row its intent never bound (voice_session_id NULL), so the reaped
//     'dead' intent can never match arm 1 and the row would sit 'running'
//     forever. No non-terminal intent for the Campaign means no worker can be
//     mid-Start or live on it (the gap itself holds a 'claimed' intent, and a
//     live session holds a 'live' one), so closing is safe. An unbound orphan
//     whose Tenant has ALREADY restarted (a fresh non-terminal intent on the same
//     Campaign) is deferred until that intent goes terminal — eventual, never
//     wrong.
//
// Returns how many rows were closed. The -mode all path keeps the broad
// [ReconcileOrphanedVoiceSessions] (it writes no intents; mixing the two shapes
// on one DB is refused at boot, see cmd/glyphoxa's mixed-mode guard).
func (s *Store) ReconcileWorkerOrphanedVoiceSessions(ctx context.Context) (int64, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE voice_sessions vs
		    SET ended_at = now(), status = $1, end_reason = $2
		  WHERE vs.status = $3
		    AND (
		         EXISTS (
		               SELECT 1 FROM voice_session_intents i
		                WHERE i.voice_session_id = vs.id
		                  AND i.status IN ('dead', 'done', 'failed')
		         )
		         OR NOT EXISTS (
		               SELECT 1 FROM voice_session_intents i
		                WHERE i.campaign_id = vs.campaign_id
		                  AND i.status IN ('pending', 'claimed', 'live')
		         )
		    )`,
		VoiceSessionEnded, VoiceSessionReasonOrphaned, VoiceSessionRunning)
	if err != nil {
		return 0, fmt.Errorf("storage: reconcile worker-orphaned voice sessions: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ReapVoiceSessionIntentIfExpired marks ONE claimed/live intent dead when its
// heartbeat is older than expiry — the zero-worker escape (#491 review item 4):
// the reaper otherwise runs only inside a worker's claim tick, so with NO healthy
// worker a dead claimed/live intent would never expire and its Tenant would stay
// blocked (ErrIntentActive) forever. IntentControl.Start calls this on the exact
// row blocking a retry. Fenced by id + a stale heartbeat, so a live row (fresh
// beat) or a foreign status is untouched. Returns whether it reaped a row.
func (s *Store) ReapVoiceSessionIntentIfExpired(ctx context.Context, id uuid.UUID, expiry time.Duration) (bool, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE voice_session_intents
		    SET status = 'dead',
		        last_error = CASE WHEN last_error = '' THEN 'worker heartbeat expired' ELSE last_error END,
		        ended_at = now()
		  WHERE id = $1
		    AND status IN ('claimed', 'live')
		    AND heartbeat_at < now() - make_interval(secs => $2)`,
		id, expiry.Seconds())
	if err != nil {
		return false, fmt.Errorf("storage: reap voice session intent %s if expired: %w", id, err)
	}
	return tag.RowsAffected() > 0, nil
}

// GetVoiceSessionIntent loads one intent by id, or ErrNotFound. It backs the
// IntentControl poll (the web tier watching a Start it wrote) and tests.
func (s *Store) GetVoiceSessionIntent(ctx context.Context, id uuid.UUID) (VoiceSessionIntent, error) {
	row := s.db.QueryRow(ctx, `SELECT `+voiceIntentColumns+` FROM voice_session_intents WHERE id = $1`, id)
	v, err := scanVoiceSessionIntent(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionIntent{}, ErrNotFound
	}
	if err != nil {
		return VoiceSessionIntent{}, fmt.Errorf("storage: get voice session intent %s: %w", id, err)
	}
	return v, nil
}

// IsCampaignLiveIntent reports whether campaignID has any non-terminal
// (pending/claimed/live) intent — the split-mode archive/delete live-guard
// (#491): the web tier drives no in-process session, so "is this Campaign live"
// is a claim-plane read rather than a Manager scan. Correct across the worker
// pool.
//
// A Planning Call counts from its start: the claimed row as any presence does,
// and an offer for as long as it may still become a call
// (PlanningCallOfferTTL), so a Campaign is not archived under a call that is
// about to join.
func (s *Store) IsCampaignLiveIntent(ctx context.Context, campaignID uuid.UUID) (bool, error) {
	var one int
	err := s.db.QueryRow(ctx,
		`SELECT 1 FROM voice_session_intents
		  WHERE campaign_id = $1
		    AND (status IN ('pending', 'claimed', 'live')
		         OR (status = 'offered' AND created_at > now() - make_interval(secs => $2)))
		  LIMIT 1`, campaignID, PlanningCallOfferTTL.Seconds()).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("storage: campaign %s live-intent check: %w", campaignID, err)
	}
	return true, nil
}

// AnyLiveVoiceSessionIntent reports whether ANY non-terminal intent exists — the
// signal the -mode all mixed-deployment boot guard reads (#483 M3): a claim-plane
// fleet is driving this database.
func (s *Store) AnyLiveVoiceSessionIntent(ctx context.Context) (bool, error) {
	var one int
	err := s.db.QueryRow(ctx,
		`SELECT 1 FROM voice_session_intents
		  WHERE status IN ('pending', 'claimed', 'live') LIMIT 1`).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("storage: any-live-intent check: %w", err)
	}
	return true, nil
}

// GetLiveVoiceSessionIntentForTenant returns the Tenant's current non-terminal
// (pending/claimed/live) intent, or ErrNotFound when the Tenant has none — the
// per-Tenant read backing IntentControl.Active (the split-mode sibling of
// Manager.Active). The one-live-per-tenant index guarantees at most one row
// matches. The row is whatever holds the Tenant's voice presence, a claimed
// Planning Call included: the caller reads Kind when it needs a Voice Session.
func (s *Store) GetLiveVoiceSessionIntentForTenant(ctx context.Context, tenantID uuid.UUID) (VoiceSessionIntent, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+voiceIntentColumns+`
		   FROM voice_session_intents
		  WHERE tenant_id = $1 AND status IN ('pending', 'claimed', 'live')
		  ORDER BY created_at DESC
		  LIMIT 1`, tenantID)
	v, err := scanVoiceSessionIntent(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionIntent{}, ErrNotFound
	}
	if err != nil {
		return VoiceSessionIntent{}, fmt.Errorf("storage: get live voice session intent for tenant %s: %w", tenantID, err)
	}
	return v, nil
}

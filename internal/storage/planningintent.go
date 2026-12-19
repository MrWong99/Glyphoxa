package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Planning Calls on the claim plane (ADR-0074, ADR-0057): the rows of
// voice_session_intents with kind 'planning'. The web tier writes an 'offered'
// row for a call start, a Voice Instance claims it and holds it 'claimed' for
// the whole call, beating it and mirroring the call's state into it, and one of
// the terminal statuses ends it. A planning row is never 'pending' or 'live'
// (a CHECK of migration 00071), so no Voice Session claim of any release can
// take one. The queries a planning row shares with a Voice Session Intent
// (get by id, the stop flag, the drain heartbeat, the finish, the reapers) are
// the ones in voiceintent.go.

// ErrPlanningOfferActive is returned by CreateVoiceSessionIntent when the
// Tenant has a Planning Call start in flight: an offer young enough to still be
// claimed. A Voice Session start then waits its turn, as it does in all Mode.
var ErrPlanningOfferActive = errors.New("storage: a planning call start is in flight for this tenant")

// CreatePlanningCallIntent writes the 'offered' row of a Planning Call start
// and returns it. ErrIntentActive when the Tenant already has an offer in
// flight; ErrNotFound when threadID does not exist in campaignID.
//
// An offer is outside the one-live index and holds nothing: whether the
// Tenant's voice presence is free is decided when a Voice Instance claims the
// offer, not here.
func (s *Store) CreatePlanningCallIntent(ctx context.Context, tenantID, campaignID, threadID uuid.UUID, voiceChannelID string, openToAll bool) (VoiceSessionIntent, error) {
	row := s.db.QueryRow(ctx,
		`INSERT INTO voice_session_intents
		        (tenant_id, campaign_id, voice_channel_id, kind, status, thread_id, open_to_all)
		 VALUES ($1, $2, $3, 'planning', 'offered', $4, $5)
		 RETURNING `+voiceIntentColumns,
		tenantID, campaignID, voiceChannelID, threadID, openToAll)
	v, err := scanVoiceSessionIntent(row)
	if err != nil {
		switch code, _ := pgErrCode(err); code {
		case "23505": // voice_session_intents_one_offer_per_tenant
			return VoiceSessionIntent{}, ErrIntentActive
		case "23503": // the thread is gone, or is not one of this Campaign
			return VoiceSessionIntent{}, ErrNotFound
		}
		return VoiceSessionIntent{}, fmt.Errorf("storage: create planning call intent for tenant %s: %w", tenantID, err)
	}
	return v, nil
}

// ClaimPlanningCallIntent claims the oldest claimable offer for instanceID and
// returns it as 'claimed'. ErrNotFound when there is none; ErrIntentActive when
// the Tenant's voice presence was taken in the same moment.
//
// Claimable is an offer younger than PlanningCallOfferClaimWindow whose
// Campaign is not archived and whose Tenant has no row holding its voice
// presence. The claim moves the row into the one-live index, and that index is
// the authority: a Voice Session Intent committed between the subquery's read
// and the update makes the update fail (23505) and the session wins. The NOT
// EXISTS only keeps a blocked offer from being picked on every tick. The
// archived check is here because an older web tier's Campaign guard does not
// count an offer, so a Campaign can be archived while its call is only
// offered.
func (s *Store) ClaimPlanningCallIntent(ctx context.Context, instanceID string) (VoiceSessionIntent, error) {
	ctx = withQueryFamily(ctx, famClaimPlanningIntent)
	row := s.db.QueryRow(ctx,
		`UPDATE voice_session_intents
		    SET status = 'claimed',
		        instance_id = $1,
		        claimed_at = now(),
		        heartbeat_at = now()
		  WHERE id = (
		        SELECT o.id FROM voice_session_intents o
		         WHERE o.status = 'offered' AND o.kind = 'planning'
		           AND o.created_at > now() - make_interval(secs => $2)
		           AND EXISTS (
		                 SELECT 1 FROM campaign c
		                  WHERE c.id = o.campaign_id AND c.archived_at IS NULL)
		           AND NOT EXISTS (
		                 SELECT 1 FROM voice_session_intents b
		                  WHERE b.tenant_id = o.tenant_id
		                    AND b.status IN ('pending', 'claimed', 'live'))
		         ORDER BY o.created_at, o.id
		         FOR UPDATE OF o SKIP LOCKED
		         LIMIT 1
		  )
		    AND status = 'offered'
		 RETURNING `+voiceIntentColumns,
		instanceID, PlanningCallOfferClaimWindow.Seconds())
	v, err := scanVoiceSessionIntent(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionIntent{}, ErrNotFound
	}
	if err != nil {
		if code, ok := pgErrCode(err); ok && code == "23505" {
			return VoiceSessionIntent{}, ErrIntentActive
		}
		return VoiceSessionIntent{}, fmt.Errorf("storage: claim planning call intent: %w", err)
	}
	return v, nil
}

// MarkPlanningCallStarted records that instanceID's claimed call has started:
// state as its first call_state and channelID as the voice channel the Bot
// joins. ErrNotFound when the row is no longer this instance's claimed row or a
// stop was requested first, so the call must not be reported.
//
// This is the only write that turns call_state from empty to a value, and it
// refuses once stop_requested is set. AbandonPlanningCallStart sets that flag
// only while call_state is empty. Both update the same row, so whichever
// commits first makes the other match nothing: a start is either reported or
// given up, never both. An empty state is refused for the same reason: it
// would leave a started call reading as not started.
func (s *Store) MarkPlanningCallStarted(ctx context.Context, id uuid.UUID, instanceID, channelID, state string) (VoiceSessionIntent, error) {
	if state == "" {
		return VoiceSessionIntent{}, fmt.Errorf("storage: mark planning call intent %s started: empty call state", id)
	}
	row := s.db.QueryRow(ctx,
		`UPDATE voice_session_intents
		    SET call_state = $4,
		        call_activity = 'idle',
		        voice_channel_id = $3,
		        heartbeat_at = now()
		  WHERE id = $1 AND instance_id = $2 AND kind = 'planning'
		    AND status = 'claimed' AND NOT stop_requested
		 RETURNING `+voiceIntentColumns,
		id, instanceID, channelID, state)
	v, err := scanVoiceSessionIntent(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionIntent{}, ErrNotFound
	}
	if err != nil {
		return VoiceSessionIntent{}, fmt.Errorf("storage: mark planning call intent %s started: %w", id, err)
	}
	return v, nil
}

// BeatPlanningCallIntent stamps the heartbeat of instanceID's claimed call,
// mirrors state and activity into the row and reports whether a stop was
// requested. ErrNotFound when the row is no longer this instance's claimed row:
// the caller stops its call.
//
// It beats a call that MarkPlanningCallStarted reported and no other row, so a
// beat can never start a call behind a stop request, and it refuses an empty
// state, which would turn the call back into one that never started. The row
// may be gone for a reason no fence shows: a reaper marked it dead, its thread
// was deleted and the row with it, or the schema was migrated down under this
// process (undefined_column, 42703). All of them read as ErrNotFound, so the
// host stops at once instead of retrying a write that can never land. The
// columns written are in no index, so one beat a second per call stays a
// heap-only update.
func (s *Store) BeatPlanningCallIntent(ctx context.Context, id uuid.UUID, instanceID, state, activity string) (stopRequested bool, err error) {
	if state == "" {
		return false, fmt.Errorf("storage: beat planning call intent %s: empty call state", id)
	}
	ctx = withQueryFamily(ctx, famPlanningCallBeat)
	row := s.db.QueryRow(ctx,
		`UPDATE voice_session_intents
		    SET heartbeat_at = now(), call_state = $3, call_activity = $4
		  WHERE id = $1 AND instance_id = $2 AND kind = 'planning'
		    AND status = 'claimed' AND call_state <> ''
		 RETURNING stop_requested`,
		id, instanceID, state, activity)
	if serr := row.Scan(&stopRequested); serr != nil {
		if errors.Is(serr, pgx.ErrNoRows) {
			return false, ErrNotFound
		}
		if code, ok := pgErrCode(serr); ok && code == "42703" {
			return false, ErrNotFound
		}
		return false, fmt.Errorf("storage: beat planning call intent %s: %w", id, serr)
	}
	return stopRequested, nil
}

// CancelPlanningCallOffer ends an offer nobody claimed with the given terminal
// status and last_error, and reports whether it did. False means the row is no
// longer offered.
//
// status is 'failed' (the start timed out or was blocked) or 'done' (stopped
// before any claim). Anything else is refused: 'claimed' in particular would
// put the row into the one-live index with no host and no heartbeat to reap it
// by.
func (s *Store) CancelPlanningCallOffer(ctx context.Context, id uuid.UUID, status VoiceSessionIntentStatus, lastError string) (bool, error) {
	if status != VoiceIntentFailed && status != VoiceIntentDone {
		return false, fmt.Errorf("storage: cancel planning call offer %s: status %q does not end an offer", id, status)
	}
	tag, err := s.db.Exec(ctx,
		`UPDATE voice_session_intents
		    SET status = $2, last_error = $3, ended_at = now()
		  WHERE id = $1 AND kind = 'planning' AND status = 'offered'`,
		id, status, lastError)
	if err != nil {
		return false, fmt.Errorf("storage: cancel planning call offer %s: %w", id, err)
	}
	return tag.RowsAffected() > 0, nil
}

// AbandonPlanningCallStart sets the stop flag of a claimed call that has not
// been reported started, and reports whether it did. True means the start can
// never be reported any more; false means the row is started, terminal or
// gone.
//
// It is the web tier giving up on a start a Voice Instance already claimed.
// See MarkPlanningCallStarted for why the two exclude each other.
func (s *Store) AbandonPlanningCallStart(ctx context.Context, id uuid.UUID) (bool, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE voice_session_intents
		    SET stop_requested = true
		  WHERE id = $1 AND kind = 'planning' AND status = 'claimed'
		    AND call_state = '' AND NOT stop_requested`,
		id)
	if err != nil {
		return false, fmt.Errorf("storage: abandon planning call start %s: %w", id, err)
	}
	return tag.RowsAffected() > 0, nil
}

// ExpirePlanningCallOffers marks every offer older than PlanningCallOfferTTL
// failed with lastError, for one Tenant or, with an invalid tenantID, for all,
// and returns how many.
//
// An offer stops being claimable at PlanningCallOfferClaimWindow, before the
// TTL, so no claim can be in flight for a row this ends.
func (s *Store) ExpirePlanningCallOffers(ctx context.Context, tenantID uuid.NullUUID, lastError string) (int64, error) {
	ctx = withQueryFamily(ctx, famExpirePlanningOffers)
	tag, err := s.db.Exec(ctx,
		`UPDATE voice_session_intents
		    SET status = 'failed', last_error = $1, ended_at = now()
		  WHERE kind = 'planning' AND status = 'offered'
		    AND created_at <= now() - make_interval(secs => $2)
		    AND ($3::uuid IS NULL OR tenant_id = $3)`,
		lastError, PlanningCallOfferTTL.Seconds(), tenantID)
	if err != nil {
		return 0, fmt.Errorf("storage: expire planning call offers: %w", err)
	}
	return tag.RowsAffected(), nil
}

// GetPlanningCallIntentForTenant returns the row that is tenantID's Planning
// Call as the web tier reports it: the claimed one, else a fresh offer, else
// the newest call that started and ended less than tombstone ago. beatAge is
// the age of its heartbeat on the database clock, zero when it has none.
// ErrNotFound when there is no such row. It reads only.
//
// Two shapes are never a call. A terminal row with an empty call_state is a
// start that was refused, cancelled or lost before any call existed. A claimed
// row with an empty call_state and stop_requested is a start that was given up
// or stopped while its Voice Instance was still admitting it:
// MarkPlanningCallStarted can no longer turn it into a call.
//
// A claimed row whose heartbeat is stale is returned as it is, with its
// beatAge, and stays claimed. Marking it dead frees the Tenant's voice
// presence, and that is left to a writer that means it (a Voice Instance's
// tick, or the Tenant's next start or stop), never to a poll.
func (s *Store) GetPlanningCallIntentForTenant(ctx context.Context, tenantID uuid.UUID, tombstone time.Duration) (intent VoiceSessionIntent, beatAge time.Duration, err error) {
	ctx = withQueryFamily(ctx, famPlanningCallStatus)
	row := s.db.QueryRow(ctx,
		`SELECT `+voiceIntentColumns+`,
		        COALESCE(EXTRACT(EPOCH FROM now() - heartbeat_at), 0)::float8
		   FROM voice_session_intents
		  WHERE tenant_id = $1 AND kind = 'planning'
		    AND (
		         (status = 'claimed' AND NOT (call_state = '' AND stop_requested))
		         OR (status = 'offered' AND created_at > now() - make_interval(secs => $3))
		         OR (status IN ('done', 'failed', 'dead') AND call_state <> ''
		             AND ended_at > now() - make_interval(secs => $2))
		    )
		  ORDER BY CASE status WHEN 'claimed' THEN 0 WHEN 'offered' THEN 1 ELSE 2 END,
		           created_at DESC
		  LIMIT 1`,
		tenantID, tombstone.Seconds(), PlanningCallOfferTTL.Seconds())
	var v VoiceSessionIntent
	var beatSeconds float64
	err = row.Scan(
		&v.ID, &v.TenantID, &v.CampaignID, &v.VoiceChannelID, &v.Status, &v.InstanceID, &v.VoiceSessionID,
		&v.StopRequested, &v.LastError, &v.CreatedAt, &v.ClaimedAt, &v.HeartbeatAt, &v.EndedAt,
		&v.Kind, &v.ThreadID, &v.OpenToAll, &v.CallState, &v.CallActivity,
		&beatSeconds,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionIntent{}, 0, ErrNotFound
	}
	if err != nil {
		return VoiceSessionIntent{}, 0, fmt.Errorf("storage: get planning call intent for tenant %s: %w", tenantID, err)
	}
	return v, time.Duration(beatSeconds * float64(time.Second)), nil
}

// PurgeSettledPlanningCallIntents deletes the terminal planning rows that ended
// more than olderThan ago, for one Tenant or, with an invalid tenantID, for
// all, and returns how many. Voice Session Intents are not touched.
func (s *Store) PurgeSettledPlanningCallIntents(ctx context.Context, tenantID uuid.NullUUID, olderThan time.Duration) (int64, error) {
	tag, err := s.db.Exec(ctx,
		`DELETE FROM voice_session_intents
		  WHERE kind = 'planning' AND status IN ('done', 'failed', 'dead')
		    AND ended_at < now() - make_interval(secs => $1)
		    AND ($2::uuid IS NULL OR tenant_id = $2)`,
		olderThan.Seconds(), tenantID)
	if err != nil {
		return 0, fmt.Errorf("storage: purge settled planning call intents: %w", err)
	}
	return tag.RowsAffected(), nil
}

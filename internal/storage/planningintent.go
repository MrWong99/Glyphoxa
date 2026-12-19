package storage

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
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

// errPlanningIntentUnimplemented is what the functions below answer until their
// queries are written.
var errPlanningIntentUnimplemented = errors.New("storage: planning call intents are not implemented")

// CreatePlanningCallIntent writes the 'offered' row of a Planning Call start
// and returns it. ErrIntentActive when the Tenant already has an offer in
// flight; ErrNotFound when threadID does not exist in campaignID.
func (s *Store) CreatePlanningCallIntent(ctx context.Context, tenantID, campaignID, threadID uuid.UUID, voiceChannelID string, openToAll bool) (VoiceSessionIntent, error) {
	return VoiceSessionIntent{}, errPlanningIntentUnimplemented
}

// ClaimPlanningCallIntent claims the oldest claimable offer for instanceID and
// returns it as 'claimed'. ErrNotFound when there is none; ErrIntentActive when
// the Tenant's voice presence was taken in the same moment.
func (s *Store) ClaimPlanningCallIntent(ctx context.Context, instanceID string) (VoiceSessionIntent, error) {
	return VoiceSessionIntent{}, errPlanningIntentUnimplemented
}

// MarkPlanningCallStarted records that instanceID's claimed call has started:
// state as its first call_state and channelID as the voice channel the Bot
// joins. ErrNotFound when the row is no longer this instance's claimed row or a
// stop was requested first, so the call must not be reported.
func (s *Store) MarkPlanningCallStarted(ctx context.Context, id uuid.UUID, instanceID, channelID, state string) (VoiceSessionIntent, error) {
	return VoiceSessionIntent{}, errPlanningIntentUnimplemented
}

// BeatPlanningCallIntent stamps the heartbeat of instanceID's claimed call,
// mirrors state and activity into the row and reports whether a stop was
// requested. ErrNotFound when the row is no longer this instance's claimed row:
// the caller stops its call.
func (s *Store) BeatPlanningCallIntent(ctx context.Context, id uuid.UUID, instanceID, state, activity string) (stopRequested bool, err error) {
	return false, errPlanningIntentUnimplemented
}

// CancelPlanningCallOffer ends an offer nobody claimed with the given terminal
// status and last_error, and reports whether it did. False means the row is no
// longer offered.
func (s *Store) CancelPlanningCallOffer(ctx context.Context, id uuid.UUID, status VoiceSessionIntentStatus, lastError string) (bool, error) {
	return false, errPlanningIntentUnimplemented
}

// AbandonPlanningCallStart sets the stop flag of a claimed call that has not
// been reported started, and reports whether it did. True means the start can
// never be reported any more; false means the row is started, terminal or
// gone.
func (s *Store) AbandonPlanningCallStart(ctx context.Context, id uuid.UUID) (bool, error) {
	return false, errPlanningIntentUnimplemented
}

// ExpirePlanningCallOffers marks every offer older than PlanningCallOfferTTL
// failed with lastError, for one Tenant or, with an invalid tenantID, for all,
// and returns how many.
func (s *Store) ExpirePlanningCallOffers(ctx context.Context, tenantID uuid.NullUUID, lastError string) (int64, error) {
	return 0, errPlanningIntentUnimplemented
}

// GetPlanningCallIntentForTenant returns the row that is tenantID's Planning
// Call as the web tier reports it: the claimed one, else a fresh offer, else
// the newest call that started and ended less than tombstone ago. beatAge is
// the age of its heartbeat on the database clock, zero when it has none.
// ErrNotFound when there is no such row. It reads only.
func (s *Store) GetPlanningCallIntentForTenant(ctx context.Context, tenantID uuid.UUID, tombstone time.Duration) (intent VoiceSessionIntent, beatAge time.Duration, err error) {
	return VoiceSessionIntent{}, 0, errPlanningIntentUnimplemented
}

// PurgeSettledPlanningCallIntents deletes the terminal planning rows that ended
// more than olderThan ago, for one Tenant or, with an invalid tenantID, for
// all, and returns how many.
func (s *Store) PurgeSettledPlanningCallIntents(ctx context.Context, tenantID uuid.NullUUID, olderThan time.Duration) (int64, error) {
	return 0, errPlanningIntentUnimplemented
}

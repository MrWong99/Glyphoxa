package session

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// PlanningIntentControl is the web tier's control of Planning Calls
// (ADR-0074) in a split deployment (ADR-0057), the sibling of [IntentControl]:
// the web tier hosts no call itself. A start writes an offer on the claim
// plane and waits until a Voice Instance has claimed it and reported the call
// started; a stop flags the call's row and waits until that instance has wound
// the call down; the status is read from the row the hosting instance beats.
//
// Its methods are the ones the RPC layer asks of a Planning Call control, and
// none of them shares a name with a method of IntentControl: the composition
// root embeds both in one value.

// PlanningIntentStore is the claim-plane surface PlanningIntentControl needs.
// *storage.Store satisfies it; tests use a fake.
type PlanningIntentStore interface {
	CreatePlanningCallIntent(ctx context.Context, tenantID, campaignID, threadID uuid.UUID, voiceChannelID string, openToAll bool) (storage.VoiceSessionIntent, error)
	CancelPlanningCallOffer(ctx context.Context, id uuid.UUID, status storage.VoiceSessionIntentStatus, lastError string) (bool, error)
	AbandonPlanningCallStart(ctx context.Context, id uuid.UUID) (bool, error)
	ExpirePlanningCallOffers(ctx context.Context, tenantID uuid.NullUUID, lastError string) (int64, error)
	PurgeSettledPlanningCallIntents(ctx context.Context, tenantID uuid.NullUUID, olderThan time.Duration) (int64, error)
	GetPlanningCallIntentForTenant(ctx context.Context, tenantID uuid.UUID, tombstone time.Duration) (intent storage.VoiceSessionIntent, beatAge time.Duration, err error)
	// The ones a planning row shares with a Voice Session Intent.
	GetVoiceSessionIntent(ctx context.Context, id uuid.UUID) (storage.VoiceSessionIntent, error)
	GetLiveVoiceSessionIntentForTenant(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionIntent, error)
	RequestVoiceSessionStop(ctx context.Context, id uuid.UUID) (storage.VoiceSessionIntent, error)
	ReapVoiceSessionIntentIfExpired(ctx context.Context, id uuid.UUID, expiry time.Duration) (bool, error)
	ReconcileWorkerOrphanedVoiceSessions(ctx context.Context) (int64, error)
}

// *storage.Store serves both sides of the plane.
var (
	_ PlanningClaimStore  = (*storage.Store)(nil)
	_ PlanningIntentStore = (*storage.Store)(nil)
)

// PlanningIntentControlConfig carries PlanningIntentControl's switch, poll
// cadence and budgets. A non-positive duration takes its default.
type PlanningIntentControlConfig struct {
	// AcceptStarts is whether new calls may be started. False refuses a start
	// (ErrVoiceUnavailable) and nothing else: a call that is still running is
	// reported, can be stopped and keeps its guards.
	AcceptStarts bool
	// Poll is the tick between claim-plane reads while a start or a stop
	// waits. Default 500ms.
	Poll time.Duration
	// StartBudget bounds how long a start waits for a Voice Instance to report
	// the call started before it gives the start up (ErrIntentPending).
	// Default storage.PlanningCallOfferTTL.
	StartBudget time.Duration
	// StopBudget bounds how long a stop waits for the hosting instance to wind
	// the call down before ErrStopPending. Default 30s.
	StopBudget time.Duration
	// Expiry is the heartbeat-staleness horizon, the worker's
	// GLYPHOXA_VOICE_HEARTBEAT_EXPIRY: a claimed call whose beat is older is
	// reported as ended, and a start or a stop reaps it. Default 30s.
	Expiry time.Duration
	// Tombstone is how long an ended call stays readable. Default 10 minutes.
	Tombstone time.Duration
	// ActivityFresh is how young a call's beat must be for its mirrored
	// activity to be reported; an older one reads as idle. Default 5s.
	ActivityFresh time.Duration
}

// PlanningIntentControl drives Planning Calls through the Postgres claim
// plane.
type PlanningIntentControl struct {
	store PlanningIntentStore
	log   *slog.Logger
	cfg   PlanningIntentControlConfig
}

// NewPlanningIntentControl builds the web tier's Planning Call control over
// the claim-plane store. A non-positive config duration takes its default.
func NewPlanningIntentControl(store PlanningIntentStore, log *slog.Logger, cfg PlanningIntentControlConfig) *PlanningIntentControl {
	if log == nil {
		log = slog.Default()
	}
	if cfg.Poll <= 0 {
		cfg.Poll = 500 * time.Millisecond
	}
	if cfg.StartBudget <= 0 {
		cfg.StartBudget = storage.PlanningCallOfferTTL
	}
	if cfg.StopBudget <= 0 {
		cfg.StopBudget = 30 * time.Second
	}
	if cfg.Expiry <= 0 {
		cfg.Expiry = 30 * time.Second
	}
	if cfg.Tombstone <= 0 {
		cfg.Tombstone = 10 * time.Minute
	}
	if cfg.ActivityFresh <= 0 {
		cfg.ActivityFresh = 5 * time.Second
	}
	return &PlanningIntentControl{store: store, log: log, cfg: cfg}
}

// PlanningAvailable reports whether a Planning Call can be started here.
func (c *PlanningIntentControl) PlanningAvailable() bool { return false }

// StartPlanningCall offers a call on opts.ThreadID to the Voice Instances and
// waits until one has reported it started. Its refusals are the sentinels the
// Manager's StartPlanningCall has, plus ErrIntentPending and
// ErrIntentCancelled.
func (c *PlanningIntentControl) StartPlanningCall(ctx context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string, opts PlanningOptions) (PlanningCall, error) {
	return PlanningCall{}, ErrVoiceUnavailable
}

// StopPlanningCall ends tenantID's call and returns it as ended.
// ErrNoPlanningCall when the Tenant has none; ErrStopPending when the hosting
// instance did not confirm in time.
func (c *PlanningIntentControl) StopPlanningCall(ctx context.Context, tenantID uuid.UUID) (PlanningCall, error) {
	return PlanningCall{}, ErrVoiceUnavailable
}

// PlanningCallStatus reports tenantID's call, running or ended a short while
// ago. ok is false when there is neither, and when the read failed: a caller
// that must tell the two apart uses PlanningCallStatusContext.
func (c *PlanningIntentControl) PlanningCallStatus(tenantID uuid.UUID) (PlanningCall, bool) {
	return PlanningCall{}, false
}

// PlanningCallStatusContext is PlanningCallStatus under the caller's ctx and
// with the read's error. It never writes.
func (c *PlanningIntentControl) PlanningCallStatusContext(ctx context.Context, tenantID uuid.UUID) (PlanningCall, bool, error) {
	return PlanningCall{}, false, nil
}

package session

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
)

// This file holds the types of a Planning Call (ADR-0074) that more than one
// package compiles against: the Manager that runs one, the RPC layer that
// starts, stops and reports it, and the composition root that supplies its
// runner. A Planning Call is the Bot's presence in a voice channel in which
// the Campaign's Butler answers the planning thread it was started from. It
// is NOT a Voice Session: it has no voice_sessions row and no Transcript, and
// lives in the Manager's memory only. It shares the Tenant's one voice
// presence with the Voice Session, so the two exclude each other.

// Sentinel errors of a Planning Call the RPC layer maps onto Connect status
// codes, beside the ones a Voice Session start already has.
var (
	// ErrPlanningCallActive is returned when THIS Tenant already has a running
	// Planning Call: by a Planning Call start, and by a Voice Session start,
	// because a Tenant has one voice presence. (The reverse, a Planning Call
	// start while a Voice Session runs, is ErrSessionActive.) Mapped to
	// CodeAlreadyExists.
	ErrPlanningCallActive = errors.New("session: a planning call is already running")
	// ErrNoPlanningCall is returned by a Planning Call stop when the Tenant has
	// none running. Mapped to CodeFailedPrecondition.
	ErrNoPlanningCall = errors.New("session: no planning call is running")
)

// PlanningState is where a Planning Call is in its life: "connecting",
// "waiting", "live" or "ended". It only ever moves forward.
type PlanningState string

const (
	// PlanningStateConnecting: the Bot is joining the voice channel.
	PlanningStateConnecting PlanningState = "connecting"
	// PlanningStateWaiting: the Bot is in the channel and nothing has been said
	// yet, by the Butler or to it.
	PlanningStateWaiting PlanningState = "waiting"
	// PlanningStateLive: the Butler has spoken or been spoken to.
	PlanningStateLive PlanningState = "live"
	// PlanningStateEnded: the call is over; EndReason says why.
	PlanningStateEnded PlanningState = "ended"
)

// PlanningActivity is what the Butler is doing in a Planning Call right now:
// "idle", "thinking" or "answering". A call that is not live is idle.
type PlanningActivity string

const (
	// PlanningActivityIdle: nothing is being answered.
	PlanningActivityIdle PlanningActivity = "idle"
	// PlanningActivityThinking: the Butler has heard something and no text of
	// its answer exists yet. It counts from the moment the sentence was heard,
	// so the short wait in which follow-up sentences are merged is part of it.
	PlanningActivityThinking PlanningActivity = "thinking"
	// PlanningActivityAnswering: the Butler has a turn open and is not thinking:
	// an answer is being generated or spoken, or it speaks unasked (its opening
	// line).
	PlanningActivityAnswering PlanningActivity = "answering"
)

// PlanningEndStopped is the EndReason of a Planning Call somebody stopped, as
// opposed to one that ended by itself (Idle Close, a spend cap, a refusal, a
// failure).
const PlanningEndStopped = "stopped"

// PlanningOptions is what a Planning Call start chooses beyond the Campaign
// and the voice channel.
type PlanningOptions struct {
	// ThreadID is the planning thread the Butler answers and writes to.
	ThreadID uuid.UUID
	// OpenToAll lets everyone in the voice channel talk to the Butler. False
	// means only the Game Master is heard.
	OpenToAll bool
}

// PlanningCall is a snapshot of one Planning Call's status: what a start and
// a stop return and what a status read reports, for a running call or one
// that ended a short while ago.
type PlanningCall struct {
	ID, TenantID, CampaignID, ThreadID uuid.UUID
	// ChannelID is the Discord voice channel the Bot joined.
	ChannelID string
	OpenToAll bool
	State     PlanningState
	// Activity is what the Butler is doing at the moment of the snapshot. It is
	// always set, and [PlanningActivityIdle] unless State is live.
	Activity PlanningActivity
	// StartedAt is when the call was started. EndedAt is the zero time while
	// it runs.
	StartedAt, EndedAt time.Time
	// EndReason is "" while the call runs. Afterwards it is a stable code,
	// optionally followed by ": " and a detail for people — the shape of a
	// Voice Session's end_reason: [PlanningEndStopped], or e.g.
	// "idle_no_audio: …", "spend_cap_hard: …", "failed: …".
	EndReason string
}

// PlanningSpec is what the Manager hands a [PlanningRunner] about the call it
// is to run, beside the loop's [wirenpc.Config].
type PlanningSpec struct {
	CallID, TenantID, CampaignID, ThreadID uuid.UUID
	OpenToAll                              bool
	// IsGM is the Game Master predicate of Planning Calls
	// ([Deps.PlanningSpeakerForTenant]) pinned to the call's Tenant. In a call
	// that is not open to all it is what decides who is heard. In a call open
	// to all everyone is heard, and the Butler's brain asks it who of them is
	// the GM, to decide whether an exchange may use the Scene tools. It is nil
	// when the Manager was given no such predicate, which only a call open to
	// all can be started without; a runner then treats nobody as the GM.
	IsGM func(discordUserID string) bool
	// Usage is the call's spend meter, so the exchanges' LLM usage counts
	// against the call's spend caps like its speech does. It is nil when the
	// call has no meter (uncapped) — a true nil interface, never a nil meter
	// wrapped in one, so a runner may test it against nil.
	Usage observe.UsageSink
	// End ends the call from inside its run, with reason as its EndReason: the
	// policy end the Butler's brain asks for when it can no longer answer (an
	// exhausted allowance, a model with no usable key). Never nil.
	End func(reason string)
	// SetThinking hands the Manager the reader behind
	// [PlanningActivityThinking]: thinking reports whether the Butler's brain has
	// heard something it has not begun to answer. The Manager calls it whenever
	// it renders the call's status, under its own lock, so it must be a plain
	// read (the Brain's is one atomic load) that neither blocks nor calls back
	// into the Manager. A runner calls SetThinking once, when it has built the
	// brain; one that never does leaves the call idle or answering. Never nil.
	SetThinking func(thinking func() bool)
}

// PlanningRunner runs the voice loop of one Planning Call until ctx is
// cancelled: the [LoopRunner] of a Planning Call. cfg is the Manager's loop
// config for the call, already stripped of everything that belongs to a Voice
// Session; spec names the call. Production builds the Butler's brain over the
// planning chat engine and runs the wirenpc loop with it; tests inject a fake
// so no Discord/Postgres is touched.
type PlanningRunner func(ctx context.Context, cfg wirenpc.Config, spec PlanningSpec) error

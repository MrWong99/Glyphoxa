package rpc

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The Planning Call procedures of ChatService (ADR-0074): the Bot joins a
// voice channel and the Campaign's Butler answers one planning thread by
// voice. A Planning Call is not a Voice Session — it has no row and lives in
// the session Manager's memory — but it takes the Tenant's one voice presence,
// so its start shares the Voice Session start's admission and refusals
// ([voiceStartError]) and its voice-channel tenancy check
// ([voiceChannelLinked]). All three procedures are GM-only (the guest gate).

// PlanningCallControl is the in-process control surface of the Tenant's
// Planning Call. *session.Manager satisfies it; a web tier with no voice of
// its own wires none. Tests use a fake so the handlers are exercised without
// Discord.
type PlanningCallControl interface {
	// StartPlanningCall has the Bot join voiceChannelID ("" = the guild's
	// Default Voice Channel) for a call on opts.ThreadID. Its refusals are the
	// Voice Session start's sentinels plus session.ErrPlanningCallActive.
	StartPlanningCall(ctx context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string, opts session.PlanningOptions) (session.PlanningCall, error)
	// StopPlanningCall ends tenantID's running call and returns it as ended;
	// session.ErrNoPlanningCall when none runs.
	StopPlanningCall(ctx context.Context, tenantID uuid.UUID) (session.PlanningCall, error)
	// PlanningCallStatus reports tenantID's running call, else one that ended a
	// short while ago. ok is false when there is neither.
	PlanningCallStatus(tenantID uuid.UUID) (session.PlanningCall, bool)
	// PlanningAvailable reports whether this process can run a Planning Call.
	PlanningAvailable() bool
}

// SetPlanningCalls wires the Planning Call control. Called once at boot, and
// only where the process runs voice itself; unwired, StartPlanningCall is
// refused as voice_unavailable and GetPlanningCall reports available=false.
func (s *ChatServer) SetPlanningCalls(ctl PlanningCallControl) {
	s.calls = ctl
}

// SetVoiceChannels wires the lister a Planning Call start checks its voice
// channel against: the linked guild's voice channels, the same seam the
// Session screen's picker and StartSession read
// ([SessionServer.SetVoiceChannels]). Called once at boot. Unwired, a start
// that names a voice channel is refused — unlike StartSession, which skips
// the check then: a call can be opened to everyone in the channel, so a
// channel that cannot be shown to be the Tenant's own is never joined.
func (s *ChatServer) SetVoiceChannels(lister VoiceChannelLister) {
	s.voiceChannels = lister
}

// errPlanningCallGMOnly refuses a Campaign Guest. The guest gate refuses them
// before a handler runs; this is the handler's own word should one arrive.
var errPlanningCallGMOnly = errors.New("only the GM runs planning calls")

// planningCallScope is the opening of every Planning Call handler: the caller
// is not a Campaign Guest, and the Campaign the request names is one of the
// caller's Tenant (an id outside it is CodeNotFound).
func (s *ChatServer) planningCallScope(ctx context.Context, rawCampaignID string) (uuid.UUID, storage.Campaign, *connect.Error) {
	if _, guest := auth.Guest(ctx); guest {
		return uuid.Nil, storage.Campaign{}, connect.NewError(connect.CodePermissionDenied, errPlanningCallGMOnly)
	}
	c, cerr := s.chatCampaign(ctx, rawCampaignID)
	if cerr != nil {
		return uuid.Nil, storage.Campaign{}, cerr
	}
	tenantID, _ := auth.TenantID(ctx) // present: chatCampaign already required it
	return tenantID, c, nil
}

// errVoiceUnavailable is the refusal of a Planning Call start on a server
// that cannot run one: the reason StartSession gives in the same state.
func errVoiceUnavailable() *connect.Error {
	return reasonErr(connect.CodeFailedPrecondition, reasonVoiceUnavailable, "voice is not available in this mode")
}

// GetPlanningCall reports the Tenant's Planning Call — the running one, in
// whichever Campaign it was started, or one that ended a short while ago —
// and whether this deployment can run one at all. The request's Campaign is
// only tenant-checked. A server without the control answers available=false
// and no call, never an error: the screen polls this to decide whether to
// offer the feature.
func (s *ChatServer) GetPlanningCall(
	ctx context.Context,
	req *connect.Request[managementv1.GetPlanningCallRequest],
) (*connect.Response[managementv1.GetPlanningCallResponse], error) {
	tenantID, _, cerr := s.planningCallScope(ctx, req.Msg.GetCampaignId())
	if cerr != nil {
		return nil, cerr
	}
	resp := &managementv1.GetPlanningCallResponse{}
	if s.calls == nil {
		return connect.NewResponse(resp), nil
	}
	resp.Available = s.calls.PlanningAvailable()
	if call, ok := s.calls.PlanningCallStatus(tenantID); ok {
		resp.Call = toProtoPlanningCall(call)
	}
	return connect.NewResponse(resp), nil
}

// StartPlanningCall starts a Planning Call on one planning thread of the
// request's Campaign. Checked in order, before the Manager is asked:
//
//   - the voice channel id, when given, is snowflake-shaped (CodeInvalidArgument);
//   - the Campaign is not archived (campaign_archived, as StartSession);
//   - the thread exists in the Campaign (CodeNotFound) and was not started by a
//     Campaign Guest (thread_guest_owned): a call writes what is said into the
//     thread, and a guest's thread is the one place a guest reads;
//   - this server runs voice (voice_unavailable);
//   - the voice channel, when given, is one of the Tenant's linked guild
//     (CodeInvalidArgument, rule R9) — the last check, it asks Discord.
//
// An empty voice channel id joins the guild's Default Voice Channel, which was
// checked against the linked guild when it was saved. The Manager's refusals
// are the Voice Session start's ([voiceStartError]).
func (s *ChatServer) StartPlanningCall(
	ctx context.Context,
	req *connect.Request[managementv1.StartPlanningCallRequest],
) (*connect.Response[managementv1.StartPlanningCallResponse], error) {
	tenantID, c, cerr := s.planningCallScope(ctx, req.Msg.GetCampaignId())
	if cerr != nil {
		return nil, cerr
	}
	threadID, terr := parseThreadID(req.Msg.GetThreadId())
	if terr != nil {
		return nil, terr
	}
	voiceChannelID := req.Msg.GetVoiceChannelId()
	if voiceChannelID != "" && !isSnowflake(voiceChannelID) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("voice_channel_id must be a Discord channel id"))
	}
	if c.ArchivedAt != nil {
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonCampaignArchived, "campaign is archived")
	}

	thread, err := s.store.GetPlanningThread(ctx, c.ID, threadID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("thread not found"))
	}
	if err != nil {
		return nil, internalErr(s.log, "StartPlanningCall: load thread failed", err, "thread_id", threadID)
	}
	if cerr := s.refuseGuestThread(ctx, c.ID, thread); cerr != nil {
		return nil, cerr
	}

	if s.calls == nil || !s.calls.PlanningAvailable() {
		return nil, errVoiceUnavailable()
	}
	if voiceChannelID != "" {
		if s.voiceChannels == nil {
			// Nothing to check the channel against: refused, not waved through
			// (see SetVoiceChannels).
			s.log.Error("StartPlanningCall: no voice channel lister is wired, so the channel cannot be checked")
			return nil, errVoiceUnavailable()
		}
		if err := voiceChannelLinked(ctx, s.voiceChannels, s.log, "StartPlanningCall", voiceChannelID); err != nil {
			return nil, err
		}
	}

	call, err := s.calls.StartPlanningCall(ctx, tenantID, c.ID, voiceChannelID, session.PlanningOptions{
		ThreadID:  thread.ID,
		OpenToAll: req.Msg.GetOpenToAll(),
	})
	if err != nil {
		return nil, voiceStartError(s.log, "StartPlanningCall", err)
	}
	return connect.NewResponse(&managementv1.StartPlanningCallResponse{Call: toProtoPlanningCall(call)}), nil
}

// refuseGuestThread refuses a Planning Call on a thread a Campaign Guest
// started (thread_guest_owned). Every thread written since ADR-0065 records
// its creator, a GM's too, so the creator column alone says nothing: the
// thread is a guest's when its creator is a guest of this Campaign now. A
// thread with no recorded creator (older, or imported) is the GM's.
func (s *ChatServer) refuseGuestThread(ctx context.Context, campaignID uuid.UUID, thread storage.PlanningThread) *connect.Error {
	if !thread.CreatedBy.Valid {
		return nil
	}
	_, err := s.store.GetCampaignGuest(ctx, campaignID, thread.CreatedBy.UUID)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return nil
	case err != nil:
		return internalErr(s.log, "StartPlanningCall: read thread creator's guest row failed", err, "thread_id", thread.ID)
	}
	return reasonErr(connect.CodeFailedPrecondition, reasonThreadGuestOwned,
		"this conversation belongs to a guest — start the call from one of your own")
}

// StopPlanningCall ends the Tenant's running Planning Call, whichever Campaign
// it was started from, and returns it as ended. The request's Campaign is only
// tenant-checked, and an archived one is no obstacle: a running call must
// always be stoppable. With none running — or on a server that runs none — it
// is CodeFailedPrecondition (no_planning_call).
func (s *ChatServer) StopPlanningCall(
	ctx context.Context,
	req *connect.Request[managementv1.StopPlanningCallRequest],
) (*connect.Response[managementv1.StopPlanningCallResponse], error) {
	tenantID, _, cerr := s.planningCallScope(ctx, req.Msg.GetCampaignId())
	if cerr != nil {
		return nil, cerr
	}
	noCall := func() *connect.Error {
		return reasonErr(connect.CodeFailedPrecondition, reasonNoPlanningCall, "no planning call is running")
	}
	if s.calls == nil {
		return nil, noCall()
	}
	call, err := s.calls.StopPlanningCall(ctx, tenantID)
	switch {
	case err == nil:
	case errors.Is(err, session.ErrNoPlanningCall):
		return nil, noCall()
	case errors.Is(err, session.ErrVoiceUnavailable), errors.Is(err, session.ErrSplitMode):
		return nil, errVoiceUnavailable()
	default:
		return nil, internalErr(s.log, "StopPlanningCall: manager stop failed", err)
	}
	return connect.NewResponse(&managementv1.StopPlanningCallResponse{Call: toProtoPlanningCall(call)}), nil
}

// refuseThreadInCall refuses a typed exchange into, and a delete of, the
// thread the Tenant's RUNNING Planning Call is bound to (planning_call_live),
// and only that thread: the call is the thread's one writer while it runs. A
// call that has ended, a call on another thread and a server without the
// control refuse nothing. For a Campaign Guest a thread that is not theirs
// still reads as absent, so the refusal is no hint that the id exists.
func (s *ChatServer) refuseThreadInCall(ctx context.Context, campaignID, threadID uuid.UUID) *connect.Error {
	if s.calls == nil {
		return nil
	}
	tenantID, _ := auth.TenantID(ctx) // present: chatCampaign already required it
	call, ok := s.calls.PlanningCallStatus(tenantID)
	if !ok || call.State == session.PlanningStateEnded || call.CampaignID != campaignID || call.ThreadID != threadID {
		return nil
	}
	if _, guest := guestThreadOwner(ctx); guest {
		if _, err := s.threadFor(ctx, campaignID, threadID); err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return connect.NewError(connect.CodeNotFound, errors.New("thread not found"))
			}
			return internalErr(s.log, "planning call guard: load thread failed", err, "thread_id", threadID)
		}
	}
	return reasonErr(connect.CodeFailedPrecondition, reasonPlanningCallLive,
		"a planning call is running in this conversation — end it first")
}

// toProtoPlanningCall maps a Planning Call snapshot onto the wire. ended_at is
// set only once the call has ended; end_reason is passed through verbatim (a
// stable code, optionally followed by ": " and a detail). activity is always
// one of the three real values; when it is anything but idle is the Manager's
// to decide (only a live call is).
func toProtoPlanningCall(c session.PlanningCall) *managementv1.PlanningCall {
	pb := &managementv1.PlanningCall{
		Id:             c.ID.String(),
		CampaignId:     c.CampaignID.String(),
		ThreadId:       c.ThreadID.String(),
		VoiceChannelId: c.ChannelID,
		OpenToAll:      c.OpenToAll,
		State:          toProtoPlanningCallState(c.State),
		EndReason:      c.EndReason,
		Activity:       toProtoPlanningCallActivity(c.Activity),
	}
	if !c.StartedAt.IsZero() {
		pb.StartedAt = timestamppb.New(c.StartedAt)
	}
	if !c.EndedAt.IsZero() {
		pb.EndedAt = timestamppb.New(c.EndedAt)
	}
	return pb
}

// toProtoPlanningCallState maps a call's state onto its wire enum. A state
// this binary does not know is UNSPECIFIED.
func toProtoPlanningCallState(s session.PlanningState) managementv1.PlanningCallState {
	switch s {
	case session.PlanningStateConnecting:
		return managementv1.PlanningCallState_PLANNING_CALL_STATE_CONNECTING
	case session.PlanningStateWaiting:
		return managementv1.PlanningCallState_PLANNING_CALL_STATE_WAITING
	case session.PlanningStateLive:
		return managementv1.PlanningCallState_PLANNING_CALL_STATE_LIVE
	case session.PlanningStateEnded:
		return managementv1.PlanningCallState_PLANNING_CALL_STATE_ENDED
	default:
		return managementv1.PlanningCallState_PLANNING_CALL_STATE_UNSPECIFIED
	}
}

// toProtoPlanningCallActivity maps what the Butler is doing onto its wire enum.
// A reported call always carries an activity: a snapshot without one, or with
// one this binary does not know, is IDLE. UNSPECIFIED is left to mean a server
// that reports no activity at all.
func toProtoPlanningCallActivity(a session.PlanningActivity) managementv1.PlanningCallActivity {
	switch a {
	case session.PlanningActivityThinking:
		return managementv1.PlanningCallActivity_PLANNING_CALL_ACTIVITY_THINKING
	case session.PlanningActivityAnswering:
		return managementv1.PlanningCallActivity_PLANNING_CALL_ACTIVITY_ANSWERING
	default:
		return managementv1.PlanningCallActivity_PLANNING_CALL_ACTIVITY_IDLE
	}
}

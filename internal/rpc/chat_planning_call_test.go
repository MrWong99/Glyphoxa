package rpc_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/discordshare"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// These tests pin the Planning Call procedures of ChatService (ADR-0074):
// what a start checks before the Manager is asked, how the Manager's refusals
// reach the web, the status read in every state, and the guard that keeps a
// typed exchange and a delete off the thread a running call writes to.

// planningStart is one recorded StartPlanningCall invocation.
type planningStart struct {
	tenantID, campaignID uuid.UUID
	voiceChannelID       string
	opts                 session.PlanningOptions
}

// fakePlanningCalls is the Planning Call control: it holds at most one call
// per fake, started and stopped like the Manager's, with scripted refusals.
type fakePlanningCalls struct {
	mu          sync.Mutex
	unavailable bool
	startErr    error
	stopErr     error
	call        session.PlanningCall
	has         bool

	starts       []planningStart
	stops        int
	statusTenant uuid.UUID
}

var callStartedAt = time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)

func (f *fakePlanningCalls) StartPlanningCall(_ context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string, opts session.PlanningOptions) (session.PlanningCall, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, planningStart{tenantID, campaignID, voiceChannelID, opts})
	if f.startErr != nil {
		return session.PlanningCall{}, f.startErr
	}
	f.call = session.PlanningCall{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID, ThreadID: opts.ThreadID,
		ChannelID: voiceChannelID, OpenToAll: opts.OpenToAll,
		State: session.PlanningStateConnecting, StartedAt: callStartedAt,
	}
	f.has = true
	return f.call, nil
}

func (f *fakePlanningCalls) StopPlanningCall(_ context.Context, _ uuid.UUID) (session.PlanningCall, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	if f.stopErr != nil {
		return session.PlanningCall{}, f.stopErr
	}
	if !f.has || f.call.State == session.PlanningStateEnded {
		return session.PlanningCall{}, session.ErrNoPlanningCall
	}
	f.call.State = session.PlanningStateEnded
	f.call.EndedAt = callStartedAt.Add(7 * time.Minute)
	f.call.EndReason = session.PlanningEndStopped
	return f.call, nil
}

func (f *fakePlanningCalls) PlanningCallStatus(tenantID uuid.UUID) (session.PlanningCall, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusTenant = tenantID
	return f.call, f.has
}

func (f *fakePlanningCalls) PlanningAvailable() bool { return !f.unavailable }

func (f *fakePlanningCalls) startCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.starts)
}

// linkedChannel is the one voice channel of the Tenant's linked guild.
const linkedChannel = "200000000000000001"

// planningRig is a ChatServer of one Tenant with one Campaign, one thread that
// records no creator, the Planning Call control and the voice-channel lister.
type planningRig struct {
	tenant   uuid.UUID
	store    *fakeChatStore
	campaign storage.Campaign
	thread   storage.PlanningThread
	calls    *fakePlanningCalls
	srv      *rpc.ChatServer
	gm       context.Context
}

func newPlanningRig(t *testing.T) *planningRig {
	t.Helper()
	r := &planningRig{tenant: uuid.New(), calls: &fakePlanningCalls{}}
	r.store = newFakeChatStore(r.tenant)
	r.campaign = r.store.addCampaign()
	r.thread = r.addThread(uuid.NullUUID{})
	r.srv = rpc.NewChatServer(r.store, nil)
	r.srv.SetPlanningCalls(r.calls)
	r.srv.SetVoiceChannels(&fakeChannelLister{channels: []discordshare.Channel{{ID: linkedChannel, Name: "Table"}}})
	r.gm = asGM(r.tenant)
	return r
}

// addThread stores a thread of the rig's Campaign started by createdBy.
func (r *planningRig) addThread(createdBy uuid.NullUUID) storage.PlanningThread {
	th := storage.PlanningThread{ID: uuid.New(), CampaignID: r.campaign.ID, Title: "Prep", CreatedBy: createdBy}
	r.store.threads[th.ID] = th
	return th
}

// startReq is a start on the rig's thread in the linked channel.
func (r *planningRig) startReq() *managementv1.StartPlanningCallRequest {
	return &managementv1.StartPlanningCallRequest{
		CampaignId: r.campaign.ID.String(), ThreadId: r.thread.ID.String(), VoiceChannelId: linkedChannel,
	}
}

func (r *planningRig) start(ctx context.Context, req *managementv1.StartPlanningCallRequest) (*managementv1.PlanningCall, error) {
	resp, err := r.srv.StartPlanningCall(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	return resp.Msg.GetCall(), nil
}

func (r *planningRig) get(ctx context.Context) (*managementv1.GetPlanningCallResponse, error) {
	resp, err := r.srv.GetPlanningCall(ctx, connect.NewRequest(&managementv1.GetPlanningCallRequest{CampaignId: r.campaign.ID.String()}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func (r *planningRig) stop(ctx context.Context) (*managementv1.PlanningCall, error) {
	resp, err := r.srv.StopPlanningCall(ctx, connect.NewRequest(&managementv1.StopPlanningCallRequest{CampaignId: r.campaign.ID.String()}))
	if err != nil {
		return nil, err
	}
	return resp.Msg.GetCall(), nil
}

// A start hands the Manager the context's Tenant, the Campaign, the channel
// and the thread, and maps the snapshot it returns onto the wire.
func TestStartPlanningCall_StartsAndMapsTheCall(t *testing.T) {
	t.Parallel()
	r := newPlanningRig(t)
	req := r.startReq()
	req.OpenToAll = true

	call, err := r.start(r.gm, req)
	if err != nil {
		t.Fatalf("StartPlanningCall: %v", err)
	}
	if len(r.calls.starts) != 1 {
		t.Fatalf("the control saw %d starts, want 1", len(r.calls.starts))
	}
	got := r.calls.starts[0]
	want := planningStart{r.tenant, r.campaign.ID, linkedChannel, session.PlanningOptions{ThreadID: r.thread.ID, OpenToAll: true}}
	if got != want {
		t.Errorf("the control was started with %+v, want %+v", got, want)
	}

	if call.GetId() != r.calls.call.ID.String() || call.GetCampaignId() != r.campaign.ID.String() ||
		call.GetThreadId() != r.thread.ID.String() || call.GetVoiceChannelId() != linkedChannel || !call.GetOpenToAll() {
		t.Errorf("call = %+v, want the started call's ids, channel and open_to_all", call)
	}
	if call.GetState() != managementv1.PlanningCallState_PLANNING_CALL_STATE_CONNECTING {
		t.Errorf("state = %v, want CONNECTING", call.GetState())
	}
	if !call.GetStartedAt().AsTime().Equal(callStartedAt) {
		t.Errorf("started_at = %v, want %v", call.GetStartedAt().AsTime(), callStartedAt)
	}
	if call.GetEndedAt() != nil || call.GetEndReason() != "" {
		t.Errorf("a running call carries ended_at=%v end_reason=%q, want neither", call.GetEndedAt(), call.GetEndReason())
	}
}

// What a start refuses before the Manager is asked: the Manager is never
// reached, so nothing joins a channel and nothing is spent.
func TestStartPlanningCall_RefusedBeforeTheManager(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		mutate func(r *planningRig, req *managementv1.StartPlanningCallRequest)
		code   connect.Code
		reason string
	}{
		{"campaign id is no uuid", func(_ *planningRig, req *managementv1.StartPlanningCallRequest) {
			req.CampaignId = "nope"
		}, connect.CodeInvalidArgument, ""},
		{"campaign of another tenant", func(r *planningRig, req *managementv1.StartPlanningCallRequest) {
			foreign := storage.Campaign{ID: uuid.New(), TenantID: uuid.New()}
			r.store.campaigns[foreign.ID] = foreign
			req.CampaignId = foreign.ID.String()
		}, connect.CodeNotFound, ""},
		{"thread id is no uuid", func(_ *planningRig, req *managementv1.StartPlanningCallRequest) {
			req.ThreadId = "nope"
		}, connect.CodeInvalidArgument, ""},
		{"unknown thread", func(_ *planningRig, req *managementv1.StartPlanningCallRequest) {
			req.ThreadId = uuid.NewString()
		}, connect.CodeNotFound, ""},
		{"thread of another campaign", func(r *planningRig, req *managementv1.StartPlanningCallRequest) {
			other := r.store.addCampaign()
			th := storage.PlanningThread{ID: uuid.New(), CampaignID: other.ID}
			r.store.threads[th.ID] = th
			req.ThreadId = th.ID.String()
		}, connect.CodeNotFound, ""},
		{"archived campaign", func(r *planningRig, _ *managementv1.StartPlanningCallRequest) {
			archived := r.campaign
			at := callStartedAt
			archived.ArchivedAt = &at
			r.store.campaigns[archived.ID] = archived
		}, connect.CodeFailedPrecondition, "campaign_archived"},
		{"voice channel id is no snowflake", func(_ *planningRig, req *managementv1.StartPlanningCallRequest) {
			req.VoiceChannelId = "the table channel"
		}, connect.CodeInvalidArgument, ""},
		{"voice channel outside the linked guild", func(_ *planningRig, req *managementv1.StartPlanningCallRequest) {
			req.VoiceChannelId = "300000000000000009"
		}, connect.CodeInvalidArgument, ""},
		{"no Bot token to list the guild's channels with", func(r *planningRig, _ *managementv1.StartPlanningCallRequest) {
			r.srv.SetVoiceChannels(&fakeChannelLister{err: rpc.ErrNoDiscordToken})
		}, connect.CodeFailedPrecondition, ""},
		{"no linked guild", func(r *planningRig, _ *managementv1.StartPlanningCallRequest) {
			r.srv.SetVoiceChannels(&fakeChannelLister{err: rpc.ErrNoGuildLinked})
		}, connect.CodeFailedPrecondition, ""},
		{"a channel is named and no lister is wired", func(r *planningRig, _ *managementv1.StartPlanningCallRequest) {
			r.srv.SetVoiceChannels(nil)
		}, connect.CodeFailedPrecondition, "voice_unavailable"},
		{"no control wired", func(r *planningRig, _ *managementv1.StartPlanningCallRequest) {
			r.srv.SetPlanningCalls(nil)
		}, connect.CodeFailedPrecondition, "voice_unavailable"},
		{"the control cannot run a call", func(r *planningRig, _ *managementv1.StartPlanningCallRequest) {
			r.calls.unavailable = true
		}, connect.CodeFailedPrecondition, "voice_unavailable"},
		{"the creator's guest row cannot be read", func(r *planningRig, req *managementv1.StartPlanningCallRequest) {
			req.ThreadId = r.addThread(uuid.NullUUID{UUID: uuid.New(), Valid: true}).ID.String()
			r.store.guestErr = errors.New("db down")
		}, connect.CodeInternal, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newPlanningRig(t)
			req := r.startReq()
			tc.mutate(r, req)
			_, err := r.start(r.gm, req)
			wantRefusal(t, "start", err, tc.code, tc.reason)
			if n := r.calls.startCount(); n != 0 {
				t.Errorf("a refused start reached the control %d times", n)
			}
		})
	}
}

// A thread a Campaign Guest started is refused; a thread the GM started is
// accepted although it records its creator just the same (ADR-0065 writes the
// creator of every thread), as is one with no recorded creator.
func TestStartPlanningCall_GuestOwnedThread(t *testing.T) {
	t.Parallel()
	r := newPlanningRig(t)
	gmUser, _ := auth.CurrentUser(r.gm)
	gmThread := r.addThread(uuid.NullUUID{UUID: gmUser.ID, Valid: true})
	guestThread := r.addThread(uuid.NullUUID{UUID: guestUser.ID, Valid: true})
	r.store.guests[[2]uuid.UUID{r.campaign.ID, guestUser.ID}] = true
	// The same person is a guest of ANOTHER Campaign of the Tenant: that makes
	// none of their threads here a guest's.
	elsewhere := r.store.addCampaign()
	r.store.guests[[2]uuid.UUID{elsewhere.ID, gmUser.ID}] = true

	req := r.startReq()
	req.ThreadId = guestThread.ID.String()
	_, err := r.start(r.gm, req)
	wantRefusal(t, "a call on a guest's thread", err, connect.CodeFailedPrecondition, "thread_guest_owned")
	if n := r.calls.startCount(); n != 0 {
		t.Fatalf("a call on a guest's thread reached the control %d times", n)
	}

	req.ThreadId = gmThread.ID.String()
	call, err := r.start(r.gm, req)
	if err != nil {
		t.Fatalf("a call on the GM's own thread: %v", err)
	}
	if call.GetThreadId() != gmThread.ID.String() {
		t.Errorf("call thread = %s, want the GM's thread %s", call.GetThreadId(), gmThread.ID)
	}
}

// An empty voice channel id is the guild's Default Voice Channel: it is passed
// through as empty and needs no lister, like StartSession.
func TestStartPlanningCall_EmptyChannelIsTheDefault(t *testing.T) {
	t.Parallel()
	r := newPlanningRig(t)
	r.srv.SetVoiceChannels(nil)
	req := r.startReq()
	req.VoiceChannelId = ""
	if _, err := r.start(r.gm, req); err != nil {
		t.Fatalf("StartPlanningCall: %v", err)
	}
	if got := r.calls.starts[0].voiceChannelID; got != "" {
		t.Errorf("voice channel handed to the control = %q, want empty", got)
	}
}

// The Manager's refusals keep the code and reason StartSession gives for the
// same condition, plus the two a Planning Call adds.
func TestStartPlanningCall_ManagerRefusalsCarryReason(t *testing.T) {
	t.Parallel()
	wrapped := func(err error) error { return fmt.Errorf("session: %w", err) }
	cases := []struct {
		name   string
		err    error
		code   connect.Code
		reason string
	}{
		{"a voice session is live", session.ErrSessionActive, connect.CodeAlreadyExists, "session_active"},
		{"a planning call runs", session.ErrPlanningCallActive, connect.CodeAlreadyExists, "planning_call_active"},
		{"allowance exhausted", wrapped(session.ErrAllowanceExhausted), connect.CodeResourceExhausted, "allowance_exhausted"},
		{"platform budget", wrapped(session.ErrPlatformBudgetExhausted), connect.CodeResourceExhausted, "platform_budget_exhausted"},
		{"presence limit", session.ErrSessionLimit, connect.CodeResourceExhausted, "session_limit"},
		{"discord not configured", session.ErrDiscordNotConfigured, connect.CodeFailedPrecondition, "discord_not_configured"},
		{"bot token missing", session.ErrDiscordTokenMissing, connect.CodeFailedPrecondition, "bot_token_missing"},
		{"voice unavailable", session.ErrVoiceUnavailable, connect.CodeFailedPrecondition, "voice_unavailable"},
		{"split deployment", session.ErrSplitMode, connect.CodeFailedPrecondition, "voice_unavailable"},
		{"shutting down", session.ErrManagerClosed, connect.CodeUnavailable, "shutting_down"},
		{"unclassified", errors.New("boom"), connect.CodeInternal, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newPlanningRig(t)
			r.calls.startErr = tc.err
			_, err := r.start(r.gm, r.startReq())
			wantRefusal(t, "start", err, tc.code, tc.reason)
		})
	}
}

// The status read in every state of a call: none, running, and ended a short
// while ago with its reason passed through verbatim.
func TestGetPlanningCall_ReportsTheTenantsCall(t *testing.T) {
	t.Parallel()
	r := newPlanningRig(t)

	got, err := r.get(r.gm)
	if err != nil {
		t.Fatalf("GetPlanningCall with no call: %v", err)
	}
	if got.GetCall() != nil || !got.GetAvailable() {
		t.Errorf("no call: call=%v available=%v, want none and available", got.GetCall(), got.GetAvailable())
	}
	if r.calls.statusTenant != r.tenant {
		t.Errorf("the status was read for tenant %s, want the context's %s", r.calls.statusTenant, r.tenant)
	}

	started, err := r.start(r.gm, r.startReq())
	if err != nil {
		t.Fatalf("StartPlanningCall: %v", err)
	}
	r.calls.call.State = session.PlanningStateLive
	got, err = r.get(r.gm)
	if err != nil {
		t.Fatalf("GetPlanningCall while running: %v", err)
	}
	if got.GetCall().GetId() != started.GetId() || got.GetCall().GetState() != managementv1.PlanningCallState_PLANNING_CALL_STATE_LIVE {
		t.Errorf("running call = %+v, want %s LIVE", got.GetCall(), started.GetId())
	}

	// The call is the Tenant's, not the Campaign's: read from another Campaign
	// of the Tenant it is reported all the same, under its own campaign id.
	other := r.store.addCampaign()
	resp, err := r.srv.GetPlanningCall(r.gm, connect.NewRequest(&managementv1.GetPlanningCallRequest{CampaignId: other.ID.String()}))
	if err != nil {
		t.Fatalf("GetPlanningCall from another campaign: %v", err)
	}
	if resp.Msg.GetCall().GetCampaignId() != r.campaign.ID.String() {
		t.Errorf("call read from another campaign names campaign %s, want %s", resp.Msg.GetCall().GetCampaignId(), r.campaign.ID)
	}

	const reason = "idle_no_audio: nobody spoke for 15m0s"
	endedAt := callStartedAt.Add(20 * time.Minute)
	r.calls.call.State, r.calls.call.EndedAt, r.calls.call.EndReason = session.PlanningStateEnded, endedAt, reason
	got, err = r.get(r.gm)
	if err != nil {
		t.Fatalf("GetPlanningCall after the end: %v", err)
	}
	ended := got.GetCall()
	if ended.GetState() != managementv1.PlanningCallState_PLANNING_CALL_STATE_ENDED || ended.GetEndReason() != reason ||
		!ended.GetEndedAt().AsTime().Equal(endedAt) {
		t.Errorf("ended call = %+v, want ENDED at %v with reason %q", ended, endedAt, reason)
	}
}

// Every state of the Manager's snapshot has its wire value; a state this
// binary does not know is UNSPECIFIED, never a wrong one.
func TestGetPlanningCall_StateMapping(t *testing.T) {
	t.Parallel()
	for state, want := range map[session.PlanningState]managementv1.PlanningCallState{
		session.PlanningStateConnecting: managementv1.PlanningCallState_PLANNING_CALL_STATE_CONNECTING,
		session.PlanningStateWaiting:    managementv1.PlanningCallState_PLANNING_CALL_STATE_WAITING,
		session.PlanningStateLive:       managementv1.PlanningCallState_PLANNING_CALL_STATE_LIVE,
		session.PlanningStateEnded:      managementv1.PlanningCallState_PLANNING_CALL_STATE_ENDED,
		session.PlanningState("paused"): managementv1.PlanningCallState_PLANNING_CALL_STATE_UNSPECIFIED,
	} {
		r := newPlanningRig(t)
		r.calls.call, r.calls.has = session.PlanningCall{ID: uuid.New(), State: state, StartedAt: callStartedAt}, true
		got, err := r.get(r.gm)
		if err != nil {
			t.Fatalf("GetPlanningCall(%s): %v", state, err)
		}
		if got.GetCall().GetState() != want {
			t.Errorf("state %q = %v, want %v", state, got.GetCall().GetState(), want)
		}
	}
}

// Every activity of the Manager's snapshot has its wire value. A reported call
// always says what the Butler is doing: a snapshot without an activity, and one
// this binary does not know, read as IDLE and never as UNSPECIFIED, which is
// what a server that reports no activity at all sends. The start and the stop
// carry it like the status read does.
func TestGetPlanningCall_ActivityMapping(t *testing.T) {
	t.Parallel()
	for activity, want := range map[session.PlanningActivity]managementv1.PlanningCallActivity{
		session.PlanningActivityIdle:         managementv1.PlanningCallActivity_PLANNING_CALL_ACTIVITY_IDLE,
		session.PlanningActivityThinking:     managementv1.PlanningCallActivity_PLANNING_CALL_ACTIVITY_THINKING,
		session.PlanningActivityAnswering:    managementv1.PlanningCallActivity_PLANNING_CALL_ACTIVITY_ANSWERING,
		session.PlanningActivity(""):         managementv1.PlanningCallActivity_PLANNING_CALL_ACTIVITY_IDLE,
		session.PlanningActivity("dreaming"): managementv1.PlanningCallActivity_PLANNING_CALL_ACTIVITY_IDLE,
	} {
		r := newPlanningRig(t)
		r.calls.call, r.calls.has = session.PlanningCall{
			ID: uuid.New(), State: session.PlanningStateLive, Activity: activity, StartedAt: callStartedAt,
		}, true
		got, err := r.get(r.gm)
		if err != nil {
			t.Fatalf("GetPlanningCall(%s): %v", activity, err)
		}
		if got.GetCall().GetActivity() != want {
			t.Errorf("activity %q = %v, want %v", activity, got.GetCall().GetActivity(), want)
		}
	}

	r := newPlanningRig(t)
	started, err := r.start(r.gm, r.startReq())
	if err != nil {
		t.Fatalf("StartPlanningCall: %v", err)
	}
	if got := started.GetActivity(); got != managementv1.PlanningCallActivity_PLANNING_CALL_ACTIVITY_IDLE {
		t.Errorf("activity of a started call = %v, want IDLE", got)
	}
}

// A server that runs no voice answers the poll with available=false and no
// error, whether no control is wired or the wired one cannot run a call.
func TestGetPlanningCall_Unavailable(t *testing.T) {
	t.Parallel()
	t.Run("no control wired", func(t *testing.T) {
		t.Parallel()
		r := newPlanningRig(t)
		r.srv.SetPlanningCalls(nil)
		got, err := r.get(r.gm)
		if err != nil {
			t.Fatalf("GetPlanningCall: %v", err)
		}
		if got.GetAvailable() || got.GetCall() != nil {
			t.Errorf("got available=%v call=%v, want unavailable and no call", got.GetAvailable(), got.GetCall())
		}
	})
	t.Run("the control cannot run a call", func(t *testing.T) {
		t.Parallel()
		r := newPlanningRig(t)
		r.calls.unavailable = true
		got, err := r.get(r.gm)
		if err != nil {
			t.Fatalf("GetPlanningCall: %v", err)
		}
		if got.GetAvailable() {
			t.Error("available = true, want false")
		}
	})
	t.Run("a campaign of another tenant is still not found", func(t *testing.T) {
		t.Parallel()
		r := newPlanningRig(t)
		r.srv.SetPlanningCalls(nil)
		_, err := r.srv.GetPlanningCall(r.gm, connect.NewRequest(&managementv1.GetPlanningCallRequest{CampaignId: uuid.NewString()}))
		if connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("err = %v, want NotFound", err)
		}
	})
}

// Stop returns the call as ended; with none running it is the no_planning_call
// precondition, on a server with a control and on one without.
func TestStopPlanningCall(t *testing.T) {
	t.Parallel()
	t.Run("ends the running call", func(t *testing.T) {
		t.Parallel()
		r := newPlanningRig(t)
		started, err := r.start(r.gm, r.startReq())
		if err != nil {
			t.Fatalf("StartPlanningCall: %v", err)
		}
		// Archiving the Campaign must not strand a running call.
		archived := r.campaign
		at := callStartedAt
		archived.ArchivedAt = &at
		r.store.campaigns[archived.ID] = archived

		ended, err := r.stop(r.gm)
		if err != nil {
			t.Fatalf("StopPlanningCall: %v", err)
		}
		if ended.GetId() != started.GetId() || ended.GetState() != managementv1.PlanningCallState_PLANNING_CALL_STATE_ENDED ||
			ended.GetEndReason() != "stopped" || ended.GetEndedAt() == nil {
			t.Errorf("stopped call = %+v, want %s ENDED with reason stopped and an end time", ended, started.GetId())
		}
	})
	t.Run("none running", func(t *testing.T) {
		t.Parallel()
		r := newPlanningRig(t)
		_, err := r.stop(r.gm)
		wantRefusal(t, "stop", err, connect.CodeFailedPrecondition, "no_planning_call")
	})
	t.Run("no control wired", func(t *testing.T) {
		t.Parallel()
		r := newPlanningRig(t)
		r.srv.SetPlanningCalls(nil)
		_, err := r.stop(r.gm)
		wantRefusal(t, "stop", err, connect.CodeFailedPrecondition, "no_planning_call")
	})
	t.Run("the manager fails", func(t *testing.T) {
		t.Parallel()
		r := newPlanningRig(t)
		r.calls.stopErr = errors.New("boom")
		_, err := r.stop(r.gm)
		wantRefusal(t, "stop", err, connect.CodeInternal, "")
	})
}

// The guest gate refuses a Campaign Guest before a handler runs; should one
// arrive anyway, no Planning Call procedure serves them, whatever they hold.
func TestPlanningCall_GuestIsRefusedByTheHandlers(t *testing.T) {
	t.Parallel()
	r := newPlanningRig(t)
	guest := asGuest(r.tenant, r.campaign.ID, auth.RightPlanningUse, auth.RightTranscriptsRead)
	if _, err := r.start(r.gm, r.startReq()); err != nil {
		t.Fatalf("StartPlanningCall as the GM: %v", err)
	}

	if _, err := r.get(guest); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("guest Get = %v, want PermissionDenied", err)
	}
	if _, err := r.start(guest, r.startReq()); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("guest Start = %v, want PermissionDenied", err)
	}
	if _, err := r.stop(guest); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("guest Stop = %v, want PermissionDenied", err)
	}
	if r.calls.startCount() != 1 || r.calls.stops != 0 {
		t.Errorf("a guest reached the control: starts=%d stops=%d, want 1 and 0", r.calls.startCount(), r.calls.stops)
	}
}

// exchangeClient mounts the rig's server with engine behind HTTP, as the GM or
// whoever with makes the caller: PlanningExchange is a stream.
func (r *planningRig) exchangeClient(t *testing.T, engine rpc.ChatEngine, with func(context.Context) context.Context) managementv1connect.ChatServiceClient {
	t.Helper()
	r.srv.SetEngine(engine)
	mux := http.NewServeMux()
	mux.Handle(r.srv.Handler(connect.WithInterceptors(ctxInjector{with: with})))
	httpSrv := httptest.NewServer(mux)
	t.Cleanup(httpSrv.Close)
	return managementv1connect.NewChatServiceClient(http.DefaultClient, httpSrv.URL, connect.WithProtoJSON())
}

func exchangeOn(t *testing.T, client managementv1connect.ChatServiceClient, campaignID, threadID uuid.UUID) error {
	t.Helper()
	stream, err := client.PlanningExchange(context.Background(), connect.NewRequest(&managementv1.PlanningExchangeRequest{
		CampaignId: campaignID.String(), ThreadId: threadID.String(), Message: "What did the cult want?",
	}))
	if err != nil {
		return err
	}
	_, err = receiveAll(t, stream)
	return err
}

// While a call runs, its thread takes no typed exchange and cannot be deleted;
// every other thread is untouched, and so is the call's own once it has ended.
func TestPlanningCall_ItsThreadIsLockedWhileItRuns(t *testing.T) {
	t.Parallel()
	r := newPlanningRig(t)
	other := r.addThread(uuid.NullUUID{})
	engine := &markEngine{}
	client := r.exchangeClient(t, engine, func(context.Context) context.Context { return r.gm })
	deleteThread := func(id uuid.UUID) error {
		_, err := r.srv.DeletePlanningThread(r.gm, connect.NewRequest(&managementv1.DeletePlanningThreadRequest{
			CampaignId: r.campaign.ID.String(), ThreadId: id.String(),
		}))
		return err
	}
	if _, err := r.start(r.gm, r.startReq()); err != nil {
		t.Fatalf("StartPlanningCall: %v", err)
	}

	wantRefusal(t, "a typed exchange into the call's thread", exchangeOn(t, client, r.campaign.ID, r.thread.ID),
		connect.CodeFailedPrecondition, "planning_call_live")
	if engine.calls != 0 {
		t.Fatalf("a typed exchange into the call's thread reached the engine %d times", engine.calls)
	}
	wantRefusal(t, "deleting the call's thread", deleteThread(r.thread.ID), connect.CodeFailedPrecondition, "planning_call_live")
	if _, kept := r.store.threads[r.thread.ID]; !kept {
		t.Fatal("the call's thread was deleted from under it")
	}

	if err := exchangeOn(t, client, r.campaign.ID, other.ID); err != nil {
		t.Errorf("a typed exchange into another thread during the call: %v", err)
	}
	if engine.calls != 1 || engine.gotThread != other.ID {
		t.Errorf("engine calls = %d on thread %s, want 1 on the other thread %s", engine.calls, engine.gotThread, other.ID)
	}
	if err := deleteThread(other.ID); err != nil {
		t.Errorf("deleting another thread during the call: %v", err)
	}

	// Ended: the status still reports the call for a while, and locks nothing.
	if _, err := r.stop(r.gm); err != nil {
		t.Fatalf("StopPlanningCall: %v", err)
	}
	if err := exchangeOn(t, client, r.campaign.ID, r.thread.ID); err != nil {
		t.Errorf("a typed exchange after the call ended: %v", err)
	}
	if err := deleteThread(r.thread.ID); err != nil {
		t.Errorf("deleting the thread after the call ended: %v", err)
	}
}

// A Campaign Guest naming the call's thread — which is never theirs — is told
// it does not exist, as for any other thread of the GM's: the lock is no hint
// that the id is real.
func TestPlanningCall_LockedThreadStaysInvisibleToAGuest(t *testing.T) {
	t.Parallel()
	r := newPlanningRig(t)
	if _, err := r.start(r.gm, r.startReq()); err != nil {
		t.Fatalf("StartPlanningCall: %v", err)
	}
	guest := asGuest(r.tenant, r.campaign.ID, auth.RightPlanningUse)
	engine := &markEngine{}
	client := r.exchangeClient(t, engine, func(context.Context) context.Context { return guest })

	if err := exchangeOn(t, client, r.campaign.ID, r.thread.ID); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("guest exchange into the call's thread = %v, want NotFound", err)
	}
	_, err := r.srv.DeletePlanningThread(guest, connect.NewRequest(&managementv1.DeletePlanningThreadRequest{
		CampaignId: r.campaign.ID.String(), ThreadId: r.thread.ID.String(),
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("guest delete of the call's thread = %v, want NotFound", err)
	}
	if engine.calls != 0 {
		t.Errorf("the engine was reached %d times", engine.calls)
	}
}

// ctxPlanningCalls is a control whose status read takes the request's context
// and can fail: the claim-plane control of a split deployment, where the
// status is a database read. The Manager of all Mode has no such read.
type ctxPlanningCalls struct {
	*fakePlanningCalls
	statusErr error
	ctxReads  int
	// gotRequestCtx is whether the last read's context carried the request's
	// marker value, i.e. was the request's own.
	gotRequestCtx bool
}

type planningCtxMarker struct{}

func (f *ctxPlanningCalls) PlanningCallStatusContext(ctx context.Context, tenantID uuid.UUID) (session.PlanningCall, bool, error) {
	f.mu.Lock()
	f.ctxReads++
	f.gotRequestCtx = ctx.Value(planningCtxMarker{}) != nil
	err := f.statusErr
	f.mu.Unlock()
	if err != nil {
		return session.PlanningCall{}, false, err
	}
	call, ok := f.fakePlanningCalls.PlanningCallStatus(tenantID)
	return call, ok, nil
}

// PlanningCallStatus must not be what a handler reads when the ctx-aware read
// exists: it cannot report a failed read.
func (f *ctxPlanningCalls) PlanningCallStatus(uuid.UUID) (session.PlanningCall, bool) {
	panic("the handler read the status without the request's context")
}

func newCtxPlanningRig(t *testing.T) (*planningRig, *ctxPlanningCalls) {
	t.Helper()
	r := newPlanningRig(t)
	calls := &ctxPlanningCalls{fakePlanningCalls: r.calls}
	r.srv.SetPlanningCalls(calls)
	return r, calls
}

// A control with a ctx-aware status read is read through it, under the
// request's context.
func TestGetPlanningCall_ReadsThroughTheCtxAwareStatus(t *testing.T) {
	t.Parallel()
	r, calls := newCtxPlanningRig(t)
	if _, err := r.start(r.gm, r.startReq()); err != nil {
		t.Fatalf("StartPlanningCall: %v", err)
	}
	got, err := r.get(context.WithValue(r.gm, planningCtxMarker{}, true))
	if err != nil {
		t.Fatalf("GetPlanningCall: %v", err)
	}
	if got.GetCall().GetId() != r.calls.call.ID.String() || !got.GetAvailable() {
		t.Errorf("got call %v available %v, want the started call and available", got.GetCall(), got.GetAvailable())
	}
	if calls.ctxReads != 1 || !calls.gotRequestCtx {
		t.Errorf("ctx-aware reads = %d, under the request's context = %v; want 1 and true", calls.ctxReads, calls.gotRequestCtx)
	}
}

// A status read that fails is CodeUnavailable, never "no call": the Planning
// view keeps its bar on an error, and would drop it on an empty answer.
func TestGetPlanningCall_FailedStatusReadIsUnavailable(t *testing.T) {
	t.Parallel()
	r, calls := newCtxPlanningRig(t)
	calls.statusErr = errors.New("connection reset by peer at 10.0.0.7")
	_, err := r.get(r.gm)
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("GetPlanningCall err = %v, want Unavailable", err)
	}
	if strings.Contains(err.Error(), "10.0.0.7") {
		t.Errorf("the client's error carries the store's message: %v", err)
	}
}

// The guard on the call's thread fails closed: while the status cannot be
// read, no typed exchange and no delete goes through, on any thread, because
// any of them may be the one a running call writes to.
func TestPlanningCall_ThreadGuardFailsClosed(t *testing.T) {
	t.Parallel()
	r, calls := newCtxPlanningRig(t)
	engine := &markEngine{}
	client := r.exchangeClient(t, engine, func(context.Context) context.Context { return r.gm })
	calls.statusErr = errors.New("connection reset")

	// The reason marks it as no provider failure: the Planning panel then
	// asks for another try, and does not send the GM to the provider settings.
	wantRefusal(t, "a typed exchange while the status is unreadable", exchangeOn(t, client, r.campaign.ID, r.thread.ID),
		connect.CodeUnavailable, "unclassified")
	if engine.calls != 0 {
		t.Errorf("the engine was reached %d times", engine.calls)
	}
	_, err := r.srv.DeletePlanningThread(r.gm, connect.NewRequest(&managementv1.DeletePlanningThreadRequest{
		CampaignId: r.campaign.ID.String(), ThreadId: r.thread.ID.String(),
	}))
	wantRefusal(t, "a delete while the status is unreadable", err, connect.CodeUnavailable, "unclassified")
	if _, kept := r.store.threads[r.thread.ID]; !kept {
		t.Error("the thread was deleted while the status was unreadable")
	}

	// Readable again: the guard is the one it was.
	calls.mu.Lock()
	calls.statusErr = nil
	calls.mu.Unlock()
	if _, err := r.start(r.gm, r.startReq()); err != nil {
		t.Fatalf("StartPlanningCall: %v", err)
	}
	wantRefusal(t, "a typed exchange into the call's thread", exchangeOn(t, client, r.campaign.ID, r.thread.ID),
		connect.CodeFailedPrecondition, "planning_call_live")
}

// available says whether the bar is shown at all. With new calls switched off
// it stays true for as long as a call runs, so that call can still be ended;
// an ended call does not keep it.
func TestGetPlanningCall_AvailableWhileACallRuns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		call  *session.PlanningCall
		want  bool
		state managementv1.PlanningCallState
	}{
		{"starts off, no call", nil, false, managementv1.PlanningCallState_PLANNING_CALL_STATE_UNSPECIFIED},
		{"starts off, a call is connecting", &session.PlanningCall{State: session.PlanningStateConnecting}, true, managementv1.PlanningCallState_PLANNING_CALL_STATE_CONNECTING},
		{"starts off, a call is live", &session.PlanningCall{State: session.PlanningStateLive}, true, managementv1.PlanningCallState_PLANNING_CALL_STATE_LIVE},
		{"starts off, the call has ended", &session.PlanningCall{State: session.PlanningStateEnded, EndReason: "stopped"}, false, managementv1.PlanningCallState_PLANNING_CALL_STATE_ENDED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newPlanningRig(t)
			r.calls.unavailable = true
			if tc.call != nil {
				tc.call.ID, tc.call.StartedAt = uuid.New(), callStartedAt
				r.calls.call, r.calls.has = *tc.call, true
			}
			got, err := r.get(r.gm)
			if err != nil {
				t.Fatalf("GetPlanningCall: %v", err)
			}
			if got.GetAvailable() != tc.want || got.GetCall().GetState() != tc.state {
				t.Errorf("available = %v, call state %v; want %v, %v", got.GetAvailable(), got.GetCall().GetState(), tc.want, tc.state)
			}
		})
	}

	// A start stays refused while starts are off, whatever available says.
	r := newPlanningRig(t)
	r.calls.unavailable = true
	r.calls.call, r.calls.has = session.PlanningCall{ID: uuid.New(), State: session.PlanningStateLive}, true
	_, err := r.start(r.gm, r.startReq())
	wantRefusal(t, "a start with starts off", err, connect.CodeFailedPrecondition, "voice_unavailable")
	if r.calls.startCount() != 0 {
		t.Error("the refused start reached the control")
	}
}

// A stop the hosting worker has not confirmed in time is retryable, with the
// reason StopSession gives for the same state; so are the refusals of a start
// that only the claim plane produces.
func TestPlanningCall_ClaimPlaneRefusals(t *testing.T) {
	t.Parallel()
	r := newPlanningRig(t)
	r.calls.stopErr = session.ErrStopPending
	_, err := r.stop(r.gm)
	wantRefusal(t, "stop", err, connect.CodeUnavailable, "stop_pending")

	for _, tc := range []struct {
		err    error
		code   connect.Code
		reason string
	}{
		{session.ErrIntentPending, connect.CodeUnavailable, "worker_pending"},
		{session.ErrIntentCancelled, connect.CodeAborted, "start_cancelled"},
	} {
		r := newPlanningRig(t)
		r.calls.startErr = tc.err
		_, err := r.start(r.gm, r.startReq())
		wantRefusal(t, "start", err, tc.code, tc.reason)
	}
}

// A client that went away while a start or a stop waited (on a split
// deployment, up to the start or stop budget) is no fault of the server:
// CodeCanceled and an Info line, as for a stopped PlanningExchange. That needs
// the request's own context to have ended: a deadline from anywhere else is a
// failure like any other, and a refusal keeps its own code.
func TestPlanningCall_ClientGoneIsCanceled(t *testing.T) {
	t.Parallel()
	cancelled := func(parent context.Context) context.Context {
		ctx, cancel := context.WithCancel(parent)
		cancel()
		return ctx
	}
	pastDeadline := func(parent context.Context) context.Context {
		ctx, cancel := context.WithDeadline(parent, time.Now().Add(-time.Second))
		t.Cleanup(cancel)
		return ctx
	}
	alive := func(parent context.Context) context.Context { return parent }
	for _, tc := range []struct {
		name     string
		ctx      func(context.Context) context.Context
		err      error
		code     connect.Code
		reason   string
		logLevel string
	}{
		{"the client cancelled", cancelled, context.Canceled, connect.CodeCanceled, "", "INFO"},
		{"the client cancelled, a store read reports it", cancelled, fmt.Errorf("session: poll: %w", context.Canceled), connect.CodeCanceled, "", "INFO"},
		{"the client's deadline passed", pastDeadline, context.DeadlineExceeded, connect.CodeCanceled, "", "INFO"},
		{"a deadline that is not the client's", alive, fmt.Errorf("session: poll: %w", context.DeadlineExceeded), connect.CodeInternal, "", "ERROR"},
	} {
		for _, op := range []string{"start", "stop"} {
			t.Run(op+": "+tc.name, func(t *testing.T) {
				t.Parallel()
				r, logs := newLoggedPlanningRig(t)
				r.calls.startErr, r.calls.stopErr = tc.err, tc.err
				var err error
				if op == "start" {
					_, err = r.start(tc.ctx(r.gm), r.startReq())
				} else {
					_, err = r.stop(tc.ctx(r.gm))
				}
				wantRefusal(t, op, err, tc.code, tc.reason)
				if got := logs.String(); strings.Count(got, "level=") != 1 || !strings.Contains(got, "level="+tc.logLevel) {
					t.Errorf("%s logged %q, want one line at %s", op, got, tc.logLevel)
				}
			})
		}
	}

	t.Run("a refusal keeps its code after the client left", func(t *testing.T) {
		t.Parallel()
		r, _ := newLoggedPlanningRig(t)
		r.calls.startErr, r.calls.stopErr = session.ErrIntentPending, session.ErrStopPending
		_, err := r.start(cancelled(r.gm), r.startReq())
		wantRefusal(t, "start", err, connect.CodeUnavailable, "worker_pending")
		_, err = r.stop(cancelled(r.gm))
		wantRefusal(t, "stop", err, connect.CodeUnavailable, "stop_pending")
	})
}

// newLoggedPlanningRig is newPlanningRig with the server's log kept.
func newLoggedPlanningRig(t *testing.T) (*planningRig, *bytes.Buffer) {
	t.Helper()
	r := newPlanningRig(t)
	logs := &bytes.Buffer{}
	r.srv = rpc.NewChatServer(r.store, slog.New(slog.NewTextHandler(logs, nil)))
	r.srv.SetPlanningCalls(r.calls)
	r.srv.SetVoiceChannels(&fakeChannelLister{channels: []discordshare.Channel{{ID: linkedChannel, Name: "Table"}}})
	return r, logs
}

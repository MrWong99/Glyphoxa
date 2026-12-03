package rpc_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
)

// A scoped Stop of a start that is still pending or claimed (split mode:
// Active reports nothing yet) is not refused: the guard compares the scope
// with the Campaign of the session Stop acts on (#692).
func TestStopSession_ScopedStopsPendingStart(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	mgr := &fakeSessionManager{hasBound: true, bound: w.b.ID}
	if _, err := w.client(t, mgr).StopSession(context.Background(), connect.NewRequest(&managementv1.StopSessionRequest{
		CampaignId: w.b.ID.String(),
	})); err != nil {
		t.Fatalf("StopSession: %v", err)
	}
	if mgr.stopCalls != 1 {
		t.Fatalf("manager Stop called %d times, want 1", mgr.stopCalls)
	}
}

// A scoped Stop of B while the Tenant's pending or claimed start is bound to A
// (Active reports nothing yet) is refused: the bound Campaign, not Active,
// decides (#692).
func TestStopSession_ScopedRefusesPendingStartOfOtherCampaign(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	mgr := &fakeSessionManager{hasBound: true, bound: w.a.ID}
	_, err := w.client(t, mgr).StopSession(context.Background(), connect.NewRequest(&managementv1.StopSessionRequest{
		CampaignId: w.b.ID.String(),
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "no_active_session" {
		t.Fatalf("err = %v (reason %q), want FailedPrecondition no_active_session", err, errorReason(err))
	}
	if mgr.stopCalls != 0 {
		t.Fatalf("manager Stop called %d times, want 0", mgr.stopCalls)
	}
}

// A control call scoped to campaign B never acts on the Tenant's session of
// campaign A: Stop, both mutes and the Stand-in are refused as "no active
// voice session" for B, and the manager is never asked (#692).
func TestStopSession_ScopeMismatchRefused(t *testing.T) {
	t.Parallel()
	calls := map[string]func(c managementv1connect.SessionServiceClient, b string) error{
		"StopSession": func(c managementv1connect.SessionServiceClient, b string) error {
			_, err := c.StopSession(context.Background(), connect.NewRequest(&managementv1.StopSessionRequest{CampaignId: b}))
			return err
		},
		"SetAgentMute": func(c managementv1connect.SessionServiceClient, b string) error {
			_, err := c.SetAgentMute(context.Background(), connect.NewRequest(&managementv1.SetAgentMuteRequest{AgentId: agentA, Muted: true, CampaignId: b}))
			return err
		},
		"SetAllMute": func(c managementv1connect.SessionServiceClient, b string) error {
			_, err := c.SetAllMute(context.Background(), connect.NewRequest(&managementv1.SetAllMuteRequest{Muted: true, CampaignId: b}))
			return err
		},
		"SetStandIn": func(c managementv1connect.SessionServiceClient, b string) error {
			_, err := c.SetStandIn(context.Background(), connect.NewRequest(&managementv1.SetStandInRequest{CharacterId: agentA, Active: true, CampaignId: b}))
			return err
		},
	}
	for name, call := range calls {
		w := newSessionScopeWorld()
		mgr := w.liveA()
		mgr.campaignAgentIDs = []string{agentA}
		mgr.rosterIDs = []string{agentA}
		err := call(w.client(t, mgr), w.b.ID.String())
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "no_active_session" {
			t.Fatalf("%s: err = %v (reason %q), want FailedPrecondition no_active_session", name, err, errorReason(err))
		}
		if mgr.stopCalls != 0 || len(mgr.muted) != 0 || len(mgr.standInCalls) != 0 {
			t.Fatalf("%s: manager acted (stop %d, muted %v, stand-ins %d), want untouched", name, mgr.stopCalls, mgr.muted, len(mgr.standInCalls))
		}
	}
}

// agentA is a voiced Agent / Character id of campaign A's live session.
const agentA = "6f1d2c3b-4a59-4e1f-9b7a-0c2d3e4f5a6b"

// With no session at all, a scoped Stop answers exactly what the manager
// answers unscoped: the guard adds no wording of its own.
func TestStopSession_ScopedNoSessionAnswersManagerError(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	mgr := &fakeSessionManager{}
	_, err := w.client(t, mgr).StopSession(context.Background(), connect.NewRequest(&managementv1.StopSessionRequest{
		CampaignId: w.b.ID.String(),
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "no_active_session" {
		t.Fatalf("err = %v (reason %q), want FailedPrecondition no_active_session", err, errorReason(err))
	}
	if msg := err.(*connect.Error).Message(); msg != "no active voice session" {
		t.Fatalf("message = %q, want the manager mapping's wording", msg)
	}
	if mgr.stopCalls != 1 {
		t.Fatalf("manager Stop called %d times, want 1 (it answers no session itself)", mgr.stopCalls)
	}
}

// A legacy caller that names no Campaign pays no extra read: the guard never
// asks the manager for the bound Campaign.
func TestStopSession_UnscopedDoesNotCallBoundCampaign(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	mgr := w.liveA()
	mgr.campaignAgentIDs = []string{agentA}
	c := w.client(t, mgr)
	if _, err := c.SetAgentMute(context.Background(), connect.NewRequest(&managementv1.SetAgentMuteRequest{AgentId: agentA, Muted: true})); err != nil {
		t.Fatalf("SetAgentMute: %v", err)
	}
	if _, err := c.SetAllMute(context.Background(), connect.NewRequest(&managementv1.SetAllMuteRequest{Muted: false})); err != nil {
		t.Fatalf("SetAllMute: %v", err)
	}
	if _, err := c.StopSession(context.Background(), connect.NewRequest(&managementv1.StopSessionRequest{})); err != nil {
		t.Fatalf("StopSession: %v", err)
	}
	if mgr.boundCalls != 0 {
		t.Fatalf("BoundCampaign called %d times, want 0 for unscoped calls", mgr.boundCalls)
	}
}

// A scoped call on the session's own Campaign reaches the manager.
func TestSetAllMute_ScopedSameCampaignActs(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	mgr := w.liveA()
	mgr.rosterIDs = []string{agentA}
	resp, err := w.client(t, mgr).SetAllMute(context.Background(), connect.NewRequest(&managementv1.SetAllMuteRequest{Muted: true, CampaignId: w.a.ID.String()}))
	if err != nil {
		t.Fatalf("SetAllMute: %v", err)
	}
	if got := resp.Msg.GetMutedAgentIds(); len(got) != 1 || got[0] != agentA {
		t.Fatalf("muted = %v, want [%s]", got, agentA)
	}
}

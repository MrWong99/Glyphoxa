package rpc_test

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// liveAWithControls is campaign A's live session with a muted Agent, spend
// and an active Stand-in: everything a scoped read of B must not carry.
func (w *sessionScopeWorld) liveAWithControls() *fakeSessionManager {
	mgr := w.liveA()
	mgr.muted = map[string]struct{}{agentA: {}}
	mgr.spend = spend.Status{State: "soft", EstimatedUSD: 1.5}
	w.store.standInIDs = map[uuid.UUID][]uuid.UUID{mgr.current.ID: {uuid.New()}}
	return mgr
}

func (w *sessionScopeWorld) getSession(t *testing.T, mgr *fakeSessionManager, campaignID string) *managementv1.GetSessionResponse {
	t.Helper()
	resp, err := w.client(t, mgr).GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{CampaignId: campaignID}))
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if w.logs.Len() != 0 {
		t.Fatalf("GetSession logged an error: %s", w.logs.String())
	}
	return resp.Msg
}

func TestGetSession_ScopedSameCampaignLive(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	mgr := w.liveAWithControls()
	got := w.getSession(t, mgr, w.a.ID.String())
	if !got.GetActive() || got.GetSession().GetId() != mgr.current.ID.String() || got.GetLiveCampaignId() != w.a.ID.String() {
		t.Fatalf("response = %+v, want A's live session with live_campaign_id A", got)
	}
	if len(got.GetMutedAgentIds()) != 1 || got.GetSpendCapState() != "soft" || len(got.GetStandinCharacterIds()) != 1 {
		t.Fatalf("response = %+v, want the live controls", got)
	}
}

// The Session screen of campaign B while A is live: B's own last session,
// idle, none of A's live controls — and where the Tenant is live.
func TestGetSession_ScopedOtherCampaignLive(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	mgr := w.liveAWithControls()
	lastB := storage.VoiceSession{ID: uuid.New(), CampaignID: w.b.ID, Status: storage.VoiceSessionEnded}
	w.store.latest, w.store.latestErr = lastB, nil
	got := w.getSession(t, mgr, w.b.ID.String())
	if got.GetActive() || got.GetSession().GetId() != lastB.ID.String() || w.store.latestCampaign != w.b.ID {
		t.Fatalf("response = %+v (latest read for %s), want idle with B's last session", got, w.store.latestCampaign)
	}
	if got.GetLiveCampaignId() != w.a.ID.String() {
		t.Fatalf("live_campaign_id = %q, want A %s", got.GetLiveCampaignId(), w.a.ID)
	}
	if len(got.GetMutedAgentIds()) != 0 || got.GetSpendCapState() != "" || got.GetEstimatedSpendUsd() != 0 || len(got.GetStandinCharacterIds()) != 0 {
		t.Fatalf("response = %+v, want none of A's live controls", got)
	}
}

// A scope naming a Campaign outside the Tenant reads no session at all, even
// while the Tenant is live.
func TestGetSession_ScopedForeignTenantCampaignWhileLive(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	mgr := w.liveAWithControls()
	w.store.latest, w.store.latestErr = storage.VoiceSession{ID: uuid.New(), Status: storage.VoiceSessionEnded}, nil
	got := w.getSession(t, mgr, uuid.NewString())
	if got.GetActive() || got.GetSession() != nil || w.store.latestCampaign != uuid.Nil {
		t.Fatalf("response = %+v (latest read for %s), want idle, no session, no session read", got, w.store.latestCampaign)
	}
	if got.GetLiveCampaignId() != w.a.ID.String() {
		t.Fatalf("live_campaign_id = %q, want A %s", got.GetLiveCampaignId(), w.a.ID)
	}
}

func TestGetSession_ScopedArchivedWhileOtherLive(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	now := time.Now()
	w.b.ArchivedAt = &now
	w.store.byID[w.b.ID] = w.b
	// B has a last session on record: an archived scope must not read it.
	w.store.latest, w.store.latestErr = storage.VoiceSession{ID: uuid.New(), CampaignID: w.b.ID, Status: storage.VoiceSessionEnded}, nil
	mgr := w.liveAWithControls()
	got := w.getSession(t, mgr, w.b.ID.String())
	if got.GetActive() || got.GetSession() != nil || got.GetLiveCampaignId() != w.a.ID.String() || w.store.latestCampaign != uuid.Nil {
		t.Fatalf("response = %+v (latest read for %s), want idle, no session, no session read, live_campaign_id A", got, w.store.latestCampaign)
	}
}

// A legacy caller sees today's live response plus where the Tenant is live,
// and an idle Tenant reports no live Campaign.
func TestGetSession_UnscopedUnchanged_PlusLiveCampaignID(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	mgr := w.liveAWithControls()
	got := w.getSession(t, mgr, "")
	if !got.GetActive() || got.GetSession().GetId() != mgr.current.ID.String() || got.GetLiveCampaignId() != w.a.ID.String() || len(got.GetMutedAgentIds()) != 1 {
		t.Fatalf("response = %+v, want A's live session with live_campaign_id A", got)
	}

	idle := newSessionScopeWorld()
	if got := idle.getSession(t, &fakeSessionManager{}, ""); got.GetActive() || got.GetLiveCampaignId() != "" {
		t.Fatalf("idle response = %+v, want inactive with no live_campaign_id", got)
	}
}

package rpc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

func agentMemoryClient(t *testing.T, store *fakeAgentMemoryStore) managementv1connect.CampaignServiceClient {
	t.Helper()
	return campaignClient(t, rpc.CampaignStores{Active: store, AgentMemory: store})
}

func TestListAgentMemory_GroupsBySessionNewestFirst(t *testing.T) {
	t.Parallel()
	campID := uuid.New()
	agentID := uuid.New()
	sessOld := uuid.New()
	sessNew := uuid.New()
	c1, c2, c3, c4 := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	tOldStart := time.Date(2026, 6, 1, 18, 0, 0, 0, time.UTC)
	tOldEnd := time.Date(2026, 6, 1, 20, 0, 0, 0, time.UTC)
	tNewStart := time.Date(2026, 6, 8, 18, 0, 0, 0, time.UTC)
	tNewEnd := time.Date(2026, 6, 8, 21, 0, 0, 0, time.UTC)

	store := newFakeAgentMemoryStore()
	store.campaign = storage.Campaign{ID: campID}
	store.agents[agentID] = storage.Agent{ID: agentID, CampaignID: campID, Role: storage.AgentRoleCharacter, Name: "Flo"}
	// Storage returns chunks ordered started_at DESC, id DESC.
	store.chunks = []storage.AgentMemoryChunk{
		{
			ID: c1, VoiceSessionID: sessNew, Content: "Latest exchange in session 2",
			StartedAt: tNewStart.Add(30 * time.Minute), SessionStartedAt: tNewStart, SessionEndedAt: &tNewEnd, SessionStatus: storage.VoiceSessionEnded,
		},
		{
			ID: c2, VoiceSessionID: sessNew, Content: "Earlier exchange in session 2",
			StartedAt: tNewStart.Add(10 * time.Minute), SessionStartedAt: tNewStart, SessionEndedAt: &tNewEnd, SessionStatus: storage.VoiceSessionEnded,
		},
		{
			ID: c3, VoiceSessionID: sessOld, Content: "Exchange in session 1",
			StartedAt: tOldStart.Add(15 * time.Minute), SessionStartedAt: tOldStart, SessionEndedAt: &tOldEnd, SessionStatus: storage.VoiceSessionEnded,
		},
		{
			ID: c4, VoiceSessionID: uuid.Nil, Content: "Unbound imported chunk",
			StartedAt: tOldStart.Add(-24 * time.Hour),
		},
	}

	client := agentMemoryClient(t, store)
	resp, err := client.ListAgentMemory(context.Background(), connect.NewRequest(&managementv1.ListAgentMemoryRequest{
		AgentId: agentID.String(),
	}))
	if err != nil {
		t.Fatalf("ListAgentMemory: %v", err)
	}
	if store.listCamp != campID || store.listAgent != agentID {
		t.Fatalf("store called with campaign=%s agent=%s, want %s / %s", store.listCamp, store.listAgent, campID, agentID)
	}
	msg := resp.Msg
	if msg.GetTotalChunkCount() != 4 || msg.GetSessionCount() != 3 || len(msg.GetSessions()) != 3 {
		t.Fatalf("summary = (total=%d sessions=%d len=%d), want (4, 3, 3)",
			msg.GetTotalChunkCount(), msg.GetSessionCount(), len(msg.GetSessions()))
	}

	s0 := msg.GetSessions()[0]
	if s0.GetVoiceSessionId() != sessNew.String() || s0.GetChunkCount() != 2 || s0.GetStatus() != "ended" {
		t.Fatalf("session[0] = %+v, want sessNew with 2 ended chunks", s0)
	}
	if !s0.GetStartedAt().AsTime().Equal(tNewStart) || !s0.GetEndedAt().AsTime().Equal(tNewEnd) {
		t.Errorf("session[0] timestamps = (%v, %v), want (%v, %v)", s0.GetStartedAt().AsTime(), s0.GetEndedAt().AsTime(), tNewStart, tNewEnd)
	}
	if s0.GetChunks()[0].GetId() != c1.String() || s0.GetChunks()[1].GetId() != c2.String() {
		t.Errorf("session[0] chunk order = [%s, %s], want [%s, %s]",
			s0.GetChunks()[0].GetId(), s0.GetChunks()[1].GetId(), c1, c2)
	}

	s1 := msg.GetSessions()[1]
	if s1.GetVoiceSessionId() != sessOld.String() || s1.GetChunkCount() != 1 || s1.GetChunks()[0].GetId() != c3.String() {
		t.Fatalf("session[1] = %+v, want sessOld with c3", s1)
	}

	s2 := msg.GetSessions()[2]
	if s2.GetVoiceSessionId() != "" || s2.GetChunkCount() != 1 || s2.GetChunks()[0].GetId() != c4.String() || s2.GetStartedAt() != nil {
		t.Fatalf("session[2] = %+v, want unbound session with c4", s2)
	}
}

func TestListAgentMemory_EmptyAndButlerSupported(t *testing.T) {
	t.Parallel()
	campID := uuid.New()
	butlerID := uuid.New()
	charID := uuid.New()

	store := newFakeAgentMemoryStore()
	store.campaign = storage.Campaign{ID: campID}
	store.agents[butlerID] = storage.Agent{ID: butlerID, CampaignID: campID, Role: storage.AgentRoleButler, Name: "Glyphoxa"}
	store.agents[charID] = storage.Agent{ID: charID, CampaignID: campID, Role: storage.AgentRoleCharacter, Name: "Flo"}

	client := agentMemoryClient(t, store)

	// Empty state for Character NPC.
	resp, err := client.ListAgentMemory(context.Background(), connect.NewRequest(&managementv1.ListAgentMemoryRequest{
		AgentId: charID.String(),
	}))
	if err != nil {
		t.Fatalf("ListAgentMemory (empty char): %v", err)
	}
	if resp.Msg.GetTotalChunkCount() != 0 || resp.Msg.GetSessionCount() != 0 || len(resp.Msg.GetSessions()) != 0 {
		t.Fatalf("empty char response = %+v, want zero counts", resp.Msg)
	}

	// Butler with linked chunk is also allowed.
	store.chunks = []storage.AgentMemoryChunk{
		{ID: uuid.New(), VoiceSessionID: uuid.New(), Content: "Butler recalled something", StartedAt: time.Now().UTC(), SessionStartedAt: time.Now().UTC(), SessionStatus: storage.VoiceSessionEnded},
	}
	bResp, err := client.ListAgentMemory(context.Background(), connect.NewRequest(&managementv1.ListAgentMemoryRequest{
		AgentId: butlerID.String(),
	}))
	if err != nil {
		t.Fatalf("ListAgentMemory (butler): %v", err)
	}
	if bResp.Msg.GetTotalChunkCount() != 1 || bResp.Msg.GetSessionCount() != 1 {
		t.Fatalf("butler response = %+v, want 1 chunk in 1 session", bResp.Msg)
	}
}

func TestListAgentMemory_ValidationAndScoping(t *testing.T) {
	t.Parallel()
	campA, campB := uuid.New(), uuid.New()
	agentA, agentB := uuid.New(), uuid.New()

	store := newFakeAgentMemoryStore()
	store.campaign = storage.Campaign{ID: campA}
	store.agents[agentA] = storage.Agent{ID: agentA, CampaignID: campA}
	store.agents[agentB] = storage.Agent{ID: agentB, CampaignID: campB}

	client := agentMemoryClient(t, store)

	for _, badID := range []string{"", "not-a-uuid", uuid.Nil.String()} {
		_, err := client.ListAgentMemory(context.Background(), connect.NewRequest(&managementv1.ListAgentMemoryRequest{AgentId: badID}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("agent_id=%q: code = %v, want InvalidArgument", badID, connect.CodeOf(err))
		}
	}

	// Missing agent → NotFound.
	if _, err := client.ListAgentMemory(context.Background(), connect.NewRequest(&managementv1.ListAgentMemoryRequest{
		AgentId: uuid.NewString(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("missing agent: code = %v, want NotFound", connect.CodeOf(err))
	}

	// Cross-campaign agent → NotFound (never calls ListAgentMemoryChunks).
	if _, err := client.ListAgentMemory(context.Background(), connect.NewRequest(&managementv1.ListAgentMemoryRequest{
		AgentId: agentB.String(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("cross-campaign agent: code = %v, want NotFound", connect.CodeOf(err))
	}
	if store.listCalls != 0 {
		t.Errorf("ListAgentMemoryChunks called %d times for invalid/foreign agents, want 0", store.listCalls)
	}

	// Storage failure → CodeInternal.
	store.listErr = errAny
	if _, err := client.ListAgentMemory(context.Background(), connect.NewRequest(&managementv1.ListAgentMemoryRequest{
		AgentId: agentA.String(),
	})); connect.CodeOf(err) != connect.CodeInternal {
		t.Errorf("store error: code = %v, want Internal", connect.CodeOf(err))
	}
}

func TestDetachAgentMemory_AllThreeModes(t *testing.T) {
	t.Parallel()
	campID := uuid.New()
	agentID := uuid.New()
	sessID := uuid.New()
	c1, c2 := uuid.New(), uuid.New()

	t.Run("chunks mode deduplicates ids", func(t *testing.T) {
		t.Parallel()
		store := newFakeAgentMemoryStore()
		store.campaign = storage.Campaign{ID: campID}
		store.agents[agentID] = storage.Agent{ID: agentID, CampaignID: campID}
		store.detachCount = 2
		client := agentMemoryClient(t, store)

		resp, err := client.DetachAgentMemory(context.Background(), connect.NewRequest(&managementv1.DetachAgentMemoryRequest{
			AgentId:  agentID.String(),
			ChunkIds: []string{c1.String(), c2.String(), c1.String()},
		}))
		if err != nil {
			t.Fatalf("DetachAgentMemory(chunks): %v", err)
		}
		if resp.Msg.GetDetachedCount() != 2 {
			t.Fatalf("detached_count = %d, want 2", resp.Msg.GetDetachedCount())
		}
		if store.detachChunksCalls != 1 || store.detachChunksCamp != campID || store.detachChunksAgent != agentID || len(store.detachChunksIDs) != 2 {
			t.Fatalf("store call = (calls=%d camp=%s agent=%s ids=%v), want 1/%s/%s/2",
				store.detachChunksCalls, store.detachChunksCamp, store.detachChunksAgent, store.detachChunksIDs, campID, agentID)
		}
	})

	t.Run("session mode", func(t *testing.T) {
		t.Parallel()
		store := newFakeAgentMemoryStore()
		store.campaign = storage.Campaign{ID: campID}
		store.agents[agentID] = storage.Agent{ID: agentID, CampaignID: campID}
		store.detachCount = 5
		client := agentMemoryClient(t, store)

		resp, err := client.DetachAgentMemory(context.Background(), connect.NewRequest(&managementv1.DetachAgentMemoryRequest{
			AgentId:        agentID.String(),
			VoiceSessionId: sessID.String(),
		}))
		if err != nil {
			t.Fatalf("DetachAgentMemory(session): %v", err)
		}
		if resp.Msg.GetDetachedCount() != 5 {
			t.Fatalf("detached_count = %d, want 5", resp.Msg.GetDetachedCount())
		}
		if store.detachSessionCalls != 1 || store.detachSessionCamp != campID || store.detachSessionAgent != agentID || store.detachSessionID != sessID {
			t.Fatalf("store call mismatch: calls=%d camp=%s agent=%s sess=%s",
				store.detachSessionCalls, store.detachSessionCamp, store.detachSessionAgent, store.detachSessionID)
		}
	})

	t.Run("all mode", func(t *testing.T) {
		t.Parallel()
		store := newFakeAgentMemoryStore()
		store.campaign = storage.Campaign{ID: campID}
		store.agents[agentID] = storage.Agent{ID: agentID, CampaignID: campID, Role: storage.AgentRoleButler}
		store.detachCount = 12
		client := agentMemoryClient(t, store)

		resp, err := client.DetachAgentMemory(context.Background(), connect.NewRequest(&managementv1.DetachAgentMemoryRequest{
			AgentId:   agentID.String(),
			DetachAll: true,
		}))
		if err != nil {
			t.Fatalf("DetachAgentMemory(all): %v", err)
		}
		if resp.Msg.GetDetachedCount() != 12 {
			t.Fatalf("detached_count = %d, want 12", resp.Msg.GetDetachedCount())
		}
		if store.detachAllCalls != 1 || store.detachAllCamp != campID || store.detachAllAgent != agentID {
			t.Fatalf("store call mismatch: calls=%d camp=%s agent=%s",
				store.detachAllCalls, store.detachAllCamp, store.detachAllAgent)
		}
	})
}

func TestDetachAgentMemory_ValidationAndCrossCampaign(t *testing.T) {
	t.Parallel()
	campA, campB := uuid.New(), uuid.New()
	agentA, agentB := uuid.New(), uuid.New()

	store := newFakeAgentMemoryStore()
	store.campaign = storage.Campaign{ID: campA}
	store.agents[agentA] = storage.Agent{ID: agentA, CampaignID: campA}
	store.agents[agentB] = storage.Agent{ID: agentB, CampaignID: campB}
	client := agentMemoryClient(t, store)

	tooMany := make([]string, 501)
	for i := range tooMany {
		tooMany[i] = uuid.NewString()
	}

	invalidCases := []struct {
		name string
		req  *managementv1.DetachAgentMemoryRequest
	}{
		{"empty agent_id", &managementv1.DetachAgentMemoryRequest{DetachAll: true}},
		{"bad agent_id", &managementv1.DetachAgentMemoryRequest{AgentId: "bad", DetachAll: true}},
		{"nil agent_id", &managementv1.DetachAgentMemoryRequest{AgentId: uuid.Nil.String(), DetachAll: true}},
		{"no mode set", &managementv1.DetachAgentMemoryRequest{AgentId: agentA.String()}},
		{"chunks + session", &managementv1.DetachAgentMemoryRequest{AgentId: agentA.String(), ChunkIds: []string{uuid.NewString()}, VoiceSessionId: uuid.NewString()}},
		{"chunks + all", &managementv1.DetachAgentMemoryRequest{AgentId: agentA.String(), ChunkIds: []string{uuid.NewString()}, DetachAll: true}},
		{"session + all", &managementv1.DetachAgentMemoryRequest{AgentId: agentA.String(), VoiceSessionId: uuid.NewString(), DetachAll: true}},
		{"all three modes", &managementv1.DetachAgentMemoryRequest{AgentId: agentA.String(), ChunkIds: []string{uuid.NewString()}, VoiceSessionId: uuid.NewString(), DetachAll: true}},
		{"invalid chunk_id", &managementv1.DetachAgentMemoryRequest{AgentId: agentA.String(), ChunkIds: []string{"nope"}}},
		{"nil chunk_id", &managementv1.DetachAgentMemoryRequest{AgentId: agentA.String(), ChunkIds: []string{uuid.Nil.String()}}},
		{"too many chunk_ids", &managementv1.DetachAgentMemoryRequest{AgentId: agentA.String(), ChunkIds: tooMany}},
		{"invalid voice_session_id", &managementv1.DetachAgentMemoryRequest{AgentId: agentA.String(), VoiceSessionId: "not-a-uuid"}},
		{"nil voice_session_id", &managementv1.DetachAgentMemoryRequest{AgentId: agentA.String(), VoiceSessionId: uuid.Nil.String()}},
	}
	for _, tc := range invalidCases {
		_, err := client.DetachAgentMemory(context.Background(), connect.NewRequest(tc.req))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: code = %v, want InvalidArgument (err=%v)", tc.name, connect.CodeOf(err), err)
		}
	}

	// Cross-campaign agent → NotFound.
	if _, err := client.DetachAgentMemory(context.Background(), connect.NewRequest(&managementv1.DetachAgentMemoryRequest{
		AgentId:   agentB.String(),
		DetachAll: true,
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("cross-campaign agent: code = %v, want NotFound", connect.CodeOf(err))
	}

	// Missing agent → NotFound.
	if _, err := client.DetachAgentMemory(context.Background(), connect.NewRequest(&managementv1.DetachAgentMemoryRequest{
		AgentId:   uuid.NewString(),
		DetachAll: true,
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("missing agent: code = %v, want NotFound", connect.CodeOf(err))
	}

	if store.detachChunksCalls+store.detachSessionCalls+store.detachAllCalls != 0 {
		t.Fatalf("no store detach should have executed for invalid/foreign requests")
	}

	// Storage failure → Internal.
	store.detachErr = errAny
	if _, err := client.DetachAgentMemory(context.Background(), connect.NewRequest(&managementv1.DetachAgentMemoryRequest{
		AgentId:   agentA.String(),
		DetachAll: true,
	})); connect.CodeOf(err) != connect.CodeInternal {
		t.Errorf("store error: code = %v, want Internal", connect.CodeOf(err))
	}
}

func TestForgetSessionMemory_HappyPathAndGuards(t *testing.T) {
	t.Parallel()
	campA, campB := uuid.New(), uuid.New()
	endedID := uuid.New()
	failedID := uuid.New()
	runningID := uuid.New()
	foreignID := uuid.New()

	store := &fakeSessionStore{
		campaign:    storage.Campaign{ID: campA},
		forgetCount: 7,
		voiceSessions: map[uuid.UUID]storage.VoiceSession{
			endedID:   {ID: endedID, CampaignID: campA, Status: storage.VoiceSessionEnded},
			failedID:  {ID: failedID, CampaignID: campA, Status: storage.VoiceSessionFailed},
			runningID: {ID: runningID, CampaignID: campA, Status: storage.VoiceSessionRunning},
			foreignID: {ID: foreignID, CampaignID: campB, Status: storage.VoiceSessionEnded},
		},
	}
	client := newSessionClient(t, &fakeSessionManager{}, store)

	// Ended session → succeeds.
	resp, err := client.ForgetSessionMemory(context.Background(), connect.NewRequest(&managementv1.ForgetSessionMemoryRequest{
		SessionId: endedID.String(),
	}))
	if err != nil {
		t.Fatalf("ForgetSessionMemory(ended): %v", err)
	}
	if resp.Msg.GetDetachedChunkCount() != 7 || store.forgetCalls != 1 || store.forgetCampaign != campA || store.forgetSessionID != endedID {
		t.Fatalf("ended forget = (count=%d calls=%d camp=%s sess=%s), want 7/1/%s/%s",
			resp.Msg.GetDetachedChunkCount(), store.forgetCalls, store.forgetCampaign, store.forgetSessionID, campA, endedID)
	}

	// Failed session → also allowed.
	store.forgetCount = 3
	resp, err = client.ForgetSessionMemory(context.Background(), connect.NewRequest(&managementv1.ForgetSessionMemoryRequest{
		SessionId: failedID.String(),
	}))
	if err != nil {
		t.Fatalf("ForgetSessionMemory(failed): %v", err)
	}
	if resp.Msg.GetDetachedChunkCount() != 3 {
		t.Fatalf("failed detached_chunk_count = %d, want 3", resp.Msg.GetDetachedChunkCount())
	}

	callsBefore := store.forgetCalls

	// Running session → FailedPrecondition (never mutates).
	if _, err := client.ForgetSessionMemory(context.Background(), connect.NewRequest(&managementv1.ForgetSessionMemoryRequest{
		SessionId: runningID.String(),
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("running session: code = %v, want FailedPrecondition", connect.CodeOf(err))
	}

	// Cross-campaign session → NotFound (never leaks existence).
	if _, err := client.ForgetSessionMemory(context.Background(), connect.NewRequest(&managementv1.ForgetSessionMemoryRequest{
		SessionId: foreignID.String(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("foreign session: code = %v, want NotFound", connect.CodeOf(err))
	}

	// Missing session → NotFound.
	if _, err := client.ForgetSessionMemory(context.Background(), connect.NewRequest(&managementv1.ForgetSessionMemoryRequest{
		SessionId: uuid.NewString(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("missing session: code = %v, want NotFound", connect.CodeOf(err))
	}

	// Invalid session_id → InvalidArgument.
	for _, bad := range []string{"", "bad-uuid", uuid.Nil.String()} {
		if _, err := client.ForgetSessionMemory(context.Background(), connect.NewRequest(&managementv1.ForgetSessionMemoryRequest{
			SessionId: bad,
		})); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("bad session_id=%q: code = %v, want InvalidArgument", bad, connect.CodeOf(err))
		}
	}

	if store.forgetCalls != callsBefore {
		t.Fatalf("ForgetSessionMemory store method ran %d extra times on rejected calls", store.forgetCalls-callsBefore)
	}

	// Storage error → Internal.
	store.forgetErr = errAny
	if _, err := client.ForgetSessionMemory(context.Background(), connect.NewRequest(&managementv1.ForgetSessionMemoryRequest{
		SessionId: endedID.String(),
	})); connect.CodeOf(err) != connect.CodeInternal {
		t.Errorf("store error: code = %v, want Internal", connect.CodeOf(err))
	}
}

func TestVoiceSession_MemoryStatusPopulatedForGMAndHiddenForGuest(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	campID := uuid.New()
	sRecall := uuid.New()
	sForgotten := uuid.New()
	sEmpty := uuid.New()
	now := time.Date(2026, 6, 10, 18, 0, 0, 0, time.UTC)

	makeStore := func() *fakeSessionStore {
		return &fakeSessionStore{
			campaign: storage.Campaign{ID: campID, TenantID: tenantID},
			latest:   storage.VoiceSession{ID: sRecall, CampaignID: campID, Status: storage.VoiceSessionEnded, StartedAt: now},
			listSessions: []storage.VoiceSession{
				{ID: sRecall, CampaignID: campID, Status: storage.VoiceSessionEnded, StartedAt: now},
				{ID: sForgotten, CampaignID: campID, Status: storage.VoiceSessionEnded, StartedAt: now.Add(-time.Hour)},
				{ID: sEmpty, CampaignID: campID, Status: storage.VoiceSessionEnded, StartedAt: now.Add(-2 * time.Hour)},
			},
			memoryCounts: map[uuid.UUID]storage.SessionMemoryStatus{
				sRecall:    {TotalChunks: 10, RecallableChunks: 8, Forgotten: false},
				sForgotten: {TotalChunks: 6, RecallableChunks: 0, Forgotten: true},
			},
		}
	}

	t.Run("GM sees memory counts on ListSessions and GetSession", func(t *testing.T) {
		t.Parallel()
		store := makeStore()
		client := newSessionClientWithTenant(t, &fakeSessionManager{}, store, tenantID)

		listResp, err := client.ListSessions(context.Background(), connect.NewRequest(&managementv1.ListSessionsRequest{}))
		if err != nil {
			t.Fatalf("ListSessions: %v", err)
		}
		if store.memoryCountsCalls != 1 || len(store.memoryCountsIDs) != 3 {
			t.Fatalf("SessionMemoryCounts calls=%d ids=%d, want 1 batch of 3", store.memoryCountsCalls, len(store.memoryCountsIDs))
		}
		sessions := listResp.Msg.GetSessions()
		if len(sessions) != 3 {
			t.Fatalf("len(sessions) = %d, want 3", len(sessions))
		}
		if sessions[0].GetMemoryChunkCount() != 8 || sessions[0].GetMemoryForgotten() {
			t.Errorf("sRecall = (%d, %v), want (8, false)", sessions[0].GetMemoryChunkCount(), sessions[0].GetMemoryForgotten())
		}
		if sessions[1].GetMemoryChunkCount() != 0 || !sessions[1].GetMemoryForgotten() {
			t.Errorf("sForgotten = (%d, %v), want (0, true)", sessions[1].GetMemoryChunkCount(), sessions[1].GetMemoryForgotten())
		}
		if sessions[2].GetMemoryChunkCount() != 0 || sessions[2].GetMemoryForgotten() {
			t.Errorf("sEmpty = (%d, %v), want (0, false)", sessions[2].GetMemoryChunkCount(), sessions[2].GetMemoryForgotten())
		}

		getResp, err := client.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
		if err != nil {
			t.Fatalf("GetSession: %v", err)
		}
		if getResp.Msg.GetSession().GetMemoryChunkCount() != 8 || getResp.Msg.GetSession().GetMemoryForgotten() {
			t.Errorf("GetSession idle = (%d, %v), want (8, false)",
				getResp.Msg.GetSession().GetMemoryChunkCount(), getResp.Msg.GetSession().GetMemoryForgotten())
		}
	})

	t.Run("Campaign Guest never sees memory status", func(t *testing.T) {
		t.Parallel()
		store := makeStore()
		injectGuest := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				ctx = auth.WithTenant(ctx, tenantID)
				ctx = auth.WithGuest(ctx, auth.GuestScope{
					CampaignID: campID,
					Rights:     auth.NewRightSet(auth.RightTranscriptsRead),
				})
				return next(ctx, req)
			}
		})
		mux := http.NewServeMux()
		mux.Handle(rpc.NewSessionServer(&fakeSessionManager{}, store, nil, nil).Handler(connect.WithInterceptors(injectGuest)))
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		client := managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())

		listResp, err := client.ListSessions(context.Background(), connect.NewRequest(&managementv1.ListSessionsRequest{}))
		if err != nil {
			t.Fatalf("guest ListSessions: %v", err)
		}
		if store.memoryCountsCalls != 0 {
			t.Fatalf("guest ListSessions called SessionMemoryCounts %d times, want 0", store.memoryCountsCalls)
		}
		for _, vs := range listResp.Msg.GetSessions() {
			if vs.GetMemoryChunkCount() != 0 || vs.GetMemoryForgotten() {
				t.Errorf("guest session %s leaked memory state: (%d, %v)", vs.GetId(), vs.GetMemoryChunkCount(), vs.GetMemoryForgotten())
			}
		}

		getResp, err := client.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
		if err != nil {
			t.Fatalf("guest GetSession: %v", err)
		}
		if getResp.Msg.GetSession().GetMemoryChunkCount() != 0 || getResp.Msg.GetSession().GetMemoryForgotten() {
			t.Errorf("guest GetSession leaked memory state: (%d, %v)",
				getResp.Msg.GetSession().GetMemoryChunkCount(), getResp.Msg.GetSession().GetMemoryForgotten())
		}
	})
}

// memoryAuditSink records Audit Trail events emitted through the real auth stack.
type memoryAuditSink struct {
	mu     sync.Mutex
	events []storage.AuditEvent
}

func (s *memoryAuditSink) Record(_ context.Context, e storage.AuditEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

func (s *memoryAuditSink) all() []storage.AuditEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]storage.AuditEvent(nil), s.events...)
}

type memoryFakeAuthN struct{ user storage.User }

func (a memoryFakeAuthN) AuthenticateSession(_ context.Context, token string) (storage.User, error) {
	if token == "valid-sess" {
		return a.user, nil
	}
	return storage.User{}, storage.ErrNotFound
}

type memoryFakeWorkspaces struct{ ws storage.Workspace }

func (w memoryFakeWorkspaces) ResolveWorkspace(_ context.Context, _ storage.User, _ string) (storage.Workspace, error) {
	return w.ws, nil
}

func memorySignedIn[T any](msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	req.Header().Set("Cookie", auth.SessionCookieName+"=valid-sess; "+auth.CSRFCookieName+"=csrf-tok")
	req.Header().Set("X-CSRF-Token", "csrf-tok")
	return req
}

func TestAgentMemory_GuestGateAndAuditTrail(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	campID := uuid.New()
	agentID := uuid.New()
	sessID := uuid.New()
	chunkID := uuid.New()
	user := storage.User{ID: uuid.New(), DiscordUserID: "902001", Name: "GM Ada", Role: "operator"}

	setup := func(ws storage.Workspace) (managementv1connect.CampaignServiceClient, managementv1connect.SessionServiceClient, *memoryAuditSink, *fakeAgentMemoryStore, *fakeSessionStore) {
		sink := &memoryAuditSink{}
		stack := auth.NewPolicy(memoryFakeAuthN{user: user}, nil).
			WithWorkspaces(memoryFakeWorkspaces{ws: ws}).
			WithAudit(sink, auth.EdgeConfig{}).
			Stack()

		memStore := newFakeAgentMemoryStore()
		memStore.campaign = storage.Campaign{ID: campID, TenantID: tenantID}
		memStore.campaignsByID[campID] = memStore.campaign
		memStore.agents[agentID] = storage.Agent{ID: agentID, CampaignID: campID}
		memStore.detachCount = 4

		sessStore := &fakeSessionStore{
			campaign: storage.Campaign{ID: campID, TenantID: tenantID},
			byID:     map[uuid.UUID]storage.Campaign{campID: {ID: campID, TenantID: tenantID}},
			voiceSessions: map[uuid.UUID]storage.VoiceSession{
				sessID: {ID: sessID, CampaignID: campID, Status: storage.VoiceSessionEnded},
			},
			forgetCount: 9,
		}

		campSrv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: memStore, AgentMemory: memStore})
		sessSrv := rpc.NewSessionServer(&fakeSessionManager{}, sessStore, nil, nil)

		mux := http.NewServeMux()
		mux.Handle(campSrv.Handler(stack.HandlerOptions()...))
		mux.Handle(sessSrv.Handler(stack.HandlerOptions()...))
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		return managementv1connect.NewCampaignServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON()),
			managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON()),
			sink, memStore, sessStore
	}

	t.Run("GM mutations emit audit events with resolved campaign and targets", func(t *testing.T) {
		t.Parallel()
		campClient, sessClient, sink, _, _ := setup(storage.Workspace{TenantID: tenantID})

		// Read-only ListAgentMemory is NOT audited.
		if _, err := campClient.ListAgentMemory(context.Background(), memorySignedIn(&managementv1.ListAgentMemoryRequest{
			CampaignId: campID.String(),
			AgentId:    agentID.String(),
		})); err != nil {
			t.Fatalf("ListAgentMemory: %v", err)
		}
		if got := sink.all(); len(got) != 0 {
			t.Fatalf("ListAgentMemory emitted %d audit events, want 0", len(got))
		}

		// DetachAgentMemory (chunks mode) emits audit event.
		if _, err := campClient.DetachAgentMemory(context.Background(), memorySignedIn(&managementv1.DetachAgentMemoryRequest{
			CampaignId: campID.String(),
			AgentId:    agentID.String(),
			ChunkIds:   []string{chunkID.String()},
		})); err != nil {
			t.Fatalf("DetachAgentMemory(chunks): %v", err)
		}

		// DetachAgentMemory (detach_all mode) emits audit event with detach_mode=all.
		if _, err := campClient.DetachAgentMemory(context.Background(), memorySignedIn(&managementv1.DetachAgentMemoryRequest{
			CampaignId: campID.String(),
			AgentId:    agentID.String(),
			DetachAll:  true,
		})); err != nil {
			t.Fatalf("DetachAgentMemory(all): %v", err)
		}

		// ForgetSessionMemory emits audit event with session_id and detached_chunk_count.
		if _, err := sessClient.ForgetSessionMemory(context.Background(), memorySignedIn(&managementv1.ForgetSessionMemoryRequest{
			CampaignId: campID.String(),
			SessionId:  sessID.String(),
		})); err != nil {
			t.Fatalf("ForgetSessionMemory: %v", err)
		}

		events := sink.all()
		if len(events) != 3 {
			t.Fatalf("audit events = %d, want 3: %+v", len(events), events)
		}

		e0 := events[0]
		if e0.Action != managementv1connect.CampaignServiceDetachAgentMemoryProcedure ||
			e0.Outcome != storage.AuditOutcomeOK ||
			e0.CampaignID == nil || *e0.CampaignID != campID ||
			e0.Targets["agent_id"] != agentID.String() ||
			e0.Targets["chunk_ids"] != chunkID.String() ||
			e0.Targets["detach_mode"] != "chunks" ||
			e0.Targets["detached_count"] != "4" {
			t.Errorf("event[0] = %+v, want DetachAgentMemory chunks audit", e0)
		}

		e1 := events[1]
		if e1.Action != managementv1connect.CampaignServiceDetachAgentMemoryProcedure ||
			e1.Outcome != storage.AuditOutcomeOK ||
			e1.Targets["detach_mode"] != "all" ||
			e1.Targets["agent_id"] != agentID.String() {
			t.Errorf("event[1] = %+v, want DetachAgentMemory all audit", e1)
		}

		e2 := events[2]
		if e2.Action != managementv1connect.SessionServiceForgetSessionMemoryProcedure ||
			e2.Outcome != storage.AuditOutcomeOK ||
			e2.CampaignID == nil || *e2.CampaignID != campID ||
			e2.Targets["session_id"] != sessID.String() ||
			e2.Targets["detached_chunk_count"] != "9" {
			t.Errorf("event[2] = %+v, want ForgetSessionMemory audit", e2)
		}
	})

	t.Run("Campaign Guest with transcripts.read is denied on all three RPCs", func(t *testing.T) {
		t.Parallel()
		guestWS := storage.Workspace{
			TenantID:   tenantID,
			Guest:      true,
			CampaignID: campID,
			Rights:     auth.GuestRightStrings(auth.NormalizeGuestRights(auth.GuestRights())),
		}
		campClient, sessClient, sink, memStore, sessStore := setup(guestWS)

		if _, err := campClient.ListAgentMemory(context.Background(), memorySignedIn(&managementv1.ListAgentMemoryRequest{
			CampaignId: campID.String(),
			AgentId:    agentID.String(),
		})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("guest ListAgentMemory code = %v, want PermissionDenied", connect.CodeOf(err))
		}
		if _, err := campClient.DetachAgentMemory(context.Background(), memorySignedIn(&managementv1.DetachAgentMemoryRequest{
			CampaignId: campID.String(),
			AgentId:    agentID.String(),
			DetachAll:  true,
		})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("guest DetachAgentMemory code = %v, want PermissionDenied", connect.CodeOf(err))
		}
		if _, err := sessClient.ForgetSessionMemory(context.Background(), memorySignedIn(&managementv1.ForgetSessionMemoryRequest{
			CampaignId: campID.String(),
			SessionId:  sessID.String(),
		})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("guest ForgetSessionMemory code = %v, want PermissionDenied", connect.CodeOf(err))
		}

		if memStore.listCalls != 0 || memStore.detachAllCalls != 0 || sessStore.forgetCalls != 0 {
			t.Fatalf("guest requests reached store: list=%d detach=%d forget=%d",
				memStore.listCalls, memStore.detachAllCalls, sessStore.forgetCalls)
		}
		events := sink.all()
		if len(events) != 2 {
			t.Fatalf("guest denied mutations emitted %d audit events, want 2: %+v", len(events), events)
		}
		for i, ev := range events {
			if ev.Outcome != "denied_guest" || !ev.Guest {
				t.Errorf("denied event[%d] = %+v, want outcome=denied_guest guest=true", i, ev)
			}
		}
	})
}

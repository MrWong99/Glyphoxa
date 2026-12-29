package rpc_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/recap"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// fakeSessionManager mimics the SessionManager's single-active lifecycle so the
// handler's error mapping + snapshot wiring can be unit-tested without Discord.
type fakeSessionManager struct {
	mu               sync.Mutex
	active           bool
	current          storage.VoiceSession
	startErr         error
	stopErr          error
	muteErr          error // injected mute failure (e.g. session.ErrSplitMode, #491)
	startCalls       int
	muted            map[string]struct{}
	rosterIDs        []string     // ids SetAllMute mutes (the campaign roster the real Manager lists)
	campaignAgentIDs []string     // ids SetAgentMute accepts; others → ErrAgentNotInCampaign (Manager validates now)
	spend            spend.Status // the live meter snapshot GetSession surfaces (#130)
	startTenant      uuid.UUID    // the tenant id StartSession threaded into Start (#473 coherence)
	startCampaign    uuid.UUID    // the campaign id StartSession resolved and passed to Start (#473 coherence)
	startVoiceChan   string       // the explicit voice_channel_id StartSession passed to Start ("" = guild default)
	// tenantID keys the fake's live session by Tenant (#488 review item 8): when set,
	// Active/Stop/mute/spend match ONLY the passed tenant, so a test proves the handler
	// forwards the auth-ctx tenant (a wrong/Nil tenant then misses). uuid.Nil = match
	// any (back-compat for the tenant-agnostic tests that inject a random tenant).
	tenantID uuid.UUID

	// The Stand-in control (ADR-0066): standInErr is the injected refusal,
	// standIns the active set SetStandIn maintains, standInCalls what reached it.
	standInErr   error
	standIns     map[string]struct{}
	standInCalls []standInCall

	// The Campaign Scope guard's seam (#692): hasBound/bound pin the Campaign
	// of a non-terminal session the guard compares against (a pending or
	// claimed start Active does not report). Unset derives it from
	// active/current; boundCalls and stopCalls count what reached the fake.
	bound      uuid.UUID
	hasBound   bool
	boundCalls int
	stopCalls  int
}

func (f *fakeSessionManager) BoundCampaign(_ context.Context, tenantID uuid.UUID) (uuid.UUID, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.boundCalls++
	if !f.matchesTenant(tenantID) {
		return uuid.Nil, false, nil
	}
	if f.hasBound {
		return f.bound, true, nil
	}
	return f.current.CampaignID, f.active, nil
}

// standInCall is one recorded SetStandIn invocation.
type standInCall struct {
	tenantID    uuid.UUID
	characterID string
	active      bool
}

func (f *fakeSessionManager) SetStandIn(_ context.Context, tenantID uuid.UUID, characterID string, active bool) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.standInCalls = append(f.standInCalls, standInCall{tenantID, characterID, active})
	if f.standInErr != nil {
		return nil, f.standInErr
	}
	if !f.active || !f.matchesTenant(tenantID) {
		return nil, session.ErrNoActiveSession
	}
	if f.standIns == nil {
		f.standIns = map[string]struct{}{}
	}
	if active {
		f.standIns[characterID] = struct{}{}
	} else {
		delete(f.standIns, characterID)
	}
	return slices.Sorted(maps.Keys(f.standIns)), nil
}

// matchesTenant reports whether the fake's session answers for tenantID (#488 item
// 8). Unset (uuid.Nil) matches any; otherwise the passed tenant must equal it.
func (f *fakeSessionManager) matchesTenant(tenantID uuid.UUID) bool {
	return f.tenantID == uuid.Nil || tenantID == f.tenantID
}

func (f *fakeSessionManager) Start(_ context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string) (storage.VoiceSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startCalls++
	f.startTenant = tenantID
	f.startCampaign = campaignID
	f.startVoiceChan = voiceChannelID
	if f.startErr != nil {
		return storage.VoiceSession{}, f.startErr
	}
	if f.active {
		return storage.VoiceSession{}, session.ErrSessionActive
	}
	f.current = storage.VoiceSession{
		ID:         uuid.New(),
		CampaignID: campaignID,
		Status:     storage.VoiceSessionRunning,
		StartedAt:  time.Date(2026, 6, 27, 18, 0, 0, 0, time.UTC),
	}
	f.active = true
	return f.current, nil
}

func (f *fakeSessionManager) Stop(_ context.Context, tenantID uuid.UUID) (storage.VoiceSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopCalls++
	if f.stopErr != nil {
		return storage.VoiceSession{}, f.stopErr
	}
	if (!f.active && !f.hasBound) || !f.matchesTenant(tenantID) {
		return storage.VoiceSession{}, session.ErrNoActiveSession
	}
	end := time.Date(2026, 6, 27, 19, 0, 0, 0, time.UTC)
	f.current.EndedAt = &end
	f.current.Status = storage.VoiceSessionEnded
	f.active = false
	return f.current, nil
}

func (f *fakeSessionManager) Active(_ context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.matchesTenant(tenantID) {
		return storage.VoiceSession{}, false, nil
	}
	return f.current, f.active, nil
}

// IsCampaignLive satisfies the CampaignService archive/delete guard seam (#488
// review item 2): the fake reports its single session's campaign live.
func (f *fakeSessionManager) IsCampaignLive(campaignID uuid.UUID) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active && f.current.CampaignID == campaignID
}

func (f *fakeSessionManager) SetAgentMute(_ context.Context, tenantID uuid.UUID, agentID string, muted bool) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.muteErr != nil {
		return nil, f.muteErr
	}
	if !f.active || !f.matchesTenant(tenantID) {
		return nil, session.ErrNoActiveSession
	}
	if !f.inRoster(agentID) {
		return nil, session.ErrAgentNotInCampaign
	}
	if f.muted == nil {
		f.muted = map[string]struct{}{}
	}
	if muted {
		f.muted[agentID] = struct{}{}
	} else {
		delete(f.muted, agentID)
	}
	return f.mutedIDsLocked(), nil
}

func (f *fakeSessionManager) inRoster(agentID string) bool {
	return slices.Contains(f.campaignAgentIDs, agentID)
}

func (f *fakeSessionManager) SetAllMute(_ context.Context, tenantID uuid.UUID, muted bool) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.muteErr != nil {
		return nil, f.muteErr
	}
	if !f.active || !f.matchesTenant(tenantID) {
		return nil, session.ErrNoActiveSession
	}
	if muted {
		f.muted = map[string]struct{}{}
		for _, id := range f.rosterIDs {
			f.muted[id] = struct{}{}
		}
	} else {
		f.muted = map[string]struct{}{}
	}
	return f.mutedIDsLocked(), nil
}

func (f *fakeSessionManager) MutedAgentIDs(tenantID uuid.UUID) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.active || !f.matchesTenant(tenantID) {
		return nil
	}
	return f.mutedIDsLocked()
}

func (f *fakeSessionManager) Spend(tenantID uuid.UUID) spend.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.matchesTenant(tenantID) {
		return spend.Status{}
	}
	return f.spend
}

func (f *fakeSessionManager) mutedIDsLocked() []string {
	return slices.Sorted(maps.Keys(f.muted))
}

// fakeSessionStore serves the durable per-operator selection, the implicit active
// campaign, the latest ended session, and the campaign-scoped transcript search
// (#120), recording the campaign + query the handler resolved so the scope
// precedence can be asserted.
type fakeSessionStore struct {
	forUser        storage.Campaign // the operator's /glyphoxa use selection (#108)
	forUserErr     error            // set to storage.ErrNotFound to force the fallback
	campaign       storage.Campaign
	campaignErr    error
	latest         storage.VoiceSession
	latestErr      error
	latestCampaign uuid.UUID // the campaign id the idle GetSession resolved (#220)

	searchLines    []storage.TranscriptLine
	searchErr      error
	searchCampaign uuid.UUID // the campaign id the handler passed to search
	searchQuery    string
	searchCalls    int

	listSessions    []storage.VoiceSession
	listErr         error
	listCampaign    uuid.UUID // the campaign id the handler passed to ListVoiceSessions (#270)
	listLimit       int       // the limit the handler passed (the fixed server policy)
	listSessionCall int

	voiceSessions map[uuid.UUID]storage.VoiceSession // GenerateRecap ownership lookups (#274)
	getVoiceErr   error                              // forced non-NotFound error for GetVoiceSession
	getVoiceCalls int                                // GetVoiceSession call count (spend-cap guard test)

	// resolveTenant records the last tenant id threaded into a scoped resolver read
	// (#473) — the StartSession coherence test asserts the campaign is resolved under
	// the SAME tenant the session is started with.
	resolveTenant uuid.UUID

	// standInIDs is the live session's Stand-in read model (ADR-0066), keyed by
	// Voice Session id; standInIDsErr forces the read to fail.
	standInIDs    map[uuid.UUID][]uuid.UUID
	standInIDsErr error

	// byID backs an id-honoring GetCampaignInTenant (#692); nil keeps the
	// pass-through of campaign.
	byID map[uuid.UUID]storage.Campaign

	// NPC session memory forget & status counts (#902).
	forgetCalls     int
	forgetCampaign  uuid.UUID
	forgetSessionID uuid.UUID
	forgetCount     int64
	forgetErr       error

	memoryCounts      map[uuid.UUID]storage.SessionMemoryStatus
	memoryCountsErr   error
	memoryCountsCalls int
	memoryCountsCamp  uuid.UUID
	memoryCountsIDs   []uuid.UUID
}

func (f *fakeSessionStore) SessionStandInIDs(_ context.Context, sessionID uuid.UUID) ([]uuid.UUID, error) {
	return f.standInIDs[sessionID], f.standInIDsErr
}

func (f *fakeSessionStore) GetActiveCampaignForUserInTenant(_ context.Context, tenantID uuid.UUID, _ string) (storage.Campaign, error) {
	f.resolveTenant = tenantID
	if f.forUserErr != nil {
		return storage.Campaign{}, f.forUserErr
	}
	if f.forUser.ID == uuid.Nil {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return f.forUser, nil
}

func (f *fakeSessionStore) GetActiveCampaignInTenant(_ context.Context, tenantID uuid.UUID) (storage.Campaign, error) {
	f.resolveTenant = tenantID
	if f.campaignErr != nil {
		return storage.Campaign{}, f.campaignErr
	}
	return f.campaign, nil
}

// GetCampaignInTenant is the live-first resolution's per-id load (#222), tenant-
// scoped (#473). The SessionServer idle/Start paths never reach it with a live
// session (GetSession returns the live Snapshot directly; Start is guarded
// single-active), so a simple pass-through of the implicit campaign satisfies the
// interface.
//
// byID, when set, makes the read honor the id (an explicit Campaign Scope,
// #692): an id absent from it reads back as ErrNotFound.
func (f *fakeSessionStore) GetCampaignInTenant(_ context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	f.resolveTenant = tenantID
	if f.byID != nil {
		c, ok := f.byID[id]
		if !ok {
			return storage.Campaign{}, storage.ErrNotFound
		}
		return c, nil
	}
	if f.campaignErr != nil {
		return storage.Campaign{}, f.campaignErr
	}
	return f.campaign, nil
}

func (f *fakeSessionStore) GetLatestVoiceSession(_ context.Context, campaignID uuid.UUID) (storage.VoiceSession, error) {
	f.latestCampaign = campaignID
	if f.latestErr != nil {
		return storage.VoiceSession{}, f.latestErr
	}
	return f.latest, nil
}

func (f *fakeSessionStore) SearchTranscriptLines(_ context.Context, campaignID uuid.UUID, query string, _ int) ([]storage.TranscriptLine, error) {
	f.searchCalls++
	f.searchCampaign = campaignID
	f.searchQuery = query
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	return f.searchLines, nil
}

func (f *fakeSessionStore) ListVoiceSessionsPage(_ context.Context, campaignID uuid.UUID, p storage.VoiceSessionPage) ([]storage.VoiceSession, error) {
	f.listSessionCall++
	f.listCampaign = campaignID
	f.listLimit = p.Limit
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []storage.VoiceSession
	for _, s := range f.listSessions {
		if !p.BeforeStartedAt.IsZero() {
			st := s.StartedAt.UTC()
			bt := p.BeforeStartedAt.UTC()
			if st.After(bt) || (st.Equal(bt) && s.ID.String() >= p.BeforeID.String()) {
				continue
			}
		}
		out = append(out, s)
		if p.Limit > 0 && len(out) >= p.Limit {
			break
		}
	}
	return out, nil
}

func (f *fakeSessionStore) GetVoiceSession(_ context.Context, id uuid.UUID) (storage.VoiceSession, error) {
	f.getVoiceCalls++
	if f.getVoiceErr != nil {
		return storage.VoiceSession{}, f.getVoiceErr
	}
	vs, ok := f.voiceSessions[id]
	if !ok {
		return storage.VoiceSession{}, storage.ErrNotFound
	}
	return vs, nil
}

func (f *fakeSessionStore) ForgetSessionMemory(_ context.Context, campaignID, voiceSessionID uuid.UUID) (int64, error) {
	f.forgetCalls++
	f.forgetCampaign = campaignID
	f.forgetSessionID = voiceSessionID
	if f.forgetErr != nil {
		return 0, f.forgetErr
	}
	return f.forgetCount, nil
}

func (f *fakeSessionStore) SessionMemoryCounts(_ context.Context, campaignID uuid.UUID, sessionIDs []uuid.UUID) (map[uuid.UUID]storage.SessionMemoryStatus, error) {
	f.memoryCountsCalls++
	f.memoryCountsCamp = campaignID
	f.memoryCountsIDs = append([]uuid.UUID(nil), sessionIDs...)
	if f.memoryCountsErr != nil {
		return nil, f.memoryCountsErr
	}
	out := make(map[uuid.UUID]storage.SessionMemoryStatus, len(sessionIDs))
	for _, id := range sessionIDs {
		if st, ok := f.memoryCounts[id]; ok {
			out[id] = st
		}
	}
	return out, nil
}

// fakeRecapEngine records the ids it is asked to recap and returns a canned
// result or error, so the GenerateRecap handler's wiring + error mapping are
// tested without an LLM.
type fakeRecapEngine struct {
	gotIDs []uuid.UUID
	calls  int
	result recap.Result
	err    error
}

func (f *fakeRecapEngine) Recap(_ context.Context, ids []uuid.UUID) (recap.Result, error) {
	f.calls++
	f.gotIDs = ids
	if f.err != nil {
		return recap.Result{}, f.err
	}
	return f.result, nil
}

// newRecapClient mounts a SessionServer with an injected recap engine + an
// authenticated operator, for the GenerateRecap tests.
func newRecapClient(t *testing.T, mgr rpc.SessionManager, store rpc.SessionStore, recapper rpc.RecapEngine) managementv1connect.SessionServiceClient {
	t.Helper()
	tenantID := uuid.New()
	inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx = auth.WithTenant(ctx, tenantID)
			return next(ctx, req)
		}
	})
	mux := http.NewServeMux()
	mux.Handle(rpc.NewSessionServer(mgr, store, recapper, nil).Handler(connect.WithInterceptors(inject)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
}

func newSessionClient(t *testing.T, mgr rpc.SessionManager, store rpc.SessionStore) managementv1connect.SessionServiceClient {
	return newSessionClientAs(t, mgr, store, storage.User{})
}

// newSessionClientAs is newSessionClient plus an injected authenticated operator,
// so StartSession's durable-selection lookup (#108) sees a Discord identity. A
// zero user injects only the tenant (the legacy no-user path).
func newSessionClientAs(t *testing.T, mgr rpc.SessionManager, store rpc.SessionStore, user storage.User) managementv1connect.SessionServiceClient {
	t.Helper()
	tenantID := uuid.New()
	inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx = auth.WithTenant(ctx, tenantID)
			if user.DiscordUserID != "" {
				ctx = auth.WithUser(ctx, user)
			}
			return next(ctx, req)
		}
	})
	mux := http.NewServeMux()
	mux.Handle(rpc.NewSessionServer(mgr, store, nil, nil).Handler(connect.WithInterceptors(inject)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
}

// newSessionClientWithTenant injects a SPECIFIED tenant, so a test can assert the
// handler forwards THAT tenant into the Manager calls (#488 review item 8).
func newSessionClientWithTenant(t *testing.T, mgr rpc.SessionManager, store rpc.SessionStore, tenantID uuid.UUID) managementv1connect.SessionServiceClient {
	t.Helper()
	inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			return next(auth.WithTenant(ctx, tenantID), req)
		}
	})
	mux := http.NewServeMux()
	mux.Handle(rpc.NewSessionServer(mgr, store, nil, nil).Handler(connect.WithInterceptors(inject)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
}

// TestGetSessionForwardsCtxTenant is #488 review item 8: GetSession must pass the
// auth-ctx tenant into Manager.Active — the fake is keyed by Tenant, so a session
// owned by tenant T is visible ONLY when the injected tenant is T, and a session
// owned by a DIFFERENT tenant reads idle. This proves the handler threads the ctx
// tenant rather than discarding it.
func TestGetSessionForwardsCtxTenant(t *testing.T) {
	t.Parallel()
	tenantT := uuid.New()
	campaign := uuid.New()

	// Fake session owned by tenant T, live.
	mgr := &fakeSessionManager{active: true, tenantID: tenantT, current: storage.VoiceSession{ID: uuid.New(), CampaignID: campaign, Status: storage.VoiceSessionRunning}}

	// Injected tenant == T: the handler forwards T, the fake matches, session is live.
	okClient := newSessionClientWithTenant(t, mgr, activeStore(), tenantT)
	resp, err := okClient.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil {
		t.Fatalf("GetSession(T): %v", err)
	}
	if !resp.Msg.GetActive() {
		t.Fatal("GetSession with the owning tenant reported idle — handler did not forward the ctx tenant")
	}

	// Injected tenant != T: the handler forwards the WRONG tenant, the fake misses,
	// GetSession reads idle. (activeStore has no latest session, so idle → inactive.)
	otherClient := newSessionClientWithTenant(t, mgr, activeStore(), uuid.New())
	resp2, err := otherClient.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil {
		t.Fatalf("GetSession(other): %v", err)
	}
	if resp2.Msg.GetActive() {
		t.Fatal("GetSession with a foreign tenant reported the session live — tenant not enforced end-to-end")
	}
}

func activeStore() *fakeSessionStore {
	return &fakeSessionStore{
		campaign:  storage.Campaign{ID: uuid.New(), TenantID: uuid.New(), Name: "Sunless Citadel"},
		latestErr: storage.ErrNotFound,
	}
}

// TestSessionStartStopReflectsSnapshot is AC4's server half: GetSession reports
// idle, StartSession flips it to active/running, GetSession reflects Live, and
// StopSession returns the ended session with an ended_at.
func TestSessionStartStopReflectsSnapshot(t *testing.T) {
	t.Parallel()
	mgr := &fakeSessionManager{}
	client := newSessionClient(t, mgr, activeStore())
	ctx := context.Background()

	// Idle: no session has ever run.
	get, err := client.GetSession(ctx, connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil {
		t.Fatalf("GetSession idle: %v", err)
	}
	if get.Msg.GetActive() || get.Msg.GetSession() != nil {
		t.Errorf("idle GetSession = active %v session %v, want inactive/nil", get.Msg.GetActive(), get.Msg.GetSession())
	}

	// Start → running + active.
	start, err := client.StartSession(ctx, connect.NewRequest(&managementv1.StartSessionRequest{}))
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if start.Msg.GetSession().GetStatus() != "running" {
		t.Errorf("started status = %q, want running", start.Msg.GetSession().GetStatus())
	}

	// GetSession now reflects Live.
	live, err := client.GetSession(ctx, connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil {
		t.Fatalf("GetSession live: %v", err)
	}
	if !live.Msg.GetActive() || live.Msg.GetSession().GetId() != start.Msg.GetSession().GetId() {
		t.Errorf("live GetSession = %+v, want active session %s", live.Msg, start.Msg.GetSession().GetId())
	}

	// Stop → ended with ended_at.
	stop, err := client.StopSession(ctx, connect.NewRequest(&managementv1.StopSessionRequest{}))
	if err != nil {
		t.Fatalf("StopSession: %v", err)
	}
	if stop.Msg.GetSession().GetStatus() != "ended" || stop.Msg.GetSession().GetEndedAt() == nil {
		t.Errorf("stopped session = %+v, want ended with ended_at", stop.Msg.GetSession())
	}
}

// activeMgr returns a fake manager already in an active session for campaignID,
// whose Campaign roster (SetAgentMute membership check) is agentIDs.
func activeMgr(t *testing.T, campaignID uuid.UUID, agentIDs ...string) *fakeSessionManager {
	t.Helper()
	mgr := &fakeSessionManager{campaignAgentIDs: agentIDs}
	if _, err := mgr.Start(context.Background(), uuid.New(), campaignID, ""); err != nil {
		t.Fatalf("activate fake manager: %v", err)
	}
	return mgr
}

// TestSetAgentMute_Success mutes an Agent of the Active Campaign and returns the
// muted-id set, then unmutes it (#211).
func TestSetAgentMute_Success(t *testing.T) {
	t.Parallel()
	campaign := storage.Campaign{ID: uuid.New()}
	agent := storage.Agent{ID: uuid.New(), CampaignID: campaign.ID, Name: "Bart"}
	mgr := activeMgr(t, campaign.ID, agent.ID.String())
	store := &fakeSessionStore{campaign: campaign, latestErr: storage.ErrNotFound}
	client := newSessionClient(t, mgr, store)

	resp, err := client.SetAgentMute(context.Background(),
		connect.NewRequest(&managementv1.SetAgentMuteRequest{AgentId: agent.ID.String(), Muted: true}))
	if err != nil {
		t.Fatalf("SetAgentMute: %v", err)
	}
	if got := resp.Msg.GetMutedAgentIds(); len(got) != 1 || got[0] != agent.ID.String() {
		t.Fatalf("muted ids = %v, want [%s]", got, agent.ID)
	}

	resp, err = client.SetAgentMute(context.Background(),
		connect.NewRequest(&managementv1.SetAgentMuteRequest{AgentId: agent.ID.String(), Muted: false}))
	if err != nil {
		t.Fatalf("unmute: %v", err)
	}
	if got := resp.Msg.GetMutedAgentIds(); len(got) != 0 {
		t.Fatalf("muted ids after unmute = %v, want empty", got)
	}
}

// TestSetAgentMute_IdleFailedPrecondition maps the no-active-session refusal to
// FailedPrecondition (AC4).
func TestSetAgentMute_IdleFailedPrecondition(t *testing.T) {
	t.Parallel()
	client := newSessionClient(t, &fakeSessionManager{}, activeStore())
	_, err := client.SetAgentMute(context.Background(),
		connect.NewRequest(&managementv1.SetAgentMuteRequest{AgentId: uuid.NewString(), Muted: true}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("idle SetAgentMute code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
}

// TestSetAgentMute_UnknownAgentNotFound maps an agent_id that is not an Agent of
// the Active Campaign — or an unparsable id — to CodeNotFound.
func TestSetAgentMute_UnknownAgentNotFound(t *testing.T) {
	t.Parallel()
	campaign := storage.Campaign{ID: uuid.New()}
	inRoster := storage.Agent{ID: uuid.New(), CampaignID: campaign.ID}
	mgr := activeMgr(t, campaign.ID, inRoster.ID.String())
	store := &fakeSessionStore{campaign: campaign, latestErr: storage.ErrNotFound}
	client := newSessionClient(t, mgr, store)

	// A valid UUID that is not in the roster.
	_, err := client.SetAgentMute(context.Background(),
		connect.NewRequest(&managementv1.SetAgentMuteRequest{AgentId: uuid.NewString(), Muted: true}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("foreign-agent code = %v, want NotFound", connect.CodeOf(err))
	}
	// A non-UUID agent_id.
	_, err = client.SetAgentMute(context.Background(),
		connect.NewRequest(&managementv1.SetAgentMuteRequest{AgentId: "not-a-uuid", Muted: true}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("non-uuid code = %v, want NotFound", connect.CodeOf(err))
	}
}

// TestSetAllMute_Success mutes then unmutes every Agent of the Active Campaign.
func TestSetAllMute_Success(t *testing.T) {
	t.Parallel()
	campaign := storage.Campaign{ID: uuid.New()}
	mgr := activeMgr(t, campaign.ID)
	mgr.rosterIDs = []string{"aaa", "bbb"}
	client := newSessionClient(t, mgr, &fakeSessionStore{campaign: campaign, latestErr: storage.ErrNotFound})

	resp, err := client.SetAllMute(context.Background(),
		connect.NewRequest(&managementv1.SetAllMuteRequest{Muted: true}))
	if err != nil {
		t.Fatalf("SetAllMute: %v", err)
	}
	if got := resp.Msg.GetMutedAgentIds(); len(got) != 2 {
		t.Fatalf("muted ids after mute-all = %v, want 2", got)
	}

	resp, err = client.SetAllMute(context.Background(),
		connect.NewRequest(&managementv1.SetAllMuteRequest{Muted: false}))
	if err != nil {
		t.Fatalf("SetAllMute unmute: %v", err)
	}
	if got := resp.Msg.GetMutedAgentIds(); len(got) != 0 {
		t.Fatalf("muted ids after unmute-all = %v, want empty", got)
	}
}

// TestSetAllMute_IdleFailedPrecondition maps the no-active-session refusal.
func TestSetAllMute_IdleFailedPrecondition(t *testing.T) {
	t.Parallel()
	client := newSessionClient(t, &fakeSessionManager{}, activeStore())
	_, err := client.SetAllMute(context.Background(),
		connect.NewRequest(&managementv1.SetAllMuteRequest{Muted: true}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("idle SetAllMute code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
}

// TestGetSession_CarriesMutedAgentIds pins AC5's reload truth: GetSession carries
// the muted-Agent id set while active, and none when idle.
func TestGetSession_CarriesMutedAgentIds(t *testing.T) {
	t.Parallel()
	campaign := storage.Campaign{ID: uuid.New()}
	agent := storage.Agent{ID: uuid.New(), CampaignID: campaign.ID}
	mgr := activeMgr(t, campaign.ID, agent.ID.String())
	store := &fakeSessionStore{campaign: campaign, latestErr: storage.ErrNotFound}
	client := newSessionClient(t, mgr, store)

	if _, err := client.SetAgentMute(context.Background(),
		connect.NewRequest(&managementv1.SetAgentMuteRequest{AgentId: agent.ID.String(), Muted: true})); err != nil {
		t.Fatalf("mute: %v", err)
	}
	resp, err := client.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got := resp.Msg.GetMutedAgentIds(); len(got) != 1 || got[0] != agent.ID.String() {
		t.Fatalf("live GetSession muted ids = %v, want [%s]", got, agent.ID)
	}

	// Idle: no muted ids.
	idle := newSessionClient(t, &fakeSessionManager{}, activeStore())
	resp, err = idle.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil {
		t.Fatalf("GetSession idle: %v", err)
	}
	if got := resp.Msg.GetMutedAgentIds(); len(got) != 0 {
		t.Fatalf("idle GetSession muted ids = %v, want empty", got)
	}
}

// TestSessionMute_CSRFGuardsMutationNotRead pins the mutation guard (#211): with
// the CSRF interceptor mounted and no double-submit token, the state-changing
// SetAgentMute/SetAllMute are rejected PermissionDenied, while the
// side-effect-free GetSession (NO_SIDE_EFFECTS) is exempt and reaches the handler.
// It fails if someone later mis-marks a mute RPC NO_SIDE_EFFECTS.
func TestSessionMute_CSRFGuardsMutationNotRead(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.Handle(rpc.NewSessionServer(&fakeSessionManager{}, activeStore(), nil, nil).Handler(
		connect.WithInterceptors(auth.NewCSRFInterceptor()),
	))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
	ctx := context.Background()

	_, agentErr := client.SetAgentMute(ctx, connect.NewRequest(&managementv1.SetAgentMuteRequest{AgentId: uuid.NewString(), Muted: true}))
	if got := connect.CodeOf(agentErr); got != connect.CodePermissionDenied {
		t.Errorf("SetAgentMute code = %v, want PermissionDenied (CSRF-guarded mutation)", got)
	}
	_, allErr := client.SetAllMute(ctx, connect.NewRequest(&managementv1.SetAllMuteRequest{Muted: true}))
	if got := connect.CodeOf(allErr); got != connect.CodePermissionDenied {
		t.Errorf("SetAllMute code = %v, want PermissionDenied (CSRF-guarded mutation)", got)
	}
	// The read is exempt — no token still reaches the handler.
	if _, err := client.GetSession(ctx, connect.NewRequest(&managementv1.GetSessionRequest{})); connect.CodeOf(err) == connect.CodePermissionDenied {
		t.Error("GetSession must be CSRF-exempt (NO_SIDE_EFFECTS read)")
	}
}

// TestListSessions_ScopesToActiveCampaignAndMaps is #270's server half: with no
// live session, ListSessions resolves the operator's Active Campaign server-side
// (never a client id), passes THAT id + the fixed listSessionsLimit to the one
// storage list method, and maps the rows newest-first via toProtoVoiceSession —
// including the running row (line_count 0 until close).
func TestListSessions_ScopesToActiveCampaignAndMaps(t *testing.T) {
	t.Parallel()
	campaignID := uuid.New()
	end := time.Date(2026, 7, 9, 13, 0, 0, 0, time.UTC)
	running := storage.VoiceSession{
		ID: uuid.New(), CampaignID: campaignID, Status: storage.VoiceSessionRunning,
		StartedAt: time.Date(2026, 7, 9, 14, 0, 0, 0, time.UTC),
	}
	ended := storage.VoiceSession{
		ID: uuid.New(), CampaignID: campaignID, Status: storage.VoiceSessionEnded,
		StartedAt: time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC), EndedAt: &end, LineCount: 9,
	}
	store := &fakeSessionStore{
		campaign:     storage.Campaign{ID: campaignID, Name: "Sunless Citadel"},
		latestErr:    storage.ErrNotFound,
		listSessions: []storage.VoiceSession{running, ended}, // newest-first, as storage returns
	}
	client := newSessionClient(t, &fakeSessionManager{}, store)

	resp, err := client.ListSessions(context.Background(), connect.NewRequest(&managementv1.ListSessionsRequest{}))
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if store.listCampaign != campaignID {
		t.Errorf("listed campaign = %s, want the Active Campaign %s (server-resolved, not client)", store.listCampaign, campaignID)
	}
	if store.listLimit != 51 {
		t.Errorf("list limit = %d, want default page_size 50 + 1 lookahead (51)", store.listLimit)
	}
	got := resp.Msg.GetSessions()
	if len(got) != 2 {
		t.Fatalf("got %d sessions, want 2", len(got))
	}
	if got[0].GetId() != running.ID.String() || got[0].GetStatus() != "running" || got[0].GetEndedAt() != nil {
		t.Errorf("sessions[0] = %+v, want the mapped running row with no ended_at", got[0])
	}
	if got[1].GetId() != ended.ID.String() || got[1].GetStatus() != "ended" || got[1].GetLineCount() != 9 {
		t.Errorf("sessions[1] = %+v, want the mapped ended row with 9 lines", got[1])
	}
}

// TestListSessions_PrefersLiveSessionCampaign pins the live-first scope (mirrors
// SearchTranscriptLines): while a Voice Session is live, ListSessions scopes to
// the LIVE session's campaign, not a since-changed durable selection (AC2/AC5).
func TestListSessions_PrefersLiveSessionCampaign(t *testing.T) {
	t.Parallel()
	liveCampaign := uuid.New()
	durable := storage.Campaign{ID: uuid.New(), Name: "Durable A"}
	mgr := &fakeSessionManager{
		active:  true,
		current: storage.VoiceSession{ID: uuid.New(), CampaignID: liveCampaign, Status: storage.VoiceSessionRunning},
	}
	store := &fakeSessionStore{forUser: durable, campaign: durable, latestErr: storage.ErrNotFound}
	client := newSessionClientAs(t, mgr, store, storage.User{DiscordUserID: "999"})

	if _, err := client.ListSessions(context.Background(), connect.NewRequest(&managementv1.ListSessionsRequest{})); err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if store.listCampaign != liveCampaign {
		t.Errorf("listed campaign = %s, want the LIVE session's %s (not the durable %s)", store.listCampaign, liveCampaign, durable.ID)
	}
}

// TestListSessions_NoCampaignReturnsEmpty: with no live session and no Active
// Campaign (never-run state), ListSessions returns an empty list — not an error —
// and never reaches storage.
func TestListSessions_NoCampaignReturnsEmpty(t *testing.T) {
	t.Parallel()
	store := &fakeSessionStore{campaignErr: storage.ErrNotFound}
	client := newSessionClient(t, &fakeSessionManager{}, store)

	resp, err := client.ListSessions(context.Background(), connect.NewRequest(&managementv1.ListSessionsRequest{}))
	if err != nil {
		t.Fatalf("ListSessions with no campaign = %v, want nil (graceful empty)", err)
	}
	if len(resp.Msg.GetSessions()) != 0 {
		t.Errorf("got %d sessions, want 0 when there is no Active Campaign", len(resp.Msg.GetSessions()))
	}
	if store.listSessionCall != 0 {
		t.Errorf("store.ListVoiceSessions called %d times with no campaign, want 0", store.listSessionCall)
	}
}

// TestListSessions_CSRFExemptAsRead: with the CSRF interceptor mounted and no
// token, the state-changing StartSession is PermissionDenied while the
// side-effect-free ListSessions (NO_SIDE_EFFECTS) is exempt and reaches the handler.
func TestListSessions_CSRFExemptAsRead(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.Handle(rpc.NewSessionServer(&fakeSessionManager{}, activeStore(), nil, nil).Handler(
		connect.WithInterceptors(auth.NewCSRFInterceptor()),
	))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
	ctx := context.Background()

	_, startErr := client.StartSession(ctx, connect.NewRequest(&managementv1.StartSessionRequest{}))
	if got := connect.CodeOf(startErr); got != connect.CodePermissionDenied {
		t.Errorf("StartSession code = %v, want PermissionDenied (CSRF-guarded mutation)", got)
	}
	if _, err := client.ListSessions(ctx, connect.NewRequest(&managementv1.ListSessionsRequest{})); connect.CodeOf(err) == connect.CodePermissionDenied {
		t.Error("ListSessions must be CSRF-exempt (NO_SIDE_EFFECTS read)")
	}
}

// TestSessionStartAlreadyActive maps the single-active guard to CodeAlreadyExists.
func TestSessionStartAlreadyActive(t *testing.T) {
	t.Parallel()
	mgr := &fakeSessionManager{startErr: session.ErrSessionActive}
	client := newSessionClient(t, mgr, activeStore())

	_, err := client.StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{}))
	if connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Errorf("already-active code = %v, want AlreadyExists", connect.CodeOf(err))
	}
}

// TestSessionStartSessionLimit maps the process concurrent-session cap
// (session.ErrSessionLimit, #488) to CodeResourceExhausted — the distinct,
// user-visible refusal, mirroring the ErrAllowanceExhausted precedent (#488 test 9).
func TestSessionStartSessionLimit(t *testing.T) {
	t.Parallel()
	mgr := &fakeSessionManager{startErr: session.ErrSessionLimit}
	client := newSessionClient(t, mgr, activeStore())

	_, err := client.StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{}))
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Errorf("session-limit code = %v, want ResourceExhausted", connect.CodeOf(err))
	}
}

// TestSessionStartDiscordUnconfigured maps the precondition to FailedPrecondition.
func TestSessionStartDiscordUnconfigured(t *testing.T) {
	t.Parallel()
	mgr := &fakeSessionManager{startErr: session.ErrDiscordNotConfigured}
	client := newSessionClient(t, mgr, activeStore())

	_, err := client.StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("unconfigured code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
}

// TestSessionStartTokenMissing maps the #87 no-token precondition to
// FailedPrecondition (mirrors the guild/channel-unconfigured mapping).
func TestSessionStartTokenMissing(t *testing.T) {
	t.Parallel()
	mgr := &fakeSessionManager{startErr: session.ErrDiscordTokenMissing}
	client := newSessionClient(t, mgr, activeStore())

	_, err := client.StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("token-missing code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
}

// TestSessionStartTokenUndecryptable maps the #87 undecryptable-token
// precondition to FailedPrecondition (the boot-without-$GLYPHOXA_SECRET misconfig
// must be actionable, not an opaque Internal).
func TestSessionStartTokenUndecryptable(t *testing.T) {
	t.Parallel()
	mgr := &fakeSessionManager{startErr: session.ErrDiscordTokenUndecryptable}
	client := newSessionClient(t, mgr, activeStore())

	_, err := client.StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("token-undecryptable code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
}

// TestSessionStartManagerClosed is #157: a Start refused by the manager's
// terminal closed state (process shutting down) surfaces CodeUnavailable, not an
// opaque Internal — the client should retry against the restarted process.
func TestSessionStartManagerClosed(t *testing.T) {
	t.Parallel()
	mgr := &fakeSessionManager{startErr: session.ErrManagerClosed}
	client := newSessionClient(t, mgr, activeStore())

	_, err := client.StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{}))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("manager-closed code = %v, want Unavailable", connect.CodeOf(err))
	}
}

// TestSessionStartNoCampaign fails with FailedPrecondition when there is no
// active campaign to run a session for.
func TestSessionStartNoCampaign(t *testing.T) {
	t.Parallel()
	mgr := &fakeSessionManager{}
	store := &fakeSessionStore{campaignErr: storage.ErrNotFound}
	client := newSessionClient(t, mgr, store)

	_, err := client.StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("no-campaign code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
	if mgr.startCalls != 0 {
		t.Errorf("manager.Start called %d times, want 0 when no campaign", mgr.startCalls)
	}
}

// TestSessionStopNoActive maps ErrNoActiveSession to FailedPrecondition.
func TestSessionStopNoActive(t *testing.T) {
	t.Parallel()
	mgr := &fakeSessionManager{stopErr: session.ErrNoActiveSession}
	client := newSessionClient(t, mgr, activeStore())

	_, err := client.StopSession(context.Background(), connect.NewRequest(&managementv1.StopSessionRequest{}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("stop-no-active code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
}

// TestSessionStartStopRefusalsCarryReason pins the machine-readable reason every
// classified Start/Stop refusal carries next to its (unchanged) code (#695).
// The Session screen translates on the reason, since the message is English
// only — and the two ResourceExhausted refusals (session cap, plan allowance)
// are told apart by nothing else.
func TestSessionStartStopRefusalsCarryReason(t *testing.T) {
	t.Parallel()
	wrapped := func(err error) error { return fmt.Errorf("session: %w", err) }
	cases := []struct {
		name       string
		mgr        *fakeSessionManager
		wantCode   connect.Code
		wantReason string
	}{
		{"session active", &fakeSessionManager{startErr: session.ErrSessionActive}, connect.CodeAlreadyExists, "session_active"},
		// The Tenant's one voice presence is taken by a Planning Call (ADR-0074):
		// the same code, its own reason, so the screen can say what to end first.
		{"planning call active", &fakeSessionManager{startErr: session.ErrPlanningCallActive}, connect.CodeAlreadyExists, "planning_call_active"},
		{"discord not configured", &fakeSessionManager{startErr: session.ErrDiscordNotConfigured}, connect.CodeFailedPrecondition, "discord_not_configured"},
		{"bot token missing", &fakeSessionManager{startErr: session.ErrDiscordTokenMissing}, connect.CodeFailedPrecondition, "bot_token_missing"},
		{"bot token undecryptable", &fakeSessionManager{startErr: wrapped(session.ErrDiscordTokenUndecryptable)}, connect.CodeFailedPrecondition, "bot_token_undecryptable"},
		{"voice unavailable", &fakeSessionManager{startErr: session.ErrVoiceUnavailable}, connect.CodeFailedPrecondition, "voice_unavailable"},
		{"split mode", &fakeSessionManager{startErr: session.ErrSplitMode}, connect.CodeFailedPrecondition, "voice_unavailable"},
		{"allowance exhausted", &fakeSessionManager{startErr: wrapped(session.ErrAllowanceExhausted)}, connect.CodeResourceExhausted, "allowance_exhausted"},
		// The Platform Spend Ceiling (#685) keeps its own reason, in -mode all
		// and as decoded from a split-mode worker's claim-plane record.
		{"platform budget (all mode)", &fakeSessionManager{startErr: wrapped(session.ErrPlatformBudgetExhausted)}, connect.CodeResourceExhausted, "platform_budget_exhausted"},
		{"platform budget (split mode)", &fakeSessionManager{startErr: wrapped(decodedStartFailure(session.ErrPlatformBudgetExhausted))}, connect.CodeResourceExhausted, "platform_budget_exhausted"},
		{"session limit", &fakeSessionManager{startErr: session.ErrSessionLimit}, connect.CodeResourceExhausted, "session_limit"},
		{"shutting down", &fakeSessionManager{startErr: session.ErrManagerClosed}, connect.CodeUnavailable, "shutting_down"},
		{"worker pending", &fakeSessionManager{startErr: session.ErrIntentPending}, connect.CodeUnavailable, "worker_pending"},
		{"start cancelled", &fakeSessionManager{startErr: session.ErrIntentCancelled}, connect.CodeAborted, "start_cancelled"},
		{"no active session", &fakeSessionManager{stopErr: session.ErrNoActiveSession}, connect.CodeFailedPrecondition, "no_active_session"},
		{"stop pending", &fakeSessionManager{stopErr: session.ErrStopPending}, connect.CodeUnavailable, "stop_pending"},
		// An unclassified failure stays an opaque Internal with no reason.
		{"unclassified start", &fakeSessionManager{startErr: errors.New("boom")}, connect.CodeInternal, ""},
		{"unclassified stop", &fakeSessionManager{stopErr: errors.New("boom")}, connect.CodeInternal, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := newSessionClient(t, tc.mgr, activeStore())
			var err error
			if tc.mgr.stopErr != nil {
				_, err = client.StopSession(context.Background(), connect.NewRequest(&managementv1.StopSessionRequest{}))
			} else {
				_, err = client.StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{}))
			}
			if got := connect.CodeOf(err); got != tc.wantCode {
				t.Fatalf("code = %v (%v), want %v", got, err, tc.wantCode)
			}
			var ce *connect.Error
			if !errors.As(err, &ce) {
				t.Fatalf("not a connect error: %v", err)
			}
			if got := ce.Meta().Get("Glyphoxa-Error-Reason"); got != tc.wantReason {
				t.Errorf("error reason metadata = %q, want %q (the web matches on it)", got, tc.wantReason)
			}
			if ce.Message() == "" {
				t.Error("message is empty, want the English sentence kept for clients that do not read the reason")
			}
		})
	}
}

// decodedStartFailure is err as a split-mode requester sees it: encoded into
// the claim plane by the worker, decoded back by IntentControl.
func decodedStartFailure(err error) error {
	got, ok := session.DecodeStartFailure(session.EncodeStartFailure(err))
	if !ok {
		panic("start failure did not round-trip: " + err.Error())
	}
	return got
}

// TestSessionStartAllowanceExhausted is ADR-0055 gate (b) on Start: the same
// refusal, reason and sentence every other paid surface returns (#658).
func TestSessionStartAllowanceExhausted(t *testing.T) {
	t.Parallel()
	client := newSessionClient(t, &fakeSessionManager{startErr: session.ErrAllowanceExhausted}, activeStore())
	_, err := client.StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{}))
	requireAllowanceRefusal(t, err)
}

// TestSessionGetIdleReturnsLastSession returns the most recent ended session when
// idle (the screen's last-session summary), with active=false.
func TestSessionGetIdleReturnsLastSession(t *testing.T) {
	t.Parallel()
	end := time.Date(2026, 6, 27, 17, 0, 0, 0, time.UTC)
	store := &fakeSessionStore{
		campaign: storage.Campaign{ID: uuid.New(), Name: "Sunless Citadel"},
		latest: storage.VoiceSession{
			ID: uuid.New(), Status: storage.VoiceSessionEnded, EndedAt: &end, LineCount: 12,
		},
	}
	client := newSessionClient(t, &fakeSessionManager{}, store)

	resp, err := client.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if resp.Msg.GetActive() {
		t.Error("active = true, want false when idle")
	}
	got := resp.Msg.GetSession()
	if got == nil || got.GetStatus() != "ended" || got.GetLineCount() != 12 {
		t.Errorf("idle session = %+v, want ended with 12 lines", got)
	}
}

// TestSessionGetIdleReturnsFailedSessionReason is #123 (AC1/AC3 reload truth): a
// session that ended in a fatal gateway rejection is surfaced idle as status
// "failed" with its readable end_reason, so a page reload after a fatal start shows
// why. Proves toProtoVoiceSession maps EndReason and GetSession's idle path carries it.
func TestSessionGetIdleReturnsFailedSessionReason(t *testing.T) {
	t.Parallel()
	end := time.Date(2026, 7, 7, 12, 0, 0, 0, time.UTC)
	reason := "invalid_bot_token: wirenpc: open gateway: websocket: close 4004: Authentication failed"
	store := &fakeSessionStore{
		campaign: storage.Campaign{ID: uuid.New(), Name: "Sunless Citadel"},
		latest: storage.VoiceSession{
			ID: uuid.New(), Status: storage.VoiceSessionFailed, EndedAt: &end, EndReason: &reason,
		},
	}
	client := newSessionClient(t, &fakeSessionManager{}, store)

	resp, err := client.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if resp.Msg.GetActive() {
		t.Error("active = true, want false when idle")
	}
	got := resp.Msg.GetSession()
	if got == nil || got.GetStatus() != "failed" {
		t.Fatalf("idle session = %+v, want failed", got)
	}
	if got.GetEndReason() != reason {
		t.Errorf("end_reason = %q, want %q", got.GetEndReason(), reason)
	}
}

// TestSessionStartHonorsDurableSelection is #108 web parity: with the operator's
// /glyphoxa use selection set (campaign A) AND a newer implicit default (campaign
// B), the web StartSession binds A — so the Session screen and the slash command
// agree on the campaign.
func TestSessionStartHonorsDurableSelection(t *testing.T) {
	t.Parallel()
	selected := storage.Campaign{ID: uuid.New(), TenantID: uuid.New(), Name: "Selected"}
	newer := storage.Campaign{ID: uuid.New(), TenantID: uuid.New(), Name: "Newer"}
	store := &fakeSessionStore{forUser: selected, campaign: newer, latestErr: storage.ErrNotFound}
	client := newSessionClientAs(t, &fakeSessionManager{}, store, storage.User{DiscordUserID: "999"})

	start, err := client.StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{}))
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if start.Msg.GetSession().GetCampaignId() != selected.ID.String() {
		t.Errorf("bound campaign = %s, want the durable selection %s", start.Msg.GetSession().GetCampaignId(), selected.ID)
	}
}

// TestSessionStartFallsBackWithoutSelection pins the existing web behavior: an
// operator with no /glyphoxa use selection falls back to the most-recently-created
// campaign (GetActiveCampaign).
func TestSessionStartFallsBackWithoutSelection(t *testing.T) {
	t.Parallel()
	newer := storage.Campaign{ID: uuid.New(), TenantID: uuid.New(), Name: "Newer"}
	store := &fakeSessionStore{forUserErr: storage.ErrNotFound, campaign: newer, latestErr: storage.ErrNotFound}
	client := newSessionClientAs(t, &fakeSessionManager{}, store, storage.User{DiscordUserID: "999"})

	start, err := client.StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{}))
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if start.Msg.GetSession().GetCampaignId() != newer.ID.String() {
		t.Errorf("bound campaign = %s, want the fallback %s", start.Msg.GetSession().GetCampaignId(), newer.ID)
	}
}

// TestSessionGetIdleHonorsDurableSelection is #220: with the operator's /glyphoxa
// use selection set (campaign A) AND a newer implicit default (campaign B) and no
// live session, the idle GetSession last-session summary resolves campaign A — the
// SAME profile-first startCampaign StartSession binds — so the Session screen never
// describes campaign B while Start would run A. Repro: /use A, newer B exists, no
// session running → idle summary must scope to A (GetLatestVoiceSession(A)).
func TestSessionGetIdleHonorsDurableSelection(t *testing.T) {
	t.Parallel()
	selected := storage.Campaign{ID: uuid.New(), TenantID: uuid.New(), Name: "Selected A"}
	newer := storage.Campaign{ID: uuid.New(), TenantID: uuid.New(), Name: "Newer B"}
	store := &fakeSessionStore{forUser: selected, campaign: newer, latestErr: storage.ErrNotFound}
	client := newSessionClientAs(t, &fakeSessionManager{}, store, storage.User{DiscordUserID: "999"})

	if _, err := client.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{})); err != nil {
		t.Fatalf("GetSession idle: %v", err)
	}
	if store.latestCampaign != selected.ID {
		t.Errorf("idle summary scoped to %s, want the durable selection %s (not the newer default %s)",
			store.latestCampaign, selected.ID, newer.ID)
	}
}

// TestSessionGetIdleFallsBackWithoutSelection pins the fallback half of #220: an
// operator with no /glyphoxa use selection falls back to the most-recently-created
// campaign (GetActiveCampaign) for the idle summary — mirroring StartSession, so the
// deleted-campaign SET NULL path (selection → ErrNotFound) still surfaces a summary.
func TestSessionGetIdleFallsBackWithoutSelection(t *testing.T) {
	t.Parallel()
	newer := storage.Campaign{ID: uuid.New(), TenantID: uuid.New(), Name: "Newer B"}
	store := &fakeSessionStore{forUserErr: storage.ErrNotFound, campaign: newer, latestErr: storage.ErrNotFound}
	client := newSessionClientAs(t, &fakeSessionManager{}, store, storage.User{DiscordUserID: "999"})

	if _, err := client.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{})); err != nil {
		t.Fatalf("GetSession idle: %v", err)
	}
	if store.latestCampaign != newer.ID {
		t.Errorf("idle summary scoped to %s, want the fallback %s", store.latestCampaign, newer.ID)
	}
}

// TestSearchTranscriptIdleScopesToActiveCampaign is #120 AC1 + AC5 (server, idle):
// with no live session, the search resolves the operator's Active Campaign via
// GetActiveCampaign, passes THAT campaign id to the one storage search method, and
// maps the ranked rows to the wire hits (speaker/tag/kind/ts/text + session/line
// id for deep-linking).
func TestSearchTranscriptIdleScopesToActiveCampaign(t *testing.T) {
	t.Parallel()
	campaignID := uuid.New()
	sessionID := uuid.New()
	store := &fakeSessionStore{
		campaign: storage.Campaign{ID: campaignID, Name: "Sunless Citadel"},
		searchLines: []storage.TranscriptLine{
			{VoiceSessionID: sessionID, CampaignID: campaignID, LineID: "a:t1", Seq: 2, Who: "Bart", Tag: "NPC", Kind: "npc", TS: time.Date(2026, 6, 27, 18, 0, 2, 0, time.UTC), Text: "Well met, traveller."},
		},
	}
	client := newSessionClient(t, &fakeSessionManager{}, store)

	resp, err := client.SearchTranscriptLines(context.Background(),
		connect.NewRequest(&managementv1.SearchTranscriptLinesRequest{Query: "dragon"}))
	if err != nil {
		t.Fatalf("SearchTranscriptLines: %v", err)
	}
	if store.searchCampaign != campaignID {
		t.Errorf("searched campaign = %s, want the Active Campaign %s (AC5 scope)", store.searchCampaign, campaignID)
	}
	if store.searchQuery != "dragon" {
		t.Errorf("searched query = %q, want %q (raw query passed through to the shared path)", store.searchQuery, "dragon")
	}
	lines := resp.Msg.GetLines()
	if len(lines) != 1 {
		t.Fatalf("got %d hits, want 1", len(lines))
	}
	m := lines[0]
	if m.GetSessionId() != sessionID.String() || m.GetLineId() != "a:t1" || m.GetWho() != "Bart" ||
		m.GetTag() != "NPC" || m.GetKind() != "npc" || m.GetText() != "Well met, traveller." {
		t.Errorf("hit = %+v, want the mapped Bart NPC line with its session + line id", m)
	}
}

// TestSearchTranscriptPrefersLiveSessionCampaign is #120's live-session precedence
// (restored after the #108 alignment dropped it): while a Voice Session is live the
// web search scopes to the LIVE session's campaign — exactly like GetSession, which
// renders that session's transcript — so it never diverges from what is on screen,
// even if the durable /glyphoxa use selection was changed mid-session (AC5). Repro:
// /use B → start (live B) → /use A must still search B, not A.
func TestSearchTranscriptPrefersLiveSessionCampaign(t *testing.T) {
	t.Parallel()
	liveCampaign := uuid.New()
	durable := storage.Campaign{ID: uuid.New(), Name: "Durable A"} // a since-changed /glyphoxa use selection
	legacy := storage.Campaign{ID: uuid.New(), Name: "Most recent"}
	mgr := &fakeSessionManager{
		active:  true,
		current: storage.VoiceSession{ID: uuid.New(), CampaignID: liveCampaign, Status: storage.VoiceSessionRunning},
	}
	// Both the durable selection and the legacy default differ from the live
	// session; the live session must win over both (Snapshot before startCampaign).
	store := &fakeSessionStore{forUser: durable, campaign: legacy, latestErr: storage.ErrNotFound}
	client := newSessionClientAs(t, mgr, store, storage.User{DiscordUserID: "999"})

	if _, err := client.SearchTranscriptLines(context.Background(),
		connect.NewRequest(&managementv1.SearchTranscriptLinesRequest{Query: "dragon"})); err != nil {
		t.Fatalf("SearchTranscriptLines: %v", err)
	}
	if store.searchCampaign != liveCampaign {
		t.Errorf("searched campaign = %s, want the LIVE session's %s (not the durable %s or legacy %s)",
			store.searchCampaign, liveCampaign, durable.ID, legacy.ID)
	}
}

// TestSearchTranscriptHonorsDurableSelection is #120 aligned to #108: with NO live
// session the web search resolves the campaign with the SAME profile-first
// startCampaign path as StartSession — the logged-in operator's durable /glyphoxa
// use selection outranks the most-recently-created default, so the web search box
// and the Start button always agree on which campaign is searched (AC5).
func TestSearchTranscriptHonorsDurableSelection(t *testing.T) {
	t.Parallel()
	selected := storage.Campaign{ID: uuid.New(), Name: "Selected"}
	newer := storage.Campaign{ID: uuid.New(), Name: "Newer"}
	store := &fakeSessionStore{forUser: selected, campaign: newer, latestErr: storage.ErrNotFound}
	client := newSessionClientAs(t, &fakeSessionManager{}, store, storage.User{DiscordUserID: "999"})

	if _, err := client.SearchTranscriptLines(context.Background(),
		connect.NewRequest(&managementv1.SearchTranscriptLinesRequest{Query: "dragon"})); err != nil {
		t.Fatalf("SearchTranscriptLines: %v", err)
	}
	if store.searchCampaign != selected.ID {
		t.Errorf("searched campaign = %s, want the durable selection %s (profile-first, not the fallback %s)",
			store.searchCampaign, selected.ID, newer.ID)
	}
}

// TestSearchTranscriptEmptyQueryIsInvalidArgument mirrors SearchNodes: an
// empty/whitespace query is CodeInvalidArgument and never reaches storage.
func TestSearchTranscriptEmptyQueryIsInvalidArgument(t *testing.T) {
	t.Parallel()
	store := &fakeSessionStore{campaign: storage.Campaign{ID: uuid.New()}}
	client := newSessionClient(t, &fakeSessionManager{}, store)

	for _, q := range []string{"", "   "} {
		_, err := client.SearchTranscriptLines(context.Background(),
			connect.NewRequest(&managementv1.SearchTranscriptLinesRequest{Query: q}))
		if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
			t.Errorf("SearchTranscriptLines(%q) code = %v, want InvalidArgument", q, got)
		}
	}
	if store.searchCalls != 0 {
		t.Errorf("store.SearchTranscriptLines called %d times for empty queries, want 0", store.searchCalls)
	}
}

// TestSearchTranscriptNoCampaignReturnsEmpty: with no live session and no Active
// Campaign (never-run state), the search returns an empty result gracefully — not
// an error — and never reaches storage.
func TestSearchTranscriptNoCampaignReturnsEmpty(t *testing.T) {
	t.Parallel()
	store := &fakeSessionStore{campaignErr: storage.ErrNotFound}
	client := newSessionClient(t, &fakeSessionManager{}, store)

	resp, err := client.SearchTranscriptLines(context.Background(),
		connect.NewRequest(&managementv1.SearchTranscriptLinesRequest{Query: "dragon"}))
	if err != nil {
		t.Fatalf("SearchTranscriptLines with no campaign = %v, want nil (graceful empty)", err)
	}
	if len(resp.Msg.GetLines()) != 0 {
		t.Errorf("got %d hits, want 0 when there is no Active Campaign", len(resp.Msg.GetLines()))
	}
	if store.searchCalls != 0 {
		t.Errorf("store.SearchTranscriptLines called %d times with no campaign, want 0", store.searchCalls)
	}
}

// TestSearchTranscriptAuthGatesLikeSiblings (auth half): the whole SessionService
// is auth-gated (ADR-0016) — with no valid session BOTH the SearchTranscriptLines
// read and the StartSession mutation are Unauthenticated. The read being
// side-effect-free exempts it from CSRF, never from auth.
func TestSearchTranscriptAuthGatesLikeSiblings(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.Handle(rpc.NewSessionServer(&fakeSessionManager{}, activeStore(), nil, nil).Handler(
		connect.WithInterceptors(auth.NewAuthInterceptor(denyAuth{})),
	))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
	ctx := context.Background()

	_, searchErr := client.SearchTranscriptLines(ctx, connect.NewRequest(&managementv1.SearchTranscriptLinesRequest{Query: "dragon"}))
	_, startErr := client.StartSession(ctx, connect.NewRequest(&managementv1.StartSessionRequest{}))
	for name, err := range map[string]error{"SearchTranscriptLines": searchErr, "StartSession(sibling)": startErr} {
		if got := connect.CodeOf(err); got != connect.CodeUnauthenticated {
			t.Errorf("%s code = %v, want Unauthenticated (whole API is auth-gated)", name, got)
		}
	}
}

// TestSearchTranscriptCSRFExemptAsRead (CSRF half): with the CSRF interceptor
// mounted and no double-submit token, the state-changing StartSession is
// PermissionDenied while the side-effect-free SearchTranscriptLines (NO_SIDE_EFFECTS)
// is exempt and reaches the handler.
func TestSearchTranscriptCSRFExemptAsRead(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.Handle(rpc.NewSessionServer(&fakeSessionManager{}, activeStore(), nil, nil).Handler(
		connect.WithInterceptors(auth.NewCSRFInterceptor()),
	))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
	ctx := context.Background()

	// The mutation is CSRF-guarded — no token → PermissionDenied.
	_, startErr := client.StartSession(ctx, connect.NewRequest(&managementv1.StartSessionRequest{}))
	if got := connect.CodeOf(startErr); got != connect.CodePermissionDenied {
		t.Errorf("StartSession code = %v, want PermissionDenied (CSRF-guarded mutation)", got)
	}
	// The read is exempt — no token still reaches the handler.
	if _, err := client.SearchTranscriptLines(ctx, connect.NewRequest(&managementv1.SearchTranscriptLinesRequest{Query: "dragon"})); connect.CodeOf(err) == connect.CodePermissionDenied {
		t.Error("SearchTranscriptLines must be CSRF-exempt (NO_SIDE_EFFECTS read)")
	}
}

// recapStore returns a fake store whose Active Campaign owns the given sessions,
// so a GenerateRecap over those ids passes the ownership check.
func recapStore(campaignID uuid.UUID, sessions ...storage.VoiceSession) *fakeSessionStore {
	m := make(map[uuid.UUID]storage.VoiceSession, len(sessions))
	for _, vs := range sessions {
		m[vs.ID] = vs
	}
	return &fakeSessionStore{
		campaign:      storage.Campaign{ID: campaignID, Name: "Sunless Citadel"},
		latestErr:     storage.ErrNotFound,
		voiceSessions: m,
	}
}

// TestGenerateRecap_EmptyIDsIsInvalidArgument: no session ids is
// CodeInvalidArgument and never reaches the engine.
func TestGenerateRecap_EmptyIDsIsInvalidArgument(t *testing.T) {
	t.Parallel()
	engine := &fakeRecapEngine{}
	client := newRecapClient(t, &fakeSessionManager{}, recapStore(uuid.New()), engine)

	_, err := client.GenerateRecap(context.Background(),
		connect.NewRequest(&managementv1.GenerateRecapRequest{SessionIds: nil}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("empty ids code = %v, want InvalidArgument", connect.CodeOf(err))
	}
	if engine.calls != 0 {
		t.Errorf("engine called %d times for empty ids, want 0", engine.calls)
	}
}

// TestGenerateRecap_UnparsableIDIsNotFound: a non-UUID id names no session and is
// CodeNotFound (never reaching the engine) — the never-leak-existence posture.
func TestGenerateRecap_UnparsableIDIsNotFound(t *testing.T) {
	t.Parallel()
	engine := &fakeRecapEngine{}
	client := newRecapClient(t, &fakeSessionManager{}, recapStore(uuid.New()), engine)

	_, err := client.GenerateRecap(context.Background(),
		connect.NewRequest(&managementv1.GenerateRecapRequest{SessionIds: []string{"not-a-uuid"}}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("unparsable id code = %v, want NotFound", connect.CodeOf(err))
	}
	if engine.calls != 0 {
		t.Errorf("engine called %d times for unparsable id, want 0", engine.calls)
	}
}

// TestGenerateRecap_ForeignCampaignIDIsNotFound: a session that exists but belongs
// to another Campaign is CodeNotFound — existence is never leaked, and the engine
// is never asked to cross campaigns (AC1).
func TestGenerateRecap_ForeignCampaignIDIsNotFound(t *testing.T) {
	t.Parallel()
	activeCampaign := uuid.New()
	foreign := storage.VoiceSession{ID: uuid.New(), CampaignID: uuid.New(), Status: storage.VoiceSessionEnded}
	store := recapStore(activeCampaign, foreign) // exists in the store, but owned by another campaign
	engine := &fakeRecapEngine{}
	client := newRecapClient(t, &fakeSessionManager{}, store, engine)

	_, err := client.GenerateRecap(context.Background(),
		connect.NewRequest(&managementv1.GenerateRecapRequest{SessionIds: []string{foreign.ID.String()}}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("foreign-campaign id code = %v, want NotFound", connect.CodeOf(err))
	}
	if engine.calls != 0 {
		t.Errorf("engine called %d times for foreign id, want 0", engine.calls)
	}
}

// TestGenerateRecap_MissingIDIsNotFound: a well-formed id that no session matches
// (storage.ErrNotFound) is CodeNotFound.
func TestGenerateRecap_MissingIDIsNotFound(t *testing.T) {
	t.Parallel()
	engine := &fakeRecapEngine{}
	client := newRecapClient(t, &fakeSessionManager{}, recapStore(uuid.New()), engine)

	_, err := client.GenerateRecap(context.Background(),
		connect.NewRequest(&managementv1.GenerateRecapRequest{SessionIds: []string{uuid.NewString()}}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("missing id code = %v, want NotFound", connect.CodeOf(err))
	}
	if engine.calls != 0 {
		t.Errorf("engine called %d times for missing id, want 0", engine.calls)
	}
}

// TestGenerateRecap_NoActiveCampaignIsFailedPrecondition: with no live session and
// no Active Campaign, GenerateRecap is CodeFailedPrecondition — there is no
// campaign to scope ownership to.
func TestGenerateRecap_NoActiveCampaignIsFailedPrecondition(t *testing.T) {
	t.Parallel()
	store := &fakeSessionStore{campaignErr: storage.ErrNotFound}
	engine := &fakeRecapEngine{}
	client := newRecapClient(t, &fakeSessionManager{}, store, engine)

	_, err := client.GenerateRecap(context.Background(),
		connect.NewRequest(&managementv1.GenerateRecapRequest{SessionIds: []string{uuid.NewString()}}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("no-campaign code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
	if engine.calls != 0 {
		t.Errorf("engine called %d times with no campaign, want 0", engine.calls)
	}
}

// TestGenerateRecap_HappyPath: the handler resolves the Active Campaign, checks
// every id's ownership, calls the engine with the parsed UUIDs, and maps the
// Result onto the wire (text / session_ids / windowed).
func TestGenerateRecap_HappyPath(t *testing.T) {
	t.Parallel()
	campaignID := uuid.New()
	s1 := storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID, Status: storage.VoiceSessionEnded}
	s2 := storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID, Status: storage.VoiceSessionEnded}
	store := recapStore(campaignID, s1, s2)
	engine := &fakeRecapEngine{result: recap.Result{
		Text:       "The party bested the goblin warren.",
		SessionIDs: []uuid.UUID{s1.ID, s2.ID},
		Windowed:   true,
	}}
	client := newRecapClient(t, &fakeSessionManager{}, store, engine)

	resp, err := client.GenerateRecap(context.Background(),
		connect.NewRequest(&managementv1.GenerateRecapRequest{SessionIds: []string{s1.ID.String(), s2.ID.String()}}))
	if err != nil {
		t.Fatalf("GenerateRecap: %v", err)
	}
	if len(engine.gotIDs) != 2 || engine.gotIDs[0] != s1.ID || engine.gotIDs[1] != s2.ID {
		t.Errorf("engine got ids %v, want the parsed UUIDs [%s %s]", engine.gotIDs, s1.ID, s2.ID)
	}
	if resp.Msg.GetText() != "The party bested the goblin warren." {
		t.Errorf("text = %q, want the engine's recap prose", resp.Msg.GetText())
	}
	if got := resp.Msg.GetSessionIds(); len(got) != 2 || got[0] != s1.ID.String() || got[1] != s2.ID.String() {
		t.Errorf("session_ids = %v, want [%s %s]", got, s1.ID, s2.ID)
	}
	if !resp.Msg.GetWindowed() {
		t.Error("windowed = false, want true (mapped from the Result)")
	}
}

// TestGenerateRecap_NoTranscriptIsFailedPrecondition: recap.ErrNoTranscript
// (nothing to summarize) maps to CodeFailedPrecondition, not Internal.
func TestGenerateRecap_NoTranscriptIsFailedPrecondition(t *testing.T) {
	t.Parallel()
	campaignID := uuid.New()
	vs := storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID, Status: storage.VoiceSessionEnded}
	store := recapStore(campaignID, vs)
	engine := &fakeRecapEngine{err: recap.ErrNoTranscript}
	client := newRecapClient(t, &fakeSessionManager{}, store, engine)

	_, err := client.GenerateRecap(context.Background(),
		connect.NewRequest(&managementv1.GenerateRecapRequest{SessionIds: []string{vs.ID.String()}}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("no-transcript code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
}

// TestGenerateRecap_TranscriptTooLongIsFailedPrecondition: recap.ErrTranscriptTooLong
// is deterministic + operator-meaningful (a retry can never succeed), so it maps to
// CodeFailedPrecondition, not the generic Internal.
func TestGenerateRecap_TranscriptTooLongIsFailedPrecondition(t *testing.T) {
	t.Parallel()
	campaignID := uuid.New()
	vs := storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID, Status: storage.VoiceSessionEnded}
	store := recapStore(campaignID, vs)
	engine := &fakeRecapEngine{err: recap.ErrTranscriptTooLong}
	client := newRecapClient(t, &fakeSessionManager{}, store, engine)

	_, err := client.GenerateRecap(context.Background(),
		connect.NewRequest(&managementv1.GenerateRecapRequest{SessionIds: []string{vs.ID.String()}}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("too-long code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
}

// TestGenerateRecap_TooManyIDsIsInvalidArgument: a request spanning an
// unreasonable number of sessions is rejected CodeInvalidArgument before any
// ownership lookup or engine call — a spend guardrail (gate #271).
func TestGenerateRecap_TooManyIDsIsInvalidArgument(t *testing.T) {
	t.Parallel()
	engine := &fakeRecapEngine{}
	store := recapStore(uuid.New())
	client := newRecapClient(t, &fakeSessionManager{}, store, engine)

	ids := make([]string, 21) // just over the cap
	for i := range ids {
		ids[i] = uuid.NewString()
	}
	_, err := client.GenerateRecap(context.Background(),
		connect.NewRequest(&managementv1.GenerateRecapRequest{SessionIds: ids}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("too-many-ids code = %v, want InvalidArgument", connect.CodeOf(err))
	}
	if engine.calls != 0 {
		t.Errorf("engine called %d times for over-cap request, want 0", engine.calls)
	}
	if store.getVoiceCalls != 0 {
		t.Errorf("store.GetVoiceSession called %d times for over-cap request, want 0", store.getVoiceCalls)
	}
}

// TestGenerateRecap_EngineErrorIsInternal: any other engine failure is a logged,
// static CodeInternal — the underlying error is never echoed to the client.
func TestGenerateRecap_EngineErrorIsInternal(t *testing.T) {
	t.Parallel()
	campaignID := uuid.New()
	vs := storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID, Status: storage.VoiceSessionEnded}
	store := recapStore(campaignID, vs)
	engine := &fakeRecapEngine{err: errors.New("groq: 500 upstream boom")}
	client := newRecapClient(t, &fakeSessionManager{}, store, engine)

	_, err := client.GenerateRecap(context.Background(),
		connect.NewRequest(&managementv1.GenerateRecapRequest{SessionIds: []string{vs.ID.String()}}))
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Errorf("engine-error code = %v, want Internal", connect.CodeOf(err))
	}
	if err != nil && strings.Contains(err.Error(), "boom") {
		t.Errorf("error message %q leaks the underlying engine error", err.Error())
	}
}

// TestGenerateRecap_RunningSessionAllowed pins the documented policy: a RUNNING
// Voice Session may be recapped (its Lines exist; the snapshot grows). The live
// session's campaign scopes ownership, and the engine is called with its id.
func TestGenerateRecap_RunningSessionAllowed(t *testing.T) {
	t.Parallel()
	campaignID := uuid.New()
	running := storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID, Status: storage.VoiceSessionRunning}
	store := recapStore(campaignID, running)
	mgr := &fakeSessionManager{active: true, current: running}
	engine := &fakeRecapEngine{result: recap.Result{Text: "so far…", SessionIDs: []uuid.UUID{running.ID}}}
	client := newRecapClient(t, mgr, store, engine)

	if _, err := client.GenerateRecap(context.Background(),
		connect.NewRequest(&managementv1.GenerateRecapRequest{SessionIds: []string{running.ID.String()}})); err != nil {
		t.Fatalf("GenerateRecap of running session: %v", err)
	}
	if len(engine.gotIDs) != 1 || engine.gotIDs[0] != running.ID {
		t.Errorf("engine got %v, want the running session id %s", engine.gotIDs, running.ID)
	}
}

// TestGenerateRecap_CSRFGuardsAsMutation pins the ADR-0039 posture: GenerateRecap
// spends provider money, so it is deliberately NOT NO_SIDE_EFFECTS — with the CSRF
// interceptor mounted and no double-submit token it is PermissionDenied, exactly
// like StartSession.
func TestGenerateRecap_CSRFGuardsAsMutation(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.Handle(rpc.NewSessionServer(&fakeSessionManager{}, activeStore(), &fakeRecapEngine{}, nil).Handler(
		connect.WithInterceptors(auth.NewCSRFInterceptor()),
	))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())

	_, err := client.GenerateRecap(context.Background(),
		connect.NewRequest(&managementv1.GenerateRecapRequest{SessionIds: []string{uuid.NewString()}}))
	if got := connect.CodeOf(err); got != connect.CodePermissionDenied {
		t.Errorf("GenerateRecap code = %v, want PermissionDenied (CSRF-guarded mutation)", got)
	}
}

// TestStartSessionTenantCampaignCoherence pins the #473 coherence guarantee: the
// campaign StartSession resolves and the tenant it starts (and meters spend to) are
// the SAME tenant from the request context — never a durable selection that pivots
// to a foreign tenant. The scoped resolver receives the ctx tenant, and mgr.Start is
// called with that same tenant plus the resolved campaign.
func TestStartSessionTenantCampaignCoherence(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	campaign := storage.Campaign{ID: uuid.New(), TenantID: tenantID, Name: "Coherent"}
	store := &fakeSessionStore{campaign: campaign, latestErr: storage.ErrNotFound}
	mgr := &fakeSessionManager{}

	inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx = auth.WithTenant(ctx, tenantID)
			ctx = auth.WithUser(ctx, storage.User{DiscordUserID: "op-1"})
			return next(ctx, req)
		}
	})
	mux := http.NewServeMux()
	mux.Handle(rpc.NewSessionServer(mgr, store, nil, nil).Handler(connect.WithInterceptors(inject)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := managementv1connect.NewSessionServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())

	if _, err := client.StartSession(context.Background(),
		connect.NewRequest(&managementv1.StartSessionRequest{})); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	// The campaign was resolved under the ctx tenant (scoped resolver, #473)...
	if store.resolveTenant != tenantID {
		t.Errorf("campaign resolved under tenant %s, want ctx tenant %s", store.resolveTenant, tenantID)
	}
	// ...and the session was started with the SAME tenant + the resolved campaign.
	if mgr.startTenant != tenantID {
		t.Errorf("session started under tenant %s, want %s", mgr.startTenant, tenantID)
	}
	if mgr.startCampaign != campaign.ID {
		t.Errorf("session started for campaign %s, want %s", mgr.startCampaign, campaign.ID)
	}
}

// TestSplitModeStartPending maps IntentControl's queue-timeout (ErrIntentPending)
// to CodeUnavailable so the operator retries (#491).
func TestSplitModeStartPending(t *testing.T) {
	t.Parallel()
	client := newSessionClient(t, &fakeSessionManager{startErr: session.ErrIntentPending}, activeStore())
	_, err := client.StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{}))
	if got := connect.CodeOf(err); got != connect.CodeUnavailable {
		t.Errorf("ErrIntentPending code = %v, want Unavailable", got)
	}
}

// TestSplitModeStartCancelled maps a start cancelled before any worker claimed it
// (ErrIntentCancelled) to CodeAborted — distinct from still-pending (#491 item 7).
func TestSplitModeStartCancelled(t *testing.T) {
	t.Parallel()
	client := newSessionClient(t, &fakeSessionManager{startErr: session.ErrIntentCancelled}, activeStore())
	_, err := client.StartSession(context.Background(), connect.NewRequest(&managementv1.StartSessionRequest{}))
	if got := connect.CodeOf(err); got != connect.CodeAborted {
		t.Errorf("ErrIntentCancelled code = %v, want Aborted", got)
	}
}

// TestSplitModeStopPending maps a Stop the worker did not confirm within budget
// (ErrStopPending) to CodeUnavailable — never a false success (#491 item 7).
func TestSplitModeStopPending(t *testing.T) {
	t.Parallel()
	client := newSessionClient(t, &fakeSessionManager{stopErr: session.ErrStopPending}, activeStore())
	_, err := client.StopSession(context.Background(), connect.NewRequest(&managementv1.StopSessionRequest{}))
	if got := connect.CodeOf(err); got != connect.CodeUnavailable {
		t.Errorf("ErrStopPending code = %v, want Unavailable", got)
	}
}

// TestSplitModeMuteDegrades maps the Manager-only mute controls' ErrSplitMode to
// CodeFailedPrecondition on the web tier of a split deployment (#491 item 6).
func TestSplitModeMuteDegrades(t *testing.T) {
	t.Parallel()
	mgr := &fakeSessionManager{muteErr: session.ErrSplitMode}
	client := newSessionClient(t, mgr, activeStore())

	_, err := client.SetAgentMute(context.Background(), connect.NewRequest(&managementv1.SetAgentMuteRequest{AgentId: uuid.NewString(), Muted: true}))
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Errorf("SetAgentMute ErrSplitMode code = %v, want FailedPrecondition", got)
	}
	_, err = client.SetAllMute(context.Background(), connect.NewRequest(&managementv1.SetAllMuteRequest{Muted: true}))
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Errorf("SetAllMute ErrSplitMode code = %v, want FailedPrecondition", got)
	}
}

// TestSplitModeMuteControlPending covers sequence (18) of #503: the split
// web-panel mutes now RELAY through the claim plane, so an unconfirmed relay
// (ErrControlPending) maps to CodeUnavailable (retry) — never a false success
// and no more blanket FailedPrecondition/ErrSplitMode for split-mode mutes.
func TestSplitModeMuteControlPending(t *testing.T) {
	t.Parallel()
	mgr := &fakeSessionManager{muteErr: session.ErrControlPending}
	client := newSessionClient(t, mgr, activeStore())

	_, err := client.SetAgentMute(context.Background(), connect.NewRequest(&managementv1.SetAgentMuteRequest{AgentId: uuid.NewString(), Muted: true}))
	if got := connect.CodeOf(err); got != connect.CodeUnavailable {
		t.Errorf("SetAgentMute ErrControlPending code = %v, want Unavailable", got)
	}
	_, err = client.SetAllMute(context.Background(), connect.NewRequest(&managementv1.SetAllMuteRequest{Muted: true}))
	if got := connect.CodeOf(err); got != connect.CodeUnavailable {
		t.Errorf("SetAllMute ErrControlPending code = %v, want Unavailable", got)
	}
}

package rpc_test

// SessionService and the Table Actions (ADR-0070): the web form of /roll, /say,
// /direct, /where and the voiced and public delivery of /glyphoxa recap.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/discordshare"
	"github.com/MrWong99/Glyphoxa/internal/presence"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// --- fakes for the four Table Action seams ---------------------------------------

// puppetCall is one recorded call on the live-session control surface.
type puppetCall struct {
	verb     string // "say", "direct" or "butler"
	tenantID uuid.UUID
	agentID  string
	text     string
	turns    int
}

// fakePuppetControl records what reached the control surface and answers err.
type fakePuppetControl struct {
	mu    sync.Mutex
	err   error
	calls []puppetCall
}

func (f *fakePuppetControl) record(c puppetCall) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c)
	return f.err
}

func (f *fakePuppetControl) SayAs(_ context.Context, tenantID uuid.UUID, agentID, text string) error {
	return f.record(puppetCall{verb: "say", tenantID: tenantID, agentID: agentID, text: text})
}

func (f *fakePuppetControl) DirectAs(_ context.Context, tenantID uuid.UUID, agentID, text string, turns int) error {
	return f.record(puppetCall{verb: "direct", tenantID: tenantID, agentID: agentID, text: text, turns: turns})
}

func (f *fakePuppetControl) SpeakAsButler(_ context.Context, tenantID uuid.UUID, text string) error {
	return f.record(puppetCall{verb: "butler", tenantID: tenantID, text: text})
}

func (f *fakePuppetControl) all() []puppetCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]puppetCall(nil), f.calls...)
}

// fakeCast is the storage half of the puppet roster: a Campaign's Agents and its
// active Stand-in Characters. The tests hand it to presence.WithStandIns, the
// composition production wires, so a Stand-in is a target exactly as it is live.
type fakeCast struct {
	mu        sync.Mutex
	agents    map[uuid.UUID][]storage.Agent
	standIns  map[uuid.UUID][]storage.Character
	err       error
	listedFor []uuid.UUID
}

func (f *fakeCast) ListAgents(_ context.Context, campaignID uuid.UUID) ([]storage.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listedFor = append(f.listedFor, campaignID)
	return f.agents[campaignID], f.err
}

func (f *fakeCast) ActiveStandInCharacters(_ context.Context, campaignID uuid.UUID) ([]storage.Character, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.standIns[campaignID], nil
}

// markerWrite is one recorded Party Marker write.
type markerWrite struct {
	campaignID, sessionID uuid.UUID
	mapID, pinID          uuid.NullUUID
	x, y                  *float64
}

// fakeMarkerStore is a Campaign-scoped Map, Pin and Party Marker store.
type fakeMarkerStore struct {
	mu     sync.Mutex
	maps   map[uuid.UUID]storage.CampaignMap
	pins   map[uuid.UUID]storage.MapPin
	marker storage.PartyMarker
	setErr error
	getErr error
	writes []markerWrite
	reads  int
}

func (f *fakeMarkerStore) GetMap(_ context.Context, campaignID, id uuid.UUID) (storage.CampaignMap, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.maps[id]
	if !ok || m.CampaignID != campaignID {
		return storage.CampaignMap{}, storage.ErrNotFound
	}
	return m, nil
}

func (f *fakeMarkerStore) GetPin(_ context.Context, campaignID, id uuid.UUID) (storage.MapPin, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.pins[id]
	if !ok || p.CampaignID != campaignID {
		return storage.MapPin{}, storage.ErrNotFound
	}
	return p, nil
}

func (f *fakeMarkerStore) SetPartyMarker(_ context.Context, campaignID, sessionID uuid.UUID, mapID, pinID uuid.NullUUID, x, y *float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, markerWrite{campaignID, sessionID, mapID, pinID, x, y})
	if f.setErr != nil {
		return f.setErr
	}
	f.marker = storage.PartyMarker{MapID: mapID, PinID: pinID}
	if mapID.Valid {
		m := f.maps[mapID.UUID]
		f.marker.MapName, f.marker.MapGMPrivate = m.Name, m.GMPrivate
	}
	if pinID.Valid {
		p := f.pins[pinID.UUID]
		f.marker.PinLabel, f.marker.PinHidden = p.Label(), p.Hidden()
	}
	return nil
}

func (f *fakeMarkerStore) GetPartyMarker(context.Context, uuid.UUID, uuid.UUID) (storage.PartyMarker, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.getErr != nil {
		return storage.PartyMarker{}, f.getErr
	}
	return f.marker, nil
}

func (f *fakeMarkerStore) allWrites() []markerWrite {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]markerWrite(nil), f.writes...)
}

// textPost is one recorded Recap post: who asked for it (their Discord id),
// where to, and what.
type textPost struct{ userID, channelID, text string }

// fakeRecapPoster answers posted and err, recording what it was asked to post.
type fakeRecapPoster struct {
	mu     sync.Mutex
	posted int
	err    error
	posts  []textPost
}

func (f *fakeRecapPoster) PostText(_ context.Context, discordUserID, channelID, text string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts = append(f.posts, textPost{discordUserID, channelID, text})
	return f.posted, f.err
}

func (f *fakeRecapPoster) all() []textPost {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]textPost(nil), f.posts...)
}

// --- the world ------------------------------------------------------------------

// actionsWorld is one Tenant with Campaign A, whose Voice Session is live when
// asked for, and Campaign B. A's cast is a voiced NPC (Bart), a voiceless one
// (Quiet Tom), a voiced Butler and one active Stand-in (Mira); it has two Maps,
// the second GM-only, each with a Pin. Every Table Action seam is wired.
type actionsWorld struct {
	tenant  uuid.UUID
	a, b    storage.Campaign
	session storage.VoiceSession

	bart, tom, butler, mira uuid.UUID
	saltmarsh, vault        storage.CampaignMap
	docks, strongroom       storage.MapPin

	mgr     *fakeSessionManager
	store   *fakeSessionStore
	ctl     *fakePuppetControl
	cast    *fakeCast
	markers *fakeMarkerStore
	poster  *fakeRecapPoster
	shares  *fakeShareStore
	logs    *lockedBuffer

	// unwired leaves every Table Action seam off the server.
	unwired bool
	// caller is the signed-in user of every request; nil is the GM with the
	// Discord id 999. anonymous leaves the request without a user.
	caller    *storage.User
	anonymous bool
}

func newActionsWorld(t *testing.T, live bool) *actionsWorld {
	t.Helper()
	w := &actionsWorld{
		tenant: uuid.New(),
		bart:   uuid.New(), tom: uuid.New(), butler: uuid.New(), mira: uuid.New(),
		ctl: &fakePuppetControl{}, poster: &fakeRecapPoster{posted: 1}, shares: newFakeShareStore(),
		logs: &lockedBuffer{},
	}
	w.a = storage.Campaign{ID: uuid.New(), TenantID: w.tenant, Name: "A"}
	w.b = storage.Campaign{ID: uuid.New(), TenantID: w.tenant, Name: "B"}
	w.session = storage.VoiceSession{ID: uuid.New(), CampaignID: w.a.ID, Status: storage.VoiceSessionRunning}
	w.mgr = &fakeSessionManager{tenantID: w.tenant}
	if live {
		w.mgr.active, w.mgr.current = true, w.session
	}
	w.store = &fakeSessionStore{
		forUser: w.a, campaign: w.a, latestErr: storage.ErrNotFound,
		byID: map[uuid.UUID]storage.Campaign{w.a.ID: w.a, w.b.ID: w.b},
	}
	w.cast = &fakeCast{
		agents: map[uuid.UUID][]storage.Agent{w.a.ID: {
			{ID: w.bart, CampaignID: w.a.ID, Name: "Bart", Role: storage.AgentRoleCharacter, Voice: voiceJSON(t, "v-bart")},
			{ID: w.tom, CampaignID: w.a.ID, Name: "Quiet Tom", Role: storage.AgentRoleCharacter},
			{ID: w.butler, CampaignID: w.a.ID, Name: "Glyphoxa", Role: storage.AgentRoleButler, Voice: voiceJSON(t, "v-butler")},
		}},
		standIns: map[uuid.UUID][]storage.Character{w.a.ID: {
			{ID: w.mira, CampaignID: w.a.ID, Name: "Mira", StandInVoice: voiceJSON(t, "v-mira")},
		}},
	}
	w.saltmarsh = storage.CampaignMap{ID: uuid.New(), CampaignID: w.a.ID, Name: "Saltmarsh"}
	w.vault = storage.CampaignMap{ID: uuid.New(), CampaignID: w.a.ID, Name: "The Vault", GMPrivate: true}
	w.docks = storage.MapPin{ID: uuid.New(), MapID: w.saltmarsh.ID, CampaignID: w.a.ID, NodeName: "Docks"}
	w.strongroom = storage.MapPin{ID: uuid.New(), MapID: w.vault.ID, CampaignID: w.a.ID, NodeName: "Cellar", LabelOverride: "Strongroom", NodeGMPrivate: true}
	w.markers = &fakeMarkerStore{
		maps: map[uuid.UUID]storage.CampaignMap{w.saltmarsh.ID: w.saltmarsh, w.vault.ID: w.vault},
		pins: map[uuid.UUID]storage.MapPin{w.docks.ID: w.docks, w.strongroom.ID: w.strongroom},
	}
	return w
}

// client serves the SessionService for a GM of the world's Tenant, standing in
// for the policy interceptor's Campaign Scope extraction. The server logs at
// every level into w.logs.
func (w *actionsWorld) client(t *testing.T) managementv1connect.SessionServiceClient {
	t.Helper()
	inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx = auth.WithTenant(ctx, w.tenant)
			switch {
			case w.anonymous:
			case w.caller != nil:
				ctx = auth.WithUser(ctx, *w.caller)
			default:
				ctx = auth.WithUser(ctx, storage.User{DiscordUserID: "999"})
			}
			if g, ok := req.Any().(interface{ GetCampaignId() string }); ok {
				id, _ := uuid.Parse(g.GetCampaignId())
				ctx = auth.WithCampaignScope(ctx, auth.NewCampaignScope(id))
			}
			return next(ctx, req)
		}
	})
	log := slog.New(slog.NewTextHandler(w.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv := rpc.NewSessionServer(w.mgr, w.store, nil, log)
	if !w.unwired {
		srv.SetDice(tool.NewDiceWithRand(rand.New(rand.NewPCG(7, 11))))
		srv.SetPuppetry(w.ctl, presence.WithStandIns(w.cast, w.cast))
		srv.SetPartyMarkers(w.markers)
		srv.SetRecapPoster(w.poster)
		srv.SetSharing(&fakeSharer{}, &fakeReplayer{}, w.shares)
	}
	mux := http.NewServeMux()
	mux.Handle(srv.Handler(connect.WithInterceptors(inject)))
	httpSrv := httptest.NewServer(mux)
	t.Cleanup(httpSrv.Close)
	return managementv1connect.NewSessionServiceClient(http.DefaultClient, httpSrv.URL, connect.WithProtoJSON())
}

// wantRefusal asserts err is the given Connect code carrying the given reason
// ("" = none).
func wantRefusal(t *testing.T, what string, err error, code connect.Code, reason string) {
	t.Helper()
	if connect.CodeOf(err) != code || errorReason(err) != reason {
		t.Errorf("%s: err = %v (reason %q), want %v with reason %q", what, err, errorReason(err), code, reason)
	}
}

// wantNoLeak asserts secret appears neither in the client's error nor in
// anything the server logged.
func (w *actionsWorld) wantNoLeak(t *testing.T, what string, err error, secret string) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), secret) {
		t.Errorf("%s: the error carries the text: %v", what, err)
	}
	if logs := w.logs.String(); strings.Contains(logs, secret) {
		t.Errorf("%s: the server log carries the text:\n%s", what, logs)
	}
}

// --- RollDice -------------------------------------------------------------------

// TestRollDice_RollsWithTheDiceTool: the answer is the Dice Tool's structured
// roll, for the grammar /roll takes (N optional, case and space ignored).
func TestRollDice_RollsWithTheDiceTool(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, false)
	client := w.client(t)
	// The server's roller and this one share a seed, so they roll the same dice
	// in the same order.
	oracle := tool.NewDiceWithRand(rand.New(rand.NewPCG(7, 11)))

	for _, tc := range []struct {
		expr         string
		count, sides int
	}{{"2d6", 2, 6}, {"d20", 1, 20}, {" 3D8 ", 3, 8}, {"100d1000", 100, 1000}} {
		resp, err := client.RollDice(context.Background(), connect.NewRequest(&managementv1.RollDiceRequest{Expression: tc.expr}))
		if err != nil {
			t.Fatalf("RollDice(%q): %v", tc.expr, err)
		}
		wantRolls, wantTotal, err := oracle.Roll(tc.count, tc.sides)
		if err != nil {
			t.Fatalf("oracle roll: %v", err)
		}
		got := resp.Msg
		if int(got.GetCount()) != tc.count || int(got.GetSides()) != tc.sides || int(got.GetTotal()) != wantTotal {
			t.Errorf("RollDice(%q) = %dd%d total %d, want %dd%d total %d", tc.expr, got.GetCount(), got.GetSides(), got.GetTotal(), tc.count, tc.sides, wantTotal)
		}
		if len(got.GetRolls()) != tc.count {
			t.Fatalf("RollDice(%q) returned %d dice, want %d", tc.expr, len(got.GetRolls()), tc.count)
		}
		for i, r := range got.GetRolls() {
			if int(r) != wantRolls[i] {
				t.Errorf("RollDice(%q) die %d = %d, want the Dice Tool's %d", tc.expr, i, r, wantRolls[i])
			}
		}
	}
}

// TestRollDice_NeedsNoSessionAndNoCampaign: a roll works in a Workspace with no
// Campaign and no Voice Session, and resolves neither.
func TestRollDice_NeedsNoSessionAndNoCampaign(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, false)
	w.store.forUserErr, w.store.campaignErr = storage.ErrNotFound, storage.ErrNotFound
	w.store.byID = map[uuid.UUID]storage.Campaign{}

	// Even a scope naming a Campaign that does not exist is not looked up.
	for _, campaignID := range []string{"", uuid.NewString()} {
		resp, err := w.client(t).RollDice(context.Background(), connect.NewRequest(&managementv1.RollDiceRequest{Expression: "2d6", CampaignId: campaignID}))
		if err != nil {
			t.Fatalf("RollDice (campaign %q): %v", campaignID, err)
		}
		if resp.Msg.GetCount() != 2 || len(resp.Msg.GetRolls()) != 2 {
			t.Errorf("RollDice (campaign %q) = %+v, want two dice", campaignID, resp.Msg)
		}
	}
	if w.store.resolveTenant != uuid.Nil || w.mgr.boundCalls != 0 {
		t.Errorf("RollDice resolved a Campaign (tenant read %s) or asked for the session (%d reads)", w.store.resolveTenant, w.mgr.boundCalls)
	}
}

// TestRollDice_Refusals: what is not NdM is dice_invalid, what is NdM but out of
// bounds is dice_out_of_range. Both are InvalidArgument.
func TestRollDice_Refusals(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, false)
	client := w.client(t)
	cases := map[string]string{
		"":       "dice_invalid",
		"d":      "dice_invalid",
		"2d":     "dice_invalid",
		"2x6":    "dice_invalid",
		"-1d6":   "dice_invalid",
		"1d6+2":  "dice_invalid",
		"2d6d8":  "dice_invalid",
		"banana": "dice_invalid",

		"0d6":                    "dice_out_of_range",
		"101d6":                  "dice_out_of_range",
		"500d6":                  "dice_out_of_range",
		"2d1":                    "dice_out_of_range",
		"2d1001":                 "dice_out_of_range",
		"99999999999999999999d6": "dice_out_of_range",
	}
	for expr, reason := range cases {
		_, err := client.RollDice(context.Background(), connect.NewRequest(&managementv1.RollDiceRequest{Expression: expr}))
		wantRefusal(t, fmt.Sprintf("RollDice(%q)", expr), err, connect.CodeInvalidArgument, reason)
	}
}

// --- Say ------------------------------------------------------------------------

func sayReq(agentID, text string) *connect.Request[managementv1.SayRequest] {
	return connect.NewRequest(&managementv1.SayRequest{AgentId: agentID, Text: text})
}

// TestSay_SpeaksAsTheAgent: the handler forwards the ctx Tenant, the canonical
// id and the trimmed text, having read the roster of the LIVE session's
// Campaign.
func TestSay_SpeaksAsTheAgent(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	// An upper-case id is the same Agent: the voice plane keys on the canonical form.
	if _, err := w.client(t).Say(context.Background(), sayReq(strings.ToUpper(w.bart.String()), "  Hello there.  ")); err != nil {
		t.Fatalf("Say: %v", err)
	}
	calls := w.ctl.all()
	if len(calls) != 1 {
		t.Fatalf("control calls = %+v, want one say", calls)
	}
	if c := calls[0]; c.verb != "say" || c.tenantID != w.tenant || c.agentID != w.bart.String() || c.text != "Hello there." {
		t.Errorf("control saw %+v, want say as Bart for the ctx tenant with the trimmed text", c)
	}
	if len(w.cast.listedFor) != 1 || w.cast.listedFor[0] != w.a.ID {
		t.Errorf("roster read for %v, want the live session's Campaign %s", w.cast.listedFor, w.a.ID)
	}
}

// TestSay_ActiveStandInIsATarget: the Character of an active Stand-in is spoken
// as under the Character's id, the id the voice plane knows it by.
func TestSay_ActiveStandInIsATarget(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	if _, err := w.client(t).Say(context.Background(), sayReq(w.mira.String(), "I am here.")); err != nil {
		t.Fatalf("Say as the Stand-in: %v", err)
	}
	if calls := w.ctl.all(); len(calls) != 1 || calls[0].agentID != w.mira.String() {
		t.Errorf("control calls = %+v, want one say as the Stand-in's Character", calls)
	}
}

// TestSay_RefusedBeforeTheVoiceLoop: every refusal the handler makes itself
// leaves the control surface untouched. The Butler is no puppet target (the
// control surface would accept it), and a voiceless NPC is refused rather than
// handed a line nobody would hear.
func TestSay_RefusedBeforeTheVoiceLoop(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		live    bool
		agentID func(w *actionsWorld) string
		text    string
		code    connect.Code
		reason  string
	}{
		{"blank text", true, func(w *actionsWorld) string { return w.bart.String() }, " \t\n", connect.CodeInvalidArgument, ""},
		{"id is no uuid", true, func(*actionsWorld) string { return "bart" }, "hi", connect.CodeInvalidArgument, ""},
		{"empty id", true, func(*actionsWorld) string { return "" }, "hi", connect.CodeInvalidArgument, ""},
		{"the Butler", true, func(w *actionsWorld) string { return w.butler.String() }, "hi", connect.CodeNotFound, ""},
		{"unknown agent", true, func(*actionsWorld) string { return uuid.NewString() }, "hi", connect.CodeNotFound, ""},
		{"voiceless agent", true, func(w *actionsWorld) string { return w.tom.String() }, "hi", connect.CodeFailedPrecondition, "agent_voiceless"},
		{"no live session", false, func(w *actionsWorld) string { return w.bart.String() }, "hi", connect.CodeFailedPrecondition, "no_active_session"},
	}
	for _, tc := range cases {
		w := newActionsWorld(t, tc.live)
		_, err := w.client(t).Say(context.Background(), sayReq(tc.agentID(w), tc.text))
		wantRefusal(t, tc.name, err, tc.code, tc.reason)
		if calls := w.ctl.all(); len(calls) != 0 {
			t.Errorf("%s: the control surface was reached: %+v", tc.name, calls)
		}
	}
}

// TestSay_AStandInThatSteppedBackIsNoTarget: once the Stand-in is off, its
// Character is not in the roster any more.
func TestSay_AStandInThatSteppedBackIsNoTarget(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	w.cast.standIns = nil
	_, err := w.client(t).Say(context.Background(), sayReq(w.mira.String(), "hi"))
	wantRefusal(t, "Say as an inactive Stand-in", err, connect.CodeNotFound, "")
}

// TestSay_ScopeMismatchRefused: a Say scoped to Campaign B never speaks into
// the Tenant's session of Campaign A.
func TestSay_ScopeMismatchRefused(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	_, err := w.client(t).Say(context.Background(), connect.NewRequest(&managementv1.SayRequest{
		AgentId: w.bart.String(), Text: "hi", CampaignId: w.b.ID.String(),
	}))
	wantRefusal(t, "Say scoped to B", err, connect.CodeFailedPrecondition, "no_active_session")
	if calls := w.ctl.all(); len(calls) != 0 || len(w.cast.listedFor) != 0 {
		t.Errorf("a mismatched scope reached the control surface (%+v) or the roster (%v)", calls, w.cast.listedFor)
	}

	// Scoped to the live Campaign, it speaks.
	if _, err := w.client(t).Say(context.Background(), connect.NewRequest(&managementv1.SayRequest{
		AgentId: w.bart.String(), Text: "hi", CampaignId: w.a.ID.String(),
	})); err != nil {
		t.Fatalf("Say scoped to the live Campaign: %v", err)
	}
}

// TestSay_ControlRefusals: what the control surface answers reaches the web as
// its own code and reason. An unconfirmed relay is Unavailable with
// control_pending, so the web can tell "may still happen" from a failure.
func TestSay_ControlRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err    error
		code   connect.Code
		reason string
	}{
		{session.ErrControlPending, connect.CodeUnavailable, "control_pending"},
		{fmt.Errorf("relay: %w", session.ErrControlPending), connect.CodeUnavailable, "control_pending"},
		{session.ErrSplitMode, connect.CodeFailedPrecondition, ""},
		{session.ErrNoActiveSession, connect.CodeFailedPrecondition, "no_active_session"},
		{session.ErrAgentNotInCampaign, connect.CodeNotFound, ""},
		{errors.New("session: list agents for say: connection reset"), connect.CodeInternal, ""},
	}
	for _, tc := range cases {
		w := newActionsWorld(t, true)
		w.ctl.err = tc.err
		_, err := w.client(t).Say(context.Background(), sayReq(w.bart.String(), "hi"))
		wantRefusal(t, tc.err.Error(), err, tc.code, tc.reason)
		var ce *connect.Error
		if errors.As(err, &ce) && strings.Contains(ce.Message(), "connection reset") {
			t.Errorf("%v: an internal failure leaked to the client: %q", tc.err, ce.Message())
		}
	}
}

// TestSay_RosterFailureIsInternal: a failed roster read is logged and answered
// with a static Internal; nothing is spoken.
func TestSay_RosterFailureIsInternal(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	w.cast.err = errors.New("db down")
	_, err := w.client(t).Say(context.Background(), sayReq(w.bart.String(), "hi"))
	wantRefusal(t, "Say over a failing roster", err, connect.CodeInternal, "")
	if strings.Contains(err.Error(), "db down") || !strings.Contains(w.logs.String(), "db down") {
		t.Errorf("err = %v, log = %q: want the cause logged and not sent", err, w.logs.String())
	}
	if calls := w.ctl.all(); len(calls) != 0 {
		t.Errorf("the control surface was reached: %+v", calls)
	}
}

// TestSay_TextIsNeverLoggedNorEchoed: the line is payload. Neither a success, a
// refusal nor an unexpected failure puts it into the server log or an error.
func TestSay_TextIsNeverLoggedNorEchoed(t *testing.T) {
	t.Parallel()
	const secret = "the-vault-code-is-4471"
	for name, ctlErr := range map[string]error{
		"ok":       nil,
		"pending":  session.ErrControlPending,
		"internal": errors.New("session: publish failed"),
		"gone":     session.ErrNoActiveSession,
	} {
		w := newActionsWorld(t, true)
		w.ctl.err = ctlErr
		_, err := w.client(t).Say(context.Background(), sayReq(w.bart.String(), secret))
		if calls := w.ctl.all(); len(calls) != 1 || calls[0].text != secret {
			t.Fatalf("%s: control calls = %+v, want the line handed over", name, calls)
		}
		w.wantNoLeak(t, name, err, secret)
	}
	// The refusals made before the control surface, too.
	for name, agentID := range map[string]func(w *actionsWorld) string{
		"voiceless": func(w *actionsWorld) string { return w.tom.String() },
		"butler":    func(w *actionsWorld) string { return w.butler.String() },
		"bad id":    func(*actionsWorld) string { return "x" },
	} {
		w := newActionsWorld(t, true)
		_, err := w.client(t).Say(context.Background(), sayReq(agentID(w), secret))
		if err == nil {
			t.Fatalf("%s: Say succeeded", name)
		}
		w.wantNoLeak(t, name, err, secret)
	}
}

// --- Direct ---------------------------------------------------------------------

func directReq(agentID, note string, turns int32) *connect.Request[managementv1.DirectRequest] {
	return connect.NewRequest(&managementv1.DirectRequest{AgentId: agentID, Note: note, Turns: turns})
}

// TestDirect_SetsAndClears: a note is set with its turns (0 = until cleared,
// 25 the most); an empty note clears, and then turns is sent as 0 whatever the
// caller put there. The handler reads no roster: the control surface validates
// the target.
func TestDirect_SetsAndClears(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		note      string
		turns     int32
		wantNote  string
		wantTurns int
	}{
		{"bounded", "  lies about the key  ", 3, "lies about the key", 3},
		{"until cleared", "lies about the key", 0, "lies about the key", 0},
		{"the cap", "lies about the key", 25, "lies about the key", 25},
		{"clear", "", 0, "", 0},
		{"clear ignores turns", "  \n ", 7, "", 0},
	}
	for _, tc := range cases {
		w := newActionsWorld(t, true)
		if _, err := w.client(t).Direct(context.Background(), directReq(strings.ToUpper(w.bart.String()), tc.note, tc.turns)); err != nil {
			t.Fatalf("%s: Direct: %v", tc.name, err)
		}
		calls := w.ctl.all()
		if len(calls) != 1 {
			t.Fatalf("%s: control calls = %+v, want one direct", tc.name, calls)
		}
		c := calls[0]
		if c.verb != "direct" || c.tenantID != w.tenant || c.agentID != w.bart.String() || c.text != tc.wantNote || c.turns != tc.wantTurns {
			t.Errorf("%s: control saw %+v, want direct Bart %q for %d turns", tc.name, c, tc.wantNote, tc.wantTurns)
		}
		if len(w.cast.listedFor) != 0 {
			t.Errorf("%s: the handler read the roster", tc.name)
		}
	}
}

// TestDirect_RefusedBeforeTheVoiceLoop: a malformed id and turns outside 0..25
// never reach the control surface.
func TestDirect_RefusedBeforeTheVoiceLoop(t *testing.T) {
	t.Parallel()
	for name, req := range map[string]func(w *actionsWorld) *connect.Request[managementv1.DirectRequest]{
		"turns -1": func(w *actionsWorld) *connect.Request[managementv1.DirectRequest] {
			return directReq(w.bart.String(), "note", -1)
		},
		"turns 26": func(w *actionsWorld) *connect.Request[managementv1.DirectRequest] {
			return directReq(w.bart.String(), "note", 26)
		},
		"id is no uuid": func(*actionsWorld) *connect.Request[managementv1.DirectRequest] { return directReq("bart", "note", 1) },
	} {
		w := newActionsWorld(t, true)
		_, err := w.client(t).Direct(context.Background(), req(w))
		wantRefusal(t, name, err, connect.CodeInvalidArgument, "")
		if calls := w.ctl.all(); len(calls) != 0 {
			t.Errorf("%s: the control surface was reached: %+v", name, calls)
		}
	}
}

// TestDirect_ControlRefusals: the Butler and an unknown id are the control
// surface's "not in campaign" (NotFound); no session, an unconfirmed relay and
// an unexpected failure map as for Say.
func TestDirect_ControlRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err    error
		code   connect.Code
		reason string
	}{
		{session.ErrAgentNotInCampaign, connect.CodeNotFound, ""},
		{session.ErrNoActiveSession, connect.CodeFailedPrecondition, "no_active_session"},
		{session.ErrControlPending, connect.CodeUnavailable, "control_pending"},
		{session.ErrSplitMode, connect.CodeFailedPrecondition, ""},
		{errors.New("session: list agents for direct: connection reset"), connect.CodeInternal, ""},
	}
	for _, tc := range cases {
		w := newActionsWorld(t, true)
		w.ctl.err = tc.err
		_, err := w.client(t).Direct(context.Background(), directReq(w.butler.String(), "note", 2))
		wantRefusal(t, tc.err.Error(), err, tc.code, tc.reason)
	}
}

// TestDirect_ScopeMismatchRefused: a Direct scoped to Campaign B never steers an
// Agent of the Tenant's session of Campaign A.
func TestDirect_ScopeMismatchRefused(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	_, err := w.client(t).Direct(context.Background(), connect.NewRequest(&managementv1.DirectRequest{
		AgentId: w.bart.String(), Note: "note", CampaignId: w.b.ID.String(),
	}))
	wantRefusal(t, "Direct scoped to B", err, connect.CodeFailedPrecondition, "no_active_session")
	if calls := w.ctl.all(); len(calls) != 0 {
		t.Errorf("a mismatched scope reached the control surface: %+v", calls)
	}
}

// TestDirect_NoteIsNeverLoggedNorEchoed: the GM Directive is private (ADR-0059).
// It reaches the control surface and nothing else: no log line, no error.
func TestDirect_NoteIsNeverLoggedNorEchoed(t *testing.T) {
	t.Parallel()
	const secret = "bart-secretly-works-for-the-baron"
	for name, ctlErr := range map[string]error{
		"ok":       nil,
		"pending":  session.ErrControlPending,
		"internal": errors.New("session: write failed"),
		"butler":   session.ErrAgentNotInCampaign,
		"gone":     session.ErrNoActiveSession,
	} {
		w := newActionsWorld(t, true)
		w.ctl.err = ctlErr
		_, err := w.client(t).Direct(context.Background(), directReq(w.bart.String(), secret, 3))
		if calls := w.ctl.all(); len(calls) != 1 || calls[0].text != secret {
			t.Fatalf("%s: control calls = %+v, want the note handed over", name, calls)
		}
		w.wantNoLeak(t, name, err, secret)
	}
	for name, req := range map[string]func(w *actionsWorld) *connect.Request[managementv1.DirectRequest]{
		"turns out of range": func(w *actionsWorld) *connect.Request[managementv1.DirectRequest] {
			return directReq(w.bart.String(), secret, 99)
		},
		"bad id": func(*actionsWorld) *connect.Request[managementv1.DirectRequest] { return directReq("x", secret, 1) },
	} {
		w := newActionsWorld(t, true)
		_, err := w.client(t).Direct(context.Background(), req(w))
		if err == nil {
			t.Fatalf("%s: Direct succeeded", name)
		}
		w.wantNoLeak(t, name, err, secret)
	}
}

// --- SetPartyMarker -------------------------------------------------------------

func markerReq(mapID, pinID string) *connect.Request[managementv1.SetPartyMarkerRequest] {
	return connect.NewRequest(&managementv1.SetPartyMarkerRequest{MapId: mapID, PinId: pinID})
}

// TestSetPartyMarker_PlacesOnAMap: the write names the live session and its
// Campaign with no free coordinates, and the answer is the marker as stored.
func TestSetPartyMarker_PlacesOnAMap(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	resp, err := w.client(t).SetPartyMarker(context.Background(), markerReq(w.saltmarsh.ID.String(), ""))
	if err != nil {
		t.Fatalf("SetPartyMarker: %v", err)
	}
	writes := w.markers.allWrites()
	if len(writes) != 1 {
		t.Fatalf("writes = %+v, want one", writes)
	}
	wr := writes[0]
	if wr.campaignID != w.a.ID || wr.sessionID != w.session.ID || !wr.mapID.Valid || wr.mapID.UUID != w.saltmarsh.ID || wr.pinID.Valid || wr.x != nil || wr.y != nil {
		t.Errorf("write = %+v, want Saltmarsh, no pin, no coordinates, on the live session of A", wr)
	}
	m := resp.Msg.GetPartyMarker()
	if m.GetMapId() != w.saltmarsh.ID.String() || m.GetMapName() != "Saltmarsh" || m.GetPinId() != "" || m.GetPinLabel() != "" || m.GetMapGmPrivate() || m.GetPinHidden() {
		t.Errorf("marker = %+v, want on Saltmarsh at no pin", m)
	}
}

// TestSetPartyMarker_PlacesAtAPin: a Pin of the Map is written with it, and the
// answer carries its label (the override) and both GM-only flags.
func TestSetPartyMarker_PlacesAtAPin(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	resp, err := w.client(t).SetPartyMarker(context.Background(), markerReq(w.vault.ID.String(), w.strongroom.ID.String()))
	if err != nil {
		t.Fatalf("SetPartyMarker: %v", err)
	}
	writes := w.markers.allWrites()
	if len(writes) != 1 || writes[0].mapID.UUID != w.vault.ID || !writes[0].pinID.Valid || writes[0].pinID.UUID != w.strongroom.ID {
		t.Fatalf("writes = %+v, want the Vault at the Strongroom", writes)
	}
	m := resp.Msg.GetPartyMarker()
	if m.GetMapName() != "The Vault" || m.GetPinId() != w.strongroom.ID.String() || m.GetPinLabel() != "Strongroom" || !m.GetMapGmPrivate() || !m.GetPinHidden() {
		t.Errorf("marker = %+v, want the GM-only Vault at the hidden Strongroom", m)
	}
}

// TestSetPartyMarker_Clears: an empty map takes the party off the map; the
// answer then carries no marker.
func TestSetPartyMarker_Clears(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	client := w.client(t)
	if _, err := client.SetPartyMarker(context.Background(), markerReq(w.saltmarsh.ID.String(), w.docks.ID.String())); err != nil {
		t.Fatalf("place: %v", err)
	}
	resp, err := client.SetPartyMarker(context.Background(), markerReq("", ""))
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	writes := w.markers.allWrites()
	if len(writes) != 2 || writes[1].mapID.Valid || writes[1].pinID.Valid {
		t.Fatalf("writes = %+v, want the second to clear map and pin", writes)
	}
	if resp.Msg.GetPartyMarker() != nil {
		t.Errorf("marker after clear = %+v, want none", resp.Msg.GetPartyMarker())
	}
}

// TestSetPartyMarker_Refusals: the Map and the Pin are validated before the
// write, so each "not found" has its own name and nothing is written.
func TestSetPartyMarker_Refusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		live   bool
		req    func(w *actionsWorld) (mapID, pinID string)
		code   connect.Code
		reason string
		msg    string
	}{
		{"pin without map", true, func(w *actionsWorld) (string, string) { return "", w.docks.ID.String() }, connect.CodeInvalidArgument, "", ""},
		{"map is no uuid", true, func(*actionsWorld) (string, string) { return "saltmarsh", "" }, connect.CodeInvalidArgument, "", ""},
		{"pin is no uuid", true, func(w *actionsWorld) (string, string) { return w.saltmarsh.ID.String(), "docks" }, connect.CodeInvalidArgument, "", ""},
		{"unknown map", true, func(*actionsWorld) (string, string) { return uuid.NewString(), "" }, connect.CodeNotFound, "", "map not found"},
		{"unknown pin", true, func(w *actionsWorld) (string, string) { return w.saltmarsh.ID.String(), uuid.NewString() }, connect.CodeNotFound, "", "pin not found"},
		{"pin of another map", true, func(w *actionsWorld) (string, string) { return w.saltmarsh.ID.String(), w.strongroom.ID.String() }, connect.CodeNotFound, "", "pin not found"},
		{"no live session", false, func(w *actionsWorld) (string, string) { return w.saltmarsh.ID.String(), "" }, connect.CodeFailedPrecondition, "no_active_session", ""},
	}
	for _, tc := range cases {
		w := newActionsWorld(t, tc.live)
		mapID, pinID := tc.req(w)
		_, err := w.client(t).SetPartyMarker(context.Background(), markerReq(mapID, pinID))
		wantRefusal(t, tc.name, err, tc.code, tc.reason)
		var ce *connect.Error
		if tc.msg != "" && (!errors.As(err, &ce) || ce.Message() != tc.msg) {
			t.Errorf("%s: err = %v, want the message %q", tc.name, err, tc.msg)
		}
		if writes := w.markers.allWrites(); len(writes) != 0 {
			t.Errorf("%s: the marker was written: %+v", tc.name, writes)
		}
	}
}

// TestSetPartyMarker_ForeignCampaignIsNotFound: a Map or a Pin of another
// Campaign is as unknown as one that does not exist.
func TestSetPartyMarker_ForeignCampaignIsNotFound(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	foreignMap := storage.CampaignMap{ID: uuid.New(), CampaignID: w.b.ID, Name: "Elsewhere"}
	foreignPin := storage.MapPin{ID: uuid.New(), MapID: w.saltmarsh.ID, CampaignID: w.b.ID, NodeName: "Smuggled"}
	w.markers.maps[foreignMap.ID] = foreignMap
	w.markers.pins[foreignPin.ID] = foreignPin
	client := w.client(t)

	_, err := client.SetPartyMarker(context.Background(), markerReq(foreignMap.ID.String(), ""))
	wantRefusal(t, "another Campaign's map", err, connect.CodeNotFound, "")
	_, err = client.SetPartyMarker(context.Background(), markerReq(w.saltmarsh.ID.String(), foreignPin.ID.String()))
	wantRefusal(t, "another Campaign's pin", err, connect.CodeNotFound, "")
	if writes := w.markers.allWrites(); len(writes) != 0 {
		t.Errorf("the marker was written: %+v", writes)
	}
}

// TestSetPartyMarker_WriteNotFoundMeansTheSessionEnded: the store answers one
// ErrNotFound for a foreign Map, a foreign Pin and a gone session. The Map and
// the Pin were just validated, so that leaves the session.
func TestSetPartyMarker_WriteNotFoundMeansTheSessionEnded(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	w.markers.setErr = storage.ErrNotFound
	_, err := w.client(t).SetPartyMarker(context.Background(), markerReq(w.saltmarsh.ID.String(), w.docks.ID.String()))
	wantRefusal(t, "write on a session that ended", err, connect.CodeFailedPrecondition, "no_active_session")

	w = newActionsWorld(t, true)
	w.markers.setErr = errors.New("db down")
	_, err = w.client(t).SetPartyMarker(context.Background(), markerReq(w.saltmarsh.ID.String(), ""))
	wantRefusal(t, "failing write", err, connect.CodeInternal, "")
	if strings.Contains(err.Error(), "db down") {
		t.Errorf("the cause leaked to the client: %v", err)
	}
}

// TestSetPartyMarker_ReadBackFailureAnswersWhatWasWritten: the write succeeded,
// so a failed read-back neither fails the call nor reports the party off the
// map.
func TestSetPartyMarker_ReadBackFailureAnswersWhatWasWritten(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	w.markers.getErr = errors.New("db down")
	resp, err := w.client(t).SetPartyMarker(context.Background(), markerReq(w.vault.ID.String(), w.strongroom.ID.String()))
	if err != nil {
		t.Fatalf("SetPartyMarker with a failed read-back: %v", err)
	}
	m := resp.Msg.GetPartyMarker()
	if m.GetMapId() != w.vault.ID.String() || m.GetMapName() != "The Vault" || m.GetPinId() != w.strongroom.ID.String() || m.GetPinLabel() != "Strongroom" || !m.GetMapGmPrivate() || !m.GetPinHidden() {
		t.Errorf("marker = %+v, want what was just written", m)
	}
	if !strings.Contains(w.logs.String(), "read back failed") {
		t.Errorf("the failed read-back was not logged: %q", w.logs.String())
	}
}

// TestSetPartyMarker_ScopeMismatchRefused: a call scoped to Campaign B never
// moves the party of the Tenant's session of Campaign A.
func TestSetPartyMarker_ScopeMismatchRefused(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	_, err := w.client(t).SetPartyMarker(context.Background(), connect.NewRequest(&managementv1.SetPartyMarkerRequest{
		MapId: w.saltmarsh.ID.String(), CampaignId: w.b.ID.String(),
	}))
	wantRefusal(t, "SetPartyMarker scoped to B", err, connect.CodeFailedPrecondition, "no_active_session")
	if writes := w.markers.allWrites(); len(writes) != 0 {
		t.Errorf("a mismatched scope wrote the marker: %+v", writes)
	}
}

// --- GetSession.party_marker ----------------------------------------------------

// TestGetSession_ReportsThePartyMarker: while live, GetSession carries the
// marker; off the map, on a failed read and when idle it carries none, and the
// Session screen still loads.
func TestGetSession_ReportsThePartyMarker(t *testing.T) {
	t.Parallel()
	get := func(t *testing.T, w *actionsWorld, campaignID string) *managementv1.GetSessionResponse {
		t.Helper()
		resp, err := w.client(t).GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{CampaignId: campaignID}))
		if err != nil {
			t.Fatalf("GetSession: %v", err)
		}
		return resp.Msg
	}
	placed := func(w *actionsWorld) {
		w.markers.marker = storage.PartyMarker{
			MapID: uuid.NullUUID{UUID: w.saltmarsh.ID, Valid: true}, MapName: "Saltmarsh",
			PinID: uuid.NullUUID{UUID: w.docks.ID, Valid: true}, PinLabel: "Docks", PinHidden: true,
		}
	}

	t.Run("placed", func(t *testing.T) {
		t.Parallel()
		w := newActionsWorld(t, true)
		placed(w)
		got := get(t, w, "")
		m := got.GetPartyMarker()
		if !got.GetActive() || m.GetMapId() != w.saltmarsh.ID.String() || m.GetMapName() != "Saltmarsh" || m.GetPinId() != w.docks.ID.String() || m.GetPinLabel() != "Docks" || m.GetMapGmPrivate() || !m.GetPinHidden() {
			t.Errorf("response = %+v, want the live session with the party at the Docks", got)
		}
	})
	t.Run("on a map at no pin", func(t *testing.T) {
		t.Parallel()
		w := newActionsWorld(t, true)
		w.markers.marker = storage.PartyMarker{MapID: uuid.NullUUID{UUID: w.vault.ID, Valid: true}, MapName: "The Vault", MapGMPrivate: true}
		m := get(t, w, "").GetPartyMarker()
		if m.GetMapId() != w.vault.ID.String() || m.GetPinId() != "" || !m.GetMapGmPrivate() {
			t.Errorf("marker = %+v, want the GM-only Vault with an empty pin_id", m)
		}
	})
	t.Run("off the map", func(t *testing.T) {
		t.Parallel()
		w := newActionsWorld(t, true)
		if got := get(t, w, ""); !got.GetActive() || got.GetPartyMarker() != nil {
			t.Errorf("response = %+v, want the live session with no marker", got)
		}
	})
	t.Run("read error", func(t *testing.T) {
		t.Parallel()
		w := newActionsWorld(t, true)
		placed(w)
		w.markers.getErr = errors.New("db down")
		if got := get(t, w, ""); !got.GetActive() || got.GetPartyMarker() != nil {
			t.Errorf("response = %+v, want the live session with the marker omitted", got)
		}
		if !strings.Contains(w.logs.String(), "read party marker failed") {
			t.Errorf("the failed read was not logged: %q", w.logs.String())
		}
	})
	t.Run("idle", func(t *testing.T) {
		t.Parallel()
		w := newActionsWorld(t, false)
		placed(w)
		if got := get(t, w, ""); got.GetActive() || got.GetPartyMarker() != nil {
			t.Errorf("response = %+v, want idle with no marker", got)
		}
		if w.markers.reads != 0 {
			t.Errorf("an idle GetSession read the marker %d times", w.markers.reads)
		}
	})
	t.Run("live in another campaign than the scope", func(t *testing.T) {
		t.Parallel()
		w := newActionsWorld(t, true)
		placed(w)
		if got := get(t, w, w.b.ID.String()); got.GetActive() || got.GetPartyMarker() != nil {
			t.Errorf("response = %+v, want B idle with none of A's marker", got)
		}
	})
	t.Run("store unwired", func(t *testing.T) {
		t.Parallel()
		w := newActionsWorld(t, true)
		w.unwired = true
		if got := get(t, w, ""); !got.GetActive() || got.GetPartyMarker() != nil {
			t.Errorf("response = %+v, want the live session with no marker", got)
		}
	})
}

// --- SpeakRecap -----------------------------------------------------------------

func speakReq(text string) *connect.Request[managementv1.SpeakRecapRequest] {
	return connect.NewRequest(&managementv1.SpeakRecapRequest{Text: text})
}

// TestSpeakRecap_ButlerReadsIt: the trimmed text goes to the Butler of the ctx
// Tenant's live session.
func TestSpeakRecap_ButlerReadsIt(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	if _, err := w.client(t).SpeakRecap(context.Background(), speakReq("\n  Last time, at the docks.  \n")); err != nil {
		t.Fatalf("SpeakRecap: %v", err)
	}
	calls := w.ctl.all()
	if len(calls) != 1 || calls[0].verb != "butler" || calls[0].tenantID != w.tenant || calls[0].text != "Last time, at the docks." {
		t.Errorf("control calls = %+v, want the Butler speaking the trimmed recap for the ctx tenant", calls)
	}
}

// TestSpeakRecap_Refusals: a blank text never reaches the voice loop; a
// voiceless Butler and a Campaign with no Butler are the same butler_voiceless
// refusal; an unconfirmed relay is control_pending.
func TestSpeakRecap_Refusals(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	_, err := w.client(t).SpeakRecap(context.Background(), speakReq("  \n"))
	wantRefusal(t, "blank text", err, connect.CodeInvalidArgument, "")
	if calls := w.ctl.all(); len(calls) != 0 {
		t.Errorf("a blank recap reached the control surface: %+v", calls)
	}

	cases := []struct {
		err    error
		code   connect.Code
		reason string
	}{
		{session.ErrButlerVoiceless, connect.CodeFailedPrecondition, "butler_voiceless"},
		{session.ErrAgentNotInCampaign, connect.CodeFailedPrecondition, "butler_voiceless"},
		{session.ErrNoActiveSession, connect.CodeFailedPrecondition, "no_active_session"},
		{session.ErrControlPending, connect.CodeUnavailable, "control_pending"},
		{session.ErrSplitMode, connect.CodeFailedPrecondition, ""},
		{errors.New("session: decode butler voice: unexpected end of JSON"), connect.CodeInternal, ""},
	}
	for _, tc := range cases {
		w := newActionsWorld(t, true)
		w.ctl.err = tc.err
		const secret = "the-recap-names-the-traitor"
		_, err := w.client(t).SpeakRecap(context.Background(), speakReq(secret))
		wantRefusal(t, tc.err.Error(), err, tc.code, tc.reason)
		w.wantNoLeak(t, tc.err.Error(), err, secret)
	}
}

// TestSpeakRecap_ScopeMismatchRefused: a recap scoped to Campaign B is never
// read into the Tenant's session of Campaign A.
func TestSpeakRecap_ScopeMismatchRefused(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	_, err := w.client(t).SpeakRecap(context.Background(), connect.NewRequest(&managementv1.SpeakRecapRequest{
		Text: "Last time.", CampaignId: w.b.ID.String(),
	}))
	wantRefusal(t, "SpeakRecap scoped to B", err, connect.CodeFailedPrecondition, "no_active_session")
	if calls := w.ctl.all(); len(calls) != 0 {
		t.Errorf("a mismatched scope reached the control surface: %+v", calls)
	}
}

// --- PostRecap ------------------------------------------------------------------

func postReq(text, channelID string) *connect.Request[managementv1.PostRecapRequest] {
	return connect.NewRequest(&managementv1.PostRecapRequest{Text: text, ChannelId: channelID})
}

// TestPostRecap_PostsAndRemembersTheChannel: the trimmed text goes to the
// poster, the answer says how many messages it became, and the channel is
// remembered for the Campaign. No Voice Session is needed.
func TestPostRecap_PostsAndRemembersTheChannel(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, false)
	w.poster.posted = 3
	resp, err := w.client(t).PostRecap(context.Background(), postReq("  Last time, at the docks.\n", "4242"))
	if err != nil {
		t.Fatalf("PostRecap: %v", err)
	}
	if resp.Msg.GetMessages() != 3 {
		t.Errorf("messages = %d, want the poster's 3", resp.Msg.GetMessages())
	}
	posts := w.poster.all()
	if len(posts) != 1 || posts[0].channelID != "4242" || posts[0].text != "Last time, at the docks." {
		t.Errorf("posts = %+v, want the trimmed recap to channel 4242", posts)
	}
	// The poster is told WHO posts: it checks that Discord account against the
	// linked server before anything is sent.
	if len(posts) == 1 && posts[0].userID != "999" {
		t.Errorf("posted on behalf of Discord user %q, want the caller's 999", posts[0].userID)
	}
	if got := w.shares.get(w.a.ID); got != "4242" {
		t.Errorf("remembered channel = %q, want 4242 on the Active Campaign", got)
	}
}

// TestPostRecap_RemembersOnTheScopedCampaign: with a Campaign Scope the channel
// is remembered on the Campaign the request named.
func TestPostRecap_RemembersOnTheScopedCampaign(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	if _, err := w.client(t).PostRecap(context.Background(), connect.NewRequest(&managementv1.PostRecapRequest{
		Text: "Last time.", ChannelId: "77", CampaignId: w.b.ID.String(),
	})); err != nil {
		t.Fatalf("PostRecap: %v", err)
	}
	if w.shares.get(w.b.ID) != "77" || w.shares.get(w.a.ID) != "" {
		t.Errorf("remembered A=%q B=%q, want the scoped B only", w.shares.get(w.a.ID), w.shares.get(w.b.ID))
	}
}

// TestPostRecap_RememberFailureDoesNotFailThePost: the Recap is in the channel,
// so a failed remember is logged only.
func TestPostRecap_RememberFailureDoesNotFailThePost(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, false)
	w.shares.setErr = errPersist
	resp, err := w.client(t).PostRecap(context.Background(), postReq("Last time.", "4242"))
	if err != nil || resp.Msg.GetMessages() != 1 {
		t.Fatalf("PostRecap = %v, %v: want success despite the failed remember", resp, err)
	}
	if !strings.Contains(w.logs.String(), "remember share channel failed") {
		t.Errorf("the failed remember was not logged: %q", w.logs.String())
	}
}

// TestPostRecap_Refusals: each precondition has its reason; a post Discord
// refused outright is discord_post_failed; a post that stopped after its first
// message is discord_post_partial whatever stopped it; and nothing but a
// complete post remembers the channel.
func TestPostRecap_Refusals(t *testing.T) {
	t.Parallel()
	const secret = "the-recap-names-the-traitor"
	cases := []struct {
		name   string
		posted int
		err    error
		code   connect.Code
		reason string
	}{
		{"no bot token", 0, rpc.ErrNoDiscordToken, connect.CodeFailedPrecondition, "bot_token_missing"},
		{"no server linked", 0, rpc.ErrNoGuildLinked, connect.CodeFailedPrecondition, "discord_not_configured"},
		{"channel of another server", 0, rpc.ErrChannelNotLinked, connect.CodeInvalidArgument, "channel_not_linked"},
		{"caller left the linked server", 0, rpc.ErrNotGuildMember, connect.CodePermissionDenied, "not_guild_member"},
		{"discord gave no answer", 0, fmt.Errorf("%w: %w", rpc.ErrDiscordUnreachable, errors.New("dial tcp: connection reset")), connect.CodeUnavailable, "discord_post_failed"},
		{"discord refused", 0, &discordshare.APIError{Op: "post message", Status: http.StatusForbidden}, connect.CodeUnavailable, "discord_post_failed"},
		{"bot not in the server", 0, discordshare.ErrNoAccess, connect.CodeUnavailable, "discord_post_failed"},
		{"fault on this side", 0, errors.New("read deployment config: connection reset"), connect.CodeInternal, ""},
		{"discord refused the third message", 2, &discordshare.APIError{Op: "post message", Status: http.StatusTooManyRequests}, connect.CodeUnavailable, "discord_post_partial"},
		{"connection lost after the first message", 1, fmt.Errorf("%w: %w", rpc.ErrDiscordUnreachable, errors.New("discordshare: POST /channels/messages: connection reset")), connect.CodeUnavailable, "discord_post_partial"},
		{"fault on this side after the first message", 1, errors.New("connection reset"), connect.CodeUnavailable, "discord_post_partial"},
	}
	for _, tc := range cases {
		w := newActionsWorld(t, false)
		w.poster.posted, w.poster.err = tc.posted, tc.err
		_, err := w.client(t).PostRecap(context.Background(), postReq(secret, "4242"))
		wantRefusal(t, tc.name, err, tc.code, tc.reason)
		var ce *connect.Error
		if errors.As(err, &ce) && strings.Contains(ce.Message(), "connection reset") {
			t.Errorf("%s: an internal failure leaked to the client: %q", tc.name, ce.Message())
		}
		w.wantNoLeak(t, tc.name, err, secret)
		if got := w.shares.get(w.a.ID); got != "" {
			t.Errorf("%s: a failed post remembered channel %q", tc.name, got)
		}
	}
}

// TestPostRecap_DiscordOutageIsNotAnInternalError: Discord being unreachable is
// logged as a warning about Discord, not as an error of this server, and the
// log line carries nothing of the Recap.
func TestPostRecap_DiscordOutageIsNotAnInternalError(t *testing.T) {
	t.Parallel()
	const secret = "the-recap-names-the-traitor"
	w := newActionsWorld(t, false)
	w.poster.posted, w.poster.err = 0, fmt.Errorf("%w: %w", rpc.ErrDiscordUnreachable, errors.New("context deadline exceeded"))
	_, err := w.client(t).PostRecap(context.Background(), postReq(secret, "4242"))
	wantRefusal(t, "discord gave no answer", err, connect.CodeUnavailable, "discord_post_failed")
	w.wantNoLeak(t, "discord gave no answer", err, secret)
	logs := w.logs.String()
	if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "Discord could not be reached") {
		t.Errorf("the outage was not logged as a warning about Discord: %q", logs)
	}
	if strings.Contains(logs, "level=ERROR") {
		t.Errorf("a Discord outage was logged as an error of this server: %q", logs)
	}
}

// TestPostRecap_NeedsADiscordAccountInTheLinkedServer: the caller's Discord id
// is what the poster checks against the linked server, so a caller without one
// (no signed-in user, the GLYPHOXA_DEV_MODE operator whose id is no Discord id)
// is refused cleanly with the same reason a non-member gets, and nothing
// reaches the poster.
func TestPostRecap_NeedsADiscordAccountInTheLinkedServer(t *testing.T) {
	t.Parallel()
	const secret = "the-recap-names-the-traitor"
	cases := map[string]func(*actionsWorld){
		"no signed-in user":   func(w *actionsWorld) { w.anonymous = true },
		"no Discord id":       func(w *actionsWorld) { w.caller = &storage.User{} },
		"the dev operator":    func(w *actionsWorld) { w.caller = &storage.User{DiscordUserID: storage.DevOperatorDiscordID} },
		"an id that is no id": func(w *actionsWorld) { w.caller = &storage.User{DiscordUserID: "12/../34"} },
	}
	for name, setup := range cases {
		w := newActionsWorld(t, false)
		setup(w)
		_, err := w.client(t).PostRecap(context.Background(), postReq(secret, "4242"))
		wantRefusal(t, name, err, connect.CodePermissionDenied, "not_guild_member")
		w.wantNoLeak(t, name, err, secret)
		if posts := w.poster.all(); len(posts) != 0 {
			t.Errorf("%s: the poster was reached: %+v", name, posts)
		}
		if got := w.shares.get(w.a.ID); got != "" {
			t.Errorf("%s: a refused post remembered channel %q", name, got)
		}
	}
}

// TestPostRecap_RefusedBeforeDiscord: a blank text and a missing channel never
// reach the poster.
func TestPostRecap_RefusedBeforeDiscord(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, false)
	client := w.client(t)
	_, err := client.PostRecap(context.Background(), postReq("  \n ", "4242"))
	wantRefusal(t, "blank text", err, connect.CodeInvalidArgument, "")
	_, err = client.PostRecap(context.Background(), postReq("Last time.", ""))
	wantRefusal(t, "no channel", err, connect.CodeInvalidArgument, "")
	if posts := w.poster.all(); len(posts) != 0 {
		t.Errorf("the poster was reached: %+v", posts)
	}
}

// --- unwired seams and ListShareChannels ----------------------------------------

// TestTableActions_UnwiredAreUnimplemented: a server without the Table Action
// seams answers CodeUnimplemented for each of the six, never a panic.
func TestTableActions_UnwiredAreUnimplemented(t *testing.T) {
	t.Parallel()
	w := newActionsWorld(t, true)
	w.unwired = true
	client := w.client(t)
	ctx := context.Background()
	calls := map[string]func() error{
		"RollDice": func() error {
			_, err := client.RollDice(ctx, connect.NewRequest(&managementv1.RollDiceRequest{Expression: "2d6"}))
			return err
		},
		"Say":    func() error { _, err := client.Say(ctx, sayReq(w.bart.String(), "hi")); return err },
		"Direct": func() error { _, err := client.Direct(ctx, directReq(w.bart.String(), "note", 1)); return err },
		"SetPartyMarker": func() error {
			_, err := client.SetPartyMarker(ctx, markerReq(w.saltmarsh.ID.String(), ""))
			return err
		},
		"SpeakRecap": func() error { _, err := client.SpeakRecap(ctx, speakReq("Last time.")); return err },
		"PostRecap":  func() error { _, err := client.PostRecap(ctx, postReq("Last time.", "4242")); return err },
	}
	for name, call := range calls {
		wantRefusal(t, name, call(), connect.CodeUnimplemented, "")
	}
}

// TestListShareChannels_WorksWithoutHighlights: the channel list is also what
// PostRecap posts to, so it needs the sharing seam only. Its two preconditions
// carry the reason the web translates on.
func TestListShareChannels_WorksWithoutHighlights(t *testing.T) {
	t.Parallel()
	tenantID, campaignID := uuid.New(), uuid.New()
	serve := func(sharer rpc.HighlightSharer, shares rpc.ShareChannelStore) managementv1connect.SessionServiceClient {
		inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				return next(auth.WithTenant(ctx, tenantID), req)
			}
		})
		// No SetHighlights: this server has no Highlights.
		srv := rpc.NewSessionServer(&fakeSessionManager{}, campaignSessionStore(campaignID), nil, nil)
		srv.SetSharing(sharer, nil, shares)
		mux := http.NewServeMux()
		mux.Handle(srv.Handler(connect.WithInterceptors(inject)))
		httpSrv := httptest.NewServer(mux)
		t.Cleanup(httpSrv.Close)
		return managementv1connect.NewSessionServiceClient(http.DefaultClient, httpSrv.URL, connect.WithProtoJSON())
	}
	list := func(c managementv1connect.SessionServiceClient) (*managementv1.ListShareChannelsResponse, error) {
		resp, err := c.ListShareChannels(context.Background(), connect.NewRequest(&managementv1.ListShareChannelsRequest{}))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}

	shares := newFakeShareStore()
	shares.chans[campaignID] = "20"
	got, err := list(serve(&fakeSharer{channels: []discordshare.Channel{{ID: "10", Name: "general"}, {ID: "20", Name: "recaps"}}}, shares))
	if err != nil {
		t.Fatalf("ListShareChannels without Highlights: %v", err)
	}
	if len(got.GetChannels()) != 2 || got.GetLastShareChannelId() != "20" {
		t.Errorf("response = %+v, want both channels and the remembered one", got)
	}

	_, err = list(serve(&fakeSharer{listErr: rpc.ErrNoDiscordToken}, newFakeShareStore()))
	wantRefusal(t, "no bot token", err, connect.CodeFailedPrecondition, "bot_token_missing")
	_, err = list(serve(&fakeSharer{listErr: rpc.ErrNoGuildLinked}, newFakeShareStore()))
	wantRefusal(t, "no server linked", err, connect.CodeFailedPrecondition, "discord_not_configured")
}

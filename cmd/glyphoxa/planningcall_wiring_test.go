package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/planchat"
	"github.com/MrWong99/Glyphoxa/internal/planvoice"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
)

// The in-process Manager is what managementMounts hands the ChatService as its
// Planning Call control (ADR-0074), through a type assertion: if the Manager's
// method set drifts from the RPC seam, that assertion quietly fails and every
// deployment reports calls unavailable. The claim-plane control deliberately
// does not satisfy it: a split deployment runs no calls.
var _ rpc.PlanningCallControl = (*session.Manager)(nil)

func TestIntentControlRunsNoPlanningCalls(t *testing.T) {
	var ctl sessionControl = (*session.IntentControl)(nil)
	if _, ok := ctl.(rpc.PlanningCallControl); ok {
		t.Fatal("the claim-plane IntentControl satisfies rpc.PlanningCallControl: a split deployment would offer Planning Calls no worker can run")
	}
}

// presenceStub is a sessionControl whose Voice Session and Planning Call reads
// are scripted; every other method is the nil embedded interface's.
type presenceStub struct {
	sessionControl
	sessionLive bool
	sessionErr  error
	call        session.PlanningCall
	hasCall     bool
}

func (s presenceStub) Active(context.Context, uuid.UUID) (storage.VoiceSession, bool, error) {
	return storage.VoiceSession{}, s.sessionLive, s.sessionErr
}

func (s presenceStub) PlanningCallStatus(uuid.UUID) (session.PlanningCall, bool) {
	return s.call, s.hasCall
}

// sessionOnlyStub runs no Planning Calls, like the claim-plane control.
type sessionOnlyStub struct {
	sessionControl
	live bool
}

func (s sessionOnlyStub) Active(context.Context, uuid.UUID) (storage.VoiceSession, bool, error) {
	return storage.VoiceSession{}, s.live, nil
}

func TestVoicePresence(t *testing.T) {
	readErr := errors.New("store down")
	tests := []struct {
		name     string
		ctl      sessionControl
		wantLive bool
		wantErr  error
	}{
		{"nothing running", presenceStub{}, false, nil},
		{"voice session live", presenceStub{sessionLive: true}, true, nil},
		{"planning call connecting", presenceStub{hasCall: true, call: session.PlanningCall{State: session.PlanningStateConnecting}}, true, nil},
		{"planning call live", presenceStub{hasCall: true, call: session.PlanningCall{State: session.PlanningStateLive}}, true, nil},
		{"ended planning call still readable", presenceStub{hasCall: true, call: session.PlanningCall{State: session.PlanningStateEnded}}, false, nil},
		{"session read error is passed on, the call is not consulted", presenceStub{sessionErr: readErr, hasCall: true, call: session.PlanningCall{State: session.PlanningStateLive}}, false, readErr},
		{"control without planning calls, idle", sessionOnlyStub{}, false, nil},
		{"control without planning calls, live", sessionOnlyStub{live: true}, true, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, live, err := newVoicePresence(tt.ctl).Active(context.Background(), uuid.New())
			if live != tt.wantLive || !errors.Is(err, tt.wantErr) {
				t.Errorf("Active = live %v, err %v; want live %v, err %v", live, err, tt.wantLive, tt.wantErr)
			}
		})
	}
}

// campaignsStub answers the runner's one store read.
type campaignsStub struct {
	gotTenant, gotCampaign uuid.UUID
	err                    error
}

func (c *campaignsStub) GetCampaignInTenant(_ context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	c.gotTenant, c.gotCampaign = tenantID, id
	return storage.Campaign{}, c.err
}

// A call whose Campaign cannot be read in its Tenant never reaches the voice
// loop: the runner returns the failure and the Manager ends the call "failed".
func TestPlanningRunner_CampaignOutsideTheTenantNeverRuns(t *testing.T) {
	campaigns := &campaignsStub{err: storage.ErrNotFound}
	run := newPlanningRunner(campaigns, nil, nil, nil, nil)
	spec := session.PlanningSpec{TenantID: uuid.New(), CampaignID: uuid.New(), ThreadID: uuid.New()}

	err := run(context.Background(), wirenpc.Config{}, spec)

	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("runner err = %v, want it to wrap storage.ErrNotFound", err)
	}
	if campaigns.gotTenant != spec.TenantID || campaigns.gotCampaign != spec.CampaignID {
		t.Errorf("campaign read for tenant %s campaign %s, want the call's own %s / %s",
			campaigns.gotTenant, campaigns.gotCampaign, spec.TenantID, spec.CampaignID)
	}
}

// planningGMPredicate is the Game Master of a Planning Call, who alone is heard
// when the call is not open to all: the verdict it is given, with the empty (unattributed) speaker refused before
// the verdict is asked. Dev mode admits everyone, as the Butler's gate does.
func TestPlanningGMPredicate(t *testing.T) {
	tenantA, tenantB := uuid.New(), uuid.New()
	asked := 0
	isOperator := func(tenantID uuid.UUID, id string) bool {
		asked++
		return tenantID == tenantA && id == "111"
	}

	gate := planningGMPredicate(false, isOperator)
	if !gate(tenantA, "111") {
		t.Error("the Tenant's operator is not admitted")
	}
	if gate(tenantB, "111") || gate(tenantA, "999") {
		t.Error("somebody the verdict refuses is admitted")
	}
	asked = 0
	permissive := planningGMPredicate(false, func(uuid.UUID, string) bool { asked++; return true })
	if permissive(tenantA, "") || asked != 0 {
		t.Errorf("the empty speaker: admitted or the verdict was asked %d time(s); want refused unasked", asked)
	}

	dev := planningGMPredicate(true, isOperator)
	if !dev(tenantB, "999") || !dev(tenantA, "glyphoxa-dev-operator") {
		t.Error("dev mode does not admit every speaker")
	}
}

// The composition root gives a Planning Call the bound-only verdict
// (IsOperatorOfTenant: the Tenant's operator, no Platform Admin override) and
// leaves the Butler's gate of a Voice Session and the slash-command Gate on the
// per-Tenant GM verdict they had (IsGMInTenant).
func TestBuildVoiceDeps_PlanningCallsGetTheBoundOnlyVerdict(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	s := string(src)
	body := s[strings.Index(s, "func buildVoiceDeps("):]
	body = body[:strings.Index(body, "\n}\n")]
	for _, want := range []string{
		"deps.PlanningSpeakerForTenant = planningGMPredicate(dev, gmID.IsOperatorOfTenant)",
		"return discordUserID != \"\" && gmID.IsGMInTenant(tenantID, discordUserID)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("buildVoiceDeps no longer contains %q", want)
		}
	}
	if n := strings.Count(s, "IsOperatorOfTenant"); n != 1 {
		t.Errorf("main.go mentions IsOperatorOfTenant %d times, want 1: only Planning Calls read the bound-only verdict", n)
	}
	if n := strings.Count(s, "presence.NewGate(gmID, "); n != 2 {
		t.Errorf("main.go builds the slash-command Gate over gmID %d times, want 2 (worker and web boot)", n)
	}
}

// The runner hands the Manager the reader behind the call's "thinking"
// activity as soon as it has built the Butler's brain, before the voice loop
// runs. Here the loop refuses to run (the config names no speaker predicate),
// which is all this test needs of it.
func TestPlanningRunner_HandsOverTheBrainsThinkingReader(t *testing.T) {
	run := newPlanningRunner(&campaignsStub{}, nil, nil, &planchat.Engine{}, nil)
	var readers []func() bool
	spec := session.PlanningSpec{
		TenantID: uuid.New(), CampaignID: uuid.New(), ThreadID: uuid.New(),
		SetThinking: func(thinking func() bool) { readers = append(readers, thinking) },
	}

	if err := run(context.Background(), wirenpc.Config{}, spec); err == nil {
		t.Fatal("the voice loop ran without a speaker predicate")
	}
	if len(readers) != 1 || readers[0] == nil {
		t.Fatalf("SetThinking calls = %d, want one with the brain's reader", len(readers))
	}
	if readers[0]() {
		t.Error("a brain that has heard nothing reports thinking")
	}
}

// The Brain is built from the Manager's spec field by field: the call's ids,
// whether it is open to all, the Game Master predicate (for an open call too:
// it decides which exchanges may use the Scene tools), the spend meter and the
// way to end the call.
func TestPlanningBrainConfig(t *testing.T) {
	ended := ""
	spec := session.PlanningSpec{
		TenantID: uuid.New(), CampaignID: uuid.New(), ThreadID: uuid.New(),
		OpenToAll: true,
		IsGM:      func(id string) bool { return id == "111" },
		End:       func(reason string) { ended = reason },
	}
	campaign := storage.Campaign{ID: spec.CampaignID, Language: "de"}
	engine := &planchat.Engine{}

	cfg := planningBrainConfig(spec, campaign, engine, nil)

	if cfg.Engine != planvoice.Exchanger(engine) || cfg.TenantID != spec.TenantID || cfg.ThreadID != spec.ThreadID ||
		cfg.Campaign.ID != campaign.ID || cfg.Campaign.Language != "de" || !cfg.OpenToAll {
		t.Errorf("brain config = %+v, want the spec's engine, ids, campaign and open flag", cfg)
	}
	if cfg.IsGM == nil || !cfg.IsGM("111") || cfg.IsGM("999") {
		t.Error("the brain's GM predicate is not the spec's")
	}
	if cfg.Usage != nil {
		t.Errorf("brain usage sink = %v, want a true nil for a call without a meter", cfg.Usage)
	}
	if cfg.End("allowance_exhausted"); ended != "allowance_exhausted" {
		t.Error("the brain's End is not the spec's")
	}

	spec.OpenToAll, spec.IsGM = false, nil
	if cfg := planningBrainConfig(spec, campaign, engine, nil); cfg.OpenToAll || cfg.IsGM != nil {
		t.Errorf("brain config of a call without a predicate = open %v, predicate set %v; want neither", cfg.OpenToAll, cfg.IsGM != nil)
	}
}

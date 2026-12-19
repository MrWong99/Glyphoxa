package main

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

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

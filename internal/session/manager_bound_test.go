package session_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// BoundCampaign reports the Campaign of the SAME active entry Stop acts on
// (#692): nothing while idle, the session's Campaign while live, and still
// that Campaign while the session winds down (Active already false).
func TestManager_BoundCampaign(t *testing.T) {
	mstore := newFakeStore()
	closeGate := make(chan struct{})
	mstore.closeGate = closeGate // hold the end window open
	runner := newBlockingRunner()
	mgr := newManager(t, mstore, runner.run, true)
	tenantID, campaignID := uuid.New(), uuid.New()

	if _, ok, err := mgr.BoundCampaign(context.Background(), tenantID); err != nil || ok {
		t.Fatalf("idle BoundCampaign ok=%v err=%v, want false, nil", ok, err)
	}

	if _, err := mgr.Start(context.Background(), tenantID, campaignID, ""); err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-runner.started
	if got, ok, err := mgr.BoundCampaign(context.Background(), tenantID); err != nil || !ok || got != campaignID {
		t.Fatalf("live BoundCampaign = %v, %v, %v; want %v, true, nil", got, ok, err, campaignID)
	}
	if _, ok, _ := mgr.BoundCampaign(context.Background(), uuid.New()); ok {
		t.Fatal("BoundCampaign of another Tenant = true, want false")
	}

	go func() { _, _ = mgr.Stop(context.Background(), tenantID) }()
	waitFor(t, time.Second, func() bool { return mgr.Finalizing(tenantID) })
	if got, ok, err := mgr.BoundCampaign(context.Background(), tenantID); err != nil || !ok || got != campaignID {
		t.Fatalf("ending BoundCampaign = %v, %v, %v; want %v, true, nil", got, ok, err, campaignID)
	}
	close(closeGate)
}

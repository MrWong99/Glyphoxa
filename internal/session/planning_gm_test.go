package session_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// operatorBindings is a Tenant-operator binding source a test rewrites: what
// the tenant and users tables are to the real one. A suspended operator is a
// binding that is no longer listed.
type operatorBindings struct {
	mu   sync.Mutex
	rows []storage.TenantOperatorBinding
}

func (o *operatorBindings) ListTenantOperatorBindings(context.Context) ([]storage.TenantOperatorBinding, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]storage.TenantOperatorBinding(nil), o.rows...), nil
}

func (o *operatorBindings) set(rows ...storage.TenantOperatorBinding) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rows = rows
}

// TestPlanningCall_HeardIsTheTenantsOperator composes the Manager with a real
// auth.GMIdentity, wired the way the composition root wires it: a GM-only
// Planning Call hears the operator of its own Tenant and nobody else. A
// Platform Admin sitting in a foreign Tenant's channel is not heard there,
// although the Butler's gate of a Voice Session in that same Tenant would
// admit them; they are heard in the Tenant they operate. An operator who is
// suspended while the call runs goes deaf once the identity snapshot reloads.
func TestPlanningCall_HeardIsTheTenantsOperator(t *testing.T) {
	const (
		operator = "190000000000000011" // operates tenantA, no Platform Admin
		admin    = "190000000000000012" // Platform Admin, operates tenantB
		stranger = "190000000000000013"
	)
	tenantA, tenantB := uuid.New(), uuid.New()
	source := &operatorBindings{}
	source.set(
		storage.TenantOperatorBinding{TenantID: tenantA, DiscordUserID: operator},
		storage.TenantOperatorBinding{TenantID: tenantB, DiscordUserID: admin},
	)
	gmID := auth.NewGMIdentity(source, auth.ParseOperatorAllowlist(admin), nil)
	if err := gmID.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	calls := newCallRunner()
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{
		MaxSessions: 2,
		PlanningSpeakerForTenant: func(tenantID uuid.UUID, discordUserID string) bool {
			return gmID.IsOperatorOfTenant(tenantID, discordUserID)
		},
		GMSpeakerForTenant: func(tenantID uuid.UUID, discordUserID string) bool {
			return gmID.IsGMInTenant(tenantID, discordUserID)
		},
	})

	startGMOnly := func(tenantID uuid.UUID) func(string) bool {
		t.Helper()
		before := calls.runCount()
		if _, err := mgr.StartPlanningCall(context.Background(), tenantID, uuid.New(), "",
			session.PlanningOptions{ThreadID: uuid.New()}); err != nil {
			t.Fatalf("StartPlanningCall: %v", err)
		}
		for deadline := time.Now().Add(2 * time.Second); calls.runCount() == before; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("planning runner never started")
			}
		}
		heard := calls.cfg().GMSpeaker
		if heard == nil {
			t.Fatal("cfg.GMSpeaker is nil: everyone in the channel would be heard")
		}
		return heard
	}

	inA := startGMOnly(tenantA)
	if !inA(operator) {
		t.Error("the Tenant's operator is not heard in their own call")
	}
	if inA(admin) {
		t.Error("a Platform Admin is heard in a foreign Tenant's GM-only call")
	}
	if !gmID.IsGMInTenant(tenantA, admin) {
		t.Error("the Platform Admin is no GM in that Tenant any more: the Voice Session gate must not have narrowed")
	}
	if inA(stranger) || inA("") {
		t.Error("somebody who is not the Tenant's operator is heard")
	}

	inB := startGMOnly(tenantB)
	if !inB(admin) {
		t.Error("a Platform Admin is not heard in the call of the Tenant they operate")
	}
	if inB(operator) {
		t.Error("another Tenant's operator is heard")
	}

	// Suspended: the binding source no longer lists the operator. The call keeps
	// the predicate it was started with, and that follows the snapshot.
	source.set(storage.TenantOperatorBinding{TenantID: tenantB, DiscordUserID: admin})
	if !inA(operator) {
		t.Error("the operator went deaf before the snapshot reloaded")
	}
	if err := gmID.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if inA(operator) {
		t.Error("a suspended operator is still heard after the snapshot reloaded")
	}
	if !inB(admin) {
		t.Error("the reload made the other Tenant's operator deaf")
	}
}

// TestStart_VoiceSessionKeepsTheButlerGate pins what the Planning Call's own
// predicate did not touch: a Voice Session's Butler gate is still the
// per-Tenant GM verdict (Deps.GMSpeakerForTenant), and the call's narrower
// predicate is never asked for it.
func TestStart_VoiceSessionKeepsTheButlerGate(t *testing.T) {
	runner := newBlockingRunner()
	butlerGate, callGate := &gmGateSpy{}, &gmGateSpy{}
	mgr := newManagerDeps(t, newFakeStore(), runner.run, true, session.Deps{
		GMSpeakerForTenant:       butlerGate.isGM,
		PlanningSpeakerForTenant: func(uuid.UUID, string) bool { callGate.isGM(uuid.Nil, ""); return false },
	})

	tenantID := uuid.New()
	if _, err := mgr.Start(context.Background(), tenantID, uuid.New(), ""); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _, _ = mgr.Stop(context.Background(), tenantID) })
	select {
	case <-runner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("loop runner never started")
	}

	gate := runner.cfg().GMSpeaker
	if gate == nil || !gate(planningTestGM) {
		t.Fatal("the Voice Session's Butler gate does not admit the GM the per-Tenant verdict admits")
	}
	if asked := butlerGate.questions(); len(asked) != 1 || asked[0].tenantID != tenantID {
		t.Errorf("Butler gate questions = %+v, want one for the session's Tenant", asked)
	}
	if asked := callGate.questions(); len(asked) != 0 {
		t.Errorf("the Planning Call predicate was asked %d time(s) by a Voice Session, want 0", len(asked))
	}
}

// TestPlanningCall_OpenCallGMIsTheTenantsOperator: in a call open to all
// everyone is heard, and the predicate the Butler's brain gets for "who of
// them is the Game Master" (it decides whether an exchange may use the Scene
// tools) is the same bound-only one. A Platform Admin talking in a foreign
// Tenant's open call is heard like everyone else and is not its GM.
func TestPlanningCall_OpenCallGMIsTheTenantsOperator(t *testing.T) {
	const (
		operator = "190000000000000011"
		admin    = "190000000000000012"
	)
	tenantA := uuid.New()
	source := &operatorBindings{}
	source.set(storage.TenantOperatorBinding{TenantID: tenantA, DiscordUserID: operator})
	gmID := auth.NewGMIdentity(source, auth.ParseOperatorAllowlist(admin), nil)
	if err := gmID.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	calls := newCallRunner()
	mgr := planningManager(t, newFakeStore(), calls, session.Deps{
		PlanningSpeakerForTenant: func(tenantID uuid.UUID, discordUserID string) bool {
			return gmID.IsOperatorOfTenant(tenantID, discordUserID)
		},
	})
	startCall(t, mgr, calls, tenantA, uuid.New())

	heard, isGM := calls.cfg().GMSpeaker, calls.spec().IsGM
	if heard == nil || isGM == nil {
		t.Fatal("the open call's runner got no speaker predicate or no GM predicate")
	}
	if !heard(operator) || !heard(admin) {
		t.Error("somebody in the channel is not heard in a call open to all")
	}
	if !isGM(operator) {
		t.Error("the Tenant's operator is not the GM of their own open call")
	}
	if isGM(admin) {
		t.Error("a Platform Admin is the GM of a foreign Tenant's open call")
	}
	if isGM("") {
		t.Error("the unattributed speaker is the GM")
	}
}

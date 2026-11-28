package main

import (
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/appearance"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/jobs"
	"github.com/MrWong99/Glyphoxa/internal/journal"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/presence"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// Both control surfaces the web tier can be handed must carry the Stand-in
// switch (ADR-0066): the in-process Manager in `all` Mode and the claim-plane
// IntentControl in a split deployment.
var (
	_ sessionControl = (*session.Manager)(nil)
	_ sessionControl = (*session.IntentControl)(nil)
)

// unbackedVoiceDeps builds the shared deps set over a Store with no database:
// every collaborator is constructed, none is exercised.
func unbackedVoiceDeps(clients *presence.Clients) (*storage.Store, voiceDeps) {
	store := storage.New(nil)
	log := slog.New(slog.DiscardHandler)
	vd := buildVoiceDeps(store, nil, observe.NewPrometheusRecorder(), log, nil, auth.AdmissionAllowlist,
		voiceevent.NewBus(), session.NewRegistry(), nil, clients, nil, false, llmbuild.DeploymentDefault{})
	return store, vd
}

func commandPaths(cmds []presence.Command) map[string]bool {
	paths := make(map[string]bool, len(cmds))
	for _, c := range cmds {
		paths[c.Path] = true
	}
	return paths
}

// TestStandInCommand_RegisteredOnBothCommandSurfaces pins /standin on the fleet
// worker's surface AND on the `all` Mode one. The two lists are written out
// separately, so a command added to one is silently missing from the other
// deployment shape.
func TestStandInCommand_RegisteredOnBothCommandSurfaces(t *testing.T) {
	store, vd := unbackedVoiceDeps(nil)
	log := slog.New(slog.DiscardHandler)
	mgr := vd.newManager(store, nil, wirenpc.Config{}, nil, log, false, vd.deps)
	intentControl := session.NewIntentControl(store, log, session.IntentControlConfig{})

	surfaces := map[string][]presence.Command{
		"voice worker": voiceWorkerCommands(mgr, store, intentControl, vd.recapEngine),
		"all mode":     allModeCommands(mgr, store, vd.recapEngine),
	}
	for name, cmds := range surfaces {
		paths := commandPaths(cmds)
		for _, want := range []string{"standin", "say", "direct"} {
			if !paths[want] {
				t.Errorf("%s command surface has no /%s; got %v", name, want, paths)
			}
		}
	}
	if w, a := len(surfaces["voice worker"]), len(surfaces["all mode"]); w != a {
		t.Errorf("voice worker registers %d commands, all mode %d; the two surfaces must match", w, a)
	}
}

type recordingRegistrar map[string]jobs.HandlerFunc

func (r recordingRegistrar) Register(kind string, h jobs.HandlerFunc) { r[kind] = h }

// TestWebJobHandlers_RegisterTheSessionJournal pins the consumer side of the
// end-of-session enqueue: without a handler for journal.JobKind the Manager
// keeps scheduling jobs nothing ever claims.
func TestWebJobHandlers_RegisterTheSessionJournal(t *testing.T) {
	store := storage.New(nil)
	log := slog.New(slog.DiscardHandler)
	metrics := observe.NewPrometheusRecorder()
	offSession := newOffSessionMetering(auth.AdmissionAllowlist, store, log)
	assistEngine := newAssistEngine(store, nil, offSession, metrics, log, nil, llmbuild.DeploymentDefault{})

	got := recordingRegistrar{}
	registerWebJobHandlers(got, store, nil, nil, nil, offSession, metrics, assistEngine, log)

	for _, kind := range []string{journal.JobKind, appearance.JobKindIndexSession} {
		if got[kind] == nil {
			t.Errorf("no handler registered for job kind %q", kind)
		}
	}
}

// TestBuildVoiceDeps_StandInWiring pins the Stand-in seams of the shared deps
// set. The notifier is the one that depends on the Mode: with no standing
// Discord clients it must be a TRUE nil, so the Manager refuses an activation
// rather than letting a Stand-in speak unannounced.
func TestBuildVoiceDeps_StandInWiring(t *testing.T) {
	_, vd := unbackedVoiceDeps(nil)
	deps := vd.deps
	if deps.StandInNotice != nil {
		t.Errorf("StandInNotice = %#v with no Discord clients, want a true nil interface", deps.StandInNotice)
	}
	if deps.StandIns == nil {
		t.Error("StandIns is nil; the Stand-in track has no storage")
	}
	if deps.StandInFacts == nil {
		t.Error("StandInFacts is nil; a Stand-in would speak without its profile")
	}
	if deps.Journals == nil {
		t.Error("Journals is nil; no Session Journal is scheduled at session end")
	}

	clients := presence.NewClients(storage.New(nil), nil, nil, "", slog.New(slog.DiscardHandler))
	t.Cleanup(clients.Close)
	if _, vd := unbackedVoiceDeps(clients); vd.deps.StandInNotice == nil {
		t.Error("StandInNotice is nil although Discord clients are wired; no Stand-in could be switched on")
	}
}

func TestNewStandInNotifier_NilClientsIsATrueNil(t *testing.T) {
	if n := newStandInNotifier(nil); n != nil {
		t.Errorf("newStandInNotifier(nil) = %#v, want a true nil interface", n)
	}
}

// TestVoiceDepsNewManager_BindsTheStandInCampaignLookup pins the late binding
// between the facts recaller (built before the Manager) and the Manager's live
// Stand-in set: before a Manager exists nothing resolves, afterwards the lookup
// is the Manager's own.
func TestVoiceDepsNewManager_BindsTheStandInCampaignLookup(t *testing.T) {
	store, vd := unbackedVoiceDeps(nil)
	if vd.standInCampaigns.bound() {
		t.Fatal("Stand-in campaign lookup is bound before any Manager exists")
	}
	if _, ok := vd.standInCampaigns.campaignOf(uuid.New()); ok {
		t.Error("an unbound lookup resolved a Campaign; it must fail closed")
	}
	mgr := vd.newManager(store, nil, wirenpc.Config{}, nil, slog.New(slog.DiscardHandler), false, vd.deps)
	if mgr == nil || !vd.standInCampaigns.bound() {
		t.Fatal("newManager did not bind the Stand-in campaign lookup to the Manager")
	}
	if _, ok := vd.standInCampaigns.campaignOf(uuid.New()); ok {
		t.Error("a Character with no live Stand-in resolved a Campaign")
	}
}

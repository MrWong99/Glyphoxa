package main

import (
	"log/slog"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/appearance"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/jobs"
	"github.com/MrWong99/Glyphoxa/internal/journal"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/presence"
	"github.com/MrWong99/Glyphoxa/internal/recall"
	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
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
		"voice worker": voiceWorkerCommands(mgr, store, intentControl, vd.recapEngine, "", recording.DefaultTTL),
		"all mode":     allModeCommands(mgr, store, vd.recapEngine, "", recording.DefaultTTL),
	}
	for name, cmds := range surfaces {
		paths := commandPaths(cmds)
		for _, want := range []string{"standin", "say", "direct", "scene", "record start", "record stop", "record status"} {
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
	if deps.RecordingTTL <= 0 {
		t.Errorf("RecordingTTL = %v, want positive default", deps.RecordingTTL)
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

// TestStandInNoticeMessage_PingsNobody pins the mentions rail of every Stand-in
// notice: the text carries a Character name a player chose, so a Character
// called "@everyone" must stay a name.
func TestStandInNoticeMessage_PingsNobody(t *testing.T) {
	msg := standInNoticeMessage("**@everyone** is voiced by an AI stand-in")
	if msg.Content != "**@everyone** is voiced by an AI stand-in" {
		t.Errorf("content = %q, want the notice text unchanged", msg.Content)
	}
	if msg.AllowedMentions == nil {
		t.Fatal("AllowedMentions is nil: Discord then parses every mention in the text")
	}
	if !reflect.DeepEqual(msg.AllowedMentions, wirenpc.NoMentions()) {
		t.Errorf("AllowedMentions = %+v, want none allowed", msg.AllowedMentions)
	}
	if am := msg.AllowedMentions; len(am.Parse) != 0 || len(am.Users) != 0 || len(am.Roles) != 0 || am.RepliedUser {
		t.Errorf("AllowedMentions = %+v allows a mention", am)
	}
}

// TestWithMemoryRecall_WiresTheStandInsMemoryToo pins the seam both boot paths
// share: the recaller that gives the Agents their memory also gives each
// Stand-in its own player's. Without the second half a Stand-in in a deployment
// with recall on answers knowing nothing its player ever said, silently.
func TestWithMemoryRecall_WiresTheStandInsMemoryToo(t *testing.T) {
	recaller := recall.New(nil, storage.New(nil), session.NewRegistry(), voiceevent.NewBus(),
		observe.NewPrometheusRecorder(), slog.New(slog.DiscardHandler), recall.Config{})
	t.Cleanup(recaller.Close)

	var deps session.Deps
	withMemoryRecall(&deps, recaller)
	if deps.Memory == nil {
		t.Error("Memory is nil; the Agents recall nothing")
	}
	if deps.StandInMemory == nil {
		t.Fatal("StandInMemory is nil; a Stand-in recalls nothing its player said")
	}
	if deps.StandInMemory("900000000000000001") == nil {
		t.Error("StandInMemory returned no recaller for a bound player")
	}
	if deps.StandInMemory("") != nil {
		t.Error("StandInMemory returned a recaller for a Character bound to nobody")
	}
}

// In `open` Admission Mode the voice session start is bound by the Platform
// Spend Ceiling too (#685): the Manager's allowance gate is the off-session
// seam's own PlanAllowance, carrying the one shared ceiling instance.
func TestBuildVoiceDeps_OpenModeSessionStartSharesTheCeiling(t *testing.T) {
	t.Setenv("GLYPHOXA_PLATFORM_SPEND_CEILING_USD", "")
	store := storage.New(nil)
	vd := buildVoiceDeps(store, nil, observe.NewPrometheusRecorder(), slog.New(slog.DiscardHandler), nil, auth.AdmissionOpen,
		voiceevent.NewBus(), session.NewRegistry(), nil, nil, nil, false, llmbuild.DeploymentDefault{})

	got, ok := vd.deps.Allowance.(spend.PlanAllowance)
	if !ok || got.Ceiling == nil {
		t.Fatalf("session start allowance = %#v, want a spend.PlanAllowance with a ceiling", vd.deps.Allowance)
	}
	seam, _ := vd.offSession.Allowance().(spend.PlanAllowance)
	if got.Ceiling != seam.Ceiling {
		t.Error("session start and off-session calls must share ONE ceiling instance (one cache)")
	}
}

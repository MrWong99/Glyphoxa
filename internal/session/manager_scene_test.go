package session_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// fakeScenes is the Scene read the live switch loads from (ADR-0072).
type fakeScenes struct {
	mu     sync.Mutex
	scenes map[uuid.UUID]storage.Scene
}

func (f *fakeScenes) GetScene(_ context.Context, campaignID, id uuid.UUID) (storage.Scene, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sc, ok := f.scenes[id]
	if !ok || sc.CampaignID != campaignID {
		return storage.Scene{}, storage.ErrNotFound
	}
	return sc, nil
}

func (f *fakeScenes) put(sc storage.Scene) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scenes[sc.ID] = sc
}

type sceneFixture struct {
	mgr                     *session.Manager
	bus                     *voiceevent.Bus
	scenes                  *fakeScenes
	tenantID, campaignID    uuid.UUID
	butler, bart, greta, oz storage.Agent
	store                   *fakeStore
}

// setAgents replaces the roster ListAgents returns.
func (f *sceneFixture) setAgents(agents []storage.Agent) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.agents = agents
}

// sceneManager starts a session over a Butler and three Character NPCs.
func sceneManager(t *testing.T) *sceneFixture {
	t.Helper()
	store := newFakeStore()
	f := &sceneFixture{
		store:  store,
		butler: storage.Agent{ID: uuid.New(), Role: storage.AgentRoleButler, Name: "Glyphoxa"},
		bart:   storage.Agent{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Bart"},
		greta:  storage.Agent{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Greta"},
		oz:     storage.Agent{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Oz"},
		scenes: &fakeScenes{scenes: map[uuid.UUID]storage.Scene{}},
		bus:    voiceevent.NewBus(),
	}
	store.agents = []storage.Agent{f.butler, f.bart, f.greta, f.oz}
	f.mgr = session.NewManager(store, reRunnableRunner,
		wirenpc.Config{Token: "test-token", Bus: f.bus}, nil, slog.New(slog.DiscardHandler), true,
		session.Deps{Scenes: f.scenes})
	f.tenantID, f.campaignID = startMuteSession(t, f.mgr)
	return f
}

func (f *sceneFixture) scene(name, note string, members ...storage.Agent) storage.Scene {
	sc := storage.Scene{ID: uuid.New(), CampaignID: f.campaignID, Name: name, Note: note, AgentIDs: []uuid.UUID{}}
	for _, a := range members {
		sc.AgentIDs = append(sc.AgentIDs, a.ID)
	}
	f.scenes.put(sc)
	return sc
}

// TestSetScene_OffSceneNPCsReadAsMutedButAreNotInTheMuteSet: with a Scene
// active, exactly its NPCs answer. The off-scene ones read muted through the
// MuteView the voice loop consults, the Butler never does, and the manual
// mute set is untouched.
func TestSetScene_OffSceneNPCsReadAsMutedButAreNotInTheMuteSet(t *testing.T) {
	f := sceneManager(t)
	ctx := context.Background()
	pub := f.scene("The pub", "Loud.", f.bart)

	st, err := f.mgr.SetScene(ctx, f.tenantID, pub.ID.String())
	if err != nil {
		t.Fatalf("SetScene: %v", err)
	}
	if st.Active == nil || st.Active.ID != pub.ID.String() || st.Active.Name != "The pub" || st.Active.Note != "Loud." {
		t.Fatalf("active = %+v", st.Active)
	}
	if got := st.Active.AgentIDs(); len(got) != 1 || got[0] != f.bart.ID.String() {
		t.Fatalf("present = %v", got)
	}
	wantOff := agentIDsSorted(f.greta, f.oz)
	if !equalStrings(st.OffAgentIDs, wantOff) {
		t.Fatalf("off = %v, want %v", st.OffAgentIDs, wantOff)
	}
	if f.mgr.Muted(f.bart.ID.String()) || !f.mgr.Muted(f.greta.ID.String()) || !f.mgr.Muted(f.oz.ID.String()) {
		t.Fatal("MuteView must read off-scene NPCs as muted and members as not")
	}
	if f.mgr.Muted(f.butler.ID.String()) {
		t.Fatal("the Butler is never off scene")
	}
	if got := f.mgr.MutedAgentIDs(f.tenantID); len(got) != 0 {
		t.Fatalf("MutedAgentIDs = %v, want the manual mute set only (empty)", got)
	}
	if got, known := f.mgr.Scene(f.tenantID); !known || got.Active == nil || !equalStrings(got.OffAgentIDs, wantOff) {
		t.Fatalf("Scene read = %+v", got)
	}

	// Ending the Scene: every NPC present again.
	st, err = f.mgr.SetScene(ctx, f.tenantID, "")
	if err != nil || st.Active != nil || len(st.OffAgentIDs) != 0 {
		t.Fatalf("clear = %+v, %v", st, err)
	}
	if f.mgr.Muted(f.greta.ID.String()) {
		t.Fatal("cleared Scene still reads Greta muted")
	}
}

// TestSetScene_ManualMuteIsASeparateLayer: a switch never changes the manual
// mute set, and an NPC can be both muted and off scene.
func TestSetScene_ManualMuteIsASeparateLayer(t *testing.T) {
	f := sceneManager(t)
	ctx := context.Background()
	if _, err := f.mgr.SetAgentMute(ctx, f.tenantID, f.greta.ID.String(), true); err != nil {
		t.Fatalf("mute: %v", err)
	}
	if _, err := f.mgr.SetAgentMute(ctx, f.tenantID, f.bart.ID.String(), true); err != nil {
		t.Fatalf("mute: %v", err)
	}
	pub := f.scene("Pub", "", f.bart)
	if _, err := f.mgr.SetScene(ctx, f.tenantID, pub.ID.String()); err != nil {
		t.Fatalf("SetScene: %v", err)
	}
	if !f.mgr.Muted(f.bart.ID.String()) {
		t.Fatal("a manually muted member stays muted")
	}
	if _, err := f.mgr.SetScene(ctx, f.tenantID, ""); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if !f.mgr.Muted(f.greta.ID.String()) {
		t.Fatal("ending the Scene must not unmute a manual mute")
	}
	if got := f.mgr.MutedAgentIDs(f.tenantID); !equalStrings(got, agentIDsSorted(f.bart, f.greta)) {
		t.Fatalf("manual mute set changed: %v", got)
	}
}

// TestSetScene_SnapshotSurvivesEditAndDelete: the live Scene is a snapshot
// taken at the switch.
func TestSetScene_SnapshotSurvivesEditAndDelete(t *testing.T) {
	f := sceneManager(t)
	ctx := context.Background()
	pub := f.scene("Pub", "", f.bart)
	if _, err := f.mgr.SetScene(ctx, f.tenantID, pub.ID.String()); err != nil {
		t.Fatalf("SetScene: %v", err)
	}
	pub.Name, pub.AgentIDs = "Renamed", []uuid.UUID{f.greta.ID}
	f.scenes.put(pub)
	got, _ := f.mgr.Scene(f.tenantID)
	if got.Active.Name != "Pub" || f.mgr.Muted(f.bart.ID.String()) || !f.mgr.Muted(f.greta.ID.String()) {
		t.Fatalf("snapshot followed the edit: %+v", got.Active)
	}
}

// TestSetScene_Refusals: unknown or foreign Scene is ErrSceneNotFound; idle is
// ErrNoActiveSession.
func TestSetScene_Refusals(t *testing.T) {
	f := sceneManager(t)
	ctx := context.Background()
	foreign := storage.Scene{ID: uuid.New(), CampaignID: uuid.New(), Name: "Elsewhere"}
	f.scenes.put(foreign)
	for _, id := range []string{uuid.NewString(), foreign.ID.String(), "not-a-uuid"} {
		if _, err := f.mgr.SetScene(ctx, f.tenantID, id); !errors.Is(err, session.ErrSceneNotFound) {
			t.Fatalf("SetScene(%q) = %v, want ErrSceneNotFound", id, err)
		}
	}
	if _, err := f.mgr.SetScene(ctx, uuid.New(), ""); !errors.Is(err, session.ErrNoActiveSession) {
		t.Fatalf("idle tenant: %v", err)
	}
}

// TestSetScene_PublishesSceneChangedNotMuteChanged: the switch publishes one
// SceneChanged after the write, and no MuteChanged for the scene layer.
func TestSetScene_PublishesSceneChangedNotMuteChanged(t *testing.T) {
	f := sceneManager(t)
	var mu sync.Mutex
	var scenes []voiceevent.SceneChanged
	var mutes int
	t.Cleanup(voiceevent.On(f.bus, func(e voiceevent.SceneChanged) {
		// The write precedes the event: the view already reflects it.
		if len(e.OffAgentIDs) > 0 && !f.mgr.Muted(e.OffAgentIDs[0]) {
			t.Error("SceneChanged published before the snapshot was written")
		}
		mu.Lock()
		scenes = append(scenes, e)
		mu.Unlock()
	}))
	t.Cleanup(voiceevent.On(f.bus, func(voiceevent.MuteChanged) { mu.Lock(); mutes++; mu.Unlock() }))

	pub := f.scene("Pub", "", f.bart)
	if _, err := f.mgr.SetScene(context.Background(), f.tenantID, pub.ID.String()); err != nil {
		t.Fatalf("SetScene: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(scenes) != 1 || mutes != 0 {
		t.Fatalf("scene events = %d, mute events = %d", len(scenes), mutes)
	}
	e := scenes[0]
	if e.SceneID != pub.ID.String() || e.Name != "Pub" || !equalStrings(e.AgentIDs, []string{f.bart.ID.String()}) ||
		!equalStrings(e.OffAgentIDs, agentIDsSorted(f.greta, f.oz)) {
		t.Fatalf("event = %+v", e)
	}
}

// TestSetScene_NamesOnlyTheNewlyOffSceneNPCs: the event carries the whole
// off set for the roster and the web, and beside it only the NPCs this switch
// took off scene, so a floor cut never reaches one that already was.
func TestSetScene_NamesOnlyTheNewlyOffSceneNPCs(t *testing.T) {
	f := sceneManager(t)
	var mu sync.Mutex
	var events []voiceevent.SceneChanged
	t.Cleanup(voiceevent.On(f.bus, func(e voiceevent.SceneChanged) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}))
	ctx := context.Background()
	pub := f.scene("Pub", "", f.bart)
	shop := f.scene("Shop", "", f.greta)
	for _, id := range []string{pub.ID.String(), shop.ID.String(), ""} {
		if _, err := f.mgr.SetScene(ctx, f.tenantID, id); err != nil {
			t.Fatalf("SetScene(%q): %v", id, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 3 {
		t.Fatalf("scene events = %d", len(events))
	}
	if !equalStrings(events[0].NewlyOffAgentIDs, agentIDsSorted(f.greta, f.oz)) {
		t.Errorf("first switch newly off = %v, want Greta and Oz", events[0].NewlyOffAgentIDs)
	}
	if !equalStrings(events[1].OffAgentIDs, agentIDsSorted(f.bart, f.oz)) ||
		!equalStrings(events[1].NewlyOffAgentIDs, []string{f.bart.ID.String()}) {
		t.Errorf("second switch off = %v, newly off = %v, want only Bart newly off",
			events[1].OffAgentIDs, events[1].NewlyOffAgentIDs)
	}
	if len(events[2].NewlyOffAgentIDs) != 0 {
		t.Errorf("ending the Scene took %v off scene", events[2].NewlyOffAgentIDs)
	}
}

// TestSetScene_NewSessionStartsWithoutScene: the Scene dies with the session.
func TestSetScene_NewSessionStartsWithoutScene(t *testing.T) {
	f := sceneManager(t)
	ctx := context.Background()
	pub := f.scene("Pub", "", f.bart)
	if _, err := f.mgr.SetScene(ctx, f.tenantID, pub.ID.String()); err != nil {
		t.Fatalf("SetScene: %v", err)
	}
	if _, err := f.mgr.Stop(ctx, f.tenantID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got, known := f.mgr.Scene(f.tenantID); known || got.Active != nil || got.OffAgentIDs != nil {
		t.Fatalf("idle Scene read = %+v", got)
	}
	if f.mgr.Muted(f.greta.ID.String()) {
		t.Fatal("off-scene outlived the session")
	}
	if _, err := f.mgr.Start(ctx, f.tenantID, f.campaignID, ""); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if got, known := f.mgr.Scene(f.tenantID); !known || got.Active != nil {
		t.Fatalf("new session inherited a Scene: %+v", got.Active)
	}
}

func agentIDsSorted(agents ...storage.Agent) []string {
	out := make([]string, 0, len(agents))
	for _, a := range agents {
		out = append(out, a.ID.String())
	}
	sortStrings(out)
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

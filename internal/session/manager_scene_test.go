package session_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/scenebackdrop"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// fakeScenes is the Scene read the live switch loads from (ADR-0072).
type fakeScenes struct {
	mu           sync.Mutex
	scenes       map[uuid.UUID]storage.Scene
	activeWrites []uuid.NullUUID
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

func (f *fakeScenes) SetVoiceSessionActiveScene(_ context.Context, _ uuid.UUID, sceneID uuid.NullUUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.activeWrites = append(f.activeWrites, sceneID)
	return nil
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

type fakeSceneAnnouncer struct {
	mu       sync.Mutex
	calls    []announceCall
	blockCh  chan struct{}
	started  chan struct{}
	canceled chan struct{}
}

type announceCall struct {
	tenantID, campaignID uuid.UUID
	sceneName, blobKey   string
}

func (a *fakeSceneAnnouncer) AnnounceScene(ctx context.Context, tenantID, campaignID uuid.UUID, sceneName, blobKey string) {
	a.mu.Lock()
	a.calls = append(a.calls, announceCall{tenantID, campaignID, sceneName, blobKey})
	block := a.blockCh
	started := a.started
	canceled := a.canceled
	a.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			if canceled != nil {
				select {
				case canceled <- struct{}{}:
				default:
				}
			}
		}
	}
}

func (a *fakeSceneAnnouncer) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.calls)
}

func (a *fakeSceneAnnouncer) last() announceCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls[len(a.calls)-1]
}

// TestSetScene_BackdropMetadataAndDiscordAutoPost pins backdrop metadata
// propagation, Discord auto-post deduplication, non-blocking execution,
// cancellation on rapid switch, and split-mode active_scene_id read-model sync.
func TestSetScene_BackdropMetadataAndDiscordAutoPost(t *testing.T) {
	store := newFakeStore()
	tenantID, campaignID := uuid.New(), uuid.New()
	bart := storage.Agent{ID: uuid.New(), CampaignID: campaignID, Role: storage.AgentRoleCharacter, Name: "Bart"}
	store.agents = []storage.Agent{bart}
	scenes := &fakeScenes{scenes: map[uuid.UUID]storage.Scene{}}
	ann := &fakeSceneAnnouncer{}
	bus := voiceevent.NewBus()

	mgr := session.NewManager(store, reRunnableRunner,
		wirenpc.Config{Token: "tok", Bus: bus}, nil, slog.New(slog.DiscardHandler), true,
		session.Deps{Scenes: scenes, SceneAnnouncer: ann})
	t.Cleanup(mgr.Shutdown)

	if _, err := mgr.Start(context.Background(), tenantID, campaignID, ""); err != nil {
		t.Fatalf("Start: %v", err)
	}

	var mu sync.Mutex
	var events []voiceevent.SceneChanged
	t.Cleanup(voiceevent.On(bus, func(e voiceevent.SceneChanged) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}))

	now := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	tavernKey := "t/" + tenantID.String() + "/map/" + uuid.NewString() + "/image"
	tavern := storage.Scene{
		ID: uuid.New(), CampaignID: campaignID, Name: "The Tavern",
		AgentIDs: []uuid.UUID{bart.ID}, BackdropBlobKey: tavernKey, BackdropUpdatedAt: now,
	}
	alley := storage.Scene{
		ID: uuid.New(), CampaignID: campaignID, Name: "Dark Alley",
		AgentIDs: []uuid.UUID{bart.ID},
	}
	scenes.put(tavern)
	scenes.put(alley)

	ctx := context.Background()
	st, err := mgr.SetScene(ctx, tenantID, tavern.ID.String())
	if err != nil {
		t.Fatalf("SetScene(tavern): %v", err)
	}
	wantRev := scenebackdrop.Rev(tavernKey, now)
	if st.Active == nil || !st.Active.HasBackdrop || st.Active.BackdropRev != wantRev {
		t.Fatalf("ActiveScene backdrop = (%v, %q), want (true, %q)", st.Active.HasBackdrop, st.Active.BackdropRev, wantRev)
	}
	waitFor(t, time.Second, func() bool { return ann.count() == 1 })
	got := ann.last()
	if got.tenantID != tenantID || got.campaignID != campaignID || got.sceneName != "The Tavern" || got.blobKey != tavernKey {
		t.Fatalf("announce call = %+v", got)
	}

	// Verify SceneChanged bus event carries HasBackdrop + BackdropRev.
	mu.Lock()
	if len(events) != 1 || !events[0].HasBackdrop || events[0].BackdropRev != wantRev {
		t.Fatalf("SceneChanged = %+v, want HasBackdrop=true BackdropRev=%q", events, wantRev)
	}
	mu.Unlock()

	// Re-selecting the exact same already-active Scene MUST NOT re-post to Discord.
	if _, err := mgr.SetScene(ctx, tenantID, tavern.ID.String()); err != nil {
		t.Fatalf("SetScene(tavern again): %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if ann.count() != 1 {
		t.Fatalf("re-selecting same scene posted again: count = %d, want 1", ann.count())
	}

	// Switching to a Scene WITHOUT a backdrop MUST NOT post to Discord.
	stAlley, err := mgr.SetScene(ctx, tenantID, alley.ID.String())
	if err != nil {
		t.Fatalf("SetScene(alley): %v", err)
	}
	if stAlley.Active.HasBackdrop || stAlley.Active.BackdropRev != "" {
		t.Fatalf("alley should have no backdrop: %+v", stAlley.Active)
	}
	time.Sleep(30 * time.Millisecond)
	if ann.count() != 1 {
		t.Fatalf("scene without backdrop posted: count = %d, want 1", ann.count())
	}

	// Ending the scene ("") MUST NOT post to Discord and clears read model.
	if _, err := mgr.SetScene(ctx, tenantID, ""); err != nil {
		t.Fatalf("SetScene(clear): %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if ann.count() != 1 {
		t.Fatalf("ending scene posted: count = %d, want 1", ann.count())
	}

	// Verify split-mode read-model writes tracked every transition.
	scenes.mu.Lock()
	writes := append([]uuid.NullUUID(nil), scenes.activeWrites...)
	scenes.mu.Unlock()
	if len(writes) != 4 || writes[0].UUID != tavern.ID || writes[2].UUID != alley.ID || writes[3].Valid {
		t.Fatalf("active_scene_id writes = %+v", writes)
	}

	// Rapid switch cancels slow/blocking announcer without blocking SetScene.
	ann.mu.Lock()
	ann.blockCh = make(chan struct{})
	ann.started = make(chan struct{}, 1)
	ann.canceled = make(chan struct{}, 1)
	ann.mu.Unlock()

	start := time.Now()
	if _, err := mgr.SetScene(ctx, tenantID, tavern.ID.String()); err != nil {
		t.Fatalf("SetScene(tavern slow): %v", err)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("SetScene blocked on slow announcer: %v", time.Since(start))
	}
	select {
	case <-ann.started:
	case <-time.After(time.Second):
		t.Fatal("announcer did not start")
	}
	// Re-selecting the SAME active Scene while its upload is still in flight
	// must NEITHER cancel the in-flight upload NOR trigger a second announce.
	if _, err := mgr.SetScene(ctx, tenantID, tavern.ID.String()); err != nil {
		t.Fatalf("SetScene(tavern reselect in-flight): %v", err)
	}
	select {
	case <-ann.canceled:
		t.Fatal("re-selecting the same active scene aborted its in-flight Discord announcement")
	case <-time.After(40 * time.Millisecond):
	}
	if ann.count() != 2 {
		t.Fatalf("re-selecting same scene during in-flight announce started a duplicate: count = %d, want 2", ann.count())
	}
	// Switching to "" cancels the in-flight announcer ctx promptly.
	if _, err := mgr.SetScene(ctx, tenantID, ""); err != nil {
		t.Fatalf("SetScene(cancel): %v", err)
	}
	select {
	case <-ann.canceled:
	case <-time.After(time.Second):
		t.Fatal("switching scene did not cancel in-flight announcer context")
	}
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

package session_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// TestClaimLoop_DispatchesSceneControl: in the split deployment a Scene switch
// relays as control kind scene, the row's AgentID carrying the scene id. The
// hosting worker loads the Scene itself, and the row comes back done with the
// off-scene ids; ” ends the Scene; an unknown Scene fails decodably.
func TestClaimLoop_DispatchesSceneControl(t *testing.T) {
	mstore := newFakeStore()
	bart := storage.Agent{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Bart"}
	greta := storage.Agent{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Greta"}
	mstore.agents = []storage.Agent{bart, greta}
	scenes := &fakeScenes{scenes: map[uuid.UUID]storage.Scene{}}
	mgr := session.NewManager(mstore, reRunnableRunner,
		wirenpc.Config{Token: "test-token", Bus: voiceevent.NewBus()}, nil, slog.New(slog.DiscardHandler), true,
		session.Deps{Scenes: scenes})
	t.Cleanup(mgr.Shutdown)
	istore := newFakeIntentStore()
	loop := session.NewClaimLoop(istore, mgr, "worker-test", slog.New(slog.DiscardHandler),
		session.ClaimLoopConfig{Poll: time.Millisecond, Heartbeat: time.Millisecond, Expiry: 30 * time.Second})
	tenantID, campaignID := uuid.New(), uuid.New()
	intent := istore.add(tenantID, campaignID)
	loop.TickForTest(context.Background())
	waitFor(t, time.Second, func() bool { return istore.get(intent.ID).Status == storage.VoiceIntentLive })

	pub := storage.Scene{ID: uuid.New(), CampaignID: campaignID, Name: "Pub", AgentIDs: []uuid.UUID{bart.ID}}
	scenes.put(pub)

	set := istore.addControl(storage.VoiceSessionControl{
		IntentID: intent.ID, TenantID: tenantID, Kind: storage.VoiceControlScene, AgentID: pub.ID.String(),
	})
	waitFor(t, 2*time.Second, func() bool { return istore.getControl(set.ID).Status == storage.VoiceControlDone })
	if got := istore.getControl(set.ID).ResultIDs; len(got) != 1 || got[0] != greta.ID.String() {
		t.Fatalf("result ids = %v, want the off-scene Greta", got)
	}
	if !mgr.Muted(greta.ID.String()) || mgr.Muted(bart.ID.String()) {
		t.Fatal("the relayed Scene did not reach the worker's view")
	}

	clear := istore.addControl(storage.VoiceSessionControl{
		IntentID: intent.ID, TenantID: tenantID, Kind: storage.VoiceControlScene,
	})
	waitFor(t, 2*time.Second, func() bool { return istore.getControl(clear.ID).Status == storage.VoiceControlDone })
	if mgr.Muted(greta.ID.String()) {
		t.Fatal("the relayed clear did not end the Scene")
	}

	bad := istore.addControl(storage.VoiceSessionControl{
		IntentID: intent.ID, TenantID: tenantID, Kind: storage.VoiceControlScene, AgentID: uuid.NewString(),
	})
	waitFor(t, 2*time.Second, func() bool { return istore.getControl(bad.ID).Status == storage.VoiceControlFailed })
	if sentinel, ok := session.DecodeControlFailure(istore.getControl(bad.ID).LastError); !ok || !errors.Is(sentinel, session.ErrSceneNotFound) {
		t.Fatalf("last_error = %q, want encoded ErrSceneNotFound", istore.getControl(bad.ID).LastError)
	}

	istore.requestStop(intent.ID)
	loop.DrainForTest()
}

// fakeSceneRoster is the Scene read plus the roster the split relay names its
// result with.
type fakeSceneRoster struct {
	*fakeScenes
	agents []storage.Agent
	err    error
}

func (f *fakeSceneRoster) ListAgents(context.Context, uuid.UUID) ([]storage.Agent, error) {
	return f.agents, f.err
}

// TestIntentControlSetScene_RelaysToWorker: the web tier writes a scene row
// and reads the result back as the scene layer. With a Scene read wired it
// names the Scene and its members from storage, the way the worker's snapshot
// does: voiced Character NPCs only, minus the off set, in name order.
func TestIntentControlSetScene_RelaysToWorker(t *testing.T) {
	ic, store, tenantID := newControlIntentControl(t, time.Second)
	zed := storage.Agent{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Zed"}
	bart := storage.Agent{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Bart"}
	greta := storage.Agent{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Greta"}
	butler := storage.Agent{ID: uuid.New(), Role: storage.AgentRoleButler, Name: "Glyphoxa"}
	gone := uuid.New() // a member the roster no longer carries
	var written storage.VoiceSessionControl
	store.onControlCreate = func(c *storage.VoiceSessionControl) {
		written = *c
		now := time.Now()
		c.Status = storage.VoiceControlDone
		c.ResultIDs = []string{greta.ID.String()}
		c.EndedAt = &now
	}
	scenes := &fakeSceneRoster{
		fakeScenes: &fakeScenes{scenes: map[uuid.UUID]storage.Scene{}},
		agents:     []storage.Agent{butler, zed, bart, greta},
	}
	var campaignID uuid.UUID
	for _, i := range store.intents {
		campaignID = i.CampaignID
	}
	pub := storage.Scene{ID: uuid.New(), CampaignID: campaignID, Name: "Pub",
		AgentIDs: []uuid.UUID{zed.ID, greta.ID, butler.ID, gone, bart.ID}}
	scenes.put(pub)
	ic.SetScenes(scenes)

	st, err := ic.SetScene(context.Background(), tenantID, pub.ID.String())
	if err != nil {
		t.Fatalf("SetScene: %v", err)
	}
	if written.Kind != storage.VoiceControlScene || written.AgentID != pub.ID.String() {
		t.Fatalf("written = %+v", written)
	}
	if st.Active == nil || st.Active.ID != pub.ID.String() || st.Active.Name != "Pub" {
		t.Fatalf("active = %+v", st.Active)
	}
	want := []session.SceneMember{{ID: bart.ID.String(), Name: "Bart"}, {ID: zed.ID.String(), Name: "Zed"}}
	if len(st.Active.Members) != len(want) || st.Active.Members[0] != want[0] || st.Active.Members[1] != want[1] {
		t.Fatalf("members = %+v, want %+v", st.Active.Members, want)
	}
	if len(st.OffAgentIDs) != 1 || st.OffAgentIDs[0] != greta.ID.String() {
		t.Fatalf("off = %v", st.OffAgentIDs)
	}

	store.onControlCreate = func(c *storage.VoiceSessionControl) {
		now := time.Now()
		c.Status = storage.VoiceControlDone
		c.EndedAt = &now
	}
	st, err = ic.SetScene(context.Background(), tenantID, "")
	if err != nil || st.Active != nil || len(st.OffAgentIDs) != 0 {
		t.Fatalf("clear = %+v, %v", st, err)
	}
}

// TestIntentControlScene_IsNotKnown: the split web tier holds no live state,
// so its scene read says it does not know the layer.
func TestIntentControlScene_IsNotKnown(t *testing.T) {
	ic, _, tenantID := newControlIntentControl(t, time.Second)
	if st, known := ic.Scene(tenantID); known || st.Active != nil {
		t.Fatalf("Scene = %+v, known %v", st, known)
	}
}

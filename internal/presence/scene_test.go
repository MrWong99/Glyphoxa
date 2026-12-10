package presence

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// /scene (ADR-0072): the GM switches the live session to a prepared Scene, or
// ends it with "none". What is tested is the resolution, the relay branch, and
// the ephemeral confirmation naming who is present.

type fakeSceneWorld struct {
	active     bool
	tenantID   uuid.UUID
	campaignID uuid.UUID

	scenes  []storage.Scene
	st      session.SceneState
	setErr  error
	setIDs  []string
	setHits int
}

func (f *fakeSceneWorld) Active(_ context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error) {
	if !f.active || tenantID != f.tenantID {
		return storage.VoiceSession{}, false, nil
	}
	return storage.VoiceSession{ID: uuid.New(), CampaignID: f.campaignID}, true, nil
}

func (f *fakeSceneWorld) SetScene(_ context.Context, _ uuid.UUID, sceneID string) (session.SceneState, error) {
	f.setHits++
	f.setIDs = append(f.setIDs, sceneID)
	return f.st, f.setErr
}

func (f *fakeSceneWorld) ListScenes(context.Context, uuid.UUID) ([]storage.Scene, error) {
	return f.scenes, nil
}

func (f *fakeSceneWorld) SceneByName(_ context.Context, _ uuid.UUID, name string) (storage.Scene, error) {
	for _, s := range f.scenes {
		if strings.EqualFold(s.Name, strings.TrimSpace(name)) {
			return s, nil
		}
	}
	return storage.Scene{}, storage.ErrNotFound
}

func sceneWorld() *fakeSceneWorld {
	pub := storage.Scene{ID: uuid.New(), Name: "The pub"}
	return &fakeSceneWorld{
		active: true, tenantID: tenantA, campaignID: uuid.New(),
		scenes: []storage.Scene{pub, {ID: uuid.New(), Name: "Docks"}},
		st: session.SceneState{
			Active:      &session.ActiveScene{ID: pub.ID.String(), Name: "The pub", Members: []session.SceneMember{{ID: "a", Name: "Bart"}, {ID: "b", Name: "Greta"}}},
			OffAgentIDs: []string{"c"},
		},
	}
}

func sceneIC(f *fakeSceneWorld, resp *fakeResponder, scene string) *Interaction {
	opts := fakeOpts{s: map[string]string{"scene": scene}, i: map[string]int{}}
	return &Interaction{guildID: testGuild, userID: operatorID, tenantID: f.tenantID, opts: opts, resp: resp}
}

func sceneReply(t *testing.T, resp *fakeResponder) recordedReply {
	t.Helper()
	all := append(append([]recordedReply{}, resp.replies...), resp.followups...)
	if len(all) == 0 {
		t.Fatal("no reply")
	}
	return all[len(all)-1]
}

func TestSceneIsGMOnly(t *testing.T) {
	f := sceneWorld()
	if !SceneCommand(f, f, nil).GMOnly {
		t.Fatal("/scene must be GM-only")
	}
}

// TestScene_SwitchesAndNamesWhoIsPresent: a typed name resolves
// case-insensitively, and the confirmation names the NPCs present.
func TestScene_SwitchesAndNamesWhoIsPresent(t *testing.T) {
	f := sceneWorld()
	resp := &fakeResponder{}
	if err := SceneCommand(f, f, nil).Handle(context.Background(), sceneIC(f, resp, "the PUB")); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(f.setIDs) != 1 || f.setIDs[0] != f.scenes[0].ID.String() {
		t.Fatalf("switched to %v, want the pub", f.setIDs)
	}
	r := sceneReply(t, resp)
	if !r.ephemeral || !strings.Contains(r.content, "The pub") || !strings.Contains(r.content, "Bart and Greta") {
		t.Fatalf("reply = %+v", r)
	}
}

// TestScene_NoneEndsTheScene: "none", the /where keyword, ends the Scene.
func TestScene_NoneEndsTheScene(t *testing.T) {
	f := sceneWorld()
	f.st = session.SceneState{}
	resp := &fakeResponder{}
	if err := SceneCommand(f, f, nil).Handle(context.Background(), sceneIC(f, resp, " None ")); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(f.setIDs) != 1 || f.setIDs[0] != "" {
		t.Fatalf("switched to %v, want the end of the Scene", f.setIDs)
	}
	if r := sceneReply(t, resp); !r.ephemeral || !strings.Contains(r.content, "ended") {
		t.Fatalf("reply = %+v", r)
	}
}

// TestScene_Refusals: an unknown name, a Scene with nobody in it, no session.
func TestScene_Refusals(t *testing.T) {
	f := sceneWorld()
	resp := &fakeResponder{}
	_ = SceneCommand(f, f, nil).Handle(context.Background(), sceneIC(f, resp, "Moon"))
	if f.setHits != 0 || !strings.Contains(sceneReply(t, resp).content, `"Moon"`) {
		t.Fatalf("unknown scene: hits %d, reply %+v", f.setHits, sceneReply(t, resp))
	}

	f = sceneWorld()
	f.st.Active.Members = nil
	resp = &fakeResponder{}
	_ = SceneCommand(f, f, nil).Handle(context.Background(), sceneIC(f, resp, "The pub"))
	if !strings.Contains(sceneReply(t, resp).content, "No NPC") {
		t.Fatalf("empty scene reply = %+v", sceneReply(t, resp))
	}

	f = sceneWorld()
	f.setErr = session.ErrSceneNotFound
	resp = &fakeResponder{}
	_ = SceneCommand(f, f, nil).Handle(context.Background(), sceneIC(f, resp, "The pub"))
	if !strings.Contains(sceneReply(t, resp).content, "no longer") {
		t.Fatalf("deleted mid-switch reply = %+v", sceneReply(t, resp))
	}

	f = sceneWorld()
	f.active = false
	resp = &fakeResponder{}
	_ = SceneCommand(f, f, nil).Handle(context.Background(), sceneIC(f, resp, "The pub"))
	if f.setHits != 0 || sceneReply(t, resp).content != noSessionReply {
		t.Fatalf("no session reply = %+v", sceneReply(t, resp))
	}
}

// TestScene_RelaysWhenAnotherWorkerHosts: with no local session the switch
// goes through the pool, and an unconfirmed relay is said honestly.
func TestScene_RelaysWhenAnotherWorkerHosts(t *testing.T) {
	local := sceneWorld()
	local.active = false
	pool := sceneWorld()
	pool.campaignID = local.campaignID
	resp := &fakeResponder{}
	if err := SceneCommand(local, local, pool).Handle(context.Background(), sceneIC(local, resp, "Docks")); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if local.setHits != 0 || len(pool.setIDs) != 1 || pool.setIDs[0] != local.scenes[1].ID.String() {
		t.Fatalf("local %d, pool %v", local.setHits, pool.setIDs)
	}

	pool.setErr = session.ErrControlPending
	resp = &fakeResponder{}
	_ = SceneCommand(local, local, pool).Handle(context.Background(), sceneIC(local, resp, "Docks"))
	if !strings.Contains(sceneReply(t, resp).content, "not confirmed") {
		t.Fatalf("pending reply = %+v", sceneReply(t, resp))
	}
}

// TestScene_AutocompleteOffersNoneThenScenes.
func TestScene_AutocompleteOffersNoneThenScenes(t *testing.T) {
	f := sceneWorld()
	ac := &Autocomplete{guildID: testGuild, userID: operatorID, tenantID: f.tenantID,
		data: discord.AutocompleteInteractionData{Options: map[string]discord.AutocompleteOption{
			"scene": {Name: "scene", Type: discord.ApplicationCommandOptionTypeString, Value: json.RawMessage(`"do"`), Focused: true},
		}}}
	choices, err := SceneCommand(f, f, nil).Autocomplete(context.Background(), ac)
	if err != nil {
		t.Fatalf("Autocomplete: %v", err)
	}
	if len(choices) != 2 {
		t.Fatalf("choices = %+v, want none + Docks", choices)
	}
	if v := choices[0].(discord.AutocompleteChoiceString).Value; v != "none" {
		t.Fatalf("first choice = %q, want none", v)
	}
	if v := choices[1].(discord.AutocompleteChoiceString).Value; v != "Docks" {
		t.Fatalf("second choice = %q, want Docks", v)
	}
}

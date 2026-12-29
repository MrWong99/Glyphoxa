package planchat

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"

	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// The Scene tools of the chat belt (ADR-0072): list_scenes reads the prepared
// Scenes and the cast, prepare_scene creates a Scene or replaces the one of
// the same name.

func (f *fakeStore) ListAgents(_ context.Context, campaignID uuid.UUID) ([]storage.Agent, error) {
	var out []storage.Agent
	for _, a := range f.agents {
		if a.CampaignID == campaignID {
			out = append(out, a)
		}
	}
	return out, nil
}

func (f *fakeStore) ListScenes(_ context.Context, campaignID uuid.UUID) ([]storage.Scene, error) {
	var out []storage.Scene
	for _, s := range f.scenes {
		if s.CampaignID == campaignID {
			out = append(out, s)
		}
	}
	return out, nil
}

func (f *fakeStore) SceneByName(_ context.Context, campaignID uuid.UUID, name string) (storage.Scene, error) {
	for _, s := range f.scenes {
		if s.CampaignID == campaignID && strings.EqualFold(s.Name, strings.TrimSpace(name)) {
			return s, nil
		}
	}
	return storage.Scene{}, storage.ErrNotFound
}

func (f *fakeStore) CreateScene(_ context.Context, campaignID uuid.UUID, in storage.SceneInput) (storage.Scene, error) {
	if f.sceneErr != nil {
		return storage.Scene{}, f.sceneErr
	}
	s := storage.Scene{
		ID: uuid.New(), CampaignID: campaignID, Name: in.Name, Note: in.Note, AgentIDs: in.AgentIDs,
		BackdropMapID: in.BackdropMapID, BackdropNodeID: in.BackdropNodeID,
	}
	f.scenes = append(f.scenes, s)
	return s, nil
}

func (f *fakeStore) UpdateScene(_ context.Context, campaignID, id uuid.UUID, in storage.SceneInput) (storage.Scene, error) {
	if f.sceneErr != nil {
		return storage.Scene{}, f.sceneErr
	}
	for i, s := range f.scenes {
		if s.ID == id && s.CampaignID == campaignID {
			f.scenes[i] = storage.Scene{
				ID: id, CampaignID: campaignID, Name: in.Name, Note: in.Note, AgentIDs: in.AgentIDs,
				BackdropMapID: in.BackdropMapID, BackdropNodeID: in.BackdropNodeID,
			}
			return f.scenes[i], nil
		}
	}
	return storage.Scene{}, storage.ErrNotFound
}

type sceneCast struct {
	st                      *fakeStore
	campaignID              uuid.UUID
	butler, bart, greta, oz storage.Agent
}

func newSceneCast() sceneCast {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	c := sceneCast{st: st, campaignID: campaignID, butler: st.butler}
	mk := func(name string) storage.Agent {
		return storage.Agent{ID: uuid.New(), CampaignID: campaignID, Role: storage.AgentRoleCharacter, Name: name}
	}
	c.bart, c.greta, c.oz = mk("Bart"), mk("Greta"), mk("Oz")
	st.agents = []storage.Agent{st.butler, c.bart, c.greta, c.oz, {ID: uuid.New(), CampaignID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Stranger"}}
	return c
}

func runTool(t *testing.T, e *Engine, ctx context.Context, campaignID uuid.UUID, name, args string) (string, error) {
	t.Helper()
	reg, err := e.chatTools(ctx, campaignID)
	if err != nil {
		t.Fatalf("chatTools: %v", err)
	}
	tl, ok := reg.Get(name)
	if !ok {
		t.Fatalf("%s is not on the belt", name)
	}
	return tl.Execute(ctx, json.RawMessage(args), nil)
}

// TestPrepareScene_CreatesWithResolvedNames: NPC names resolve
// case-insensitively against the Campaign's Character NPCs; an unknown name,
// the Butler and another Campaign's NPC are reported back, not saved.
func TestPrepareScene_CreatesWithResolvedNames(t *testing.T) {
	c := newSceneCast()
	eng, _, _ := newTestEngine(t, c.st, &scriptedProvider{})

	out, err := runTool(t, eng, context.Background(), c.campaignID, "prepare_scene",
		`{"name":" The pub ","note":"Smoky.","npcs":["bart"," GRETA ","Glyphoxa","Stranger","Nobody","Bart"]}`)
	if err != nil {
		t.Fatalf("prepare_scene: %v", err)
	}
	if len(c.st.scenes) != 1 {
		t.Fatalf("scenes = %+v", c.st.scenes)
	}
	sc := c.st.scenes[0]
	if sc.Name != "The pub" || sc.Note != "Smoky." || !slices.Equal(sc.AgentIDs, []uuid.UUID{c.bart.ID, c.greta.ID}) {
		t.Fatalf("saved = %+v", sc)
	}
	for _, want := range []string{`"The pub"`, "Bart, Greta", "Glyphoxa", "Stranger", "Nobody"} {
		if !strings.Contains(out, want) {
			t.Errorf("reply %q lacks %q", out, want)
		}
	}
}

// TestPrepareScene_ReplacesTheSceneOfTheSameName: the fields given replace
// the stored ones.
func TestPrepareScene_ReplacesTheSceneOfTheSameName(t *testing.T) {
	c := newSceneCast()
	id := uuid.New()
	c.st.scenes = []storage.Scene{{ID: id, CampaignID: c.campaignID, Name: "The Pub", Note: "old", AgentIDs: []uuid.UUID{c.bart.ID}}}
	eng, _, _ := newTestEngine(t, c.st, &scriptedProvider{})

	out, err := runTool(t, eng, context.Background(), c.campaignID, "prepare_scene", `{"name":"the pub","note":"new","npcs":["Oz"]}`)
	if err != nil {
		t.Fatalf("prepare_scene: %v", err)
	}
	if len(c.st.scenes) != 1 || c.st.scenes[0].ID != id || c.st.scenes[0].Note != "new" ||
		!slices.Equal(c.st.scenes[0].AgentIDs, []uuid.UUID{c.oz.ID}) {
		t.Fatalf("scenes = %+v", c.st.scenes)
	}
	if !strings.Contains(out, "Updated") {
		t.Errorf("reply %q does not say it replaced the Scene", out)
	}
}

// TestPrepareScene_AnOmittedFieldIsKept: on an existing Scene a call that
// leaves out the note or the NPC list keeps what is stored, and the reply
// still says what the Scene holds. Only an explicit "" or [] clears.
func TestPrepareScene_AnOmittedFieldIsKept(t *testing.T) {
	seed := func() (sceneCast, *Engine) {
		c := newSceneCast()
		c.st.scenes = []storage.Scene{{ID: uuid.New(), CampaignID: c.campaignID, Name: "The Pub", Note: "old", AgentIDs: []uuid.UUID{c.bart.ID}}}
		eng, _, _ := newTestEngine(t, c.st, &scriptedProvider{})
		return c, eng
	}
	ctx := context.Background()

	c, eng := seed()
	out, err := runTool(t, eng, ctx, c.campaignID, "prepare_scene", `{"name":"the pub","npcs":["Oz"]}`)
	if err != nil {
		t.Fatalf("npcs only: %v", err)
	}
	if got := c.st.scenes[0]; got.Note != "old" || !slices.Equal(got.AgentIDs, []uuid.UUID{c.oz.ID}) {
		t.Errorf("npcs only: scene = %+v, want the note kept", got)
	}
	if !strings.Contains(out, "old") {
		t.Errorf("npcs only: reply %q does not carry the kept note", out)
	}

	c, eng = seed()
	out, err = runTool(t, eng, ctx, c.campaignID, "prepare_scene", `{"name":"the pub","note":"new"}`)
	if err != nil {
		t.Fatalf("note only: %v", err)
	}
	if got := c.st.scenes[0]; got.Note != "new" || !slices.Equal(got.AgentIDs, []uuid.UUID{c.bart.ID}) {
		t.Errorf("note only: scene = %+v, want the line-up kept", got)
	}
	if !strings.Contains(out, "Bart") {
		t.Errorf("note only: reply %q does not name the kept NPC", out)
	}

	c, eng = seed()
	if _, err = runTool(t, eng, ctx, c.campaignID, "prepare_scene", `{"name":"the pub"}`); err != nil {
		t.Fatalf("name only: %v", err)
	}
	if got := c.st.scenes[0]; got.Note != "old" || !slices.Equal(got.AgentIDs, []uuid.UUID{c.bart.ID}) {
		t.Errorf("name only: scene = %+v, want it unchanged", got)
	}

	c, eng = seed()
	if _, err = runTool(t, eng, ctx, c.campaignID, "prepare_scene", `{"name":"the pub","note":"","npcs":[]}`); err != nil {
		t.Fatalf("explicit clear: %v", err)
	}
	if got := c.st.scenes[0]; got.Note != "" || len(got.AgentIDs) != 0 {
		t.Errorf("explicit clear: scene = %+v, want both cleared", got)
	}
}

// TestPrepareScene_Refusals: a blank name and a store refusal reach the model
// as an error, worded for it.
func TestPrepareScene_Refusals(t *testing.T) {
	c := newSceneCast()
	eng, _, _ := newTestEngine(t, c.st, &scriptedProvider{})
	if _, err := runTool(t, eng, context.Background(), c.campaignID, "prepare_scene", `{"name":"  "}`); err == nil {
		t.Error("a blank name was accepted")
	}
	c.st.sceneErr = storage.ErrSceneLimit
	if _, err := runTool(t, eng, context.Background(), c.campaignID, "prepare_scene", `{"name":"Docks"}`); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Errorf("limit err = %v", err)
	}
	// "none" ends the Scene, so no Scene may carry it; the model is told.
	c.st.sceneErr = storage.ErrSceneNameReserved
	if _, err := runTool(t, eng, context.Background(), c.campaignID, "prepare_scene", `{"name":"None"}`); err == nil ||
		!strings.Contains(err.Error(), "none") || strings.Contains(err.Error(), "storage:") {
		t.Errorf("reserved name err = %v", err)
	}
}

// TestListScenes_ReadsScenesAndTheCast.
func TestListScenes_ReadsScenesAndTheCast(t *testing.T) {
	c := newSceneCast()
	eng, _, _ := newTestEngine(t, c.st, &scriptedProvider{})

	out, err := runTool(t, eng, context.Background(), c.campaignID, "list_scenes", `{}`)
	if err != nil {
		t.Fatalf("list_scenes: %v", err)
	}
	if !strings.Contains(out, "No scenes") || !strings.Contains(out, "Bart, Greta, Oz") || strings.Contains(out, "Glyphoxa") || strings.Contains(out, "Stranger") {
		t.Fatalf("empty list = %q", out)
	}

	c.st.scenes = []storage.Scene{{ID: uuid.New(), CampaignID: c.campaignID, Name: "The pub", Note: "Smoky.", AgentIDs: []uuid.UUID{c.greta.ID}}}
	out, _ = runTool(t, eng, context.Background(), c.campaignID, "list_scenes", `{}`)
	if !strings.Contains(out, "The pub") || !strings.Contains(out, "Smoky.") || !strings.Contains(out, "Greta") {
		t.Fatalf("list = %q", out)
	}
}

// TestPrepareScene_PreservesBackdropLink: updating an existing Scene via the
// planning chat's prepare_scene tool must never wipe a GM-linked backdrop Map
// or Wiki Node.
func TestPrepareScene_PreservesBackdropLink(t *testing.T) {
	c := newSceneCast()
	eng, _, _ := newTestEngine(t, c.st, &scriptedProvider{})
	nodeID := uuid.New()
	c.st.scenes = []storage.Scene{{
		ID:             uuid.New(),
		CampaignID:     c.campaignID,
		Name:           "The pub",
		Note:           "Quiet.",
		AgentIDs:       []uuid.UUID{c.bart.ID},
		BackdropNodeID: uuid.NullUUID{UUID: nodeID, Valid: true},
	}}

	if _, err := runTool(t, eng, context.Background(), c.campaignID, "prepare_scene", `{"name":"The pub","note":"Rowdy now."}`); err != nil {
		t.Fatalf("prepare_scene update: %v", err)
	}
	if got := c.st.scenes[0].BackdropNodeID; !got.Valid || got.UUID != nodeID {
		t.Fatalf("prepare_scene wiped BackdropNodeID: got %+v, want %s", got, nodeID)
	}
	if c.st.scenes[0].Note != "Rowdy now." {
		t.Fatalf("note = %q, want updated note", c.st.scenes[0].Note)
	}
}

// TestSceneTools_LeftOutForAGuest: Scenes are GM-only (the guest gate), so a
// guest's exchange is offered neither tool.
func TestSceneTools_LeftOutForAGuest(t *testing.T) {
	eng, _, _ := newTestEngine(t, newFakeStore(uuid.New()), &scriptedProvider{})
	if got := toolNames(t, eng, context.Background()); !slices.Contains(got, "prepare_scene") || !slices.Contains(got, "list_scenes") {
		t.Fatalf("the GM's belt = %v, want the Scene tools", got)
	}
	ctx := WithoutScenes(context.Background())
	for _, n := range toolNames(t, eng, ctx) {
		if n == "prepare_scene" || n == "list_scenes" {
			t.Fatalf("a guest's belt carries %s", n)
		}
	}
}

// The loop refuses every non-read-only Tool that is neither proposal-mediated
// nor a direct write (ADR-0030), so prepare_scene must declare DirectWrite or
// the Butler can never save a Scene: unit tests that call Execute directly do
// not notice.
func TestPrepareScene_IsADirectWrite(t *testing.T) {
	dw, ok := any(prepareSceneTool{}).(tool.DirectWrite)
	if !ok || !dw.DirectWrite() {
		t.Fatal("prepare_scene must implement tool.DirectWrite, or the tool loop refuses it")
	}
}

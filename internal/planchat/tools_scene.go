package planchat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The Scene tools of the chat belt (ADR-0072). A Scene is a Campaign's
// prepared place: a name, a GM note and the Character NPCs present. The GM
// prepares Scenes between sessions, so the planning chat can draft them:
// list_scenes reads what exists and who the cast is, prepare_scene saves one.
// Switching the live session to a Scene stays the GM's act (/scene, the
// Session screen); no tool does it.

// sceneStore is the storage surface the Scene tools need; *storage.Store
// satisfies it.
type sceneStore interface {
	ListAgents(ctx context.Context, campaignID uuid.UUID) ([]storage.Agent, error)
	ListScenes(ctx context.Context, campaignID uuid.UUID) ([]storage.Scene, error)
	SceneByName(ctx context.Context, campaignID uuid.UUID, name string) (storage.Scene, error)
	CreateScene(ctx context.Context, campaignID uuid.UUID, in storage.SceneInput) (storage.Scene, error)
	UpdateScene(ctx context.Context, campaignID, id uuid.UUID, in storage.SceneInput) (storage.Scene, error)
}

// noScenesKey marks an exchange that must not see or prepare Scenes.
type noScenesKey struct{}

// WithoutScenes marks ctx so the exchange it starts runs without the Scene
// tools. The RPC layer sets it for every Campaign Guest: Scenes are GM-only
// (the guest gate), and prepare_scene writes directly, not through a review
// queue the way propose_knowledge does.
func WithoutScenes(ctx context.Context) context.Context {
	return context.WithValue(ctx, noScenesKey{}, true)
}

// ScenesWithheld reports whether ctx carries the [WithoutScenes] mark.
func ScenesWithheld(ctx context.Context) bool {
	withheld, _ := ctx.Value(noScenesKey{}).(bool)
	return withheld
}

// characterCast is the Campaign's Character NPCs, the only Agents a Scene can
// hold (the Butler never is in one).
func characterCast(ctx context.Context, store sceneStore, campaignID uuid.UUID) ([]storage.Agent, error) {
	agents, err := store.ListAgents(ctx, campaignID)
	if err != nil {
		return nil, err
	}
	cast := make([]storage.Agent, 0, len(agents))
	for _, a := range agents {
		if a.Role == storage.AgentRoleCharacter && a.CampaignID == campaignID {
			cast = append(cast, a)
		}
	}
	return cast, nil
}

func castNames(cast []storage.Agent) string {
	names := make([]string, 0, len(cast))
	for _, a := range cast {
		names = append(names, a.Name)
	}
	return strings.Join(names, ", ")
}

// --- list_scenes ------------------------------------------------------------

type listScenesTool struct {
	store      sceneStore
	campaignID uuid.UUID
}

func (listScenesTool) Name() string { return "list_scenes" }

func (listScenesTool) Description() string {
	return "List this campaign's prepared scenes (name, GM note, the NPCs present in each) and the campaign's NPC cast. " +
		"Use it before preparing a scene, to reuse names and pick NPCs that exist."
}

func (listScenesTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type": "object", "properties": {}}`)
}

func (listScenesTool) ReadOnly() bool      { return true }
func (listScenesTool) SupportsScope() bool { return false }

func (t listScenesTool) Execute(ctx context.Context, _ json.RawMessage, _ any) (string, error) {
	cast, err := characterCast(ctx, t.store, t.campaignID)
	if err != nil {
		return "", fmt.Errorf("list_scenes: %w", err)
	}
	scenes, err := t.store.ListScenes(ctx, t.campaignID)
	if err != nil {
		return "", fmt.Errorf("list_scenes: %w", err)
	}
	byID := make(map[uuid.UUID]string, len(cast))
	for _, a := range cast {
		byID[a.ID] = a.Name
	}

	var b strings.Builder
	if len(scenes) == 0 {
		b.WriteString("No scenes are prepared yet.\n")
	} else {
		b.WriteString("Scenes:\n")
	}
	for _, s := range scenes {
		names := make([]string, 0, len(s.AgentIDs))
		for _, id := range s.AgentIDs {
			if n, ok := byID[id]; ok {
				names = append(names, n)
			}
		}
		present := "no NPC"
		if len(names) > 0 {
			present = strings.Join(names, ", ")
		}
		line := fmt.Sprintf("- %s (present: %s)", s.Name, present)
		if note := strings.TrimSpace(s.Note); note != "" {
			line += " Note: " + capRunes(note, nodeBodyExcerptMax)
		}
		line += "\n"
		if utf8.RuneCountInString(b.String())+utf8.RuneCountInString(line) > toolResultBudget/2 {
			b.WriteString("- …\n")
			break
		}
		b.WriteString(line)
	}
	if len(cast) == 0 {
		b.WriteString("The campaign has no NPCs yet.")
	} else {
		b.WriteString("NPC cast: " + capRunes(castNames(cast), toolResultBudget/2))
	}
	return b.String(), nil
}

// --- prepare_scene ----------------------------------------------------------

type prepareSceneTool struct {
	store      sceneStore
	campaignID uuid.UUID
}

func (prepareSceneTool) Name() string { return "prepare_scene" }

func (prepareSceneTool) Description() string {
	return "Save a scene for this campaign: a place or situation with a short GM note and the NPCs present in it. " +
		"It creates the scene, or replaces the scene of the same name (its note and NPC list are overwritten). " +
		"During a session the GM switches to a scene, and then only its NPCs answer. " +
		"NPC names must be NPCs of this campaign; unknown names are reported back and left out."
}

func (prepareSceneTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "The scene's name, e.g. \"The Rusty Anchor\"."},
    "note": {"type": "string", "description": "A short GM note: what the place is like, what is going on."},
    "npcs": {"type": "array", "items": {"type": "string"}, "description": "Names of the NPCs present in the scene."}
  },
  "required": ["name"]
}`)
}

func (prepareSceneTool) ReadOnly() bool { return false }

// DirectWrite implements [tool.DirectWrite]: the GM asks for the Scene in the
// planning chat and the Tool saves it. Without it the loop refuses every
// non-read-only Tool (ADR-0030).
func (prepareSceneTool) DirectWrite() bool   { return true }
func (prepareSceneTool) SupportsScope() bool { return false }

func (t prepareSceneTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Name string   `json:"name"`
		Note string   `json:"note"`
		NPCs []string `json:"npcs"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("prepare_scene: invalid arguments: %w", err)
	}
	name := strings.TrimSpace(a.Name)
	if name == "" {
		return "", errors.New("prepare_scene: name must not be empty")
	}

	cast, err := characterCast(ctx, t.store, t.campaignID)
	if err != nil {
		return "", fmt.Errorf("prepare_scene: %w", err)
	}
	ids, present, unknown, ambiguous := resolveCast(cast, a.NPCs)

	in := storage.SceneInput{Name: name, Note: strings.TrimSpace(a.Note), AgentIDs: ids}
	verb := "Created"
	sc, err := t.save(ctx, in)
	if errors.Is(err, errReplaced) {
		verb, err = "Updated", nil
	}
	if err != nil {
		if errors.Is(err, storage.ErrInvalidScene) || errors.Is(err, storage.ErrSceneLimit) {
			return "", fmt.Errorf("prepare_scene: %s", strings.TrimPrefix(err.Error(), "storage: "))
		}
		return "", fmt.Errorf("prepare_scene: %w", err)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s the scene %q.", verb, sc.Name)
	if sc.Note != "" {
		fmt.Fprintf(&b, " Note: %s", capRunes(sc.Note, nodeBodyExcerptMax))
	}
	if len(present) == 0 {
		b.WriteString(" No NPC is in it.")
	} else {
		fmt.Fprintf(&b, " NPCs present: %s.", strings.Join(present, ", "))
	}
	if len(unknown) > 0 {
		fmt.Fprintf(&b, " Not an NPC of this campaign, left out: %s. NPC cast: %s.",
			strings.Join(unknown, ", "), capRunes(castNames(cast), toolResultBudget/2))
	}
	if len(ambiguous) > 0 {
		fmt.Fprintf(&b, " More than one NPC has this name, left out: %s.", strings.Join(ambiguous, ", "))
	}
	return b.String(), nil
}

// errReplaced marks a save that replaced the Scene of the same name.
var errReplaced = errors.New("replaced")

// save creates the Scene, or replaces the one of the same name. A create that
// loses a race to a same-named Scene replaces that one instead.
func (t prepareSceneTool) save(ctx context.Context, in storage.SceneInput) (storage.Scene, error) {
	for range 2 {
		existing, err := t.store.SceneByName(ctx, t.campaignID, in.Name)
		switch {
		case err == nil:
			sc, uerr := t.store.UpdateScene(ctx, t.campaignID, existing.ID, in)
			if uerr != nil {
				return sc, uerr
			}
			return sc, errReplaced
		case !errors.Is(err, storage.ErrNotFound):
			return storage.Scene{}, err
		}
		sc, err := t.store.CreateScene(ctx, t.campaignID, in)
		if errors.Is(err, storage.ErrConflict) {
			continue
		}
		return sc, err
	}
	return storage.Scene{}, errors.New("a scene of that name keeps changing; try again")
}

// resolveCast matches names case-insensitively against the cast. It returns
// the ids in the order named (deduplicated), the matched names, and the names
// that match no NPC or more than one.
func resolveCast(cast []storage.Agent, names []string) (ids []uuid.UUID, present, unknown, ambiguous []string) {
	ids = []uuid.UUID{}
	seen := map[uuid.UUID]bool{}
	for _, raw := range names {
		n := strings.TrimSpace(raw)
		if n == "" {
			continue
		}
		var hits []storage.Agent
		for _, a := range cast {
			if strings.EqualFold(a.Name, n) {
				hits = append(hits, a)
			}
		}
		switch len(hits) {
		case 0:
			unknown = append(unknown, n)
		case 1:
			if !seen[hits[0].ID] {
				seen[hits[0].ID] = true
				ids = append(ids, hits[0].ID)
				present = append(present, hits[0].Name)
			}
		default:
			ambiguous = append(ambiguous, n)
		}
	}
	return ids, present, unknown, ambiguous
}

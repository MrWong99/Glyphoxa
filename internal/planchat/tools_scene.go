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
	"github.com/MrWong99/Glyphoxa/internal/textnorm"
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
// queue the way propose_knowledge does. A Planning Call that is open to
// everyone sets it for an exchange in which not every voice was the Game
// Master's (ADR-0074); that exchange's prompt says so
// ([voiceScenesWithheldLine]).
//
// The mark belongs to one exchange. The engine reads it from the ctx of each
// exchange and keeps nothing between two, so the Scene tools can come and go
// within one thread and one call.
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
			line += " Note: " + textnorm.TruncateRunesEllipsis(note, nodeBodyExcerptMax)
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
		b.WriteString("NPC cast: " + textnorm.TruncateRunesEllipsis(castNames(cast), toolResultBudget/2))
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
		"It creates the scene, or updates the scene of the same name: a note or NPC list you give replaces the stored one, " +
		"one you leave out is kept, and an empty note or an empty list clears it. " +
		"During a session the GM switches to a scene, and then only its NPCs answer. " +
		"NPC names must be NPCs of this campaign; unknown names are reported back and left out."
}

func (prepareSceneTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "The scene's name, e.g. \"The Rusty Anchor\"."},
    "note": {"type": "string", "description": "A short GM note: what the place is like, what is going on. Omit it to keep an existing scene's note; \"\" clears it."},
    "npcs": {"type": "array", "items": {"type": "string"}, "description": "Names of the NPCs present in the scene. Omit it to keep an existing scene's NPCs; [] removes them all."}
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
	// Pointers tell an omitted field from an empty one: omitted keeps what an
	// existing Scene holds, "" or [] clears it.
	var a struct {
		Name string    `json:"name"`
		Note *string   `json:"note"`
		NPCs *[]string `json:"npcs"`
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
	edit := sceneEdit{name: name}
	var unknown, ambiguous []string
	if a.Note != nil {
		note := strings.TrimSpace(*a.Note)
		edit.note = &note
	}
	if a.NPCs != nil {
		edit.agentIDs, _, unknown, ambiguous = resolveCast(cast, *a.NPCs)
	}

	verb := "Created"
	sc, err := t.save(ctx, edit)
	if errors.Is(err, errReplaced) {
		verb, err = "Updated", nil
	}
	if err != nil {
		if errors.Is(err, storage.ErrInvalidScene) || errors.Is(err, storage.ErrSceneLimit) {
			return "", fmt.Errorf("prepare_scene: %s", strings.TrimPrefix(err.Error(), "storage: "))
		}
		return "", fmt.Errorf("prepare_scene: %w", err)
	}

	// Name the line-up as saved, so a kept one is reported too.
	castByID := make(map[uuid.UUID]string, len(cast))
	for _, c := range cast {
		castByID[c.ID] = c.Name
	}
	present := make([]string, 0, len(sc.AgentIDs))
	for _, id := range sc.AgentIDs {
		if n, ok := castByID[id]; ok {
			present = append(present, n)
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s the scene %q.", verb, sc.Name)
	if sc.Note != "" {
		fmt.Fprintf(&b, " Note: %s", textnorm.TruncateRunesEllipsis(sc.Note, nodeBodyExcerptMax))
	}
	if len(present) == 0 {
		b.WriteString(" No NPC is in it.")
	} else {
		fmt.Fprintf(&b, " NPCs present: %s.", strings.Join(present, ", "))
	}
	if len(unknown) > 0 {
		fmt.Fprintf(&b, " Not an NPC of this campaign, left out: %s. NPC cast: %s.",
			strings.Join(unknown, ", "), textnorm.TruncateRunesEllipsis(castNames(cast), toolResultBudget/2))
	}
	if len(ambiguous) > 0 {
		fmt.Fprintf(&b, " More than one NPC has this name, left out: %s.", strings.Join(ambiguous, ", "))
	}
	return b.String(), nil
}

// sceneEdit is what one prepare_scene call asks for. A nil note or a nil
// agentIDs was left out of the call: an existing Scene keeps that field, a new
// one starts with it empty.
type sceneEdit struct {
	name     string
	note     *string
	agentIDs []uuid.UUID
}

// input is the full Scene to write, the fields the call left out taken from
// existing.
func (e sceneEdit) input(existing storage.Scene) storage.SceneInput {
	in := storage.SceneInput{
		Name:           e.name,
		Note:           existing.Note,
		AgentIDs:       existing.AgentIDs,
		BackdropMapID:  existing.BackdropMapID,
		BackdropNodeID: existing.BackdropNodeID,
	}
	if e.note != nil {
		in.Note = *e.note
	}
	if e.agentIDs != nil {
		in.AgentIDs = e.agentIDs
	}
	return in
}

// errReplaced marks a save that replaced the Scene of the same name.
var errReplaced = errors.New("replaced")

// save creates the Scene, or updates the one of the same name. A create that
// loses a race to a same-named Scene updates that one instead.
func (t prepareSceneTool) save(ctx context.Context, edit sceneEdit) (storage.Scene, error) {
	for range 2 {
		existing, err := t.store.SceneByName(ctx, t.campaignID, edit.name)
		switch {
		case err == nil:
			sc, uerr := t.store.UpdateScene(ctx, t.campaignID, existing.ID, edit.input(existing))
			if uerr != nil {
				return sc, uerr
			}
			return sc, errReplaced
		case !errors.Is(err, storage.ErrNotFound):
			return storage.Scene{}, err
		}
		sc, err := t.store.CreateScene(ctx, t.campaignID, edit.input(storage.Scene{}))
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

// --- delete_scene -----------------------------------------------------------

type deleteSceneTool struct {
	store      ManagementStore
	campaignID uuid.UUID
}

func (deleteSceneTool) Name() string { return "delete_scene" }

func (deleteSceneTool) Description() string {
	return "Delete a prepared scene from this campaign by name or UUID."
}

func (deleteSceneTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "The scene's name or UUID to delete."}
  },
  "required": ["name"]
}`)
}

func (deleteSceneTool) ReadOnly() bool      { return false }
func (deleteSceneTool) DirectWrite() bool   { return true }
func (deleteSceneTool) SupportsScope() bool { return false }

func (t deleteSceneTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("delete_scene: invalid arguments: %w", err)
	}
	target := strings.TrimSpace(a.Name)
	if target == "" {
		return "", errors.New("delete_scene: name must not be empty")
	}
	var sceneID uuid.UUID
	label := target
	if id, err := uuid.Parse(target); err == nil {
		sceneID = id
	} else {
		sc, err := t.store.SceneByName(ctx, t.campaignID, target)
		if errors.Is(err, storage.ErrNotFound) {
			return "", fmt.Errorf("delete_scene: no scene named %q in this campaign", target)
		}
		if err != nil {
			return "", fmt.Errorf("delete_scene: %w", err)
		}
		sceneID = sc.ID
		label = sc.Name
	}
	if err := t.store.DeleteScene(ctx, t.campaignID, sceneID); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return "", fmt.Errorf("delete_scene: no scene %q found", target)
		}
		return "", fmt.Errorf("delete_scene: %w", err)
	}
	return fmt.Sprintf("Deleted the scene %q.", label), nil
}

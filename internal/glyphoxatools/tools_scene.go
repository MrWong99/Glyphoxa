package glyphoxatools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/textnorm"
)

func (s *Service) characterCast(ctx context.Context, campaignID uuid.UUID) ([]storage.Agent, error) {
	agents, err := s.store.ListAgents(ctx, campaignID)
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

func (s *Service) resolveScene(ctx context.Context, campaignID uuid.UUID, target string) (storage.Scene, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return storage.Scene{}, fmt.Errorf("%w: scene name or id must not be empty", ErrInvalidArgs)
	}
	if id, err := uuid.Parse(target); err == nil {
		sc, gerr := s.store.GetScene(ctx, campaignID, id)
		if errors.Is(gerr, storage.ErrNotFound) {
			return storage.Scene{}, fmt.Errorf("%w: no scene found with id %q", ErrNotFound, target)
		}
		return sc, gerr
	}
	sc, err := s.store.SceneByName(ctx, campaignID, target)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.Scene{}, fmt.Errorf("%w: no scene named %q in this campaign", ErrNotFound, target)
	}
	return sc, err
}

// --- prepare_scene (GM-only) ------------------------------------------------

type sceneEdit struct {
	name     string
	note     *string
	agentIDs []uuid.UUID
}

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

var errSceneReplaced = errors.New("replaced")

func (s *Service) saveScene(ctx context.Context, campaignID uuid.UUID, edit sceneEdit) (storage.Scene, error) {
	for range 2 {
		existing, err := s.store.SceneByName(ctx, campaignID, edit.name)
		switch {
		case err == nil:
			sc, uerr := s.store.UpdateScene(ctx, campaignID, existing.ID, edit.input(existing))
			if uerr != nil {
				return sc, uerr
			}
			return sc, errSceneReplaced
		case !errors.Is(err, storage.ErrNotFound):
			return storage.Scene{}, err
		}
		sc, err := s.store.CreateScene(ctx, campaignID, edit.input(storage.Scene{}))
		if errors.Is(err, storage.ErrConflict) {
			continue
		}
		return sc, err
	}
	return storage.Scene{}, errors.New("a scene of that name keeps changing; try again")
}

func (s *Service) execPrepareScene(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Name string    `json:"name"`
		Note *string   `json:"note"`
		NPCs *[]string `json:"npcs"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	name := strings.TrimSpace(a.Name)
	if name == "" {
		return Result{}, fmt.Errorf("%w: name must not be empty", ErrInvalidArgs)
	}

	cast, err := s.characterCast(ctx, caller.CampaignID)
	if err != nil {
		return Result{}, mapStoreErr("prepare_scene", err)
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
	sc, err := s.saveScene(ctx, caller.CampaignID, edit)
	if errors.Is(err, errSceneReplaced) {
		verb, err = "Updated", nil
	}
	if err != nil {
		if errors.Is(err, storage.ErrInvalidScene) || errors.Is(err, storage.ErrSceneLimit) {
			return Result{}, fmt.Errorf("%w: %s", ErrInvalidArgs, strings.TrimPrefix(err.Error(), "storage: "))
		}
		return Result{}, mapStoreErr("prepare_scene", err)
	}

	castByID := make(map[uuid.UUID]string, len(cast))
	for _, c := range cast {
		castByID[c.ID] = c.Name
	}
	present := make([]string, 0, len(sc.AgentIDs))
	presentNPCs := make([]sceneNPC, 0, len(sc.AgentIDs))
	for _, id := range sc.AgentIDs {
		if n, ok := castByID[id]; ok {
			present = append(present, n)
			presentNPCs = append(presentNPCs, sceneNPC{ID: id.String(), Name: n})
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s the scene %q.", verb, sc.Name)
	if sc.Note != "" {
		fmt.Fprintf(&b, " Note: %s", textnorm.TruncateRunesEllipsis(sc.Note, noteExcerpt))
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
	return Result{
		Data: map[string]any{
			"id":      sc.ID.String(),
			"name":    sc.Name,
			"note":    sc.Note,
			"npcs":    presentNPCs,
			"created": verb == "Created",
			"unknown": unknown,
		},
		Text:    b.String(),
		Targets: map[string]string{"scene_id": sc.ID.String()},
	}, nil
}

// --- delete_scene (GM-only, blocked on SurfaceVoice) ------------------------

func (s *Service) execDeleteScene(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Name string `json:"name"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	target := strings.TrimSpace(a.Name)
	if target == "" {
		return Result{}, fmt.Errorf("%w: name must not be empty", ErrInvalidArgs)
	}
	var sceneID uuid.UUID
	label := target
	if id, err := uuid.Parse(target); err == nil {
		sceneID = id
	} else {
		sc, err := s.store.SceneByName(ctx, caller.CampaignID, target)
		if errors.Is(err, storage.ErrNotFound) {
			return Result{}, fmt.Errorf("%w: no scene named %q in this campaign", ErrNotFound, target)
		}
		if err != nil {
			return Result{}, mapStoreErr("delete_scene", err)
		}
		sceneID = sc.ID
		label = sc.Name
	}
	if err := s.store.DeleteScene(ctx, caller.CampaignID, sceneID); err != nil {
		return Result{}, mapStoreErr("delete_scene", err)
	}
	return Result{
		Data: map[string]any{
			"id":      sceneID.String(),
			"name":    label,
			"deleted": true,
		},
		Text:    fmt.Sprintf("Deleted the scene %q.", label),
		Targets: map[string]string{"scene_id": sceneID.String()},
	}, nil
}

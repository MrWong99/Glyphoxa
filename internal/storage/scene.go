package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Scenes (ADR-0072). A Scene is a prepared place or situation of a Campaign
// with the Character NPCs present in it. The GM switches a live Voice Session
// to a Scene; the live state is a snapshot on the session Manager, so these
// rows are only the prepared Scenes.

// MaxSceneNameRunes bounds a Scene name (the CreateSceneRequest Field Cap).
const MaxSceneNameRunes = 80

// MaxSceneNoteRunes bounds a Scene note (the CreateSceneRequest Field Cap).
// The note reaches the volatile prompt tail of the NPCs present.
const MaxSceneNoteRunes = 600

// MaxSceneAgents bounds a line-up (the CreateSceneRequest Field Cap).
const MaxSceneAgents = 50

// MaxScenesPerCampaign bounds how many Scenes a Campaign holds. Scenes are not
// a Plan Limit of their own (ADR-0072): this cap times max_campaigns bounds a
// Tenant.
const MaxScenesPerCampaign = 100

// ErrSceneLimit is returned when a Campaign already holds MaxScenesPerCampaign
// Scenes.
var ErrSceneLimit = fmt.Errorf("storage: a campaign holds at most %d scenes", MaxScenesPerCampaign)

// ErrInvalidScene is returned for a blank or over-long name or note, or a
// member that is not a Character NPC of the Campaign.
var ErrInvalidScene = errors.New("storage: invalid scene")

// ReservedSceneName is the word that ends the Scene on Discord (`/scene none`)
// and in the Table Action. No Scene may carry it, in any case, or the GM could
// never switch to that Scene by name.
const ReservedSceneName = "none"

// ErrSceneNameReserved is the ErrInvalidScene case of a Scene named
// ReservedSceneName.
var ErrSceneNameReserved = fmt.Errorf("%w: a Scene cannot have the name %q, the word that ends the Scene",
	ErrInvalidScene, ReservedSceneName)

// ErrSceneAgentInvalid is the ErrInvalidScene case of a member that is not a
// Character NPC of the Campaign; errors.Is matches both.
var ErrSceneAgentInvalid = fmt.Errorf("%w: only Character NPCs of this Campaign can be in a Scene", ErrInvalidScene)

// Scene is one prepared Scene. AgentIDs is the line-up in agent-name order,
// never nil.
type Scene struct {
	ID         uuid.UUID
	CampaignID uuid.UUID
	Name       string
	Note       string
	AgentIDs   []uuid.UUID
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// SceneInput is a Scene's editable content: CreateScene and UpdateScene take
// the whole of it (the line-up is replaced, not patched).
type SceneInput struct {
	Name     string
	Note     string
	AgentIDs []uuid.UUID
}

// Validate reports why in cannot be saved as a Scene, before any member is
// checked against the Campaign: the ErrInvalidScene cases of the name, the
// note and the line-up size. CreateScene and UpdateScene apply the same rules.
func (in SceneInput) Validate() error {
	_, err := in.clean()
	return err
}

func (in SceneInput) clean() (SceneInput, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return SceneInput{}, fmt.Errorf("%w: a Scene needs a name", ErrInvalidScene)
	}
	if strings.EqualFold(name, ReservedSceneName) {
		return SceneInput{}, ErrSceneNameReserved
	}
	if len([]rune(name)) > MaxSceneNameRunes {
		return SceneInput{}, fmt.Errorf("%w: a Scene name is at most %d characters", ErrInvalidScene, MaxSceneNameRunes)
	}
	note := strings.TrimSpace(in.Note)
	if len([]rune(note)) > MaxSceneNoteRunes {
		return SceneInput{}, fmt.Errorf("%w: a Scene note is at most %d characters", ErrInvalidScene, MaxSceneNoteRunes)
	}
	ids := make([]uuid.UUID, 0, len(in.AgentIDs))
	seen := make(map[uuid.UUID]struct{}, len(in.AgentIDs))
	for _, id := range in.AgentIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) > MaxSceneAgents {
		return SceneInput{}, fmt.Errorf("%w: a Scene has at most %d NPCs", ErrInvalidScene, MaxSceneAgents)
	}
	return SceneInput{Name: name, Note: note, AgentIDs: ids}, nil
}

const sceneSelect = `SELECT s.id, s.campaign_id, s.name, s.note, s.created_at, s.updated_at,
        COALESCE(array_agg(a.id ORDER BY lower(a.name), a.id)
                 FILTER (WHERE a.id IS NOT NULL), '{}') AS agent_ids
   FROM scene s
   LEFT JOIN scene_agent sa ON sa.scene_id = s.id
   LEFT JOIN agents a ON a.id = sa.agent_id
  WHERE s.campaign_id = $1`

const sceneGroupOrder = ` GROUP BY s.id ORDER BY lower(s.name), s.id`

func scanScenes(rows pgx.Rows) ([]Scene, error) {
	defer rows.Close()
	var out []Scene
	for rows.Next() {
		var sc Scene
		if err := rows.Scan(&sc.ID, &sc.CampaignID, &sc.Name, &sc.Note, &sc.CreatedAt, &sc.UpdatedAt, &sc.AgentIDs); err != nil {
			return nil, fmt.Errorf("storage: scan scene: %w", err)
		}
		if sc.AgentIDs == nil {
			sc.AgentIDs = []uuid.UUID{}
		}
		out = append(out, sc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: scenes: %w", err)
	}
	return out, nil
}

// ListScenes returns a Campaign's Scenes in case-insensitive name order.
func (s *Store) ListScenes(ctx context.Context, campaignID uuid.UUID) ([]Scene, error) {
	rows, err := s.db.Query(ctx, sceneSelect+sceneGroupOrder, campaignID)
	if err != nil {
		return nil, fmt.Errorf("storage: list scenes: %w", err)
	}
	return scanScenes(rows)
}

// GetScene returns one Scene of the Campaign; ErrNotFound for an unknown id or
// another Campaign's Scene.
func (s *Store) GetScene(ctx context.Context, campaignID, id uuid.UUID) (Scene, error) {
	rows, err := s.db.Query(ctx, sceneSelect+` AND s.id = $2`+sceneGroupOrder, campaignID, id)
	if err != nil {
		return Scene{}, fmt.Errorf("storage: get scene %s: %w", id, err)
	}
	return oneScene(rows)
}

// SceneByName returns the Campaign's Scene of that name, case-insensitively;
// ErrNotFound when there is none.
func (s *Store) SceneByName(ctx context.Context, campaignID uuid.UUID, name string) (Scene, error) {
	rows, err := s.db.Query(ctx, sceneSelect+` AND lower(s.name) = lower($2)`+sceneGroupOrder,
		campaignID, strings.TrimSpace(name))
	if err != nil {
		return Scene{}, fmt.Errorf("storage: scene by name: %w", err)
	}
	return oneScene(rows)
}

func oneScene(rows pgx.Rows) (Scene, error) {
	scenes, err := scanScenes(rows)
	if err != nil {
		return Scene{}, err
	}
	if len(scenes) == 0 {
		return Scene{}, ErrNotFound
	}
	return scenes[0], nil
}

// CreateScene prepares a Scene. ErrInvalidScene for a blank name or a member
// that is not a Character NPC of the Campaign; ErrConflict when the Campaign
// already has a Scene of that name (case-insensitive).
func (s *Store) CreateScene(ctx context.Context, campaignID uuid.UUID, in SceneInput) (Scene, error) {
	in, err := in.clean()
	if err != nil {
		return Scene{}, err
	}
	var id uuid.UUID
	err = s.InTx(ctx, func(tx *Store) error {
		// Serialize creates per Campaign so the count below is exact.
		if _, err := tx.db.Exec(ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended('scene:' || $1::text, 0))`, campaignID); err != nil {
			return fmt.Errorf("storage: create scene: lock: %w", err)
		}
		var n int
		if err := tx.db.QueryRow(ctx,
			`SELECT count(*) FROM scene WHERE campaign_id = $1`, campaignID).Scan(&n); err != nil {
			return fmt.Errorf("storage: create scene: count: %w", err)
		}
		if n >= MaxScenesPerCampaign {
			return ErrSceneLimit
		}
		if err := tx.db.QueryRow(ctx,
			`INSERT INTO scene (campaign_id, name, note) VALUES ($1, $2, $3) RETURNING id`,
			campaignID, in.Name, in.Note).Scan(&id); err != nil {
			return sceneWriteErr("create", err)
		}
		return tx.setSceneAgentsTx(ctx, campaignID, id, in.AgentIDs)
	})
	if err != nil {
		return Scene{}, err
	}
	return s.GetScene(ctx, campaignID, id)
}

// UpdateScene replaces a Scene's name, note and line-up in one transaction:
// a refused member leaves the Scene as it was. Same failures as CreateScene,
// plus ErrNotFound for an unknown id.
func (s *Store) UpdateScene(ctx context.Context, campaignID, id uuid.UUID, in SceneInput) (Scene, error) {
	in, err := in.clean()
	if err != nil {
		return Scene{}, err
	}
	err = s.InTx(ctx, func(tx *Store) error {
		tag, err := tx.db.Exec(ctx,
			`UPDATE scene SET name = $3, note = $4, updated_at = now()
			  WHERE id = $1 AND campaign_id = $2`,
			id, campaignID, in.Name, in.Note)
		if err != nil {
			return sceneWriteErr("update", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if _, err := tx.db.Exec(ctx, `DELETE FROM scene_agent WHERE scene_id = $1`, id); err != nil {
			return fmt.Errorf("storage: update scene %s: clear line-up: %w", id, err)
		}
		return tx.setSceneAgentsTx(ctx, campaignID, id, in.AgentIDs)
	})
	if err != nil {
		return Scene{}, err
	}
	return s.GetScene(ctx, campaignID, id)
}

// setSceneAgentsTx inserts the line-up, admitting only Character NPCs of the
// Campaign. The insert selects from agents with that filter, so a Butler, a
// foreign Agent or an unknown id is simply not inserted; a short count is the
// refusal (and the caller's transaction rolls back).
func (s *Store) setSceneAgentsTx(ctx context.Context, campaignID, sceneID uuid.UUID, agentIDs []uuid.UUID) error {
	if len(agentIDs) == 0 {
		return nil
	}
	tag, err := s.db.Exec(ctx,
		`INSERT INTO scene_agent (scene_id, agent_id)
		 SELECT $1, a.id FROM agents a
		  WHERE a.id = ANY($3::uuid[]) AND a.campaign_id = $2 AND a.agent_role = 'character'`,
		sceneID, campaignID, agentIDs)
	if err != nil {
		return fmt.Errorf("storage: scene %s line-up: %w", sceneID, err)
	}
	if tag.RowsAffected() != int64(len(agentIDs)) {
		return ErrSceneAgentInvalid
	}
	return nil
}

func sceneWriteErr(op string, err error) error {
	if code, ok := pgErrCode(err); ok && code == pgUniqueViolation {
		return ErrConflict
	}
	return fmt.Errorf("storage: %s scene: %w", op, err)
}

// DeleteScene removes a Scene and its line-up. The NPCs are untouched.
func (s *Store) DeleteScene(ctx context.Context, campaignID, id uuid.UUID) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM scene WHERE id = $1 AND campaign_id = $2`, id, campaignID)
	if err != nil {
		return fmt.Errorf("storage: delete scene %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

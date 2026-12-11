package session

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// Scenes in the live Voice Session (ADR-0072). The GM switches the session to
// one of the Campaign's prepared Scenes; with one active, exactly its Character
// NPCs answer and every other Character NPC is off scene. Off scene is a layer
// beside the GM mute set: [Manager.Muted] ORs the two, which is the whole
// enforcement on the voice path, while [Manager.MutedAgentIDs] keeps reporting
// manual mutes only. The Butler and Stand-ins are never affected.
//
// The live Scene is a snapshot taken at the switch, held in memory like the
// mute set and gone with the session: editing or deleting the Scene later
// changes nothing until the GM switches again.

// SceneStore loads the Scene a switch snapshots. *storage.Store satisfies it.
type SceneStore interface {
	GetScene(ctx context.Context, campaignID, id uuid.UUID) (storage.Scene, error)
}

// SceneMember is one Character NPC present in the active Scene.
type SceneMember struct {
	ID   string
	Name string
}

// ActiveScene is the snapshot of the Scene a live session is switched to.
// Members are in agent-name order.
type ActiveScene struct {
	ID      string
	Name    string
	Note    string
	Members []SceneMember
}

// AgentIDs returns the ids of the NPCs present, in member order.
func (s *ActiveScene) AgentIDs() []string {
	if s == nil {
		return nil
	}
	ids := make([]string, 0, len(s.Members))
	for _, m := range s.Members {
		ids = append(ids, m.ID)
	}
	return ids
}

// SceneState is the scene layer of a live session: the active Scene (nil when
// none) and the sorted ids of the Character NPCs it leaves out (nil when none).
type SceneState struct {
	Active      *ActiveScene
	OffAgentIDs []string
}

// SetScene switches this session to the Scene sceneID of its Campaign, or ends
// the Scene when sceneID is "". An unknown id, or one of another Campaign, is
// ErrSceneNotFound. The off-scene set is the voiced Character NPCs (the same
// chokepoint the mute uses) minus the Scene's members.
//
// Session-atomic like SetAgentMute: the reads run with no lock held, the
// snapshot is written only if this handle's session is still active, and the
// write-then-publish runs under pubMu so it is ordered against the mute ops.
func (l *LiveSession) SetScene(ctx context.Context, sceneID string) (SceneState, error) {
	if err := l.revalidate(nil); err != nil {
		return SceneState{}, err
	}
	var (
		snap *ActiveScene
		off  map[string]struct{}
	)
	if sceneID != "" {
		var err error
		snap, off, err = l.loadScene(ctx, sceneID)
		if err != nil {
			return SceneState{}, err
		}
	}

	l.as.pubMu.Lock()
	defer l.as.pubMu.Unlock()

	var (
		st       SceneState
		newlyOff []string
	)
	if err := l.revalidate(func() {
		// Read against the set this write replaces, under the same lock.
		newlyOff = newlyOffScene(l.as.offScene, off)
		l.as.scene, l.as.offScene = snap, off
		st = sceneStateLocked(l.as)
	}); err != nil {
		return SceneState{}, err
	}
	ev := voiceevent.SceneChanged{At: time.Now(), AgentIDs: []string{}, OffAgentIDs: []string{}, NewlyOffAgentIDs: newlyOff}
	if st.Active != nil {
		ev.SceneID, ev.Name, ev.AgentIDs = st.Active.ID, st.Active.Name, st.Active.AgentIDs()
	}
	if st.OffAgentIDs != nil {
		ev.OffAgentIDs = append([]string(nil), st.OffAgentIDs...)
	}
	l.as.bus.Publish(ev)
	return st, nil
}

// loadScene reads the Scene and the roster and builds the snapshot.
func (l *LiveSession) loadScene(ctx context.Context, sceneID string) (*ActiveScene, map[string]struct{}, error) {
	id, err := uuid.Parse(sceneID)
	if err != nil || l.m.scenes == nil {
		return nil, nil, ErrSceneNotFound
	}
	sc, err := l.m.scenes.GetScene(ctx, l.as.campaignID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil, ErrSceneNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("session: load scene: %w", err)
	}
	agents, err := l.m.store.ListAgents(ctx, l.as.campaignID)
	if err != nil {
		return nil, nil, fmt.Errorf("session: list agents for scene: %w", err)
	}
	voiced := voicedAgents(agents)
	byID := make(map[uuid.UUID]storage.Agent, len(voiced))
	for _, a := range voiced {
		byID[a.ID] = a
	}
	snap := &ActiveScene{ID: sc.ID.String(), Name: sc.Name, Note: sc.Note, Members: []SceneMember{}}
	present := make(map[uuid.UUID]struct{}, len(sc.AgentIDs))
	for _, mid := range sc.AgentIDs {
		a, ok := byID[mid]
		if !ok {
			continue
		}
		present[mid] = struct{}{}
		snap.Members = append(snap.Members, SceneMember{ID: mid.String(), Name: a.Name})
	}
	off := map[string]struct{}{}
	for _, a := range voiced {
		if _, in := present[a.ID]; !in {
			off[a.ID.String()] = struct{}{}
		}
	}
	return snap, off, nil
}

// Scene reads this session's scene layer; the zero SceneState when the handle
// is stale.
func (l *LiveSession) Scene() SceneState {
	var st SceneState
	if err := l.revalidate(func() { st = sceneStateLocked(l.as) }); err != nil {
		return SceneState{}
	}
	return st
}

// sceneStateLocked copies the scene layer out. Caller holds Manager.mu.
func sceneStateLocked(as *activeSession) SceneState {
	if as.scene == nil {
		return SceneState{}
	}
	cp := *as.scene
	cp.Members = append([]SceneMember(nil), as.scene.Members...)
	return SceneState{Active: &cp, OffAgentIDs: sortedSet(as.offScene)}
}

// newlyOffScene returns the sorted ids in next that are not in prev: the NPCs
// a switch takes off scene. Never nil.
func newlyOffScene(prev, next map[string]struct{}) []string {
	ids := make([]string, 0, len(next))
	for id := range next {
		if _, was := prev[id]; !was {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func sortedSet(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// SetScene routes to [LiveSession.SetScene] on tenantID's session; no session
// for that Tenant is ErrNoActiveSession.
func (m *Manager) SetScene(ctx context.Context, tenantID uuid.UUID, sceneID string) (SceneState, error) {
	l := m.Live(tenantID)
	if l == nil {
		return SceneState{}, ErrNoActiveSession
	}
	return l.SetScene(ctx, sceneID)
}

// Scene reads tenantID's scene layer: the zero SceneState when idle or when no
// Scene is active. known says whether the answer is the live layer: true while
// this Manager hosts the Tenant's session, false when idle. It backs
// GetSession's active_scene, off_scene_agent_ids and scene_known.
func (m *Manager) Scene(tenantID uuid.UUID) (st SceneState, known bool) {
	l := m.Live(tenantID)
	if l == nil {
		return SceneState{}, false
	}
	return l.Scene(), true
}

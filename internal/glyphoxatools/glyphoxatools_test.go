package glyphoxatools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
)

// fakeStore is an in-memory Store implementation for unit tests.
type fakeStore struct {
	campaign   storage.Campaign
	agents     []storage.Agent
	grants     map[uuid.UUID][]storage.ToolGrant
	chars      []storage.Character
	scenes     []storage.Scene
	nodes      []storage.KGNode
	edges      []storage.KGEdge
	nodeTags   map[uuid.UUID][]string
	proposals  []storage.KnowledgeProposal
	sessions   []storage.VoiceSession
	activeRecs map[uuid.UUID]storage.VoiceSessionRecording
	highlights []storage.Highlight
	maps       []storage.CampaignMap
	pins       []storage.MapPin
	markers    map[uuid.UUID]storage.PartyMarker

	lastCampaignUpdate storage.CampaignUpdate
	lastStandInUpdate  *storage.CharacterStandInUpdate
	renamedAgentNodes  int
}

func newFakeStore(tenantID, campaignID uuid.UUID) *fakeStore {
	return &fakeStore{
		campaign: storage.Campaign{
			ID:                      campaignID,
			TenantID:                tenantID,
			Name:                    "Ironhaven",
			System:                  "D&D 5e",
			Language:                "en",
			RecapStyle:              "secret GM recap instructions",
			HighlightBar:            7.5,
			HighlightConfirmWindows: 3,
			TapeArmed:               true,
		},
		grants:     map[uuid.UUID][]storage.ToolGrant{},
		nodeTags:   map[uuid.UUID][]string{},
		activeRecs: map[uuid.UUID]storage.VoiceSessionRecording{},
		markers:    map[uuid.UUID]storage.PartyMarker{},
	}
}

func (f *fakeStore) GetCampaignInTenant(_ context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	if f.campaign.TenantID != tenantID || f.campaign.ID != id {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return f.campaign, nil
}

func (f *fakeStore) UpdateCampaign(_ context.Context, c storage.CampaignUpdate) (storage.Campaign, error) {
	if f.campaign.TenantID != c.TenantID || f.campaign.ID != c.ID {
		return storage.Campaign{}, storage.ErrNotFound
	}
	f.lastCampaignUpdate = c
	f.campaign.Name = c.Name
	f.campaign.System = c.System
	f.campaign.Language = c.Language
	if c.RecapStyle != nil {
		f.campaign.RecapStyle = *c.RecapStyle
	}
	if c.HighlightBar != nil {
		f.campaign.HighlightBar = *c.HighlightBar
	}
	if c.HighlightConfirmWindows != nil {
		f.campaign.HighlightConfirmWindows = *c.HighlightConfirmWindows
	}
	if c.TapeArmed != nil {
		f.campaign.TapeArmed = *c.TapeArmed
	}
	return f.campaign, nil
}

func (f *fakeStore) ListAgents(_ context.Context, campaignID uuid.UUID) ([]storage.Agent, error) {
	var out []storage.Agent
	for _, a := range f.agents {
		if a.CampaignID == campaignID {
			out = append(out, a)
		}
	}
	return out, nil
}

func (f *fakeStore) GetAgent(_ context.Context, id uuid.UUID) (storage.Agent, error) {
	for _, a := range f.agents {
		if a.ID == id {
			return a, nil
		}
	}
	return storage.Agent{}, storage.ErrNotFound
}

func (f *fakeStore) CreateAgentWithNPCNode(_ context.Context, a storage.NewAgent) (uuid.UUID, error) {
	id := uuid.New()
	f.agents = append(f.agents, storage.Agent{
		ID:          id,
		CampaignID:  a.CampaignID,
		Role:        a.Role,
		Name:        a.Name,
		Title:       a.Title,
		Persona:     a.Persona,
		Voice:       a.Voice,
		AddressOnly: a.AddressOnly,
		Aliases:     a.Aliases,
	})
	return id, nil
}

func (f *fakeStore) UpdateAgent(_ context.Context, u storage.AgentUpdate) (storage.Agent, error) {
	for i, a := range f.agents {
		if a.ID == u.ID && a.CampaignID == u.CampaignID {
			a.Name = u.Name
			a.Title = u.Title
			a.Persona = u.Persona
			a.Voice = u.Voice
			a.Aliases = u.Aliases
			a.AddressOnly = u.AddressOnly
			if a.Role == storage.AgentRoleButler {
				a.AddressOnly = true
			}
			f.agents[i] = a
			return a, nil
		}
	}
	return storage.Agent{}, storage.ErrNotFound
}

func (f *fakeStore) RenameAgentNode(_ context.Context, _, _ uuid.UUID, _, _ string) error {
	f.renamedAgentNodes++
	return nil
}

func (f *fakeStore) DeleteAgent(_ context.Context, campaignID, id uuid.UUID) error {
	for i, a := range f.agents {
		if a.ID == id && a.CampaignID == campaignID {
			if a.Role == storage.AgentRoleButler {
				return storage.ErrButlerUndeletable
			}
			f.agents = append(f.agents[:i], f.agents[i+1:]...)
			return nil
		}
	}
	return storage.ErrNotFound
}

func (f *fakeStore) ListToolGrants(_ context.Context, agentID uuid.UUID) ([]storage.ToolGrant, error) {
	return append([]storage.ToolGrant(nil), f.grants[agentID]...), nil
}

func (f *fakeStore) UpsertToolGrant(_ context.Context, g storage.NewToolGrant) error {
	list := f.grants[g.AgentID]
	for i, ex := range list {
		if ex.ToolName == g.ToolName {
			list[i].Config = g.Config
			f.grants[g.AgentID] = list
			return nil
		}
	}
	f.grants[g.AgentID] = append(list, storage.ToolGrant{
		ID:       uuid.New(),
		AgentID:  g.AgentID,
		ToolName: g.ToolName,
		Config:   g.Config,
	})
	return nil
}

func (f *fakeStore) DeleteToolGrant(_ context.Context, agentID uuid.UUID, toolName string) error {
	list := f.grants[agentID]
	for i, ex := range list {
		if ex.ToolName == toolName {
			f.grants[agentID] = append(list[:i], list[i+1:]...)
			return nil
		}
	}
	return storage.ErrNotFound
}

func (f *fakeStore) ListCharacters(_ context.Context, campaignID uuid.UUID) ([]storage.Character, error) {
	var out []storage.Character
	for _, c := range f.chars {
		if c.CampaignID == campaignID {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeStore) GetCharacter(_ context.Context, campaignID, id uuid.UUID) (storage.Character, error) {
	for _, c := range f.chars {
		if c.CampaignID == campaignID && c.ID == id {
			return c, nil
		}
	}
	return storage.Character{}, storage.ErrNotFound
}

func (f *fakeStore) CreateCharacter(_ context.Context, n storage.NewCharacter) (uuid.UUID, error) {
	for _, c := range f.chars {
		if c.CampaignID == n.CampaignID && c.DiscordUserID == n.DiscordUserID {
			return uuid.Nil, storage.ErrConflict
		}
	}
	id := uuid.New()
	f.chars = append(f.chars, storage.Character{
		ID:            id,
		CampaignID:    n.CampaignID,
		Name:          n.Name,
		Aliases:       n.Aliases,
		DiscordUserID: n.DiscordUserID,
		StandInVoice:  n.StandInVoice,
	})
	return id, nil
}

func (f *fakeStore) UpdateCharacter(_ context.Context, u storage.CharacterUpdate) (storage.Character, error) {
	for i, c := range f.chars {
		if c.ID == u.ID && c.CampaignID == u.CampaignID {
			c.Name = u.Name
			c.Aliases = u.Aliases
			c.DiscordUserID = u.DiscordUserID
			f.chars[i] = c
			return c, nil
		}
	}
	return storage.Character{}, storage.ErrNotFound
}

func (f *fakeStore) SetCharacterStandIn(_ context.Context, u storage.CharacterStandInUpdate) (storage.Character, error) {
	cp := u
	f.lastStandInUpdate = &cp
	for i, c := range f.chars {
		if c.ID == u.ID && c.CampaignID == u.CampaignID {
			if u.Voice != nil {
				c.StandInVoice = *u.Voice
			}
			if u.Consent != nil {
				c.StandInConsent = *u.Consent
			}
			f.chars[i] = c
			return c, nil
		}
	}
	return storage.Character{}, storage.ErrNotFound
}

func (f *fakeStore) DeleteCharacter(_ context.Context, campaignID, id uuid.UUID) error {
	for i, c := range f.chars {
		if c.ID == id && c.CampaignID == campaignID {
			f.chars = append(f.chars[:i], f.chars[i+1:]...)
			return nil
		}
	}
	return storage.ErrNotFound
}

func (f *fakeStore) ListScenes(_ context.Context, campaignID uuid.UUID) ([]storage.Scene, error) {
	var out []storage.Scene
	for _, sc := range f.scenes {
		if sc.CampaignID == campaignID {
			out = append(out, sc)
		}
	}
	return out, nil
}

func (f *fakeStore) GetScene(_ context.Context, campaignID, id uuid.UUID) (storage.Scene, error) {
	for _, sc := range f.scenes {
		if sc.CampaignID == campaignID && sc.ID == id {
			return sc, nil
		}
	}
	return storage.Scene{}, storage.ErrNotFound
}

func (f *fakeStore) SceneByName(_ context.Context, campaignID uuid.UUID, name string) (storage.Scene, error) {
	for _, sc := range f.scenes {
		if sc.CampaignID == campaignID && strings.EqualFold(sc.Name, name) {
			return sc, nil
		}
	}
	return storage.Scene{}, storage.ErrNotFound
}

func (f *fakeStore) CreateScene(_ context.Context, campaignID uuid.UUID, in storage.SceneInput) (storage.Scene, error) {
	if err := in.Validate(); err != nil {
		return storage.Scene{}, err
	}
	for _, sc := range f.scenes {
		if sc.CampaignID == campaignID && strings.EqualFold(sc.Name, in.Name) {
			return storage.Scene{}, storage.ErrConflict
		}
	}
	sc := storage.Scene{
		ID:             uuid.New(),
		CampaignID:     campaignID,
		Name:           strings.TrimSpace(in.Name),
		Note:           strings.TrimSpace(in.Note),
		AgentIDs:       in.AgentIDs,
		BackdropMapID:  in.BackdropMapID,
		BackdropNodeID: in.BackdropNodeID,
	}
	f.scenes = append(f.scenes, sc)
	return sc, nil
}

func (f *fakeStore) UpdateScene(_ context.Context, campaignID, id uuid.UUID, in storage.SceneInput) (storage.Scene, error) {
	if err := in.Validate(); err != nil {
		return storage.Scene{}, err
	}
	for i, sc := range f.scenes {
		if sc.CampaignID == campaignID && sc.ID == id {
			sc.Name = strings.TrimSpace(in.Name)
			sc.Note = strings.TrimSpace(in.Note)
			sc.AgentIDs = in.AgentIDs
			sc.BackdropMapID = in.BackdropMapID
			sc.BackdropNodeID = in.BackdropNodeID
			f.scenes[i] = sc
			return sc, nil
		}
	}
	return storage.Scene{}, storage.ErrNotFound
}

func (f *fakeStore) DeleteScene(_ context.Context, campaignID, id uuid.UUID) error {
	for i, sc := range f.scenes {
		if sc.CampaignID == campaignID && sc.ID == id {
			f.scenes = append(f.scenes[:i], f.scenes[i+1:]...)
			return nil
		}
	}
	return storage.ErrNotFound
}

func (f *fakeStore) ListNodes(_ context.Context, campaignID uuid.UUID) ([]storage.KGNode, error) {
	var out []storage.KGNode
	for _, n := range f.nodes {
		if n.CampaignID == campaignID {
			out = append(out, n)
		}
	}
	return out, nil
}

func (f *fakeStore) CreateNodeWithAspects(_ context.Context, n storage.NewKGNode, aspects []storage.NewKGNodeAspect) (storage.KGNode, error) {
	created := storage.KGNode{
		ID:         uuid.New(),
		CampaignID: n.CampaignID,
		Type:       n.Type,
		Name:       n.Name,
		Body:       n.Body,
		GMPrivate:  n.GMPrivate,
	}
	for _, a := range aspects {
		created.Aspects = append(created.Aspects, storage.KGNodeAspect{
			ID:        uuid.New(),
			Key:       a.Key,
			Value:     a.Value,
			GMPrivate: a.GMPrivate,
		})
	}
	f.nodes = append(f.nodes, created)
	return created, nil
}

func (f *fakeStore) UpdateNodeWithAspects(_ context.Context, u storage.KGNodeUpdate, w storage.KGNodeAspectWrite) (storage.KGNode, error) {
	for i, n := range f.nodes {
		if n.ID == u.ID && n.CampaignID == u.CampaignID {
			n.Name = u.Name
			n.Body = u.Body
			n.GMPrivate = u.GMPrivate
			n.Aspects = nil
			for _, a := range w.Rows {
				id := a.ID
				if id == uuid.Nil {
					id = uuid.New()
				}
				n.Aspects = append(n.Aspects, storage.KGNodeAspect{
					ID:        id,
					Key:       a.Key,
					Value:     a.Value,
					GMPrivate: a.GMPrivate,
				})
			}
			f.nodes[i] = n
			return n, nil
		}
	}
	return storage.KGNode{}, storage.ErrNotFound
}

func (f *fakeStore) DeleteNode(_ context.Context, campaignID, id uuid.UUID) (string, error) {
	for i, n := range f.nodes {
		if n.ID == id && n.CampaignID == campaignID {
			key := n.PortraitBlobKey
			f.nodes = append(f.nodes[:i], f.nodes[i+1:]...)
			return key, nil
		}
	}
	return "", storage.ErrNotFound
}

func (f *fakeStore) SetNodeTags(_ context.Context, _, nodeID uuid.UUID, tags []string) error {
	f.nodeTags[nodeID] = cleanStrings(tags)
	return nil
}

func (f *fakeStore) CreateEdge(_ context.Context, e storage.NewKGEdge) (storage.KGEdge, error) {
	for _, ex := range f.edges {
		if ex.CampaignID == e.CampaignID && ex.FromNodeID == e.FromNodeID && ex.ToNodeID == e.ToNodeID && ex.Type == e.Type {
			return storage.KGEdge{}, storage.ErrConflict
		}
	}
	created := storage.KGEdge{
		ID:         uuid.New(),
		CampaignID: e.CampaignID,
		FromNodeID: e.FromNodeID,
		ToNodeID:   e.ToNodeID,
		Type:       e.Type,
	}
	f.edges = append(f.edges, created)
	return created, nil
}

func (f *fakeStore) UpdateEdgeDetails(_ context.Context, campaignID, id uuid.UUID, note string, disposition int) (storage.KGEdge, error) {
	for i, ex := range f.edges {
		if ex.CampaignID == campaignID && ex.ID == id {
			ex.Note = note
			ex.Disposition = disposition
			f.edges[i] = ex
			return ex, nil
		}
	}
	return storage.KGEdge{}, storage.ErrNotFound
}

func (f *fakeStore) DeleteEdge(_ context.Context, campaignID, id uuid.UUID) error {
	for i, ex := range f.edges {
		if ex.CampaignID == campaignID && ex.ID == id {
			f.edges = append(f.edges[:i], f.edges[i+1:]...)
			return nil
		}
	}
	return storage.ErrNotFound
}

func (f *fakeStore) NodeEdges(_ context.Context, campaignID, nodeID uuid.UUID) ([]storage.KGEdgeWithNodes, []storage.KGEdgeWithNodes, error) {
	var out, in []storage.KGEdgeWithNodes
	for _, ex := range f.edges {
		if ex.CampaignID != campaignID {
			continue
		}
		if ex.FromNodeID == nodeID {
			out = append(out, storage.KGEdgeWithNodes{KGEdge: ex})
		}
		if ex.ToNodeID == nodeID {
			in = append(in, storage.KGEdgeWithNodes{KGEdge: ex})
		}
	}
	return out, in, nil
}

func (f *fakeStore) ListPendingKnowledgeProposals(_ context.Context, campaignID uuid.UUID) ([]storage.KnowledgeProposal, error) {
	var out []storage.KnowledgeProposal
	for _, p := range f.proposals {
		if p.CampaignID == campaignID && p.Status == "pending" {
			out = append(out, p)
		}
	}
	return out, nil
}

func (f *fakeStore) GetVoiceSession(_ context.Context, id uuid.UUID) (storage.VoiceSession, error) {
	for _, vs := range f.sessions {
		if vs.ID == id {
			return vs, nil
		}
	}
	return storage.VoiceSession{}, storage.ErrNotFound
}

func (f *fakeStore) ListVoiceSessions(_ context.Context, campaignID uuid.UUID, limit int) ([]storage.VoiceSession, error) {
	var out []storage.VoiceSession
	for _, vs := range f.sessions {
		if vs.CampaignID == campaignID {
			out = append(out, vs)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (f *fakeStore) GetRunningVoiceSession(_ context.Context, campaignID uuid.UUID) (storage.VoiceSession, error) {
	for _, vs := range f.sessions {
		if vs.CampaignID == campaignID && vs.Status == storage.VoiceSessionRunning {
			return vs, nil
		}
	}
	return storage.VoiceSession{}, storage.ErrNotFound
}

func (f *fakeStore) GetLatestVoiceSession(_ context.Context, campaignID uuid.UUID) (storage.VoiceSession, error) {
	for _, vs := range f.sessions {
		if vs.CampaignID == campaignID {
			return vs, nil
		}
	}
	return storage.VoiceSession{}, storage.ErrNotFound
}

func (f *fakeStore) ListHighlights(_ context.Context, tenantID, voiceSessionID uuid.UUID) ([]storage.Highlight, error) {
	var out []storage.Highlight
	for _, h := range f.highlights {
		if h.TenantID == tenantID && h.VoiceSessionID == voiceSessionID {
			out = append(out, h)
		}
	}
	return out, nil
}

func (f *fakeStore) SearchPromotedHighlights(_ context.Context, tenantID, campaignID uuid.UUID, query string, limit int) ([]storage.Highlight, error) {
	q := strings.ToLower(query)
	var out []storage.Highlight
	for _, h := range f.highlights {
		if h.TenantID == tenantID && h.CampaignID == campaignID && h.Status == storage.HighlightPromoted {
			if strings.Contains(strings.ToLower(h.Excerpt+" "+h.Reason), q) {
				out = append(out, h)
				if limit > 0 && len(out) >= limit {
					break
				}
			}
		}
	}
	return out, nil
}

func (f *fakeStore) ListMaps(_ context.Context, campaignID uuid.UUID) ([]storage.CampaignMap, error) {
	var out []storage.CampaignMap
	for _, m := range f.maps {
		if m.CampaignID == campaignID {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeStore) ListPlayerMaps(_ context.Context, campaignID uuid.UUID) ([]storage.CampaignMap, error) {
	var out []storage.CampaignMap
	for _, m := range f.maps {
		if m.CampaignID == campaignID && !m.GMPrivate {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeStore) GetMap(_ context.Context, campaignID, id uuid.UUID) (storage.CampaignMap, error) {
	for _, m := range f.maps {
		if m.CampaignID == campaignID && m.ID == id {
			return m, nil
		}
	}
	return storage.CampaignMap{}, storage.ErrNotFound
}

func (f *fakeStore) ResolveMapByName(_ context.Context, campaignID uuid.UUID, name string) (storage.CampaignMap, error) {
	var hits []storage.CampaignMap
	for _, m := range f.maps {
		if m.CampaignID == campaignID && strings.EqualFold(m.Name, name) {
			hits = append(hits, m)
		}
	}
	if len(hits) == 0 {
		return storage.CampaignMap{}, storage.ErrNotFound
	}
	if len(hits) > 1 {
		return storage.CampaignMap{}, storage.ErrConflict
	}
	return hits[0], nil
}

func (f *fakeStore) ResolveMapByExternalID(_ context.Context, campaignID uuid.UUID, source, extID string) (storage.CampaignMap, error) {
	for _, m := range f.maps {
		if m.CampaignID == campaignID && m.ExternalSource == source && m.ExternalID == extID {
			return m, nil
		}
	}
	return storage.CampaignMap{}, storage.ErrNotFound
}

func (f *fakeStore) ListPins(_ context.Context, campaignID, mapID uuid.UUID) ([]storage.MapPin, error) {
	var out []storage.MapPin
	for _, p := range f.pins {
		if p.CampaignID == campaignID && p.MapID == mapID {
			out = append(out, p)
		}
	}
	return out, nil
}

func (f *fakeStore) ListPlayerPins(_ context.Context, campaignID, mapID uuid.UUID) ([]storage.MapPin, error) {
	var out []storage.MapPin
	for _, p := range f.pins {
		if p.CampaignID == campaignID && p.MapID == mapID && !p.Hidden() {
			out = append(out, p)
		}
	}
	return out, nil
}

func (f *fakeStore) GetPin(_ context.Context, campaignID, id uuid.UUID) (storage.MapPin, error) {
	for _, p := range f.pins {
		if p.CampaignID == campaignID && p.ID == id {
			return p, nil
		}
	}
	return storage.MapPin{}, storage.ErrNotFound
}

func (f *fakeStore) ResolvePinByLabel(_ context.Context, campaignID, mapID uuid.UUID, label string) (storage.MapPin, error) {
	for _, p := range f.pins {
		if p.CampaignID == campaignID && p.MapID == mapID && strings.EqualFold(p.Label(), label) {
			return p, nil
		}
	}
	return storage.MapPin{}, storage.ErrNotFound
}

func (f *fakeStore) ResolvePinByExternalID(_ context.Context, campaignID, mapID uuid.UUID, source, extID string) (storage.MapPin, error) {
	for _, p := range f.pins {
		if p.CampaignID == campaignID && p.MapID == mapID && p.ExternalSource == source && p.ExternalID == extID {
			return p, nil
		}
	}
	return storage.MapPin{}, storage.ErrNotFound
}

func (f *fakeStore) GetPartyMarker(_ context.Context, _, sessionID uuid.UUID) (storage.PartyMarker, error) {
	pm, ok := f.markers[sessionID]
	if !ok {
		return storage.PartyMarker{}, nil
	}
	return pm, nil
}

func (f *fakeStore) SetPartyMarker(_ context.Context, campaignID, sessionID uuid.UUID, mapID, pinID uuid.NullUUID, x, y *float64) error {
	pm := storage.PartyMarker{MapID: mapID, PinID: pinID, X: x, Y: y}
	if mapID.Valid {
		m, err := f.GetMap(context.Background(), campaignID, mapID.UUID)
		if err != nil {
			return err
		}
		pm.MapName = m.Name
		pm.MapGMPrivate = m.GMPrivate
	}
	if pinID.Valid {
		p, err := f.GetPin(context.Background(), campaignID, pinID.UUID)
		if err != nil {
			return err
		}
		pm.PinLabel = p.Label()
		pm.PinHidden = p.Hidden()
	}
	f.markers[sessionID] = pm
	return nil
}

func (f *fakeStore) GetActiveRecordingForSession(_ context.Context, voiceSessionID uuid.UUID) (storage.VoiceSessionRecording, error) {
	rec, ok := f.activeRecs[voiceSessionID]
	if !ok {
		return storage.VoiceSessionRecording{}, storage.ErrNotFound
	}
	return rec, nil
}

// fakeSessionControl tracks calls to SessionControl.
type fakeSessionControl struct {
	state           SessionState
	switchCalls     int
	lastSwitchScene uuid.NullUUID
	muteCalls       []struct {
		id    uuid.UUID
		muted bool
	}
	standInCalls []struct {
		id     uuid.UUID
		active bool
	}
	recordCalls []bool
	recordState RecordingState
	recordErr   error
}

func (f *fakeSessionControl) GetSessionState(_ context.Context, _, _ uuid.UUID) (SessionState, error) {
	return f.state, nil
}

func (f *fakeSessionControl) SwitchScene(_ context.Context, _, _ uuid.UUID, sceneID uuid.NullUUID) (SessionState, error) {
	f.switchCalls++
	f.lastSwitchScene = sceneID
	st := f.state
	if sceneID.Valid {
		st.SceneID = sceneID.UUID.String()
		st.SceneName = "Switched Scene"
	} else {
		st.SceneID = ""
		st.SceneName = ""
	}
	f.state = st
	return st, nil
}

func (f *fakeSessionControl) SetAgentMute(_ context.Context, _, _ uuid.UUID, agentID uuid.UUID, muted bool) error {
	f.muteCalls = append(f.muteCalls, struct {
		id    uuid.UUID
		muted bool
	}{id: agentID, muted: muted})
	return nil
}

func (f *fakeSessionControl) SetStandIn(_ context.Context, _, _ uuid.UUID, charID uuid.UUID, active bool) error {
	f.standInCalls = append(f.standInCalls, struct {
		id     uuid.UUID
		active bool
	}{id: charID, active: active})
	return nil
}

func (f *fakeSessionControl) SetRecording(_ context.Context, _, _ uuid.UUID, active bool) (RecordingState, error) {
	f.recordCalls = append(f.recordCalls, active)
	if f.recordErr != nil {
		return RecordingState{}, f.recordErr
	}
	st := f.recordState
	st.Active = active
	return st, nil
}

type fakeSpeakers struct{ count int }

func (f *fakeSpeakers) InvalidateCampaign(uuid.UUID) { f.count++ }

type fakeBlobs struct{ deleted []string }

func (f *fakeBlobs) Delete(_ context.Context, key string) error {
	f.deleted = append(f.deleted, key)
	return nil
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

func setupFixture() (uuid.UUID, uuid.UUID, *fakeStore, *fakeSessionControl, *fakeSpeakers, *fakeBlobs, *Service) {
	tenantID := uuid.New()
	campaignID := uuid.New()
	store := newFakeStore(tenantID, campaignID)
	sess := &fakeSessionControl{
		state: SessionState{Active: true, SessionID: uuid.NewString()},
	}
	speakers := &fakeSpeakers{}
	blobs := &fakeBlobs{}
	svc := New(Deps{
		Store:    store,
		Session:  sess,
		Speakers: speakers,
		Blobs:    blobs,
		Voices: func(context.Context, uuid.UUID) ([]tts.Voice, error) {
			return []tts.Voice{
				{VoiceID: "v_gruff", Name: "Aldric", Language: "en", Metadata: map[string]string{"gender": "male"}},
				{VoiceID: "v_calm", Name: "Mira", Language: "de", Metadata: map[string]string{"gender": "female"}},
			}, nil
		},
	})
	return tenantID, campaignID, store, sess, speakers, blobs, svc
}

func TestHelpTopicsAndSearch(t *testing.T) {
	svc := New(Deps{})
	caller := Caller{Surface: SurfaceVoice, IsGM: false}

	// Empty args -> list topics (works without store or campaign_id).
	res, err := svc.Execute(context.Background(), caller, ToolHelp, nil)
	if err != nil {
		t.Fatalf("help list: %v", err)
	}
	if !strings.Contains(res.Text, "navigation") || !strings.Contains(res.Text, "commands") || !strings.Contains(res.Text, "integrations") {
		t.Fatalf("expected core topics in help list, got:\n%s", res.Text)
	}

	// Specific topic in German.
	res, err = svc.Execute(context.Background(), caller, ToolHelp, json.RawMessage(`{"topic":"scenes","language":"de"}`))
	if err != nil {
		t.Fatalf("help de topic: %v", err)
	}
	if !strings.Contains(res.Text, "Szenen") || utf8.RuneCountInString(res.Text) > maxHelpRunes {
		t.Fatalf("unexpected DE scenes help: %s", res.Text)
	}

	// Search query for MCP.
	res, err = svc.Execute(context.Background(), caller, ToolHelp, json.RawMessage(`{"query":"machine token /mcp"}`))
	if err != nil {
		t.Fatalf("help search: %v", err)
	}
	if !strings.Contains(res.Text, "/mcp") {
		t.Fatalf("expected /mcp in search result, got: %s", res.Text)
	}

	// Search query for /record (EN and DE).
	res, err = svc.Execute(context.Background(), caller, ToolHelp, json.RawMessage(`{"query":"/record recording"}`))
	if err != nil {
		t.Fatalf("help search record: %v", err)
	}
	if !strings.Contains(res.Text, "/record") || !strings.Contains(res.Text, "set_recording") {
		t.Fatalf("expected /record and set_recording in help result, got: %s", res.Text)
	}
	res, err = svc.Execute(context.Background(), caller, ToolHelp, json.RawMessage(`{"query":"aufnahme","language":"de"}`))
	if err != nil {
		t.Fatalf("help search aufnahme DE: %v", err)
	}
	if !strings.Contains(res.Text, "/record") {
		t.Fatalf("expected /record in DE help result, got: %s", res.Text)
	}

	// Invalid language rejected.
	if _, err := svc.Execute(context.Background(), caller, ToolHelp, json.RawMessage(`{"language":"fr"}`)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("expected ErrInvalidArgs for invalid language, got %v", err)
	}
}

func TestAuthAndSurfaceRefusals(t *testing.T) {
	tenantID, campaignID, _, _, _, _, svc := setupFixture()

	nonGM := Caller{TenantID: tenantID, CampaignID: campaignID, IsGM: false, Surface: SurfaceChat}
	gmVoice := Caller{TenantID: tenantID, CampaignID: campaignID, IsGM: true, Surface: SurfaceVoice}

	// Non-GM must be denied on ALL write tools, list_voices, and list_proposals.
	for _, spec := range AllSpecs() {
		if spec.GMOnly {
			_, err := svc.Execute(context.Background(), nonGM, spec.Name, json.RawMessage(`{}`))
			if !errors.Is(err, ErrForbidden) {
				t.Errorf("non-GM calling %s: want ErrForbidden, got %v", spec.Name, err)
			}
		}
	}

	// Destructive delete_* tools MUST be rejected on SurfaceVoice even for GM.
	deleteTools := []string{ToolDeleteAgent, ToolDeleteCharacter, ToolDeleteScene, ToolDeleteNode}
	for _, name := range deleteTools {
		_, err := svc.Execute(context.Background(), gmVoice, name, json.RawMessage(`{"target":"x"}`))
		if !errors.Is(err, ErrVoiceDeleteForbidden) {
			t.Errorf("GM voice calling %s: want ErrVoiceDeleteForbidden, got %v", name, err)
		}
	}

	// Unknown tool.
	if _, err := svc.Execute(context.Background(), gmVoice, "nope", nil); !errors.Is(err, ErrUnknownTool) {
		t.Errorf("unknown tool: want ErrUnknownTool, got %v", err)
	}

	// SpecsFor hides GM-only from non-GM and delete_* from voice GM.
	for _, s := range SpecsFor(nonGM) {
		if s.GMOnly {
			t.Errorf("SpecsFor(nonGM) exposed GM-only tool %s", s.Name)
		}
	}
	for _, s := range SpecsFor(gmVoice) {
		if s.DisallowVoice {
			t.Errorf("SpecsFor(gmVoice) exposed voice-blocked tool %s", s.Name)
		}
	}

	// Tenant/campaign IDs in tool input MUST be rejected as unknown fields.
	for _, spec := range AllSpecs() {
		if strings.Contains(string(spec.InputSchema), `"campaign_id"`) || strings.Contains(string(spec.InputSchema), `"tenant_id"`) {
			t.Errorf("tool %s schema must not accept campaign_id or tenant_id", spec.Name)
		}
	}
	if _, err := svc.Execute(context.Background(), gmVoice, ToolGetCampaign, json.RawMessage(`{"campaign_id":"`+campaignID.String()+`"}`)); !errors.Is(err, ErrInvalidArgs) {
		t.Errorf("passing campaign_id: want ErrInvalidArgs, got %v", err)
	}
	if _, err := svc.Execute(context.Background(), gmVoice, ToolListAgents, json.RawMessage(`{"tenant_id":"`+tenantID.String()+`"}`)); !errors.Is(err, ErrInvalidArgs) {
		t.Errorf("passing tenant_id: want ErrInvalidArgs, got %v", err)
	}
}

func TestNonGMRedaction(t *testing.T) {
	tenantID, campaignID, store, sess, _, _, svc := setupFixture()

	butlerID := uuid.New()
	npcID := uuid.New()
	otherNPCID := uuid.New()
	store.agents = []storage.Agent{
		{ID: butlerID, CampaignID: campaignID, Role: storage.AgentRoleButler, Name: "Archibald", Persona: "Secret butler persona", AddressOnly: true},
		{ID: npcID, CampaignID: campaignID, Role: storage.AgentRoleCharacter, Name: "Mira", Persona: "Self persona"},
		{ID: otherNPCID, CampaignID: campaignID, Role: storage.AgentRoleCharacter, Name: "Veyra", Persona: "SECRET OTHER NPC PERSONA"},
	}
	store.grants[npcID] = []storage.ToolGrant{
		{AgentID: npcID, ToolName: "kg_query", Config: json.RawMessage(`{"scope":"secret_cfg_token"}`)},
	}
	consentAt := time.Now().UTC()
	store.chars = []storage.Character{
		{
			ID:               uuid.New(),
			CampaignID:       campaignID,
			Name:             "Kira",
			DiscordUserID:    "123456789012345678",
			StandInConsent:   true,
			StandInConsentBy: storage.StandInConsentByPlayer,
			StandInConsentAt: &consentAt,
			PlayerHasAccount: true,
			PlayerIsGuest:    true,
		},
	}
	store.scenes = []storage.Scene{
		{ID: uuid.New(), CampaignID: campaignID, Name: "Tavern", Note: "TOP SECRET AMBUSH", AgentIDs: []uuid.UUID{npcID}},
	}
	privMap := storage.CampaignMap{ID: uuid.New(), CampaignID: campaignID, Name: "Lair", GMPrivate: true}
	pubMap := storage.CampaignMap{ID: uuid.New(), CampaignID: campaignID, Name: "Town", GMPrivate: false}
	hidPin := storage.MapPin{ID: uuid.New(), CampaignID: campaignID, MapID: pubMap.ID, LabelOverride: "Hidden Trapdoor", GMPrivate: true}
	store.maps = []storage.CampaignMap{privMap, pubMap}
	store.pins = []storage.MapPin{hidPin}

	vsID := uuid.New()
	store.sessions = []storage.VoiceSession{
		{ID: vsID, CampaignID: campaignID, Status: storage.VoiceSessionRunning, StartedAt: time.Now()},
	}
	store.highlights = []storage.Highlight{
		{ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID, VoiceSessionID: vsID, Status: storage.HighlightPromoted, Excerpt: "Public dragon win", ClipKey: "secret/clip1.wav"},
		{ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID, VoiceSessionID: vsID, Status: storage.HighlightCandidate, Excerpt: "PRIVATE CANDIDATE MOMENT", ClipKey: "secret/clip2.wav"},
	}

	nonGM := Caller{TenantID: tenantID, CampaignID: campaignID, AgentID: npcID, IsGM: false, Surface: SurfaceVoice}
	gm := Caller{TenantID: tenantID, CampaignID: campaignID, IsGM: true, Surface: SurfaceChat}

	// list_agents redacts raw grant config and other agents' personas.
	res, err := svc.Execute(context.Background(), nonGM, ToolListAgents, nil)
	if err != nil {
		t.Fatalf("list_agents !GM: %v", err)
	}
	raw := mustJSON(t, res.Data) + res.Text
	if strings.Contains(raw, "secret_cfg_token") || strings.Contains(raw, "SECRET OTHER NPC PERSONA") || strings.Contains(raw, "grantable_tools") {
		t.Fatalf("list_agents leaked GM fields to !GM: %s", raw)
	}
	if !strings.Contains(raw, "kg_query") {
		t.Fatalf("list_agents should still list tool name for !GM: %s", raw)
	}
	gmRes, _ := svc.Execute(context.Background(), gm, ToolListAgents, nil)
	if !strings.Contains(mustJSON(t, gmRes.Data), "secret_cfg_token") {
		t.Fatalf("list_agents should show config to GM")
	}

	// list_characters redacts discord_user_id and consent provenance.
	res, err = svc.Execute(context.Background(), nonGM, ToolListCharacters, nil)
	if err != nil {
		t.Fatalf("list_characters !GM: %v", err)
	}
	raw = mustJSON(t, res.Data) + res.Text
	for _, forbidden := range []string{"123456789012345678", "standin_consent_by", "standin_consent_at", "player_has_account", "player_is_guest"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("list_characters leaked %q to !GM: %s", forbidden, raw)
		}
	}

	// list_scenes redacts gm_note.
	res, err = svc.Execute(context.Background(), nonGM, ToolListScenes, nil)
	if err != nil {
		t.Fatalf("list_scenes !GM: %v", err)
	}
	raw = mustJSON(t, res.Data) + res.Text
	if strings.Contains(raw, "TOP SECRET AMBUSH") {
		t.Fatalf("list_scenes leaked gm_note to !GM: %s", raw)
	}

	// get_campaign redacts recap_style, highlight thresholds, tape_armed.
	res, err = svc.Execute(context.Background(), nonGM, ToolGetCampaign, nil)
	if err != nil {
		t.Fatalf("get_campaign !GM: %v", err)
	}
	raw = mustJSON(t, res.Data) + res.Text
	for _, forbidden := range []string{"secret GM recap instructions", "recap_style", "highlight_bar", "highlight_confirm_windows", "tape_armed"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("get_campaign leaked %q to !GM: %s", forbidden, raw)
		}
	}

	// get_session_state redacts gm_private map and hidden pin marker.
	sess.state.PartyMarker = &PartyMarkerDTO{MapID: privMap.ID.String(), MapName: privMap.Name}
	res, err = svc.Execute(context.Background(), nonGM, ToolGetSessionState, nil)
	if err != nil {
		t.Fatalf("get_session_state private map !GM: %v", err)
	}
	if strings.Contains(mustJSON(t, res.Data)+res.Text, "Lair") {
		t.Fatalf("get_session_state leaked gm_private map to !GM")
	}

	sess.state.PartyMarker = &PartyMarkerDTO{MapID: pubMap.ID.String(), MapName: pubMap.Name, PinID: hidPin.ID.String(), PinLabel: hidPin.Label()}
	recStarted := time.Now().UTC()
	sess.state.RecordingActive = true
	sess.state.RecordingID = uuid.NewString()
	sess.state.RecordingStartedAt = &recStarted
	res, err = svc.Execute(context.Background(), nonGM, ToolGetSessionState, nil)
	if err != nil {
		t.Fatalf("get_session_state hidden pin !GM: %v", err)
	}
	raw = mustJSON(t, res.Data) + res.Text
	if strings.Contains(raw, "Hidden Trapdoor") {
		t.Fatalf("get_session_state leaked hidden pin to !GM: %s", raw)
	}
	if strings.Contains(raw, sess.state.RecordingID) || strings.Contains(raw, "recording_active") {
		t.Fatalf("get_session_state leaked recording status to !GM: %s", raw)
	}
	// GM caller sees recording state.
	gmSessRes, err := svc.Execute(context.Background(), gm, ToolGetSessionState, nil)
	if err != nil {
		t.Fatalf("get_session_state GM: %v", err)
	}
	if !strings.Contains(gmSessRes.Text, "Recording: ACTIVE") || !strings.Contains(gmSessRes.Text, sess.state.RecordingID) {
		t.Fatalf("get_session_state GM missing recording details: %s", gmSessRes.Text)
	}

	// list_highlights hides candidates and blob keys from !GM; denies include_candidates.
	res, err = svc.Execute(context.Background(), nonGM, ToolListHighlights, nil)
	if err != nil {
		t.Fatalf("list_highlights !GM: %v", err)
	}
	raw = mustJSON(t, res.Data) + res.Text
	if strings.Contains(raw, "PRIVATE CANDIDATE MOMENT") || strings.Contains(raw, "secret/clip1.wav") {
		t.Fatalf("list_highlights leaked candidate or blob key: %s", raw)
	}
	if !strings.Contains(raw, "Public dragon win") {
		t.Fatalf("list_highlights missing promoted highlight: %s", raw)
	}
	if _, err := svc.Execute(context.Background(), nonGM, ToolListHighlights, json.RawMessage(`{"include_candidates":true}`)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-GM include_candidates: want ErrForbidden, got %v", err)
	}
	// Foreign-campaign session_id must be refused.
	if _, err := svc.Execute(context.Background(), gm, ToolListHighlights, json.RawMessage(`{"session_id":"`+uuid.NewString()+`"}`)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign session_id: want ErrNotFound, got %v", err)
	}
	// Combining query and session_id is rejected explicitly.
	if _, err := svc.Execute(context.Background(), gm, ToolListHighlights, json.RawMessage(`{"query":"dragon","session_id":"`+vsID.String()+`"}`)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("query+session_id: want ErrInvalidArgs, got %v", err)
	}
	// Valid session older than the 50-session scan limit still resolves via GetVoiceSession.
	oldVS := uuid.New()
	now := time.Now()
	for i := 1; i <= 55; i++ {
		store.sessions = append(store.sessions, storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID, StartedAt: now.Add(-time.Duration(i) * time.Hour)})
	}
	store.sessions = append(store.sessions, storage.VoiceSession{ID: oldVS, CampaignID: campaignID, StartedAt: now.Add(-100 * time.Hour)})
	store.highlights = append(store.highlights, storage.Highlight{
		ID: uuid.New(), TenantID: tenantID, CampaignID: campaignID, VoiceSessionID: oldVS, Status: storage.HighlightPromoted, Excerpt: "Old session win",
	})
	oldRes, err := svc.Execute(context.Background(), gm, ToolListHighlights, json.RawMessage(`{"session_id":"`+oldVS.String()+`"}`))
	if err != nil || !strings.Contains(oldRes.Text, "Old session win") {
		t.Fatalf("older session_id highlights: err=%v text=%q", err, oldRes.Text)
	}
	// list_voices error must not leak internal provider/DB error details.
	voiceErrSvc := New(Deps{
		Store: store,
		Voices: func(context.Context, uuid.UUID) ([]tts.Voice, error) {
			return nil, errors.New("secret-db-password-leak")
		},
	})
	vRes, err := voiceErrSvc.Execute(context.Background(), gm, ToolListVoices, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("list_voices error should degrade gracefully, got %v", err)
	}
	if strings.Contains(vRes.Text, "secret-db-password-leak") {
		t.Fatalf("list_voices leaked internal error text: %q", vRes.Text)
	}

	// get_session_state fallback (SessionControl == nil) redacts private map/pin.
	noSess := New(Deps{Store: store})
	store.markers[vsID] = storage.PartyMarker{
		MapID:        uuid.NullUUID{UUID: privMap.ID, Valid: true},
		MapName:      privMap.Name,
		MapGMPrivate: true,
	}
	res, err = noSess.Execute(context.Background(), nonGM, ToolGetSessionState, nil)
	if err != nil {
		t.Fatalf("get_session_state fallback !GM: %v", err)
	}
	if strings.Contains(mustJSON(t, res.Data)+res.Text, "Lair") {
		t.Fatalf("fallback get_session_state leaked gm_private map to !GM")
	}
}

func TestManagementToolsEndToEnd(t *testing.T) {
	tenantID, campaignID, store, _, speakers, blobs, svc := setupFixture()
	gm := Caller{TenantID: tenantID, CampaignID: campaignID, IsGM: true, Surface: SurfaceChat}

	butlerID := uuid.New()
	store.agents = []storage.Agent{
		{ID: butlerID, CampaignID: campaignID, Role: storage.AgentRoleButler, Name: "Archibald", AddressOnly: true},
	}

	// list_voices
	res, err := svc.Execute(context.Background(), gm, ToolListVoices, json.RawMessage(`{"query":"female"}`))
	if err != nil {
		t.Fatalf("list_voices: %v", err)
	}
	if !strings.Contains(res.Text, "v_calm") || strings.Contains(res.Text, "v_gruff") {
		t.Fatalf("unexpected voices filter result: %s", res.Text)
	}

	// create_npc (skips butler-only web_search, grants dice)
	res, err = svc.Execute(context.Background(), gm, ToolCreateNPC, json.RawMessage(`{
		"name": "Bram", "title": "Smith", "voice": "v_gruff", "tools": ["dice", "web_search"]
	}`))
	if err != nil {
		t.Fatalf("create_npc: %v", err)
	}
	if !strings.Contains(res.Text, "dice") || !strings.Contains(res.Text, "web_search") {
		t.Fatalf("unexpected create_npc text: %s", res.Text)
	}
	npcID := uuid.MustParse(res.Targets["agent_id"])

	// update_agent on Butler keeps address_only=true.
	res, err = svc.Execute(context.Background(), gm, ToolUpdateAgent, json.RawMessage(`{
		"target": "butler", "address_only": false, "title": "Major Domo"
	}`))
	if err != nil {
		t.Fatalf("update_agent butler: %v", err)
	}
	if !strings.Contains(res.Text, "address_only: true") {
		t.Fatalf("butler must stay address_only=true, got: %s", res.Text)
	}

	// update_agent rename on NPC triggers RenameAgentNode.
	if _, err := svc.Execute(context.Background(), gm, ToolUpdateAgent, json.RawMessage(`{"target":"Bram","name":"Bramwell"}`)); err != nil {
		t.Fatalf("update_agent rename: %v", err)
	}
	if store.renamedAgentNodes != 1 {
		t.Fatalf("expected RenameAgentNode to be called once, got %d", store.renamedAgentNodes)
	}

	// set_tool_grant allows opt-in web_search on NPC and Butler (ADR-0071 amendment),
	// rejects unknown tools and malformed JSON config, and revokes cleanly.
	if _, err := svc.Execute(context.Background(), gm, ToolSetToolGrant, json.RawMessage(`{"target":"Bramwell","tool_name":"web_search","granted":true}`)); err != nil {
		t.Fatalf("grant opt-in web_search to NPC: %v", err)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolSetToolGrant, json.RawMessage(`{"target":"Bramwell","tool_name":"nonexistent_tool","granted":true}`)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("expected ErrInvalidArgs for unknown tool, got %v", err)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolSetToolGrant, json.RawMessage(`{"target":"Bramwell","tool_name":"kg_query","granted":true,"config":"{bad"}`)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("expected ErrInvalidArgs for invalid JSON config, got %v", err)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolSetToolGrant, json.RawMessage(`{"target":"butler","tool_name":"web_search","granted":true}`)); err != nil {
		t.Fatalf("grant web_search to butler: %v", err)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolSetToolGrant, json.RawMessage(`{"target":"Bramwell","tool_name":"dice","granted":false}`)); err != nil {
		t.Fatalf("revoke dice: %v", err)
	}

	// delete_agent refuses Butler, deletes NPC.
	if _, err := svc.Execute(context.Background(), gm, ToolDeleteAgent, json.RawMessage(`{"target":"butler"}`)); !errors.Is(err, ErrButlerProtected) {
		t.Fatalf("delete butler: want ErrButlerProtected, got %v", err)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolDeleteAgent, json.RawMessage(`{"target":"`+npcID.String()+`"}`)); err != nil {
		t.Fatalf("delete npc: %v", err)
	}

	// create_character / update_character / delete_character
	if _, err := svc.Execute(context.Background(), gm, ToolCreateCharacter, json.RawMessage(`{"name":"Bad","discord_user_id":"not-a-snowflake"}`)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("expected ErrInvalidArgs for invalid snowflake, got %v", err)
	}
	res, err = svc.Execute(context.Background(), gm, ToolCreateCharacter, json.RawMessage(`{"name":"Lyra","discord_user_id":"987654321098765432","standin_voice":"v_calm"}`))
	if err != nil {
		t.Fatalf("create_character: %v", err)
	}
	charID := res.Targets["character_id"]
	if _, err := svc.Execute(context.Background(), gm, ToolUpdateCharacter, json.RawMessage(`{"target":"Lyra","standin_voice":"v_gruff"}`)); err != nil {
		t.Fatalf("update_character: %v", err)
	}
	if store.lastStandInUpdate == nil || store.lastStandInUpdate.Consent != nil {
		t.Fatalf("update_character must never set StandIn Consent")
	}
	if _, err := svc.Execute(context.Background(), gm, ToolDeleteCharacter, json.RawMessage(`{"target":"`+charID+`"}`)); err != nil {
		t.Fatalf("delete_character: %v", err)
	}
	if speakers.count < 3 {
		t.Fatalf("expected speaker cache invalidation on character mutations, got %d", speakers.count)
	}

	// update_campaign never touches TapeArmed.
	if _, err := svc.Execute(context.Background(), gm, ToolUpdateCampaign, json.RawMessage(`{"name":"New Name","highlight_bar":9.0,"highlight_confirm_windows":4}`)); err != nil {
		t.Fatalf("update_campaign: %v", err)
	}
	if store.lastCampaignUpdate.TapeArmed != nil {
		t.Fatalf("update_campaign must never alter tape_armed")
	}
	if _, err := svc.Execute(context.Background(), gm, ToolUpdateCampaign, json.RawMessage(`{"highlight_bar":11}`)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("expected ErrInvalidArgs for out-of-range highlight_bar, got %v", err)
	}

	// prepare_scene + backdrop preservation + delete_scene
	if _, err := svc.Execute(context.Background(), gm, ToolPrepareScene, json.RawMessage(`{"name":"Dockyard","note":"Foggy"}`)); err != nil {
		t.Fatalf("prepare_scene: %v", err)
	}
	// Attach a GM-linked backdrop to Dockyard, then update Dockyard via
	// prepare_scene and confirm the backdrop link is preserved (never wiped).
	backdropMapID := uuid.New()
	for i := range store.scenes {
		if store.scenes[i].Name == "Dockyard" {
			store.scenes[i].BackdropMapID = uuid.NullUUID{UUID: backdropMapID, Valid: true}
		}
	}
	if _, err := svc.Execute(context.Background(), gm, ToolPrepareScene, json.RawMessage(`{"name":"Dockyard","note":"Stormy"}`)); err != nil {
		t.Fatalf("prepare_scene update: %v", err)
	}
	for _, sc := range store.scenes {
		if sc.Name == "Dockyard" && (!sc.BackdropMapID.Valid || sc.BackdropMapID.UUID != backdropMapID) {
			t.Fatalf("prepare_scene wiped BackdropMapID: got %+v, want %s", sc.BackdropMapID, backdropMapID)
		}
	}
	if _, err := svc.Execute(context.Background(), gm, ToolPrepareScene, json.RawMessage(`{"name":"none"}`)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("expected ErrInvalidArgs for reserved scene name none, got %v", err)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolDeleteScene, json.RawMessage(`{"name":"Dockyard"}`)); err != nil {
		t.Fatalf("delete_scene: %v", err)
	}

	// KG: create_node, update_node (preserves player profile body), manage_edge, delete_node (deletes portrait blob).
	n1Res, err := svc.Execute(context.Background(), gm, ToolCreateNode, json.RawMessage(`{
		"name":"Alder","node_type":"npc","body":"Blacksmith","tags":["town"],"aspects":[{"key":"Secret","value":"Spy","gm_private":true}]
	}`))
	if err != nil {
		t.Fatalf("create_node: %v", err)
	}
	n2Res, err := svc.Execute(context.Background(), gm, ToolCreateNode, json.RawMessage(`{"name":"Forge","node_type":"location"}`))
	if err != nil {
		t.Fatalf("create_node 2: %v", err)
	}
	n1ID := uuid.MustParse(n1Res.Targets["node_id"])
	_ = n2Res
	// Mark portrait blob key for delete check.
	for i := range store.nodes {
		if store.nodes[i].ID == n1ID {
			store.nodes[i].PortraitBlobKey = "portraits/alder.png"
			store.nodes[i].CharacterID = uuid.NullUUID{UUID: uuid.New(), Valid: true}
		}
	}
	updRes, err := svc.Execute(context.Background(), gm, ToolUpdateNode, json.RawMessage(`{"target":"Alder","body":"SHOULD NOT OVERWRITE"}`))
	if err != nil {
		t.Fatalf("update_node: %v", err)
	}
	if !strings.Contains(updRes.Text, "Player Profile") {
		t.Fatalf("expected player profile preservation note, got %s", updRes.Text)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolManageEdge, json.RawMessage(`{"action":"create","from":"Alder","to":"Forge","edge_type":"resides_in","note":"Works daily","disposition":1}`)); err != nil {
		t.Fatalf("manage_edge create: %v", err)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolManageEdge, json.RawMessage(`{"action":"delete","from":"Alder","to":"Forge","edge_type":"resides_in"}`)); err != nil {
		t.Fatalf("manage_edge delete: %v", err)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolDeleteNode, json.RawMessage(`{"target":"Alder"}`)); err != nil {
		t.Fatalf("delete_node: %v", err)
	}
	if len(blobs.deleted) != 1 || blobs.deleted[0] != "portraits/alder.png" {
		t.Fatalf("expected portrait blob deletion, got %v", blobs.deleted)
	}

	// list_proposals (GM-only)
	pw, _ := json.Marshal(tool.ProposedWrite{V: kgvocab.ProposalWriteVersion, Kind: kgvocab.KindFact, Subject: "Forge", AspectKey: "State", Fact: "Burned"})
	store.proposals = []storage.KnowledgeProposal{
		{ID: uuid.New(), CampaignID: campaignID, AuthoringAgentID: butlerID, AuthoringAgentName: "Archibald", Status: "pending", Surface: storage.ProposalSurfaceChat, ProposedWrite: pw},
	}
	pRes, err := svc.Execute(context.Background(), gm, ToolListProposals, nil)
	if err != nil {
		t.Fatalf("list_proposals: %v", err)
	}
	if !strings.Contains(pRes.Text, "Forge.State: Burned") {
		t.Fatalf("unexpected list_proposals output: %s", pRes.Text)
	}
}

func TestSessionControlTools(t *testing.T) {
	tenantID, campaignID, store, sess, _, _, svc := setupFixture()
	gm := Caller{TenantID: tenantID, CampaignID: campaignID, IsGM: true, Surface: SurfaceVoice}

	butler := storage.Agent{ID: uuid.New(), CampaignID: campaignID, Role: storage.AgentRoleButler, Name: "Archibald", AddressOnly: true}
	npc := storage.Agent{ID: uuid.New(), CampaignID: campaignID, Role: storage.AgentRoleCharacter, Name: "Mira"}
	store.agents = []storage.Agent{butler, npc}

	scene := storage.Scene{ID: uuid.New(), CampaignID: campaignID, Name: "Harbor", AgentIDs: []uuid.UUID{npc.ID}}
	store.scenes = []storage.Scene{scene}

	allowedPC := storage.Character{
		ID:               uuid.New(),
		CampaignID:       campaignID,
		Name:             "Kira",
		StandInConsent:   true,
		StandInConsentBy: storage.StandInConsentByPlayer,
		PlayerHasAccount: true,
	}
	unconsentedPC := storage.Character{
		ID:               uuid.New(),
		CampaignID:       campaignID,
		Name:             "Dax",
		StandInConsent:   true,
		StandInConsentBy: storage.StandInConsentByGM,
		PlayerHasAccount: true, // GM consent invalid once player has account!
	}
	store.chars = []storage.Character{allowedPC, unconsentedPC}

	vs := storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID, Status: storage.VoiceSessionRunning, StartedAt: time.Now()}
	store.sessions = []storage.VoiceSession{vs}
	pubMap := storage.CampaignMap{ID: uuid.New(), CampaignID: campaignID, Name: "Harbor Map", ExternalSource: "foundry", ExternalID: "scn1"}
	pin := storage.MapPin{ID: uuid.New(), CampaignID: campaignID, MapID: pubMap.ID, LabelOverride: "Pier 9"}
	store.maps = []storage.CampaignMap{pubMap}
	store.pins = []storage.MapPin{pin}

	// switch_scene by name and clear via "none"
	if _, err := svc.Execute(context.Background(), gm, ToolSwitchScene, json.RawMessage(`{"scene":"Harbor"}`)); err != nil {
		t.Fatalf("switch_scene: %v", err)
	}
	if !sess.lastSwitchScene.Valid || sess.lastSwitchScene.UUID != scene.ID {
		t.Fatalf("expected scene %s, got %+v", scene.ID, sess.lastSwitchScene)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolSwitchScene, json.RawMessage(`{"scene":"none"}`)); err != nil {
		t.Fatalf("switch_scene clear: %v", err)
	}
	if sess.lastSwitchScene.Valid {
		t.Fatalf("expected cleared scene, got %+v", sess.lastSwitchScene)
	}

	// set_agent_mute: refuse Butler, refuse Stand-in PC, mute Character NPC.
	if _, err := svc.Execute(context.Background(), gm, ToolSetAgentMute, json.RawMessage(`{"target":"butler","muted":true}`)); !errors.Is(err, ErrButlerProtected) {
		t.Fatalf("mute butler: want ErrButlerProtected, got %v", err)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolSetAgentMute, json.RawMessage(`{"target":"Kira","muted":true}`)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("mute stand-in: want ErrInvalidArgs, got %v", err)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolSetAgentMute, json.RawMessage(`{"target":"Mira","muted":true}`)); err != nil {
		t.Fatalf("mute npc: %v", err)
	}
	if len(sess.muteCalls) != 1 || sess.muteCalls[0].id != npc.ID || !sess.muteCalls[0].muted {
		t.Fatalf("unexpected muteCalls: %+v", sess.muteCalls)
	}

	// set_standin: strictly enforce StandInAllowed() before calling SessionControl.
	if _, err := svc.Execute(context.Background(), gm, ToolSetStandIn, json.RawMessage(`{"target":"Dax","active":true}`)); !errors.Is(err, ErrConsentRequired) {
		t.Fatalf("standin without valid consent: want ErrConsentRequired, got %v", err)
	}
	if len(sess.standInCalls) != 0 {
		t.Fatalf("SessionControl.SetStandIn must not be called when consent fails")
	}
	// Deactivating unconsented stand-in is always allowed.
	if _, err := svc.Execute(context.Background(), gm, ToolSetStandIn, json.RawMessage(`{"target":"Dax","active":false}`)); err != nil {
		t.Fatalf("deactivate standin: %v", err)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolSetStandIn, json.RawMessage(`{"target":"Kira","active":true}`)); err != nil {
		t.Fatalf("activate consented standin: %v", err)
	}

	// set_party_marker: move by map_name + pin_label + x/y, then clear; reject half coords.
	if _, err := svc.Execute(context.Background(), gm, ToolSetPartyMarker, json.RawMessage(`{"map_name":"Harbor Map","x":0.5}`)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("half coords: want ErrInvalidArgs, got %v", err)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolSetPartyMarker, json.RawMessage(`{"map_name":"Harbor Map","pin_label":"Pier 9","x":0.25,"y":0.75}`)); err != nil {
		t.Fatalf("set_party_marker: %v", err)
	}
	if _, err := svc.Execute(context.Background(), gm, ToolSetPartyMarker, json.RawMessage(`{"clear":true}`)); err != nil {
		t.Fatalf("clear party marker: %v", err)
	}
	if pm := store.markers[vs.ID]; pm.Set() {
		t.Fatalf("expected cleared marker, got %+v", pm)
	}

	// No live session returns ErrNoLiveSession on set_party_marker.
	store.sessions = nil
	if _, err := svc.Execute(context.Background(), gm, ToolSetPartyMarker, json.RawMessage(`{"clear":true}`)); !errors.Is(err, ErrNoLiveSession) {
		t.Fatalf("expected ErrNoLiveSession, got %v", err)
	}

	// Nil SessionControl returns ErrSessionControlUnavailable cleanly.
	noSess := New(Deps{Store: store})
	if _, err := noSess.Execute(context.Background(), gm, ToolSwitchScene, json.RawMessage(`{"scene":"Harbor"}`)); !errors.Is(err, ErrSessionControlUnavailable) {
		t.Fatalf("expected ErrSessionControlUnavailable, got %v", err)
	}
	if _, err := noSess.Execute(context.Background(), gm, ToolSetRecording, json.RawMessage(`{"active":true}`)); !errors.Is(err, ErrSessionControlUnavailable) {
		t.Fatalf("set_recording with nil SessionControl: want ErrSessionControlUnavailable, got %v", err)
	}

	// set_recording: missing active arg rejected.
	if _, err := svc.Execute(context.Background(), gm, ToolSetRecording, json.RawMessage(`{}`)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("set_recording missing active: want ErrInvalidArgs, got %v", err)
	}

	// set_recording start & stop happy paths.
	started := time.Now().UTC().Add(-2 * time.Minute)
	ended := time.Now().UTC()
	expires := ended.Add(7 * 24 * time.Hour)
	recID := uuid.NewString()
	sess.recordState = RecordingState{
		RecordingID: recID,
		StartedAt:   &started,
	}
	startRes, err := svc.Execute(context.Background(), gm, ToolSetRecording, json.RawMessage(`{"active":true}`))
	if err != nil {
		t.Fatalf("set_recording start: %v", err)
	}
	if !strings.Contains(startRes.Text, recID) || startRes.Targets["recording_id"] != recID || startRes.Targets["active"] != "true" {
		t.Fatalf("unexpected set_recording start result: text=%q targets=%v", startRes.Text, startRes.Targets)
	}

	sess.recordState = RecordingState{
		RecordingID: recID,
		StartedAt:   &started,
		EndedAt:     &ended,
		DurationMs:  125_000,
		SizeBytes:   2 * 1024 * 1024,
		ExpiresAt:   &expires,
	}
	stopRes, err := svc.Execute(context.Background(), gm, ToolSetRecording, json.RawMessage(`{"active":false}`))
	if err != nil {
		t.Fatalf("set_recording stop: %v", err)
	}
	if !strings.Contains(stopRes.Text, "2m 5s") || !strings.Contains(stopRes.Text, "2.0 MB") || !strings.Contains(stopRes.Text, expires.UTC().Format("2006-01-02")) {
		t.Fatalf("unexpected set_recording stop text: %q", stopRes.Text)
	}

	// set_recording sentinel error mapping.
	errCases := []struct {
		name     string
		recErr   error
		wantWrap error
	}{
		{"already active", recording.ErrAlreadyActive, ErrConflict},
		{"not active", recording.ErrNotActive, ErrConflict},
		{"quota exceeded", recording.ErrQuotaExceeded, ErrConflict},
		{"codec unavailable", recording.ErrCodecUnavailable, ErrSessionControlUnavailable},
		{"no live session", ErrNoLiveSession, ErrNoLiveSession},
	}
	for _, tc := range errCases {
		sess.recordErr = tc.recErr
		_, err := svc.Execute(context.Background(), gm, ToolSetRecording, json.RawMessage(`{"active":true}`))
		if !errors.Is(err, tc.wantWrap) || !errors.Is(err, tc.recErr) {
			t.Errorf("set_recording(%s): err=%v, want both %v and %v", tc.name, err, tc.wantWrap, tc.recErr)
		}
	}
	sess.recordErr = nil

	// Fallback get_session_state populates active recording for GM only.
	store.sessions = []storage.VoiceSession{vs}
	store.activeRecs[vs.ID] = storage.VoiceSessionRecording{
		ID:        uuid.MustParse(recID),
		StartedAt: started,
		Status:    storage.RecordingStatusRecording,
	}
	fbGM, err := noSess.Execute(context.Background(), gm, ToolGetSessionState, nil)
	if err != nil || !strings.Contains(fbGM.Text, recID) {
		t.Fatalf("fallback GM get_session_state: err=%v text=%q", err, fbGM.Text)
	}
	nonGM := Caller{TenantID: tenantID, CampaignID: campaignID, IsGM: false, Surface: SurfaceVoice}
	fbPlayer, err := noSess.Execute(context.Background(), nonGM, ToolGetSessionState, nil)
	if err != nil || strings.Contains(fbPlayer.Text, recID) {
		t.Fatalf("fallback non-GM get_session_state leaked recording: err=%v text=%q", err, fbPlayer.Text)
	}
}

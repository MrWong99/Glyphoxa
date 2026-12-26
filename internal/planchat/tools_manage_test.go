package planchat

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/websearch"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
)

// fakeManagementStore implements ManagementStore in-memory for unit tests.
type fakeManagementStore struct {
	campaign   storage.Campaign
	agents     []storage.Agent
	grants     map[uuid.UUID][]storage.ToolGrant
	scenes     []storage.Scene
	nodes      []storage.KGNode
	tags       map[uuid.UUID][]string
	edges      []storage.KGEdge
	characters []storage.Character

	renamedNodeAgents []uuid.UUID
}

func newFakeManagementStore(tenantID, campaignID uuid.UUID, butler storage.Agent) *fakeManagementStore {
	return &fakeManagementStore{
		campaign: storage.Campaign{
			ID:       campaignID,
			TenantID: tenantID,
			Name:     "Core Keeper",
			System:   "Homebrew",
			Language: "de",
		},
		agents: []storage.Agent{butler},
		grants: map[uuid.UUID][]storage.ToolGrant{},
		tags:   map[uuid.UUID][]string{},
	}
}

func (f *fakeManagementStore) GetCampaignInTenant(_ context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	if f.campaign.TenantID != tenantID || f.campaign.ID != id {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return f.campaign, nil
}

func (f *fakeManagementStore) UpdateCampaign(_ context.Context, c storage.CampaignUpdate) (storage.Campaign, error) {
	if f.campaign.TenantID != c.TenantID || f.campaign.ID != c.ID {
		return storage.Campaign{}, storage.ErrNotFound
	}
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
	return f.campaign, nil
}

func (f *fakeManagementStore) ListAgents(_ context.Context, campaignID uuid.UUID) ([]storage.Agent, error) {
	var out []storage.Agent
	for _, a := range f.agents {
		if a.CampaignID == campaignID {
			out = append(out, a)
		}
	}
	return out, nil
}

func (f *fakeManagementStore) GetAgent(_ context.Context, id uuid.UUID) (storage.Agent, error) {
	for _, a := range f.agents {
		if a.ID == id {
			return a, nil
		}
	}
	return storage.Agent{}, storage.ErrNotFound
}

func (f *fakeManagementStore) CreateAgentWithNPCNode(_ context.Context, a storage.NewAgent) (uuid.UUID, error) {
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
	f.nodes = append(f.nodes, storage.KGNode{
		ID:         uuid.New(),
		CampaignID: a.CampaignID,
		Type:       storage.KGNodeNPC,
		Name:       a.Name,
		AgentID:    uuid.NullUUID{UUID: id, Valid: true},
	})
	return id, nil
}

func (f *fakeManagementStore) UpdateAgent(_ context.Context, u storage.AgentUpdate) (storage.Agent, error) {
	for i, a := range f.agents {
		if a.ID == u.ID && a.CampaignID == u.CampaignID {
			a.Name = u.Name
			a.Title = u.Title
			a.Persona = u.Persona
			a.Voice = u.Voice
			a.AddressOnly = u.AddressOnly
			if a.Role == storage.AgentRoleButler {
				a.AddressOnly = true
			}
			a.Aliases = u.Aliases
			f.agents[i] = a
			return a, nil
		}
	}
	return storage.Agent{}, storage.ErrNotFound
}

func (f *fakeManagementStore) RenameAgentNode(_ context.Context, _, agentID uuid.UUID, _, _ string) error {
	f.renamedNodeAgents = append(f.renamedNodeAgents, agentID)
	return nil
}

func (f *fakeManagementStore) DeleteAgent(_ context.Context, campaignID, id uuid.UUID) error {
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

func (f *fakeManagementStore) ListToolGrants(_ context.Context, agentID uuid.UUID) ([]storage.ToolGrant, error) {
	return slices.Clone(f.grants[agentID]), nil
}

func (f *fakeManagementStore) UpsertToolGrant(_ context.Context, g storage.NewToolGrant) error {
	rows := f.grants[g.AgentID]
	for i, r := range rows {
		if r.ToolName == g.ToolName {
			rows[i].Config = g.Config
			f.grants[g.AgentID] = rows
			return nil
		}
	}
	f.grants[g.AgentID] = append(rows, storage.ToolGrant{
		AgentID:  g.AgentID,
		ToolName: g.ToolName,
		Config:   g.Config,
	})
	return nil
}

func (f *fakeManagementStore) DeleteToolGrant(_ context.Context, agentID uuid.UUID, toolName string) error {
	rows := f.grants[agentID]
	for i, r := range rows {
		if r.ToolName == toolName {
			f.grants[agentID] = append(rows[:i], rows[i+1:]...)
			return nil
		}
	}
	return storage.ErrNotFound
}

func (f *fakeManagementStore) SceneByName(_ context.Context, campaignID uuid.UUID, name string) (storage.Scene, error) {
	for _, s := range f.scenes {
		if s.CampaignID == campaignID && strings.EqualFold(s.Name, name) {
			return s, nil
		}
	}
	return storage.Scene{}, storage.ErrNotFound
}

func (f *fakeManagementStore) DeleteScene(_ context.Context, campaignID, id uuid.UUID) error {
	for i, s := range f.scenes {
		if s.CampaignID == campaignID && s.ID == id {
			f.scenes = append(f.scenes[:i], f.scenes[i+1:]...)
			return nil
		}
	}
	return storage.ErrNotFound
}

func (f *fakeManagementStore) ListNodes(_ context.Context, campaignID uuid.UUID) ([]storage.KGNode, error) {
	var out []storage.KGNode
	for _, n := range f.nodes {
		if n.CampaignID == campaignID {
			out = append(out, n)
		}
	}
	return out, nil
}

func (f *fakeManagementStore) CreateNodeWithAspects(_ context.Context, n storage.NewKGNode, aspects []storage.NewKGNodeAspect) (storage.KGNode, error) {
	node := storage.KGNode{
		ID:         uuid.New(),
		CampaignID: n.CampaignID,
		Type:       n.Type,
		Name:       n.Name,
		Body:       n.Body,
		GMPrivate:  n.GMPrivate,
	}
	for _, a := range aspects {
		node.Aspects = append(node.Aspects, storage.KGNodeAspect{
			ID:        uuid.New(),
			Key:       a.Key,
			Value:     a.Value,
			GMPrivate: a.GMPrivate,
		})
	}
	f.nodes = append(f.nodes, node)
	return node, nil
}

func (f *fakeManagementStore) UpdateNodeWithAspects(_ context.Context, u storage.KGNodeUpdate, w storage.KGNodeAspectWrite) (storage.KGNode, error) {
	for i, n := range f.nodes {
		if n.ID == u.ID && n.CampaignID == u.CampaignID {
			n.Name = u.Name
			if !n.CharacterID.Valid {
				n.Body = u.Body
			}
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

func (f *fakeManagementStore) DeleteNode(_ context.Context, campaignID, id uuid.UUID) (string, error) {
	for i, n := range f.nodes {
		if n.ID == id && n.CampaignID == campaignID {
			key := n.PortraitBlobKey
			f.nodes = append(f.nodes[:i], f.nodes[i+1:]...)
			return key, nil
		}
	}
	return "", storage.ErrNotFound
}

func (f *fakeManagementStore) SetNodeTags(_ context.Context, _, nodeID uuid.UUID, tags []string) error {
	f.tags[nodeID] = cleanStrings(tags)
	return nil
}

func (f *fakeManagementStore) CreateEdge(_ context.Context, e storage.NewKGEdge) (storage.KGEdge, error) {
	for _, ex := range f.edges {
		if ex.FromNodeID == e.FromNodeID && ex.ToNodeID == e.ToNodeID && ex.Type == e.Type {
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

func (f *fakeManagementStore) UpdateEdgeDetails(_ context.Context, campaignID, id uuid.UUID, note string, disposition int) (storage.KGEdge, error) {
	for i, e := range f.edges {
		if e.ID == id && e.CampaignID == campaignID {
			e.Note = note
			e.Disposition = disposition
			f.edges[i] = e
			return e, nil
		}
	}
	return storage.KGEdge{}, storage.ErrNotFound
}

func (f *fakeManagementStore) DeleteEdge(_ context.Context, campaignID, id uuid.UUID) error {
	for i, e := range f.edges {
		if e.ID == id && e.CampaignID == campaignID {
			f.edges = append(f.edges[:i], f.edges[i+1:]...)
			return nil
		}
	}
	return storage.ErrNotFound
}

func (f *fakeManagementStore) NodeEdges(_ context.Context, campaignID, nodeID uuid.UUID) (outgoing, incoming []storage.KGEdgeWithNodes, err error) {
	for _, e := range f.edges {
		if e.CampaignID != campaignID {
			continue
		}
		if e.FromNodeID == nodeID {
			outgoing = append(outgoing, storage.KGEdgeWithNodes{KGEdge: e})
		}
		if e.ToNodeID == nodeID {
			incoming = append(incoming, storage.KGEdgeWithNodes{KGEdge: e})
		}
	}
	return outgoing, incoming, nil
}

func (f *fakeManagementStore) ListCharacters(_ context.Context, campaignID uuid.UUID) ([]storage.Character, error) {
	var out []storage.Character
	for _, c := range f.characters {
		if c.CampaignID == campaignID {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeManagementStore) GetCharacter(_ context.Context, campaignID, id uuid.UUID) (storage.Character, error) {
	for _, c := range f.characters {
		if c.ID == id && c.CampaignID == campaignID {
			return c, nil
		}
	}
	return storage.Character{}, storage.ErrNotFound
}

func (f *fakeManagementStore) CreateCharacter(_ context.Context, n storage.NewCharacter) (uuid.UUID, error) {
	for _, c := range f.characters {
		if c.CampaignID == n.CampaignID && c.DiscordUserID == n.DiscordUserID {
			return uuid.Nil, storage.ErrConflict
		}
	}
	id := uuid.New()
	f.characters = append(f.characters, storage.Character{
		ID:            id,
		CampaignID:    n.CampaignID,
		Name:          n.Name,
		Aliases:       n.Aliases,
		DiscordUserID: n.DiscordUserID,
		StandInVoice:  n.StandInVoice,
	})
	return id, nil
}

func (f *fakeManagementStore) UpdateCharacter(_ context.Context, u storage.CharacterUpdate) (storage.Character, error) {
	for i, c := range f.characters {
		if c.ID == u.ID && c.CampaignID == u.CampaignID {
			c.Name = u.Name
			c.Aliases = u.Aliases
			c.DiscordUserID = u.DiscordUserID
			f.characters[i] = c
			return c, nil
		}
	}
	return storage.Character{}, storage.ErrNotFound
}

func (f *fakeManagementStore) SetCharacterStandIn(_ context.Context, u storage.CharacterStandInUpdate) (storage.Character, error) {
	for i, c := range f.characters {
		if c.ID == u.ID && c.CampaignID == u.CampaignID {
			if u.Voice != nil {
				c.StandInVoice = *u.Voice
			}
			f.characters[i] = c
			return c, nil
		}
	}
	return storage.Character{}, storage.ErrNotFound
}

func (f *fakeManagementStore) DeleteCharacter(_ context.Context, campaignID, id uuid.UUID) error {
	for i, c := range f.characters {
		if c.ID == id && c.CampaignID == campaignID {
			f.characters = append(f.characters[:i], f.characters[i+1:]...)
			return nil
		}
	}
	return storage.ErrNotFound
}

type fakeWebSearchSvc struct {
	available bool
	queries   []string
	scopes    []websearch.Scope
	res       tool.WebSearchResult
}

func (f *fakeWebSearchSvc) Available(_ context.Context, _ uuid.UUID) bool { return f.available }

func (f *fakeWebSearchSvc) SearchWeb(ctx context.Context, query string) (tool.WebSearchResult, error) {
	f.queries = append(f.queries, query)
	if sc, ok := websearch.ScopeFrom(ctx); ok {
		f.scopes = append(f.scopes, sc)
	}
	return f.res, nil
}

type fakeSpeakerInv struct{ invalidated []uuid.UUID }

func (f *fakeSpeakerInv) InvalidateCampaign(id uuid.UUID) {
	f.invalidated = append(f.invalidated, id)
}

type fakeBlobDeleter struct{ deleted []string }

func (f *fakeBlobDeleter) Delete(_ context.Context, key string) error {
	f.deleted = append(f.deleted, key)
	return nil
}

func TestManagementTools_AgentsAndVoices(t *testing.T) {
	ctx := context.Background()
	tenantID, campaignID := uuid.New(), uuid.New()
	butler := storage.Agent{
		ID:          uuid.New(),
		CampaignID:  campaignID,
		Role:        storage.AgentRoleButler,
		Name:        "Glyphoxa",
		AddressOnly: true,
	}
	ms := newFakeManagementStore(tenantID, campaignID, butler)

	// list_voices filters by query and formats voice_id.
	lv := listVoicesTool{
		tenantID: tenantID,
		lister: func(context.Context, uuid.UUID) ([]tts.Voice, error) {
			return []tts.Voice{
				{VoiceID: "v-deep", Name: "Caleb", Language: "de", Metadata: map[string]string{"gender": "male", "style": "scholarly"}},
				{VoiceID: "v-bright", Name: "Lina", Language: "en", Metadata: map[string]string{"gender": "female"}},
			}, nil
		},
	}
	out, err := lv.Execute(ctx, json.RawMessage(`{"query":"scholarly"}`), nil)
	if err != nil {
		t.Fatalf("list_voices: %v", err)
	}
	if !strings.Contains(out, "v-deep") || strings.Contains(out, "v-bright") {
		t.Errorf("list_voices filtered output = %q", out)
	}

	// create_npc creates NPC + linked wiki node + voice + web_search grant.
	cn := createNPCTool{store: ms, campaignID: campaignID, language: "de"}
	out, err = cn.Execute(ctx, json.RawMessage(`{
		"name": "Kern-Gelehrter",
		"title": "Core Keeper Chronist",
		"persona": "Kennt alle Core-Keeper-Biome und Bosse.",
		"aliases": ["Gelehrter", "Core Keeper"],
		"voice": "v-deep",
		"tools": ["web_search", "dice", "nonexistent_tool"]
	}`), nil)
	if err != nil {
		t.Fatalf("create_npc: %v", err)
	}
	if !strings.Contains(out, "Kern-Gelehrter") || !strings.Contains(out, "web_search") || !strings.Contains(out, "nonexistent_tool") {
		t.Errorf("create_npc output = %q", out)
	}
	if len(ms.agents) != 2 {
		t.Fatalf("agents count = %d, want 2", len(ms.agents))
	}
	npc := ms.agents[1]
	if unmarshalVoice(npc.Voice) != "v-deep" {
		t.Errorf("npc voice = %q, want v-deep", unmarshalVoice(npc.Voice))
	}
	if len(ms.grants[npc.ID]) != 2 {
		t.Errorf("npc grants = %+v, want 2 (web_search, dice)", ms.grants[npc.ID])
	}

	// list_agents shows both Butler and NPC with its tools.
	la := listAgentsTool{store: ms, campaignID: campaignID}
	out, err = la.Execute(ctx, nil, nil)
	if err != nil {
		t.Fatalf("list_agents: %v", err)
	}
	if !strings.Contains(out, "Kern-Gelehrter") || !strings.Contains(out, "web_search") {
		t.Errorf("list_agents output = %q", out)
	}

	// update_agent patches name + triggers RenameAgentNode, and keeps Butler address_only=true.
	ua := updateAgentTool{store: ms, campaignID: campaignID, language: "de"}
	if _, err := ua.Execute(ctx, json.RawMessage(`{"target":"Kern-Gelehrter","name":"Azeos-Gelehrter"}`), nil); err != nil {
		t.Fatalf("update_agent NPC: %v", err)
	}
	if len(ms.renamedNodeAgents) != 1 || ms.renamedNodeAgents[0] != npc.ID {
		t.Errorf("RenameAgentNode not called for NPC rename: %v", ms.renamedNodeAgents)
	}
	if _, err := ua.Execute(ctx, json.RawMessage(`{"target":"Glyphoxa","address_only":false,"title":"Chief Butler"}`), nil); err != nil {
		t.Fatalf("update_agent Butler: %v", err)
	}
	if !ms.agents[0].AddressOnly || ms.agents[0].Title != "Chief Butler" {
		t.Errorf("Butler update = %+v, want address_only=true and title=Chief Butler", ms.agents[0])
	}

	// set_tool_grant enables with scope config, then disables.
	stg := setToolGrantTool{store: ms, campaignID: campaignID}
	if _, err := stg.Execute(ctx, json.RawMessage(`{"target":"Azeos-Gelehrter","tool_name":"kg_query","granted":true,"config":"{\"scope\":\"campaign\"}"}`), nil); err != nil {
		t.Fatalf("set_tool_grant on: %v", err)
	}
	if _, err := stg.Execute(ctx, json.RawMessage(`{"target":"Azeos-Gelehrter","tool_name":"dice","granted":false}`), nil); err != nil {
		t.Fatalf("set_tool_grant off: %v", err)
	}
	if _, err := stg.Execute(ctx, json.RawMessage(`{"target":"Azeos-Gelehrter","tool_name":"bad_tool","granted":true}`), nil); err == nil {
		t.Error("expected error for unknown tool")
	}

	// delete_agent deletes Character NPC, refuses Butler.
	da := deleteAgentTool{store: ms, campaignID: campaignID}
	if _, err := da.Execute(ctx, json.RawMessage(`{"target":"Glyphoxa"}`), nil); err == nil {
		t.Error("expected error deleting Butler")
	}
	if _, err := da.Execute(ctx, json.RawMessage(`{"target":"Azeos-Gelehrter"}`), nil); err != nil {
		t.Fatalf("delete_agent NPC: %v", err)
	}
	if len(ms.agents) != 1 {
		t.Errorf("remaining agents = %d, want 1", len(ms.agents))
	}
}

func TestManagementTools_CampaignScenesKGCharacters(t *testing.T) {
	ctx := context.Background()
	tenantID, campaignID := uuid.New(), uuid.New()
	butler := storage.Agent{ID: uuid.New(), CampaignID: campaignID, Role: storage.AgentRoleButler, Name: "Glyphoxa", AddressOnly: true}
	ms := newFakeManagementStore(tenantID, campaignID, butler)
	inv := &fakeSpeakerInv{}
	blobs := &fakeBlobDeleter{}

	// Campaign get & update.
	gc := getCampaignTool{store: ms, tenantID: tenantID, campaignID: campaignID}
	out, err := gc.Execute(ctx, nil, nil)
	if err != nil || !strings.Contains(out, "Core Keeper") {
		t.Fatalf("get_campaign = %q, %v", out, err)
	}
	uc := updateCampaignTool{store: ms, tenantID: tenantID, campaignID: campaignID}
	if _, err := uc.Execute(ctx, json.RawMessage(`{"system":"Core Keeper Wiki","recap_style":"Kurz und knackig","highlight_bar":7.5}`), nil); err != nil {
		t.Fatalf("update_campaign: %v", err)
	}
	if ms.campaign.System != "Core Keeper Wiki" || ms.campaign.RecapStyle != "Kurz und knackig" || ms.campaign.HighlightBar != 7.5 {
		t.Errorf("campaign not updated: %+v", ms.campaign)
	}
	if _, err := uc.Execute(ctx, json.RawMessage(`{"highlight_bar":99}`), nil); err == nil {
		t.Error("expected validation error for highlight_bar > 10")
	}

	// delete_scene.
	scID := uuid.New()
	ms.scenes = append(ms.scenes, storage.Scene{ID: scID, CampaignID: campaignID, Name: "The Core"})
	ds := deleteSceneTool{store: ms, campaignID: campaignID}
	if _, err := ds.Execute(ctx, json.RawMessage(`{"name":"the core"}`), nil); err != nil {
		t.Fatalf("delete_scene: %v", err)
	}
	if len(ms.scenes) != 0 {
		t.Errorf("scenes not deleted: %+v", ms.scenes)
	}

	// KG create_node, update_node, manage_edge, delete_node.
	cn := createNodeTool{store: ms, campaignID: campaignID}
	if _, err := cn.Execute(ctx, json.RawMessage(`{"name":"Azeos","node_type":"npc","body":"Sky Titan","aspects":[{"key":"Biome","value":"Azeos Wilderness"}],"tags":["Boss"]}`), nil); err != nil {
		t.Fatalf("create_node Azeos: %v", err)
	}
	if _, err := cn.Execute(ctx, json.RawMessage(`{"name":"Azeos Wilderness","node_type":"location"}`), nil); err != nil {
		t.Fatalf("create_node location: %v", err)
	}
	un := updateNodeTool{store: ms, campaignID: campaignID}
	if _, err := un.Execute(ctx, json.RawMessage(`{"target":"Azeos","add_aspects":[{"key":"Drop","value":"Azeos Soul"}],"tags":["Boss","Titan"]}`), nil); err != nil {
		t.Fatalf("update_node: %v", err)
	}
	if len(ms.nodes[0].Aspects) != 2 || len(ms.tags[ms.nodes[0].ID]) != 2 {
		t.Errorf("updated node aspects=%d tags=%v", len(ms.nodes[0].Aspects), ms.tags[ms.nodes[0].ID])
	}

	me := manageEdgeTool{store: ms, campaignID: campaignID}
	if _, err := me.Execute(ctx, json.RawMessage(`{"action":"create","from":"Azeos","to":"Azeos Wilderness","edge_type":"resides_in","note":"Boss arena","disposition":-2}`), nil); err != nil {
		t.Fatalf("manage_edge create: %v", err)
	}
	if len(ms.edges) != 1 || ms.edges[0].Note != "Boss arena" || ms.edges[0].Disposition != -2 {
		t.Errorf("edge = %+v", ms.edges)
	}
	if _, err := me.Execute(ctx, json.RawMessage(`{"action":"delete","from":"Azeos","to":"Azeos Wilderness","edge_type":"resides_in"}`), nil); err != nil {
		t.Fatalf("manage_edge delete: %v", err)
	}
	if len(ms.edges) != 0 {
		t.Errorf("edge not deleted: %+v", ms.edges)
	}

	ms.nodes[0].PortraitBlobKey = "portraits/azeos.png"
	dn := deleteNodeTool{store: ms, blobs: blobs, campaignID: campaignID}
	if _, err := dn.Execute(ctx, json.RawMessage(`{"target":"Azeos"}`), nil); err != nil {
		t.Fatalf("delete_node: %v", err)
	}
	if len(blobs.deleted) != 1 || blobs.deleted[0] != "portraits/azeos.png" {
		t.Errorf("portrait blob not deleted: %v", blobs.deleted)
	}

	// Player Characters CRUD.
	cc := createCharacterTool{store: ms, speakers: inv, campaignID: campaignID, language: "de"}
	if _, err := cc.Execute(ctx, json.RawMessage(`{"name":"Lukas","discord_user_id":"not-a-snowflake"}`), nil); err == nil {
		t.Error("expected error for invalid snowflake")
	}
	if _, err := cc.Execute(ctx, json.RawMessage(`{"name":"Lukas","discord_user_id":"123456789012345678","aliases":["Luk"],"standin_voice":"v-luk"}`), nil); err != nil {
		t.Fatalf("create_character: %v", err)
	}
	lc := listCharactersTool{store: ms, campaignID: campaignID}
	if out, err := lc.Execute(ctx, nil, nil); err != nil || !strings.Contains(out, "Lukas") || !strings.Contains(out, "v-luk") {
		t.Errorf("list_characters = %q, %v", out, err)
	}
	uchar := updateCharacterTool{store: ms, speakers: inv, campaignID: campaignID, language: "de"}
	if _, err := uchar.Execute(ctx, json.RawMessage(`{"target":"Lukas","name":"Luk","standin_voice":"v-new"}`), nil); err != nil {
		t.Fatalf("update_character: %v", err)
	}
	if ms.characters[0].Name != "Luk" || unmarshalVoice(ms.characters[0].StandInVoice) != "v-new" {
		t.Errorf("character not updated: %+v", ms.characters[0])
	}
	dc := deleteCharacterTool{store: ms, speakers: inv, campaignID: campaignID}
	if _, err := dc.Execute(ctx, json.RawMessage(`{"target":"Luk"}`), nil); err != nil {
		t.Fatalf("delete_character: %v", err)
	}
	if len(ms.characters) != 0 || len(inv.invalidated) != 3 {
		t.Errorf("characters=%d invalidated=%d", len(ms.characters), len(inv.invalidated))
	}
}

// TestExchange_WebSearchAndCreateNPCInOneTurnForGM verifies that a GM exchange
// can search the web and immediately create an NPC with web_search granted in
// the same turn, while Guest and Open Planning Call exchanges withhold all
// direct management tools.
func TestExchange_WebSearchAndCreateNPCInOneTurnForGM(t *testing.T) {
	ctx := context.Background()
	tenantID, campaignID := uuid.New(), uuid.New()
	st := newFakeStore(campaignID)
	ms := newFakeManagementStore(tenantID, campaignID, st.butler)
	ws := &fakeWebSearchSvc{
		available: true,
		res: tool.WebSearchResult{
			Answer:  "Core Keeper is an underground sandbox survival adventure game.",
			Sources: []tool.WebSearchSource{{Title: "Core Keeper Wiki", URL: "https://core-keeper.fandom.com/wiki/Core_Keeper_Wiki"}},
		},
	}

	prov := &scriptedProvider{
		scripts: [][]llm.StreamEvent{
			{
				{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "c1", Name: "web_search", Input: json.RawMessage(`{"query":"Core Keeper game"}`)}},
				{Type: llm.EventUsage, Usage: llm.Usage{InputTokens: 20, OutputTokens: 10}},
				{Type: llm.EventDone, StopReason: "tool_use"},
			},
			{
				{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "c2", Name: "create_npc", Input: json.RawMessage(`{"name":"Kern-Gelehrter","tools":["web_search"]}`)}},
				{Type: llm.EventUsage, Usage: llm.Usage{InputTokens: 30, OutputTokens: 15}},
				{Type: llm.EventDone, StopReason: "tool_use"},
			},
			textDone("Ich habe den Kern-Gelehrten mit aktivierter Websuche angelegt."),
		},
	}

	eng, _, _ := newTestEngine(t, st, prov, WithManagementStore(ms), WithWebSearch(ws))

	var seenTools []string
	ev := &captureEvents{onTool: func(name string, isErr bool) {
		if isErr {
			t.Errorf("unexpected tool error for %s", name)
		}
		seenTools = append(seenTools, name)
	}}
	res, err := eng.Exchange(ctx, tenantID, ms.campaign, st.thread.ID, "Recherchiere Core Keeper und leg mir einen NPC mit Websuche an", ev)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if !strings.Contains(res.AssistantMessage.Content, "Kern-Gelehrten") {
		t.Errorf("assistant content = %q", res.AssistantMessage.Content)
	}
	if !slices.Equal(seenTools, []string{"web_search", "create_npc"}) {
		t.Errorf("tools executed = %v, want [web_search create_npc]", seenTools)
	}
	if len(ws.scopes) != 1 || ws.scopes[0].TenantID != tenantID || ws.scopes[0].BudgetKey != st.thread.ID {
		t.Errorf("web_search scope = %+v", ws.scopes)
	}
	if len(ms.agents) != 2 || ms.agents[1].Name != "Kern-Gelehrter" {
		t.Errorf("NPC not created: %+v", ms.agents)
	}
	if len(ms.grants[ms.agents[1].ID]) != 1 || ms.grants[ms.agents[1].ID][0].ToolName != "web_search" {
		t.Errorf("NPC web_search grant = %+v", ms.grants[ms.agents[1].ID])
	}

	// Guest (WithoutManagement) must NOT see create_npc or any direct management tool.
	guestFacts, err := eng.VoiceGreetingFacts(WithoutManagement(ctx), tenantID, ms.campaign)
	if err != nil {
		t.Fatalf("VoiceGreetingFacts guest: %v", err)
	}
	if slices.Contains(guestFacts.Tools, "create_npc") || slices.Contains(guestFacts.Tools, "update_campaign") {
		t.Errorf("management tools leaked into WithoutManagement ctx: %v", guestFacts.Tools)
	}
	if !slices.Contains(guestFacts.Tools, "web_search") {
		t.Errorf("web_search missing from greeting facts when available: %v", guestFacts.Tools)
	}

	// GM greeting facts DO include create_npc and web_search.
	gmFacts, err := eng.VoiceGreetingFacts(ctx, tenantID, ms.campaign)
	if err != nil {
		t.Fatalf("VoiceGreetingFacts GM: %v", err)
	}
	for _, want := range []string{"create_npc", "update_agent", "set_tool_grant", "web_search", "update_campaign"} {
		if !slices.Contains(gmFacts.Tools, want) {
			t.Errorf("GM greeting facts missing %s: %v", want, gmFacts.Tools)
		}
	}
}

type captureEvents struct {
	text   strings.Builder
	onTool func(name string, isErr bool)
}

func (c *captureEvents) Text(delta string) error {
	c.text.WriteString(delta)
	return nil
}

func (c *captureEvents) Tool(name string, isErr bool) {
	if c.onTool != nil {
		c.onTool(name, isErr)
	}
}

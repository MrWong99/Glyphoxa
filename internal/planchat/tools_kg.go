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
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
)

// Direct Knowledge Graph (World Wiki) management tools for the GM planning
// chat: create_node, update_node, delete_node, manage_edge. Available only to
// GM exchanges (never Campaign Guests or non-GM Open Planning Call turns).

type aspectInput struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	GMPrivate bool   `json:"gm_private"`
}

func parseNodeType(raw string) (storage.KGNodeType, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "character":
		return storage.KGNodeCharacter, true
	case "npc":
		return storage.KGNodeNPC, true
	case "location":
		return storage.KGNodeLocation, true
	case "faction":
		return storage.KGNodeFaction, true
	case "item":
		return storage.KGNodeItem, true
	case "plot_thread", "plotthread":
		return storage.KGNodePlotThread, true
	case "note":
		return storage.KGNodeNote, true
	default:
		return "", false
	}
}

func parseEdgeType(raw string) (storage.KGEdgeType, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case kgvocab.RelationResidesIn:
		return storage.KGEdgeResidesIn, true
	case kgvocab.RelationMemberOf:
		return storage.KGEdgeMemberOf, true
	case kgvocab.RelationOwns:
		return storage.KGEdgeOwns, true
	case kgvocab.RelationKnows:
		return storage.KGEdgeKnows, true
	case kgvocab.RelationEnemyOf:
		return storage.KGEdgeEnemyOf, true
	case kgvocab.RelationAllyOf:
		return storage.KGEdgeAllyOf, true
	case kgvocab.RelationParentOf:
		return storage.KGEdgeParentOf, true
	case kgvocab.RelationParticipatedIn:
		return storage.KGEdgeParticipatedIn, true
	case kgvocab.RelationMentionedIn:
		return storage.KGEdgeMentionedIn, true
	default:
		return "", false
	}
}

func convertAspects(in []aspectInput) ([]storage.NewKGNodeAspect, error) {
	out := make([]storage.NewKGNodeAspect, 0, len(in))
	for _, a := range in {
		k := strings.TrimSpace(a.Key)
		v := strings.TrimSpace(a.Value)
		if k == "" && v == "" {
			continue
		}
		if utf8.RuneCountInString(k) > kgvocab.MaxAspectKeyRunes {
			return nil, fmt.Errorf("aspect key is too long (max %d characters)", kgvocab.MaxAspectKeyRunes)
		}
		if utf8.RuneCountInString(v) > kgvocab.MaxAspectValueRunes {
			return nil, fmt.Errorf("aspect value is too long (max %d characters)", kgvocab.MaxAspectValueRunes)
		}
		out = append(out, storage.NewKGNodeAspect{
			Key:       k,
			Value:     v,
			GMPrivate: a.GMPrivate,
		})
	}
	if len(out) > kgvocab.MaxAspectsPerNode {
		return nil, fmt.Errorf("at most %d aspects per entry", kgvocab.MaxAspectsPerNode)
	}
	return out, nil
}

// resolveNode locates a KG Node in campaignID by UUID or case-insensitive name.
func resolveNode(ctx context.Context, store ManagementStore, campaignID uuid.UUID, target string) (storage.KGNode, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return storage.KGNode{}, errors.New("target node name or id must not be empty")
	}
	nodes, err := store.ListNodes(ctx, campaignID)
	if err != nil {
		return storage.KGNode{}, err
	}
	if id, err := uuid.Parse(target); err == nil {
		for _, n := range nodes {
			if n.ID == id {
				return n, nil
			}
		}
		return storage.KGNode{}, fmt.Errorf("no wiki entry found with id %q", target)
	}
	var hits []storage.KGNode
	for _, n := range nodes {
		if strings.EqualFold(n.Name, target) {
			hits = append(hits, n)
		}
	}
	if len(hits) == 0 {
		return storage.KGNode{}, fmt.Errorf("no wiki entry named %q in this campaign", target)
	}
	if len(hits) > 1 {
		parts := make([]string, 0, len(hits))
		for _, h := range hits {
			parts = append(parts, fmt.Sprintf("%s (%s, id: %s)", h.Name, h.Type, h.ID))
		}
		return storage.KGNode{}, fmt.Errorf("multiple wiki entries named %q (%s); specify the UUID instead", target, strings.Join(parts, "; "))
	}
	return hits[0], nil
}

// --- create_node ------------------------------------------------------------

type createNodeTool struct {
	store      ManagementStore
	campaignID uuid.UUID
}

func (createNodeTool) Name() string { return "create_node" }

func (createNodeTool) Description() string {
	return "Directly create a new Knowledge Graph (World Wiki) entry in this campaign with optional body, " +
		"structured aspects, GM-private visibility, and tags. Use when the GM explicitly asks to add a wiki entry directly."
}

func (createNodeTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "Entry name (required)."},
    "node_type": {"type": "string", "enum": ["character", "npc", "location", "faction", "item", "plot_thread", "note"], "description": "Entity type (immutable after creation)."},
    "body": {"type": "string", "description": "Free-form markdown description."},
    "gm_private": {"type": "boolean", "description": "If true, hidden from players and NPC prompts."},
    "aspects": {
      "type": "array",
      "description": "Structured key/value facts attached to this entry.",
      "items": {
        "type": "object",
        "properties": {
          "key": {"type": "string"},
          "value": {"type": "string"},
          "gm_private": {"type": "boolean"}
        },
        "required": ["value"]
      }
    },
    "tags": {"type": "array", "items": {"type": "string"}, "description": "Optional GM organization tags."}
  },
  "required": ["name", "node_type"]
}`)
}

func (createNodeTool) ReadOnly() bool      { return false }
func (createNodeTool) DirectWrite() bool   { return true }
func (createNodeTool) SupportsScope() bool { return false }

func (t createNodeTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Name      string        `json:"name"`
		NodeType  string        `json:"node_type"`
		Body      string        `json:"body"`
		GMPrivate bool          `json:"gm_private"`
		Aspects   []aspectInput `json:"aspects"`
		Tags      []string      `json:"tags"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("create_node: invalid arguments: %w", err)
	}
	name := strings.TrimSpace(a.Name)
	if name == "" {
		return "", errors.New("create_node: name must not be empty")
	}
	nt, ok := parseNodeType(a.NodeType)
	if !ok {
		return "", fmt.Errorf("create_node: invalid node_type %q", a.NodeType)
	}
	aspects, err := convertAspects(a.Aspects)
	if err != nil {
		return "", fmt.Errorf("create_node: %w", err)
	}

	created, err := t.store.CreateNodeWithAspects(ctx, storage.NewKGNode{
		CampaignID: t.campaignID,
		Type:       nt,
		Name:       name,
		Body:       strings.TrimSpace(a.Body),
		GMPrivate:  a.GMPrivate,
	}, aspects)
	if err != nil {
		return "", fmt.Errorf("create_node: %w", err)
	}

	tagNote := ""
	if len(a.Tags) > 0 {
		if err := t.store.SetNodeTags(ctx, t.campaignID, created.ID, a.Tags); err != nil {
			tagNote = fmt.Sprintf(" (tags could not be saved: %v)", err)
		} else {
			tagNote = fmt.Sprintf(" Tags: [%s].", strings.Join(cleanStrings(a.Tags), ", "))
		}
	}
	return fmt.Sprintf("Created wiki entry %q (%s, id: %s, gm_private: %t, aspects: %d).%s",
		created.Name, created.Type, created.ID, created.GMPrivate, len(created.Aspects), tagNote), nil
}

// --- update_node ------------------------------------------------------------

type updateNodeTool struct {
	store      ManagementStore
	campaignID uuid.UUID
}

func (updateNodeTool) Name() string { return "update_node" }

func (updateNodeTool) Description() string {
	return "Directly update an existing Knowledge Graph (World Wiki) entry by name or UUID. " +
		"Only supplied fields are modified. Use add_aspects to append new facts while keeping existing ones, " +
		"or aspects to replace the full list. Player-linked Character entry bodies (Player Profiles) are preserved."
}

func (updateNodeTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Current name or UUID of the wiki entry."},
    "name": {"type": "string", "description": "New name."},
    "body": {"type": "string", "description": "Replacement body text (ignored for Character-linked Player Profiles)."},
    "gm_private": {"type": "boolean", "description": "Toggle GM-private visibility."},
    "aspects": {
      "type": "array",
      "description": "Replace all aspects with this list.",
      "items": {
        "type": "object",
        "properties": {
          "key": {"type": "string"},
          "value": {"type": "string"},
          "gm_private": {"type": "boolean"}
        },
        "required": ["value"]
      }
    },
    "add_aspects": {
      "type": "array",
      "description": "Append these aspects while keeping existing ones.",
      "items": {
        "type": "object",
        "properties": {
          "key": {"type": "string"},
          "value": {"type": "string"},
          "gm_private": {"type": "boolean"}
        },
        "required": ["value"]
      }
    },
    "tags": {"type": "array", "items": {"type": "string"}, "description": "Replacement tag list ([] clears tags)."}
  },
  "required": ["target"]
}`)
}

func (updateNodeTool) ReadOnly() bool      { return false }
func (updateNodeTool) DirectWrite() bool   { return true }
func (updateNodeTool) SupportsScope() bool { return false }

func (t updateNodeTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Target     string         `json:"target"`
		Name       *string        `json:"name"`
		Body       *string        `json:"body"`
		GMPrivate  *bool          `json:"gm_private"`
		Aspects    *[]aspectInput `json:"aspects"`
		AddAspects []aspectInput  `json:"add_aspects"`
		Tags       *[]string      `json:"tags"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("update_node: invalid arguments: %w", err)
	}
	existing, err := resolveNode(ctx, t.store, t.campaignID, a.Target)
	if err != nil {
		return "", fmt.Errorf("update_node: %w", err)
	}

	upd := storage.KGNodeUpdate{
		ID:         existing.ID,
		CampaignID: t.campaignID,
		Name:       existing.Name,
		Body:       existing.Body,
		GMPrivate:  existing.GMPrivate,
	}
	if a.Name != nil {
		n := strings.TrimSpace(*a.Name)
		if n == "" {
			return "", errors.New("update_node: name must not be empty")
		}
		upd.Name = n
	}
	profileSkipped := false
	if a.Body != nil {
		if existing.CharacterID.Valid {
			profileSkipped = true
		} else {
			upd.Body = strings.TrimSpace(*a.Body)
		}
	}
	if a.GMPrivate != nil {
		upd.GMPrivate = *a.GMPrivate
	}

	// Build aspect write: preserve existing by default, replace when `aspects`
	// is supplied, or append when `add_aspects` is supplied.
	existingRows := make([]storage.NewKGNodeAspect, 0, len(existing.Aspects))
	knownIDs := make([]uuid.UUID, 0, len(existing.Aspects))
	for _, ex := range existing.Aspects {
		existingRows = append(existingRows, storage.NewKGNodeAspect{
			ID:        ex.ID,
			Key:       ex.Key,
			Value:     ex.Value,
			GMPrivate: ex.GMPrivate,
		})
		knownIDs = append(knownIDs, ex.ID)
	}

	var aspectWrite storage.KGNodeAspectWrite
	switch {
	case a.Aspects != nil:
		rows, cerr := convertAspects(*a.Aspects)
		if cerr != nil {
			return "", fmt.Errorf("update_node: %w", cerr)
		}
		aspectWrite = storage.KGNodeAspectWrite{Rows: rows, Known: knownIDs}
	case len(a.AddAspects) > 0:
		added, cerr := convertAspects(a.AddAspects)
		if cerr != nil {
			return "", fmt.Errorf("update_node: %w", cerr)
		}
		combined := append(existingRows, added...)
		if len(combined) > kgvocab.MaxAspectsPerNode {
			return "", fmt.Errorf("update_node: at most %d aspects per entry", kgvocab.MaxAspectsPerNode)
		}
		aspectWrite = storage.KGNodeAspectWrite{Rows: combined, Known: knownIDs}
	default:
		aspectWrite = storage.KGNodeAspectWrite{Rows: existingRows, Known: knownIDs}
	}

	updated, err := t.store.UpdateNodeWithAspects(ctx, upd, aspectWrite)
	if err != nil {
		return "", fmt.Errorf("update_node: %w", err)
	}

	var notes []string
	if profileSkipped {
		notes = append(notes, "body unchanged because this entry's body is a player's Player Profile")
	}
	if a.Tags != nil {
		if err := t.store.SetNodeTags(ctx, t.campaignID, updated.ID, *a.Tags); err != nil {
			notes = append(notes, fmt.Sprintf("tags failed: %v", err))
		} else {
			notes = append(notes, fmt.Sprintf("tags set to [%s]", strings.Join(cleanStrings(*a.Tags), ", ")))
		}
	}
	suffix := ""
	if len(notes) > 0 {
		suffix = " (" + strings.Join(notes, "; ") + ")"
	}
	return fmt.Sprintf("Updated wiki entry %q (%s, id: %s, gm_private: %t, aspects: %d).%s",
		updated.Name, updated.Type, updated.ID, updated.GMPrivate, len(updated.Aspects), suffix), nil
}

// --- delete_node ------------------------------------------------------------

type deleteNodeTool struct {
	store      ManagementStore
	blobs      BlobDeleter
	campaignID uuid.UUID
}

func (deleteNodeTool) Name() string { return "delete_node" }

func (deleteNodeTool) Description() string {
	return "Delete a Knowledge Graph (World Wiki) entry by name or UUID."
}

func (deleteNodeTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Name or UUID of the wiki entry to delete."}
  },
  "required": ["target"]
}`)
}

func (deleteNodeTool) ReadOnly() bool      { return false }
func (deleteNodeTool) DirectWrite() bool   { return true }
func (deleteNodeTool) SupportsScope() bool { return false }

func (t deleteNodeTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Target string `json:"target"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("delete_node: invalid arguments: %w", err)
	}
	existing, err := resolveNode(ctx, t.store, t.campaignID, a.Target)
	if err != nil {
		return "", fmt.Errorf("delete_node: %w", err)
	}
	portraitKey, err := t.store.DeleteNode(ctx, t.campaignID, existing.ID)
	if err != nil {
		return "", fmt.Errorf("delete_node: %w", err)
	}
	if portraitKey != "" && t.blobs != nil {
		_ = t.blobs.Delete(ctx, portraitKey)
	}
	return fmt.Sprintf("Deleted wiki entry %q (%s, id: %s).", existing.Name, existing.Type, existing.ID), nil
}

// --- manage_edge ------------------------------------------------------------

type manageEdgeTool struct {
	store      ManagementStore
	campaignID uuid.UUID
}

func (manageEdgeTool) Name() string { return "manage_edge" }

func (manageEdgeTool) Description() string {
	return "Create or delete a directional relationship (Edge) between two Knowledge Graph entries in this campaign. " +
		"Supported edge_types: resides_in, member_of, owns, knows, enemy_of, ally_of, parent_of, participated_in, mentioned_in."
}

func (manageEdgeTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {"type": "string", "enum": ["create", "delete"], "description": "Whether to create or delete the relationship."},
    "from": {"type": "string", "description": "Source wiki entry name or UUID."},
    "to": {"type": "string", "description": "Target wiki entry name or UUID."},
    "edge_type": {"type": "string", "enum": ["resides_in", "member_of", "owns", "knows", "enemy_of", "ally_of", "parent_of", "participated_in", "mentioned_in"], "description": "Relationship type."},
    "note": {"type": "string", "description": "Optional short note describing the relationship (create only)."},
    "disposition": {"type": "integer", "minimum": -2, "maximum": 2, "description": "Optional feeling from -2 (hostile) to +2 (devoted) (create only)."}
  },
  "required": ["action", "from", "to", "edge_type"]
}`)
}

func (manageEdgeTool) ReadOnly() bool      { return false }
func (manageEdgeTool) DirectWrite() bool   { return true }
func (manageEdgeTool) SupportsScope() bool { return false }

func (t manageEdgeTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Action      string `json:"action"`
		From        string `json:"from"`
		To          string `json:"to"`
		EdgeType    string `json:"edge_type"`
		Note        string `json:"note"`
		Disposition int    `json:"disposition"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("manage_edge: invalid arguments: %w", err)
	}
	et, ok := parseEdgeType(a.EdgeType)
	if !ok {
		return "", fmt.Errorf("manage_edge: invalid edge_type %q", a.EdgeType)
	}
	fromNode, err := resolveNode(ctx, t.store, t.campaignID, a.From)
	if err != nil {
		return "", fmt.Errorf("manage_edge (from): %w", err)
	}
	toNode, err := resolveNode(ctx, t.store, t.campaignID, a.To)
	if err != nil {
		return "", fmt.Errorf("manage_edge (to): %w", err)
	}

	switch strings.ToLower(strings.TrimSpace(a.Action)) {
	case "create":
		note := strings.TrimSpace(a.Note)
		if utf8.RuneCountInString(note) > kgvocab.MaxEdgeNoteRunes {
			return "", fmt.Errorf("manage_edge: note is too long (max %d characters)", kgvocab.MaxEdgeNoteRunes)
		}
		if a.Disposition < -2 || a.Disposition > 2 {
			return "", errors.New("manage_edge: disposition must be between -2 and +2")
		}
		edge, err := t.store.CreateEdge(ctx, storage.NewKGEdge{
			CampaignID: t.campaignID,
			FromNodeID: fromNode.ID,
			ToNodeID:   toNode.ID,
			Type:       et,
		})
		if err != nil {
			if errors.Is(err, storage.ErrConflict) {
				return fmt.Sprintf("Relationship %q —[%s]→ %q already exists.", fromNode.Name, et, toNode.Name), nil
			}
			return "", fmt.Errorf("manage_edge: %w", err)
		}
		if note != "" || a.Disposition != 0 {
			if _, err := t.store.UpdateEdgeDetails(ctx, t.campaignID, edge.ID, note, a.Disposition); err != nil {
				return fmt.Sprintf("Created relationship %q —[%s]→ %q (details update failed: %v).", fromNode.Name, et, toNode.Name, err), nil
			}
		}
		return fmt.Sprintf("Created relationship %q —[%s]→ %q.", fromNode.Name, et, toNode.Name), nil

	case "delete":
		outgoing, _, err := t.store.NodeEdges(ctx, t.campaignID, fromNode.ID)
		if err != nil {
			return "", fmt.Errorf("manage_edge: %w", err)
		}
		for _, e := range outgoing {
			if e.ToNodeID == toNode.ID && e.Type == et {
				if err := t.store.DeleteEdge(ctx, t.campaignID, e.ID); err != nil {
					return "", fmt.Errorf("manage_edge: %w", err)
				}
				return fmt.Sprintf("Deleted relationship %q —[%s]→ %q.", fromNode.Name, et, toNode.Name), nil
			}
		}
		return fmt.Sprintf("No relationship %q —[%s]→ %q was found.", fromNode.Name, et, toNode.Name), nil

	default:
		return "", fmt.Errorf("manage_edge: action must be \"create\" or \"delete\", got %q", a.Action)
	}
}

package glyphoxatools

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

type aspectInput struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	GMPrivate bool   `json:"gm_private"`
}

func parseNodeType(raw string) (storage.KGNodeType, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case kgvocab.NodeTypeCharacter:
		return storage.KGNodeCharacter, true
	case kgvocab.NodeTypeNPC:
		return storage.KGNodeNPC, true
	case kgvocab.NodeTypeLocation:
		return storage.KGNodeLocation, true
	case kgvocab.NodeTypeFaction:
		return storage.KGNodeFaction, true
	case kgvocab.NodeTypeItem:
		return storage.KGNodeItem, true
	case kgvocab.NodeTypePlotThread, "plotthread":
		return storage.KGNodePlotThread, true
	case kgvocab.NodeTypeNote:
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
			return nil, fmt.Errorf("%w: aspect key is too long (max %d characters)", ErrInvalidArgs, kgvocab.MaxAspectKeyRunes)
		}
		if utf8.RuneCountInString(v) > kgvocab.MaxAspectValueRunes {
			return nil, fmt.Errorf("%w: aspect value is too long (max %d characters)", ErrInvalidArgs, kgvocab.MaxAspectValueRunes)
		}
		out = append(out, storage.NewKGNodeAspect{
			Key:       k,
			Value:     v,
			GMPrivate: a.GMPrivate,
		})
	}
	if len(out) > kgvocab.MaxAspectsPerNode {
		return nil, fmt.Errorf("%w: at most %d aspects per entry", ErrInvalidArgs, kgvocab.MaxAspectsPerNode)
	}
	return out, nil
}

func (s *Service) resolveNode(ctx context.Context, campaignID uuid.UUID, target string) (storage.KGNode, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return storage.KGNode{}, fmt.Errorf("%w: target node name or id must not be empty", ErrInvalidArgs)
	}
	nodes, err := s.store.ListNodes(ctx, campaignID)
	if err != nil {
		return storage.KGNode{}, err
	}
	if id, err := uuid.Parse(target); err == nil {
		for _, n := range nodes {
			if n.ID == id {
				return n, nil
			}
		}
		return storage.KGNode{}, fmt.Errorf("%w: no wiki entry found with id %q", ErrNotFound, target)
	}
	var hits []storage.KGNode
	for _, n := range nodes {
		if strings.EqualFold(n.Name, target) {
			hits = append(hits, n)
		}
	}
	if len(hits) == 0 {
		return storage.KGNode{}, fmt.Errorf("%w: no wiki entry named %q in this campaign", ErrNotFound, target)
	}
	if len(hits) > 1 {
		parts := make([]string, 0, len(hits))
		for _, h := range hits {
			parts = append(parts, fmt.Sprintf("%s (%s, id: %s)", h.Name, h.Type, h.ID))
		}
		return storage.KGNode{}, fmt.Errorf("%w: multiple wiki entries named %q (%s); specify the UUID instead", ErrConflict, target, strings.Join(parts, "; "))
	}
	return hits[0], nil
}

// --- create_node (GM-only) --------------------------------------------------

func (s *Service) execCreateNode(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Name      string        `json:"name"`
		NodeType  string        `json:"node_type"`
		Body      string        `json:"body"`
		GMPrivate bool          `json:"gm_private"`
		Aspects   []aspectInput `json:"aspects"`
		Tags      []string      `json:"tags"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	name := strings.TrimSpace(a.Name)
	if name == "" {
		return Result{}, fmt.Errorf("%w: name must not be empty", ErrInvalidArgs)
	}
	nt, ok := parseNodeType(a.NodeType)
	if !ok {
		return Result{}, fmt.Errorf("%w: invalid node_type %q", ErrInvalidArgs, a.NodeType)
	}
	aspects, err := convertAspects(a.Aspects)
	if err != nil {
		return Result{}, err
	}

	created, err := s.store.CreateNodeWithAspects(ctx, storage.NewKGNode{
		CampaignID: caller.CampaignID,
		Type:       nt,
		Name:       name,
		Body:       strings.TrimSpace(a.Body),
		GMPrivate:  a.GMPrivate,
	}, aspects)
	if err != nil {
		return Result{}, mapStoreErr("create_node", err)
	}

	tagNote := ""
	if len(a.Tags) > 0 {
		if err := s.store.SetNodeTags(ctx, caller.CampaignID, created.ID, a.Tags); err != nil {
			tagNote = fmt.Sprintf(" (tags could not be saved: %v)", err)
		} else {
			tagNote = fmt.Sprintf(" Tags: [%s].", strings.Join(cleanStrings(a.Tags), ", "))
		}
	}
	return Result{
		Data: map[string]any{
			"id":         created.ID.String(),
			"name":       created.Name,
			"node_type":  string(created.Type),
			"gm_private": created.GMPrivate,
			"aspects":    len(created.Aspects),
		},
		Text: fmt.Sprintf("Created wiki entry %q (%s, id: %s, gm_private: %t, aspects: %d).%s",
			created.Name, created.Type, created.ID, created.GMPrivate, len(created.Aspects), tagNote),
		Targets: map[string]string{"node_id": created.ID.String()},
	}, nil
}

// --- update_node (GM-only) --------------------------------------------------

func (s *Service) execUpdateNode(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Target     string         `json:"target"`
		Name       *string        `json:"name"`
		Body       *string        `json:"body"`
		GMPrivate  *bool          `json:"gm_private"`
		Aspects    *[]aspectInput `json:"aspects"`
		AddAspects []aspectInput  `json:"add_aspects"`
		Tags       *[]string      `json:"tags"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	existing, err := s.resolveNode(ctx, caller.CampaignID, a.Target)
	if err != nil {
		return Result{}, fmt.Errorf("update_node: %w", err)
	}

	upd := storage.KGNodeUpdate{
		ID:         existing.ID,
		CampaignID: caller.CampaignID,
		Name:       existing.Name,
		Body:       existing.Body,
		GMPrivate:  existing.GMPrivate,
	}
	if a.Name != nil {
		n := strings.TrimSpace(*a.Name)
		if n == "" {
			return Result{}, fmt.Errorf("%w: name must not be empty", ErrInvalidArgs)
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
			return Result{}, cerr
		}
		aspectWrite = storage.KGNodeAspectWrite{Rows: rows, Known: knownIDs}
	case len(a.AddAspects) > 0:
		added, cerr := convertAspects(a.AddAspects)
		if cerr != nil {
			return Result{}, cerr
		}
		combined := append(existingRows, added...)
		if len(combined) > kgvocab.MaxAspectsPerNode {
			return Result{}, fmt.Errorf("%w: at most %d aspects per entry", ErrInvalidArgs, kgvocab.MaxAspectsPerNode)
		}
		aspectWrite = storage.KGNodeAspectWrite{Rows: combined, Known: knownIDs}
	default:
		aspectWrite = storage.KGNodeAspectWrite{Rows: existingRows, Known: knownIDs}
	}

	updated, err := s.store.UpdateNodeWithAspects(ctx, upd, aspectWrite)
	if err != nil {
		return Result{}, mapStoreErr("update_node", err)
	}

	var notes []string
	if profileSkipped {
		notes = append(notes, "body unchanged because this entry's body is a player's Player Profile")
	}
	if a.Tags != nil {
		if err := s.store.SetNodeTags(ctx, caller.CampaignID, updated.ID, *a.Tags); err != nil {
			notes = append(notes, fmt.Sprintf("tags failed: %v", err))
		} else {
			notes = append(notes, fmt.Sprintf("tags set to [%s]", strings.Join(cleanStrings(*a.Tags), ", ")))
		}
	}
	suffix := ""
	if len(notes) > 0 {
		suffix = " (" + strings.Join(notes, "; ") + ")"
	}
	return Result{
		Data: map[string]any{
			"id":              updated.ID.String(),
			"name":            updated.Name,
			"node_type":       string(updated.Type),
			"gm_private":      updated.GMPrivate,
			"aspects":         len(updated.Aspects),
			"profile_skipped": profileSkipped,
		},
		Text: fmt.Sprintf("Updated wiki entry %q (%s, id: %s, gm_private: %t, aspects: %d).%s",
			updated.Name, updated.Type, updated.ID, updated.GMPrivate, len(updated.Aspects), suffix),
		Targets: map[string]string{"node_id": updated.ID.String()},
	}, nil
}

// --- delete_node (GM-only, blocked on SurfaceVoice) -------------------------

func (s *Service) execDeleteNode(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Target string `json:"target"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	existing, err := s.resolveNode(ctx, caller.CampaignID, a.Target)
	if err != nil {
		return Result{}, fmt.Errorf("delete_node: %w", err)
	}
	portraitKey, err := s.store.DeleteNode(ctx, caller.CampaignID, existing.ID)
	if err != nil {
		return Result{}, mapStoreErr("delete_node", err)
	}
	if portraitKey != "" && s.blobs != nil {
		_ = s.blobs.Delete(ctx, portraitKey)
	}
	return Result{
		Data: map[string]any{
			"id":        existing.ID.String(),
			"name":      existing.Name,
			"node_type": string(existing.Type),
			"deleted":   true,
		},
		Text:    fmt.Sprintf("Deleted wiki entry %q (%s, id: %s).", existing.Name, existing.Type, existing.ID),
		Targets: map[string]string{"node_id": existing.ID.String()},
	}, nil
}

// --- manage_edge (GM-only) --------------------------------------------------

func (s *Service) execManageEdge(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Action      string `json:"action"`
		From        string `json:"from"`
		To          string `json:"to"`
		EdgeType    string `json:"edge_type"`
		Note        string `json:"note"`
		Disposition int    `json:"disposition"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	et, ok := parseEdgeType(a.EdgeType)
	if !ok {
		return Result{}, fmt.Errorf("%w: invalid edge_type %q", ErrInvalidArgs, a.EdgeType)
	}
	fromNode, err := s.resolveNode(ctx, caller.CampaignID, a.From)
	if err != nil {
		return Result{}, fmt.Errorf("manage_edge (from): %w", err)
	}
	toNode, err := s.resolveNode(ctx, caller.CampaignID, a.To)
	if err != nil {
		return Result{}, fmt.Errorf("manage_edge (to): %w", err)
	}
	targets := map[string]string{
		"from_node_id": fromNode.ID.String(),
		"to_node_id":   toNode.ID.String(),
		"edge_type":    string(et),
	}

	switch strings.ToLower(strings.TrimSpace(a.Action)) {
	case "create":
		note := strings.TrimSpace(a.Note)
		if utf8.RuneCountInString(note) > kgvocab.MaxEdgeNoteRunes {
			return Result{}, fmt.Errorf("%w: note is too long (max %d characters)", ErrInvalidArgs, kgvocab.MaxEdgeNoteRunes)
		}
		if a.Disposition < -2 || a.Disposition > 2 {
			return Result{}, fmt.Errorf("%w: disposition must be between -2 and +2", ErrInvalidArgs)
		}
		edge, err := s.store.CreateEdge(ctx, storage.NewKGEdge{
			CampaignID: caller.CampaignID,
			FromNodeID: fromNode.ID,
			ToNodeID:   toNode.ID,
			Type:       et,
		})
		if err != nil {
			if errors.Is(err, storage.ErrConflict) {
				return Result{
					Data: map[string]any{
						"action":    "create",
						"exists":    true,
						"from":      fromNode.Name,
						"to":        toNode.Name,
						"edge_type": string(et),
					},
					Text:    fmt.Sprintf("Relationship %q —[%s]→ %q already exists.", fromNode.Name, et, toNode.Name),
					Targets: targets,
				}, nil
			}
			return Result{}, mapStoreErr("manage_edge", err)
		}
		targets["edge_id"] = edge.ID.String()
		text := fmt.Sprintf("Created relationship %q —[%s]→ %q.", fromNode.Name, et, toNode.Name)
		if note != "" || a.Disposition != 0 {
			if _, err := s.store.UpdateEdgeDetails(ctx, caller.CampaignID, edge.ID, note, a.Disposition); err != nil {
				text = fmt.Sprintf("Created relationship %q —[%s]→ %q (details update failed: %v).", fromNode.Name, et, toNode.Name, err)
			}
		}
		return Result{
			Data: map[string]any{
				"action":    "create",
				"edge_id":   edge.ID.String(),
				"from":      fromNode.Name,
				"to":        toNode.Name,
				"edge_type": string(et),
			},
			Text:    text,
			Targets: targets,
		}, nil

	case "delete":
		outgoing, _, err := s.store.NodeEdges(ctx, caller.CampaignID, fromNode.ID)
		if err != nil {
			return Result{}, mapStoreErr("manage_edge", err)
		}
		for _, e := range outgoing {
			if e.ToNodeID == toNode.ID && e.Type == et {
				if err := s.store.DeleteEdge(ctx, caller.CampaignID, e.ID); err != nil {
					return Result{}, mapStoreErr("manage_edge", err)
				}
				targets["edge_id"] = e.ID.String()
				return Result{
					Data: map[string]any{
						"action":    "delete",
						"deleted":   true,
						"edge_id":   e.ID.String(),
						"from":      fromNode.Name,
						"to":        toNode.Name,
						"edge_type": string(et),
					},
					Text:    fmt.Sprintf("Deleted relationship %q —[%s]→ %q.", fromNode.Name, et, toNode.Name),
					Targets: targets,
				}, nil
			}
		}
		return Result{
			Data: map[string]any{
				"action":    "delete",
				"deleted":   false,
				"from":      fromNode.Name,
				"to":        toNode.Name,
				"edge_type": string(et),
			},
			Text:    fmt.Sprintf("No relationship %q —[%s]→ %q was found.", fromNode.Name, et, toNode.Name),
			Targets: targets,
		}, nil

	default:
		return Result{}, fmt.Errorf("%w: action must be \"create\" or \"delete\", got %q", ErrInvalidArgs, a.Action)
	}
}

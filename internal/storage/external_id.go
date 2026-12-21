package storage

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// External ID resolvers (#729): campaign-scoped lookups by
// (external_source, external_id) backed by the partial indexes from migration
// 00075. Each requires an exact single match: 0 rows -> ErrNotFound, >1 rows ->
// ErrConflict.

// ResolveMapByExternalID finds the Map in campaignID matching (source, externalID).
func (s *Store) ResolveMapByExternalID(ctx context.Context, campaignID uuid.UUID, source, externalID string) (CampaignMap, error) {
	if source == "" || externalID == "" {
		return CampaignMap{}, ErrNotFound
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+campaignMapColumns+`
		   FROM campaign_map
		  WHERE campaign_id = $1 AND external_source = $2 AND external_id = $3
		  LIMIT 2`, campaignID, source, externalID)
	if err != nil {
		return CampaignMap{}, fmt.Errorf("storage: resolve map by external id: %w", err)
	}
	defer rows.Close()

	var found []CampaignMap
	for rows.Next() {
		m, err := scanCampaignMap(rows)
		if err != nil {
			return CampaignMap{}, fmt.Errorf("storage: scan resolved external map: %w", err)
		}
		found = append(found, m)
	}
	if err := rows.Err(); err != nil {
		return CampaignMap{}, fmt.Errorf("storage: resolve map by external id: %w", err)
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return CampaignMap{}, ErrNotFound
	default:
		return CampaignMap{}, ErrConflict
	}
}

// ResolvePinByExternalID finds the Pin on mapID in campaignID matching (source, externalID).
func (s *Store) ResolvePinByExternalID(ctx context.Context, campaignID, mapID uuid.UUID, source, externalID string) (MapPin, error) {
	if source == "" || externalID == "" {
		return MapPin{}, ErrNotFound
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+mapPinJoinColumns+`
		   FROM map_pin p JOIN kg_node n ON n.id = p.node_id
		  WHERE p.campaign_id = $1 AND p.map_id = $2
		    AND p.external_source = $3 AND p.external_id = $4
		  LIMIT 2`, campaignID, mapID, source, externalID)
	if err != nil {
		return MapPin{}, fmt.Errorf("storage: resolve pin by external id: %w", err)
	}
	defer rows.Close()

	var found []MapPin
	for rows.Next() {
		p, err := scanMapPin(rows)
		if err != nil {
			return MapPin{}, fmt.Errorf("storage: scan resolved external pin: %w", err)
		}
		found = append(found, p)
	}
	if err := rows.Err(); err != nil {
		return MapPin{}, fmt.Errorf("storage: resolve pin by external id: %w", err)
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return MapPin{}, ErrNotFound
	default:
		return MapPin{}, ErrConflict
	}
}

// ResolveNodeByExternalID finds the KGNode in campaignID matching (source, externalID),
// projecting its full Aspect list.
func (s *Store) ResolveNodeByExternalID(ctx context.Context, campaignID uuid.UUID, source, externalID string) (KGNode, error) {
	if source == "" || externalID == "" {
		return KGNode{}, ErrNotFound
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+kgNodeColumnsAspects(false)+`
		   FROM kg_node
		  WHERE campaign_id = $1 AND external_source = $2 AND external_id = $3
		  LIMIT 2`, campaignID, source, externalID)
	if err != nil {
		return KGNode{}, fmt.Errorf("storage: resolve node by external id: %w", err)
	}
	defer rows.Close()

	var found []KGNode
	for rows.Next() {
		n, err := scanKGNodeAspects(rows)
		if err != nil {
			return KGNode{}, fmt.Errorf("storage: scan resolved external node: %w", err)
		}
		found = append(found, n)
	}
	if err := rows.Err(); err != nil {
		return KGNode{}, fmt.Errorf("storage: resolve node by external id: %w", err)
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return KGNode{}, ErrNotFound
	default:
		return KGNode{}, ErrConflict
	}
}

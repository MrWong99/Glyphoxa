package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PromptKGView is the prompt-facing Knowledge Graph read surface (#450,
// ADR-0008): the type prompt-assembly code (Hot Context fact recall, the
// kg_query Tool adapter) holds for KG reads. Every method filters gm_private
// rows inside its SQL, and the type exposes NO unfiltered read — "reaches a
// prompt" and "may see gm_private" are separated by the type system instead of
// by remembering the right *Store method name at each call site. GM and web
// review surfaces keep the full-KG reads on *Store (SearchNodes, SimilarNodes,
// ListNodes), which never flow into prompt assembly.
//
// The zero-lag filtering semantics are those of the underlying *Store reads;
// the gm_private exclusion is pinned by the seam integration test
// (TestPromptKG_NeverReturnsGMPrivate).
type PromptKGView struct{ s *Store }

// PromptKG returns the prompt-facing read view of this Store — the ONLY KG
// handle prompt-assembly wiring should be given (#450).
func (s *Store) PromptKG() PromptKGView { return PromptKGView{s: s} }

// SearchPublicNodes is the prompt-facing KG search: gm_private Nodes are
// excluded in the query, before the LIMIT (see [Store.SearchPublicNodes]).
func (v PromptKGView) SearchPublicNodes(ctx context.Context, campaignID uuid.UUID, query string, limit int) ([]KGNode, error) {
	return v.s.SearchPublicNodes(ctx, campaignID, query, limit)
}

// AgentNodeFacts is the Agent's own edge-aware Node neighbourhood, gm-public
// only (see [Store.AgentNodeFacts]).
func (v PromptKGView) AgentNodeFacts(ctx context.Context, agentID uuid.UUID) ([]KGNode, error) {
	return v.s.AgentNodeFacts(ctx, agentID)
}

// CharacterNode is the Stand-in's own-entry read (ADR-0066): the Node linked to
// characterID, only when it is NOT gm_private, with its PUBLIC Aspects only —
// and with its body INCLUDED. That body is the Player Profile, and this is the
// one prompt-facing read that returns it: a Stand-in speaks for the player who
// wrote it. ok=false (no error) when the Character has no entry in the Campaign
// or the GM made it private.
func (v PromptKGView) CharacterNode(ctx context.Context, campaignID, characterID uuid.UUID) (KGNode, bool, error) {
	row := v.s.db.QueryRow(ctx,
		`SELECT `+kgNodeColumnsAspects(true)+`
		   FROM kg_node
		  WHERE character_id = $2 AND campaign_id = $1 AND NOT gm_private`, campaignID, characterID)
	n, err := scanKGNodeAspects(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return KGNode{}, false, nil
	}
	if err != nil {
		return KGNode{}, false, fmt.Errorf("storage: character node of %s: %w", characterID, err)
	}
	return n, true, nil
}

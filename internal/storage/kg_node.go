package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
)

// Knowledge Graph Node persistence (#126, ADR-0008 v1.0): the structured wiki /
// GM notes for a Campaign. This slice ships the full 7-value node_type enum and
// the create/list reads; typed Edges (#132) and fulltext search (#131) layer on
// the same table without a migration.

// KGNodeType is a Knowledge Graph Node's type (CONTEXT.md "Node", ADR-0008). It
// mirrors the kg_node_type Postgres enum; the value is immutable after create.
// The values are compiler-linked to the single node-type vocabulary in
// pkg/kgvocab (#449), which the remember_knowledge Tool's schema/validation and
// the GM-facing label map also derive from.
type KGNodeType string

const (
	KGNodeCharacter  KGNodeType = kgvocab.NodeTypeCharacter
	KGNodeNPC        KGNodeType = kgvocab.NodeTypeNPC
	KGNodeLocation   KGNodeType = kgvocab.NodeTypeLocation
	KGNodeFaction    KGNodeType = kgvocab.NodeTypeFaction
	KGNodeItem       KGNodeType = kgvocab.NodeTypeItem
	KGNodePlotThread KGNodeType = kgvocab.NodeTypePlotThread
	KGNodeNote       KGNodeType = kgvocab.NodeTypeNote
)

// KGNode is one persisted Knowledge Graph Node in a Campaign. GMPrivate hides the
// Node from any NPC's Hot Context (#126); Body is the Node's prose (empty by
// default).
type KGNode struct {
	ID         uuid.UUID
	CampaignID uuid.UUID
	Type       KGNodeType
	Name       string
	Body       string
	GMPrivate  bool
	// AgentID is the optional NPC-Node ↔ Character NPC Agent link (#132, ADR-0008
	// amendment): the "voiced by" cast Agent. Only an NPC Node may carry it (DB
	// CHECK); NULL when the Node is wiki-only or not an NPC.
	AgentID uuid.NullUUID
	// CharacterID is the linked Player Character (ADR-0066); only a 'character'
	// Node may carry it (DB CHECK). When set, Body is that Character's Player
	// Profile: written only through the own-character path or the GM proxy, never
	// by UpdateNode, and BLANKED by every prompt-facing read except the Stand-in's
	// own ([PromptKGView.CharacterNode]).
	CharacterID uuid.NullUUID
	CreatedAt   time.Time
	UpdatedAt   time.Time
	// PortraitBlobKey names the Node's portrait bytes in the blob seam (#590);
	// empty means no portrait. Written only by SetNodePortrait — the editor
	// mutations never touch it, so a save cannot drop a portrait.
	PortraitBlobKey string
	// ExternalSource and ExternalID link an imported or bridged Node back to its
	// external VTT record (e.g. external_source="foundry", external_id="<_id>"; #729).
	ExternalSource string
	ExternalID     string
	// Aspects is the Node's ordered per-fact visibility layer (#542, ADR-0008 third
	// amendment), populated only by the reads that project it. A PROMPT-FACING read
	// returns public Aspects ONLY — the exclusion lives in the read's SQL, so this
	// field can never carry a GM secret into prompt assembly. nil means "this Node
	// has none" for a projecting read, and "not loaded" for one that does not
	// project them (the RETURNING projections of Create/Update).
	Aspects []KGNodeAspect
	// Relation is how the READING Agent relates to this Node, populated only by
	// [Store.AgentNodeFacts] (#546): the disposition and note on the Agent's own
	// OUTGOING edge to it. Outgoing only, because an Edge is a one-way assertion —
	// how someone else feels about this Node is not this NPC's feeling.
	RelationNote        string
	RelationDisposition int
}

// NewKGNode is the input to CreateNode. node_type is set once at insert and never
// updated (ADR-0008: type is immutable).
type NewKGNode struct {
	CampaignID     uuid.UUID
	Type           KGNodeType
	Name           string
	Body           string
	GMPrivate      bool
	ExternalSource string
	ExternalID     string
}

const kgNodeColumns = `
	id, campaign_id, node_type, name, body, gm_private, agent_id, created_at, updated_at, portrait_blob_key, character_id,
	COALESCE(external_source, ''), COALESCE(external_id, '')`

func scanKGNode(row pgx.Row) (KGNode, error) {
	var n KGNode
	err := row.Scan(
		&n.ID, &n.CampaignID, &n.Type, &n.Name, &n.Body, &n.GMPrivate, &n.AgentID,
		&n.CreatedAt, &n.UpdatedAt, &n.PortraitBlobKey, &n.CharacterID,
		&n.ExternalSource, &n.ExternalID,
	)
	return n, err
}

// kgNodeColumnsAspects is kgNodeColumns plus the Aspect aggregate (#542):
// publicOnly filters gm_private Aspects inside the SQL, so a prompt-facing read
// and a GM read differ by this one flag rather than by post-fetch discipline. The
// unaliased form is for `FROM kg_node`; [kgNodeColumnsNAspects] is the `n`-aliased
// form the neighbourhood join needs.
func kgNodeColumnsAspects(publicOnly bool) string {
	return kgNodeColumns + ", " + kgNodeAspectsExpr("kg_node.id", publicOnly)
}

// kgNodeColumnsNAspects is [kgNodeColumnsAspects] for the `n`-aliased neighbourhood
// join.
func kgNodeColumnsNAspects(publicOnly bool) string {
	return kgNodeColumnsN + ", " + kgNodeAspectsExpr("n.id", publicOnly)
}

// scanKGNodeAspects scans a row from one of the aspect-projecting column lists.
func scanKGNodeAspects(row pgx.Row) (KGNode, error) {
	var n KGNode
	var aspects []byte
	err := row.Scan(
		&n.ID, &n.CampaignID, &n.Type, &n.Name, &n.Body, &n.GMPrivate, &n.AgentID,
		&n.CreatedAt, &n.UpdatedAt, &n.PortraitBlobKey, &n.CharacterID,
		&n.ExternalSource, &n.ExternalID, &aspects,
	)
	if err != nil {
		return n, err
	}
	if err := decodeAspects(aspects, &n.Aspects); err != nil {
		return n, err
	}
	return n, nil
}

// CreateNode inserts a Knowledge Graph Node and returns the persisted row. The
// node_type is cast server-side to the kg_node_type enum, so an out-of-enum type
// is rejected by Postgres rather than silently stored.
func (s *Store) CreateNode(ctx context.Context, n NewKGNode) (KGNode, error) {
	row := s.db.QueryRow(ctx,
		`INSERT INTO kg_node (campaign_id, node_type, name, body, gm_private, external_source, external_id)
		 VALUES ($1, $2::kg_node_type, $3, $4, $5, NULLIF($6, ''), NULLIF($7, ''))
		 RETURNING `+kgNodeColumns,
		n.CampaignID, n.Type, n.Name, n.Body, n.GMPrivate, n.ExternalSource, n.ExternalID)
	created, err := scanKGNode(row)
	if err != nil {
		return KGNode{}, fmt.Errorf("storage: create kg node: %w", err)
	}
	return created, nil
}

// KGNodeUpdate is the input to UpdateNode — the Knowledge panel's editor fields
// (#129). It carries no Type (node_type is immutable, ADR-0008). CampaignID is the
// owning Campaign the write is scoped to (#342): the UPDATE matches (id,
// campaign_id), so a Node in another Campaign is invisible and yields ErrNotFound —
// a Node never moves between campaigns, and cross-campaign mutation is refused.
type KGNodeUpdate struct {
	ID         uuid.UUID
	CampaignID uuid.UUID
	Name       string
	Body       string
	GMPrivate  bool
	// ProtectLinked additionally freezes the NAME, VISIBILITY, and (unless the
	// caller is the bound player) ASPECTS of a Node linked to a Player Character
	// (ADR-0066). The handler sets it for a Campaign Guest: a guest with wiki.edit
	// must not be able to rename, hide, or change Aspects on another player's
	// entry. It changes nothing for an unlinked Node.
	ProtectLinked bool
	// CallerDiscordUserID identifies the calling user when ProtectLinked is set
	// (ADR-0066 amendment, #746). When it is non-empty and matches the linked
	// Character's discord_user_id, UpdateNodeWithAspects still permits that bound
	// player to add, edit, or delete Aspects on their own entry; Name, Body, and
	// GMPrivate remain frozen.
	CallerDiscordUserID string
}

// UpdateNode saves a Knowledge Graph Node's editor fields (name/body/gm_private)
// and returns the updated row, stamping updated_at = now(). node_type is never
// touched (immutable, ADR-0008). The write is scoped to (id, campaign_id) (#342),
// so a Node in another Campaign matches no row and yields ErrNotFound — a
// cross-campaign mutation is refused server-side. A missing id yields ErrNotFound.
//
// For a Node linked to a Player Character the Body is ignored — see the
// statement below — and with ProtectLinked so are Name and GMPrivate. The
// returned row is what is actually stored.
func (s *Store) UpdateNode(ctx context.Context, u KGNodeUpdate) (KGNode, error) {
	// A wiki edit that changes the embedded TEXT (name or body) invalidates any
	// existing embedding: reset it to NULL + clear the model stamp so the row
	// re-enters the embedworker backfill queue (#300, ADR-0011) and future
	// similarity hints reflect the new text. A gm_private-only toggle leaves the
	// embedding intact (the vector is unchanged), avoiding a needless re-embed. The
	// CASE keys off IS DISTINCT FROM so the decision is made in the same statement
	// with no extra read.
	//
	// The Player Profile rail (ADR-0066) lives in this statement too, so it holds
	// for every caller: the body of a Node linked to a Character is NEVER written
	// here — an editor opened before the player saved would otherwise put its
	// stale copy back. $6 (ProtectLinked) also keeps a linked Node's name and
	// gm_private. Every SET expression reads the OLD row, so the embedding
	// decision compares against exactly the name and body the statement will write.
	const newName = `CASE WHEN $6 AND character_id IS NOT NULL THEN name ELSE $2 END`
	const textChanged = `name IS DISTINCT FROM ` + newName + `
			                          OR (character_id IS NULL AND body IS DISTINCT FROM $3)`
	row := s.db.QueryRow(ctx,
		`UPDATE kg_node SET
		    embedding = CASE WHEN `+textChanged+`
		                     THEN NULL ELSE embedding END,
		    embedding_model = CASE WHEN `+textChanged+`
		                           THEN '' ELSE embedding_model END,
		    name = `+newName+`,
		    body = CASE WHEN character_id IS NULL THEN $3 ELSE body END,
		    gm_private = CASE WHEN $6 AND character_id IS NOT NULL THEN gm_private ELSE $4 END,
		    updated_at = now()
		  WHERE id = $1 AND campaign_id = $5
		 RETURNING `+kgNodeColumns,
		u.ID, u.Name, u.Body, u.GMPrivate, u.CampaignID, u.ProtectLinked)
	updated, err := scanKGNode(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return KGNode{}, ErrNotFound
	}
	if err != nil {
		return KGNode{}, fmt.Errorf("storage: update kg node %s: %w", u.ID, err)
	}
	return updated, nil
}

// DeleteNode removes a Knowledge Graph Node by id, scoped to its owning Campaign
// (#342): the DELETE matches (id, campaign_id), so a Node in another Campaign is
// not deleted and yields ErrNotFound — a cross-campaign delete is refused. A
// missing id likewise yields ErrNotFound so the RPC can distinguish "gone" from
// "never existed".
//
// It returns the deleted Node's portrait blob key (” when it had none) so the
// caller can release the bytes through the seam (#590, ADR-0048) — after the
// DELETE, nothing in the database names them, mirroring DeleteMap.
func (s *Store) DeleteNode(ctx context.Context, campaignID, id uuid.UUID) (portraitBlobKey string, err error) {
	row := s.db.QueryRow(ctx,
		`DELETE FROM kg_node WHERE id = $1 AND campaign_id = $2 RETURNING portrait_blob_key`,
		id, campaignID)
	if err := row.Scan(&portraitBlobKey); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("storage: delete kg node %s: %w", id, err)
	}
	return portraitBlobKey, nil
}

// NodeCharacterID returns the Player Character a Node is linked to (invalid when
// it is linked to none) — what a handler asks before letting a Campaign Guest
// delete an entry (ADR-0066). ErrNotFound when the Node is not in the Campaign.
func (s *Store) NodeCharacterID(ctx context.Context, campaignID, nodeID uuid.UUID) (uuid.NullUUID, error) {
	var id uuid.NullUUID
	err := s.db.QueryRow(ctx,
		`SELECT character_id FROM kg_node WHERE id = $1 AND campaign_id = $2`, nodeID, campaignID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.NullUUID{}, ErrNotFound
	}
	if err != nil {
		return uuid.NullUUID{}, fmt.Errorf("storage: character of kg node %s: %w", nodeID, err)
	}
	return id, nil
}

// MapSeedContext returns the PUBLIC material a generated map's prompt may be
// seeded from (#541): the anchor Location itself, and the names of what resides
// in it.
//
// Public-only, filtered in the QUERY, on the same seam-not-call-site principle
// PromptKG follows — and for a sharper reason than usual. A generated map is an
// artefact the GM shows the table. Seeding its prompt from gm_private prose, or
// from the name of a gm_private neighbour, launders a secret into a picture, and
// unlike a prompt a picture cannot be filtered afterwards or un-seen. Composing
// this from ListNodes + NodeEdges would have done exactly that: both are
// GM-facing reads that deliberately include private rows.
//
// A gm_private anchor yields ErrNotFound. That is not an oversight: a secret
// place has no public depiction to generate.
func (s *Store) MapSeedContext(ctx context.Context, campaignID, nodeID uuid.UUID) (KGNode, []string, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+kgNodeColumnsAspects(true)+`
		   FROM kg_node
		  WHERE id = $1 AND campaign_id = $2 AND NOT gm_private`, nodeID, campaignID)
	node, err := scanKGNodeAspects(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return KGNode{}, nil, ErrNotFound
	}
	if err != nil {
		return KGNode{}, nil, fmt.Errorf("storage: map seed context %s: %w", nodeID, err)
	}
	// An anchor that is a Character's entry seeds no Player Profile (ADR-0066).
	node.blankPlayerProfile()

	// What resides IN this place — the inbound direction. A map depicts what is
	// inside its bounds, not what the place itself belongs to.
	rows, err := s.db.Query(ctx,
		`SELECT n.name
		   FROM kg_edge e JOIN kg_node n ON n.id = e.from_node_id
		  WHERE e.to_node_id = $1 AND e.campaign_id = $2
		    AND e.edge_type = 'resides_in' AND NOT n.gm_private
		  ORDER BY n.name
		  LIMIT $3`, nodeID, campaignID, maxMapSeedResidents)
	if err != nil {
		return KGNode{}, nil, fmt.Errorf("storage: map seed residents %s: %w", nodeID, err)
	}
	defer rows.Close()
	var residents []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return KGNode{}, nil, fmt.Errorf("storage: scan map seed resident: %w", err)
		}
		residents = append(residents, n)
	}
	if err := rows.Err(); err != nil {
		return KGNode{}, nil, fmt.Errorf("storage: map seed residents %s: %w", nodeID, err)
	}
	return node, residents, nil
}

// maxMapSeedResidents caps the seed list in SQL as well as in the prompt builder.
// The bound belongs at BOTH ends: the query should not haul a thousand names
// across the wire for a prompt that will use twelve.
const maxMapSeedResidents = 40

// ListNodes returns every Knowledge Graph Node in a Campaign in a stable display
// order (node_type enum order, then case-insensitive name, then id) — the
// Knowledge panel's list. Each Node carries its Aspects, private ones INCLUDED:
// this is a GM-facing read and never flows into prompt assembly (#450, #542). An
// empty result is not an error.
func (s *Store) ListNodes(ctx context.Context, campaignID uuid.UUID) ([]KGNode, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+kgNodeColumnsAspects(false)+`
		   FROM kg_node
		  WHERE campaign_id = $1
		  ORDER BY node_type, lower(name), id`, campaignID)
	if err != nil {
		return nil, fmt.Errorf("storage: list kg nodes for campaign %s: %w", campaignID, err)
	}
	defer rows.Close()

	var out []KGNode
	for rows.Next() {
		n, err := scanKGNodeAspects(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan kg node: %w", err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list kg nodes for campaign %s: %w", campaignID, err)
	}
	return out, nil
}

// MaxKGNodePageLimit is the defensive upper bound on rows returned by
// [Store.ListNodesPage] (covers RPC max page_size 500 + 1 lookahead).
const MaxKGNodePageLimit = 501

// KGNodePage narrows [Store.ListNodesPage] and [Store.ListGraphNodesPage] with
// a keyset cursor in (node_type, lower(name), id) order. IncludePrivate=false
// filters out gm_private rows in SQL so guest pages never shrink or expose
// hidden-row counts.
type KGNodePage struct {
	IncludePrivate bool
	AfterType      KGNodeType
	AfterName      string
	AfterID        uuid.UUID
	Limit          int
}

// ListNodesPage returns one keyset page of Knowledge Graph Nodes in display
// order (node_type, lower(name), id).
func (s *Store) ListNodesPage(ctx context.Context, campaignID uuid.UUID, p KGNodePage) ([]KGNode, error) {
	limit := p.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > MaxKGNodePageLimit {
		limit = MaxKGNodePageLimit
	}
	var afterType *string
	var afterID *uuid.UUID
	if p.AfterType != "" {
		t := string(p.AfterType)
		afterType = &t
		id := p.AfterID
		afterID = &id
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+kgNodeColumnsAspects(false)+`
		   FROM kg_node
		  WHERE campaign_id = $1
		    AND ($2::boolean OR NOT gm_private)
		    AND ($3::kg_node_type IS NULL OR (node_type, lower(name), id) > ($3::kg_node_type, lower($4::text), $5::uuid))
		  ORDER BY node_type, lower(name), id
		  LIMIT $6`, campaignID, p.IncludePrivate, afterType, p.AfterName, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list kg nodes page for campaign %s: %w", campaignID, err)
	}
	defer rows.Close()

	var out []KGNode
	for rows.Next() {
		n, err := scanKGNodeAspects(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan kg node: %w", err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list kg nodes page for campaign %s: %w", campaignID, err)
	}
	return out, nil
}

// MaxAgentFactNodes is [kgFactsCap], exported so the GM-facing preview (#535) can
// tell the GM that the SQL read itself clipped their NPC's neighbourhood. Without
// it, a hub NPC with more than this many neighbours would show the extras as
// "not adjacent" — indistinguishable from a missing Edge, and unfixable because
// the GM would be looking for the wrong problem.
const MaxAgentFactNodes = kgFactsCap

// kgFactsCap bounds the prompt-injection read so a large wiki can never blow the
// Hot Context budget at the SQL layer (#126 AC4); the kgfacts renderer applies
// the finer per-block/per-fact caps on top.
const kgFactsCap = 100

// kgNodeColumnsN is kgNodeColumns aliased for the neighbourhood join, which reads
// Node columns from `kg_node n` joined to a ranked CTE — the bare list would be
// ambiguous.
const kgNodeColumnsN = `
	n.id, n.campaign_id, n.node_type, n.name, n.body, n.gm_private, n.agent_id, n.created_at, n.updated_at, n.portrait_blob_key, n.character_id,
	COALESCE(n.external_source, ''), COALESCE(n.external_id, '')`

// AgentNodeFacts returns the edge-aware Hot Context fact set for a Character NPC
// Agent (#133, ADR-0008 amendment): the Agent's own linked Node plus its
// edge-adjacent Nodes (a single hop in BOTH edge directions), gm-public only,
// newest-first within hop, capped — one round trip inside the kgfacts budget.
//
// Semantics: traversal STARTS from the linked Node regardless of its gm_private,
// but gm_private filters SURFACING — the own Node and any neighbour that is
// gm_private is walked (its edges still expand) yet never returned, so a GM-only
// fact never reaches the prompt. An Agent with no linked Node yields an empty set
// (no campaign-wide fallback: the NPC injects only its own neighbourhood). The
// UNION dedupes multi-edge neighbours; min(hop) keeps the own Node at hop 0 even
// if an Edge also makes it a neighbour of itself's neighbour.
//
// Aspects (#542) ride the same seam: each returned Node carries its PUBLIC Aspects
// only, filtered inside the aggregate's SQL. A gm_private Aspect on an otherwise
// public Node is therefore unreachable from prompt assembly by construction —
// which is the whole point of splitting visibility per fact.
//
// A neighbour that is a Player Character's entry comes back with its body
// blanked (ADR-0066): an NPC may know the Character exists and its public facts,
// never the player's Profile.
func (s *Store) AgentNodeFacts(ctx context.Context, agentID uuid.UUID) ([]KGNode, error) {
	rows, err := s.db.Query(ctx,
		`WITH own AS (
		     SELECT id FROM kg_node WHERE agent_id = $1
		 ),
		 hood AS (
		     SELECT id, 0 AS hop, '' AS note, 0 AS disposition FROM own
		     -- OUTGOING: the Agent's own assertion about the neighbour, so its note
		     -- and disposition are this NPC's feeling and may reach its prompt.
		     UNION ALL SELECT e.to_node_id, 1, e.note, e.disposition
		       FROM kg_edge e JOIN own o ON e.from_node_id = o.id
		     -- INCOMING: still expands the neighbourhood, but carries no feeling —
		     -- how someone else feels about this Node is not this NPC's feeling.
		     UNION ALL SELECT e.from_node_id, 1, '', 0
		       FROM kg_edge e JOIN own o ON e.to_node_id = o.id
		 ),
		 ranked AS (
		     -- One row per Node. Where several edges reach the same neighbour, a row
		     -- that SAYS SOMETHING wins first, then the strongest feeling by absolute
		     -- value, then deterministic text and sign tiebreaks.
		     --
		     -- The "says something" term is load-bearing. Every incoming edge
		     -- contributes a ('', 0) row, and an ordinary reciprocal edge (Bart knows
		     -- Mira, Mira knows Bart) produces exactly that alongside Bart's real note.
		     -- Ordering on abs(disposition) alone ties them at 0, and a plain note ASC
		     -- then sorts '' FIRST — so a neutral note, the feature's own headline case
		     -- ("owes me money since the siege"), silently never reached the prompt.
		     --
		     -- Both array_agg calls MUST carry the identical ORDER BY: they are picked
		     -- element-wise, so any divergence would pair one edge's note with another
		     -- edge's disposition.
		     SELECT id, min(hop) AS hop,
		            (array_agg(note ORDER BY (note <> '' OR disposition <> 0) DESC,
		                                     abs(disposition) DESC, note, disposition DESC))[1] AS note,
		            (array_agg(disposition ORDER BY (note <> '' OR disposition <> 0) DESC,
		                                     abs(disposition) DESC, note, disposition DESC))[1] AS disposition
		       FROM hood GROUP BY id
		 )
		 SELECT `+kgNodeColumnsNAspects(true)+`, r.note, r.disposition
		   FROM kg_node n
		   JOIN ranked r ON r.id = n.id
		  WHERE NOT n.gm_private
		  ORDER BY r.hop, n.updated_at DESC, n.id
		  LIMIT $2`, agentID, kgFactsCap)
	if err != nil {
		return nil, fmt.Errorf("storage: agent node facts for agent %s: %w", agentID, err)
	}
	defer rows.Close()

	var out []KGNode
	for rows.Next() {
		n, err := scanKGNodeFact(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan agent node fact: %w", err)
		}
		n.blankPlayerProfile()
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: agent node facts for agent %s: %w", agentID, err)
	}
	return out, nil
}

// blankPlayerProfile drops the body of a Node linked to a Player Character: that
// body is the Player Profile (ADR-0066), which is not canon and reaches no prompt
// but the Stand-in's own. Every prompt-facing read calls it on every row it
// returns — the public search, the Agent neighbourhood, and the portrait and map
// seeds; the Node's name and public Aspects stay. (Blanking the payload is half
// of it: migration 00065 also keeps a linked body out of fts_public, so the
// Profile cannot drive a public search HIT either.)
func (n *KGNode) blankPlayerProfile() {
	if n.CharacterID.Valid {
		n.Body = ""
	}
}

// scanKGNodeFact scans the neighbourhood projection: a Node with its public
// Aspects, plus the reading Agent's own relation to it (#546).
func scanKGNodeFact(row pgx.Row) (KGNode, error) {
	var n KGNode
	var aspects []byte
	err := row.Scan(
		&n.ID, &n.CampaignID, &n.Type, &n.Name, &n.Body, &n.GMPrivate, &n.AgentID,
		&n.CreatedAt, &n.UpdatedAt, &n.PortraitBlobKey, &n.CharacterID,
		&n.ExternalSource, &n.ExternalID, &aspects, &n.RelationNote, &n.RelationDisposition,
	)
	if err != nil {
		return n, err
	}
	if err := decodeAspects(aspects, &n.Aspects); err != nil {
		return n, err
	}
	return n, nil
}

// SimilarNodes returns the k Knowledge Graph Nodes in campaignID nearest the
// query vector by cosine distance (<=>), nearest first — the ADR-0011 similarity
// hint the GM review surface shows beside a Knowledge Proposal (#300, ADR-0052).
// NULL-embedding rows are excluded. Runs inside a read-only transaction with
// `SET LOCAL hnsw.iterative_scan = strict_order` (pgvector >= 0.8.0, #691) so
// HNSW scans walk past foreign-campaign neighbours instead of returning empty
// results on crowded multi-tenant tables. Unlike the prompt-facing searches
// this INCLUDES gm_private Nodes: it is GM-facing review only, and it is
// deliberately NOT part of [PromptKGView] — prompt assembly cannot reach it
// (#450). k <= 0 is a caller bug and errors. The query vector reuses
// encodeVector + a server-side ::vector cast, so storage carries no pgvector-go
// dependency.
func (s *Store) SimilarNodes(ctx context.Context, campaignID uuid.UUID, query []float32, k int) ([]KGNode, error) {
	if k <= 0 {
		return nil, fmt.Errorf("storage: similar nodes: k must be > 0, got %d", k)
	}
	var out []KGNode
	err := s.inReadTx(ctx, func(tx *Store) error {
		if _, err := tx.db.Exec(ctx, `SET LOCAL hnsw.iterative_scan = strict_order`); err != nil {
			return fmt.Errorf("storage: enable hnsw iterative scan: %w", err)
		}
		rows, err := tx.db.Query(ctx,
			`WITH nearest AS MATERIALIZED (
			     SELECT id AS hit_id, embedding <=> $2::vector AS distance
			       FROM kg_node
			      WHERE campaign_id = $1 AND embedding IS NOT NULL
			      ORDER BY embedding <=> $2::vector
			      LIMIT $3
			 )
			 SELECT `+kgNodeColumnsAspects(false)+`
			   FROM nearest JOIN kg_node ON kg_node.id = nearest.hit_id
			  ORDER BY nearest.distance, nearest.hit_id`, campaignID, encodeVector(query), k)
		if err != nil {
			return fmt.Errorf("storage: similar kg nodes for campaign %s: %w", campaignID, err)
		}
		defer rows.Close()

		for rows.Next() {
			n, err := scanKGNodeAspects(rows)
			if err != nil {
				return fmt.Errorf("storage: scan similar kg node: %w", err)
			}
			out = append(out, n)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("storage: similar kg nodes for campaign %s: %w", campaignID, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListUnembeddedNodes returns up to limit Knowledge Graph Nodes still awaiting an
// embedding (embedding IS NULL), oldest first — the node half of the embedworker
// backfill queue (#300, ADR-0011), mirroring ListUnembeddedChunks. An empty
// result means the backlog is drained. The name + aspects + body is embedded by
// the worker, so the projection carries the Aspects — private ones included: the
// embedding feeds the GM-facing similarity hints (ADR-0052), which are never
// prompt-facing, and a secret that is invisible to the vector would make
// duplicate detection blind to exactly the facts GMs most want deduped.
func (s *Store) ListUnembeddedNodes(ctx context.Context, limit int) ([]KGNode, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+kgNodeColumnsAspects(false)+`
		   FROM kg_node
		  WHERE embedding IS NULL
		  ORDER BY created_at, id
		  LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list unembedded kg nodes: %w", err)
	}
	defer rows.Close()

	var out []KGNode
	for rows.Next() {
		n, err := scanKGNodeAspects(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan unembedded kg node: %w", err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list unembedded kg nodes: %w", err)
	}
	return out, nil
}

// SetNodeEmbedding fills one Node's embedding vector and stamps the model that
// produced it (#300, ADR-0011), mirroring SetChunkEmbedding. The vector is passed
// as pgvector's text form and cast server-side (::vector) so storage carries no
// pgvector-go dependency; the column is vector(768), so a wrong-length vector is
// rejected by Postgres. Once set, the row leaves the NULL-embedding backlog and
// becomes returnable by SimilarNodes.
//
// Unlike a Transcript Chunk, a Node is MUTABLE: a GM edit or a fact-approval can
// reset the embedding to NULL and bump updated_at WHILE the worker's (up to 60s)
// Embed call is in flight. Writing the now-stale vector back would install a v1
// vector on a v2 row and it would never re-embed (embedding IS NOT NULL). So the
// write is guarded on the updated_at the worker LISTED: a row edited since is not
// matched (0 rows) and stays NULL for the next pass to re-embed with fresh text.
func (s *Store) SetNodeEmbedding(ctx context.Context, id uuid.UUID, vec []float32, model string, updatedAt time.Time) error {
	if _, err := s.db.Exec(ctx,
		`UPDATE kg_node
		    SET embedding = $2::vector, embedding_model = $3
		  WHERE id = $1 AND updated_at = $4`, id, encodeVector(vec), model, updatedAt); err != nil {
		return fmt.Errorf("storage: set kg node embedding %s: %w", id, err)
	}
	return nil
}

// CountUnembeddedNodes returns the number of Knowledge Graph Nodes still awaiting
// an embedding (embedding IS NULL) — the node embedding-backlog gauge value (#300,
// ADR-0032), mirroring CountUnembeddedChunks. Process-wide (no campaign filter) to
// keep the metric's cardinality bounded.
func (s *Store) CountUnembeddedNodes(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRow(ctx,
		`SELECT count(*) FROM kg_node WHERE embedding IS NULL`).Scan(&n); err != nil {
		return 0, fmt.Errorf("storage: count unembedded kg nodes: %w", err)
	}
	return n, nil
}

package storage

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Transcript-chunk persistence (#104, ADR-0011): the chunk writer inserts one row
// per closed chunk (3–6 utterances) with embedding NULL; a background worker
// (#116) fills the embedding later and retrieval filters WHERE embedding IS NOT
// NULL. This CHUNK grain — the retrieval/embedding unit for NPC Hot Context — is
// distinct from the per-line transcript_line grain (ADR-0040): the two are
// independent records of the same speech and do not share rows.

// TranscriptChunk is one persisted Transcript Chunk. embedding is always NULL at
// insert (the async embedding pipeline, ADR-0011); EmbeddingModel is empty until
// the backfill worker (#116) embeds the row and stamps which model produced the
// vector — the provenance a model-switch re-embed pass keys off (ADR-0011).
type TranscriptChunk struct {
	ID                    uuid.UUID
	CampaignID            uuid.UUID
	VoiceSessionID        uuid.UUID   // column nullable; the writer always sets it
	Content               string      // the chunk's utterances joined "\n"
	SpeakerDiscordUserIDs []string    // distinct Speaker Lane snowflakes in the chunk (populated since #278/ADR-0050); empty only when all utterances were unattributed
	ParticipatedAgentIDs  []uuid.UUID // Agents that spoke in the chunk (NPC-knowledge filter)
	ExcludedAgentIDs      []uuid.UUID // Agents detached from this chunk so it cannot rebound into their World Hot Context (#902)
	RecallExcluded        bool        // True when the session's memory was forgotten for all NPCs and Stand-ins (#902)
	EmbeddingModel        string      // '' until the backfill worker embeds the row (#116)
	StartedAt             time.Time
	CreatedAt             time.Time
}

// InsertTranscriptChunk writes one closed chunk and returns its generated id. The
// embedding is left NULL — the async pipeline fills it later (ADR-0011) — and the
// arrays default to empty (never NULL). embedding_model is left at its empty
// column default; the backfill worker (#116) stamps it when it embeds the row.
func (s *Store) InsertTranscriptChunk(ctx context.Context, c TranscriptChunk) (uuid.UUID, error) {
	ctx = withQueryFamily(ctx, famInsertTranscriptChunk) // #605
	speakers := c.SpeakerDiscordUserIDs
	if speakers == nil {
		speakers = []string{}
	}
	agents := c.ParticipatedAgentIDs
	if agents == nil {
		agents = []uuid.UUID{}
	}
	excluded := c.ExcludedAgentIDs
	if excluded == nil {
		excluded = []uuid.UUID{}
	}
	var id uuid.UUID
	err := s.db.QueryRow(ctx,
		`INSERT INTO transcript_chunk
		   (campaign_id, voice_session_id, content,
		    speaker_discord_user_ids, participated_agent_ids,
		    excluded_agent_ids, recall_excluded, started_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		 RETURNING id`,
		c.CampaignID, c.VoiceSessionID, c.Content, speakers, agents, excluded, c.RecallExcluded, c.StartedAt).Scan(&id)
	if err != nil {
		return uuid.Nil, fmt.Errorf("storage: insert transcript chunk: %w", err)
	}
	return id, nil
}

// CountUnembeddedChunks returns the number of Transcript Chunks still awaiting an
// embedding (embedding IS NULL) — the embedding-backlog gauge value (#104). It is
// process-wide (no tenant/campaign filter): ADR-0032 keeps that cardinality off
// the metric, so the gauge is a single global number.
func (s *Store) CountUnembeddedChunks(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRow(ctx,
		`SELECT count(*) FROM transcript_chunk WHERE embedding IS NULL`).Scan(&n); err != nil {
		return 0, fmt.Errorf("storage: count unembedded transcript chunks: %w", err)
	}
	return n, nil
}

const transcriptChunkColumns = `
	id, campaign_id, voice_session_id, content,
	speaker_discord_user_ids, participated_agent_ids,
	excluded_agent_ids, recall_excluded,
	embedding_model, started_at, created_at`

func scanTranscriptChunk(row pgx.Row) (TranscriptChunk, error) {
	var (
		c    TranscriptChunk
		vsID uuid.NullUUID // column is nullable (ADR-0011 SEAM); may be NULL
	)
	err := row.Scan(
		&c.ID, &c.CampaignID, &vsID, &c.Content,
		&c.SpeakerDiscordUserIDs, &c.ParticipatedAgentIDs,
		&c.ExcludedAgentIDs, &c.RecallExcluded,
		&c.EmbeddingModel, &c.StartedAt, &c.CreatedAt,
	)
	c.VoiceSessionID = vsID.UUID // uuid.Nil when NULL
	return c, err
}

// ListUnembeddedChunks returns up to limit Transcript Chunks still awaiting an
// embedding (embedding IS NULL), oldest first — the backfill worker's work queue
// (#116, ADR-0011). Ordering by (created_at, id) makes each pass drain the oldest
// backlog first and be a stable, deterministic batch. An empty result is not an
// error: it means the backlog is drained and the worker sleeps.
func (s *Store) ListUnembeddedChunks(ctx context.Context, limit int) ([]TranscriptChunk, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+transcriptChunkColumns+`
		   FROM transcript_chunk
		  WHERE embedding IS NULL
		  ORDER BY created_at, id
		  LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list unembedded transcript chunks: %w", err)
	}
	defer rows.Close()

	var out []TranscriptChunk
	for rows.Next() {
		c, err := scanTranscriptChunk(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan transcript chunk: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list unembedded transcript chunks: %w", err)
	}
	return out, nil
}

// SetChunkEmbedding fills one chunk's embedding vector and stamps the model that
// produced it (#116, ADR-0011). The vector is passed as pgvector's text form and
// cast server-side (::vector) so storage carries no pgvector-go dependency; the
// column is vector(768), so a wrong-length vector is rejected by Postgres. Once
// set, the row leaves the NULL-embedding backlog and becomes returnable by the
// embedding-filtered retrieval query (embedding IS NOT NULL).
func (s *Store) SetChunkEmbedding(ctx context.Context, id uuid.UUID, vec []float32, model string) error {
	if _, err := s.db.Exec(ctx,
		`UPDATE transcript_chunk
		    SET embedding = $2::vector, embedding_model = $3
		  WHERE id = $1`, id, encodeVector(vec), model); err != nil {
		return fmt.Errorf("storage: set chunk embedding %s: %w", id, err)
	}
	return nil
}

// encodeVector renders a float32 vector as pgvector's text input form,
// "[0.1,0.2,...]", for a server-side ::vector cast. Each element uses the
// shortest round-trippable float32 decimal ('g', 32-bit) so the stored value is
// exactly what was embedded. Keeping this a plain string keeps the storage layer
// free of a pgvector-go binding.
//
// Rendering appends into one pre-sized buffer (#613): FormatFloat would allocate
// a throwaway string per element — 782 allocations for a vector(768) row — and
// the embedworker pays that on every row it drains off the backlog. AppendFloat
// emits the identical bytes, so values written before and after this change are
// byte-identical in the column.
func encodeVector(v []float32) string {
	// A shortest-round-trip float32 is at most 15 bytes ("-1.35849605e-05":
	// sign, 9 significant digits, point, 4-byte exponent), 16 with its
	// separator; the two brackets ride along in the +2. Sizing for the maximum
	// means no vector can force a regrow, so the allocation count is two for
	// every input.
	buf := make([]byte, 0, len(v)*16+2)
	buf = append(buf, '[')
	for i, f := range v {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = strconv.AppendFloat(buf, float64(f), 'g', -1, 32)
	}
	buf = append(buf, ']')
	return string(buf)
}

// ChunkMatch is one Transcript Chunk returned by ANN retrieval together with its
// cosine distance to the query vector (#119, ADR-0011). Distance comes from
// pgvector's <=> operator: smaller = nearer, ascending order = nearest first.
type ChunkMatch struct {
	Chunk    TranscriptChunk
	Distance float64
}

func scanChunkMatch(row pgx.Row) (ChunkMatch, error) {
	var (
		m    ChunkMatch
		vsID uuid.NullUUID // column nullable (ADR-0011 SEAM); may be NULL
	)
	err := row.Scan(
		&m.Chunk.ID, &m.Chunk.CampaignID, &vsID, &m.Chunk.Content,
		&m.Chunk.SpeakerDiscordUserIDs, &m.Chunk.ParticipatedAgentIDs,
		&m.Chunk.ExcludedAgentIDs, &m.Chunk.RecallExcluded,
		&m.Chunk.EmbeddingModel, &m.Chunk.StartedAt, &m.Chunk.CreatedAt,
		&m.Distance,
	)
	m.Chunk.VoiceSessionID = vsID.UUID // uuid.Nil when NULL
	return m, err
}

// SearchChunksByAgent is NPC-knowledge retrieval (ADR-0011): the k Transcript
// Chunks in campaignID nearest the query vector by cosine distance whose
// participated set CONTAINS agentID — "what this NPC could personally know" —
// excluding recall_excluded chunks and chunks that list agentID in
// excluded_agent_ids (#902). A multi-agent chunk is returned for every one of
// its participants (containment, not equality). NULL-embedding rows are excluded.
func (s *Store) SearchChunksByAgent(ctx context.Context, campaignID, agentID uuid.UUID, query []float32, k int) ([]ChunkMatch, error) {
	return s.searchChunks(ctx, campaignID, chunkScope{agentID: &agentID}, query, k)
}

// StandInChunkMark is how a Stand-in's line is marked inside a Transcript
// Chunk's content: "Name (stand-in): …" where an ordinary line is "Name: …"
// (ADR-0066). This is the ONE definition — the chunker writes it and
// [Store.SearchChunksBySpeaker] excludes on it.
const StandInChunkMark = " (stand-in): "

// SearchChunksBySpeaker is the Stand-in's memory (ADR-0066): the k Transcript
// Chunks in campaignID nearest the query vector in which the PLAYER —
// discordUserID — was a speaker, i.e. what that person was actually part of,
// excluding recall_excluded chunks (#902). A chunk carrying [StandInChunkMark]
// is excluded whoever spoke in it, so a Stand-in never learns from what a
// Stand-in said. The mark is a text predicate and fails closed: a chunk that
// merely contains the literal is excluded too. NULL-embedding rows are excluded.
func (s *Store) SearchChunksBySpeaker(ctx context.Context, campaignID uuid.UUID, discordUserID string, query []float32, k int) ([]ChunkMatch, error) {
	return s.searchChunks(ctx, campaignID, chunkScope{speakerID: discordUserID}, query, k)
}

// chunkScope narrows a chunk search within its Campaign. The zero value is the
// unfiltered Campaign-wide mode used by human Transcript Search
// ([Store.SearchChunksByCampaign]); at most one field is set.
type chunkScope struct {
	// agentID keeps chunks whose participated set contains the Agent (and not
	// recall_excluded or excluded for the Agent).
	agentID *uuid.UUID
	// excludeAgentID keeps campaign-wide recall chunks excluding recall_excluded
	// and chunks detached for this Agent (#902).
	excludeAgentID *uuid.UUID
	// speakerID keeps chunks the Discord User spoke in, with no Stand-in mark
	// and not recall_excluded.
	speakerID string
	// excludeRecall filters out recall_excluded chunks for campaign-wide
	// speculative NPC world prefetch (#902).
	excludeRecall bool
}

// SearchChunksByCampaign is unfiltered Campaign-wide ANN retrieval (ADR-0011):
// the k Transcript Chunks in campaignID nearest the query vector by cosine
// distance, participants and NPC memory exclusions ignored — used by human
// Transcript Search (internal/search) so forgotten/detached memory never hides
// transcripts from the GM or players (#902). NULL-embedding rows are excluded.
func (s *Store) SearchChunksByCampaign(ctx context.Context, campaignID uuid.UUID, query []float32, k int) ([]ChunkMatch, error) {
	return s.searchChunks(ctx, campaignID, chunkScope{}, query, k)
}

// SearchRecallWorldChunks is NPC world-context retrieval for speculative
// prefetch (#902): the k Transcript Chunks in campaignID nearest the query
// vector by cosine distance, excluding recall_excluded chunks (forgotten
// sessions). NULL-embedding rows are excluded.
func (s *Store) SearchRecallWorldChunks(ctx context.Context, campaignID uuid.UUID, query []float32, k int) ([]ChunkMatch, error) {
	return s.searchChunks(ctx, campaignID, chunkScope{excludeRecall: true}, query, k)
}

// SearchRecallWorldChunksForAgent is NPC world-context retrieval scoped for one
// target Agent (#902): the k Transcript Chunks in campaignID nearest the query
// vector by cosine distance, excluding recall_excluded chunks and chunks that
// list agentID in excluded_agent_ids (preventing detached memories from
// rebounding into that NPC's World Hot Context). NULL-embedding rows are
// excluded.
func (s *Store) SearchRecallWorldChunksForAgent(ctx context.Context, campaignID, agentID uuid.UUID, query []float32, k int) ([]ChunkMatch, error) {
	return s.searchChunks(ctx, campaignID, chunkScope{excludeAgentID: &agentID}, query, k)
}

// searchChunks runs the shared nearest-neighbour query for every retrieval mode:
// cosine distance (<=>) against the query vector, ascending (nearest first). It
// is always scoped to one Campaign and to non-null embeddings; scope adds the
// participated-set containment filter (NPC-knowledge mode), the speaker filter
// (Stand-in mode), or NPC recall exclusion filters, which need no index of
// their own — they only narrow the Campaign's rows the exact scan already
// reads. k <= 0 is a caller bug and errors rather than silently defaulting. The
// query vector reuses encodeVector + a server-side ::vector cast, so storage
// carries no pgvector-go dependency.
//
// The search runs inside a read-only transaction with
// `SET LOCAL hnsw.iterative_scan = strict_order` (pgvector >= 0.8.0, #691;
// migration 00076 restored the partial HNSW indexes). Small campaigns are
// served by the campaign_id btree index on cost, while large campaigns use the
// HNSW index in sub-millisecond time; whenever Postgres picks the HNSW plan,
// iterative_scan walks past foreign-campaign neighbours until k matching rows
// are found in strict cosine-distance order instead of stopping at
// hnsw.ef_search (40) global candidates. Only (id, distance) is materialized in
// `nearest`; the k winners are joined back for their columns and tie-broken by
// id.
func (s *Store) searchChunks(ctx context.Context, campaignID uuid.UUID, scope chunkScope, query []float32, k int) ([]ChunkMatch, error) {
	if k <= 0 {
		return nil, fmt.Errorf("storage: search chunks: k must be > 0, got %d", k)
	}
	// $1 campaign, $2 query vector (also the <=> operand), [$3.. scope], $N limit.
	args := []any{campaignID, encodeVector(query)}
	scopeFilter := ""
	switch {
	case scope.agentID != nil:
		args = append(args, *scope.agentID)
		scopeFilter = " AND participated_agent_ids @> ARRAY[$3]::uuid[] AND NOT recall_excluded AND NOT (excluded_agent_ids @> ARRAY[$3]::uuid[])"
	case scope.excludeAgentID != nil:
		args = append(args, *scope.excludeAgentID)
		scopeFilter = " AND NOT recall_excluded AND NOT (excluded_agent_ids @> ARRAY[$3]::uuid[])"
	case scope.speakerID != "":
		args = append(args, scope.speakerID, StandInChunkMark)
		scopeFilter = " AND speaker_discord_user_ids @> ARRAY[$3]::text[] AND strpos(content, $4) = 0 AND NOT recall_excluded"
	case scope.excludeRecall:
		scopeFilter = " AND NOT recall_excluded"
	}
	args = append(args, k)
	sql := `WITH nearest AS MATERIALIZED (
		     SELECT id AS hit_id, embedding <=> $2::vector AS distance
		       FROM transcript_chunk
		      WHERE campaign_id = $1 AND embedding IS NOT NULL` + scopeFilter + `
		      ORDER BY embedding <=> $2::vector
		      LIMIT $` + strconv.Itoa(len(args)) + `
		 )
		 SELECT ` + transcriptChunkColumns + `, nearest.distance
		   FROM nearest JOIN transcript_chunk ON transcript_chunk.id = nearest.hit_id
		  ORDER BY nearest.distance, nearest.hit_id`

	var out []ChunkMatch
	err := s.inReadTx(ctx, func(tx *Store) error {
		if _, err := tx.db.Exec(ctx, `SET LOCAL hnsw.iterative_scan = strict_order`); err != nil {
			return fmt.Errorf("storage: enable hnsw iterative scan: %w", err)
		}
		// Family annotation for the query-latency histogram (#605): applied ONLY
		// to the vector SELECT (not BEGIN/SET LOCAL/COMMIT) so each call records
		// one search_chunks sample and pgx's statement cache stays untouched.
		rows, err := tx.db.Query(withQueryFamily(ctx, famSearchChunks), sql, args...)
		if err != nil {
			return fmt.Errorf("storage: search transcript chunks: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			m, err := scanChunkMatch(rows)
			if err != nil {
				return fmt.Errorf("storage: scan chunk match: %w", err)
			}
			out = append(out, m)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("storage: search transcript chunks: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ExportChunk is one Transcript Chunk plus its embedding rendered as pgvector's
// text form ("[...]") for the Campaign Bundle exporter (#288, ADR-0053). Embedding
// is "" when the row's vector is NULL or when the caller excluded vectors — the
// default export strips embeddings (ADR-0053 d3), so the destination re-embeds.
type ExportChunk struct {
	TranscriptChunk
	Embedding string
}

// ListTranscriptChunks returns every Transcript Chunk in a Campaign ordered
// (created_at, id) — the deterministic read the Campaign Bundle exporter serialises
// (#288, ADR-0053). It is Campaign-scoped (#342): only matching campaign_id rows
// are returned, so no Chunk leaks across Campaigns. embedding_model is always
// selected; the vector is included as its ::text form only when includeVectors is
// true, else "" (COALESCE handles NULL either way). The exporter passes false
// (ADR-0053 d3 strips vectors); the flag exists for the backup/migration path.
// Vectors stay text-form so storage keeps no pgvector-go dependency.
func (s *Store) ListTranscriptChunks(ctx context.Context, campaignID uuid.UUID, includeVectors bool) ([]ExportChunk, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+transcriptChunkColumns+`,
		        CASE WHEN $2 THEN COALESCE(embedding::text, '') ELSE '' END AS embedding_text
		   FROM transcript_chunk
		  WHERE campaign_id = $1
		  ORDER BY created_at, id`, campaignID, includeVectors)
	if err != nil {
		return nil, fmt.Errorf("storage: list transcript chunks for campaign %s: %w", campaignID, err)
	}
	defer rows.Close()

	var out []ExportChunk
	for rows.Next() {
		var (
			e    ExportChunk
			vsID uuid.NullUUID // column nullable (ADR-0011 SEAM); may be NULL
		)
		if err := rows.Scan(
			&e.ID, &e.CampaignID, &vsID, &e.Content,
			&e.SpeakerDiscordUserIDs, &e.ParticipatedAgentIDs,
			&e.ExcludedAgentIDs, &e.RecallExcluded,
			&e.EmbeddingModel, &e.StartedAt, &e.CreatedAt,
			&e.Embedding,
		); err != nil {
			return nil, fmt.Errorf("storage: scan export chunk: %w", err)
		}
		e.VoiceSessionID = vsID.UUID // uuid.Nil when NULL
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list transcript chunks for campaign %s: %w", campaignID, err)
	}
	return out, nil
}

// AgentMemoryChunk is one Transcript Chunk currently linked to a Character NPC
// (in participated_agent_ids and not recall_excluded), joined with its owning
// Voice Session's metadata so RPC handlers can group chunks by Voice Session
// without N+1 queries (#902).
type AgentMemoryChunk struct {
	ID               uuid.UUID
	VoiceSessionID   uuid.UUID
	Content          string
	StartedAt        time.Time
	SessionStartedAt time.Time
	SessionEndedAt   *time.Time
	SessionStatus    VoiceSessionStatus
}

// ListAgentMemoryChunks returns every Transcript Chunk in campaignID linked to
// agentID (participated_agent_ids contains agentID, not recall_excluded, and
// not excluded for agentID), ordered newest first (started_at DESC, id DESC)
// and joined with its Voice Session metadata (#902).
func (s *Store) ListAgentMemoryChunks(ctx context.Context, campaignID, agentID uuid.UUID) ([]AgentMemoryChunk, error) {
	rows, err := s.db.Query(ctx,
		`SELECT tc.id, tc.voice_session_id, tc.content, tc.started_at,
		        vs.started_at, vs.ended_at, vs.status
		   FROM transcript_chunk tc
		   LEFT JOIN voice_sessions vs
		     ON vs.id = tc.voice_session_id AND vs.campaign_id = tc.campaign_id
		  WHERE tc.campaign_id = $1
		    AND tc.participated_agent_ids @> ARRAY[$2]::uuid[]
		    AND NOT tc.recall_excluded
		    AND NOT (tc.excluded_agent_ids @> ARRAY[$2]::uuid[])
		  ORDER BY tc.started_at DESC, tc.id DESC`,
		campaignID, agentID)
	if err != nil {
		return nil, fmt.Errorf("storage: list agent memory chunks for campaign %s agent %s: %w", campaignID, agentID, err)
	}
	defer rows.Close()

	out := make([]AgentMemoryChunk, 0)
	for rows.Next() {
		var (
			c             AgentMemoryChunk
			vsID          uuid.NullUUID
			sessStartedAt *time.Time
			sessStatus    *string
		)
		if err := rows.Scan(
			&c.ID, &vsID, &c.Content, &c.StartedAt,
			&sessStartedAt, &c.SessionEndedAt, &sessStatus,
		); err != nil {
			return nil, fmt.Errorf("storage: scan agent memory chunk: %w", err)
		}
		c.VoiceSessionID = vsID.UUID
		if sessStartedAt != nil {
			c.SessionStartedAt = *sessStartedAt
		}
		if sessStatus != nil {
			c.SessionStatus = VoiceSessionStatus(*sessStatus)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list agent memory chunks for campaign %s agent %s: %w", campaignID, agentID, err)
	}
	return out, nil
}

// DetachAgentFromChunks detaches agentID from the specified Transcript Chunks
// in campaignID (#902): removes agentID from participated_agent_ids and appends
// it (deduped) to excluded_agent_ids so the detached chunks cannot rebound into
// that NPC's World Hot Context. Transcripts stay intact. Returns affected rows.
func (s *Store) DetachAgentFromChunks(ctx context.Context, campaignID, agentID uuid.UUID, chunkIDs []uuid.UUID) (int64, error) {
	if len(chunkIDs) == 0 {
		return 0, nil
	}
	tag, err := s.db.Exec(ctx,
		`UPDATE transcript_chunk
		    SET participated_agent_ids = array_remove(participated_agent_ids, $2),
		        excluded_agent_ids = CASE
		            WHEN excluded_agent_ids @> ARRAY[$2]::uuid[] THEN excluded_agent_ids
		            ELSE array_append(excluded_agent_ids, $2)
		        END
		  WHERE campaign_id = $1
		    AND id = ANY($3::uuid[])
		    AND participated_agent_ids @> ARRAY[$2]::uuid[]`,
		campaignID, agentID, chunkIDs)
	if err != nil {
		return 0, fmt.Errorf("storage: detach agent %s from chunks in campaign %s: %w", agentID, campaignID, err)
	}
	return tag.RowsAffected(), nil
}

// DetachAgentFromSession detaches agentID from all linked Transcript Chunks of
// one Voice Session in campaignID (#902), removing agentID from
// participated_agent_ids and appending it (deduped) to excluded_agent_ids.
// Transcripts stay intact. Returns affected rows.
func (s *Store) DetachAgentFromSession(ctx context.Context, campaignID, agentID, voiceSessionID uuid.UUID) (int64, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE transcript_chunk
		    SET participated_agent_ids = array_remove(participated_agent_ids, $2),
		        excluded_agent_ids = CASE
		            WHEN excluded_agent_ids @> ARRAY[$2]::uuid[] THEN excluded_agent_ids
		            ELSE array_append(excluded_agent_ids, $2)
		        END
		  WHERE campaign_id = $1
		    AND voice_session_id = $3
		    AND participated_agent_ids @> ARRAY[$2]::uuid[]`,
		campaignID, agentID, voiceSessionID)
	if err != nil {
		return 0, fmt.Errorf("storage: detach agent %s from session %s in campaign %s: %w", agentID, voiceSessionID, campaignID, err)
	}
	return tag.RowsAffected(), nil
}

// DetachAgentAllMemory detaches agentID from every linked Transcript Chunk in
// campaignID (#902), removing agentID from participated_agent_ids and appending
// it (deduped) to excluded_agent_ids. Transcripts stay intact. Returns affected
// rows.
func (s *Store) DetachAgentAllMemory(ctx context.Context, campaignID, agentID uuid.UUID) (int64, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE transcript_chunk
		    SET participated_agent_ids = array_remove(participated_agent_ids, $2),
		        excluded_agent_ids = CASE
		            WHEN excluded_agent_ids @> ARRAY[$2]::uuid[] THEN excluded_agent_ids
		            ELSE array_append(excluded_agent_ids, $2)
		        END
		  WHERE campaign_id = $1
		    AND participated_agent_ids @> ARRAY[$2]::uuid[]`,
		campaignID, agentID)
	if err != nil {
		return 0, fmt.Errorf("storage: detach agent %s all memory in campaign %s: %w", agentID, campaignID, err)
	}
	return tag.RowsAffected(), nil
}

// ForgetSessionMemory excludes every Transcript Chunk of voiceSessionID in
// campaignID from NPC and Stand-in Hot Context recall (#902), clearing
// participated_agent_ids and setting recall_excluded = true. Transcript lines,
// chunk content, recaps, and human Transcript Search remain untouched. Returns
// affected rows.
func (s *Store) ForgetSessionMemory(ctx context.Context, campaignID, voiceSessionID uuid.UUID) (int64, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE transcript_chunk
		    SET participated_agent_ids = '{}',
		        recall_excluded = true
		  WHERE campaign_id = $1
		    AND voice_session_id = $2
		    AND (NOT recall_excluded OR cardinality(participated_agent_ids) > 0)`,
		campaignID, voiceSessionID)
	if err != nil {
		return 0, fmt.Errorf("storage: forget session %s memory in campaign %s: %w", voiceSessionID, campaignID, err)
	}
	return tag.RowsAffected(), nil
}

// SessionMemoryStatus summarizes one Voice Session's NPC-recall chunk state (#902).
type SessionMemoryStatus struct {
	// TotalChunks is the total number of Transcript Chunks in the session.
	TotalChunks int
	// RecallableChunks is the number of chunks not marked recall_excluded.
	RecallableChunks int
	// Forgotten is true when TotalChunks > 0 and RecallableChunks == 0.
	Forgotten bool
}

// SessionMemoryCounts returns per-session chunk memory statistics for the given
// Voice Sessions in campaignID in ONE aggregate query (zero N+1) (#902).
// Sessions with zero chunks are absent from the returned map (their zero value
// has TotalChunks=0, RecallableChunks=0, Forgotten=false).
func (s *Store) SessionMemoryCounts(ctx context.Context, campaignID uuid.UUID, sessionIDs []uuid.UUID) (map[uuid.UUID]SessionMemoryStatus, error) {
	out := make(map[uuid.UUID]SessionMemoryStatus, len(sessionIDs))
	if len(sessionIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT voice_session_id,
		        count(*)::int AS total_chunks,
		        count(*) FILTER (WHERE NOT recall_excluded)::int AS recallable_chunks
		   FROM transcript_chunk
		  WHERE campaign_id = $1
		    AND voice_session_id = ANY($2::uuid[])
		  GROUP BY voice_session_id`,
		campaignID, sessionIDs)
	if err != nil {
		return nil, fmt.Errorf("storage: session memory counts for campaign %s: %w", campaignID, err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			vsID       uuid.UUID
			total      int
			recallable int
		)
		if err := rows.Scan(&vsID, &total, &recallable); err != nil {
			return nil, fmt.Errorf("storage: scan session memory counts: %w", err)
		}
		out[vsID] = SessionMemoryStatus{
			TotalChunks:      total,
			RecallableChunks: recallable,
			Forgotten:        total > 0 && recallable == 0,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: session memory counts for campaign %s: %w", campaignID, err)
	}
	return out, nil
}

// GetEmbeddingsProviderConfig returns the most-recently-updated 'embeddings'
// Provider Config, or ErrNotFound when none is bound. Process-wide (no tenant
// filter), mirroring GetActiveCampaign's single-operator posture (ADR-0039): the
// backfill worker resolves ONE embeddings provider for the process. Not-found is
// not fatal — the worker falls back to the local Ollama default (ADR-0004/0011).
func (s *Store) GetEmbeddingsProviderConfig(ctx context.Context) (ProviderConfig, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+providerConfigColumns+`
		   FROM provider_config
		  WHERE component = 'embeddings'
		  ORDER BY updated_at DESC, id DESC
		  LIMIT 1`)
	p, err := scanProviderConfig(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return ProviderConfig{}, ErrNotFound
	}
	if err != nil {
		return ProviderConfig{}, fmt.Errorf("storage: get embeddings provider_config: %w", err)
	}
	return p, nil
}

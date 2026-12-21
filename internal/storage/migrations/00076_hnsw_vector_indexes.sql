-- +goose Up

SET LOCAL lock_timeout = '5s';

-- Restore partial HNSW vector indexes for campaign-filtered similarity search (#691).
-- Migration 00057 dropped these global indexes because default non-iterative HNSW
-- scans stopped after hnsw.ef_search (40) global candidates and returned zero rows
-- once other campaigns dominated the query's neighbourhood. With pgvector pinned
-- >= 0.8.0 (0.8.7-pg17) and campaign-filtered searches enabling
-- `SET LOCAL hnsw.iterative_scan = strict_order`, HNSW scans iteratively past
-- foreign-campaign rows while keeping large-campaign similarity search
-- sub-millisecond instead of scaling linearly with exact scans.
CREATE INDEX IF NOT EXISTS transcript_chunk_embedding_hnsw_idx
    ON transcript_chunk USING hnsw (embedding vector_cosine_ops)
    WHERE embedding IS NOT NULL;

CREATE INDEX IF NOT EXISTS kg_node_embedding_hnsw_idx
    ON kg_node USING hnsw (embedding vector_cosine_ops)
    WHERE embedding IS NOT NULL;

-- +goose Down

SET LOCAL lock_timeout = '5s';

DROP INDEX IF EXISTS kg_node_embedding_hnsw_idx;
DROP INDEX IF EXISTS transcript_chunk_embedding_hnsw_idx;

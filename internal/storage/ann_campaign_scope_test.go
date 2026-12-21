//go:build integration

package storage_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The similarity searches are scoped to ONE Campaign, but the HNSW indexes span
// every Campaign of every Tenant. An approximate index scan walks the GLOBAL
// nearest neighbours (hnsw.ef_search = 40 candidates by default) and only then
// applies the campaign filter, so once more than ~40 rows of OTHER campaigns sit
// nearer the query than this campaign's rows, the filter discards every
// candidate and the search comes back empty: memory recall and the proposal
// similarity hint silently die for small campaigns on a busy deployment.
//
// These tests build exactly that shape: a target campaign whose rows are all
// FARTHER from the query than a crowd of another campaign's rows.

const (
	annTargetRows = 200  // rows in the searched campaign, all far from the query
	annCrowdRows  = 3000 // rows in another campaign, all nearer the query
	annK          = 8
)

// annOtherCampaign creates a second Campaign under tenantID.
func annOtherCampaign(t *testing.T, pool *pgxpool.Pool, tenantID uuid.UUID) uuid.UUID {
	t.Helper()
	var other uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO campaign (tenant_id, name) VALUES ($1, 'Crowd') RETURNING id`, tenantID).Scan(&other); err != nil {
		t.Fatalf("insert crowd campaign: %v", err)
	}
	return other
}

// annIndexPreferringStore verifies the global HNSW indexes created by migration
// 00076 (#691) exist and returns a Store whose connections make the planner
// PREFER an ordered HNSW index scan over sorting (`enable_sort = off`). That
// exercises the `SET LOCAL hnsw.iterative_scan = strict_order` path on CI-sized
// tables without needing hundreds of thousands of rows to tip the planner's
// cost model.
func annIndexPreferringStore(t *testing.T, dsn string) *storage.Store {
	t.Helper()
	admin := openPool(t, dsn)
	for _, idx := range []string{
		"transcript_chunk_embedding_hnsw_idx",
		"kg_node_embedding_hnsw_idx",
	} {
		var exists bool
		if err := admin.QueryRow(context.Background(),
			`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = $1)`, idx).Scan(&exists); err != nil {
			t.Fatalf("check hnsw index %s: %v", idx, err)
		}
		if !exists {
			t.Fatalf("expected migration 00076 to create %s", idx)
		}
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["enable_sort"] = "off"
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("pgxpool.NewWithConfig: %v", err)
	}
	t.Cleanup(pool.Close)
	return storage.New(pool)
}

func TestSearchChunksByCampaign_SurvivesCrowdOfNearerForeignRows(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := annIndexPreferringStore(t, dsn)
	crowd := annOtherCampaign(t, pool, tenantID)

	// The crowd: almost parallel to the query (distance ~0).
	if _, err := pool.Exec(ctx,
		`INSERT INTO transcript_chunk (campaign_id, content, started_at, embedding, embedding_model)
		 SELECT $1, 'crowd ' || g, now(), ('[1,' || (g * 0.00001)::text || repeat(',0', 766) || ']')::vector, 'm'
		   FROM generate_series(1, $2::int) g`, crowd, annCrowdRows); err != nil {
		t.Fatalf("seed crowd chunks: %v", err)
	}
	// The target campaign: ~45° off the query and beyond (distance >= ~0.29),
	// nearest row first by g.
	if _, err := pool.Exec(ctx,
		`INSERT INTO transcript_chunk (campaign_id, content, started_at, embedding, embedding_model)
		 SELECT $1, 'target ' || g, now(), ('[1,' || (1 + g * 0.01)::text || repeat(',0', 766) || ']')::vector, 'm'
		   FROM generate_series(1, $2::int) g`, campaignID, annTargetRows); err != nil {
		t.Fatalf("seed target chunks: %v", err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE transcript_chunk`); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	got, err := st.SearchChunksByCampaign(ctx, campaignID, vec768(1), annK)
	if err != nil {
		t.Fatalf("SearchChunksByCampaign: %v", err)
	}
	if len(got) != annK {
		t.Fatalf("got %d chunks, want %d: a crowd of nearer rows in ANOTHER campaign must not starve this campaign's search", len(got), annK)
	}
	for i, m := range got {
		if m.Chunk.CampaignID != campaignID {
			t.Errorf("match %d belongs to campaign %s, want %s", i, m.Chunk.CampaignID, campaignID)
		}
		if i > 0 && m.Distance < got[i-1].Distance {
			t.Errorf("match %d distance %v < previous %v, want nearest first", i, m.Distance, got[i-1].Distance)
		}
	}
	// Exactness: the campaign's true nearest row is "target 1".
	if got[0].Chunk.Content != "target 1" {
		t.Errorf("nearest = %q, want %q (the campaign's exact nearest row)", got[0].Chunk.Content, "target 1")
	}
}

func TestSimilarNodes_SurvivesCrowdOfNearerForeignRows(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := annIndexPreferringStore(t, dsn)
	crowd := annOtherCampaign(t, pool, tenantID)

	if _, err := pool.Exec(ctx,
		`INSERT INTO kg_node (campaign_id, node_type, name, embedding, embedding_model)
		 SELECT $1, 'note', 'crowd ' || g, ('[1,' || (g * 0.00001)::text || repeat(',0', 766) || ']')::vector, 'm'
		   FROM generate_series(1, $2::int) g`, crowd, annCrowdRows); err != nil {
		t.Fatalf("seed crowd nodes: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO kg_node (campaign_id, node_type, name, embedding, embedding_model)
		 SELECT $1, 'note', 'target ' || g, ('[1,' || (1 + g * 0.01)::text || repeat(',0', 766) || ']')::vector, 'm'
		   FROM generate_series(1, $2::int) g`, campaignID, annTargetRows); err != nil {
		t.Fatalf("seed target nodes: %v", err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE kg_node`); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	got, err := st.SimilarNodes(ctx, campaignID, vec768(1), annK)
	if err != nil {
		t.Fatalf("SimilarNodes: %v", err)
	}
	if len(got) != annK {
		t.Fatalf("got %d nodes, want %d: a crowd of nearer rows in ANOTHER campaign must not starve this campaign's search", len(got), annK)
	}
	for i, n := range got {
		if n.CampaignID != campaignID {
			t.Errorf("node %d belongs to campaign %s, want %s", i, n.CampaignID, campaignID)
		}
	}
	if got[0].Name != "target 1" {
		t.Errorf("nearest = %q, want %q (the campaign's exact nearest node)", got[0].Name, "target 1")
	}
}

// TestVectorSearch_UsesHNSWIndexAndSurvivesScopedFilters proves two properties
// of the #691 HNSW restoration:
//  1. With enable_sort = off (the large-campaign planner regime), EXPLAIN
//     selects both HNSW indexes (transcript_chunk_embedding_hnsw_idx and
//     kg_node_embedding_hnsw_idx) for the exact SQL shapes searchChunks and
//     SimilarNodes execute.
//  2. Campaign + agent (`SearchChunksByAgent`) and campaign + speaker
//     (`SearchChunksBySpeaker`) searches return complete, ordered results under
//     HNSW iterative_scan even when another campaign holds thousands of nearer
//     rows.
func TestVectorSearch_UsesHNSWIndexAndSurvivesScopedFilters(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := annIndexPreferringStore(t, dsn)
	crowd := annOtherCampaign(t, pool, tenantID)
	agentID := uuid.New()
	const speakerID = "player-42"

	if _, err := pool.Exec(ctx,
		`INSERT INTO transcript_chunk (campaign_id, content, started_at, embedding, embedding_model)
		 SELECT $1, 'crowd ' || g, now(), ('[1,' || (g * 0.00001)::text || repeat(',0', 766) || ']')::vector, 'm'
		   FROM generate_series(1, $2::int) g`, crowd, annCrowdRows); err != nil {
		t.Fatalf("seed crowd chunks: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO transcript_chunk (campaign_id, content, participated_agent_ids, speaker_discord_user_ids, started_at, embedding, embedding_model)
		 SELECT $1, 'target ' || g, ARRAY[$3]::uuid[], ARRAY[$4]::text[], now(),
		        ('[1,' || (1 + g * 0.01)::text || repeat(',0', 766) || ']')::vector, 'm'
		   FROM generate_series(1, $2::int) g`, campaignID, annTargetRows, agentID, speakerID); err != nil {
		t.Fatalf("seed target chunks: %v", err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE transcript_chunk`); err != nil {
		t.Fatalf("analyze transcript_chunk: %v", err)
	}

	// Verify the planner can use both HNSW indexes directly (no MATERIALIZED
	// pre-filter fence blocking HNSW).
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire conn: %v", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SET enable_sort = off`); err != nil {
		t.Fatalf("SET enable_sort = off: %v", err)
	}
	for _, tc := range []struct {
		name, query, index string
	}{
		{
			name:  "transcript_chunk HNSW",
			query: `EXPLAIN SELECT id FROM transcript_chunk WHERE campaign_id = $1 AND embedding IS NOT NULL ORDER BY embedding <=> $2::vector LIMIT 8`,
			index: "transcript_chunk_embedding_hnsw_idx",
		},
		{
			name:  "kg_node HNSW",
			query: `EXPLAIN SELECT id FROM kg_node WHERE campaign_id = $1 AND embedding IS NOT NULL ORDER BY embedding <=> $2::vector LIMIT 8`,
			index: "kg_node_embedding_hnsw_idx",
		},
	} {
		rows, err := conn.Query(ctx, tc.query, campaignID, `[1`+strings.Repeat(`,0`, 767)+`]`)
		if err != nil {
			t.Fatalf("%s explain: %v", tc.name, err)
		}
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatalf("%s scan plan: %v", tc.name, err)
			}
			plan.WriteString(line + "\n")
		}
		rows.Close()
		if !strings.Contains(plan.String(), tc.index) {
			t.Errorf("%s: plan did not use %s:\n%s", tc.name, tc.index, plan.String())
		}
	}

	// Both scoped modes survive the foreign crowd under HNSW iterative_scan.
	byAgent, err := st.SearchChunksByAgent(ctx, campaignID, agentID, vec768(1), annK)
	if err != nil {
		t.Fatalf("SearchChunksByAgent: %v", err)
	}
	if len(byAgent) != annK || byAgent[0].Chunk.Content != "target 1" {
		t.Fatalf("SearchChunksByAgent = len %d first %q, want %d / %q", len(byAgent), firstContent(byAgent), annK, "target 1")
	}

	bySpeaker, err := st.SearchChunksBySpeaker(ctx, campaignID, speakerID, vec768(1), annK)
	if err != nil {
		t.Fatalf("SearchChunksBySpeaker: %v", err)
	}
	if len(bySpeaker) != annK || bySpeaker[0].Chunk.Content != "target 1" {
		t.Fatalf("SearchChunksBySpeaker = len %d first %q, want %d / %q", len(bySpeaker), firstContent(bySpeaker), annK, "target 1")
	}
}

func firstContent(m []storage.ChunkMatch) string {
	if len(m) == 0 {
		return ""
	}
	return m[0].Chunk.Content
}

// TestMigration00076_HNSWVectorIndexes pins migration 00076's Up, Down, and
// re-Up reversibility (#691).
func TestMigration00076_HNSWVectorIndexes(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	ctx := context.Background()

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 75); err != nil {
		t.Fatalf("migrate up to 00075: %v", err)
	}
	check := func(stage string, want bool) {
		t.Helper()
		for _, idx := range []string{"transcript_chunk_embedding_hnsw_idx", "kg_node_embedding_hnsw_idx"} {
			var exists bool
			if err := db.QueryRowContext(ctx,
				`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = $1)`, idx).Scan(&exists); err != nil {
				t.Fatalf("%s: check %s: %v", stage, idx, err)
			}
			if exists != want {
				t.Errorf("%s: index %s exists = %v, want %v", stage, idx, exists, want)
			}
		}
	}
	check("before 00076", false)

	if _, err := provider.UpTo(ctx, 76); err != nil {
		t.Fatalf("apply 00076: %v", err)
	}
	check("after 00076 up", true)

	if _, err := provider.DownTo(ctx, 75); err != nil {
		t.Fatalf("roll 00076 back: %v", err)
	}
	check("after 00076 down", false)

	if _, err := provider.UpTo(ctx, 76); err != nil {
		t.Fatalf("re-apply 00076: %v", err)
	}
	check("after 00076 re-up", true)
}

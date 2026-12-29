//go:build integration

package storage_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestTranscriptChunkPersistence is #104 AC1 + the ADR-0011 grain: a chunk is
// inserted with embedding NULL (the async pipeline fills it later), its fts column
// is generated non-null, and the text[]/uuid[] arrays round-trip. The
// NULL-embedding COUNT (the backlog gauge value) counts only un-embedded rows, and
// the same Voice Session carries transcript_line rows too — proving the chunk and
// line grains coexist as independent records of the same speech (ADR-0040).
func TestTranscriptChunkPersistence(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs, err := st.CreateVoiceSession(ctx, campaignID)
	if err != nil {
		t.Fatalf("CreateVoiceSession: %v", err)
	}

	agentA, agentB := uuid.New(), uuid.New()
	startedAt := time.Date(2026, 7, 5, 18, 0, 1, 0, time.UTC)

	id, err := st.InsertTranscriptChunk(ctx, storage.TranscriptChunk{
		CampaignID:            campaignID,
		VoiceSessionID:        vs.ID,
		Content:               "Player / DM: Hello Bart\nBart: Well met. Sit.",
		SpeakerDiscordUserIDs: []string{}, // anonymous STT lane (ADR-0039)
		ParticipatedAgentIDs:  []uuid.UUID{agentA, agentB},
		StartedAt:             startedAt,
	})
	if err != nil {
		t.Fatalf("InsertTranscriptChunk: %v", err)
	}
	if id == uuid.Nil {
		t.Fatal("insert returned a nil id")
	}

	// Read back the row's derived state directly: embedding NULL, fts generated
	// non-null, and the arrays scan back into their Go slice types.
	var (
		embNull    bool
		ftsNotNull bool
		content    string
		speakers   []string
		agents     []uuid.UUID
		gotVSID    uuid.UUID
	)
	if err := pool.QueryRow(ctx,
		`SELECT embedding IS NULL, fts IS NOT NULL, content,
		        speaker_discord_user_ids, participated_agent_ids, voice_session_id
		   FROM transcript_chunk WHERE id = $1`, id).
		Scan(&embNull, &ftsNotNull, &content, &speakers, &agents, &gotVSID); err != nil {
		t.Fatalf("read back chunk: %v", err)
	}
	if !embNull {
		t.Error("embedding is not NULL — the writer must insert with NULL embedding (ADR-0011)")
	}
	if !ftsNotNull {
		t.Error("fts generated column is NULL — expected a non-null tsvector over content")
	}
	if content != "Player / DM: Hello Bart\nBart: Well met. Sit." {
		t.Errorf("content = %q", content)
	}
	if len(speakers) != 0 {
		t.Errorf("speakers = %v, want empty", speakers)
	}
	if len(agents) != 2 || agents[0] != agentA || agents[1] != agentB {
		t.Errorf("participated_agent_ids = %v, want [%s %s] in order", agents, agentA, agentB)
	}
	if gotVSID != vs.ID {
		t.Errorf("voice_session_id = %s, want %s", gotVSID, vs.ID)
	}

	// CountUnembeddedChunks counts NULL-embedding rows only. Insert a second chunk,
	// then embed the FIRST (manually) and confirm the count drops to just the
	// still-unembedded one.
	if n, err := st.CountUnembeddedChunks(ctx); err != nil || n != 1 {
		t.Fatalf("CountUnembeddedChunks = %d, %v; want 1", n, err)
	}
	if _, err := st.InsertTranscriptChunk(ctx, storage.TranscriptChunk{
		CampaignID: campaignID, VoiceSessionID: vs.ID, Content: "Player / DM: second", StartedAt: startedAt,
	}); err != nil {
		t.Fatalf("InsertTranscriptChunk (second): %v", err)
	}
	if n, err := st.CountUnembeddedChunks(ctx); err != nil || n != 2 {
		t.Fatalf("CountUnembeddedChunks after second insert = %d, %v; want 2", n, err)
	}
	// Give the first chunk an embedding: the count must exclude it (only NULLs).
	if _, err := pool.Exec(ctx,
		`UPDATE transcript_chunk SET embedding = array_fill(0::real, ARRAY[768])::vector WHERE id = $1`, id); err != nil {
		t.Fatalf("embed first chunk: %v", err)
	}
	if n, err := st.CountUnembeddedChunks(ctx); err != nil || n != 1 {
		t.Fatalf("CountUnembeddedChunks after embedding one = %d, %v; want 1 (NULL only)", n, err)
	}

	// The two grains coexist: the SAME Voice Session also has transcript_line rows.
	if err := st.UpsertTranscriptLine(ctx, storage.TranscriptLine{
		VoiceSessionID: vs.ID, CampaignID: campaignID, LineID: "u:1", Seq: 1,
		Who: "Player / DM", Kind: "player", TS: startedAt, Text: "Hello Bart",
	}); err != nil {
		t.Fatalf("UpsertTranscriptLine: %v", err)
	}
	if n, err := st.CountTranscriptLines(ctx, vs.ID); err != nil || n != 1 {
		t.Fatalf("CountTranscriptLines = %d, %v; want 1 (line grain independent of chunk grain)", n, err)
	}
	var chunkRows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM transcript_chunk WHERE voice_session_id = $1`, vs.ID).Scan(&chunkRows); err != nil {
		t.Fatalf("count chunk rows: %v", err)
	}
	if chunkRows != 2 {
		t.Errorf("chunk rows for session = %d, want 2 (both grains persist under one session)", chunkRows)
	}
}

// TestListTranscriptChunks is #288: the Campaign Bundle exporter's chunk read. It
// returns a Campaign's chunks ordered (created_at, id) with embedding_model always
// populated; with includeVectors=false every Embedding is "" (the default
// vector-stripping export, ADR-0053 d3); with includeVectors=true an embedded row
// carries pgvector text form "[...]" while a NULL-embedding row stays ""; and it is
// Campaign-scoped (#342) so a second Campaign's chunks never leak.
func TestListTranscriptChunks(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignA := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs, err := st.CreateVoiceSession(ctx, campaignA)
	if err != nil {
		t.Fatalf("CreateVoiceSession: %v", err)
	}
	startedAt := time.Date(2026, 7, 5, 18, 0, 1, 0, time.UTC)

	// Two chunks in A; embed only the first.
	id1, err := st.InsertTranscriptChunk(ctx, storage.TranscriptChunk{
		CampaignID: campaignA, VoiceSessionID: vs.ID, Content: "first", StartedAt: startedAt,
	})
	if err != nil {
		t.Fatalf("InsertTranscriptChunk 1: %v", err)
	}
	id2, err := st.InsertTranscriptChunk(ctx, storage.TranscriptChunk{
		CampaignID: campaignA, VoiceSessionID: vs.ID, Content: "second", StartedAt: startedAt,
	})
	if err != nil {
		t.Fatalf("InsertTranscriptChunk 2: %v", err)
	}
	vec := make([]float32, 768)
	vec[0] = 0.25
	if err := st.SetChunkEmbedding(ctx, id1, vec, "nomic-embed-text"); err != nil {
		t.Fatalf("SetChunkEmbedding: %v", err)
	}

	// includeVectors=false: ordered rows, every Embedding "", model stamped on id1.
	chunks, err := st.ListTranscriptChunks(ctx, campaignA, false)
	if err != nil {
		t.Fatalf("ListTranscriptChunks false: %v", err)
	}
	if len(chunks) != 2 {
		t.Fatalf("ListTranscriptChunks false = %d, want 2", len(chunks))
	}
	if chunks[0].ID != id1 || chunks[1].ID != id2 {
		t.Errorf("order = [%s %s], want [%s %s] (created_at, id)", chunks[0].ID, chunks[1].ID, id1, id2)
	}
	for i, c := range chunks {
		if c.Embedding != "" {
			t.Errorf("chunk[%d].Embedding = %q, want \"\" (vectors stripped when includeVectors=false)", i, c.Embedding)
		}
		if c.CampaignID != campaignA {
			t.Errorf("chunk[%d].CampaignID = %s, want %s", i, c.CampaignID, campaignA)
		}
	}
	if chunks[0].EmbeddingModel != "nomic-embed-text" {
		t.Errorf("chunk[0].EmbeddingModel = %q, want nomic-embed-text (always selected)", chunks[0].EmbeddingModel)
	}
	if chunks[1].EmbeddingModel != "" {
		t.Errorf("chunk[1].EmbeddingModel = %q, want \"\" (never embedded)", chunks[1].EmbeddingModel)
	}

	// includeVectors=true: id1 carries its "[...]" vector text; id2 (NULL) stays "".
	withVec, err := st.ListTranscriptChunks(ctx, campaignA, true)
	if err != nil {
		t.Fatalf("ListTranscriptChunks true: %v", err)
	}
	if len(withVec) != 2 {
		t.Fatalf("ListTranscriptChunks true = %d, want 2", len(withVec))
	}
	if !strings.HasPrefix(withVec[0].Embedding, "[") || !strings.HasSuffix(withVec[0].Embedding, "]") {
		t.Errorf("embedded chunk Embedding = %q, want pgvector text form \"[...]\"", withVec[0].Embedding)
	}
	if withVec[1].Embedding != "" {
		t.Errorf("NULL-embedding chunk Embedding = %q, want \"\"", withVec[1].Embedding)
	}

	// Campaign-scoped: a second Campaign's chunk never leaks into A's list.
	campaignB, err := st.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: tenantID, Name: "Other", System: "dnd5e", Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign B: %v", err)
	}
	vsB, err := st.CreateVoiceSession(ctx, campaignB)
	if err != nil {
		t.Fatalf("CreateVoiceSession B: %v", err)
	}
	if _, err := st.InsertTranscriptChunk(ctx, storage.TranscriptChunk{
		CampaignID: campaignB, VoiceSessionID: vsB.ID, Content: "b-chunk", StartedAt: startedAt,
	}); err != nil {
		t.Fatalf("InsertTranscriptChunk B: %v", err)
	}
	aAgain, err := st.ListTranscriptChunks(ctx, campaignA, false)
	if err != nil {
		t.Fatalf("ListTranscriptChunks A again: %v", err)
	}
	if len(aAgain) != 2 {
		t.Errorf("ListTranscriptChunks A = %d, want 2 (no B leakage)", len(aAgain))
	}
	bChunks, err := st.ListTranscriptChunks(ctx, campaignB, false)
	if err != nil {
		t.Fatalf("ListTranscriptChunks B: %v", err)
	}
	if len(bChunks) != 1 {
		t.Errorf("ListTranscriptChunks B = %d, want 1", len(bChunks))
	}
}

// TestAgentMemoryDetachAndSessionForget verifies #902 storage operations:
//   - ListAgentMemoryChunks returns linked chunks ordered newest-first with
//     joined Voice Session metadata and strictly scoped by campaign_id.
//   - DetachAgentFromChunks / DetachAgentFromSession / DetachAgentAllMemory
//     remove the agent from participated_agent_ids, append it (deduped) to
//     excluded_agent_ids, are idempotent, and leave content + other agents intact.
//   - ForgetSessionMemory clears participated_agent_ids and sets recall_excluded=true
//     for all chunks of one session without deleting transcripts or touching other
//     sessions.
//   - SessionMemoryCounts returns accurate batch counts and Forgotten status.
func TestAgentMemoryDetachAndSessionForget(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignA := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs1, err := st.CreateVoiceSession(ctx, campaignA)
	if err != nil {
		t.Fatalf("CreateVoiceSession 1: %v", err)
	}
	if _, err := st.CloseVoiceSession(ctx, vs1.ID, storage.VoiceSessionEnded, 4, nil); err != nil {
		t.Fatalf("CloseVoiceSession 1: %v", err)
	}
	vs2, err := st.CreateVoiceSession(ctx, campaignA)
	if err != nil {
		t.Fatalf("CreateVoiceSession 2: %v", err)
	}
	vsEmpty, err := st.CreateVoiceSession(ctx, campaignA)
	if err != nil {
		t.Fatalf("CreateVoiceSession empty: %v", err)
	}

	campaignB, err := st.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: tenantID, Name: "Other Campaign", System: "dnd5e", Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign B: %v", err)
	}
	vsB, err := st.CreateVoiceSession(ctx, campaignB)
	if err != nil {
		t.Fatalf("CreateVoiceSession B: %v", err)
	}

	agentA, agentB := uuid.New(), uuid.New()
	t1 := time.Date(2026, 7, 5, 18, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 7, 5, 18, 10, 0, 0, time.UTC)
	t3 := time.Date(2026, 7, 6, 19, 0, 0, 0, time.UTC)

	c1, err := st.InsertTranscriptChunk(ctx, storage.TranscriptChunk{
		CampaignID: campaignA, VoiceSessionID: vs1.ID,
		Content: "chunk 1", ParticipatedAgentIDs: []uuid.UUID{agentA, agentB}, StartedAt: t1,
	})
	if err != nil {
		t.Fatalf("insert c1: %v", err)
	}
	c2, err := st.InsertTranscriptChunk(ctx, storage.TranscriptChunk{
		CampaignID: campaignA, VoiceSessionID: vs1.ID,
		Content: "chunk 2", ParticipatedAgentIDs: []uuid.UUID{agentA}, StartedAt: t2,
	})
	if err != nil {
		t.Fatalf("insert c2: %v", err)
	}
	c3, err := st.InsertTranscriptChunk(ctx, storage.TranscriptChunk{
		CampaignID: campaignA, VoiceSessionID: vs2.ID,
		Content: "chunk 3", ParticipatedAgentIDs: []uuid.UUID{agentA}, StartedAt: t3,
	})
	if err != nil {
		t.Fatalf("insert c3: %v", err)
	}
	cOtherCamp, err := st.InsertTranscriptChunk(ctx, storage.TranscriptChunk{
		CampaignID: campaignB, VoiceSessionID: vsB.ID,
		Content: "other campaign", ParticipatedAgentIDs: []uuid.UUID{agentA}, StartedAt: t3,
	})
	if err != nil {
		t.Fatalf("insert cOtherCamp: %v", err)
	}

	// ListAgentMemoryChunks returns c3, c2, c1 newest-first with session metadata,
	// never leaking campaignB's chunk.
	list, err := st.ListAgentMemoryChunks(ctx, campaignA, agentA)
	if err != nil {
		t.Fatalf("ListAgentMemoryChunks: %v", err)
	}
	if len(list) != 3 || list[0].ID != c3 || list[1].ID != c2 || list[2].ID != c1 {
		t.Fatalf("ListAgentMemoryChunks IDs = %v, want [%s %s %s]", list, c3, c2, c1)
	}
	if list[2].SessionStatus != storage.VoiceSessionEnded || list[2].SessionEndedAt == nil {
		t.Errorf("c1 session metadata = status=%q ended=%v, want ended with timestamp", list[2].SessionStatus, list[2].SessionEndedAt)
	}
	if list[0].SessionStatus != storage.VoiceSessionRunning || list[0].SessionEndedAt != nil {
		t.Errorf("c3 session metadata = status=%q ended=%v, want running/nil", list[0].SessionStatus, list[0].SessionEndedAt)
	}

	// DetachAgentFromChunks: cross-campaign chunk is ignored, c1 is detached for agentA
	// while agentB remains in c1's participated_agent_ids.
	n, err := st.DetachAgentFromChunks(ctx, campaignA, agentA, []uuid.UUID{c1, cOtherCamp})
	if err != nil || n != 1 {
		t.Fatalf("DetachAgentFromChunks = (%d, %v), want (1, nil)", n, err)
	}
	// Idempotent second call.
	if n2, err := st.DetachAgentFromChunks(ctx, campaignA, agentA, []uuid.UUID{c1}); err != nil || n2 != 0 {
		t.Fatalf("DetachAgentFromChunks repeat = (%d, %v), want (0, nil)", n2, err)
	}
	// Inspect c1 via ListTranscriptChunks: content intact, agentB kept, agentA in ExcludedAgentIDs.
	allA, err := st.ListTranscriptChunks(ctx, campaignA, false)
	if err != nil {
		t.Fatalf("ListTranscriptChunks: %v", err)
	}
	for _, ch := range allA {
		if ch.ID == c1 {
			if ch.Content != "chunk 1" {
				t.Errorf("c1 content altered: %q", ch.Content)
			}
			if len(ch.ParticipatedAgentIDs) != 1 || ch.ParticipatedAgentIDs[0] != agentB {
				t.Errorf("c1 participated = %v, want [%s]", ch.ParticipatedAgentIDs, agentB)
			}
			if len(ch.ExcludedAgentIDs) != 1 || ch.ExcludedAgentIDs[0] != agentA {
				t.Errorf("c1 excluded = %v, want [%s]", ch.ExcludedAgentIDs, agentA)
			}
		}
	}

	// DetachAgentFromSession detaches remaining vs1 chunk (c2) for agentA without touching vs2 (c3).
	if n, err := st.DetachAgentFromSession(ctx, campaignA, agentA, vs1.ID); err != nil || n != 1 {
		t.Fatalf("DetachAgentFromSession = (%d, %v), want (1, nil)", n, err)
	}
	listAfterSess, err := st.ListAgentMemoryChunks(ctx, campaignA, agentA)
	if err != nil || len(listAfterSess) != 1 || listAfterSess[0].ID != c3 {
		t.Fatalf("after DetachAgentFromSession: %+v, %v; want only c3", listAfterSess, err)
	}

	// DetachAgentAllMemory detaches c3 for agentA, leaving campaignB untouched.
	if n, err := st.DetachAgentAllMemory(ctx, campaignA, agentA); err != nil || n != 1 {
		t.Fatalf("DetachAgentAllMemory = (%d, %v), want (1, nil)", n, err)
	}
	if listB, err := st.ListAgentMemoryChunks(ctx, campaignB, agentA); err != nil || len(listB) != 1 {
		t.Fatalf("campaignB memory chunks = %+v, %v; want 1 untouched", listB, err)
	}

	// SessionMemoryCounts before ForgetSessionMemory.
	counts, err := st.SessionMemoryCounts(ctx, campaignA, []uuid.UUID{vs1.ID, vs2.ID, vsEmpty.ID, vsB.ID})
	if err != nil {
		t.Fatalf("SessionMemoryCounts: %v", err)
	}
	if got := counts[vs1.ID]; got.TotalChunks != 2 || got.RecallableChunks != 2 || got.Forgotten {
		t.Errorf("counts[vs1] = %+v, want {2, 2, false}", got)
	}
	if got := counts[vs2.ID]; got.TotalChunks != 1 || got.RecallableChunks != 1 || got.Forgotten {
		t.Errorf("counts[vs2] = %+v, want {1, 1, false}", got)
	}
	if _, ok := counts[vsEmpty.ID]; ok {
		t.Errorf("vsEmpty unexpectedly present in counts: %+v", counts[vsEmpty.ID])
	}
	if _, ok := counts[vsB.ID]; ok {
		t.Errorf("foreign campaign session vsB leaked into counts")
	}

	// ForgetSessionMemory on vs1: excludes both chunks and clears agentB from c1.
	if n, err := st.ForgetSessionMemory(ctx, campaignA, vs1.ID); err != nil || n != 2 {
		t.Fatalf("ForgetSessionMemory = (%d, %v), want (2, nil)", n, err)
	}
	// Idempotent second call.
	if n, err := st.ForgetSessionMemory(ctx, campaignA, vs1.ID); err != nil || n != 0 {
		t.Fatalf("ForgetSessionMemory repeat = (%d, %v), want (0, nil)", n, err)
	}
	// agentB no longer sees c1 in ListAgentMemoryChunks.
	if listBForAgentB, err := st.ListAgentMemoryChunks(ctx, campaignA, agentB); err != nil || len(listBForAgentB) != 0 {
		t.Errorf("agentB memory after ForgetSessionMemory = %+v, %v; want empty", listBForAgentB, err)
	}
	// SessionMemoryCounts after ForgetSessionMemory: vs1 is Forgotten, vs2 is not.
	countsAfter, err := st.SessionMemoryCounts(ctx, campaignA, []uuid.UUID{vs1.ID, vs2.ID})
	if err != nil {
		t.Fatalf("SessionMemoryCounts after forget: %v", err)
	}
	if got := countsAfter[vs1.ID]; got.TotalChunks != 2 || got.RecallableChunks != 0 || !got.Forgotten {
		t.Errorf("countsAfter[vs1] = %+v, want {2, 0, true}", got)
	}
	if got := countsAfter[vs2.ID]; got.TotalChunks != 1 || got.RecallableChunks != 1 || got.Forgotten {
		t.Errorf("countsAfter[vs2] = %+v, want {1, 1, false}", got)
	}
}

//go:build integration

package storage_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

func TestMigration00084_VoiceSessionRecording(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	pool := openPool(t, dsn)
	ctx := context.Background()

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 83); err != nil {
		t.Fatalf("migrate up to 00083: %v", err)
	}

	var tenantID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO tenant (name) VALUES ('Rec Co') RETURNING id`).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	newCampaign := func(name string) (campaignID, butlerID uuid.UUID) {
		t.Helper()
		if err := pool.QueryRow(ctx,
			`INSERT INTO campaign (tenant_id, name) VALUES ($1, $2) RETURNING id`, tenantID, name).Scan(&campaignID); err != nil {
			t.Fatalf("create campaign %q: %v", name, err)
		}
		if err := pool.QueryRow(ctx,
			`SELECT id FROM agents WHERE campaign_id = $1 AND agent_role = 'butler'`, campaignID).Scan(&butlerID); err != nil {
			t.Fatalf("read butler of %q: %v", name, err)
		}
		return campaignID, butlerID
	}
	grantsOf := func(agentID uuid.UUID, surface string) []string {
		t.Helper()
		rows, err := pool.Query(ctx,
			`SELECT tool_name, config FROM tool_agent_grant WHERE agent_id = $1 AND surface = $2 ORDER BY tool_name`, agentID, surface)
		if err != nil {
			t.Fatalf("list grants: %v", err)
		}
		grants, err := scanNameConfigRows(rows)
		if err != nil {
			t.Fatalf("scan grants: %v", err)
		}
		names := make([]string, 0, len(grants))
		for _, g := range grants {
			names = append(names, g.name)
		}
		return names
	}

	oldCampaign, oldButler := newCampaign("Old Campaign")
	var character uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO agents (campaign_id, agent_role, name) VALUES ($1, 'character', 'Bart') RETURNING id`, oldCampaign).Scan(&character); err != nil {
		t.Fatalf("create character: %v", err)
	}
	voiceBefore := grantsOf(oldButler, "voice")
	chatBefore := grantsOf(oldButler, "chat")
	if slices.Contains(voiceBefore, "set_recording") {
		t.Fatalf("set_recording unexpectedly present at v83: %v", voiceBefore)
	}

	// Up to 00084: tables created, existing Butler backfilled, new Butler seeded by trigger.
	if _, err := provider.UpTo(ctx, 84); err != nil {
		t.Fatalf("migrate up to 00084: %v", err)
	}

	voiceAfter := append(slices.Clone(voiceBefore), "set_recording")
	slices.Sort(voiceAfter)

	_, newButler := newCampaign("New Campaign")
	for name, id := range map[string]uuid.UUID{"old Butler": oldButler, "new Butler": newButler} {
		if got := grantsOf(id, "voice"); !reflect.DeepEqual(got, voiceAfter) {
			t.Errorf("%s voice grants after 00084 = %v, want %v", name, got, voiceAfter)
		}
		if got := grantsOf(id, "chat"); !reflect.DeepEqual(got, chatBefore) {
			t.Errorf("%s chat grants after 00084 = %v, want %v", name, got, chatBefore)
		}
	}
	if got := grantsOf(character, "voice"); len(got) != 0 {
		t.Errorf("Character NPC voice grants after 00084 = %v, want none", got)
	}

	// Down to 00083: tables dropped, set_recording grant removed, trigger restored.
	if _, err := provider.DownTo(ctx, 83); err != nil {
		t.Fatalf("migrate down to 00083: %v", err)
	}
	_, restored := newCampaign("Rolled-back Campaign")
	for name, id := range map[string]uuid.UUID{"old Butler": oldButler, "new Butler": newButler, "restored Butler": restored} {
		if got := grantsOf(id, "voice"); !reflect.DeepEqual(got, voiceBefore) {
			t.Errorf("%s voice grants after Down = %v, want %v", name, got, voiceBefore)
		}
		if got := grantsOf(id, "chat"); !reflect.DeepEqual(got, chatBefore) {
			t.Errorf("%s chat grants after Down = %v, want %v", name, got, chatBefore)
		}
	}
	var tableExists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.voice_session_recording') IS NOT NULL`).Scan(&tableExists); err != nil {
		t.Fatalf("check table after Down: %v", err)
	}
	if tableExists {
		t.Error("voice_session_recording still exists after Down")
	}

	// Re-apply 00084 cleanly.
	if _, err := provider.UpTo(ctx, 84); err != nil {
		t.Fatalf("re-apply 00084: %v", err)
	}
	if got := grantsOf(restored, "voice"); !reflect.DeepEqual(got, voiceAfter) {
		t.Errorf("restored Butler voice grants after re-apply = %v, want %v", got, voiceAfter)
	}
}

func TestRecording_CreateGetListAndUniqueActive(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs1, err := st.CreateVoiceSession(ctx, campaignID)
	if err != nil {
		t.Fatalf("CreateVoiceSession 1: %v", err)
	}
	vs2, err := st.CreateVoiceSession(ctx, campaignID)
	if err != nil {
		t.Fatalf("CreateVoiceSession 2: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	rec1, err := st.CreateVoiceSessionRecording(ctx, storage.VoiceSessionRecording{
		TenantID:       tenantID,
		CampaignID:     campaignID,
		VoiceSessionID: vs1.ID,
		StartedAt:      now,
		OggSerial:      0xDEADBEEF, // > int32 max to verify uint32 <-> bigint round-trip
		ExpiresAt:      now.Add(7 * 24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateVoiceSessionRecording 1: %v", err)
	}
	if rec1.Status != storage.RecordingStatusRecording || rec1.ContentType != "audio/ogg" || rec1.OggSerial != 0xDEADBEEF {
		t.Fatalf("rec1 fields unexpected: %+v", rec1)
	}

	// Partial UNIQUE index enforces at most one active recording per Voice Session.
	_, err = st.CreateVoiceSessionRecording(ctx, storage.VoiceSessionRecording{
		TenantID:       tenantID,
		CampaignID:     campaignID,
		VoiceSessionID: vs1.ID,
		StartedAt:      now.Add(time.Second),
		ExpiresAt:      now.Add(7 * 24 * time.Hour),
	})
	if !errors.Is(err, storage.ErrRecordingActive) || !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("second active recording err = %v, want ErrRecordingActive/ErrConflict", err)
	}

	// GetRecording is tenant-scoped.
	got, err := st.GetRecording(ctx, tenantID, rec1.ID)
	if err != nil || got.ID != rec1.ID || got.OggSerial != 0xDEADBEEF {
		t.Fatalf("GetRecording = (%+v, %v)", got, err)
	}
	if _, err := st.GetRecording(ctx, uuid.New(), rec1.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("foreign tenant GetRecording err = %v, want ErrNotFound", err)
	}

	// GetActiveRecordingForSession finds the live recording, returns ErrNotFound for vs2.
	active, err := st.GetActiveRecordingForSession(ctx, vs1.ID)
	if err != nil || active.ID != rec1.ID {
		t.Fatalf("GetActiveRecordingForSession(vs1) = (%+v, %v)", active, err)
	}
	if _, err := st.GetActiveRecordingForSession(ctx, vs2.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("GetActiveRecordingForSession(vs2) err = %v, want ErrNotFound", err)
	}

	// Finalizing rec1 allows creating a second recording in the same session.
	if _, err := st.FinalizeVoiceSessionRecording(ctx, rec1.ID, now.Add(time.Minute), 60_000, []string{"111"}, "", now.Add(7*24*time.Hour)); err != nil {
		t.Fatalf("FinalizeVoiceSessionRecording: %v", err)
	}
	if _, err := st.GetActiveRecordingForSession(ctx, vs1.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("GetActiveRecordingForSession after finalize err = %v, want ErrNotFound", err)
	}

	rec2, err := st.CreateVoiceSessionRecording(ctx, storage.VoiceSessionRecording{
		TenantID:       tenantID,
		CampaignID:     campaignID,
		VoiceSessionID: vs1.ID,
		StartedAt:      now.Add(2 * time.Minute),
		ExpiresAt:      now.Add(7 * 24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateVoiceSessionRecording 2 in same session after finalize: %v", err)
	}
	rec3, err := st.CreateVoiceSessionRecording(ctx, storage.VoiceSessionRecording{
		TenantID:       tenantID,
		CampaignID:     campaignID,
		VoiceSessionID: vs2.ID,
		StartedAt:      now.Add(3 * time.Minute),
		ExpiresAt:      now.Add(7 * 24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateVoiceSessionRecording 3 in vs2: %v", err)
	}

	// ListCampaignRecordings returns newest-first, supports optional session filter, and is tenant-scoped.
	all, err := st.ListCampaignRecordings(ctx, tenantID, campaignID, nil)
	if err != nil {
		t.Fatalf("ListCampaignRecordings(all): %v", err)
	}
	if len(all) != 3 || all[0].ID != rec3.ID || all[1].ID != rec2.ID || all[2].ID != rec1.ID {
		t.Fatalf("ListCampaignRecordings(all) order = %+v, want [rec3 rec2 rec1]", all)
	}
	onlyVS1, err := st.ListCampaignRecordings(ctx, tenantID, campaignID, &vs1.ID)
	if err != nil {
		t.Fatalf("ListCampaignRecordings(vs1): %v", err)
	}
	if len(onlyVS1) != 2 || onlyVS1[0].ID != rec2.ID || onlyVS1[1].ID != rec1.ID {
		t.Fatalf("ListCampaignRecordings(vs1) = %+v, want [rec2 rec1]", onlyVS1)
	}
	if foreign, err := st.ListCampaignRecordings(ctx, uuid.New(), campaignID, nil); err != nil || len(foreign) != 0 {
		t.Fatalf("foreign ListCampaignRecordings = (%v, %v), want empty", foreign, err)
	}
}

func TestRecording_AppendChunkFinalizeAndFail(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs, err := st.CreateVoiceSession(ctx, campaignID)
	if err != nil {
		t.Fatalf("CreateVoiceSession: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	rec, err := st.CreateVoiceSessionRecording(ctx, storage.VoiceSessionRecording{
		TenantID:       tenantID,
		CampaignID:     campaignID,
		VoiceSessionID: vs.ID,
		StartedAt:      now,
		OggSerial:      42,
		ExpiresAt:      now.Add(24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateVoiceSessionRecording: %v", err)
	}

	c0 := storage.RecordingChunk{
		RecordingID: rec.ID,
		Seq:         0,
		BlobKey:     fmt.Sprintf("t/%s/recording/%s/chunk-000000.ogg", tenantID, rec.ID),
		ByteOffset:  0,
		SizeBytes:   1024,
		GranuleEnd:  48_000,
	}
	if err := st.AppendRecordingChunk(ctx, c0, 5, 1_000, []string{"100", "200"}); err != nil {
		t.Fatalf("AppendRecordingChunk 0: %v", err)
	}
	c1 := storage.RecordingChunk{
		RecordingID: rec.ID,
		Seq:         1,
		BlobKey:     fmt.Sprintf("t/%s/recording/%s/chunk-000001.ogg", tenantID, rec.ID),
		ByteOffset:  1024,
		SizeBytes:   2048,
		GranuleEnd:  144_000,
	}
	// Passing nil speakerIDs must preserve existing speaker_ids.
	if err := st.AppendRecordingChunk(ctx, c1, 12, 3_000, nil); err != nil {
		t.Fatalf("AppendRecordingChunk 1: %v", err)
	}
	// Duplicate (recording_id, seq) returns ErrConflict.
	if err := st.AppendRecordingChunk(ctx, c1, 13, 3_500, nil); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("duplicate AppendRecordingChunk err = %v, want ErrConflict", err)
	}
	// Unknown recording_id returns ErrNotFound.
	if err := st.AppendRecordingChunk(ctx, storage.RecordingChunk{
		RecordingID: uuid.New(), Seq: 0, BlobKey: "missing", ByteOffset: 0, SizeBytes: 10,
	}, 1, 100, nil); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("missing recording AppendRecordingChunk err = %v, want ErrNotFound", err)
	}

	got, err := st.GetRecording(ctx, tenantID, rec.ID)
	if err != nil {
		t.Fatalf("GetRecording: %v", err)
	}
	if got.SizeBytes != 3072 || got.ChunkCount != 2 || got.OggNextPageSeq != 12 || got.DurationMs != 3_000 {
		t.Fatalf("recording stats after chunks = %+v, want size=3072 chunks=2 nextSeq=12 dur=3000", got)
	}
	if !slices.Equal(got.SpeakerIDs, []string{"100", "200"}) {
		t.Fatalf("speaker_ids = %v, want [100 200]", got.SpeakerIDs)
	}

	chunks, err := st.ListRecordingChunks(ctx, rec.ID)
	if err != nil {
		t.Fatalf("ListRecordingChunks: %v", err)
	}
	if len(chunks) != 2 || chunks[0].Seq != 0 || chunks[1].Seq != 1 || chunks[1].ByteOffset != 1024 || chunks[1].GranuleEnd != 144_000 {
		t.Fatalf("chunks = %+v", chunks)
	}

	if err := st.UpdateRecordingSpeakers(ctx, rec.ID, []string{"100", "200", "300"}); err != nil {
		t.Fatalf("UpdateRecordingSpeakers: %v", err)
	}
	if err := st.UpdateRecordingSpeakers(ctx, uuid.New(), []string{"100"}); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("UpdateRecordingSpeakers(missing) err = %v, want ErrNotFound", err)
	}

	endedAt := now.Add(5 * time.Second)
	newExpires := endedAt.Add(7 * 24 * time.Hour)
	fin, err := st.FinalizeVoiceSessionRecording(ctx, rec.ID, endedAt, 5_000, nil, "recording stopped: storage quota reached", newExpires)
	if err != nil {
		t.Fatalf("FinalizeVoiceSessionRecording: %v", err)
	}
	if fin.Status != storage.RecordingStatusReady || fin.DurationMs != 5_000 || fin.EndedAt == nil || fin.LastError != "recording stopped: storage quota reached" {
		t.Fatalf("finalized recording = %+v", fin)
	}
	if !slices.Equal(fin.SpeakerIDs, []string{"100", "200", "300"}) {
		t.Fatalf("finalized speaker_ids = %v, want [100 200 300]", fin.SpeakerIDs)
	}
	// Fenced: finalizing again returns ErrNotFound.
	if _, err := st.FinalizeVoiceSessionRecording(ctx, rec.ID, endedAt, 5_000, nil, "", newExpires); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("double finalize err = %v, want ErrNotFound", err)
	}
	// Fenced: appending a chunk to a finalized ('ready') recording returns ErrConflict
	// and leaves chunk_count/size_bytes untouched.
	if err := st.AppendRecordingChunk(ctx, storage.RecordingChunk{
		RecordingID: rec.ID, Seq: 2, BlobKey: "late-chunk", ByteOffset: 3072, SizeBytes: 512,
	}, 15, 6_000, nil); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("AppendRecordingChunk on ready recording err = %v, want ErrConflict", err)
	}
	afterLate, err := st.GetRecording(ctx, tenantID, rec.ID)
	if err != nil {
		t.Fatalf("GetRecording after late append: %v", err)
	}
	if afterLate.ChunkCount != 2 || afterLate.SizeBytes != 3072 {
		t.Fatalf("late append mutated finalized recording: %+v", afterLate)
	}

	// FailVoiceSessionRecording on a fresh recording.
	recFail, err := st.CreateVoiceSessionRecording(ctx, storage.VoiceSessionRecording{
		TenantID:       tenantID,
		CampaignID:     campaignID,
		VoiceSessionID: vs.ID,
		StartedAt:      now.Add(10 * time.Second),
		ExpiresAt:      now.Add(24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateVoiceSessionRecording(fail): %v", err)
	}
	failed, err := st.FailVoiceSessionRecording(ctx, recFail.ID, now.Add(12*time.Second), "codec failed", now.Add(48*time.Hour))
	if err != nil {
		t.Fatalf("FailVoiceSessionRecording: %v", err)
	}
	if failed.Status != storage.RecordingStatusFailed || failed.LastError != "codec failed" || failed.EndedAt == nil {
		t.Fatalf("failed recording = %+v", failed)
	}
	if _, err := st.FailVoiceSessionRecording(ctx, recFail.ID, now.Add(13*time.Second), "again", now.Add(48*time.Hour)); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("double fail err = %v, want ErrNotFound", err)
	}
}

func TestRecording_TakeRecording(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs, err := st.CreateVoiceSession(ctx, campaignID)
	if err != nil {
		t.Fatalf("CreateVoiceSession: %v", err)
	}
	now := time.Now().UTC()
	rec, err := st.CreateVoiceSessionRecording(ctx, storage.VoiceSessionRecording{
		TenantID:       tenantID,
		CampaignID:     campaignID,
		VoiceSessionID: vs.ID,
		StartedAt:      now,
		ExpiresAt:      now.Add(24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateVoiceSessionRecording: %v", err)
	}
	k0 := fmt.Sprintf("t/%s/recording/%s/chunk-000000.ogg", tenantID, rec.ID)
	k1 := fmt.Sprintf("t/%s/recording/%s/chunk-000001.ogg", tenantID, rec.ID)
	if err := st.AppendRecordingChunk(ctx, storage.RecordingChunk{RecordingID: rec.ID, Seq: 0, BlobKey: k0, ByteOffset: 0, SizeBytes: 100}, 3, 500, nil); err != nil {
		t.Fatalf("AppendRecordingChunk 0: %v", err)
	}
	if err := st.AppendRecordingChunk(ctx, storage.RecordingChunk{RecordingID: rec.ID, Seq: 1, BlobKey: k1, ByteOffset: 100, SizeBytes: 200}, 6, 1000, nil); err != nil {
		t.Fatalf("AppendRecordingChunk 1: %v", err)
	}

	// Refuses active recording.
	if _, err := st.TakeRecording(ctx, tenantID, campaignID, rec.ID); !errors.Is(err, storage.ErrRecordingActive) {
		t.Fatalf("TakeRecording(active) err = %v, want ErrRecordingActive", err)
	}
	// Wrong tenant or campaign returns ErrNotFound.
	if _, err := st.TakeRecording(ctx, uuid.New(), campaignID, rec.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("TakeRecording(foreign tenant) err = %v, want ErrNotFound", err)
	}
	if _, err := st.TakeRecording(ctx, tenantID, uuid.New(), rec.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("TakeRecording(foreign campaign) err = %v, want ErrNotFound", err)
	}

	// Finalize then take: collects keys in seq order and deletes recording + chunks.
	if _, err := st.FinalizeVoiceSessionRecording(ctx, rec.ID, now.Add(time.Minute), 1000, nil, "", now.Add(24*time.Hour)); err != nil {
		t.Fatalf("FinalizeVoiceSessionRecording: %v", err)
	}
	keys, err := st.TakeRecording(ctx, tenantID, campaignID, rec.ID)
	if err != nil {
		t.Fatalf("TakeRecording: %v", err)
	}
	if !slices.Equal(keys, []string{k0, k1}) {
		t.Fatalf("TakeRecording keys = %v, want [%s %s]", keys, k0, k1)
	}
	if _, err := st.GetRecording(ctx, tenantID, rec.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("recording survived TakeRecording: %v", err)
	}
	if chunks, err := st.ListRecordingChunks(ctx, rec.ID); err != nil || len(chunks) != 0 {
		t.Fatalf("chunks survived TakeRecording: %v err=%v", chunks, err)
	}
}

func TestRecording_TakeExpiredRecordings(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs1, _ := st.CreateVoiceSession(ctx, campaignID)
	vs2, _ := st.CreateVoiceSession(ctx, campaignID)
	now := time.Now().UTC()

	// Expired ready recording with 2 chunks -> should be taken.
	expReady, err := st.CreateVoiceSessionRecording(ctx, storage.VoiceSessionRecording{
		TenantID: tenantID, CampaignID: campaignID, VoiceSessionID: vs1.ID,
		StartedAt: now.Add(-10 * 24 * time.Hour), ExpiresAt: now.Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("create expReady: %v", err)
	}
	k0 := fmt.Sprintf("t/%s/recording/%s/chunk-000000.ogg", tenantID, expReady.ID)
	k1 := fmt.Sprintf("t/%s/recording/%s/chunk-000001.ogg", tenantID, expReady.ID)
	_ = st.AppendRecordingChunk(ctx, storage.RecordingChunk{RecordingID: expReady.ID, Seq: 0, BlobKey: k0, ByteOffset: 0, SizeBytes: 50}, 2, 100, nil)
	_ = st.AppendRecordingChunk(ctx, storage.RecordingChunk{RecordingID: expReady.ID, Seq: 1, BlobKey: k1, ByteOffset: 50, SizeBytes: 50}, 4, 200, nil)
	_, _ = st.FinalizeVoiceSessionRecording(ctx, expReady.ID, now.Add(-9*24*time.Hour), 200, nil, "", now.Add(-time.Hour))

	// Expired failed recording -> should be taken.
	expFailed, err := st.CreateVoiceSessionRecording(ctx, storage.VoiceSessionRecording{
		TenantID: tenantID, CampaignID: campaignID, VoiceSessionID: vs1.ID,
		StartedAt: now.Add(-8 * 24 * time.Hour), ExpiresAt: now.Add(-2 * time.Hour),
	})
	if err != nil {
		t.Fatalf("create expFailed: %v", err)
	}
	_, _ = st.FailVoiceSessionRecording(ctx, expFailed.ID, now.Add(-8*24*time.Hour), "boom", now.Add(-2*time.Hour))

	// Future ready recording -> must stay.
	futureReady, err := st.CreateVoiceSessionRecording(ctx, storage.VoiceSessionRecording{
		TenantID: tenantID, CampaignID: campaignID, VoiceSessionID: vs1.ID,
		StartedAt: now.Add(-time.Hour), ExpiresAt: now.Add(6 * 24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("create futureReady: %v", err)
	}
	_, _ = st.FinalizeVoiceSessionRecording(ctx, futureReady.ID, now, 100, nil, "", now.Add(6*24*time.Hour))

	// Expired-timestamp but still active ('recording') row -> must stay (crash recovery handles it, not expiry purge).
	activePast, err := st.CreateVoiceSessionRecording(ctx, storage.VoiceSessionRecording{
		TenantID: tenantID, CampaignID: campaignID, VoiceSessionID: vs2.ID,
		StartedAt: now.Add(-24 * time.Hour), ExpiresAt: now.Add(-time.Minute),
	})
	if err != nil {
		t.Fatalf("create activePast: %v", err)
	}

	// Take with limit 1 first (oldest expires_at = expFailed).
	keys1, n1, err := st.TakeExpiredRecordings(ctx, now, 1)
	if err != nil {
		t.Fatalf("TakeExpiredRecordings(limit=1): %v", err)
	}
	if n1 != 1 || len(keys1) != 0 {
		t.Fatalf("TakeExpiredRecordings(limit=1) = (keys=%v, n=%d), want (empty, 1)", keys1, n1)
	}

	// Take remaining expired (expReady).
	keys2, n2, err := st.TakeExpiredRecordings(ctx, now, 100)
	if err != nil {
		t.Fatalf("TakeExpiredRecordings(limit=100): %v", err)
	}
	if n2 != 1 || !slices.Equal(keys2, []string{k0, k1}) {
		t.Fatalf("TakeExpiredRecordings(limit=100) = (keys=%v, n=%d), want ([%s %s], 1)", keys2, n2, k0, k1)
	}

	// Unexpired and still-active rows survived.
	if _, err := st.GetRecording(ctx, tenantID, futureReady.ID); err != nil {
		t.Errorf("futureReady missing: %v", err)
	}
	if _, err := st.GetRecording(ctx, tenantID, activePast.ID); err != nil {
		t.Errorf("activePast missing: %v", err)
	}
}

func TestRecording_ListOrphanedExistAndCampaignKeys(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vsRunning, err := st.CreateVoiceSession(ctx, campaignID)
	if err != nil {
		t.Fatalf("CreateVoiceSession(running): %v", err)
	}
	vsEnded, err := st.CreateVoiceSession(ctx, campaignID)
	if err != nil {
		t.Fatalf("CreateVoiceSession(ended): %v", err)
	}
	if _, err := st.CloseVoiceSession(ctx, vsEnded.ID, storage.VoiceSessionEnded, 0, nil); err != nil {
		t.Fatalf("CloseVoiceSession: %v", err)
	}

	now := time.Now().UTC()
	liveRec, err := st.CreateVoiceSessionRecording(ctx, storage.VoiceSessionRecording{
		TenantID: tenantID, CampaignID: campaignID, VoiceSessionID: vsRunning.ID,
		StartedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("create liveRec: %v", err)
	}
	orphanRec, err := st.CreateVoiceSessionRecording(ctx, storage.VoiceSessionRecording{
		TenantID: tenantID, CampaignID: campaignID, VoiceSessionID: vsEnded.ID,
		StartedAt: now.Add(-time.Minute), ExpiresAt: now.Add(24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("create orphanRec: %v", err)
	}

	kLive := fmt.Sprintf("t/%s/recording/%s/chunk-000000.ogg", tenantID, liveRec.ID)
	kOrphan := fmt.Sprintf("t/%s/recording/%s/chunk-000000.ogg", tenantID, orphanRec.ID)
	_ = st.AppendRecordingChunk(ctx, storage.RecordingChunk{RecordingID: liveRec.ID, Seq: 0, BlobKey: kLive, ByteOffset: 0, SizeBytes: 10}, 2, 100, nil)
	_ = st.AppendRecordingChunk(ctx, storage.RecordingChunk{RecordingID: orphanRec.ID, Seq: 0, BlobKey: kOrphan, ByteOffset: 0, SizeBytes: 20}, 2, 200, nil)

	// ListOrphanedActiveRecordings returns only orphanRec with SessionEndedAt populated.
	orphans, err := st.ListOrphanedActiveRecordings(ctx)
	if err != nil {
		t.Fatalf("ListOrphanedActiveRecordings: %v", err)
	}
	if len(orphans) != 1 || orphans[0].Recording.ID != orphanRec.ID || orphans[0].SessionEndedAt == nil {
		t.Fatalf("ListOrphanedActiveRecordings = %+v, want [orphanRec with SessionEndedAt]", orphans)
	}

	// RecordingsExist anti-join.
	absentID := uuid.New()
	present, err := st.RecordingsExist(ctx, []uuid.UUID{liveRec.ID, orphanRec.ID, absentID})
	if err != nil {
		t.Fatalf("RecordingsExist: %v", err)
	}
	if !present[liveRec.ID] || !present[orphanRec.ID] || present[absentID] {
		t.Fatalf("RecordingsExist = %v", present)
	}
	if empty, err := st.RecordingsExist(ctx, nil); err != nil || len(empty) != 0 {
		t.Fatalf("RecordingsExist(nil) = (%v, %v), want empty", empty, err)
	}

	// ListCampaignRecordingChunkKeys returns keys from all recordings in the campaign.
	campKeys, err := st.ListCampaignRecordingChunkKeys(ctx, campaignID)
	if err != nil {
		t.Fatalf("ListCampaignRecordingChunkKeys: %v", err)
	}
	slices.Sort(campKeys)
	wantKeys := []string{kLive, kOrphan}
	slices.Sort(wantKeys)
	if !slices.Equal(campKeys, wantKeys) {
		t.Fatalf("ListCampaignRecordingChunkKeys = %v, want %v", campKeys, wantKeys)
	}
}

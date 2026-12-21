//go:build integration

package storage_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestMigration00077_JobDecoupleAndPrune pins migration 00077 (#827):
//   - adds voice_sessions.candidates_purged_at,
//     highlight.image_enrichment_status / image_enriched_at,
//     highlight.sound_enrichment_status / sound_enriched_at,
//     and job_terminal_updated_idx;
//   - backfills all three markers from existing rows and 'done' jobs;
//   - verifies all three boot-reconciliation queries remain accurate AFTER all
//     'done' and 'dead' job rows are pruned;
//   - verifies Down drops the columns and index cleanly while preserving rows,
//     and re-Up succeeds.
func TestMigration00077_JobDecoupleAndPrune(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	pool := openPool(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 76); err != nil {
		t.Fatalf("migrate up to 00076: %v", err)
	}

	tenantID, err := st.CreateTenant(ctx, "Job Retention Co")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	campaignID, err := st.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: tenantID, Name: "Retention Campaign", System: "dnd5e", Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	endedAt := now.Add(-10 * 24 * time.Hour)

	insertVS := func(id uuid.UUID) {
		t.Helper()
		if _, err := pool.Exec(ctx,
			`INSERT INTO voice_sessions (id, campaign_id, started_at, ended_at, status)
			 VALUES ($1, $2, $3, $4, 'ended')`,
			id, campaignID, endedAt.Add(-time.Hour), endedAt); err != nil {
			t.Fatalf("insert voice_session %s: %v", id, err)
		}
	}
	insertJob := func(kind, status string, payload any, createdAt, updatedAt time.Time) {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal job payload: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO job (kind, payload, status, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5)`,
			kind, raw, status, createdAt, updatedAt); err != nil {
			t.Fatalf("insert job %s/%s: %v", kind, status, err)
		}
	}
	insertHL := func(id, vsID uuid.UUID, status, imgKey, soundKind string, soundReqAt *time.Time, soundKey string) {
		t.Helper()
		var promotedAt *time.Time
		if status == storage.HighlightPromoted {
			t0 := now.Add(-5 * 24 * time.Hour)
			promotedAt = &t0
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO highlight
			   (id, tenant_id, voice_session_id, campaign_id, status,
			    starts_at, ends_at, score, excerpt, reason, speaker_ids,
			    clip_key, image_key, sound_kind, sound_requested_at, sound_key, promoted_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,9,'ex','why','{}',$8,$9,$10,$11,$12,$13)`,
			id, tenantID, vsID, campaignID, status,
			endedAt.Add(-10*time.Minute), endedAt.Add(-9*time.Minute),
			"t/"+tenantID.String()+"/highlight/"+id.String()+"/clip.wav",
			imgKey, soundKind, soundReqAt, soundKey, promotedAt); err != nil {
			t.Fatalf("insert highlight %s: %v", id, err)
		}
	}

	// 1. Voice Sessions for candidate purge backfill:
	vsPurged := uuid.New()
	vsUnpurged := uuid.New()
	vsDeadPurge := uuid.New()
	insertVS(vsPurged)
	insertVS(vsUnpurged)
	insertVS(vsDeadPurge)

	// Give each session a candidate row so ListSessionsNeedingCandidatePurge
	// exercises candidates_purged_at directly (even if a candidate lingered).
	insertHL(uuid.New(), vsPurged, storage.HighlightCandidate, "", "", nil, "")
	insertHL(uuid.New(), vsUnpurged, storage.HighlightCandidate, "", "", nil, "")
	insertHL(uuid.New(), vsDeadPurge, storage.HighlightCandidate, "", "", nil, "")

	purgeDoneAt := now.Add(-40 * 24 * time.Hour)
	insertJob(highlight.JobKindPurgeCandidates, "done",
		map[string]string{"voice_session_id": vsPurged.String()}, purgeDoneAt, purgeDoneAt)
	insertJob(highlight.JobKindPurgeCandidates, "dead",
		map[string]string{"voice_session_id": vsDeadPurge.String()}, purgeDoneAt, purgeDoneAt)

	// 2. Promoted Highlights for image & sound backfill:
	hlVS := uuid.New()
	insertVS(hlVS)

	// Image cases:
	hlImgDone := uuid.New()
	hlImgSkipped := uuid.New()
	hlImgDead := uuid.New()
	hlImgPending := uuid.New()
	insertHL(hlImgDone, hlVS, storage.HighlightPromoted, "t/"+tenantID.String()+"/highlight/"+hlImgDone.String()+"/image", "", nil, "")
	insertHL(hlImgSkipped, hlVS, storage.HighlightPromoted, "", "", nil, "")
	insertHL(hlImgDead, hlVS, storage.HighlightPromoted, "", "", nil, "")
	insertHL(hlImgPending, hlVS, storage.HighlightPromoted, "", "", nil, "")

	imgDoneAt := now.Add(-35 * 24 * time.Hour)
	insertJob(highlight.JobKindEnrichImage, "done",
		map[string]string{"highlight_id": hlImgSkipped.String(), "tenant_id": tenantID.String()}, imgDoneAt, imgDoneAt)
	insertJob(highlight.JobKindEnrichImage, "dead",
		map[string]string{"highlight_id": hlImgDead.String(), "tenant_id": tenantID.String()}, imgDoneAt, imgDoneAt)

	// Sound cases:
	sndReqOld := now.Add(-40 * 24 * time.Hour)
	sndReqNew := now.Add(-2 * 24 * time.Hour)

	hlSndDone := uuid.New()
	hlSndSkipped := uuid.New()
	hlSndStaleDone := uuid.New() // done job older than sound_requested_at -> stays pending
	hlSndWrongKind := uuid.New() // done sting job, current sound_kind=music -> stays pending

	insertHL(hlSndDone, hlVS, storage.HighlightPromoted, "img1", storage.SoundKindSting, &sndReqOld, "snd1")
	insertHL(hlSndSkipped, hlVS, storage.HighlightPromoted, "img2", storage.SoundKindSting, &sndReqOld, "")
	insertHL(hlSndStaleDone, hlVS, storage.HighlightPromoted, "img3", storage.SoundKindSting, &sndReqNew, "")
	insertHL(hlSndWrongKind, hlVS, storage.HighlightPromoted, "img4", storage.SoundKindMusic, &sndReqOld, "")

	sndDoneAt := sndReqOld.Add(time.Minute)
	insertJob(highlight.JobKindEnrichSound, "done",
		map[string]string{"highlight_id": hlSndSkipped.String(), "tenant_id": tenantID.String(), "kind": storage.SoundKindSting},
		sndDoneAt, sndDoneAt)
	insertJob(highlight.JobKindEnrichSound, "done",
		map[string]string{"highlight_id": hlSndStaleDone.String(), "tenant_id": tenantID.String(), "kind": storage.SoundKindSting},
		sndDoneAt, sndDoneAt)
	insertJob(highlight.JobKindEnrichSound, "done",
		map[string]string{"highlight_id": hlSndWrongKind.String(), "tenant_id": tenantID.String(), "kind": storage.SoundKindSting},
		sndDoneAt, sndDoneAt)

	// Apply migration 00077.
	if _, err := provider.UpTo(ctx, 77); err != nil {
		t.Fatalf("apply 00077: %v", err)
	}

	// Verify voice_sessions.candidates_purged_at backfill.
	gotPurgedVS, err := st.GetVoiceSession(ctx, vsPurged)
	if err != nil {
		t.Fatalf("GetVoiceSession(vsPurged): %v", err)
	}
	if gotPurgedVS.CandidatesPurgedAt == nil {
		t.Fatal("vsPurged.CandidatesPurgedAt = nil after backfill, want stamped")
	}
	gotUnpurgedVS, err := st.GetVoiceSession(ctx, vsUnpurged)
	if err != nil {
		t.Fatalf("GetVoiceSession(vsUnpurged): %v", err)
	}
	if gotUnpurgedVS.CandidatesPurgedAt != nil {
		t.Errorf("vsUnpurged.CandidatesPurgedAt = %v, want nil", gotUnpurgedVS.CandidatesPurgedAt)
	}
	gotDeadVS, err := st.GetVoiceSession(ctx, vsDeadPurge)
	if err != nil {
		t.Fatalf("GetVoiceSession(vsDeadPurge): %v", err)
	}
	if gotDeadVS.CandidatesPurgedAt != nil {
		t.Errorf("vsDeadPurge.CandidatesPurgedAt = %v, want nil (dead job is not purged)", gotDeadVS.CandidatesPurgedAt)
	}

	// Verify highlight enrichment backfill statuses.
	checkHL := func(id uuid.UUID, wantImg, wantSnd string, wantImgAt, wantSndAt bool) {
		t.Helper()
		h, err := st.GetHighlight(ctx, tenantID, id)
		if err != nil {
			t.Fatalf("GetHighlight(%s): %v", id, err)
		}
		if h.ImageEnrichmentStatus != wantImg {
			t.Errorf("highlight %s image_enrichment_status = %q, want %q", id, h.ImageEnrichmentStatus, wantImg)
		}
		if (h.ImageEnrichedAt != nil) != wantImgAt {
			t.Errorf("highlight %s image_enriched_at present = %v, want %v", id, h.ImageEnrichedAt != nil, wantImgAt)
		}
		if h.SoundEnrichmentStatus != wantSnd {
			t.Errorf("highlight %s sound_enrichment_status = %q, want %q", id, h.SoundEnrichmentStatus, wantSnd)
		}
		if (h.SoundEnrichedAt != nil) != wantSndAt {
			t.Errorf("highlight %s sound_enriched_at present = %v, want %v", id, h.SoundEnrichedAt != nil, wantSndAt)
		}
	}
	checkHL(hlImgDone, storage.EnrichmentDone, storage.EnrichmentPending, true, false)
	checkHL(hlImgSkipped, storage.EnrichmentSkipped, storage.EnrichmentPending, true, false)
	checkHL(hlImgDead, storage.EnrichmentPending, storage.EnrichmentPending, false, false)
	checkHL(hlImgPending, storage.EnrichmentPending, storage.EnrichmentPending, false, false)
	checkHL(hlSndDone, storage.EnrichmentDone, storage.EnrichmentDone, true, true)
	checkHL(hlSndSkipped, storage.EnrichmentDone, storage.EnrichmentSkipped, true, true)
	checkHL(hlSndStaleDone, storage.EnrichmentDone, storage.EnrichmentPending, true, false)
	checkHL(hlSndWrongKind, storage.EnrichmentDone, storage.EnrichmentPending, true, false)

	// Now PRUNE EVERY terminal job row (>30d old) and verify all three boot
	// reconciliation queries stay completely accurate with ZERO done/dead rows left!
	pruned, err := st.PruneTerminalJobsBefore(ctx, now.Add(-30*24*time.Hour))
	if err != nil {
		t.Fatalf("PruneTerminalJobsBefore: %v", err)
	}
	if pruned != 7 {
		t.Fatalf("PruneTerminalJobsBefore deleted %d rows, want 7 (all seeded done/dead jobs)", pruned)
	}

	// (1) Candidate purge sweep: vsPurged excluded; vsUnpurged and vsDeadPurge included.
	purgeTargets, err := st.ListSessionsNeedingCandidatePurge(ctx, highlight.JobKindPurgeCandidates)
	if err != nil {
		t.Fatalf("ListSessionsNeedingCandidatePurge: %v", err)
	}
	purgeSet := map[uuid.UUID]bool{}
	for _, c := range purgeTargets {
		purgeSet[c.VoiceSessionID] = true
	}
	if len(purgeSet) != 2 || purgeSet[vsPurged] || !purgeSet[vsUnpurged] || !purgeSet[vsDeadPurge] {
		t.Fatalf("ListSessionsNeedingCandidatePurge after job prune = %+v, want {vsUnpurged, vsDeadPurge}", purgeTargets)
	}

	// (2) Image enrichment sweep: hlImgDone & hlImgSkipped excluded; hlImgPending & hlImgDead included.
	imgTargets, err := st.ListPromotedHighlightsNeedingEnrichment(ctx, highlight.JobKindEnrichImage)
	if err != nil {
		t.Fatalf("ListPromotedHighlightsNeedingEnrichment: %v", err)
	}
	imgSet := map[uuid.UUID]bool{}
	for _, tgt := range imgTargets {
		imgSet[tgt.HighlightID] = true
	}
	if len(imgSet) != 2 || imgSet[hlImgDone] || imgSet[hlImgSkipped] || !imgSet[hlImgPending] || !imgSet[hlImgDead] {
		t.Fatalf("ListPromotedHighlightsNeedingEnrichment after job prune = %+v, want {hlImgPending, hlImgDead}", imgTargets)
	}

	// (3) Sound enrichment sweep: hlSndDone & hlSndSkipped excluded; hlSndStaleDone & hlSndWrongKind included.
	sndTargets, err := st.ListPromotedHighlightsNeedingSoundEnrichment(ctx, highlight.JobKindEnrichSound)
	if err != nil {
		t.Fatalf("ListPromotedHighlightsNeedingSoundEnrichment: %v", err)
	}
	sndSet := map[uuid.UUID]bool{}
	for _, tgt := range sndTargets {
		sndSet[tgt.HighlightID] = true
	}
	if len(sndSet) != 2 || sndSet[hlSndDone] || sndSet[hlSndSkipped] || !sndSet[hlSndStaleDone] || !sndSet[hlSndWrongKind] {
		t.Fatalf("ListPromotedHighlightsNeedingSoundEnrichment after job prune = %+v, want {hlSndStaleDone, hlSndWrongKind}", sndTargets)
	}

	// Down drops columns + index cleanly without losing rows; re-Up succeeds.
	if _, err := provider.DownTo(ctx, 76); err != nil {
		t.Fatalf("migrate down to 00076: %v", err)
	}
	var hlCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM highlight`).Scan(&hlCount); err != nil {
		t.Fatalf("count highlights after down: %v", err)
	}
	if hlCount != 11 {
		t.Errorf("highlight count after down = %d, want 11 (rows preserved)", hlCount)
	}
	if _, err := provider.UpTo(ctx, 77); err != nil {
		t.Fatalf("re-apply 00077: %v", err)
	}
}

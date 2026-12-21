//go:build integration

package storage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// seedHighlight creates a candidate highlight row for the given session and
// returns its id + clip key.
func seedHighlight(t *testing.T, st *storage.Store, tenantID, sessionID, campaignID uuid.UUID, status string) (uuid.UUID, string) {
	t.Helper()
	id := uuid.New()
	key := "t/" + tenantID.String() + "/highlight/" + id.String() + "/clip.wav"
	h := storage.Highlight{
		ID:              id,
		TenantID:        tenantID,
		VoiceSessionID:  sessionID,
		CampaignID:      campaignID,
		Status:          status,
		StartsAt:        time.Now().Add(-15 * time.Second),
		EndsAt:          time.Now().Add(5 * time.Second),
		Score:           9.0,
		Excerpt:         "natural 20 against the dragon",
		Reason:          "critical hit",
		SpeakerIDs:      []string{"111", "222"},
		ClipKey:         key,
		ClipContentType: "audio/wav",
		ClipSizeBytes:   4444,
	}
	if err := st.CreateHighlight(context.Background(), h); err != nil {
		t.Fatalf("create highlight: %v", err)
	}
	return id, key
}

func TestHighlight_CreateGetList_TenantScoped(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs, err := st.CreateVoiceSession(ctx, campaignID)
	if err != nil {
		t.Fatalf("create voice session: %v", err)
	}

	id, key := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightCandidate)

	got, err := st.GetHighlight(ctx, tenantID, id)
	if err != nil {
		t.Fatalf("get highlight: %v", err)
	}
	if got.Status != storage.HighlightCandidate || got.ClipKey != key {
		t.Fatalf("round-trip mismatch: status=%q key=%q", got.Status, got.ClipKey)
	}
	if len(got.SpeakerIDs) != 2 || got.Excerpt != "natural 20 against the dragon" {
		t.Fatalf("field mismatch: %+v", got)
	}
	if got.PromotedAt != nil {
		t.Fatalf("candidate should have nil promoted_at, got %v", got.PromotedAt)
	}

	// Foreign tenant reads as absent.
	if _, err := st.GetHighlight(ctx, uuid.New(), id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("foreign tenant get: want ErrNotFound, got %v", err)
	}

	list, err := st.ListHighlights(ctx, tenantID, vs.ID)
	if err != nil {
		t.Fatalf("list highlights: %v", err)
	}
	if len(list) != 1 || list[0].ID != id {
		t.Fatalf("list mismatch: %+v", list)
	}
	// Foreign tenant lists empty.
	if l, err := st.ListHighlights(ctx, uuid.New(), vs.ID); err != nil || len(l) != 0 {
		t.Fatalf("foreign tenant list: want empty, got %v err=%v", l, err)
	}
}

func TestHighlight_Promote_Idempotent(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs, _ := st.CreateVoiceSession(ctx, campaignID)
	id, _ := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightCandidate)

	promoted, err := st.PromoteHighlight(ctx, tenantID, id)
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if promoted.Status != storage.HighlightPromoted || promoted.PromotedAt == nil {
		t.Fatalf("promote did not flip status/stamp: %+v", promoted)
	}
	firstStamp := *promoted.PromotedAt

	// Double-promote keeps the original stamp (idempotent).
	again, err := st.PromoteHighlight(ctx, tenantID, id)
	if err != nil {
		t.Fatalf("re-promote: %v", err)
	}
	if !again.PromotedAt.Equal(firstStamp) {
		t.Fatalf("re-promote changed the stamp: %v != %v", again.PromotedAt, firstStamp)
	}

	// Missing id is ErrNotFound.
	if _, err := st.PromoteHighlight(ctx, tenantID, uuid.New()); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("promote missing: want ErrNotFound, got %v", err)
	}
}

func TestHighlight_Delete_ReturnsClipKey(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs, _ := st.CreateVoiceSession(ctx, campaignID)
	id, key := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightCandidate)

	gotKey, err := st.DeleteHighlight(ctx, tenantID, id)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if gotKey != key {
		t.Fatalf("delete returned key %q, want %q", gotKey, key)
	}
	if _, err := st.GetHighlight(ctx, tenantID, id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("get after delete: want ErrNotFound, got %v", err)
	}
	// Double-delete is ErrNotFound.
	if _, err := st.DeleteHighlight(ctx, tenantID, id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("double delete: want ErrNotFound, got %v", err)
	}
}

func TestHighlight_SetImage(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs, _ := st.CreateVoiceSession(ctx, campaignID)
	id, _ := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightPromoted)

	// Freshly created row has no image.
	before, err := st.GetHighlight(ctx, tenantID, id)
	if err != nil {
		t.Fatalf("get before: %v", err)
	}
	if before.ImageKey != "" || before.ImageContentType != "" || before.ImageSizeBytes != 0 {
		t.Fatalf("want empty image on fresh row, got %q/%q/%d", before.ImageKey, before.ImageContentType, before.ImageSizeBytes)
	}

	imgKey := "t/" + tenantID.String() + "/highlight/" + id.String() + "/image"
	if err := st.SetHighlightImage(ctx, id, imgKey, "image/png", 9001); err != nil {
		t.Fatalf("set image: %v", err)
	}
	after, err := st.GetHighlight(ctx, tenantID, id)
	if err != nil {
		t.Fatalf("get after: %v", err)
	}
	if after.ImageKey != imgKey || after.ImageContentType != "image/png" || after.ImageSizeBytes != 9001 {
		t.Fatalf("image not persisted: %q/%q/%d", after.ImageKey, after.ImageContentType, after.ImageSizeBytes)
	}
}

func TestHighlight_SetImage_NotFound(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	if err := st.SetHighlightImage(ctx, uuid.New(), "t/x/highlight/y/image", "image/png", 1); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("set image on missing row: want ErrNotFound, got %v", err)
	}
}

func TestHighlight_CampaignClipKeySweep_IncludesImages(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs, _ := st.CreateVoiceSession(ctx, campaignID)
	id1, clip1 := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightPromoted)
	_, clip2 := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightCandidate)

	// Only the first highlight is enriched with an image.
	imgKey := "t/" + tenantID.String() + "/highlight/" + id1.String() + "/image"
	if err := st.SetHighlightImage(ctx, id1, imgKey, "image/png", 42); err != nil {
		t.Fatalf("set image: %v", err)
	}

	keys, err := st.ListCampaignHighlightClipKeys(ctx, campaignID)
	if err != nil {
		t.Fatalf("list campaign keys: %v", err)
	}
	set := map[string]bool{}
	for _, k := range keys {
		set[k] = true
	}
	// Both clips PLUS the one image key; the unenriched row contributes no image.
	if !set[clip1] || !set[clip2] || !set[imgKey] || len(keys) != 3 {
		t.Fatalf("campaign sweep keys mismatch: %v", keys)
	}
}

func TestHighlight_SessionCandidateSweep(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs, _ := st.CreateVoiceSession(ctx, campaignID)
	candID, candKey := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightCandidate)
	promID, _ := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightPromoted)

	keys, n, err := st.TakeSessionCandidates(ctx, vs.ID)
	if err != nil {
		t.Fatalf("take candidates: %v", err)
	}
	if n != 1 || len(keys) != 1 || keys[0] != candKey {
		t.Fatalf("took %d rows with keys %v; want 1 row and [%s]", n, keys, candKey)
	}
	// Candidate gone, promoted untouched.
	if _, err := st.GetHighlight(ctx, tenantID, candID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("candidate should be purged, got %v", err)
	}
	if _, err := st.GetHighlight(ctx, tenantID, promID); err != nil {
		t.Fatalf("promoted should survive: %v", err)
	}
	// Idempotent.
	if keys, n, err := st.TakeSessionCandidates(ctx, vs.ID); err != nil || n != 0 || len(keys) != 0 {
		t.Fatalf("second sweep: want nothing, got %d rows, keys %v, err %v", n, keys, err)
	}
}

// TestHighlight_PurgeNeverReturnsTheClipOfAPromotedHighlight (A12): the purge
// hands back blob keys ONLY for rows it actually removed. A candidate the GM
// promoted first keeps its row and its clip key stays out of the purge's list,
// so the purge cannot drop the audio of a kept Highlight; a promote that loses
// the race finds the row gone instead of keeping a Highlight with a dead clip.
func TestHighlight_PurgeNeverReturnsTheClipOfAPromotedHighlight(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs, _ := st.CreateVoiceSession(ctx, campaignID)
	keptID, keptKey := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightCandidate)
	goneID, goneKey := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightCandidate)

	// The GM keeps one just before the purge runs.
	if _, err := st.PromoteHighlight(ctx, tenantID, keptID); err != nil {
		t.Fatalf("promote: %v", err)
	}
	keys, n, err := st.TakeSessionCandidates(ctx, vs.ID)
	if err != nil {
		t.Fatalf("take candidates: %v", err)
	}
	if n != 1 || len(keys) != 1 || keys[0] != goneKey {
		t.Fatalf("took %d rows with keys %v; want only the unpromoted candidate's [%s]", n, keys, goneKey)
	}
	for _, k := range keys {
		if k == keptKey {
			t.Fatal("the purge returned the clip key of a promoted highlight")
		}
	}
	// ...and the one that lost the race is gone, row and all.
	if _, err := st.PromoteHighlight(ctx, tenantID, goneID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("promote after the purge = %v, want ErrNotFound", err)
	}
}

// TestHighlight_ListSessionsNeedingCandidatePurge is the boot-backstop query
// (#308, ADR-0051): an ENDED session with candidates and NO live purge job is
// listed; a session that already has a pending purge job is NOT; a still-RUNNING
// session is NOT; a session whose only highlights are promoted is NOT.
func TestHighlight_ListSessionsNeedingCandidatePurge(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	const purgeKind = "highlight.purge_candidates"

	// Orphan: ended, has a candidate, no purge job → must be listed.
	orphan, _ := st.CreateVoiceSession(ctx, campaignID)
	seedHighlight(t, st, tenantID, orphan.ID, campaignID, storage.HighlightCandidate)
	if _, err := st.CloseVoiceSession(ctx, orphan.ID, storage.VoiceSessionEnded, 0, nil); err != nil {
		t.Fatalf("end orphan: %v", err)
	}

	// Already scheduled: ended, has a candidate, but a pending purge job exists → NOT listed.
	scheduled, _ := st.CreateVoiceSession(ctx, campaignID)
	seedHighlight(t, st, tenantID, scheduled.ID, campaignID, storage.HighlightCandidate)
	if _, err := st.CloseVoiceSession(ctx, scheduled.ID, storage.VoiceSessionEnded, 0, nil); err != nil {
		t.Fatalf("end scheduled: %v", err)
	}
	payload := []byte(`{"voice_session_id":"` + scheduled.ID.String() + `"}`)
	if _, err := st.EnqueueJob(ctx, purgeKind, payload, 0); err != nil {
		t.Fatalf("enqueue existing purge: %v", err)
	}

	// Running: has a candidate but not ended → NOT listed (Finalize will schedule it).
	running, _ := st.CreateVoiceSession(ctx, campaignID)
	seedHighlight(t, st, tenantID, running.ID, campaignID, storage.HighlightCandidate)

	// Promoted-only: ended but its only highlight is promoted (kept) → NOT listed.
	promotedOnly, _ := st.CreateVoiceSession(ctx, campaignID)
	seedHighlight(t, st, tenantID, promotedOnly.ID, campaignID, storage.HighlightPromoted)
	if _, err := st.CloseVoiceSession(ctx, promotedOnly.ID, storage.VoiceSessionEnded, 0, nil); err != nil {
		t.Fatalf("end promotedOnly: %v", err)
	}

	// Already purged via TakeSessionCandidates: voice_sessions.candidates_purged_at
	// is stamped durably (#827) so even with zero 'done' job rows it is NOT listed.
	purgedVS, _ := st.CreateVoiceSession(ctx, campaignID)
	seedHighlight(t, st, tenantID, purgedVS.ID, campaignID, storage.HighlightCandidate)
	if _, err := st.CloseVoiceSession(ctx, purgedVS.ID, storage.VoiceSessionEnded, 0, nil); err != nil {
		t.Fatalf("end purgedVS: %v", err)
	}
	if _, rows, err := st.TakeSessionCandidates(ctx, purgedVS.ID); err != nil || rows != 1 {
		t.Fatalf("TakeSessionCandidates(purgedVS) = (%d, %v), want (1, nil)", rows, err)
	}
	if vsRow, err := st.GetVoiceSession(ctx, purgedVS.ID); err != nil || vsRow.CandidatesPurgedAt == nil {
		t.Fatalf("purgedVS.CandidatesPurgedAt = %v (err=%v), want stamped", vsRow.CandidatesPurgedAt, err)
	}

	got, err := st.ListSessionsNeedingCandidatePurge(ctx, purgeKind)
	if err != nil {
		t.Fatalf("list sessions needing purge: %v", err)
	}
	if len(got) != 1 || got[0].VoiceSessionID != orphan.ID {
		t.Fatalf("want only the orphan session %s, got %+v", orphan.ID, got)
	}
	// ended_at is returned so the boot sweep anchors the 7-day horizon at session end.
	if got[0].EndedAt.IsZero() {
		t.Fatalf("orphan candidate carries no ended_at: %+v", got[0])
	}
}

func TestHighlight_CampaignClipKeySweep(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs, _ := st.CreateVoiceSession(ctx, campaignID)
	_, k1 := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightCandidate)
	_, k2 := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightPromoted)

	keys, err := st.ListCampaignHighlightClipKeys(ctx, campaignID)
	if err != nil {
		t.Fatalf("list campaign keys: %v", err)
	}
	// Both candidate AND promoted (a campaign delete takes them all).
	set := map[string]bool{}
	for _, k := range keys {
		set[k] = true
	}
	if !set[k1] || !set[k2] || len(keys) != 2 {
		t.Fatalf("campaign clip keys mismatch: %v", keys)
	}
}

// TestHighlight_TakeSpeakerCandidates pins ADR-0051 amendment (#694):
// revoking a Speaker's Rollover Tape consent deletes ONLY still-unpromoted
// candidates containing that Speaker in that Campaign, returns all their
// non-empty blob keys, and leaves promoted Highlights and other Speakers'
// candidates untouched.
func TestHighlight_TakeSpeakerCandidates(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs, err := st.CreateVoiceSession(ctx, campaignID)
	if err != nil {
		t.Fatalf("CreateVoiceSession: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	mk := func(status string, speakers []string) (uuid.UUID, string) {
		id := uuid.New()
		clipKey := "t/" + tenantID.String() + "/highlight/" + id.String() + "/clip.wav"
		if err := st.CreateHighlight(ctx, storage.Highlight{
			ID:              id,
			TenantID:        tenantID,
			VoiceSessionID:  vs.ID,
			CampaignID:      campaignID,
			Status:          status,
			StartsAt:        now.Add(-10 * time.Second),
			EndsAt:          now,
			Score:           8.5,
			Excerpt:         "test",
			Reason:          "test",
			SpeakerIDs:      speakers,
			ClipKey:         clipKey,
			ClipContentType: "audio/wav",
			ClipSizeBytes:   128,
		}); err != nil {
			t.Fatalf("CreateHighlight: %v", err)
		}
		return id, clipKey
	}

	candAlice, keyCandAlice := mk(storage.HighlightCandidate, []string{"alice", "bob"})
	candBobOnly, _ := mk(storage.HighlightCandidate, []string{"bob"})
	promotedAlice, _ := mk(storage.HighlightPromoted, []string{"alice"})

	keys, deleted, err := st.TakeSpeakerCandidates(ctx, campaignID, "alice")
	if err != nil {
		t.Fatalf("TakeSpeakerCandidates: %v", err)
	}
	if deleted != 1 || len(keys) != 1 || keys[0] != keyCandAlice {
		t.Fatalf("TakeSpeakerCandidates = (deleted=%d, keys=%v), want (1, [%s])", deleted, keys, keyCandAlice)
	}

	// candAlice is gone; candBobOnly and promotedAlice both survive.
	if _, err := st.GetHighlight(ctx, tenantID, candAlice); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("candAlice should be deleted, got err=%v", err)
	}
	if _, err := st.GetHighlight(ctx, tenantID, candBobOnly); err != nil {
		t.Errorf("candBobOnly should survive, got err=%v", err)
	}
	if _, err := st.GetHighlight(ctx, tenantID, promotedAlice); err != nil {
		t.Errorf("promotedAlice should survive, got err=%v", err)
	}
}

// TestHighlight_ResetImageEnrichmentForRetry pins review blocker #1 (#694,
// #406) against real Postgres: the single conditional UPDATE resets ONLY a
// promoted, imageless row whose enrichment settled as 'failed'/'skipped' and
// clears its stale claim. A 'pending' row (a live job may hold the claim) is
// untouched — its claim survives — and a second reset on the now-'pending' row
// matches nothing (double-click safety).
func TestHighlight_ResetImageEnrichmentForRetry(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	vs, err := st.CreateVoiceSession(ctx, campaignID)
	if err != nil {
		t.Fatalf("CreateVoiceSession: %v", err)
	}
	failedID, _ := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightPromoted)
	pendingID, _ := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightPromoted)
	candID, _ := seedHighlight(t, st, tenantID, vs.ID, campaignID, storage.HighlightCandidate)

	if err := st.MarkHighlightImageEnrichment(ctx, failedID, storage.EnrichmentFailed); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	if err := st.MarkHighlightImageEnrichment(ctx, candID, storage.EnrichmentFailed); err != nil {
		t.Fatalf("mark cand failed: %v", err)
	}
	// Both promoted rows carry a claim. The 'pending' one is a live worker's
	// claim, taken through the real claim path. The 'failed' one is a STALE claim
	// left by a worker that crashed before releasing — TryClaimHighlightEnrich
	// (correctly, #827) refuses to claim a non-pending row, so that crash state
	// is seeded directly.
	if ok, err := st.TryClaimHighlightEnrich(ctx, pendingID, time.Hour); err != nil || !ok {
		t.Fatalf("seed live claim on pending row = (%v, %v), want (true, nil)", ok, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE highlight SET image_enrich_claimed_at = now() WHERE id = $1`, failedID); err != nil {
		t.Fatalf("seed stale claim on failed row: %v", err)
	}
	claimed := func(id uuid.UUID) bool {
		var at *time.Time
		if err := pool.QueryRow(ctx, `SELECT image_enrich_claimed_at FROM highlight WHERE id = $1`, id).Scan(&at); err != nil {
			t.Fatalf("read claim: %v", err)
		}
		return at != nil
	}

	// Settled failure: reset succeeds, status pending, claim cleared.
	h, err := st.ResetHighlightImageEnrichmentForRetry(ctx, tenantID, failedID)
	if err != nil {
		t.Fatalf("reset failed row: %v", err)
	}
	if h.ImageEnrichmentStatus != storage.EnrichmentPending || h.ImageEnrichedAt != nil {
		t.Fatalf("reset row = (status=%q, enrichedAt=%v), want (pending, nil)", h.ImageEnrichmentStatus, h.ImageEnrichedAt)
	}
	if claimed(failedID) {
		t.Fatal("reset did not clear the stale claim")
	}

	// Double click: the row is now 'pending', so a second reset matches nothing.
	if _, err := st.ResetHighlightImageEnrichmentForRetry(ctx, tenantID, failedID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("second reset err = %v, want ErrNotFound", err)
	}

	// In-flight 'pending' row: refused AND its live claim survives.
	if _, err := st.ResetHighlightImageEnrichmentForRetry(ctx, tenantID, pendingID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("reset pending row err = %v, want ErrNotFound", err)
	}
	if !claimed(pendingID) {
		t.Fatal("a refused reset wiped a live worker's claim")
	}

	// A candidate (not promoted) and a foreign tenant never match.
	if _, err := st.ResetHighlightImageEnrichmentForRetry(ctx, tenantID, candID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("reset candidate err = %v, want ErrNotFound", err)
	}
	if _, err := st.ResetHighlightImageEnrichmentForRetry(ctx, uuid.New(), failedID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("reset foreign tenant err = %v, want ErrNotFound", err)
	}
}

package recording

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

const (
	purgeLoopInterval    = 1 * time.Hour
	orphanSweepInterval  = 6 * time.Hour
	purgeBlobDropTimeout = 30 * time.Second
	purgeBatchLimit      = 100
	purgeMaxBatches      = 50
	orphanSweepGrace     = 10 * time.Minute
)

// ReconcileStore is the storage surface [ReconcileOrphanedRecordings] requires.
type ReconcileStore interface {
	ListOrphanedActiveRecordings(ctx context.Context) ([]storage.OrphanedActiveRecording, error)
	ListRecordingChunks(ctx context.Context, recordingID uuid.UUID) ([]storage.RecordingChunk, error)
	AppendRecordingChunk(ctx context.Context, c storage.RecordingChunk, nextPageSeq int, durationMs int64, speakerIDs []string) error
	FinalizeVoiceSessionRecording(ctx context.Context, id uuid.UUID, endedAt time.Time, durationMs int64, speakerIDs []string, lastError string, expiresAt time.Time) (storage.VoiceSessionRecording, error)
	FailVoiceSessionRecording(ctx context.Context, id uuid.UUID, endedAt time.Time, lastError string, expiresAt time.Time) (storage.VoiceSessionRecording, error)
}

// ExpiredPurgeStore is the storage surface expired-recording deletion requires.
type ExpiredPurgeStore interface {
	TakeExpiredRecordings(ctx context.Context, now time.Time, limit int) (blobKeys []string, deletedCount int, err error)
}

// OrphanSweepStore is the storage surface [SweepOrphanedBlobs] requires.
type OrphanSweepStore interface {
	RecordingsExist(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error)
}

// PurgeStore combines all storage methods required by [RunPurgeLoop].
// *storage.Store satisfies it.
type PurgeStore interface {
	ReconcileStore
	ExpiredPurgeStore
	OrphanSweepStore
}

var (
	_ ReconcileStore    = (*storage.Store)(nil)
	_ ExpiredPurgeStore = (*storage.Store)(nil)
	_ OrphanSweepStore  = (*storage.Store)(nil)
	_ PurgeStore        = (*storage.Store)(nil)
)

// ReconcileOrphanedRecordings recovers voice_session_recording rows still in
// status='recording' whose parent voice_sessions row is no longer running
// (e.g. after a SIGKILL or pod crash).
//
//   - If 0 chunks were persisted: marks the recording 'failed'.
//   - If >0 chunks were persisted: synthesizes a 27-byte RFC 3533/7845 EOS page
//     using the recorded OggSerial, OggNextPageSeq, and last chunk's GranuleEnd,
//     persists it as the next chunk, and marks the recording 'ready' so all
//     previously checkpointed segments remain playable.
func ReconcileOrphanedRecordings(ctx context.Context, store ReconcileStore, blobs blob.Store, ttl time.Duration, log *slog.Logger) error {
	return reconcileOrphanedRecordings(ctx, store, blobs, ttl, log, time.Now)
}

func reconcileOrphanedRecordings(ctx context.Context, store ReconcileStore, blobs blob.Store, ttl time.Duration, log *slog.Logger, nowFn func() time.Time) error {
	if log == nil {
		log = slog.Default()
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}

	orphans, err := store.ListOrphanedActiveRecordings(ctx)
	if err != nil {
		return fmt.Errorf("recording reconcile: list orphaned active recordings: %w", err)
	}
	if len(orphans) == 0 {
		return nil
	}

	var errs []error
	recovered := 0
	failed := 0

	for _, item := range orphans {
		rec := item.Recording
		endedAt := nowFn().UTC()
		if item.SessionEndedAt != nil && !item.SessionEndedAt.IsZero() {
			endedAt = item.SessionEndedAt.UTC()
		}
		expiresAt := endedAt.Add(ttl)

		chunks, err := store.ListRecordingChunks(ctx, rec.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("recording reconcile: list chunks for %s: %w", rec.ID, err))
			continue
		}

		if len(chunks) == 0 {
			_, err := store.FailVoiceSessionRecording(
				ctx, rec.ID, endedAt, "recording interrupted before any audio was saved", expiresAt,
			)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				errs = append(errs, fmt.Errorf("recording reconcile: fail empty recording %s: %w", rec.ID, err))
				continue
			}
			failed++
			continue
		}

		last := chunks[len(chunks)-1]
		nextSeq := last.Seq + 1
		nextOffset := last.ByteOffset + last.SizeBytes
		eosPage := BuildCrashRecoveryEOSPage(rec.OggSerial, uint32(rec.OggNextPageSeq), last.GranuleEnd)

		lastErr := ""
		key, kerr := blob.Key(rec.TenantID, RecordingOwnerKind, rec.ID, ChunkBlobName(nextSeq))
		if kerr != nil {
			errs = append(errs, fmt.Errorf("recording reconcile: build eos key for %s: %w", rec.ID, kerr))
			continue
		}

		if err := blobs.Put(ctx, key, "audio/ogg", bytes.NewReader(eosPage), int64(len(eosPage))); err != nil {
			var exc *limits.ExceededError
			if errors.As(err, &exc) {
				// Tenant is at blob quota: still finalize the already-saved chunks so
				// the row does not remain stuck in 'recording' forever.
				lastErr = QuotaAutoStopError
			} else {
				errs = append(errs, fmt.Errorf("recording reconcile: put eos chunk for %s: %w", rec.ID, err))
				continue
			}
		} else {
			eosChunk := storage.RecordingChunk{
				RecordingID: rec.ID,
				Seq:         nextSeq,
				BlobKey:     key,
				ByteOffset:  nextOffset,
				SizeBytes:   int64(len(eosPage)),
				GranuleEnd:  last.GranuleEnd,
			}
			if err := store.AppendRecordingChunk(ctx, eosChunk, rec.OggNextPageSeq+1, rec.DurationMs, nil); err != nil {
				if errors.Is(err, storage.ErrConflict) || errors.Is(err, storage.ErrNotFound) {
					// Another replica already committed the deterministic EOS
					// chunk or settled/deleted this recording: never delete the
					// shared deterministic blob key or we would corrupt their
					// live chunk.
					continue
				}
				_ = blobs.Delete(ctx, key)
				errs = append(errs, fmt.Errorf("recording reconcile: append eos chunk for %s: %w", rec.ID, err))
				continue
			}
		}

		if _, err := store.FinalizeVoiceSessionRecording(
			ctx, rec.ID, endedAt, rec.DurationMs, nil, lastErr, expiresAt,
		); err != nil && !errors.Is(err, storage.ErrNotFound) {
			errs = append(errs, fmt.Errorf("recording reconcile: finalize %s: %w", rec.ID, err))
			continue
		}
		recovered++
	}

	if recovered > 0 || failed > 0 {
		log.Warn("reconciled orphaned voice session recordings", "recovered", recovered, "failed", failed)
	}
	return errors.Join(errs...)
}

// PurgeExpiredRecordings atomically removes expired ready/failed recording rows
// (cascading chunks) and drops their chunk blobs via blobs.Delete under a
// cancel-immune 30 s timeout. Safe across concurrent replicas.
func PurgeExpiredRecordings(ctx context.Context, store ExpiredPurgeStore, blobs blob.Store, now time.Time, log *slog.Logger) (int, error) {
	if log == nil {
		log = slog.Default()
	}

	totalDeleted := 0
	totalStranded := 0

	for range purgeMaxBatches {
		keys, n, err := store.TakeExpiredRecordings(ctx, now, purgeBatchLimit)
		if err != nil {
			return totalDeleted, fmt.Errorf("recording purge: take expired recordings: %w", err)
		}
		if n == 0 && len(keys) == 0 {
			break
		}
		totalDeleted += n

		if len(keys) > 0 {
			dropCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), purgeBlobDropTimeout)
			for _, k := range keys {
				if derr := blobs.Delete(dropCtx, k); derr != nil {
					totalStranded++
					log.Error("recording purge: delete chunk blob failed; orphan sweep will reclaim it",
						"err", derr, "key", k)
				}
			}
			cancel()
		}

		if n < purgeBatchLimit {
			break
		}
	}

	if totalDeleted > 0 {
		log.Info("purged expired voice session recordings", "count", totalDeleted, "blobs_left_for_sweep", totalStranded)
	}
	return totalDeleted, nil
}

// SweepOrphanedBlobs enumerates all blobs under [blob.AllKeysPrefix], filters
// to recording chunks (OwnerKind == "recording"), anti-joins their OwnerID
// against live recording rows via [OrphanSweepStore.RecordingsExist], respects
// a 10-minute grace window on Meta.CreatedAt for in-flight chunk writes, and
// deletes orphans through blobs.Delete.
func SweepOrphanedBlobs(ctx context.Context, store OrphanSweepStore, blobs blob.Store, log *slog.Logger) error {
	return sweepOrphanedBlobs(ctx, store, blobs, log, time.Now)
}

func sweepOrphanedBlobs(ctx context.Context, store OrphanSweepStore, blobs blob.Store, log *slog.Logger, nowFn func() time.Time) error {
	if log == nil {
		log = slog.Default()
	}

	allKeys, err := blobs.List(ctx, blob.AllKeysPrefix)
	if err != nil {
		return fmt.Errorf("recording orphan sweep: list blob keys: %w", err)
	}

	type candidate struct {
		key string
		id  uuid.UUID
	}
	var candidates []candidate
	seenIDs := make(map[uuid.UUID]struct{})
	var uniqueIDs []uuid.UUID

	for _, k := range allKeys {
		parts, perr := blob.ParseKey(k)
		if perr != nil || parts.OwnerKind != RecordingOwnerKind {
			continue
		}
		candidates = append(candidates, candidate{key: k, id: parts.OwnerID})
		if _, seen := seenIDs[parts.OwnerID]; !seen {
			seenIDs[parts.OwnerID] = struct{}{}
			uniqueIDs = append(uniqueIDs, parts.OwnerID)
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	present, err := store.RecordingsExist(ctx, uniqueIDs)
	if err != nil {
		return fmt.Errorf("recording orphan sweep: check recordings exist: %w", err)
	}

	now := nowFn()
	swept := 0
	for _, c := range candidates {
		if present[c.id] {
			continue
		}
		skip, gerr := isInFlightChunk(ctx, blobs, c.key, now)
		if gerr != nil {
			log.Error("recording orphan sweep: inspect candidate blob", "err", gerr, "key", c.key)
			continue
		}
		if skip {
			continue
		}
		if derr := blobs.Delete(ctx, c.key); derr != nil {
			log.Error("recording orphan sweep: delete orphan blob", "err", derr, "key", c.key)
			continue
		}
		swept++
	}

	if swept > 0 {
		log.Warn("swept orphaned recording chunk blobs", "count", swept)
	}
	return nil
}

// isInFlightChunk checks whether a row-less recording blob is younger than
// orphanSweepGrace (10m), avoiding races with a concurrent voice worker writing
// a chunk blob just before inserting its row.
func isInFlightChunk(ctx context.Context, blobs blob.Store, key string, now time.Time) (bool, error) {
	rc, meta, err := blobs.Get(ctx, key)
	if errors.Is(err, blob.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	_ = rc.Close()
	return !meta.CreatedAt.IsZero() && now.Sub(meta.CreatedAt) < orphanSweepGrace, nil
}

// RunPurgeLoop runs recording maintenance until ctx is cancelled:
//   - Immediate boot pass: [ReconcileOrphanedRecordings] and [PurgeExpiredRecordings]
//   - Every 1 hour: [ReconcileOrphanedRecordings] and [PurgeExpiredRecordings]
//   - Every 6 hours: [SweepOrphanedBlobs]
func RunPurgeLoop(ctx context.Context, store PurgeStore, blobs blob.Store, ttl time.Duration, log *slog.Logger) {
	runPurgeLoop(ctx, store, blobs, ttl, log, purgeLoopInterval, orphanSweepInterval, time.Now)
}

func runPurgeLoop(
	ctx context.Context,
	store PurgeStore,
	blobs blob.Store,
	ttl time.Duration,
	log *slog.Logger,
	purgeEvery time.Duration,
	sweepEvery time.Duration,
	nowFn func() time.Time,
) {
	if log == nil {
		log = slog.Default()
	}

	runHourly := func() {
		if err := reconcileOrphanedRecordings(ctx, store, blobs, ttl, log, nowFn); err != nil && ctx.Err() == nil {
			log.Error("recording purge loop: reconcile orphaned recordings failed", "err", err)
		}
		if _, err := PurgeExpiredRecordings(ctx, store, blobs, nowFn(), log); err != nil && ctx.Err() == nil {
			log.Error("recording purge loop: purge expired recordings failed", "err", err)
		}
	}

	// Immediate boot pass.
	runHourly()

	purgeTicker := time.NewTicker(purgeEvery)
	defer purgeTicker.Stop()

	sweepTicker := time.NewTicker(sweepEvery)
	defer sweepTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-purgeTicker.C:
			runHourly()
		case <-sweepTicker.C:
			if err := sweepOrphanedBlobs(ctx, store, blobs, log, nowFn); err != nil && ctx.Err() == nil {
				log.Error("recording purge loop: sweep orphaned blobs failed", "err", err)
			}
		}
	}
}

package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Voice Session Audio Recordings persistence: one voice_session_recording row
// per GM-initiated recording of a Voice Session, backed by an ordered sequence
// of encrypted Ogg/Opus chunk blobs in voice_session_recording_chunk.
//
// Blobs live behind the blob seam (ADR-0048) with no DB FK; deletion goes
// through rows-first atomic Take* helpers that return blob keys for the caller
// to drop via blob.Store.Delete, with any lost delete reclaimed by the orphan
// blob sweep.

// Recording status values (CHECK-constrained in the schema).
const (
	// RecordingStatusRecording: capture is actively running for the live Voice Session.
	RecordingStatusRecording = "recording"
	// RecordingStatusReady: recording finalized cleanly (or recovered with EOS) and playable.
	RecordingStatusReady = "ready"
	// RecordingStatusFailed: recording failed or produced zero playable chunks.
	RecordingStatusFailed = "failed"
)

// ErrRecordingActive is returned when creating a recording for a Voice Session
// that already has one in status='recording', or when attempting to delete a
// recording that is still actively running. Wraps [ErrConflict].
var ErrRecordingActive = fmt.Errorf("%w: a recording is already active for this voice session", ErrConflict)

// VoiceSessionRecording is one persisted voice_session_recording row.
type VoiceSessionRecording struct {
	ID             uuid.UUID
	TenantID       uuid.UUID
	CampaignID     uuid.UUID
	VoiceSessionID uuid.UUID
	Status         string
	StartedAt      time.Time
	EndedAt        *time.Time
	DurationMs     int64
	SizeBytes      int64
	ChunkCount     int
	OggSerial      uint32
	OggNextPageSeq int
	ContentType    string
	SpeakerIDs     []string
	LastError      string
	ExpiresAt      time.Time
	CreatedAt      time.Time
}

// RecordingChunk is one persisted voice_session_recording_chunk row representing
// a contiguous page-aligned slice of a recording's Ogg/Opus bitstream.
type RecordingChunk struct {
	RecordingID uuid.UUID
	Seq         int
	BlobKey     string
	ByteOffset  int64
	SizeBytes   int64
	GranuleEnd  int64
	CreatedAt   time.Time
}

// OrphanedActiveRecording pairs a voice_session_recording row still stuck in
// status='recording' with its parent voice_sessions row's ended_at timestamp
// (nil if the parent ended without stamping ended_at), for crash recovery.
type OrphanedActiveRecording struct {
	Recording      VoiceSessionRecording
	SessionEndedAt *time.Time
}

const recordingColumns = `
	id, tenant_id, campaign_id, voice_session_id, status,
	started_at, ended_at, duration_ms, size_bytes, chunk_count,
	ogg_serial, ogg_next_page_seq, content_type, speaker_ids,
	last_error, expires_at, created_at`

const recordingColumnsAliased = `
	r.id, r.tenant_id, r.campaign_id, r.voice_session_id, r.status,
	r.started_at, r.ended_at, r.duration_ms, r.size_bytes, r.chunk_count,
	r.ogg_serial, r.ogg_next_page_seq, r.content_type, r.speaker_ids,
	r.last_error, r.expires_at, r.created_at`

func scanRecording(row pgx.Row) (VoiceSessionRecording, error) {
	var (
		r      VoiceSessionRecording
		serial int64
	)
	err := row.Scan(
		&r.ID, &r.TenantID, &r.CampaignID, &r.VoiceSessionID, &r.Status,
		&r.StartedAt, &r.EndedAt, &r.DurationMs, &r.SizeBytes, &r.ChunkCount,
		&serial, &r.OggNextPageSeq, &r.ContentType, &r.SpeakerIDs,
		&r.LastError, &r.ExpiresAt, &r.CreatedAt,
	)
	r.OggSerial = uint32(serial)
	return r, err
}

const recordingChunkColumns = `
	recording_id, seq, blob_key, byte_offset, size_bytes, granule_end, created_at`

func scanRecordingChunk(row pgx.Row) (RecordingChunk, error) {
	var c RecordingChunk
	err := row.Scan(
		&c.RecordingID, &c.Seq, &c.BlobKey, &c.ByteOffset, &c.SizeBytes, &c.GranuleEnd, &c.CreatedAt,
	)
	return c, err
}

// CreateVoiceSessionRecording inserts a new recording row (defaulting status to
// 'recording', content_type to 'audio/ogg', and started_at to now UTC when
// unset) and returns the stored row. A second active recording for the same
// voice_session_id trips the partial UNIQUE index and yields
// [ErrRecordingActive].
func (s *Store) CreateVoiceSessionRecording(ctx context.Context, r VoiceSessionRecording) (VoiceSessionRecording, error) {
	if r.ID == uuid.Nil {
		r.ID = uuid.New()
	}
	if r.Status == "" {
		r.Status = RecordingStatusRecording
	}
	if r.ContentType == "" {
		r.ContentType = "audio/ogg"
	}
	if r.StartedAt.IsZero() {
		r.StartedAt = time.Now().UTC()
	}
	speakers := r.SpeakerIDs
	if speakers == nil {
		speakers = []string{}
	}
	row := s.db.QueryRow(ctx,
		`INSERT INTO voice_session_recording
		   (id, tenant_id, campaign_id, voice_session_id, status,
		    started_at, ogg_serial, ogg_next_page_seq, content_type,
		    speaker_ids, last_error, expires_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		 RETURNING `+recordingColumns,
		r.ID, r.TenantID, r.CampaignID, r.VoiceSessionID, r.Status,
		r.StartedAt, int64(r.OggSerial), r.OggNextPageSeq, r.ContentType,
		speakers, r.LastError, r.ExpiresAt)
	out, err := scanRecording(row)
	if err != nil {
		if code, ok := pgErrCode(err); ok && code == "23505" {
			return VoiceSessionRecording{}, ErrRecordingActive
		}
		return VoiceSessionRecording{}, fmt.Errorf("storage: create voice session recording: %w", err)
	}
	return out, nil
}

// AppendRecordingChunk atomically inserts one persisted Ogg/Opus chunk row and
// updates the parent recording's cumulative size_bytes, chunk_count,
// ogg_next_page_seq, duration_ms (monotonic), and optional speaker_ids (nil
// leaves existing speaker_ids untouched).
//
// Fenced inside a transaction with SELECT ... FOR UPDATE on the parent row:
// returns [ErrNotFound] when the recording does not exist, and [ErrConflict]
// when the recording is no longer in status='recording' or when (recording_id,
// seq) was already committed (e.g. concurrent crash-recovery reconciliation).
func (s *Store) AppendRecordingChunk(ctx context.Context, c RecordingChunk, nextPageSeq int, durationMs int64, speakerIDs []string) error {
	return s.InTx(ctx, func(tx *Store) error {
		var status string
		err := tx.db.QueryRow(ctx,
			`SELECT status
			   FROM voice_session_recording
			  WHERE id = $1
			    FOR UPDATE`,
			c.RecordingID).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock recording %s: %w", c.RecordingID, err)
		}
		if status != RecordingStatusRecording {
			return ErrConflict
		}

		if _, err := tx.db.Exec(ctx,
			`INSERT INTO voice_session_recording_chunk
			     (recording_id, seq, blob_key, byte_offset, size_bytes, granule_end)
			 VALUES ($1, $2, $3, $4, $5, $6)`,
			c.RecordingID, c.Seq, c.BlobKey, c.ByteOffset, c.SizeBytes, c.GranuleEnd); err != nil {
			if code, ok := pgErrCode(err); ok && code == "23505" {
				return ErrConflict
			}
			return fmt.Errorf("storage: insert recording chunk %s/%d: %w", c.RecordingID, c.Seq, err)
		}

		if _, err := tx.db.Exec(ctx,
			`UPDATE voice_session_recording
			    SET size_bytes        = size_bytes + $2,
			        chunk_count       = chunk_count + 1,
			        ogg_next_page_seq = $3,
			        duration_ms       = GREATEST(duration_ms, $4),
			        speaker_ids       = CASE WHEN $5::text[] IS NOT NULL THEN $5::text[] ELSE speaker_ids END
			  WHERE id = $1`,
			c.RecordingID, c.SizeBytes, nextPageSeq, durationMs, speakerIDs); err != nil {
			return fmt.Errorf("storage: update recording stats %s/%d: %w", c.RecordingID, c.Seq, err)
		}
		return nil
	})
}

// FinalizeVoiceSessionRecording transitions an active ('recording') row to
// 'ready', stamping ended_at, final duration_ms (monotonic), optional
// speaker_ids (nil leaves existing speaker_ids untouched), optional last_error
// (e.g. quota auto-stop notice), and refreshed expires_at. Fenced WHERE
// status='recording': a missing or already-settled row yields [ErrNotFound].
func (s *Store) FinalizeVoiceSessionRecording(
	ctx context.Context,
	id uuid.UUID,
	endedAt time.Time,
	durationMs int64,
	speakerIDs []string,
	lastError string,
	expiresAt time.Time,
) (VoiceSessionRecording, error) {
	row := s.db.QueryRow(ctx,
		`UPDATE voice_session_recording
		    SET status      = 'ready',
		        ended_at    = $2,
		        duration_ms = GREATEST(duration_ms, $3),
		        speaker_ids = CASE WHEN $4::text[] IS NOT NULL THEN $4::text[] ELSE speaker_ids END,
		        last_error  = $5,
		        expires_at  = $6
		  WHERE id = $1 AND status = 'recording'
		 RETURNING `+recordingColumns,
		id, endedAt, durationMs, speakerIDs, lastError, expiresAt)
	out, err := scanRecording(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionRecording{}, ErrNotFound
	}
	if err != nil {
		return VoiceSessionRecording{}, fmt.Errorf("storage: finalize voice session recording %s: %w", id, err)
	}
	return out, nil
}

// FailVoiceSessionRecording transitions an active ('recording') row to
// 'failed', stamping ended_at, last_error, and refreshed expires_at. Fenced
// WHERE status='recording': a missing or already-settled row yields
// [ErrNotFound].
func (s *Store) FailVoiceSessionRecording(
	ctx context.Context,
	id uuid.UUID,
	endedAt time.Time,
	lastError string,
	expiresAt time.Time,
) (VoiceSessionRecording, error) {
	row := s.db.QueryRow(ctx,
		`UPDATE voice_session_recording
		    SET status     = 'failed',
		        ended_at   = $2,
		        last_error = $3,
		        expires_at = $4
		  WHERE id = $1 AND status = 'recording'
		 RETURNING `+recordingColumns,
		id, endedAt, lastError, expiresAt)
	out, err := scanRecording(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionRecording{}, ErrNotFound
	}
	if err != nil {
		return VoiceSessionRecording{}, fmt.Errorf("storage: fail voice session recording %s: %w", id, err)
	}
	return out, nil
}

// GetRecording loads one recording by id within the tenant, or [ErrNotFound].
// The tenant guard ensures foreign-tenant ids read as absent.
func (s *Store) GetRecording(ctx context.Context, tenantID, id uuid.UUID) (VoiceSessionRecording, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+recordingColumns+`
		   FROM voice_session_recording
		  WHERE id = $1 AND tenant_id = $2`,
		id, tenantID)
	out, err := scanRecording(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionRecording{}, ErrNotFound
	}
	if err != nil {
		return VoiceSessionRecording{}, fmt.Errorf("storage: get recording %s: %w", id, err)
	}
	return out, nil
}

// GetActiveRecordingForSession returns the currently active ('recording') row
// for voiceSessionID, or [ErrNotFound] when no recording is running. Because
// this reads durable Postgres state, GetSession serves identical reload truth
// in both all and split mode.
func (s *Store) GetActiveRecordingForSession(ctx context.Context, voiceSessionID uuid.UUID) (VoiceSessionRecording, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+recordingColumns+`
		   FROM voice_session_recording
		  WHERE voice_session_id = $1 AND status = 'recording'`,
		voiceSessionID)
	out, err := scanRecording(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return VoiceSessionRecording{}, ErrNotFound
	}
	if err != nil {
		return VoiceSessionRecording{}, fmt.Errorf("storage: get active recording for session %s: %w", voiceSessionID, err)
	}
	return out, nil
}

// ListCampaignRecordings returns a campaign's recordings within the tenant,
// newest-first (started_at DESC, id DESC). When voiceSessionID is non-nil and
// non-zero, results are narrowed to that Voice Session.
func (s *Store) ListCampaignRecordings(ctx context.Context, tenantID, campaignID uuid.UUID, voiceSessionID *uuid.UUID) ([]VoiceSessionRecording, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if voiceSessionID != nil && *voiceSessionID != uuid.Nil {
		rows, err = s.db.Query(ctx,
			`SELECT `+recordingColumns+`
			   FROM voice_session_recording
			  WHERE tenant_id = $1 AND campaign_id = $2 AND voice_session_id = $3
			  ORDER BY started_at DESC, id DESC`,
			tenantID, campaignID, *voiceSessionID)
	} else {
		rows, err = s.db.Query(ctx,
			`SELECT `+recordingColumns+`
			   FROM voice_session_recording
			  WHERE tenant_id = $1 AND campaign_id = $2
			  ORDER BY started_at DESC, id DESC`,
			tenantID, campaignID)
	}
	if err != nil {
		return nil, fmt.Errorf("storage: list campaign recordings: %w", err)
	}
	defer rows.Close()

	var out []VoiceSessionRecording
	for rows.Next() {
		r, err := scanRecording(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan recording: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list campaign recordings: %w", err)
	}
	return out, nil
}

// ListRecordingChunks returns a recording's persisted chunks in bitstream order
// (seq ASC). An empty result is not an error.
func (s *Store) ListRecordingChunks(ctx context.Context, recordingID uuid.UUID) ([]RecordingChunk, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+recordingChunkColumns+`
		   FROM voice_session_recording_chunk
		  WHERE recording_id = $1
		  ORDER BY seq ASC`,
		recordingID)
	if err != nil {
		return nil, fmt.Errorf("storage: list recording chunks for %s: %w", recordingID, err)
	}
	defer rows.Close()

	var out []RecordingChunk
	for rows.Next() {
		c, err := scanRecordingChunk(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan recording chunk: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list recording chunks for %s: %w", recordingID, err)
	}
	return out, nil
}

// TakeRecording atomically validates ownership and non-active status, collects
// all chunk blob keys, and deletes the recording row (cascading chunks) in a
// single transaction. Returns [ErrNotFound] when the recording does not exist
// in (tenantID, campaignID), or [ErrRecordingActive] when status='recording'.
// The caller drops the returned blob keys via blob.Store.Delete after this
// returns (rows-first order so a crash can only leak an orphan blob reclaimed
// by SweepOrphanedBlobs, never a dangling DB row).
func (s *Store) TakeRecording(ctx context.Context, tenantID, campaignID, id uuid.UUID) (blobKeys []string, err error) {
	err = s.InTx(ctx, func(tx *Store) error {
		var status string
		err := tx.db.QueryRow(ctx,
			`SELECT status
			   FROM voice_session_recording
			  WHERE id = $1 AND tenant_id = $2 AND campaign_id = $3
			    FOR UPDATE`,
			id, tenantID, campaignID).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock recording %s: %w", id, err)
		}
		if status == RecordingStatusRecording {
			return ErrRecordingActive
		}

		rows, err := tx.db.Query(ctx,
			`SELECT blob_key
			   FROM voice_session_recording_chunk
			  WHERE recording_id = $1
			  ORDER BY seq ASC`,
			id)
		if err != nil {
			return fmt.Errorf("storage: list recording chunk keys for %s: %w", id, err)
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return fmt.Errorf("storage: scan recording chunk key: %w", err)
			}
			if key != "" {
				blobKeys = append(blobKeys, key)
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("storage: list recording chunk keys for %s: %w", id, err)
		}

		if _, err := tx.db.Exec(ctx,
			`DELETE FROM voice_session_recording
			  WHERE id = $1 AND tenant_id = $2 AND campaign_id = $3 AND status <> 'recording'`,
			id, tenantID, campaignID); err != nil {
			return fmt.Errorf("storage: delete recording %s: %w", id, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return blobKeys, nil
}

// TakeExpiredRecordings atomically claims up to limit expired finalized/failed
// recordings (status IN ('ready','failed') AND expires_at <= now), collects all
// of their chunk blob keys, and deletes the recording rows (cascading chunks).
// Safe across multiple concurrent web replicas via FOR UPDATE SKIP LOCKED.
func (s *Store) TakeExpiredRecordings(ctx context.Context, now time.Time, limit int) (blobKeys []string, deletedCount int, err error) {
	if limit <= 0 {
		limit = 100
	}
	err = s.InTx(ctx, func(tx *Store) error {
		idRows, err := tx.db.Query(ctx,
			`SELECT id
			   FROM voice_session_recording
			  WHERE status IN ('ready', 'failed')
			    AND expires_at <= $1
			  ORDER BY expires_at ASC, id ASC
			  LIMIT $2
			    FOR UPDATE SKIP LOCKED`,
			now, limit)
		if err != nil {
			return fmt.Errorf("storage: select expired recordings: %w", err)
		}
		var ids []uuid.UUID
		for idRows.Next() {
			var id uuid.UUID
			if err := idRows.Scan(&id); err != nil {
				idRows.Close()
				return fmt.Errorf("storage: scan expired recording id: %w", err)
			}
			ids = append(ids, id)
		}
		if err := idRows.Err(); err != nil {
			idRows.Close()
			return fmt.Errorf("storage: select expired recordings: %w", err)
		}
		idRows.Close()

		if len(ids) == 0 {
			return nil
		}

		keyRows, err := tx.db.Query(ctx,
			`SELECT blob_key
			   FROM voice_session_recording_chunk
			  WHERE recording_id = ANY($1)
			  ORDER BY recording_id, seq ASC`,
			ids)
		if err != nil {
			return fmt.Errorf("storage: list expired recording chunk keys: %w", err)
		}
		for keyRows.Next() {
			var key string
			if err := keyRows.Scan(&key); err != nil {
				keyRows.Close()
				return fmt.Errorf("storage: scan expired recording chunk key: %w", err)
			}
			if key != "" {
				blobKeys = append(blobKeys, key)
			}
		}
		if err := keyRows.Err(); err != nil {
			keyRows.Close()
			return fmt.Errorf("storage: list expired recording chunk keys: %w", err)
		}
		keyRows.Close()

		tag, err := tx.db.Exec(ctx,
			`DELETE FROM voice_session_recording WHERE id = ANY($1)`, ids)
		if err != nil {
			return fmt.Errorf("storage: delete expired recordings: %w", err)
		}
		deletedCount = int(tag.RowsAffected())
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return blobKeys, deletedCount, nil
}

// ListOrphanedActiveRecordings returns every voice_session_recording row still
// in status='recording' whose parent voice_sessions row is no longer running
// (status <> 'running' OR ended_at IS NOT NULL). Process-wide, carries no
// tenant: used by crash recovery on boot and during the periodic purge loop.
func (s *Store) ListOrphanedActiveRecordings(ctx context.Context) ([]OrphanedActiveRecording, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+recordingColumnsAliased+`, vs.ended_at
		   FROM voice_session_recording r
		   JOIN voice_sessions vs ON vs.id = r.voice_session_id
		  WHERE r.status = 'recording'
		    AND (vs.status <> 'running' OR vs.ended_at IS NOT NULL)
		  ORDER BY r.started_at ASC, r.id ASC`)
	if err != nil {
		return nil, fmt.Errorf("storage: list orphaned active recordings: %w", err)
	}
	defer rows.Close()

	var out []OrphanedActiveRecording
	for rows.Next() {
		var (
			item   OrphanedActiveRecording
			serial int64
		)
		err := rows.Scan(
			&item.Recording.ID, &item.Recording.TenantID, &item.Recording.CampaignID,
			&item.Recording.VoiceSessionID, &item.Recording.Status,
			&item.Recording.StartedAt, &item.Recording.EndedAt,
			&item.Recording.DurationMs, &item.Recording.SizeBytes, &item.Recording.ChunkCount,
			&serial, &item.Recording.OggNextPageSeq, &item.Recording.ContentType,
			&item.Recording.SpeakerIDs, &item.Recording.LastError,
			&item.Recording.ExpiresAt, &item.Recording.CreatedAt,
			&item.SessionEndedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("storage: scan orphaned active recording: %w", err)
		}
		item.Recording.OggSerial = uint32(serial)
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list orphaned active recordings: %w", err)
	}
	return out, nil
}

// RecordingsExist reports which of the given recording ids still have a row,
// returning a set (present ids map to true). Mirrors [Store.HighlightsExist]
// for the blob-seam orphan sweep anti-join. An empty input runs no query.
func (s *Store) RecordingsExist(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	present := make(map[uuid.UUID]bool, len(ids))
	if len(ids) == 0 {
		return present, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT id FROM voice_session_recording WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("storage: recordings exist: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("storage: scan recording id: %w", err)
		}
		present[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: recordings exist: %w", err)
	}
	return present, nil
}

// ListCampaignRecordingChunkKeys returns every recording chunk blob key owned
// by campaignID across all recording statuses, for the campaign hard-delete
// blob sweep (ADR-0048) before the row cascade removes the recordings.
func (s *Store) ListCampaignRecordingChunkKeys(ctx context.Context, campaignID uuid.UUID) ([]string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT c.blob_key
		   FROM voice_session_recording_chunk c
		   JOIN voice_session_recording r ON r.id = c.recording_id
		  WHERE r.campaign_id = $1
		  ORDER BY r.id, c.seq ASC`,
		campaignID)
	if err != nil {
		return nil, fmt.Errorf("storage: list campaign recording chunk keys: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("storage: scan campaign recording chunk key: %w", err)
		}
		if key != "" {
			out = append(out, key)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list campaign recording chunk keys: %w", err)
	}
	return out, nil
}

// UpdateRecordingSpeakers replaces the speaker_ids array on a recording row.
// Returns [ErrNotFound] when id does not exist.
func (s *Store) UpdateRecordingSpeakers(ctx context.Context, id uuid.UUID, speakerIDs []string) error {
	if speakerIDs == nil {
		speakerIDs = []string{}
	}
	tag, err := s.db.Exec(ctx,
		`UPDATE voice_session_recording SET speaker_ids = $2 WHERE id = $1`,
		id, speakerIDs)
	if err != nil {
		return fmt.Errorf("storage: update recording speakers %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

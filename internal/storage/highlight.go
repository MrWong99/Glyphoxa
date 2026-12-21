package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Session Highlights persistence (#308, Epic 8, ADR-0051): one highlight row per
// detected epic moment. A row is born 'candidate' with a 7-day purge horizon;
// only an explicit GM promotion flips it to 'promoted' (kept indefinitely). The
// audio clip lives behind the blob seam (ADR-0048): clip_key reconstructs the
// blob.Key and deletion goes through blob.Delete, never a DB cascade to the blob.
//
// Read/promote/delete are tenant-scoped (single-operator today, ADR-0039, but the
// WHERE tenant_id guard is the seam the multi-tenant future keys off). The two
// sweep helpers — TakeSessionCandidates (the 7-day purge job) and
// ListCampaignHighlightClipKeys (the campaign hard-delete blob sweep) — scope by
// session/campaign instead: their callers carry no tenant, only the owning id.

// Highlight status values (CHECK-constrained in the schema).
const (
	// HighlightCandidate: freshly detected, subject to the 7-day purge.
	HighlightCandidate = "candidate"
	// HighlightPromoted: an explicit GM keep; never purged.
	HighlightPromoted = "promoted"
)

// Highlight sound kinds (CHECK-constrained in the schema, #312): the GM's
// standing "Add sound" choice on a promoted Highlight. Empty means none
// requested (the default).
const (
	// SoundKindSting: a short sound-effect sting (the ElevenLabs
	// sound-effects endpoint, bounded to ≤22s).
	SoundKindSting = "sting"
	// SoundKindMusic: a composed Music track (the ElevenLabs Music endpoint).
	SoundKindMusic = "music"
)

// Highlight enrichment lifecycle statuses (CHECK-constrained in the schema,
// #827). Decouples durable enrichment completion/skip/failure state from
// job.status='done' so old terminal job rows can be pruned safely, and gives
// retry flows (#694) explicit state to inspect and reset.
const (
	// EnrichmentPending: enrichment has not yet settled (initial state, or
	// reset for retry).
	EnrichmentPending = "pending"
	// EnrichmentDone: the enriched media asset landed on the row.
	EnrichmentDone = "done"
	// EnrichmentFailed: enrichment failed terminally (available for manual retry).
	EnrichmentFailed = "failed"
	// EnrichmentSkipped: enrichment intentionally skipped without media
	// (unconfigured provider, exhausted plan allowance, provider refusal, or
	// blob-size/plan cap) — not re-swept automatically on boot.
	EnrichmentSkipped = "skipped"
)

// Highlight is one persisted Session Highlight row (#308).
type Highlight struct {
	ID              uuid.UUID
	TenantID        uuid.UUID
	VoiceSessionID  uuid.UUID
	CampaignID      uuid.UUID
	Status          string
	StartsAt        time.Time
	EndsAt          time.Time
	Score           float64
	Excerpt         string
	Reason          string
	SpeakerIDs      []string
	ClipKey         string
	ClipContentType string
	ClipSizeBytes   int64
	// ImageKey / ImageContentType / ImageSizeBytes carry the AI-generated scene
	// (#311, Epic 8, ADR-0004 amendment): the enrichment job stores an image
	// behind the blob seam (ADR-0048) and lands it here. ImageKey == "" means no
	// image yet (unenriched, unconfigured, or a failed generation — the row stays
	// intact without media). ImageKey is NEVER exposed on the wire (clip_key
	// posture): the image is served through GET /highlights/{id}/image.
	ImageKey              string
	ImageContentType      string
	ImageSizeBytes        int64
	ImageEnrichmentStatus string
	ImageEnrichedAt       *time.Time
	// SoundKind / SoundRequestedAt / SoundKey / SoundContentType /
	// SoundSizeBytes carry the GM's opt-in sound enrichment (#312, Epic 8,
	// ADR-0004 amendment): SoundKind is the standing choice ("sting" or
	// "music", "" = none), SoundRequestedAt stamps the latest request (the web
	// tier's await-media poll bound), and the key/content-type/size triad
	// mirrors the image's. SoundKey == "" with SoundKind != "" means requested
	// but not landed (generating, unconfigured, or failed — the row stays
	// intact without media). SoundKey is NEVER exposed on the wire (clip_key
	// posture): the audio is served through GET /highlights/{id}/sound.
	SoundKind             string
	SoundRequestedAt      *time.Time
	SoundKey              string
	SoundContentType      string
	SoundSizeBytes        int64
	SoundEnrichmentStatus string
	SoundEnrichedAt       *time.Time
	CreatedAt             time.Time
	PromotedAt            *time.Time
}

const highlightColumns = `
	id, tenant_id, voice_session_id, campaign_id, status,
	starts_at, ends_at, score, excerpt, reason, speaker_ids,
	clip_key, clip_content_type, clip_size_bytes,
	image_key, image_content_type, image_size_bytes,
	image_enrichment_status, image_enriched_at,
	sound_kind, sound_requested_at, sound_key, sound_content_type, sound_size_bytes,
	sound_enrichment_status, sound_enriched_at,
	created_at, promoted_at`

func scanHighlight(row pgx.Row) (Highlight, error) {
	var (
		h  Highlight
		ie *time.Time
		sr *time.Time
		se *time.Time
		pr *time.Time
	)
	err := row.Scan(
		&h.ID, &h.TenantID, &h.VoiceSessionID, &h.CampaignID, &h.Status,
		&h.StartsAt, &h.EndsAt, &h.Score, &h.Excerpt, &h.Reason, &h.SpeakerIDs,
		&h.ClipKey, &h.ClipContentType, &h.ClipSizeBytes,
		&h.ImageKey, &h.ImageContentType, &h.ImageSizeBytes,
		&h.ImageEnrichmentStatus, &ie,
		&h.SoundKind, &sr, &h.SoundKey, &h.SoundContentType, &h.SoundSizeBytes,
		&h.SoundEnrichmentStatus, &se,
		&h.CreatedAt, &pr,
	)
	h.ImageEnrichedAt = ie
	h.SoundRequestedAt = sr
	h.SoundEnrichedAt = se
	h.PromotedAt = pr
	return h, err
}

// CreateHighlight inserts one detected highlight as a 'candidate' (the Saver's
// worker calls it after the clip is stored, #308). id/status/clip metadata are
// caller-supplied so the row and its blob.Key agree; empty SpeakerIDs are stored
// as the empty array (never NULL). A blank Status defaults to 'candidate'.
func (s *Store) CreateHighlight(ctx context.Context, h Highlight) error {
	if h.ID == uuid.Nil {
		h.ID = uuid.New()
	}
	if h.Status == "" {
		h.Status = HighlightCandidate
	}
	if h.ClipContentType == "" {
		h.ClipContentType = "audio/wav"
	}
	speakers := h.SpeakerIDs
	if speakers == nil {
		speakers = []string{}
	}
	_, err := s.db.Exec(ctx,
		`INSERT INTO highlight
		   (id, tenant_id, voice_session_id, campaign_id, status,
		    starts_at, ends_at, score, excerpt, reason, speaker_ids,
		    clip_key, clip_content_type, clip_size_bytes)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		h.ID, h.TenantID, h.VoiceSessionID, h.CampaignID, h.Status,
		h.StartsAt, h.EndsAt, h.Score, h.Excerpt, h.Reason, speakers,
		h.ClipKey, h.ClipContentType, h.ClipSizeBytes)
	if err != nil {
		return fmt.Errorf("storage: create highlight: %w", err)
	}
	return nil
}

// GetHighlight loads one highlight by id within the tenant, or ErrNotFound. The
// tenant guard means a foreign-tenant id reads as absent (never leaked).
func (s *Store) GetHighlight(ctx context.Context, tenantID, id uuid.UUID) (Highlight, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+highlightColumns+` FROM highlight WHERE id = $1 AND tenant_id = $2`, id, tenantID)
	h, err := scanHighlight(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Highlight{}, ErrNotFound
	}
	if err != nil {
		return Highlight{}, fmt.Errorf("storage: get highlight %s: %w", id, err)
	}
	return h, nil
}

// ListHighlights returns a Voice Session's highlights within the tenant, newest
// moment first (starts_at DESC, id DESC for a stable tie-break). It backs the GM
// session-end review UI (#309). An empty result is not an error.
func (s *Store) ListHighlights(ctx context.Context, tenantID, voiceSessionID uuid.UUID) ([]Highlight, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+highlightColumns+`
		   FROM highlight
		  WHERE tenant_id = $1 AND voice_session_id = $2
		  ORDER BY starts_at DESC, id DESC`, tenantID, voiceSessionID)
	if err != nil {
		return nil, fmt.Errorf("storage: list highlights: %w", err)
	}
	defer rows.Close()

	var out []Highlight
	for rows.Next() {
		h, err := scanHighlight(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan highlight: %w", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list highlights: %w", err)
	}
	return out, nil
}

// PromoteHighlight flips a candidate to 'promoted' and stamps promoted_at within
// the tenant, returning the updated row (#309 GM keep). It is idempotent: a
// re-promote keeps the ORIGINAL promoted_at (COALESCE) so the audit trail of WHEN
// the GM first kept it survives. A missing id (or foreign tenant) yields
// ErrNotFound. It deliberately does NOT enqueue enrichment — that is #311's hook.
func (s *Store) PromoteHighlight(ctx context.Context, tenantID, id uuid.UUID) (Highlight, error) {
	row := s.db.QueryRow(ctx,
		`UPDATE highlight
		    SET status = 'promoted', promoted_at = COALESCE(promoted_at, now())
		  WHERE id = $1 AND tenant_id = $2
		 RETURNING `+highlightColumns, id, tenantID)
	h, err := scanHighlight(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Highlight{}, ErrNotFound
	}
	if err != nil {
		return Highlight{}, fmt.Errorf("storage: promote highlight %s: %w", id, err)
	}
	return h, nil
}

// DeleteHighlight removes one highlight within the tenant and returns its
// clip_key so the caller can drop the blob through the seam (ADR-0048). A missing
// id (or foreign tenant) yields ErrNotFound. The blob delete is the caller's
// responsibility and runs BEFORE this in the RPC (blob-then-row), but the key is
// returned so a delete driven off a prior read still has it.
func (s *Store) DeleteHighlight(ctx context.Context, tenantID, id uuid.UUID) (string, error) {
	var clipKey string
	err := s.db.QueryRow(ctx,
		`DELETE FROM highlight WHERE id = $1 AND tenant_id = $2 RETURNING clip_key`, id, tenantID).
		Scan(&clipKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("storage: delete highlight %s: %w", id, err)
	}
	return clipKey, nil
}

// SetHighlightImage lands an AI-generated image on a Highlight (#311): the
// enrichment job (ADR-0049) stores the image behind the blob seam (ADR-0048) and
// then records its key, MIME type, and size here. It is tenant-free (the handler
// carries no tenant — the id scopes the row, and image_key derives from the
// tenant baked into the blob key) and returns ErrNotFound if the row is gone (a
// Highlight deleted between the job's GetHighlight and this write — the handler
// compensates by deleting the just-stored blob). Idempotent at the row level: a
// re-run overwrites the same deterministic key with the same fields.
func (s *Store) SetHighlightImage(ctx context.Context, id uuid.UUID, imageKey, contentType string, sizeBytes int64) error {
	tag, err := s.db.Exec(ctx,
		`UPDATE highlight
		    SET image_key = $2,
		        image_content_type = $3,
		        image_size_bytes = $4,
		        image_enrichment_status = 'done',
		        image_enriched_at = now()
		  WHERE id = $1`,
		id, imageKey, contentType, sizeBytes)
	if err != nil {
		return fmt.Errorf("storage: set highlight image %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkHighlightImageEnrichment records a non-image enrichment status (such as
// EnrichmentSkipped, EnrichmentFailed, or EnrichmentPending for a retry) on an
// imageless Highlight (#827). Guarded by image_key = ” so a late or duplicate
// write can never downgrade an already-landed image. Returns ErrNotFound when
// the row is gone or already carries an image.
func (s *Store) MarkHighlightImageEnrichment(ctx context.Context, id uuid.UUID, status string) error {
	tag, err := s.db.Exec(ctx,
		`UPDATE highlight
		    SET image_enrichment_status = $2,
		        image_enriched_at = CASE WHEN $2 = 'pending' THEN NULL ELSE now() END
		  WHERE id = $1
		    AND image_key = ''`,
		id, status)
	if err != nil {
		return fmt.Errorf("storage: mark highlight image enrichment %s (%s): %w", id, status, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// TakeSessionCandidates is the row half of the 7-day candidate purge for one
// Voice Session (#308, ADR-0051): ONE statement deletes every remaining CANDIDATE
// highlight row of the session and returns the blob keys those rows owned (the
// clip, plus an image or sound key should a row carry one), for the caller to
// drop through the seam (ADR-0048) AFTER this has committed. Promoted rows are
// untouched. Idempotent: a second run deletes nothing and returns no keys.
//
// Rows first is the order that fails safe. Blobs live behind their own seam, so
// their deletes can never share this statement's transaction; whichever side
// goes second can be lost to a crash or an error. Losing the blob deletes leaves
// orphan blobs, which the boot reconciliation sweep reclaims
// (highlight.SweepEnrichmentReconciliation: every Highlight-owned clip, image or
// sound blob whose row is gone). The old blob-first order could lose the ROW
// delete instead and leave rows pointing at clips that no longer exist, and it
// raced a GM's promote: a candidate promoted between the key listing and the row
// delete kept its row and lost its clip. A single DELETE is atomic against that
// promote: it either sees the row promoted and leaves it (blob untouched) or
// removes it first, and the promote reports ErrNotFound.
func (s *Store) TakeSessionCandidates(ctx context.Context, voiceSessionID uuid.UUID) (blobKeys []string, rows int, err error) {
	// Atomically remove the session's remaining candidate rows AND stamp
	// voice_sessions.candidates_purged_at in one statement (#827): the durable
	// purge marker lives on voice_sessions rather than job.status='done', so
	// old completed purge jobs can be pruned without re-triggering boot sweeps.
	res, err := s.db.Query(ctx,
		`WITH deleted AS (
		     DELETE FROM highlight
		      WHERE voice_session_id = $1 AND status = 'candidate'
		     RETURNING clip_key, image_key, sound_key
		 ),
		 marked AS (
		     UPDATE voice_sessions
		        SET candidates_purged_at = COALESCE(candidates_purged_at, now())
		      WHERE id = $1
		 )
		 SELECT clip_key, image_key, sound_key FROM deleted`, voiceSessionID)
	if err != nil {
		return nil, 0, fmt.Errorf("storage: take session candidates: %w", err)
	}
	defer res.Close()
	for res.Next() {
		var keys [3]string
		if err := res.Scan(&keys[0], &keys[1], &keys[2]); err != nil {
			return nil, 0, fmt.Errorf("storage: scan taken candidate: %w", err)
		}
		rows++
		for _, k := range keys {
			if k != "" {
				blobKeys = append(blobKeys, k)
			}
		}
	}
	if err := res.Err(); err != nil {
		return nil, 0, fmt.Errorf("storage: take session candidates: %w", err)
	}
	return blobKeys, rows, nil
}

// TakeSpeakerCandidates deletes every still-unpromoted ('candidate') Highlight
// in campaignID whose speaker_ids contains speakerID and returns the blob keys
// those rows owned plus the deleted row count (#694, ADR-0051 amendment).
// Promoted Highlights are untouched. Rows-first atomic DELETE mirrors
// [Store.TakeSessionCandidates]: a candidate cannot be promoted after its clip
// is removed, and any blob whose delete later fails is reclaimed by the boot
// orphan sweep. Idempotent: a repeat call returns no keys and 0 rows.
func (s *Store) TakeSpeakerCandidates(ctx context.Context, campaignID uuid.UUID, speakerID string) (blobKeys []string, rows int, err error) {
	if speakerID == "" {
		return nil, 0, nil
	}
	res, err := s.db.Query(ctx,
		`DELETE FROM highlight
		  WHERE campaign_id = $1
		    AND status = 'candidate'
		    AND $2 = ANY(speaker_ids)
		RETURNING clip_key, image_key, sound_key`, campaignID, speakerID)
	if err != nil {
		return nil, 0, fmt.Errorf("storage: take speaker candidates: %w", err)
	}
	defer res.Close()
	for res.Next() {
		var keys [3]string
		if err := res.Scan(&keys[0], &keys[1], &keys[2]); err != nil {
			return nil, 0, fmt.Errorf("storage: scan taken speaker candidate: %w", err)
		}
		rows++
		for _, k := range keys {
			if k != "" {
				blobKeys = append(blobKeys, k)
			}
		}
	}
	if err := res.Err(); err != nil {
		return nil, 0, fmt.Errorf("storage: take speaker candidates: %w", err)
	}
	return blobKeys, rows, nil
}

// SessionPurgeCandidate is an ended Voice Session the boot backstop must schedule a
// candidate purge for: its id plus the ended_at the 7-day horizon anchors to
// (ADR-0051), so a session that ended long ago is purged immediately rather than
// 7 days after boot.
type SessionPurgeCandidate struct {
	VoiceSessionID uuid.UUID
	EndedAt        time.Time
}

// ListSessionsNeedingCandidatePurge returns the ENDED Voice Sessions (id + ended_at)
// that have not yet been marked purged (candidates_purged_at IS NULL), still hold
// at least one 'candidate' highlight, and have NO in-flight purge job of the given
// kind (pending/running) — the sessions whose 7-day purge was never scheduled
// because a crash landed between the session ending and the Saver's Finalize
// enqueue (#308, #827, ADR-0051). It is the input to the boot-time backstop sweep.
// ended_at is returned so the sweep anchors the horizon at session END
// (ended_at+7d), not boot time. Completion is tracked durably on
// voice_sessions.candidates_purged_at rather than job.status='done', so pruned
// done jobs never cause re-scheduling; 'dead' jobs are treated as absent so a
// permanently-failed purge is re-scheduled. Session-scoped, carries no tenant
// (the sweep is process-wide, ADR-0049).
func (s *Store) ListSessionsNeedingCandidatePurge(ctx context.Context, purgeKind string) ([]SessionPurgeCandidate, error) {
	rows, err := s.db.Query(ctx,
		`SELECT DISTINCT h.voice_session_id, vs.ended_at
		   FROM highlight h
		   JOIN voice_sessions vs ON vs.id = h.voice_session_id
		  WHERE h.status = 'candidate'
		    AND vs.ended_at IS NOT NULL
		    AND vs.candidates_purged_at IS NULL
		    AND NOT EXISTS (
		          SELECT 1 FROM job j
		           WHERE j.kind = $1
		             AND j.status IN ('pending','running')
		             AND j.payload->>'voice_session_id' = h.voice_session_id::text
		        )`, purgeKind)
	if err != nil {
		return nil, fmt.Errorf("storage: list sessions needing candidate purge: %w", err)
	}
	defer rows.Close()

	var out []SessionPurgeCandidate
	for rows.Next() {
		var c SessionPurgeCandidate
		if err := rows.Scan(&c.VoiceSessionID, &c.EndedAt); err != nil {
			return nil, fmt.Errorf("storage: scan session needing purge: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list sessions needing candidate purge: %w", err)
	}
	return out, nil
}

// ListCampaignHighlightClipKeys returns EVERY blob key a campaign hard-delete
// must sweep through the seam BEFORE the row cascade removes the highlights
// (ADR-0048): each highlight's clip_key AND its image_key (#311) AND its
// sound_key (#312) when non-empty — a fully enriched Highlight owns three
// blobs. No status filter: a campaign delete takes its highlights with it,
// kept or not. clip_key is always present; image_key and sound_key are
// UNION ALL'd only where set, so unenriched rows contribute one key.
func (s *Store) ListCampaignHighlightClipKeys(ctx context.Context, campaignID uuid.UUID) ([]string, error) {
	return s.scanClipKeys(ctx,
		`SELECT clip_key FROM highlight WHERE campaign_id = $1
		 UNION ALL
		 SELECT image_key FROM highlight WHERE campaign_id = $1 AND image_key <> ''
		 UNION ALL
		 SELECT sound_key FROM highlight WHERE campaign_id = $1 AND sound_key <> ''`, campaignID)
}

// HighlightEnrichTarget is a promoted, still-imageless Highlight the boot
// reconciliation sweep must (re)enqueue image enrichment for (#406): the id plus
// the tenant that owns it, exactly the enrich job payload's two fields (the sweep
// carries no ambient tenant — it is process-wide, ADR-0049).
type HighlightEnrichTarget struct {
	HighlightID uuid.UUID
	TenantID    uuid.UUID
}

// ListPromotedHighlightsNeedingEnrichment returns every PROMOTED Highlight with an
// empty image_key, image_enrichment_status = 'pending', and NO in-flight enrich
// job of the given kind (pending/running) — the promoted Highlights whose image
// enrichment was never enqueued (a crash between promote-commit and the enqueue)
// or whose previous attempt dead-lettered (#406, #827). It is the (a) half of the
// boot reconciliation sweep, mirroring ListSessionsNeedingCandidatePurge. Durable
// completion/skip state lives on highlight.image_enrichment_status ('done',
// 'skipped', 'failed') rather than job.status='done', so old terminal jobs can be
// pruned without re-sweeping intentionally skipped highlights every boot; 'dead'
// jobs leave image_enrichment_status='pending' so a genuinely dead-lettered
// enrichment is re-scheduled. A job is matched on its payload's highlight_id.
// Process-wide, carries no tenant.
func (s *Store) ListPromotedHighlightsNeedingEnrichment(ctx context.Context, enrichKind string) ([]HighlightEnrichTarget, error) {
	rows, err := s.db.Query(ctx,
		`SELECT h.id, h.tenant_id
		   FROM highlight h
		  WHERE h.status = 'promoted'
		    AND h.image_key = ''
		    AND h.image_enrichment_status = 'pending'
		    AND NOT EXISTS (
		          SELECT 1 FROM job j
		           WHERE j.kind = $1
		             AND j.status IN ('pending','running')
		             AND j.payload->>'highlight_id' = h.id::text
		        )`, enrichKind)
	if err != nil {
		return nil, fmt.Errorf("storage: list promoted highlights needing enrichment: %w", err)
	}
	defer rows.Close()

	var out []HighlightEnrichTarget
	for rows.Next() {
		var t HighlightEnrichTarget
		if err := rows.Scan(&t.HighlightID, &t.TenantID); err != nil {
			return nil, fmt.Errorf("storage: scan enrich target: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list promoted highlights needing enrichment: %w", err)
	}
	return out, nil
}

// TryClaimHighlightEnrich atomically claims the image enrichment of a Highlight
// (#406): a conditional UPDATE that stamps image_enrich_claimed_at iff the row is
// still imageless AND no claim newer than ttl is held. It reports whether THIS
// caller won (RowsAffected == 1). A false-no-error means a live worker holds the
// claim or the row was enriched meanwhile. The lease (ttl) makes a crashed
// claimant's claim reclaimable, so a Highlight is never stranded imageless. The
// column is never scanned onto the wire, so the marker cannot leak into an RPC
// response. Tenant-free (the id scopes the row, like SetHighlightImage).
func (s *Store) TryClaimHighlightEnrich(ctx context.Context, id uuid.UUID, ttl time.Duration) (bool, error) {
	// Single-clock lease (#421): the stamp AND the expiry cutoff are both DB now(),
	// so an app-clock skewed AHEAD of the DB can no longer shorten the effective TTL
	// and reclaim a still-LIVE winner mid-generation (a double Generate). The app
	// contributes only the TTL magnitude, never a wall-clock reading. make_interval's
	// secs is double precision, so a sub-second TTL survives.
	tag, err := s.db.Exec(ctx,
		`UPDATE highlight
		    SET image_enrich_claimed_at = now()
		  WHERE id = $1
		    AND image_key = ''
		    AND image_enrichment_status = 'pending'
		    AND (image_enrich_claimed_at IS NULL
		         OR image_enrich_claimed_at < now() - make_interval(secs => $2))`,
		id, ttl.Seconds())
	if err != nil {
		return false, fmt.Errorf("storage: claim highlight enrich %s: %w", id, err)
	}
	return tag.RowsAffected() == 1, nil
}

// ReleaseHighlightEnrichClaim clears a Highlight's enrichment claim (#406) so a
// retry (or a later re-promotion) can re-claim without waiting out the ttl. It is
// idempotent — clearing an already-null claim is a no-op — and tenant-free.
func (s *Store) ReleaseHighlightEnrichClaim(ctx context.Context, id uuid.UUID) error {
	if _, err := s.db.Exec(ctx,
		`UPDATE highlight SET image_enrich_claimed_at = NULL WHERE id = $1`, id); err != nil {
		return fmt.Errorf("storage: release highlight enrich claim %s: %w", id, err)
	}
	return nil
}

// ResetHighlightImageEnrichmentForRetry is the GM's manual image retry (#694):
// ONE conditional UPDATE flips a settled imageless Highlight back to 'pending'
// and clears both image_enriched_at and any stale enrichment claim, returning
// the updated row.
//
// The WHERE clause is the whole safety argument. It only matches a PROMOTED
// row in the tenant that still has no image AND whose enrichment has settled
// ('failed' or 'skipped'). A row that is still 'pending' — the post-promotion
// job may be running and holding image_enrich_claimed_at — never matches, so a
// retry can never wipe a live worker's claim and start a second concurrent paid
// generation (#406's single-generation invariant). Because the check and the
// write are one statement, two concurrent retries (a double-click, two tabs)
// race on the row lock and exactly one wins; the loser matches nothing.
//
// Zero matching rows is ErrNotFound: the caller distinguishes "not yours /
// gone" from "not retryable right now" by its own prior read.
func (s *Store) ResetHighlightImageEnrichmentForRetry(ctx context.Context, tenantID, id uuid.UUID) (Highlight, error) {
	row := s.db.QueryRow(ctx,
		`UPDATE highlight
		    SET image_enrichment_status = 'pending',
		        image_enriched_at = NULL,
		        image_enrich_claimed_at = NULL
		  WHERE id = $1
		    AND tenant_id = $2
		    AND status = 'promoted'
		    AND image_key = ''
		    AND image_enrichment_status IN ('failed', 'skipped')
		 RETURNING `+highlightColumns, id, tenantID)
	h, err := scanHighlight(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Highlight{}, ErrNotFound
	}
	if err != nil {
		return Highlight{}, fmt.Errorf("storage: reset highlight image enrichment for retry %s: %w", id, err)
	}
	return h, nil
}

// SetHighlightSoundKind records the GM's "Add sound" choice on a PROMOTED
// Highlight within the tenant (#312), returning the updated row. A non-empty
// kind ("sting"/"music" — the RPC validates) stamps sound_requested_at and
// clears any previously landed sound triad, so the row reads "requested but
// not landed" until the generation job attaches the new asset; kind "" clears
// the choice entirely (None). The claim column is deliberately untouched: a
// live generation keeps serializing blob writes, and the superseded job
// releases its own claim when its conditional land misses (see
// SetHighlightSound). A missing/foreign id — or a still-candidate row (sound
// is opt-in AFTER promotion, #312) — yields ErrNotFound.
func (s *Store) SetHighlightSoundKind(ctx context.Context, tenantID, id uuid.UUID, kind string) (Highlight, error) {
	row := s.db.QueryRow(ctx,
		`UPDATE highlight
		    SET sound_kind = $3,
		        sound_requested_at = CASE WHEN $3 = '' THEN NULL ELSE now() END,
		        sound_key = '', sound_content_type = '', sound_size_bytes = 0,
		        sound_enrichment_status = 'pending',
		        sound_enriched_at = NULL
		  WHERE id = $1 AND tenant_id = $2 AND status = 'promoted'
		 RETURNING `+highlightColumns, id, tenantID, kind)
	h, err := scanHighlight(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Highlight{}, ErrNotFound
	}
	if err != nil {
		return Highlight{}, fmt.Errorf("storage: set highlight sound kind %s: %w", id, err)
	}
	return h, nil
}

// SetHighlightSound lands a generated sound asset on a Highlight (#312): the
// enrichment job stores the audio behind the blob seam (ADR-0048) and then
// records its key, MIME type, and size here. Tenant-free like
// SetHighlightImage (the id scopes the row). The write is CONDITIONAL on
// sound_kind still equalling the kind the job generated for: the GM can change
// or clear the choice while a generation is in flight, and the stale job's
// asset must not land under the newer choice. ErrNotFound covers both misses —
// row gone and kind superseded — and the handler disambiguates with a re-read
// (only a GONE row compensates the blob; a superseded kind leaves it for the
// newer job to overwrite).
func (s *Store) SetHighlightSound(ctx context.Context, id uuid.UUID, kind, soundKey, contentType string, sizeBytes int64) error {
	tag, err := s.db.Exec(ctx,
		`UPDATE highlight
		    SET sound_key = $3,
		        sound_content_type = $4,
		        sound_size_bytes = $5,
		        sound_enrichment_status = 'done',
		        sound_enriched_at = now()
		  WHERE id = $1 AND sound_kind = $2`,
		id, kind, soundKey, contentType, sizeBytes)
	if err != nil {
		return fmt.Errorf("storage: set highlight sound %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkHighlightSoundEnrichment records a non-sound enrichment status (such as
// EnrichmentSkipped or EnrichmentFailed) for one specific sound request (#827).
// Guarded by sound_kind = $2, sound_key = ”, and sound_requested_at matching
// requestedAt so a stale job for a superseded kind or an earlier same-kind
// request can never overwrite a newer request or an already-landed sound.
// Returns ErrNotFound when the row is gone, already landed, or superseded.
func (s *Store) MarkHighlightSoundEnrichment(ctx context.Context, id uuid.UUID, kind string, requestedAt *time.Time, status string) error {
	tag, err := s.db.Exec(ctx,
		`UPDATE highlight
		    SET sound_enrichment_status = $4,
		        sound_enriched_at = CASE WHEN $4 = 'pending' THEN NULL ELSE now() END
		  WHERE id = $1
		    AND sound_kind = $2
		    AND sound_key = ''
		    AND (sound_requested_at IS NOT DISTINCT FROM $3)`,
		id, kind, requestedAt, status)
	if err != nil {
		return fmt.Errorf("storage: mark highlight sound enrichment %s (%s): %w", id, status, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// TryClaimHighlightSoundEnrich atomically claims the sound generation of a
// Highlight (#312, the #406 image-claim pattern): a conditional UPDATE that
// stamps sound_enrich_claimed_at iff a sound is still requested-but-unlanded
// AND no claim newer than ttl is held. It reports whether THIS caller won
// (RowsAffected == 1). The single-clock lease (#421) applies: stamp and cutoff
// are both DB now(), the app contributes only the TTL magnitude. Tenant-free.
func (s *Store) TryClaimHighlightSoundEnrich(ctx context.Context, id uuid.UUID, ttl time.Duration) (bool, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE highlight
		    SET sound_enrich_claimed_at = now()
		  WHERE id = $1
		    AND sound_kind <> ''
		    AND sound_key = ''
		    AND sound_enrichment_status = 'pending'
		    AND (sound_enrich_claimed_at IS NULL
		         OR sound_enrich_claimed_at < now() - make_interval(secs => $2))`,
		id, ttl.Seconds())
	if err != nil {
		return false, fmt.Errorf("storage: claim highlight sound enrich %s: %w", id, err)
	}
	return tag.RowsAffected() == 1, nil
}

// ReleaseHighlightSoundEnrichClaim clears a Highlight's sound-generation claim
// (#312) so a retry (or a re-run of the Add-sound action) can re-claim without
// waiting out the ttl. Idempotent and tenant-free.
func (s *Store) ReleaseHighlightSoundEnrichClaim(ctx context.Context, id uuid.UUID) error {
	if _, err := s.db.Exec(ctx,
		`UPDATE highlight SET sound_enrich_claimed_at = NULL WHERE id = $1`, id); err != nil {
		return fmt.Errorf("storage: release highlight sound enrich claim %s: %w", id, err)
	}
	return nil
}

// HighlightSoundEnrichTarget is a promoted Highlight whose requested sound
// never landed and has no live generation job — the boot reconciliation
// sweep's re-enqueue input (#312, the #406 pattern). Kind rides along because
// the sound job payload carries the requested kind (unlike the image's).
type HighlightSoundEnrichTarget struct {
	HighlightID uuid.UUID
	TenantID    uuid.UUID
	Kind        string
}

// ListPromotedHighlightsNeedingSoundEnrichment returns every PROMOTED
// Highlight with a requested-but-unlanded sound (sound_kind set, sound_key
// empty, sound_enrichment_status = 'pending') and NO in-flight enrich job of
// the given kind (pending/running) matching BOTH the highlight AND the
// requested sound kind (#312, #827). Matching the payload's kind lets a choice
// change re-sweep cleanly, while durable completion/skip state lives on
// highlight.sound_enrichment_status (reset to 'pending' by
// SetHighlightSoundKind on every new or same-kind regenerate request) rather
// than job.status='done' — so old terminal jobs can be pruned without
// re-sweeping intentionally skipped requests. 'dead' jobs leave
// sound_enrichment_status='pending' so a dead-lettered generation is
// re-scheduled once the key is fixed. Process-wide, carries no tenant.
func (s *Store) ListPromotedHighlightsNeedingSoundEnrichment(ctx context.Context, enrichKind string) ([]HighlightSoundEnrichTarget, error) {
	rows, err := s.db.Query(ctx,
		`SELECT h.id, h.tenant_id, h.sound_kind
		   FROM highlight h
		  WHERE h.status = 'promoted'
		    AND h.sound_kind <> ''
		    AND h.sound_key = ''
		    AND h.sound_enrichment_status = 'pending'
		    AND NOT EXISTS (
		          SELECT 1 FROM job j
		           WHERE j.kind = $1
		             AND j.status IN ('pending','running')
		             AND j.payload->>'highlight_id' = h.id::text
		             AND j.payload->>'kind' = h.sound_kind
		        )`, enrichKind)
	if err != nil {
		return nil, fmt.Errorf("storage: list promoted highlights needing sound enrichment: %w", err)
	}
	defer rows.Close()

	var out []HighlightSoundEnrichTarget
	for rows.Next() {
		var t HighlightSoundEnrichTarget
		if err := rows.Scan(&t.HighlightID, &t.TenantID, &t.Kind); err != nil {
			return nil, fmt.Errorf("storage: scan sound enrich target: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list promoted highlights needing sound enrichment: %w", err)
	}
	return out, nil
}

// HighlightsExist reports which of the given Highlight ids still have a row,
// returning a set (present ids map to true; absent ids are simply not in the map).
// It is the membership half of the boot orphan-image sweep's anti-join (#421): the
// sweep enumerates image blobs THROUGH the blob seam (blob.Store.List), extracts
// each blob's Highlight id, then asks this which of them still exist — the blobs
// whose id is absent are the delete-vs-enrich orphans. Keeping the anti-join in Go
// (not a SELECT against the blob table) is what keeps the orphan sweep working
// across a blob-backend swap (ADR-0048). An empty input runs no query. Process-wide,
// carries no tenant (the ids are globally unique PKs).
func (s *Store) HighlightsExist(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	present := make(map[uuid.UUID]bool, len(ids))
	if len(ids) == 0 {
		return present, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT id FROM highlight WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("storage: highlights exist: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("storage: scan highlight id: %w", err)
		}
		present[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: highlights exist: %w", err)
	}
	return present, nil
}

// scanClipKeys runs a single-column clip_key query and collects the results.
func (s *Store) scanClipKeys(ctx context.Context, sql string, arg uuid.UUID) ([]string, error) {
	rows, err := s.db.Query(ctx, sql, arg)
	if err != nil {
		return nil, fmt.Errorf("storage: list highlight clip keys: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, fmt.Errorf("storage: scan highlight clip key: %w", err)
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list highlight clip keys: %w", err)
	}
	return out, nil
}

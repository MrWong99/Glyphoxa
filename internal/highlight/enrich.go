package highlight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/imagegen"
	"github.com/MrWong99/Glyphoxa/internal/jobs"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// JobKindEnrichImage is the background-job kind that generates an AI image for a
// promoted Highlight and lands it on the row through the blob seam (#311, Epic 8,
// ADR-0004 amendment / ADR-0049). PromoteHighlight enqueues it; the handler is
// idempotent + at-least-once.
const JobKindEnrichImage = "highlight.enrich_image"

// highlightOwnerKind is the blob.Key owner-kind segment a Highlight's blobs live
// under (t/<tenant>/highlight/<id>/<name>): both its audio clip and its generated
// image. The orphan-image sweep scopes to this owner-kind.
const highlightOwnerKind = "highlight"

// imageBlobName is the blob.Key name segment for a Highlight's generated image
// (mirrors the clip's "clip.wav"). The key is t/<tenant>/highlight/<id>/image.
const imageBlobName = "image"

// excerptPromptLimit bounds the transcript excerpt folded into the image prompt
// (runes, not bytes) so a long moment cannot blow up the request.
const excerptPromptLimit = 1000

// ErrImageNotConfigured is the sentinel a [GeneratorFactory] returns when the
// tenant has no image provider key (no BYOK row AND no GEMINI_API_KEY). The
// handler treats it as a clean no-op: the Highlight stays intact without media
// (AC), no retry, no spend.
// It is an ALIAS for imagegen.ErrNotConfigured, not a second value: the factory
// is shared with generated Maps (#541) and two distinct sentinels would compare
// unequal under errors.Is, silently disabling one consumer's actionable branch.
var ErrImageNotConfigured = imagegen.ErrNotConfigured

// GeneratorFactory builds the tenant's image [imagegen.Generator] and returns the
// model id to meter against. It resolves the BYOK key under the hybrid policy
// (ADR-0039) and returns [ErrImageNotConfigured] when no key is available. main.go
// wires it from the store + cipher; tests fake it.
type GeneratorFactory func(ctx context.Context, tenantID uuid.UUID) (gen imagegen.Generator, model string, err error)

// enrichPayload is the enrichment job's payload: which Highlight to enrich and
// the tenant that owns it (the handler carries no ambient tenant, ADR-0049).
type enrichPayload struct {
	HighlightID uuid.UUID `json:"highlight_id"`
	TenantID    uuid.UUID `json:"tenant_id"`
}

// MarshalEnrichImage builds the JobKindEnrichImage payload PromoteHighlight
// enqueues. The RPC layer marshals it through its enqueuer seam.
func MarshalEnrichImage(highlightID, tenantID uuid.UUID) ([]byte, error) {
	return json.Marshal(enrichPayload{HighlightID: highlightID, TenantID: tenantID})
}

// enrichClaimTTL is how long a claim on a Highlight's image enrichment stays
// valid before it is reclaimable (#406). It MUST exceed the runner's per-handler
// lease deadline (ADR-0049 default 5m) so a live winner is never reclaimed
// mid-generation, while a crashed winner's claim eventually frees and a later
// retry (or boot re-enqueue) re-drives the enrichment.
const enrichClaimTTL = 10 * time.Minute

// EnrichStore is the storage surface the enrichment handler needs; *storage.Store
// satisfies it and tests fake it. GetHighlight is tenant-scoped; SetHighlightImage
// lands the result (ErrNotFound if the row was deleted meanwhile).
// TryClaimHighlightEnrich / ReleaseHighlightEnrichClaim implement the race-proof
// claim (#406): a conditional state transition so two concurrent enrich jobs for
// the same Highlight run the provider Generate AT MOST once.
type EnrichStore interface {
	GetHighlight(ctx context.Context, tenantID, id uuid.UUID) (storage.Highlight, error)
	SetHighlightImage(ctx context.Context, id uuid.UUID, imageKey, contentType string, sizeBytes int64) error
	// MarkHighlightImageEnrichment records a durable non-image enrichment state
	// (such as storage.EnrichmentSkipped) on an imageless Highlight (#827) so
	// boot reconciliation does not depend on job.status='done'.
	MarkHighlightImageEnrichment(ctx context.Context, id uuid.UUID, status string) error
	// TryClaimHighlightEnrich atomically claims the enrichment of an imageless
	// Highlight: it reports true iff THIS caller won the claim (the row is still
	// imageless and no fresh claim within ttl is held). A false (no error) means a
	// concurrent worker holds the claim or the row was enriched meanwhile.
	TryClaimHighlightEnrich(ctx context.Context, id uuid.UUID, ttl time.Duration) (bool, error)
	// ReleaseHighlightEnrichClaim clears a claim so a retry (or a later
	// re-promotion) can re-claim without waiting out the ttl. Idempotent.
	ReleaseHighlightEnrichClaim(ctx context.Context, id uuid.UUID) error
}

// EnrichImageHandler builds the JobKindEnrichImage handler (ADR-0049). It is
// idempotent + at-least-once:
//
//   - the Highlight is gone (deleted before the job ran) → nil (done).
//   - the Highlight already has an image → nil (no double spend on a re-run).
//   - the Tenant's monthly plan allowance is exhausted (#658) → log + nil. The
//     job has no one to refuse, so it SKIPS the paid step: the Highlight stays
//     promoted with its clip and no image, and the job completes 'done' — it is
//     not retried and the boot sweep does not re-enqueue it, so an exhausted
//     Tenant cannot make the runner spin on a refusal every backoff and every
//     boot until the month turns. The cost is that this Highlight never gets
//     an image later either (ADR-0054 amendment 2026-11-20).
//   - image generation is not configured for the tenant → log + nil (the
//     Highlight stays intact without media, AC — never a retry loop on a missing
//     key).
//   - a provider failure → the error is returned (retry / dead-letter) whatever
//     its status, but a rejected key and an exhausted quota are LOGGED apart:
//     they need different humans doing different things.
//   - otherwise generate → meter usage through the off-session seam (priced,
//     forwarded to the production recorder and flushed to the Tenant's Usage
//     Ledger; Gemini bills the image as output tokens, so it prices through
//     LLMTokens — no image-specific meter, #311) → store the image behind
//     the blob seam at the deterministic key → record it on the row. A row that
//     vanished between the read and the write compensates the orphaned blob and
//     returns nil (done). A provider or blob error returns so the runner retries /
//     dead-letters — the row is never mutated, so the Highlight is intact (AC).
func EnrichImageHandler(store EnrichStore, blobs blob.Store, factory GeneratorFactory, metering *billing.OffSession, rec observe.StageRecorder, log *slog.Logger) func(context.Context, json.RawMessage) error {
	if metering == nil {
		panic("highlight: EnrichImageHandler: nil off-session metering")
	}
	if log == nil {
		log = slog.Default()
	}
	if rec == nil {
		rec = observe.Discard{}
	}
	return func(ctx context.Context, payload json.RawMessage) error {
		var p enrichPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return fmt.Errorf("highlight enrich: decode payload: %w", err)
		}

		h, err := store.GetHighlight(ctx, p.TenantID, p.HighlightID)
		if errors.Is(err, storage.ErrNotFound) {
			// The Highlight was deleted before enrichment ran: nothing to do.
			return nil
		}
		if err != nil {
			return fmt.Errorf("highlight enrich: load highlight %s: %w", p.HighlightID, err)
		}
		if h.ImageKey != "" || h.ImageEnrichmentStatus == storage.EnrichmentDone || h.ImageEnrichmentStatus == storage.EnrichmentSkipped {
			// Already enriched or durably skipped (a re-run of an at-least-once
			// job): stop before any spend so the same Highlight is never billed twice.
			return nil
		}

		// The off-session metering seam (#658), before the claim and before any
		// spend. An exhausted allowance is a clean SKIP, not a failure: mark the
		// durable state on the highlight row (#827) so boot reconciliation does
		// not re-sweep it even after old 'done' jobs are pruned. Any other error
		// (the allowance could not be read) is returned, so the job retries
		// rather than spending ungated.
		call, err := metering.Begin(ctx, p.TenantID, rec)
		if errors.Is(err, billing.ErrAllowanceExhausted) {
			if merr := store.MarkHighlightImageEnrichment(ctx, p.HighlightID, storage.EnrichmentSkipped); merr != nil && !errors.Is(merr, storage.ErrNotFound) {
				return fmt.Errorf("highlight enrich: mark skipped (allowance exhausted): %w", merr)
			}
			log.Warn("highlight enrich: plan allowance exhausted, leaving highlight without media",
				"highlight", p.HighlightID, "tenant", p.TenantID)
			return nil
		}
		// markFailedIfFinal records EnrichmentFailed when this attempt is the job's
		// final retry (#694): attempts 1..MaxAttempts-1 leave status 'pending' so
		// automatic retries can re-claim and succeed, while a dead-lettering final
		// attempt settles durably to 'failed' so the UI stops polling and surfaces
		// the GM's manual Retry button.
		markFailedIfFinal := func() {
			if !jobs.IsFinalAttempt(ctx) {
				return
			}
			mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if merr := store.MarkHighlightImageEnrichment(mctx, p.HighlightID, storage.EnrichmentFailed); merr != nil && !errors.Is(merr, storage.ErrNotFound) {
				log.Error("highlight enrich: mark failed on final attempt", "err", merr, "highlight", p.HighlightID)
			}
		}

		if err != nil {
			markFailedIfFinal()
			return fmt.Errorf("highlight enrich: open metered call: %w", err)
		}
		// Closed on every exit (#685), the clean no-ops included: an open call
		// holds a reservation against the Tenant's allowance until it goes
		// stale. The explicit Close after the generation flushes first; this
		// one is then a no-op.
		defer call.Close(ctx)

		// Race-proof claim (#406): a conditional state transition so two concurrent
		// enrich jobs for the SAME Highlight run Generate AT MOST once. A false-no-error
		// means a live winner holds the claim (or the row was enriched between our read
		// and here): return a retryable error so this duplicate job re-checks after
		// backoff — the next attempt sees the winner's image_key and completes, or (if
		// the winner crashed) reclaims the stale claim after enrichClaimTTL. The marker
		// lives on a column that never reaches the wire (toProtoHighlight omits it), so
		// no sentinel leaks into an RPC response.
		claimed, err := store.TryClaimHighlightEnrich(ctx, p.HighlightID, enrichClaimTTL)
		if err != nil {
			return fmt.Errorf("highlight enrich: claim highlight %s: %w", p.HighlightID, err)
		}
		if !claimed {
			return fmt.Errorf("highlight enrich: %s claimed by a concurrent worker", p.HighlightID)
		}
		// From here we OWN the claim. Release it on every exit that does NOT land an
		// image so a fast retry (or a later re-promotion) can re-claim without waiting
		// out the ttl; a release failure is non-fatal (the ttl backs it up).
		//
		// The release runs on a fresh bounded ctx (#421): an error-path exit is
		// frequently reached BECAUSE the handler ctx was cancelled (lease timeout or
		// shutdown), and a release on that dead ctx would always fail — stranding the
		// claim for the full ttl and burning every retry against it. context.WithoutCancel
		// drops the parent's cancellation AND its deadline (Go: no Done, no Deadline), so
		// we re-impose our OWN 10s timeout — otherwise this becomes the handler's only
		// unbounded DB call and a hung conn would wedge the SERIAL job-runner drain across
		// every background job kind until restart (the voice-STT-wedge class).
		release := func() {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if rerr := store.ReleaseHighlightEnrichClaim(rctx, p.HighlightID); rerr != nil {
				log.Error("highlight enrich: release claim", "err", rerr, "highlight", p.HighlightID)
			}
		}

		// markSkippedBestEffort records EnrichmentSkipped on post-generation
		// permanent-skip exits using a cancel-immune bounded ctx (the release
		// posture): retrying after generation would re-bill the same provider call.
		markSkippedBestEffort := func() {
			mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if merr := store.MarkHighlightImageEnrichment(mctx, p.HighlightID, storage.EnrichmentSkipped); merr != nil && !errors.Is(merr, storage.ErrNotFound) {
				log.Error("highlight enrich: mark skipped", "err", merr, "highlight", p.HighlightID)
			}
		}

		gen, model, err := factory(ctx, p.TenantID)
		if errors.Is(err, ErrImageNotConfigured) || errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement) {
			if merr := store.MarkHighlightImageEnrichment(ctx, p.HighlightID, storage.EnrichmentSkipped); merr != nil && !errors.Is(merr, storage.ErrNotFound) {
				release()
				return fmt.Errorf("highlight enrich: mark skipped (unconfigured): %w", merr)
			}
			release()
			log.Info("highlight enrich: image generation not configured, leaving highlight without media",
				"highlight", p.HighlightID, "tenant", p.TenantID)
			return nil
		}
		if err != nil {
			markFailedIfFinal()
			release()
			return fmt.Errorf("highlight enrich: build generator: %w", err)
		}

		res, err := gen.Generate(ctx, buildImagePrompt(h.Excerpt, h.Reason))
		if errors.Is(err, imagegen.ErrImageTooLarge) {
			// PERMANENT: an oversize image can never be stored, and a retry only
			// re-bills the same generation. Record skipped + return nil — the
			// Highlight stays intact without media (AC), no dead-letter churn.
			markSkippedBestEffort()
			release()
			log.Warn("highlight enrich: generated image exceeds blob cap, leaving highlight without media",
				"highlight", p.HighlightID)
			return nil
		}
		if errors.Is(err, imagegen.ErrNoImage) {
			// PERMANENT too: the provider answered, with no image (a safety refusal,
			// or prose). The excerpt will be refused again, so a retry only re-bills
			// it. Marking image_enrichment_status='skipped' durably prevents the boot
			// sweep from re-enqueuing it even after old 'done' jobs are pruned (#827).
			markSkippedBestEffort()
			release()
			log.Warn("highlight enrich: provider returned no image (refused or text only), leaving highlight without media",
				"highlight", p.HighlightID, "tenant", p.TenantID)
			return nil
		}
		if err != nil {
			// Provider error: return it so the runner retries / dead-letters. The row
			// is untouched — the Highlight keeps its clip and stays imageless (AC).
			//
			// EVERY failure to REACH or be SERVED by the provider takes this exit
			// (an image-less success does not: see ErrNoImage above), including a
			// rejected key (401/403)
			// that cannot possibly succeed on retry. That looks wrong and is not: what
			// the exit really chooses is the RECOVERY path, not the retry. A handler
			// returning nil completes the job 'done', and
			// ListPromotedHighlightsNeedingEnrichment treats 'done' as satisfied while
			// treating 'dead' as absent — so dead-lettering a rejected key is precisely
			// what lets the boot sweep re-enrich these Highlights once the key is fixed,
			// and a "permanent, log and move on" branch would strand every Highlight
			// promoted during a bad-key window imageless forever, with a log line as
			// its only trace. The missing-key case above returns nil because there is
			// no key to fix and nothing to come back for.
			//
			// What DOES vary by status is the DIAGNOSIS, because "HTTP 401" and
			// "HTTP 429" buried in a dead-letter payload look alike and share nothing:
			// one needs a new key from a human, the other needs a bill paid — or just
			// the next attempt.
			markFailedIfFinal()
			release()
			switch {
			case imagegen.IsAuthFailure(err):
				log.Error("highlight enrich: image provider rejected the configured key",
					"err", err, "highlight", p.HighlightID, "tenant", p.TenantID)
			case imagegen.IsQuotaExceeded(err):
				log.Warn("highlight enrich: image provider out of quota or rate-limited",
					"err", err, "highlight", p.HighlightID, "tenant", p.TenantID)
			}
			return fmt.Errorf("highlight enrich: generate image: %w", err)
		}

		// Meter the spend (ADR-0045/0046) on the call's recorder: it prices the
		// image's tokens, moves the glyphoxa_voice_llm_tokens series AND ledgers
		// them for the Tenant. The enrichment job is off-session and never
		// cap-gated (the recap posture). Gemini bills the image as output tokens →
		// LLMTokens. Flushed NOW, before the blob write: the generation is billed
		// whether or not the image lands, and a flush failure logs and continues —
		// failing the job here would re-bill the generation on retry.
		call.Recorder().LLMTokens(observe.ProviderGemini, model, res.PromptTokens, res.OutputTokens)
		flushErr := call.Close(ctx)
		log.Info("highlight enrich: image generated",
			"highlight", p.HighlightID,
			"tenant", p.TenantID,
			"model", model,
			"input_tokens", res.PromptTokens,
			"output_tokens", res.OutputTokens,
			"estimated_usd", call.EstimatedUSD(),
			"flushed", flushErr == nil,
		)

		key, err := blob.Key(p.TenantID, highlightOwnerKind, p.HighlightID, imageBlobName)
		if err != nil {
			markFailedIfFinal()
			release()
			return fmt.Errorf("highlight enrich: build image key: %w", err)
		}
		if err := blobs.Put(ctx, key, res.ContentType, bytes.NewReader(res.Data), int64(len(res.Data))); err != nil {
			if errors.Is(err, blob.ErrTooLarge) {
				// Same PERMANENT posture as an oversize generation: never retryable.
				markSkippedBestEffort()
				release()
				log.Warn("highlight enrich: image exceeds blob cap at Put, leaving highlight without media",
					"highlight", p.HighlightID)
				return nil
			}
			if errors.Is(err, limits.ErrLimitReached) {
				// The Tenant is at its max_blob_bytes Plan Limit (ADR-0069). Also
				// PERMANENT: a retry re-bills the generation into the same refusal,
				// and marking skipped prevents the boot sweep from re-enqueuing it.
				markSkippedBestEffort()
				release()
				log.Warn("highlight enrich: tenant at blob plan limit, leaving highlight without media",
					"err", err, "highlight", p.HighlightID, "tenant", p.TenantID)
				return nil
			}
			markFailedIfFinal()
			release()
			return fmt.Errorf("highlight enrich: store image: %w", err)
		}
		if err := store.SetHighlightImage(ctx, p.HighlightID, key, res.ContentType, int64(len(res.Data))); err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				// The Highlight was deleted between the read and this write: the image
				// blob we just stored is now an orphan. Compensate through the seam
				// (ADR-0048) and treat the job as done — there is no row to enrich.
				if derr := blobs.Delete(ctx, key); derr != nil {
					log.Error("highlight enrich: compensate orphan image", "err", derr, "key", key)
				}
				return nil
			}
			markFailedIfFinal()
			release()
			return fmt.Errorf("highlight enrich: record image on highlight: %w", err)
		}
		return nil
	}
}

// ReconcileStore is the storage surface the boot enrichment reconciliation sweep
// needs (#406); *storage.Store satisfies it and tests fake it. HighlightsExist is
// the membership half of the orphan-image anti-join (#421): the sweep enumerates
// image blobs through the blob seam and asks the store which of their embedded
// Highlight ids still have a row — the absent ones are the orphans.
type ReconcileStore interface {
	ListPromotedHighlightsNeedingEnrichment(ctx context.Context, enrichKind string) ([]storage.HighlightEnrichTarget, error)
	// ListPromotedHighlightsNeedingSoundEnrichment is the sound half (#312):
	// promoted Highlights whose requested sound never landed and have no live
	// sound job for the SAME requested kind.
	ListPromotedHighlightsNeedingSoundEnrichment(ctx context.Context, enrichKind string) ([]storage.HighlightSoundEnrichTarget, error)
	HighlightsExist(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error)
}

// SweepEnrichmentReconciliation is the boot-time enrichment backstop (#406, the
// pattern-sibling of SweepMissingCandidatePurges / ADR-0043 "rows are the source
// of truth, reconcile on boot"). Before serving, it does ONE sweep with two halves:
//
//   - (a) enqueue image enrichment for every PROMOTED Highlight left imageless with
//     no live enrich job — recovering a crash between promote-commit and the enqueue
//     (AC1). It complements, not replaces, PromoteHighlight's per-promotion enqueue.
//   - (b) drop every ORPHAN Highlight blob — an image or audio clip under the
//     Highlight owner-kind whose Highlight row is gone. For images that is the
//     delete-vs-enrich interleaving that committed the image after the delete read
//     the row imageless (AC3); for clips it is a save whose row insert failed after
//     the blob Put and whose compensation also failed (#435) — row-less consented
//     audio this sweep alone can reclaim. The blobs are enumerated THROUGH the blob
//     seam (blob.Store.List, #421) — never a direct query against a backend table —
//     so the sweep survives an S3 swap; the anti-join against live rows
//     (store.HighlightsExist) happens in Go. It touches ONLY the 'highlight'
//     owner-kind's 'image', 'clip.wav', and 'sound' names (ADR-0048), never
//     another owner's blob or a live row's blobs (the row still exists).
//
// Both halves run even if one's list fails: a store-list error is collected and
// returned so boot logs it, but the sweep never aborts (AC4) — the caller (main.go)
// treats a returned error as loud-but-non-fatal, exactly like the purge backstop. A
// per-item enqueue/delete error logs and the sweep continues (the next boot retries).
func SweepEnrichmentReconciliation(ctx context.Context, store ReconcileStore, blobs blob.Store, enqueue JobEnqueuer, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	var errs []error

	// (a) Re-enqueue enrichment for imageless promoted Highlights.
	targets, err := store.ListPromotedHighlightsNeedingEnrichment(ctx, JobKindEnrichImage)
	if err != nil {
		errs = append(errs, fmt.Errorf("list promoted highlights needing enrichment: %w", err))
	} else {
		for _, t := range targets {
			payload := enrichPayload{HighlightID: t.HighlightID, TenantID: t.TenantID}
			if err := enqueue.Enqueue(ctx, JobKindEnrichImage, payload, time.Now()); err != nil {
				log.Error("highlight enrich sweep: enqueue backstop enrichment", "err", err, "highlight", t.HighlightID)
				continue
			}
		}
		if len(targets) > 0 {
			log.Warn("scheduled backstop image enrichment for imageless promoted highlights", "count", len(targets))
		}
	}

	// (a') Re-enqueue sound generation for promoted Highlights whose requested
	// sound never landed (#312) — a crash between the SetHighlightSound RPC's
	// row update and its enqueue, or a dead-lettered generation whose key has
	// since been fixed. The payload carries the row's CURRENT sound_kind, so
	// the re-enqueued job generates what the GM currently wants.
	soundTargets, err := store.ListPromotedHighlightsNeedingSoundEnrichment(ctx, JobKindEnrichSound)
	if err != nil {
		errs = append(errs, fmt.Errorf("list promoted highlights needing sound enrichment: %w", err))
	} else {
		for _, t := range soundTargets {
			payload := soundEnrichPayload{HighlightID: t.HighlightID, TenantID: t.TenantID, Kind: t.Kind}
			if err := enqueue.Enqueue(ctx, JobKindEnrichSound, payload, time.Now()); err != nil {
				log.Error("highlight enrich sweep: enqueue backstop sound enrichment", "err", err, "highlight", t.HighlightID)
				continue
			}
		}
		if len(soundTargets) > 0 {
			log.Warn("scheduled backstop sound enrichment for soundless promoted highlights", "count", len(soundTargets))
		}
	}

	// (b) Sweep orphaned Highlight blobs. Enumerate every blob through the seam,
	// keep the Highlight-owned blobs — the enrichment images AND the audio clips
	// (#435: a clip whose row insert failed after the Put is row-less consented
	// audio no row-driven reclaim can see; this sweep is its only backstop) — then
	// anti-join their embedded Highlight ids against the live rows in Go: a blob
	// whose id has no row is an orphan.
	allKeys, err := blobs.List(ctx, blob.AllKeysPrefix)
	if err != nil {
		errs = append(errs, fmt.Errorf("list blob keys: %w", err))
	} else {
		var orphanCandidates []string
		var ids []uuid.UUID
		for _, k := range allKeys {
			parts, perr := blob.ParseKey(k)
			if perr != nil || parts.OwnerKind != highlightOwnerKind {
				continue
			}
			if parts.Name != imageBlobName && parts.Name != clipBlobName && parts.Name != soundBlobName {
				continue
			}
			orphanCandidates = append(orphanCandidates, k)
			ids = append(ids, parts.OwnerID)
		}
		present, perr := store.HighlightsExist(ctx, ids)
		if perr != nil {
			errs = append(errs, fmt.Errorf("check highlight rows for orphan blobs: %w", perr))
		} else {
			swept := 0
			now := sweepNow()
			for i, k := range orphanCandidates {
				if present[ids[i]] {
					continue // the row still exists: a live highlight or in-flight enrichment, not an orphan
				}
				// A row-less blob younger than the grace window is an in-flight save,
				// not an orphan: the Saver Puts the clip BEFORE it inserts the row, and
				// a web-tier boot sweep can land in that gap while a voice worker is
				// mid-save (a shared-pool deployment, ADR-0057). Only the handful of
				// row-less candidates pay the Get; the whole-store List stays cheap.
				if skip, err := inFlightSave(ctx, blobs, k, now); err != nil {
					log.Error("highlight enrich sweep: inspect orphan candidate", "err", err, "key", k)
					continue
				} else if skip {
					continue
				}
				if err := blobs.Delete(ctx, k); err != nil {
					log.Error("highlight enrich sweep: delete orphan blob", "err", err, "key", k)
					continue
				}
				swept++
			}
			if swept > 0 {
				log.Warn("swept orphaned highlight blobs", "count", swept)
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("highlight enrich sweep: %w", errors.Join(errs...))
	}
	return nil
}

// buildImagePrompt renders the fixed image prompt from a Highlight's caption
// material (#311). Speaker IDs are deliberately NOT used. The excerpt is truncated
// to excerptPromptLimit runes.
func buildImagePrompt(excerpt, reason string) string {
	return fmt.Sprintf(
		"Illustrate this tabletop RPG moment as a single dramatic fantasy scene, no text or lettering in the image. Moment: %s. Why it is memorable: %s.",
		truncateRunes(excerpt, excerptPromptLimit), reason)
}

// truncateRunes returns s truncated to at most n runes.
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	var b strings.Builder
	i := 0
	for _, r := range s {
		if i >= n {
			break
		}
		b.WriteRune(r)
		i++
	}
	return b.String()
}

// orphanSweepGrace is how long a row-less Highlight blob is presumed to be an
// in-flight save rather than an orphan: twice the Saver's own bound, so a save
// that is still inside its timeout can never be reaped from under it.
const orphanSweepGrace = 2 * saveTimeout

// sweepNow is the sweep's clock; a variable so tests can pin it.
var sweepNow = time.Now

// inFlightSave reports whether the row-less blob at key must be left alone:
// it is gone already (nothing to sweep) or it was written inside the grace
// window. A blob with no CreatedAt (an older backend) is treated as old.
func inFlightSave(ctx context.Context, blobs blob.Store, key string, now time.Time) (bool, error) {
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

// Compile-time pins: *storage.Store satisfies every narrow store seam this
// package declares, so a drift in a store method fails THIS package's build
// instead of surfacing only at the composition root (CONTRIBUTING: interface
// assertions).
var (
	_ EnrichStore    = (*storage.Store)(nil)
	_ ReconcileStore = (*storage.Store)(nil)
)

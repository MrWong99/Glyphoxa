package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Session Highlights RPCs (#308, Epic 8) on SessionService: List/Get read the
// tenant's highlights, Promote keeps a candidate past the 7-day purge, Delete
// drops a highlight and its clip (blob-then-row, ADR-0048). Every method is
// tenant-scoped AND Active-Campaign-scoped server-side (ADR-0039, #342/#353/#356):
// the client never supplies a tenant, the Campaign is resolved server-side (live
// Voice Session first, else the profile-first durable selection), and a highlight
// (or session) belonging to ANOTHER campaign is CodeNotFound — existence never
// leaked, exactly the GenerateRecap "names nothing" posture. PromoteHighlight
// enqueues AI image enrichment (#311) on a successful keep.

// errNoSuchHighlight is the single static NotFound every Highlight RPC returns for
// a foreign-tenant, cross-campaign, unknown, or unparsable id — so a probe can
// never learn whether an id it does not own exists (mirrors SetAgentMute /
// GenerateRecap).
func errNoSuchHighlight() *connect.Error {
	return connect.NewError(connect.CodeNotFound, errors.New("no such highlight"))
}

// activeCampaignForHighlight resolves the Active Campaign every Highlight RPC scopes
// to (the SAME searchCampaign policy the other reads use: live Voice Session first,
// else the profile-first durable selection). A resolve failure is CodeInternal; NO
// active campaign is treated as "the id names nothing" — the static NotFound — so
// the scoping check has a campaign to compare against without leaking a distinct
// error.
func (s *SessionServer) activeCampaignForHighlight(ctx context.Context) (uuid.UUID, error) {
	campaignID, ok, err := s.searchCampaign(ctx)
	if err != nil {
		return uuid.Nil, internalErr(s.log, "Highlights: resolve active campaign failed", err)
	}
	if !ok {
		return uuid.Nil, errNoSuchHighlight()
	}
	return campaignID, nil
}

// HighlightStore is the storage surface the Highlight RPCs need; *storage.Store
// satisfies it. Every method is tenant-scoped.
type HighlightStore interface {
	ListHighlights(ctx context.Context, tenantID, voiceSessionID uuid.UUID) ([]storage.Highlight, error)
	GetHighlight(ctx context.Context, tenantID, id uuid.UUID) (storage.Highlight, error)
	PromoteHighlight(ctx context.Context, tenantID, id uuid.UUID) (storage.Highlight, error)
	DeleteHighlight(ctx context.Context, tenantID, id uuid.UUID) (string, error)
	// SetHighlightSoundKind records the GM's Add-sound choice on a PROMOTED
	// row (#312); a candidate (or missing/foreign) id is ErrNotFound.
	SetHighlightSoundKind(ctx context.Context, tenantID, id uuid.UUID, kind string) (storage.Highlight, error)
	// ResetHighlightImageEnrichmentForRetry atomically flips a promoted,
	// imageless Highlight whose enrichment settled as 'failed' or 'skipped' back
	// to 'pending' and clears any stale claim (#694). A row that is still
	// 'pending' (a live job may hold the claim) does not match: ErrNotFound.
	ResetHighlightImageEnrichmentForRetry(ctx context.Context, tenantID, id uuid.UUID) (storage.Highlight, error)
}

// ClipControl is the live manual-clip seam (#694): *session.Manager and
// *session.IntentControl both satisfy it.
type ClipControl interface {
	ClipHighlight(ctx context.Context, tenantID uuid.UUID, seconds int) (session.ClipResult, error)
}

var (
	_ ClipControl = (*session.Manager)(nil)
	_ ClipControl = (*session.IntentControl)(nil)
)

// highlightBlobs is the blob-seam surface the Highlight RPCs need (ADR-0048):
// DeleteHighlight drops the clip (and image, #311) before the row; ShareHighlight
// (#310) fetches the clip bytes to upload to Discord. *blob.Postgres satisfies it.
// Kept narrow so the RPC package carries no import of the concrete backend.
type highlightBlobs interface {
	Get(ctx context.Context, key string) (io.ReadCloser, blob.Meta, error)
	Delete(ctx context.Context, key string) error
}

// HighlightEnqueuer schedules the image-enrichment job PromoteHighlight fires
// (#311, ADR-0049). It is the same kind/payload/run_after adapter the Saver's
// purge scheduler uses; main.go wires *storage.Store behind it. A nil enqueuer
// (unwired, keyless tests) makes promotion skip enrichment — the promote itself
// still succeeds.
type HighlightEnqueuer interface {
	Enqueue(ctx context.Context, kind string, payload any, runAfter time.Time) error
}

// SetHighlights wires the Session Highlights read/mutate seam onto the
// SessionServer (#308). Called once at boot after the store + blob backend are
// built; the many NewSessionServer call sites keep their signature. Unwired, the
// Highlight RPCs report CodeUnimplemented. enqueue (#311) is the image-enrichment
// job scheduler PromoteHighlight fires; nil disables enrichment (promote still
// works).
func (s *SessionServer) SetHighlights(store HighlightStore, blobs highlightBlobs, enqueue HighlightEnqueuer) {
	s.highlights = store
	s.blobs = blobs
	s.enqueue = enqueue
}

// SetSoundEnrichment wires the sound-generation factory SetHighlightSound
// prechecks (#312): the RPC probes it once per call so a tenant without an
// ElevenLabs tts Provider Config gets an actionable CodeFailedPrecondition
// instead of a silently-forever-pending "generating…" state. Nil (unwired)
// makes SetHighlightSound report CodeUnimplemented.
func (s *SessionServer) SetSoundEnrichment(factory highlight.SoundGeneratorFactory) {
	s.soundFactory = factory
}

// SetImageEnrichment wires the image-generation factory RetryHighlightImage
// prechecks (#694): probing once per call turns an unconfigured Gemini provider
// into an actionable CodeFailedPrecondition at click time.
func (s *SessionServer) SetImageEnrichment(factory highlight.GeneratorFactory) {
	s.imageFactory = factory
}

// SetClips wires the live manual-clip control behind ClipHighlight (#694).
func (s *SessionServer) SetClips(ctl ClipControl) {
	s.clips = ctl
}

// SetOffSessionMetering wires the off-session metering seam (#658) so
// SetHighlightSound can refuse a request the generation job would only skip:
// the job runs with no one to tell, so an exhausted plan allowance has to be
// reported HERE, at the click. Nil (unwired) skips the precheck; the job gates
// itself either way.
func (s *SessionServer) SetOffSessionMetering(m *billing.OffSession) {
	s.metering = m
}

// notWired is the CodeUnimplemented error a Highlight RPC returns when the server
// was built without the highlight seam (web-standalone tests, keyless boots).
func (s *SessionServer) highlightsEnabled() error {
	if s.highlights == nil {
		return connect.NewError(connect.CodeUnimplemented, errors.New("highlights are not enabled on this server"))
	}
	return nil
}

// ListHighlights returns the tenant's Highlights for one Voice Session in the
// Active Campaign, newest moment first (#308). The Campaign is resolved server-side
// and the Voice Session MUST belong to it: an unparsable id, an unknown session, or
// a session in another campaign is CodeNotFound (it names nothing in the Active
// Campaign — the GenerateRecap posture), never CodeInvalidArgument. A session it
// owns with no highlights yields an empty list.
func (s *SessionServer) ListHighlights(
	ctx context.Context,
	req *connect.Request[managementv1.ListHighlightsRequest],
) (*connect.Response[managementv1.ListHighlightsResponse], error) {
	if err := s.highlightsEnabled(); err != nil {
		return nil, err
	}
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	sessionID, perr := uuid.Parse(req.Msg.GetVoiceSessionId())
	if perr != nil {
		return nil, errNoSuchHighlight() // a non-UUID id names no session
	}

	campaignID, err := s.activeCampaignForHighlight(ctx)
	if err != nil {
		return nil, err
	}
	// The session must belong to the Active Campaign, else it is cross-campaign and
	// NotFound (existence never leaked) — the same ownership check GenerateRecap runs.
	vs, gerr := s.store.GetVoiceSession(ctx, sessionID)
	if errors.Is(gerr, storage.ErrNotFound) {
		return nil, errNoSuchHighlight()
	}
	if gerr != nil {
		return nil, internalErr(s.log, "ListHighlights: load voice session failed", gerr)
	}
	if vs.CampaignID != campaignID {
		return nil, errNoSuchHighlight()
	}

	rows, err := s.highlights.ListHighlights(ctx, tenantID, sessionID)
	if err != nil {
		return nil, internalErr(s.log, "ListHighlights: store list failed", err)
	}
	out := make([]*managementv1.Highlight, 0, len(rows))
	for _, h := range rows {
		if pb := highlightFor(ctx, h); pb != nil {
			out = append(out, pb)
		}
	}
	return connect.NewResponse(&managementv1.ListHighlightsResponse{Highlights: out}), nil
}

// GetHighlight returns one Highlight by id, tenant- AND Active-Campaign-scoped
// (#308). A foreign-tenant, cross-campaign, unknown, or unparsable id is all the
// same CodeNotFound (existence never leaked).
func (s *SessionServer) GetHighlight(
	ctx context.Context,
	req *connect.Request[managementv1.GetHighlightRequest],
) (*connect.Response[managementv1.GetHighlightResponse], error) {
	if err := s.highlightsEnabled(); err != nil {
		return nil, err
	}
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	id, perr := uuid.Parse(req.Msg.GetId())
	if perr != nil {
		return nil, errNoSuchHighlight()
	}
	campaignID, err := s.activeCampaignForHighlight(ctx)
	if err != nil {
		return nil, err
	}

	h, err := s.highlights.GetHighlight(ctx, tenantID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, errNoSuchHighlight()
	}
	if err != nil {
		return nil, internalErr(s.log, "GetHighlight: store get failed", err)
	}
	if h.CampaignID != campaignID {
		return nil, errNoSuchHighlight() // cross-campaign: never leak that it exists
	}
	pb := highlightFor(ctx, h)
	if pb == nil {
		return nil, errNoSuchHighlight() // a candidate does not exist for a guest
	}
	return connect.NewResponse(&managementv1.GetHighlightResponse{Highlight: pb}), nil
}

// PromoteHighlight flips a candidate Highlight to 'promoted' within the tenant and
// Active Campaign (#308/#309), returning the updated row. Idempotent on the server.
// A foreign-tenant, cross-campaign, unknown, or unparsable id is CodeNotFound. The
// campaign ownership is checked BEFORE the mutation, so another campaign's row is
// never promoted. On a successful keep it enqueues AI image enrichment (#311)
// unless the Highlight is already enriched.
func (s *SessionServer) PromoteHighlight(
	ctx context.Context,
	req *connect.Request[managementv1.PromoteHighlightRequest],
) (*connect.Response[managementv1.PromoteHighlightResponse], error) {
	if err := s.highlightsEnabled(); err != nil {
		return nil, err
	}
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	id, perr := uuid.Parse(req.Msg.GetId())
	if perr != nil {
		return nil, errNoSuchHighlight()
	}
	campaignID, err := s.activeCampaignForHighlight(ctx)
	if err != nil {
		return nil, err
	}
	// Load first to check campaign ownership BEFORE mutating — a cross-campaign row
	// must never be promoted.
	existing, gerr := s.highlights.GetHighlight(ctx, tenantID, id)
	if errors.Is(gerr, storage.ErrNotFound) {
		return nil, errNoSuchHighlight()
	}
	if gerr != nil {
		return nil, internalErr(s.log, "PromoteHighlight: load row failed", gerr)
	}
	if existing.CampaignID != campaignID {
		return nil, errNoSuchHighlight()
	}

	h, err := s.highlights.PromoteHighlight(ctx, tenantID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, errNoSuchHighlight()
	}
	if err != nil {
		return nil, internalErr(s.log, "PromoteHighlight: store promote failed", err)
	}

	// Enqueue AI image enrichment (#311, ADR-0049): a promoted Highlight with no
	// image yet gets a background generation job. Skipped when already enriched
	// (an idempotent re-promote never re-spends) or when the enqueuer is unwired.
	// An enqueue failure is logged only — the promotion succeeded, and the boot
	// reconciliation sweep (#406, highlight.SweepEnrichmentReconciliation) is the
	// backstop: it re-enqueues enrichment for any promoted Highlight left imageless
	// with no live enrich job, so a lost enqueue here is recovered at next boot.
	// Failing the RPC here would wrongly report the keep as failed.
	if s.enqueue != nil && h.ImageKey == "" {
		payload, merr := highlight.MarshalEnrichImage(h.ID, tenantID)
		if merr != nil {
			s.log.Error("PromoteHighlight: marshal enrich payload failed", "err", merr, "highlight", h.ID)
		} else if eerr := s.enqueue.Enqueue(ctx, highlight.JobKindEnrichImage, json.RawMessage(payload), time.Now()); eerr != nil {
			s.log.Error("PromoteHighlight: enqueue image enrichment failed", "err", eerr, "highlight", h.ID)
		}
	}
	return connect.NewResponse(&managementv1.PromoteHighlightResponse{Highlight: toProtoHighlight(h)}), nil
}

// DeleteHighlight removes one Highlight and its clip within the tenant and Active
// Campaign (#308). Order is blob-then-row (ADR-0048): the row is loaded to read its
// clip_key AND check campaign ownership BEFORE removing anything, the clip is
// dropped through the seam (idempotent — an absent clip still deletes the row), then
// the row is removed. A foreign-tenant, cross-campaign, unknown, or unparsable id is
// CodeNotFound with no side effects.
func (s *SessionServer) DeleteHighlight(
	ctx context.Context,
	req *connect.Request[managementv1.DeleteHighlightRequest],
) (*connect.Response[managementv1.DeleteHighlightResponse], error) {
	if err := s.highlightsEnabled(); err != nil {
		return nil, err
	}
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	id, perr := uuid.Parse(req.Msg.GetId())
	if perr != nil {
		return nil, errNoSuchHighlight()
	}
	campaignID, err := s.activeCampaignForHighlight(ctx)
	if err != nil {
		return nil, err
	}

	// Load the row first so we have the clip key BEFORE removing anything, and so a
	// foreign-tenant / cross-campaign / unknown id is NotFound without side effects.
	h, err := s.highlights.GetHighlight(ctx, tenantID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, errNoSuchHighlight()
	}
	if err != nil {
		return nil, internalErr(s.log, "DeleteHighlight: load row failed", err)
	}
	if h.CampaignID != campaignID {
		return nil, errNoSuchHighlight() // cross-campaign: never delete, never leak existence
	}

	// Residual race, now backstopped (#406): an enrichment job can commit
	// SetHighlightImage between the load above and the blob deletes below, so the
	// image_key read there is stale-empty and the just-stored image blob would be
	// orphaned. Cheap shrink: re-read the row immediately before the blob deletes to
	// pick up a freshly-committed image_key, narrowing the window to the microseconds
	// between this read and the delete. A re-read failure is non-fatal — fall back to
	// the earlier snapshot and still delete the clip+row. Whatever image blob still
	// slips through this shrunk window is collected by the boot orphan sweep
	// (highlight.SweepEnrichmentReconciliation), so it is never permanently orphaned.
	if fresh, rerr := s.highlights.GetHighlight(ctx, tenantID, id); rerr == nil {
		h.ImageKey = fresh.ImageKey
		h.SoundKey = fresh.SoundKey
	}

	// Blob first (idempotent Delete): a missing clip must not block the row delete.
	// A Highlight owns up to three blobs — the audio clip, the generated image
	// (#311), and the generated sound (#312) — so drop all before the row
	// (ADR-0048). The image and sound keys are only present on enriched rows;
	// empty ones are skipped.
	if s.blobs != nil {
		if err := s.blobs.Delete(ctx, h.ClipKey); err != nil {
			return nil, internalErr(s.log, "DeleteHighlight: delete clip failed", err, "highlight", id)
		}
		if h.ImageKey != "" {
			if err := s.blobs.Delete(ctx, h.ImageKey); err != nil {
				return nil, internalErr(s.log, "DeleteHighlight: delete image failed", err, "highlight", id)
			}
		}
		if h.SoundKey != "" {
			if err := s.blobs.Delete(ctx, h.SoundKey); err != nil {
				return nil, internalErr(s.log, "DeleteHighlight: delete sound failed", err, "highlight", id)
			}
		}
	}
	if _, err := s.highlights.DeleteHighlight(ctx, tenantID, id); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, errNoSuchHighlight()
		}
		return nil, internalErr(s.log, "DeleteHighlight: delete row failed", err)
	}
	return connect.NewResponse(&managementv1.DeleteHighlightResponse{}), nil
}

// SetHighlightSound records the GM's "Add sound" choice on a promoted Highlight
// (#312, ADR-0004 amendment) and schedules the async generation. Kind "sting" or
// "music" clears any landed sound and enqueues JobKindEnrichSound (a re-run
// regenerates / changes the choice); kind "" removes the sound entirely —
// blob-then-row like every media delete (ADR-0048). A still-candidate row is
// CodeFailedPrecondition (sound is opt-in AFTER promotion); an unknown kind is
// CodeInvalidArgument; a foreign-tenant, cross-campaign, unknown, or unparsable
// id is CodeNotFound. An unconfigured tenant (no ElevenLabs tts Provider
// Config) is CodeFailedPrecondition BEFORE any row change, so the UI can say
// "configure ElevenLabs first" instead of pending forever. A Tenant whose plan
// allowance is exhausted is CodeResourceExhausted, likewise before any row
// change: the generation job would skip the paid step silently.
func (s *SessionServer) SetHighlightSound(
	ctx context.Context,
	req *connect.Request[managementv1.SetHighlightSoundRequest],
) (*connect.Response[managementv1.SetHighlightSoundResponse], error) {
	if err := s.highlightsEnabled(); err != nil {
		return nil, err
	}
	if s.soundFactory == nil || s.enqueue == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("sound enrichment is not enabled on this server"))
	}
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	kind := req.Msg.GetKind()
	if kind != "" && kind != storage.SoundKindSting && kind != storage.SoundKindMusic {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("kind must be \"sting\", \"music\", or empty"))
	}
	id, perr := uuid.Parse(req.Msg.GetId())
	if perr != nil {
		return nil, errNoSuchHighlight()
	}
	campaignID, err := s.activeCampaignForHighlight(ctx)
	if err != nil {
		return nil, err
	}

	// Load first: campaign ownership BEFORE any mutation, the old sound key for
	// the blob delete, and the promoted check for a precise error (the
	// conditional store UPDATE would fold "candidate" into NotFound).
	existing, gerr := s.highlights.GetHighlight(ctx, tenantID, id)
	if errors.Is(gerr, storage.ErrNotFound) {
		return nil, errNoSuchHighlight()
	}
	if gerr != nil {
		return nil, internalErr(s.log, "SetHighlightSound: load row failed", gerr)
	}
	if existing.CampaignID != campaignID {
		return nil, errNoSuchHighlight()
	}
	if existing.Status != storage.HighlightPromoted {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("promote the highlight before adding sound"))
	}

	// Configured precheck (#312): probing the factory costs one provider-config
	// read and turns "unconfigured" into an actionable error at click time. The
	// job re-checks anyway (the clean no-op), so a key revoked between here and
	// the generation still leaves the Highlight intact. Skipped for "" — removing
	// a sound must work even after the provider was unconfigured.
	if kind != "" {
		if _, ferr := s.soundFactory(ctx, tenantID); ferr != nil {
			if errors.Is(ferr, highlight.ErrSoundNotConfigured) {
				return nil, connect.NewError(connect.CodeFailedPrecondition,
					errors.New("sound generation requires an ElevenLabs tts provider configuration"))
			}
			if errors.Is(ferr, llmbuild.ErrNoPlatformKeyEntitlement) {
				return nil, connect.NewError(connect.CodeFailedPrecondition, gmError(llmbuild.ErrNoPlatformKeyEntitlement))
			}
			return nil, internalErr(s.log, "SetHighlightSound: probe sound factory failed", ferr)
		}
		// Allowance precheck (#658): this request schedules a paid generation it
		// does not run. Skipped for "" — removing a sound spends nothing.
		if s.metering != nil {
			if aerr := s.metering.Check(ctx, tenantID); aerr != nil {
				if ce, ok := paidRefusal(aerr); ok {
					return nil, ce
				}
				return nil, internalErr(s.log, "SetHighlightSound: allowance check failed", aerr)
			}
		}
	}

	// Blob first (ADR-0048): a previously landed asset is dropped for a re-run /
	// removal alike — the row update below clears the triad, and a re-generated
	// asset lands under the same deterministic key anyway. Idempotent Delete: an
	// absent blob must not block the update.
	if s.blobs != nil && existing.SoundKey != "" {
		if derr := s.blobs.Delete(ctx, existing.SoundKey); derr != nil {
			return nil, internalErr(s.log, "SetHighlightSound: delete previous sound failed", derr, "highlight", id)
		}
	}

	h, err := s.highlights.SetHighlightSoundKind(ctx, tenantID, id, kind)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, errNoSuchHighlight() // deleted (or demoted) between the read and the write
	}
	if err != nil {
		return nil, internalErr(s.log, "SetHighlightSound: store update failed", err)
	}

	// Enqueue the generation (ADR-0049). An enqueue failure is logged only — the
	// choice is recorded, and the boot reconciliation sweep re-enqueues any
	// promoted Highlight whose requested sound never landed (the PromoteHighlight
	// posture); failing the RPC here would wrongly report the choice as refused.
	if kind != "" {
		payload, merr := highlight.MarshalEnrichSound(h.ID, tenantID, kind)
		if merr != nil {
			s.log.Error("SetHighlightSound: marshal enrich payload failed", "err", merr, "highlight", h.ID)
		} else if eerr := s.enqueue.Enqueue(ctx, highlight.JobKindEnrichSound, json.RawMessage(payload), time.Now()); eerr != nil {
			s.log.Error("SetHighlightSound: enqueue sound enrichment failed", "err", eerr, "highlight", h.ID)
		}
	}
	return connect.NewResponse(&managementv1.SetHighlightSoundResponse{Highlight: toProtoHighlight(h)}), nil
}

const (
	reasonTapeDisabled     = "tape_disabled"
	reasonNoConsentedAudio = "no_consented_audio"
)

// ClipHighlight cuts the last 15–120 seconds (default 45s) of consented audio
// from the live Rollover Tape as a Highlight Candidate (#694): the web form of
// `/clip [seconds]`.
func (s *SessionServer) ClipHighlight(
	ctx context.Context,
	req *connect.Request[managementv1.ClipHighlightRequest],
) (*connect.Response[managementv1.ClipHighlightResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if s.clips == nil {
		return nil, errActionUnwired("clip")
	}
	if err := s.requireSessionInScope(ctx, tenantID); err != nil {
		return nil, err
	}
	res, err := s.clips.ClipHighlight(ctx, tenantID, int(req.Msg.GetSeconds()))
	switch {
	case errors.Is(err, session.ErrTapeDisabled):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonTapeDisabled,
			"Session Highlights rollover tape is disabled for this campaign")
	case errors.Is(err, session.ErrNoConsentedAudio):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonNoConsentedAudio,
			"no consented audio is buffered in that clip window yet")
	case err != nil:
		return nil, s.controlErr("ClipHighlight", err)
	}
	return connect.NewResponse(&managementv1.ClipHighlightResponse{
		Seconds: int32(res.Seconds),
	}), nil
}

// RetryHighlightImage re-enqueues AI scene image enrichment for a promoted,
// imageless Highlight whose previous enrichment settled as "failed" or
// "skipped" (#694, #683). It refuses — with no side effects — while enrichment
// is still "pending" (a job may be running and holding the claim) or once an
// image has landed, so a retry can never start a second concurrent paid
// generation (#406). Prechecks Gemini configuration and plan allowance up
// front (mirroring SetHighlightSound), then resets the row with ONE atomic
// conditional UPDATE so concurrent retries (a double-click, two tabs) enqueue
// at most one job.
func (s *SessionServer) RetryHighlightImage(
	ctx context.Context,
	req *connect.Request[managementv1.RetryHighlightImageRequest],
) (*connect.Response[managementv1.RetryHighlightImageResponse], error) {
	if err := s.highlightsEnabled(); err != nil {
		return nil, err
	}
	if s.imageFactory == nil || s.enqueue == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("image enrichment retry is not enabled on this server"))
	}
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	id, perr := uuid.Parse(req.Msg.GetId())
	if perr != nil {
		return nil, errNoSuchHighlight()
	}
	campaignID, err := s.activeCampaignForHighlight(ctx)
	if err != nil {
		return nil, err
	}

	existing, gerr := s.highlights.GetHighlight(ctx, tenantID, id)
	if errors.Is(gerr, storage.ErrNotFound) {
		return nil, errNoSuchHighlight()
	}
	if gerr != nil {
		return nil, internalErr(s.log, "RetryHighlightImage: load row failed", gerr)
	}
	if existing.CampaignID != campaignID {
		return nil, errNoSuchHighlight()
	}
	if existing.Status != storage.HighlightPromoted {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("promote the highlight before retrying image generation"))
	}
	if existing.ImageKey != "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("highlight already has a generated image"))
	}
	// Only a SETTLED failure is retryable. "pending" means the post-promotion
	// job (or a previous retry) may still be running and holding the claim;
	// refusing here — before any provider probe or allowance read — keeps the
	// refusal free of side effects. The atomic reset below re-checks this.
	if !retryableImageStatus(existing.ImageEnrichmentStatus) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("image generation is already in progress"))
	}

	// Configured precheck (#694): probe the factory up front so a missing Gemini
	// configuration surfaces an actionable error at click time instead of
	// silently skipping again.
	if _, _, ferr := s.imageFactory(ctx, tenantID); ferr != nil {
		if errors.Is(ferr, highlight.ErrImageNotConfigured) {
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				errors.New("image generation requires a Gemini provider configuration"))
		}
		if errors.Is(ferr, llmbuild.ErrNoPlatformKeyEntitlement) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, gmError(llmbuild.ErrNoPlatformKeyEntitlement))
		}
		return nil, internalErr(s.log, "RetryHighlightImage: probe image factory failed", ferr)
	}
	// Allowance precheck (#658/#694): refuse up front if plan allowance or
	// platform ceiling is exhausted.
	if s.metering != nil {
		if aerr := s.metering.Check(ctx, tenantID); aerr != nil {
			if ce, ok := paidRefusal(aerr); ok {
				return nil, ce
			}
			return nil, internalErr(s.log, "RetryHighlightImage: allowance check failed", aerr)
		}
	}

	// One atomic conditional UPDATE: it re-checks promoted + imageless +
	// settled-status under the row lock and clears the stale claim in the same
	// statement. Zero rows means the state moved since the read above (another
	// retry won the race, or an image landed): refuse rather than enqueue a
	// duplicate job.
	h, rerr := s.highlights.ResetHighlightImageEnrichmentForRetry(ctx, tenantID, id)
	if errors.Is(rerr, storage.ErrNotFound) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("image generation is already in progress"))
	}
	if rerr != nil {
		return nil, internalErr(s.log, "RetryHighlightImage: reset enrichment status failed", rerr)
	}

	payload, merr := highlight.MarshalEnrichImage(id, tenantID)
	if merr != nil {
		return nil, internalErr(s.log, "RetryHighlightImage: marshal enrich payload failed", merr)
	}
	if eerr := s.enqueue.Enqueue(ctx, highlight.JobKindEnrichImage, json.RawMessage(payload), time.Now()); eerr != nil {
		// The row now reads 'pending' with no job behind it; the boot
		// reconciliation sweep (ListPromotedHighlightsNeedingEnrichment) re-enqueues
		// exactly that shape, so the retry is not lost — but report the failure.
		return nil, internalErr(s.log, "RetryHighlightImage: enqueue image enrichment failed", eerr)
	}

	return connect.NewResponse(&managementv1.RetryHighlightImageResponse{
		Highlight: toProtoHighlight(h),
	}), nil
}

// retryableImageStatus reports whether a Highlight's image enrichment has
// settled into a state the GM may manually retry (#694).
func retryableImageStatus(status string) bool {
	return status == storage.EnrichmentFailed || status == storage.EnrichmentSkipped
}

// toProtoHighlight maps a storage.Highlight onto its wire view (#308). clip_key
// is deliberately omitted (an internal blob-seam detail); promoted_at is set only
// once the row is promoted.
// highlightFor renders a Highlight for the caller, or nil when they must not
// see it. A GM sees every row. A Campaign Guest (ADR-0065) sees PROMOTED
// Highlights only — a Highlight Candidate is the GM's private curation
// (ADR-0051) and does not exist for them — and without the speakers' Discord
// ids and the classifier's score, which are the GM's working data. The
// excerpt stays: it is the caption of the clip highlights.read lets them play,
// the same words spoken.
func highlightFor(ctx context.Context, h storage.Highlight) *managementv1.Highlight {
	if _, guest := auth.Guest(ctx); !guest {
		return toProtoHighlight(h)
	}
	if h.Status != storage.HighlightPromoted {
		return nil
	}
	pb := toProtoHighlight(h)
	pb.SpeakerIds = nil
	pb.Score = 0
	return pb
}

func toProtoHighlight(h storage.Highlight) *managementv1.Highlight {
	pb := &managementv1.Highlight{
		Id:              h.ID.String(),
		VoiceSessionId:  h.VoiceSessionID.String(),
		CampaignId:      h.CampaignID.String(),
		Status:          h.Status,
		StartsAt:        timestamppb.New(h.StartsAt),
		EndsAt:          timestamppb.New(h.EndsAt),
		Score:           h.Score,
		Excerpt:         h.Excerpt,
		Reason:          h.Reason,
		SpeakerIds:      h.SpeakerIDs,
		ClipContentType: h.ClipContentType,
		ClipSizeBytes:   h.ClipSizeBytes,
		// Image fields (#311): content type + size are exposed so the UI knows an
		// image exists and its type; image_key is deliberately omitted (an internal
		// blob-seam detail, the clip_key posture). Empty when no image yet.
		ImageContentType:      h.ImageContentType,
		ImageSizeBytes:        h.ImageSizeBytes,
		ImageEnrichmentStatus: h.ImageEnrichmentStatus,
		// Sound fields (#312): kind + content type + size + requested-at, so the
		// UI can render the choice, the pending state, and the player; sound_key
		// is deliberately omitted (the clip_key posture).
		SoundKind:        h.SoundKind,
		SoundContentType: h.SoundContentType,
		SoundSizeBytes:   h.SoundSizeBytes,
		CreatedAt:        timestamppb.New(h.CreatedAt),
	}
	if h.SoundRequestedAt != nil {
		pb.SoundRequestedAt = timestamppb.New(*h.SoundRequestedAt)
	}
	if h.PromotedAt != nil {
		pb.PromotedAt = timestamppb.New(*h.PromotedAt)
	}
	return pb
}

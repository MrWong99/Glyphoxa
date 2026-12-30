package rpc

import (
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Voice Session Audio Recordings RPCs (ADR-0081) on SessionService:
// StartRecording / StopRecording drive the live-session audio recorder through
// RecordingControl (the in-process *session.Manager in all mode, or the
// claim-plane *session.IntentControl relay in split web mode); ListRecordings
// and DeleteRecording read and remove persisted recordings and their encrypted
// Ogg/Opus chunk blobs.
//
// All four RPCs are strictly GM-only: the guest gate in internal/auth rejects
// Campaign Guests before the handler runs, and each handler repeats the check
// as defense-in-depth. Internal blob keys are never exposed on the wire.

const (
	// Machine-readable Glyphoxa-Error-Reason values for recording refusals.
	// The web client translates on these: do not reword.
	reasonRecordingAlreadyActive = "recording_already_active"
	reasonNoActiveRecording      = "no_active_recording"
	reasonRecordingUnavailable   = "recording_unavailable"
	reasonRecordingQuotaExceeded = "recording_quota_exceeded"

	// recordingBlobDeleteTimeout bounds the cancel-immune best-effort chunk
	// blob cleanup that runs after TakeRecording commits.
	recordingBlobDeleteTimeout = 30 * time.Second
)

// RecordingControl is the live-session audio recording control seam (ADR-0081).
// *session.Manager (all mode) and *session.IntentControl (split web mode) both
// satisfy it.
type RecordingControl interface {
	StartRecording(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionRecording, error)
	StopRecording(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionRecording, error)
}

// RecordingStore is the persistence surface the recording RPCs and GetSession's
// active_recording read model need; *storage.Store satisfies it.
type RecordingStore interface {
	ListCampaignRecordings(ctx context.Context, tenantID, campaignID uuid.UUID, voiceSessionID *uuid.UUID) ([]storage.VoiceSessionRecording, error)
	GetActiveRecordingForSession(ctx context.Context, voiceSessionID uuid.UUID) (storage.VoiceSessionRecording, error)
	TakeRecording(ctx context.Context, tenantID, campaignID, id uuid.UUID) (blobKeys []string, err error)
}

// RecordingBlobs is the narrow blob-delete seam DeleteRecording uses to drop
// chunk blobs after TakeRecording commits (ADR-0048). blob.Store satisfies it.
type RecordingBlobs interface {
	Delete(ctx context.Context, key string) error
}

var (
	_ RecordingStore = (*storage.Store)(nil)
	_ RecordingBlobs = blob.Store(nil)
)

// SetRecordings wires the Voice Session Audio Recordings control, store, and
// blob seams onto SessionServer (ADR-0081). Called once at boot; unwired,
// StartRecording/StopRecording/ListRecordings/DeleteRecording report
// CodeUnimplemented and GetSession reports no active_recording.
func (s *SessionServer) SetRecordings(ctl RecordingControl, store RecordingStore, blobs RecordingBlobs) {
	s.recordings = ctl
	s.recordingStore = store
	s.recordingBlobs = blobs
}

// errRecordingsGMOnly is the defense-in-depth refusal when a Campaign Guest
// reaches any recording RPC directly.
func errRecordingsGMOnly() *connect.Error {
	return connect.NewError(connect.CodePermissionDenied, errors.New("session recordings are restricted to the campaign GM"))
}

// recordingControlErr maps a StartRecording or StopRecording control failure
// onto its Connect status code and Glyphoxa-Error-Reason header.
func (s *SessionServer) recordingControlErr(op string, err error) error {
	var quotaEx *limits.ExceededError
	switch {
	case errors.Is(err, recording.ErrAlreadyActive), errors.Is(err, storage.ErrRecordingActive):
		return reasonErr(connect.CodeAlreadyExists, reasonRecordingAlreadyActive,
			"a recording is already active for this voice session")
	case errors.Is(err, recording.ErrNotActive):
		return reasonErr(connect.CodeFailedPrecondition, reasonNoActiveRecording,
			"no recording is currently active for this voice session")
	case errors.Is(err, recording.ErrCodecUnavailable):
		return reasonErr(connect.CodeFailedPrecondition, reasonRecordingUnavailable,
			"session recording is unavailable on this server")
	case errors.Is(err, recording.ErrQuotaExceeded):
		return reasonErr(connect.CodeResourceExhausted, reasonRecordingQuotaExceeded,
			"storage quota reached; delete older recordings or highlights to free space")
	case errors.As(err, &quotaEx):
		ce := reasonErr(connect.CodeResourceExhausted, reasonRecordingQuotaExceeded,
			"storage quota reached; delete older recordings or highlights to free space")
		if quotaEx.Resource != "" {
			ce.Meta().Set(limits.LimitHeader, string(quotaEx.Resource))
		}
		return ce
	default:
		// Shares ErrNoActiveSession (no_active_session), ErrControlPending
		// (CodeUnavailable + control_pending), ErrSplitMode, and CodeInternal
		// mapping with ClipHighlight and SetScene.
		return s.controlErr(op, err)
	}
}

// StartRecording begins a GM-controlled, consent-gated Ogg/Opus audio
// recording of the live Voice Session. Strictly GM-only and Campaign-scoped.
func (s *SessionServer) StartRecording(
	ctx context.Context,
	_ *connect.Request[managementv1.StartRecordingRequest],
) (*connect.Response[managementv1.StartRecordingResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if _, isGuest := auth.Guest(ctx); isGuest {
		return nil, errRecordingsGMOnly()
	}
	if s.recordings == nil {
		return nil, errActionUnwired("recording")
	}
	if err := s.requireSessionInScope(ctx, tenantID); err != nil {
		return nil, err
	}

	rec, err := s.recordings.StartRecording(ctx, tenantID)
	if err != nil {
		return nil, s.recordingControlErr("StartRecording", err)
	}
	if rec.CampaignID != uuid.Nil {
		auth.NoteResolvedCampaign(ctx, rec.CampaignID)
	}
	if rec.ID != uuid.Nil {
		auth.NoteAuditTarget(ctx, "recording_id", rec.ID.String())
	}
	return connect.NewResponse(&managementv1.StartRecordingResponse{
		Recording: toProtoRecording(rec),
	}), nil
}

// StopRecording stops and finalizes the active audio recording of the live
// Voice Session, returning the finalized Recording metadata. Strictly GM-only
// and Campaign-scoped.
func (s *SessionServer) StopRecording(
	ctx context.Context,
	_ *connect.Request[managementv1.StopRecordingRequest],
) (*connect.Response[managementv1.StopRecordingResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if _, isGuest := auth.Guest(ctx); isGuest {
		return nil, errRecordingsGMOnly()
	}
	if s.recordings == nil {
		return nil, errActionUnwired("recording")
	}
	if err := s.requireSessionInScope(ctx, tenantID); err != nil {
		return nil, err
	}

	rec, err := s.recordings.StopRecording(ctx, tenantID)
	if err != nil {
		return nil, s.recordingControlErr("StopRecording", err)
	}
	if rec.CampaignID != uuid.Nil {
		auth.NoteResolvedCampaign(ctx, rec.CampaignID)
	}
	if rec.ID != uuid.Nil {
		auth.NoteAuditTarget(ctx, "recording_id", rec.ID.String())
	}
	return connect.NewResponse(&managementv1.StopRecordingResponse{
		Recording: toProtoRecording(rec),
	}), nil
}

// ListRecordings returns the resolved Campaign's Session Recordings
// newest-first, optionally filtered to one Voice Session UUID. Expired
// finalized/failed recordings awaiting the periodic purge loop are omitted so
// the UI never displays unstreamable rows. Strictly GM-only; read-only.
func (s *SessionServer) ListRecordings(
	ctx context.Context,
	req *connect.Request[managementv1.ListRecordingsRequest],
) (*connect.Response[managementv1.ListRecordingsResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if _, isGuest := auth.Guest(ctx); isGuest {
		return nil, errRecordingsGMOnly()
	}
	if s.recordingStore == nil {
		return nil, errActionUnwired("recording")
	}

	var sessionIDPtr *uuid.UUID
	if raw := strings.TrimSpace(req.Msg.GetVoiceSessionId()); raw != "" {
		sid, perr := uuid.Parse(raw)
		if perr != nil || sid == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("voice_session_id must be a UUID"))
		}
		sessionIDPtr = &sid
	}

	campaignID, ok, err := s.searchCampaign(ctx)
	if err != nil {
		return nil, internalErr(s.log, "ListRecordings: resolve active campaign failed", err)
	}
	if !ok {
		return connect.NewResponse(&managementv1.ListRecordingsResponse{}), nil
	}

	rows, err := s.recordingStore.ListCampaignRecordings(ctx, tenantID, campaignID, sessionIDPtr)
	if err != nil {
		return nil, internalErr(s.log, "ListRecordings: store list failed", err, "campaign_id", campaignID)
	}

	now := time.Now().UTC()
	out := make([]*managementv1.Recording, 0, len(rows))
	for _, r := range rows {
		if r.Status != storage.RecordingStatusRecording && !r.ExpiresAt.IsZero() && !r.ExpiresAt.After(now) {
			continue
		}
		if pb := toProtoRecording(r); pb != nil {
			out = append(out, pb)
		}
	}
	return connect.NewResponse(&managementv1.ListRecordingsResponse{
		Recordings: out,
	}), nil
}

// DeleteRecording permanently removes a finalized ("ready" or "failed")
// Session Recording and its encrypted audio chunks. Rows are deleted atomically
// first via TakeRecording (refusing an active recording with
// CodeFailedPrecondition + recording_already_active); chunk blobs are then
// dropped best-effort under a cancel-immune 30s timeout with any leftover
// blobs reclaimed by the orphan blob sweep. Strictly GM-only.
func (s *SessionServer) DeleteRecording(
	ctx context.Context,
	req *connect.Request[managementv1.DeleteRecordingRequest],
) (*connect.Response[managementv1.DeleteRecordingResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if _, isGuest := auth.Guest(ctx); isGuest {
		return nil, errRecordingsGMOnly()
	}
	if s.recordingStore == nil {
		return nil, errActionUnwired("recording")
	}

	id, perr := uuid.Parse(req.Msg.GetId())
	if perr != nil || id == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid recording id"))
	}

	campaign, err := s.startCampaign(ctx)
	if errors.Is(err, errCampaignArchived) {
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonCampaignArchived, "campaign is archived")
	}
	if errors.Is(err, storage.ErrNotFound) {
		if _, scoped := auth.RequestedCampaign(ctx); scoped {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("campaign not found"))
		}
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no active campaign"))
	}
	if err != nil {
		return nil, internalErr(s.log, "DeleteRecording: resolve active campaign failed", err, "recording_id", id)
	}

	blobKeys, err := s.recordingStore.TakeRecording(ctx, tenantID, campaign.ID, id)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return nil, connect.NewError(connect.CodeNotFound, errors.New("recording not found"))
	case errors.Is(err, storage.ErrRecordingActive):
		return nil, reasonErr(connect.CodeFailedPrecondition, reasonRecordingAlreadyActive,
			"cannot delete an active recording; stop it first")
	case err != nil:
		return nil, internalErr(s.log, "DeleteRecording: take recording failed", err, "campaign_id", campaign.ID, "recording_id", id)
	}

	// Best-effort chunk blob deletion under a cancel-immune 30s timeout: the
	// DB rows are already gone, so client disconnects must not abort cleanup,
	// and any failed delete is logged and reclaimed by SweepOrphanedBlobs.
	blobs := s.recordingBlobs
	if blobs == nil {
		blobs = s.blobs
	}
	if blobs != nil && len(blobKeys) > 0 {
		dropCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordingBlobDeleteTimeout)
		defer cancel()
		for _, key := range blobKeys {
			if key == "" {
				continue
			}
			if derr := blobs.Delete(dropCtx, key); derr != nil {
				s.log.Warn("DeleteRecording: blob delete deferred to orphan sweep",
					"recording_id", id, "campaign_id", campaign.ID, "key", key, "err", derr)
			}
		}
	}

	auth.NoteAuditTarget(ctx, "recording_id", id.String())
	return connect.NewResponse(&managementv1.DeleteRecordingResponse{}), nil
}

// activeRecording reads the live session's active audio recording from durable
// storage for GetSession (ADR-0081). DB-backed reload truth for both all mode
// and split web mode; never called from getGuestSession. A missing recording
// or a store error returns nil (errors are logged) so the Session screen still
// loads and the next poll corrects it (matching standInIDs and partyMarker).
func (s *SessionServer) activeRecording(ctx context.Context, sessionID uuid.UUID) *managementv1.ActiveRecording {
	if s.recordingStore == nil || sessionID == uuid.Nil {
		return nil
	}
	rec, err := s.recordingStore.GetActiveRecordingForSession(ctx, sessionID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		s.log.Warn("GetSession: read active recording failed", "session_id", sessionID, "err", err)
		return nil
	}
	if rec.ID == uuid.Nil {
		return nil
	}
	pb := &managementv1.ActiveRecording{
		Id: rec.ID.String(),
	}
	if !rec.StartedAt.IsZero() {
		pb.StartedAt = timestamppb.New(rec.StartedAt)
	}
	return pb
}

// toProtoRecording maps a storage.VoiceSessionRecording onto its wire view.
// Internal blob keys are never exposed.
func toProtoRecording(r storage.VoiceSessionRecording) *managementv1.Recording {
	if r.ID == uuid.Nil {
		return nil
	}
	contentType := r.ContentType
	if contentType == "" {
		contentType = "audio/ogg"
	}
	pb := &managementv1.Recording{
		Id:             r.ID.String(),
		VoiceSessionId: r.VoiceSessionID.String(),
		CampaignId:     r.CampaignID.String(),
		Status:         r.Status,
		ContentType:    contentType,
		SizeBytes:      r.SizeBytes,
		DurationMs:     r.DurationMs,
		LastError:      r.LastError,
	}
	if !r.StartedAt.IsZero() {
		pb.StartedAt = timestamppb.New(r.StartedAt)
	}
	if r.EndedAt != nil && !r.EndedAt.IsZero() {
		pb.EndedAt = timestamppb.New(*r.EndedAt)
	}
	if !r.ExpiresAt.IsZero() {
		pb.ExpiresAt = timestamppb.New(r.ExpiresAt)
	}
	if !r.CreatedAt.IsZero() {
		pb.CreatedAt = timestamppb.New(r.CreatedAt)
	}
	return pb
}

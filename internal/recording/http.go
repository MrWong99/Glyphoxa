package recording

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// AudioStore is the narrow read surface [AudioServer] requires; *storage.Store
// satisfies it.
type AudioStore interface {
	GetRecording(ctx context.Context, tenantID, id uuid.UUID) (storage.VoiceSessionRecording, error)
	ListRecordingChunks(ctx context.Context, recordingID uuid.UUID) ([]storage.RecordingChunk, error)
}

var _ AudioStore = (*storage.Store)(nil)

// CampaignResolver resolves the request's Active Campaign server-side (matching
// highlight.CampaignResolver / *rpc.SessionServer.ResolveActiveCampaign). A nil
// resolver leaves scoping tenant-only.
type CampaignResolver func(ctx context.Context) (uuid.UUID, bool, error)

// AudioServer serves finalized Voice Session audio recordings at
// GET /api/v1/recordings/{id}/audio (`?campaign=<uuid>`, `?download=1`).
//
// Access is strictly GM-only: Campaign Guests receive 404 (defense-in-depth
// alongside omission from the guest mount policy). Bytes stream via
// [ChunkedReadSeeker] + [http.ServeContent] for full RFC 9110 Range / 206
// Partial Content / 304 Not Modified support with O(1 chunk) RAM.
type AudioServer struct {
	store   AudioStore
	blobs   blob.Store
	resolve CampaignResolver
	log     *slog.Logger
	now     func() time.Time
}

// NewAudioServer constructs an [AudioServer]. A nil resolve disables campaign
// scoping (tenant-only). A nil log falls back to [slog.Default].
func NewAudioServer(store AudioStore, blobs blob.Store, resolve CampaignResolver, log *slog.Logger) *AudioServer {
	if log == nil {
		log = slog.Default()
	}
	return &AudioServer{
		store:   store,
		blobs:   blobs,
		resolve: resolve,
		log:     log,
		now:     time.Now,
	}
}

// ServeHTTP delegates to [AudioServer.ServeAudio] so AudioServer implements
// [http.Handler].
func (s *AudioServer) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	s.ServeAudio(w, req)
}

// ServeAudio streams a finalized recording's concatenated Ogg/Opus audio with
// Range and conditional-request support.
func (s *AudioServer) ServeAudio(w http.ResponseWriter, req *http.Request) {
	tenantID, ok := auth.TenantID(req.Context())
	if !ok {
		http.Error(w, "unauthenticated", http.StatusUnauthorized)
		return
	}
	// Strictly GM-only defense-in-depth: Campaign Guests never access session
	// recordings and get 404 so existence is never leaked.
	if _, guest := auth.Guest(req.Context()); guest {
		http.NotFound(w, req)
		return
	}

	id, err := uuid.Parse(req.PathValue("id"))
	if err != nil {
		http.NotFound(w, req)
		return
	}

	rec, err := s.store.GetRecording(req.Context(), tenantID, id)
	if errors.Is(err, storage.ErrNotFound) {
		http.NotFound(w, req)
		return
	}
	if err != nil {
		s.log.Error("recording audio: load row", "err", err, "recording", id)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// Campaign scoping: a recording belonging to another campaign than the
	// resolved Active Campaign is 404 (existence never leaked).
	if s.resolve != nil {
		campaignID, ok, rerr := s.resolve(req.Context())
		if rerr != nil {
			s.log.Error("recording audio: resolve active campaign", "err", rerr, "recording", id)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if !ok || rec.CampaignID != campaignID {
			http.NotFound(w, req)
			return
		}
	}

	// Only finalized, non-expired recordings are streamable.
	if rec.Status != storage.RecordingStatusReady {
		http.NotFound(w, req)
		return
	}
	if !rec.ExpiresAt.IsZero() && !rec.ExpiresAt.After(s.now()) {
		http.NotFound(w, req)
		return
	}

	modTime := rec.CreatedAt
	if rec.EndedAt != nil && !rec.EndedAt.IsZero() {
		modTime = *rec.EndedAt
	}

	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", blob.ServeCSP)
	h.Set("Cache-Control", "private, no-cache")

	etag := blob.ServeETag("recording/"+rec.ID.String(), modTime)
	h.Set("ETag", etag)
	if !modTime.IsZero() {
		h.Set("Last-Modified", modTime.UTC().Format(http.TimeFormat))
	}

	contentType := rec.ContentType
	if contentType == "" {
		contentType = "audio/ogg"
	}
	h.Set("Content-Type", contentType)

	filename := recordingFilename(rec.StartedAt, rec.ID)
	if req.URL.Query().Get("download") == "1" {
		h.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	} else {
		h.Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s"`, filename))
	}

	// Answer conditional revalidation before listing or fetching chunks.
	if recordingNotModified(req, etag, modTime) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	chunks, err := s.store.ListRecordingChunks(req.Context(), rec.ID)
	if err != nil {
		clearAudioValidators(h)
		s.log.Error("recording audio: list chunks", "err", err, "recording", id)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if len(chunks) == 0 {
		clearAudioValidators(h)
		http.NotFound(w, req)
		return
	}

	refs := make([]ChunkRef, len(chunks))
	for i, c := range chunks {
		refs[i] = ChunkRef{
			BlobKey:    c.BlobKey,
			ByteOffset: c.ByteOffset,
			SizeBytes:  c.SizeBytes,
		}
	}

	rs, err := NewChunkedReadSeeker(req.Context(), s.blobs, refs)
	if err != nil {
		clearAudioValidators(h)
		s.log.Error("recording audio: init chunk reader", "err", err, "recording", id)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	defer rs.Close()

	http.ServeContent(w, req, "", modTime, rs)
}

func recordingFilename(startedAt time.Time, id uuid.UUID) string {
	date := startedAt.UTC().Format("2006-01-02")
	shortID := id.String()[:8]
	return fmt.Sprintf("recording-%s-%s.ogg", date, shortID)
}

func recordingNotModified(req *http.Request, etag string, modTime time.Time) bool {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return false
	}
	if req.Header.Get("Range") != "" {
		return false
	}
	if inm := req.Header.Get("If-None-Match"); inm != "" {
		for _, candidate := range strings.Split(inm, ",") {
			candidate = strings.TrimSpace(candidate)
			if candidate == "*" || strings.TrimPrefix(candidate, "W/") == etag {
				return true
			}
		}
		return false
	}
	ims := req.Header.Get("If-Modified-Since")
	if ims == "" || modTime.IsZero() {
		return false
	}
	t, err := http.ParseTime(ims)
	if err != nil {
		return false
	}
	return !modTime.Truncate(time.Second).After(t)
}

func clearAudioValidators(h http.Header) {
	h.Del("ETag")
	h.Del("Last-Modified")
	h.Del("Content-Disposition")
	h.Set("Cache-Control", "no-store")
}

package recording

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type fakeAudioStore struct {
	recs           map[uuid.UUID]storage.VoiceSessionRecording
	chunks         map[uuid.UUID][]storage.RecordingChunk
	listChunkCalls atomic.Int32
}

func (s *fakeAudioStore) GetRecording(_ context.Context, tenantID, id uuid.UUID) (storage.VoiceSessionRecording, error) {
	r, ok := s.recs[id]
	if !ok || r.TenantID != tenantID {
		return storage.VoiceSessionRecording{}, storage.ErrNotFound
	}
	return r, nil
}

func (s *fakeAudioStore) ListRecordingChunks(_ context.Context, recordingID uuid.UUID) ([]storage.RecordingChunk, error) {
	s.listChunkCalls.Add(1)
	return append([]storage.RecordingChunk(nil), s.chunks[recordingID]...), nil
}

func TestAudioServerAccessControlAndScoping(t *testing.T) {
	tenantID := uuid.New()
	otherTenantID := uuid.New()
	campaignID := uuid.New()
	otherCampaignID := uuid.New()
	recID := uuid.New()
	now := time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)
	endedAt := now.Add(-1 * time.Hour)

	blobs, refs, full := makeChunkFixture(t, []int{100, 100})
	storageChunks := make([]storage.RecordingChunk, len(refs))
	for i, ref := range refs {
		storageChunks[i] = storage.RecordingChunk{
			RecordingID: recID,
			Seq:         i,
			BlobKey:     ref.BlobKey,
			ByteOffset:  ref.ByteOffset,
			SizeBytes:   ref.SizeBytes,
		}
	}

	makeRec := func(status string, expiresAt time.Time) storage.VoiceSessionRecording {
		return storage.VoiceSessionRecording{
			ID:          recID,
			TenantID:    tenantID,
			CampaignID:  campaignID,
			Status:      status,
			ContentType: "audio/ogg",
			StartedAt:   endedAt.Add(-30 * time.Minute),
			EndedAt:     &endedAt,
			ExpiresAt:   expiresAt,
			CreatedAt:   endedAt.Add(-30 * time.Minute),
		}
	}

	store := &fakeAudioStore{
		recs:   map[uuid.UUID]storage.VoiceSessionRecording{recID: makeRec(storage.RecordingStatusReady, now.Add(24*time.Hour))},
		chunks: map[uuid.UUID][]storage.RecordingChunk{recID: storageChunks},
	}

	newMux := func(resolve CampaignResolver) *http.ServeMux {
		srv := NewAudioServer(store, blobs, resolve, nil)
		srv.now = func() time.Time { return now }
		mux := http.NewServeMux()
		mux.Handle("GET /api/v1/recordings/{id}/audio", srv)
		return mux
	}

	resolveSame := func(context.Context) (uuid.UUID, bool, error) { return campaignID, true, nil }
	resolveOther := func(context.Context) (uuid.UUID, bool, error) { return otherCampaignID, true, nil }

	t.Run("missing_tenant_401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/"+recID.String()+"/audio", nil)
		rec := httptest.NewRecorder()
		newMux(resolveSame).ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("campaign_guest_404", func(t *testing.T) {
		ctx := auth.WithTenant(context.Background(), tenantID)
		ctx = auth.WithGuest(ctx, auth.GuestScope{CampaignID: campaignID})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/"+recID.String()+"/audio", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		newMux(resolveSame).ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("guest status = %d, want 404", rec.Code)
		}
	})

	t.Run("invalid_uuid_404", func(t *testing.T) {
		ctx := auth.WithTenant(context.Background(), tenantID)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/not-a-uuid/audio", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		newMux(resolveSame).ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("invalid uuid status = %d, want 404", rec.Code)
		}
	})

	t.Run("foreign_tenant_404", func(t *testing.T) {
		ctx := auth.WithTenant(context.Background(), otherTenantID)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/"+recID.String()+"/audio", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		newMux(resolveSame).ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("foreign tenant status = %d, want 404", rec.Code)
		}
	})

	t.Run("wrong_campaign_404", func(t *testing.T) {
		ctx := auth.WithTenant(context.Background(), tenantID)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/"+recID.String()+"/audio", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		newMux(resolveOther).ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("wrong campaign status = %d, want 404", rec.Code)
		}
	})

	t.Run("not_ready_404", func(t *testing.T) {
		store.recs[recID] = makeRec(storage.RecordingStatusRecording, now.Add(24*time.Hour))
		defer func() { store.recs[recID] = makeRec(storage.RecordingStatusReady, now.Add(24*time.Hour)) }()

		ctx := auth.WithTenant(context.Background(), tenantID)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/"+recID.String()+"/audio", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		newMux(resolveSame).ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("recording-in-progress status = %d, want 404", rec.Code)
		}
	})

	t.Run("expired_404", func(t *testing.T) {
		store.recs[recID] = makeRec(storage.RecordingStatusReady, now.Add(-1*time.Second))
		defer func() { store.recs[recID] = makeRec(storage.RecordingStatusReady, now.Add(24*time.Hour)) }()

		ctx := auth.WithTenant(context.Background(), tenantID)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/"+recID.String()+"/audio", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		newMux(resolveSame).ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expired status = %d, want 404", rec.Code)
		}
	})

	t.Run("GM_full_stream_and_headers", func(t *testing.T) {
		ctx := auth.WithTenant(context.Background(), tenantID)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/"+recID.String()+"/audio", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		newMux(resolveSame).ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if rec.Header().Get("Content-Type") != "audio/ogg" {
			t.Fatalf("Content-Type = %q", rec.Header().Get("Content-Type"))
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("missing nosniff")
		}
		if rec.Header().Get("Content-Security-Policy") == "" {
			t.Fatalf("missing CSP")
		}
		if rec.Header().Get("Cache-Control") != "private, no-cache" {
			t.Fatalf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
		}
		wantInline := fmt.Sprintf(`inline; filename="recording-2026-06-16-%s.ogg"`, recID.String()[:8])
		if rec.Header().Get("Content-Disposition") != wantInline {
			t.Fatalf("Content-Disposition = %q, want %q", rec.Header().Get("Content-Disposition"), wantInline)
		}
		if !bytes.Equal(rec.Body.Bytes(), full) {
			t.Fatalf("body mismatch: got %d bytes, want %d", rec.Body.Len(), len(full))
		}
	})

	t.Run("download_1_sets_attachment_disposition", func(t *testing.T) {
		ctx := auth.WithTenant(context.Background(), tenantID)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/"+recID.String()+"/audio?download=1", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		newMux(resolveSame).ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		wantAtt := fmt.Sprintf(`attachment; filename="recording-2026-06-16-%s.ogg"`, recID.String()[:8])
		if rec.Header().Get("Content-Disposition") != wantAtt {
			t.Fatalf("Content-Disposition = %q, want %q", rec.Header().Get("Content-Disposition"), wantAtt)
		}
	})

	t.Run("etag_304_skips_chunk_list_and_blob_reads", func(t *testing.T) {
		ctx := auth.WithTenant(context.Background(), tenantID)
		mux := newMux(resolveSame)

		req1 := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/"+recID.String()+"/audio", nil).WithContext(ctx)
		rec1 := httptest.NewRecorder()
		mux.ServeHTTP(rec1, req1)
		etag := rec1.Header().Get("ETag")
		if etag == "" {
			t.Fatalf("expected non-empty ETag")
		}

		chunksBefore := store.listChunkCalls.Load()
		blobsBefore := blobs.totalGets()

		req2 := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/"+recID.String()+"/audio", nil).WithContext(ctx)
		req2.Header.Set("If-None-Match", etag)
		rec2 := httptest.NewRecorder()
		mux.ServeHTTP(rec2, req2)

		if rec2.Code != http.StatusNotModified {
			t.Fatalf("conditional status = %d, want 304", rec2.Code)
		}
		if store.listChunkCalls.Load() != chunksBefore || blobs.totalGets() != blobsBefore {
			t.Fatalf("304 should not list chunks or fetch blobs")
		}
	})

	t.Run("range_206_across_chunk_boundary", func(t *testing.T) {
		ctx := auth.WithTenant(context.Background(), tenantID)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/"+recID.String()+"/audio", nil).WithContext(ctx)
		req.Header.Set("Range", "bytes=80-119")
		rec := httptest.NewRecorder()
		newMux(resolveSame).ServeHTTP(rec, req)

		if rec.Code != http.StatusPartialContent {
			t.Fatalf("Range status = %d, want 206", rec.Code)
		}
		if rec.Header().Get("Content-Range") != "bytes 80-119/200" {
			t.Fatalf("Content-Range = %q", rec.Header().Get("Content-Range"))
		}
		if !bytes.Equal(rec.Body.Bytes(), full[80:120]) {
			t.Fatalf("Range bytes mismatch")
		}
	})

	t.Run("exact_expiry_boundary_is_404", func(t *testing.T) {
		exact := store.recs[recID]
		exact.ExpiresAt = now
		store.recs[recID] = exact
		t.Cleanup(func() {
			orig := store.recs[recID]
			orig.ExpiresAt = now.Add(24 * time.Hour)
			store.recs[recID] = orig
		})

		ctx := auth.WithTenant(context.Background(), tenantID)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/"+recID.String()+"/audio", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		newMux(resolveSame).ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("exact expires_at == now status = %d, want 404", rec.Code)
		}
	})
}

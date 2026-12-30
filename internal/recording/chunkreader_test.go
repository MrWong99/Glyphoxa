package recording

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/blob"
)

// countingBlobStore is an in-memory blob.Store that tracks per-key Get counts
// so tests can assert O(1 chunk) lazy fetching and Range-request efficiency.
type countingBlobStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	gets    map[string]int
	getErr  map[string]error
}

func newCountingBlobStore() *countingBlobStore {
	return &countingBlobStore{
		objects: make(map[string][]byte),
		gets:    make(map[string]int),
		getErr:  make(map[string]error),
	}
}

func (s *countingBlobStore) Put(_ context.Context, key, _ string, r io.Reader, size int64) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return fmt.Errorf("size mismatch: got %d want %d", len(data), size)
	}
	s.mu.Lock()
	s.objects[key] = data
	s.mu.Unlock()
	return nil
}

func (s *countingBlobStore) Get(_ context.Context, key string) (io.ReadCloser, blob.Meta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets[key]++
	if err, ok := s.getErr[key]; ok {
		return nil, blob.Meta{}, err
	}
	data, ok := s.objects[key]
	if !ok {
		return nil, blob.Meta{}, blob.ErrNotFound
	}
	cp := append([]byte(nil), data...)
	return blob.NewReader(cp), blob.Meta{ContentType: "audio/ogg", Size: int64(len(cp))}, nil
}

func (s *countingBlobStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	delete(s.objects, key)
	s.mu.Unlock()
	return nil
}

func (s *countingBlobStore) List(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (s *countingBlobStore) getCount(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets[key]
}

func (s *countingBlobStore) totalGets() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	sum := 0
	for _, n := range s.gets {
		sum += n
	}
	return sum
}

func makeChunkFixture(t *testing.T, sizes []int) (*countingBlobStore, []ChunkRef, []byte) {
	t.Helper()
	store := newCountingBlobStore()
	var (
		refs   []ChunkRef
		full   bytes.Buffer
		offset int64
	)
	for i, sz := range sizes {
		key := fmt.Sprintf("chunk-%06d.ogg", i)
		chunk := make([]byte, sz)
		for j := range chunk {
			chunk[j] = byte((int(offset) + j) * 31 & 0xFF)
		}
		store.objects[key] = chunk
		refs = append(refs, ChunkRef{
			BlobKey:    key,
			ByteOffset: offset,
			SizeBytes:  int64(sz),
		})
		full.Write(chunk)
		offset += int64(sz)
	}
	return store, refs, full.Bytes()
}

func TestChunkedReadSeekerFullAndCrossChunkReads(t *testing.T) {
	sizes := []int{17, 100, 1, 255, 64, 512, 33}
	store, refs, full := makeChunkFixture(t, sizes)

	r, err := NewChunkedReadSeeker(context.Background(), store, refs)
	if err != nil {
		t.Fatalf("NewChunkedReadSeeker: %v", err)
	}
	defer r.Close()

	if r.Size() != int64(len(full)) {
		t.Fatalf("Size() = %d, want %d", r.Size(), len(full))
	}
	if store.totalGets() != 0 {
		t.Fatalf("constructor fetched %d chunks, want 0", store.totalGets())
	}

	// Single Read spanning multiple chunks (offset 10, read 200 bytes -> touches chunks 0, 1, 2, 3).
	if pos, err := r.Seek(10, io.SeekStart); err != nil || pos != 10 {
		t.Fatalf("Seek(10, SeekStart) = %d, %v", pos, err)
	}
	if store.totalGets() != 0 {
		t.Fatalf("Seek triggered %d fetches, want 0", store.totalGets())
	}

	buf := make([]byte, 200)
	n, err := r.Read(buf)
	if err != nil || n != 200 {
		t.Fatalf("cross-chunk Read = %d, %v", n, err)
	}
	if !bytes.Equal(buf, full[10:210]) {
		t.Fatalf("cross-chunk Read bytes mismatch")
	}

	// Full stream read from start using io.ReadAll.
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("Seek(0): %v", err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("io.ReadAll: %v", err)
	}
	if !bytes.Equal(got, full) {
		t.Fatalf("full read mismatch: got %d bytes, want %d", len(got), len(full))
	}
}

func TestChunkedReadSeekerSingleChunkCacheAndEviction(t *testing.T) {
	store, refs, full := makeChunkFixture(t, []int{100, 100, 100})
	r, err := NewChunkedReadSeeker(context.Background(), store, refs)
	if err != nil {
		t.Fatalf("NewChunkedReadSeeker: %v", err)
	}
	defer r.Close()

	// Multiple small reads inside chunk 1 must hit the blob store only once.
	if _, err := r.Seek(110, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	tmp := make([]byte, 10)
	for i := range 5 {
		n, err := r.Read(tmp)
		if err != nil || n != 10 {
			t.Fatalf("read %d = %d, %v", i, n, err)
		}
		off := 110 + i*10
		if !bytes.Equal(tmp, full[off:off+10]) {
			t.Fatalf("read %d data mismatch", i)
		}
	}
	if got := store.getCount("chunk-000001.ogg"); got != 1 {
		t.Fatalf("chunk 1 fetched %d times, want 1", got)
	}
	if got := store.totalGets(); got != 1 {
		t.Fatalf("total fetches = %d, want 1", got)
	}

	// Switching to chunk 2 evicts chunk 1; returning to chunk 1 re-fetches it.
	if _, err := r.Seek(250, io.SeekStart); err != nil {
		t.Fatalf("Seek chunk 2: %v", err)
	}
	if _, err := r.Read(tmp); err != nil {
		t.Fatalf("Read chunk 2: %v", err)
	}
	if r.cachedIdx != 2 {
		t.Fatalf("cachedIdx = %d, want 2", r.cachedIdx)
	}
	if _, err := r.Seek(120, io.SeekStart); err != nil {
		t.Fatalf("Seek back to chunk 1: %v", err)
	}
	if _, err := r.Read(tmp); err != nil {
		t.Fatalf("Read chunk 1 again: %v", err)
	}
	if got := store.getCount("chunk-000001.ogg"); got != 2 {
		t.Fatalf("chunk 1 fetch count after eviction = %d, want 2", got)
	}
}

func TestChunkedReadSeekerSeekSemanticsAndEdgeCases(t *testing.T) {
	store, refs, full := makeChunkFixture(t, []int{50, 50})
	r, err := NewChunkedReadSeeker(context.Background(), store, refs)
	if err != nil {
		t.Fatalf("NewChunkedReadSeeker: %v", err)
	}

	// SeekEnd.
	pos, err := r.Seek(-10, io.SeekEnd)
	if err != nil || pos != 90 {
		t.Fatalf("Seek(-10, SeekEnd) = %d, %v", pos, err)
	}
	// SeekCurrent.
	pos, err = r.Seek(-5, io.SeekCurrent)
	if err != nil || pos != 85 {
		t.Fatalf("Seek(-5, SeekCurrent) = %d, %v", pos, err)
	}
	buf := make([]byte, 15)
	n, err := r.Read(buf)
	if err != nil || n != 15 || !bytes.Equal(buf, full[85:100]) {
		t.Fatalf("tail Read = %d, %v", n, err)
	}
	// EOF after reading to end.
	if n, err := r.Read(buf); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("post-EOF Read = %d, %v; want 0, io.EOF", n, err)
	}

	// Seek past EOF succeeds, subsequent Read returns io.EOF.
	if pos, err := r.Seek(500, io.SeekStart); err != nil || pos != 500 {
		t.Fatalf("Seek(500) = %d, %v", pos, err)
	}
	if n, err := r.Read(buf); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("Read past EOF = %d, %v", n, err)
	}

	// Negative seek fails without altering position.
	if _, err := r.Seek(-1, io.SeekStart); err == nil {
		t.Fatalf("negative SeekStart succeeded")
	}
	if _, err := r.Seek(-1000, io.SeekCurrent); err == nil {
		t.Fatalf("negative SeekCurrent succeeded")
	}
	if _, err := r.Seek(-101, io.SeekEnd); err == nil {
		t.Fatalf("negative SeekEnd succeeded")
	}
	if _, err := r.Seek(0, 99); err == nil {
		t.Fatalf("invalid whence succeeded")
	}

	// Close releases cached data and rejects further operations.
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if r.cachedData != nil || r.cachedIdx != -1 {
		t.Fatalf("Close did not clear chunk cache")
	}
	if _, err := r.Read(buf); err == nil {
		t.Fatalf("Read after Close succeeded")
	}
	if _, err := r.Seek(0, io.SeekStart); err == nil {
		t.Fatalf("Seek after Close succeeded")
	}
}

func TestChunkedReadSeekerValidationAndErrors(t *testing.T) {
	// Empty chunks -> valid 0-byte reader.
	empty, err := NewChunkedReadSeeker(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("empty NewChunkedReadSeeker: %v", err)
	}
	if empty.Size() != 0 {
		t.Fatalf("empty Size() = %d, want 0", empty.Size())
	}
	if n, err := empty.Read(make([]byte, 8)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("empty Read = %d, %v", n, err)
	}

	store := newCountingBlobStore()
	if _, err := NewChunkedReadSeeker(context.Background(), nil, []ChunkRef{{BlobKey: "a", ByteOffset: 0, SizeBytes: 1}}); err == nil {
		t.Fatalf("expected error for nil blob store with non-empty chunks")
	}
	if _, err := NewChunkedReadSeeker(context.Background(), store, []ChunkRef{{BlobKey: "a", ByteOffset: 0, SizeBytes: -1}}); err == nil {
		t.Fatalf("expected error for negative chunk size")
	}
	if _, err := NewChunkedReadSeeker(context.Background(), store, []ChunkRef{{BlobKey: "a", ByteOffset: 5, SizeBytes: 10}}); err == nil {
		t.Fatalf("expected error for non-zero first offset")
	}
	if _, err := NewChunkedReadSeeker(context.Background(), store, []ChunkRef{
		{BlobKey: "a", ByteOffset: 0, SizeBytes: 10},
		{BlobKey: "b", ByteOffset: 12, SizeBytes: 10},
	}); err == nil {
		t.Fatalf("expected error for non-contiguous offsets")
	}
	if _, err := NewChunkedReadSeeker(context.Background(), store, []ChunkRef{{BlobKey: "", ByteOffset: 0, SizeBytes: 10}}); err == nil {
		t.Fatalf("expected error for empty blob key")
	}

	// Missing blob propagates blob.ErrNotFound.
	rMissing, err := NewChunkedReadSeeker(context.Background(), store, []ChunkRef{{BlobKey: "missing", ByteOffset: 0, SizeBytes: 10}})
	if err != nil {
		t.Fatalf("NewChunkedReadSeeker: %v", err)
	}
	if _, err := rMissing.Read(make([]byte, 4)); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("missing blob err = %v, want ErrNotFound", err)
	}

	// Size mismatch in stored blob returns an error.
	store.objects["corrupt"] = []byte("short")
	rCorrupt, err := NewChunkedReadSeeker(context.Background(), store, []ChunkRef{{BlobKey: "corrupt", ByteOffset: 0, SizeBytes: 10}})
	if err != nil {
		t.Fatalf("NewChunkedReadSeeker: %v", err)
	}
	if _, err := rCorrupt.Read(make([]byte, 4)); err == nil {
		t.Fatalf("expected size mismatch error")
	}
}

func TestChunkedReadSeekerHTTPServeContentRanges(t *testing.T) {
	// 5 chunks of 1000 bytes each = 5000 bytes total.
	store, refs, full := makeChunkFixture(t, []int{1000, 1000, 1000, 1000, 1000})
	modTime := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rs, err := NewChunkedReadSeeker(req.Context(), store, refs)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer rs.Close()
		w.Header().Set("Content-Type", "audio/ogg")
		http.ServeContent(w, req, "session.ogg", modTime, rs)
	})

	t.Run("HEAD_fetches_zero_chunks", func(t *testing.T) {
		before := store.totalGets()
		req := httptest.NewRequest(http.MethodHead, "/audio", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("HEAD status = %d, want 200", rec.Code)
		}
		if rec.Header().Get("Content-Length") != "5000" {
			t.Fatalf("Content-Length = %q, want 5000", rec.Header().Get("Content-Length"))
		}
		if rec.Header().Get("Accept-Ranges") != "bytes" {
			t.Fatalf("Accept-Ranges = %q, want bytes", rec.Header().Get("Accept-Ranges"))
		}
		if store.totalGets() != before {
			t.Fatalf("HEAD fetched %d chunks, want 0", store.totalGets()-before)
		}
	})

	t.Run("partial_range_across_chunk_boundary_only_fetches_overlapping_chunks", func(t *testing.T) {
		// Bytes 1950..2049 span ONLY chunk 1 (1000..1999) and chunk 2 (2000..2999).
		c0Before := store.getCount("chunk-000000.ogg")
		c1Before := store.getCount("chunk-000001.ogg")
		c2Before := store.getCount("chunk-000002.ogg")
		c3Before := store.getCount("chunk-000003.ogg")
		c4Before := store.getCount("chunk-000004.ogg")

		req := httptest.NewRequest(http.MethodGet, "/audio", nil)
		req.Header.Set("Range", "bytes=1950-2049")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusPartialContent {
			t.Fatalf("Range status = %d, want 206", rec.Code)
		}
		if rec.Header().Get("Content-Range") != "bytes 1950-2049/5000" {
			t.Fatalf("Content-Range = %q", rec.Header().Get("Content-Range"))
		}
		if !bytes.Equal(rec.Body.Bytes(), full[1950:2050]) {
			t.Fatalf("Range body mismatch: got %d bytes", rec.Body.Len())
		}
		if store.getCount("chunk-000000.ogg") != c0Before ||
			store.getCount("chunk-000003.ogg") != c3Before ||
			store.getCount("chunk-000004.ogg") != c4Before {
			t.Fatalf("Range request fetched chunks outside target range")
		}
		if store.getCount("chunk-000001.ogg") != c1Before+1 || store.getCount("chunk-000002.ogg") != c2Before+1 {
			t.Fatalf("expected exactly 1 fetch each of chunks 1 and 2")
		}
	})

	t.Run("suffix_range_fetches_only_last_chunk", func(t *testing.T) {
		before := store.totalGets()
		c4Before := store.getCount("chunk-000004.ogg")

		req := httptest.NewRequest(http.MethodGet, "/audio", nil)
		req.Header.Set("Range", "bytes=-128")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusPartialContent {
			t.Fatalf("suffix Range status = %d, want 206", rec.Code)
		}
		if !bytes.Equal(rec.Body.Bytes(), full[len(full)-128:]) {
			t.Fatalf("suffix Range body mismatch")
		}
		if store.totalGets()-before != 1 || store.getCount("chunk-000004.ogg") != c4Before+1 {
			t.Fatalf("suffix Range should fetch only chunk 4 (total delta=%d)", store.totalGets()-before)
		}
	})

	t.Run("unsatisfiable_range_returns_416", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/audio", nil)
		req.Header.Set("Range", "bytes=6000-7000")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusRequestedRangeNotSatisfiable {
			t.Fatalf("unsatisfiable Range status = %d, want 416", rec.Code)
		}
	})

	t.Run("full_GET_returns_200", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/audio", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("full GET status = %d, want 200", rec.Code)
		}
		if !bytes.Equal(rec.Body.Bytes(), full) {
			t.Fatalf("full GET body mismatch: got %d bytes, want %d", rec.Body.Len(), len(full))
		}
	})
}

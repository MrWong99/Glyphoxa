package recording

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"

	"github.com/MrWong99/Glyphoxa/internal/blob"
)

var (
	errChunkReaderClosed = errors.New("recording: chunk reader closed")
	errNegativeSeek      = errors.New("recording: negative seek offset")
)

// ChunkRef locates one persisted Ogg chunk inside the concatenated logical
// stream of a voice session recording.
type ChunkRef struct {
	BlobKey    string
	ByteOffset int64
	SizeBytes  int64
}

// ChunkedReadSeeker presents a sequence of contiguous [ChunkRef] blobs stored
// in a [blob.Store] as a single [io.ReadSeekCloser]. It is designed to be
// passed directly to [net/http.ServeContent] for RFC 9110 Range / 206 Partial
// Content streaming of multi-hour recordings using O(1 chunk) memory.
//
// Seeks perform no I/O. Reads binary-search the chunk table by ByteOffset and
// lazily fetch and cache at most ONE chunk at a time.
type ChunkedReadSeeker struct {
	ctx       context.Context
	blobs     blob.Store
	chunks    []ChunkRef
	totalSize int64

	pos int64

	cachedIdx  int
	cachedData []byte

	closed bool
}

var _ io.ReadSeekCloser = (*ChunkedReadSeeker)(nil)

// NewChunkedReadSeeker constructs a [ChunkedReadSeeker] over chunks in blobs.
// chunks must describe contiguous, non-negative byte ranges starting at offset
// 0. An empty chunks slice is valid and produces a zero-length reader.
func NewChunkedReadSeeker(ctx context.Context, blobs blob.Store, chunks []ChunkRef) (*ChunkedReadSeeker, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(chunks) > 0 && blobs == nil {
		return nil, errors.New("recording: nil blob store")
	}

	filtered := make([]ChunkRef, 0, len(chunks))
	var expectedOffset int64
	for i, c := range chunks {
		if c.SizeBytes < 0 {
			return nil, fmt.Errorf("recording: chunk %d has negative size %d", i, c.SizeBytes)
		}
		if c.ByteOffset != expectedOffset {
			return nil, fmt.Errorf("recording: chunk %d offset %d does not match expected %d", i, c.ByteOffset, expectedOffset)
		}
		expectedOffset += c.SizeBytes
		if c.SizeBytes == 0 {
			continue
		}
		if c.BlobKey == "" {
			return nil, fmt.Errorf("recording: chunk %d has empty blob key", i)
		}
		filtered = append(filtered, c)
	}

	return &ChunkedReadSeeker{
		ctx:       ctx,
		blobs:     blobs,
		chunks:    filtered,
		totalSize: expectedOffset,
		cachedIdx: -1,
	}, nil
}

// Size returns the total byte length of the concatenated recording stream.
func (r *ChunkedReadSeeker) Size() int64 { return r.totalSize }

// Read copies up to len(p) bytes from the current logical stream position,
// transparently spanning chunk boundaries while caching at most one chunk in
// memory at any time.
func (r *ChunkedReadSeeker) Read(p []byte) (int, error) {
	if r.closed {
		return 0, errChunkReaderClosed
	}
	if r.pos >= r.totalSize {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}

	totalRead := 0
	for totalRead < len(p) && r.pos < r.totalSize {
		idx := r.chunkIndex(r.pos)
		data, err := r.loadChunk(idx)
		if err != nil {
			return totalRead, err
		}

		localOff := r.pos - r.chunks[idx].ByteOffset
		n := copy(p[totalRead:], data[localOff:])
		totalRead += n
		r.pos += int64(n)
	}

	return totalRead, nil
}

// Seek sets the logical offset for the next Read according to whence
// ([io.SeekStart], [io.SeekCurrent], or [io.SeekEnd]). Seeking never fetches
// chunk data from the blob store.
func (r *ChunkedReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if r.closed {
		return 0, errChunkReaderClosed
	}

	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = r.pos + offset
	case io.SeekEnd:
		abs = r.totalSize + offset
	default:
		return 0, fmt.Errorf("recording: invalid seek whence %d", whence)
	}

	if abs < 0 {
		return 0, errNegativeSeek
	}
	r.pos = abs
	return abs, nil
}

// Close marks the reader closed and releases any cached chunk bytes.
func (r *ChunkedReadSeeker) Close() error {
	r.closed = true
	r.cachedIdx = -1
	r.cachedData = nil
	return nil
}

// chunkIndex binary-searches r.chunks for the chunk containing pos.
// Caller guarantees 0 <= pos < r.totalSize and len(r.chunks) > 0.
func (r *ChunkedReadSeeker) chunkIndex(pos int64) int {
	return sort.Search(len(r.chunks), func(i int) bool {
		return r.chunks[i].ByteOffset+r.chunks[i].SizeBytes > pos
	})
}

// loadChunk returns the bytes for r.chunks[idx], fetching from r.blobs on cache
// miss and evicting any previously cached chunk first so peak RAM stays O(1 chunk).
func (r *ChunkedReadSeeker) loadChunk(idx int) ([]byte, error) {
	if r.cachedIdx == idx {
		return r.cachedData, nil
	}

	// Evict the prior chunk before allocating the next one.
	r.cachedIdx = -1
	r.cachedData = nil

	ref := r.chunks[idx]
	rc, _, err := r.blobs.Get(r.ctx, ref.BlobKey)
	if err != nil {
		return nil, fmt.Errorf("recording: fetch chunk %d (%s): %w", idx, ref.BlobKey, err)
	}
	data, rerr := io.ReadAll(rc)
	cerr := rc.Close()
	if rerr != nil {
		return nil, fmt.Errorf("recording: read chunk %d (%s): %w", idx, ref.BlobKey, rerr)
	}
	if cerr != nil {
		return nil, fmt.Errorf("recording: close chunk %d (%s): %w", idx, ref.BlobKey, cerr)
	}
	if int64(len(data)) != ref.SizeBytes {
		return nil, fmt.Errorf("recording: chunk %d (%s) size mismatch: got %d, want %d", idx, ref.BlobKey, len(data), ref.SizeBytes)
	}

	r.cachedIdx = idx
	r.cachedData = data
	return data, nil
}

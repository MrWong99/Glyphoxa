package bundle_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
)

// The tests in this file are deliberately NOT parallel: they take the
// process-wide bundle slot, and the heap ones measure the whole process.

// patternByte is the byte at offset off of streamed test part idx. A formula,
// not a buffer, so neither the request body nor the verification holds a second
// copy of the payload next to the one the handler is being measured for.
func patternByte(idx int, off int64) byte {
	return byte(off*31 + off>>11 + int64(idx)*17 + 5)
}

// patternReader streams size bytes of part idx.
type patternReader struct {
	idx       int
	off, size int64
}

func (p *patternReader) Read(b []byte) (int, error) {
	if p.off >= p.size {
		return 0, io.EOF
	}
	n := int(min(int64(len(b)), p.size-p.off))
	for i := range n {
		b[i] = patternByte(p.idx, p.off+int64(i))
	}
	p.off += int64(n)
	return n, nil
}

// checkPattern fails unless data is exactly part idx at the given size.
func checkPattern(t *testing.T, idx int, size int64, data []byte) {
	t.Helper()
	if int64(len(data)) != size {
		t.Fatalf("part %d: got %d bytes, want %d", idx, len(data), size)
	}
	for i, got := range data {
		if want := patternByte(idx, int64(i)); got != want {
			t.Fatalf("part %d: byte %d = %#x, want %#x", idx, i, got, want)
		}
	}
}

// streamedBody is a multipart body of pattern file parts that is generated as
// it is read, plus its exact length.
func streamedBody(t *testing.T, sizes ...int64) (body io.Reader, contentType string, length int64) {
	t.Helper()
	var (
		readers []io.Reader
		frame   bytes.Buffer
	)
	w := multipart.NewWriter(&frame)
	// flush moves the framing written so far (a part header, the closing
	// boundary) into the reader chain, ahead of the next part's streamed bytes.
	flush := func() {
		length += int64(frame.Len())
		readers = append(readers, bytes.NewReader(bytes.Clone(frame.Bytes())))
		frame.Reset()
	}
	for i, size := range sizes {
		if _, err := w.CreateFormFile(convertField, fmt.Sprintf("part-%d.zip", i)); err != nil {
			t.Fatalf("create part %d: %v", i, err)
		}
		flush()
		readers = append(readers, &patternReader{idx: i, size: size})
		length += size
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	flush()
	return io.MultiReader(readers...), w.FormDataContentType(), length
}

// heapSampler tracks the peak of HeapInuse. It is sampled from the request
// body's Read — i.e. while the handler is in the middle of buffering — because
// that is where a growing buffer's old and new arrays coexist.
type heapSampler struct {
	body      io.Reader
	sinceLast int
	peak      uint64
}

const heapSampleEvery = 256 << 10

func (s *heapSampler) sample() {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	s.peak = max(s.peak, ms.HeapInuse)
}

func (s *heapSampler) Read(b []byte) (int, error) {
	n, err := s.body.Read(b)
	if s.sinceLast += n; s.sinceLast >= heapSampleEvery || err != nil {
		s.sinceLast = 0
		s.sample()
	}
	return n, err
}

// bufferingPeak streams file parts of the given sizes through the real handler
// and returns how far HeapInuse rose above its starting point until the
// converter had every upload in hand. declared chooses between a body with a
// Content-Length (what a browser sends) and one without (chunked).
//
// The collector is switched off for the measurement so that every array a
// growing buffer leaves behind is counted, deterministically: what is measured
// is what the handler allocates, not when the GC happened to run.
func bufferingPeak(t *testing.T, declared bool, sizes ...int64) uint64 {
	t.Helper()
	body, contentType, length := streamedBody(t, sizes...)
	sampler := &heapSampler{body: body}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/campaigns/import/foundry", io.NopCloser(sampler))
	req.Header.Set("Content-Type", contentType)
	req.ContentLength = -1
	if declared {
		req.ContentLength = length
	}

	var got []bundle.Upload
	conv := func(_ context.Context, uploads []bundle.Upload, _ map[string]string) (*bundle.Bundle, []bundle.Notice, error) {
		sampler.sample()
		got = uploads
		// Stop here: the import itself is not what this test measures.
		return nil, nil, &bundle.UploadError{Code: "stop", Message: "stop"}
	}

	runtime.GC()
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base := ms.HeapInuse

	rec := serveConverted(nil, 0, conv, req)
	peak := sampler.peak

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 from the stopping converter; body=%s", rec.Code, rec.Body.String())
	}
	if len(got) != len(sizes) {
		t.Fatalf("converter got %d uploads, want %d", len(got), len(sizes))
	}
	for i, size := range sizes {
		checkPattern(t, i, size, got[i].Data)
	}
	if peak <= base {
		t.Fatalf("heap never rose above its base (%d <= %d): the sampler saw nothing", peak, base)
	}
	return peak - base
}

const mib = 1 << 20

// Finding 18: buffering a part must cost about its own size. io.ReadAll grew
// the buffer by reallocation, so the old and the new array coexisted and every
// outgrown array stayed behind as garbage — about 2.5x the part with the
// collector running, far more without.
func TestServeConvertedImport_BufferingCostsAboutOnePartSize(t *testing.T) {
	const size = 24 * mib
	delta := bufferingPeak(t, true, size)
	t.Logf("one %d MiB part, declared length: heap rose by %.1f MiB (%.2fx)",
		size/mib, float64(delta)/mib, float64(delta)/size)
	if limit := uint64(size + size/5); delta > limit {
		t.Errorf("buffering a %d MiB part raised the heap by %.1f MiB, want at most %.1f MiB (about 1x)",
			size/mib, float64(delta)/mib, float64(limit)/mib)
	}
}

// The 1x must hold for the whole request, not per part: sizing every part's
// buffer from the declared length would cost N times the upload.
func TestServeConvertedImport_BufferingSeveralPartsCostsAboutTheirSum(t *testing.T) {
	sizes := []int64{6 * mib, 3 * mib, 9 * mib, 100, 6 * mib}
	var total int64
	for _, s := range sizes {
		total += s
	}
	delta := bufferingPeak(t, true, sizes...)
	t.Logf("%d parts, %d MiB together, declared length: heap rose by %.1f MiB (%.2fx)",
		len(sizes), total/mib, float64(delta)/mib, float64(delta)/float64(total))
	if limit := uint64(total + total/5); delta > limit {
		t.Errorf("buffering %d MiB in %d parts raised the heap by %.1f MiB, want at most %.1f MiB (about 1x)",
			total/mib, len(sizes), float64(delta)/mib, float64(limit)/mib)
	}
}

// Without a declared length there is nothing to size the buffer from; the part
// is collected in chunks and joined once, so the bound is 2x plus the last
// chunk's slack — still no trail of outgrown arrays.
func TestServeConvertedImport_BufferingUndeclaredLengthIsBounded(t *testing.T) {
	const size = 24 * mib
	delta := bufferingPeak(t, false, size)
	t.Logf("one %d MiB part, no declared length: heap rose by %.1f MiB (%.2fx)",
		size/mib, float64(delta)/mib, float64(delta)/size)
	if limit := uint64(2*size + size/3); delta > limit {
		t.Errorf("buffering a %d MiB part of undeclared length raised the heap by %.1f MiB, want at most %.1f MiB",
			size/mib, float64(delta)/mib, float64(limit)/mib)
	}
}

// Uploads may share one backing array; a converter appending to one of them
// must not be able to write into its neighbour.
func TestServeConvertedImport_UploadsDoNotOverlap(t *testing.T) {
	sizes := []int64{300 << 10, 10, 200 << 10, 0, 150 << 10}
	body, contentType, length := streamedBody(t, sizes...)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/campaigns/import/foundry", io.NopCloser(body))
	req.Header.Set("Content-Type", contentType)
	req.ContentLength = length

	var got []bundle.Upload
	conv := func(_ context.Context, uploads []bundle.Upload, _ map[string]string) (*bundle.Bundle, []bundle.Notice, error) {
		for i := range uploads {
			// The append lands in a fresh array or in spare capacity; either
			// way it must not show up in any other upload.
			_ = append(uploads[i].Data, bytes.Repeat([]byte{0xEE}, 4096)...)
		}
		got = uploads
		return nil, nil, &bundle.UploadError{Code: "stop", Message: "stop"}
	}
	rec := serveConverted(nil, 0, conv, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 from the stopping converter", rec.Code)
	}
	if len(got) != len(sizes) {
		t.Fatalf("converter got %d uploads, want %d", len(got), len(sizes))
	}
	for i, size := range sizes {
		checkPattern(t, i, size, got[i].Data)
		if got[i].Data == nil {
			t.Errorf("part %d: Data is nil, want an empty non-nil slice like every other part", i)
		}
	}
}

// The declared length is the client's claim. One that understates the body must
// cost nothing but the fallback path: same bytes, no panic, no short read.
func TestServeConvertedImport_UnderstatedContentLength(t *testing.T) {
	sizes := []int64{400 << 10, 3 * mib, 70 << 10}
	for _, declared := range []int64{0, 1, 100 << 10, 2 * mib} {
		t.Run(fmt.Sprintf("declared=%d", declared), func(t *testing.T) {
			body, contentType, _ := streamedBody(t, sizes...)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/campaigns/import/foundry", io.NopCloser(body))
			req.Header.Set("Content-Type", contentType)
			req.ContentLength = declared

			var got []bundle.Upload
			conv := func(_ context.Context, uploads []bundle.Upload, _ map[string]string) (*bundle.Bundle, []bundle.Notice, error) {
				got = uploads
				return nil, nil, &bundle.UploadError{Code: "stop", Message: "stop"}
			}
			rec := serveConverted(nil, 0, conv, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 from the stopping converter; body=%s", rec.Code, rec.Body.String())
			}
			if len(got) != len(sizes) {
				t.Fatalf("converter got %d uploads, want %d", len(got), len(sizes))
			}
			for i, size := range sizes {
				checkPattern(t, i, size, got[i].Data)
			}
		})
	}
}

// The cap is min(maxBytes, import limit) however the part is buffered: a body
// that runs past it mid-part is a 413 and never reaches the converter, with and
// without a declared length.
func TestServeConvertedImport_CapHoldsWhileBuffering(t *testing.T) {
	const maxBytes = 1 * mib
	for _, tc := range []struct {
		name     string
		declared int64
	}{
		{"undeclared", -1},
		{"understated", 512 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, contentType, _ := streamedBody(t, 200<<10, 3*mib)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/campaigns/import/foundry", io.NopCloser(body))
			req.Header.Set("Content-Type", contentType)
			req.ContentLength = tc.declared

			conv := &recordingConverter{}
			rec := serveConverted(nil, maxBytes, conv.convert, req)
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status = %d, want 413; body=%s", rec.Code, rec.Body.String())
			}
			if conv.calls != 0 {
				t.Errorf("converter ran %d times on an over-cap upload, want 0", conv.calls)
			}
		})
	}
}

// A body cut off in the middle of a large part stays a 400, as it was when the
// part was read with io.ReadAll: a truncated upload is never handed on as if it
// were whole.
func TestServeConvertedImport_TruncatedLargePart(t *testing.T) {
	body, contentType, length := streamedBody(t, 2*mib)
	for _, declared := range []int64{-1, length} {
		t.Run(fmt.Sprintf("declared=%d", declared), func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/campaigns/import/foundry",
				io.NopCloser(io.LimitReader(body, 1*mib)))
			req.Header.Set("Content-Type", contentType)
			req.ContentLength = declared

			conv := &recordingConverter{}
			rec := serveConverted(nil, 0, conv.convert, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if conv.calls != 0 {
				t.Errorf("converter ran %d times on a truncated upload, want 0", conv.calls)
			}
		})
	}
}

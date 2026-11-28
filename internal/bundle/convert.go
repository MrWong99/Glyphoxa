package bundle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
)

const (
	// maxConvertUploads bounds the file parts of one converting import. A world
	// arrives as one zip, or as a handful of exported documents; the bound keeps
	// a request from spending the whole byte cap on thousands of tiny parts.
	maxConvertUploads = 64
	// maxConvertOptions and maxConvertOptionBytes bound the plain form fields
	// handed to a [Converter]: options are short switches, never payload.
	maxConvertOptions     = 16
	maxConvertOptionBytes = 256

	// convertHeadBytes is how much of a file part is read before any buffer is
	// sized from the request's declared length. A part that ends inside it (a
	// single exported document, typically) gets an exact copy of its own; only
	// a client that has actually sent this much earns the large allocation.
	convertHeadBytes = 64 << 10
	// convertArenaSlack covers what the declared length cannot account for
	// exactly: bytes the multipart reader has already pulled off the body into
	// its own buffer, which count as consumed but are still to be delivered.
	convertArenaSlack = 64 << 10
	// convertChunkMin and convertChunkMax bound the chunks a part is collected
	// in when no declared length is there to size its buffer from.
	convertChunkMin = 1 << 20
	convertChunkMax = 4 << 20
)

// Upload is one file of a foreign-format upload (a Foundry VTT export, #289),
// read fully into memory by [Handler.ServeConvertedImport] before the
// [Converter] runs. Filename is the client-supplied name with any directory
// part stripped; it is a hint for format sniffing and never a path to open.
//
// The Data of one request's uploads may be consecutive windows of a single
// allocation (that is what keeps buffering at about 1x the request). Each
// window's capacity ends where its length does, so appending to one reallocates
// instead of writing into its neighbour; retaining one retains all of them.
type Upload struct {
	Filename string
	Data     []byte
}

// Notice is one thing a [Converter] wants the GM to know about a successful
// conversion: content it skipped, truncated or could not place. Code is a
// stable machine-readable key the web tier maps to localized copy; Count is how
// many items it concerns (0 when the notice is not countable).
type Notice struct {
	Code  string `json:"code"`
	Count int    `json:"count,omitempty"`
}

// UploadError is a [Converter] failure caused by the upload itself, answered as
// 400. Code is a stable key the web tier localizes; Message is the English
// fallback and must be safe to show verbatim (no internal detail).
type UploadError struct {
	Code    string
	Message string
}

func (e *UploadError) Error() string { return e.Message }

// Converter turns a foreign-format upload into a Campaign Bundle (ADR-0053: the
// bundle is the one format every importer targets, so a converter never touches
// the database). options carries the request's plain form fields. A returned
// error that is (or wraps) an [*UploadError] is the uploader's to fix (400);
// one wrapping [ErrTooLarge] is 413; anything else is a 500.
type Converter func(ctx context.Context, uploads []Upload, options map[string]string) (*Bundle, []Notice, error)

// ServeConvertedImport returns the handler for a converting import mount: it
// reads every multipart file part named field (and the plain form fields) into
// memory under maxBytes, runs conv, and imports the resulting bundle exactly as
// [Handler.ServeImport] does. It shares ServeImport's process-wide slot, tenant
// resolution and response shape, adding the converter's notices.
//
// Unlike ServeImport the upload is BUFFERED, not streamed: a foreign archive
// (a zip) needs random access and the production image has no writable disk to
// spill to. That is why the slot is taken before a byte is read — the pod holds
// at most one such upload at a time — and why at most [maxConvertUploads] file
// parts are accepted. maxBytes never raises the cap above the bundle import's
// own ([MaxImportBytes], or what [SetImportLimitForTest] shrank it to).
//
// What that costs in memory: with a declared Content-Length (every browser
// sends one) the buffered upload is held about ONCE — the file parts land in a
// single allocation sized from the declared length. Without one (a chunked
// body) a part is collected in chunks and joined, so it briefly costs about
// twice its size. Either way this is only the handler's share: the upload stays
// live while conv runs, and whatever conv expands it into comes on top. Size
// the pod for the cap PLUS the converter's own expansion bound, not for the cap
// alone.
func (h *Handler) ServeConvertedImport(field string, maxBytes int64, conv Converter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// The process-wide gate comes FIRST, as in ServeImport: the caps below
		// bound one request, this bounds how many are buffered at once.
		release, ok := acquireImportSlot()
		if !ok {
			w.Header().Set("Retry-After", "30")
			writeImportError(w, http.StatusServiceUnavailable, "another campaign import or export is in progress; retry shortly")
			return
		}
		defer release()

		// Read per request, not once at mount time, so the test seam applies to
		// a handler that is already built.
		limit := importLimit
		if maxBytes > 0 && maxBytes < limit {
			limit = maxBytes
		}
		if r.ContentLength > limit {
			writeImportError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum upload size")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)

		uploads, options, err := readConvertForm(r, field, limit)
		if err != nil {
			var tooMany tooManyUploadsError
			switch {
			case isMaxBytes(err):
				writeImportError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum upload size")
			case errors.As(err, &tooMany):
				// Coded like a converter's refusal: the web tier has copy of
				// its own for this one.
				writeUploadError(w, &UploadError{Code: codeTooManyFiles, Message: tooMany.Error()})
			default:
				writeImportError(w, http.StatusBadRequest, "missing or invalid upload")
			}
			return
		}

		b, notices, err := conv(r.Context(), uploads, options)
		if err == nil && b == nil {
			err = errors.New("converter returned no bundle")
		}
		if err != nil {
			var upErr *UploadError
			switch {
			case errors.As(err, &upErr):
				writeUploadError(w, upErr)
			case errors.Is(err, ErrTooLarge), isMaxBytes(err):
				// A fixed message: the converter's own names archive internals.
				writeImportError(w, http.StatusRequestEntityTooLarge, "upload is too large once unpacked")
			default:
				h.logError("convert upload", err)
				http.Error(w, "import failed", http.StatusInternalServerError)
			}
			return
		}
		resp, ok := h.importBundle(w, r, b)
		if !ok {
			return
		}
		if notices == nil {
			notices = []Notice{} // "notices": [] — the key is part of this mount's shape
		}
		writeImportJSON(w, convertedImportResponse{importResponse: resp, Notices: notices})
	}
}

// convertedImportResponse is the ServeConvertedImport 200 body: the bundle
// import's own, plus what the converter wants the GM to know. Notices is always
// an array, empty when there is nothing to report.
type convertedImportResponse struct {
	importResponse
	Notices []Notice `json:"notices"`
}

// codeTooManyFiles is the stable code of the 400 that refuses a request with
// more file parts than [maxConvertUploads].
const codeTooManyFiles = "upload_too_many_files"

// tooManyUploadsError is readConvertForm refusing a request with more file
// parts than [maxConvertUploads]. Its text is safe to show.
type tooManyUploadsError struct{}

func (tooManyUploadsError) Error() string {
	return fmt.Sprintf("too many files in one upload (max %d)", maxConvertUploads)
}

// errNoUpload is a multipart body with no file part under the upload field.
var errNoUpload = errors.New("bundle: no upload part")

// readConvertForm walks the whole multipart body. File parts named field are
// buffered as uploads, in order; plain fields become options (the first value of
// a name wins, a value is cut at [maxConvertOptionBytes], and fields past
// [maxConvertOptions] are ignored). Every other part is skipped unread. The
// caller's [http.MaxBytesReader] is what bounds the total held in memory; limit
// is that same cap, and only ever bounds what is allocated ahead of the bytes.
func readConvertForm(r *http.Request, field string, limit int64) ([]Upload, map[string]string, error) {
	// Count what leaves the body, so a part's buffer can be sized from what the
	// request still has to deliver rather than from its whole declared length.
	body := &countingBody{ReadCloser: r.Body}
	r.Body = body
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, nil, err
	}
	buf := uploadBuffer{declared: r.ContentLength, limit: limit, body: body}
	var uploads []Upload
	options := make(map[string]string)
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		name := p.FormName()
		switch {
		case p.FileName() != "":
			if name != field {
				continue // NextPart discards it
			}
			if len(uploads) == maxConvertUploads {
				return nil, nil, tooManyUploadsError{}
			}
			data, err := buf.read(p)
			if err != nil {
				return nil, nil, err
			}
			uploads = append(uploads, Upload{Filename: uploadBaseName(p.FileName()), Data: data})
		case name != "":
			if _, seen := options[name]; seen || len(options) == maxConvertOptions {
				continue
			}
			value, err := io.ReadAll(io.LimitReader(p, maxConvertOptionBytes))
			if err != nil {
				return nil, nil, err
			}
			options[name] = string(value)
		}
	}
	if len(uploads) == 0 {
		return nil, nil, errNoUpload
	}
	return uploads, options, nil
}

// countingBody counts the bytes read off a request body. Errors pass through
// untouched: the caller tells a [http.MaxBytesError] from a malformed body.
type countingBody struct {
	io.ReadCloser
	n int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n += int64(n)
	return n, err
}

// uploadBuffer reads the file parts of ONE request into memory at about 1x
// their size. io.ReadAll cannot: it grows by reallocating, so the old and the
// new array coexist and every outgrown array stays behind until the next
// collection — a multiple of the upload, on input the client chooses.
//
// Instead every large part is read straight into one arena, allocated once and
// sized from what the declared Content-Length says the body still holds. The
// arena is per REQUEST, not per part: no part can be longer than the rest of
// the body, and neither can all remaining parts together, so sizing each part's
// buffer that way would cost up to [maxConvertUploads] times the upload.
//
// The declared length is the client's claim, so nothing depends on it being
// true. Understated, or absent (a chunked body), a part overflows into a chunk
// list that is joined once. Overstated, it reserves memory the body never
// fills — at most the cap, and only for a client that has already sent
// [convertHeadBytes] of one part; the same client could simply send the bytes.
type uploadBuffer struct {
	declared int64 // the request's Content-Length; negative when unknown
	limit    int64 // the request's byte cap
	body     *countingBody

	head  []byte // scratch for the first convertHeadBytes of each part
	arena []byte // len is what earlier parts have used
	tried bool   // the arena is sized once, from the first large part
}

// read returns the whole of part p, like io.ReadAll: a non-nil slice, and the
// reader's own error untouched when it fails.
func (b *uploadBuffer) read(p io.Reader) ([]byte, error) {
	if b.head == nil {
		b.head = make([]byte, convertHeadBytes)
	}
	n, done, err := fill(p, b.head)
	if err != nil {
		return nil, err
	}
	if done {
		return bytes.Clone(b.head[:n]), nil
	}

	if !b.tried {
		b.tried = true
		if size := b.arenaSize(n); size > 0 {
			b.arena = make([]byte, 0, size)
		}
	}
	// prefix is what has been read of this part so far: the head, or — when the
	// arena has room — the head and everything after it that fit.
	prefix := b.head[:n]
	start := len(b.arena)
	if cap(b.arena)-start >= n {
		window := b.arena[start:cap(b.arena)]
		copy(window, prefix)
		var m int
		if m, done, err = fill(p, window[n:]); err != nil {
			return nil, err
		}
		if done {
			end := start + n + m
			b.arena = b.arena[:end]
			// The full slice expression ends the capacity at the length, so
			// an append cannot reach the next part's window.
			return b.arena[start:end:end], nil
		}
		// The arena is full and the part is not over: the declared length
		// understated the body. The window is not claimed (len(b.arena)
		// stays at start); its bytes move into the joined copy below.
		prefix = window
	}

	chunks := [][]byte{prefix}
	total := len(prefix)
	for size := convertChunkMin; !done; size = min(size*2, convertChunkMax) {
		chunk := make([]byte, size)
		var m int
		if m, done, err = fill(p, chunk); err != nil {
			return nil, err
		}
		chunks = append(chunks, chunk[:m])
		total += m
	}
	out := make([]byte, 0, total)
	for _, chunk := range chunks {
		out = append(out, chunk...)
	}
	return out, nil
}

// arenaSize is the arena to allocate once a part has outgrown its head (of
// which headLen bytes are read): room for that head and for everything the body
// has yet to deliver. Zero when the length is undeclared.
func (b *uploadBuffer) arenaSize(headLen int) int64 {
	if b.declared < 0 {
		return 0
	}
	// The cap bounds the claim whatever the caller checked before.
	remaining := min(b.declared, b.limit) - b.body.n
	if remaining <= 0 {
		return 0 // the body is already past its declared length
	}
	return int64(headLen) + remaining + convertArenaSlack
}

// fill reads from p until dst is full or p ends. done reports a clean end of
// the part. Unlike io.ReadFull it never turns p's own io.ErrUnexpectedEOF — a
// truncated multipart body — into something that looks like a short part.
func fill(p io.Reader, dst []byte) (n int, done bool, err error) {
	for n < len(dst) {
		m, err := p.Read(dst[n:])
		n += m
		if err == io.EOF { //nolint:errorlint // the io.Reader contract is a bare io.EOF, as io.ReadAll tests it
			return n, true, nil
		}
		if err != nil {
			return n, false, err
		}
	}
	return n, false, nil
}

// uploadBaseName strips any directory from a client-supplied file name. The
// name is only ever a sniffing hint, but a hint that still looks like a path
// invites someone to open it one day. Backslashes are separators too: the
// server runs on Linux, the GM's browser may not.
func uploadBaseName(name string) string {
	return path.Base(strings.ReplaceAll(name, `\`, "/"))
}

// writeUploadError answers a [Converter]'s [*UploadError]: 400 with the
// {"error", "code"} body the web tier localizes by code.
func writeUploadError(w http.ResponseWriter, e *UploadError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": e.Message, "code": e.Code})
}

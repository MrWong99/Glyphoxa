package bundle

import (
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
)

// Upload is one file of a foreign-format upload (a Foundry VTT export, #289),
// read fully into memory by [Handler.ServeConvertedImport] before the
// [Converter] runs. Filename is the client-supplied name with any directory
// part stripped; it is a hint for format sniffing and never a path to open.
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

		uploads, options, err := readConvertForm(r, field)
		if err != nil {
			var tooMany tooManyUploadsError
			switch {
			case isMaxBytes(err):
				writeImportError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum upload size")
			case errors.As(err, &tooMany):
				writeImportError(w, http.StatusBadRequest, tooMany.Error())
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
// caller's [http.MaxBytesReader] is what bounds the total held in memory.
func readConvertForm(r *http.Request, field string) ([]Upload, map[string]string, error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, nil, err
	}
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
			data, err := io.ReadAll(p)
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

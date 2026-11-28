package bundle

import (
	"context"
	"net/http"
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
func (h *Handler) ServeConvertedImport(field string, maxBytes int64, conv Converter) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not implemented", http.StatusNotImplemented)
	}
}

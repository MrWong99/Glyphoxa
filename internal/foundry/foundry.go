// Package foundry converts a Foundry VTT export into a Campaign Bundle
// (ADR-0053, #289): journal entries and actors become Knowledge Graph entries,
// scenes become Maps with Pins. It emits a bundle and never touches the
// database, so everything the bundle importer guarantees — fresh ids, one
// transaction, tenant scoping — holds for a Foundry import unchanged.
package foundry

import (
	"context"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

// MaxUploadBytes caps a Foundry upload request. It sits below the Campaign
// Bundle cap because a zipped world is expanded in memory, and below the 100 MB
// request limit of the proxies a hosted deployment commonly sits behind.
const MaxUploadBytes int64 = 96 << 20

// UploadField is the multipart field name of the uploaded file(s).
const UploadField = "export"

// Visibility is how Foundry's ownership becomes Glyphoxa's GM-private flag.
type Visibility string

const (
	// VisibilityFoundry keeps Foundry's: what players could not read in Foundry
	// is GM-private in Glyphoxa (hidden from NPCs and guests).
	VisibilityFoundry Visibility = "foundry"
	// VisibilityOpen imports every entry as known to NPCs; only unrevealed
	// secret blocks and GM-only notes stay private.
	VisibilityOpen Visibility = "open"
)

// Options tunes a conversion.
type Options struct {
	// Visibility defaults to [VisibilityFoundry].
	Visibility Visibility
	// FallbackName names the campaign when the export carries no world title:
	// typically the uploaded file's name without its extension.
	FallbackName string
}

// Convert maps a read Foundry world onto a Campaign Bundle.
func Convert(w *fvtt.World, opts Options) (*bundle.Bundle, []bundle.Notice, error) {
	return nil, nil, &bundle.UploadError{Code: "foundry_empty", Message: "not implemented"}
}

// ConvertUpload is the [bundle.Converter] for a Foundry upload: it reads the
// uploaded files with [fvtt.Read] and runs [Convert]. The "visibility" option
// selects the [Visibility].
func ConvertUpload(_ context.Context, uploads []bundle.Upload, options map[string]string) (*bundle.Bundle, []bundle.Notice, error) {
	return nil, nil, &bundle.UploadError{Code: "foundry_empty", Message: "not implemented"}
}

var _ bundle.Converter = ConvertUpload

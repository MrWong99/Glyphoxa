package foundry

import (
	"context"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

// ConvertWithLimits is [Convert] under shrunken caps, so a test can reach the
// Map cap and the image budget without building hundreds of megabytes.
func ConvertWithLimits(w *fvtt.World, opts Options, nodes, maps int, imageBytes int64) (*bundle.Bundle, []bundle.Notice, error) {
	b, notices, _, err := ConvertCounting(context.Background(), w, opts, nodes, maps, imageBytes)
	return b, notices, err
}

// Work is how much one conversion did: how often it asked the upload for an
// asset, and how many texts it put through the HTML converter.
type Work struct {
	ImageLookups int
	Conversions  int
	Collections  int
}

// ConvertCounting is [ConvertWithLimits] that also reports the work done and
// takes the context a request would carry.
func ConvertCounting(ctx context.Context, w *fvtt.World, opts Options, nodes, maps int, imageBytes int64) (*bundle.Bundle, []bundle.Notice, Work, error) {
	lim := limits{nodes: nodes, maps: maps, imageBytes: imageBytes, imageLookups: maxImageLookups}
	b, notices, st, err := convert(ctx, w, opts.Visibility == VisibilityOpen, opts.FallbackName, lim)
	return b, notices, Work{ImageLookups: st.imageLookups, Conversions: st.conversions, Collections: st.collections}, err
}

// Default caps, for the test that pins them.
const (
	MaxNodes        = maxNodes
	MaxMaps         = maxMaps
	MaxImageBytes   = maxImageBytes
	MaxImageLookups = maxImageLookups
)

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
	// WorkBytes is the source text converted, every conversion counted;
	// TextBytes is the text of the bundle, zero when there is none.
	WorkBytes int64
	TextBytes int64
}

// ConvertCounting is [ConvertWithLimits] that also reports the work done and
// takes the context a request would carry.
func ConvertCounting(ctx context.Context, w *fvtt.World, opts Options, nodes, maps int, imageBytes int64) (*bundle.Bundle, []bundle.Notice, Work, error) {
	lim := defaultLimits()
	lim.nodes, lim.maps, lim.imageBytes = nodes, maps, imageBytes
	return convertWork(ctx, w, opts, lim)
}

func convertWork(ctx context.Context, w *fvtt.World, opts Options, lim limits) (*bundle.Bundle, []bundle.Notice, Work, error) {
	b, notices, st, err := convert(ctx, w, opts.Visibility == VisibilityOpen, opts.FallbackName, lim)
	return b, notices, Work{
		ImageLookups: st.imageLookups, Conversions: st.conversions, Collections: st.collections,
		WorkBytes: st.workBytes, TextBytes: st.textBytes,
	}, err
}

// ConvertBudgeted is [Convert] at the default caps except the two budgets: the
// text the bundle may carry and the source text that may be converted.
func ConvertBudgeted(w *fvtt.World, opts Options, textBytes, workBytes int64) (*bundle.Bundle, []bundle.Notice, Work, error) {
	lim := defaultLimits()
	lim.textBytes, lim.workBytes = textBytes, workBytes
	return convertWork(context.Background(), w, opts, lim)
}

// Default caps, for the test that pins them.
const (
	MaxNodes        = maxNodes
	MaxMaps         = maxMaps
	MaxImageBytes   = maxImageBytes
	MaxImageLookups = maxImageLookups
	MaxTextBytes    = maxTextBytes
	MaxWorkBytes    = maxWorkBytes
	MaxSourceBytes  = maxSourceBytes
)

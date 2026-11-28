package foundry

import (
	"context"
	"time"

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
	// Links is how many link targets the drafts kept, all entries together.
	Links int
	// Units is what converting text cost, every conversion counted, in the
	// units of the work budget; TextBytes is the text of the bundle, zero
	// when there is none.
	Units     int64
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
	return b, notices, workOf(st), err
}

func workOf(st stats) Work {
	return Work{
		ImageLookups: st.imageLookups, Conversions: st.conversions, Collections: st.collections,
		Links: st.links,
		Units: st.work, TextBytes: st.textBytes,
	}
}

// ConvertUploadWithin is [ConvertUpload] with the time the conversion may
// take (zero for the default), reporting the work done.
func ConvertUploadWithin(ctx context.Context, uploads []bundle.Upload, options map[string]string, timeout time.Duration) (*bundle.Bundle, []bundle.Notice, Work, error) {
	if timeout == 0 {
		timeout = convertTimeout
	}
	b, notices, st, err := convertUpload(ctx, uploads, options, timeout)
	return b, notices, workOf(st), err
}

// ConvertTimeout is the default, for the test that pins it.
const ConvertTimeout = convertTimeout

// ConvertBudgeted is [Convert] at the default caps except the two budgets: the
// text the bundle may carry and the work converting text may cost.
func ConvertBudgeted(w *fvtt.World, opts Options, textBytes, work int64) (*bundle.Bundle, []bundle.Notice, Work, error) {
	lim := defaultLimits()
	lim.textBytes, lim.work = textBytes, work
	return convertWork(context.Background(), w, opts, lim)
}

// ConvertLinked is [Convert] at the default caps except the two for links: how
// many documents one entry may link, and how many Edges the import makes.
func ConvertLinked(w *fvtt.World, opts Options, entryLinks, edges int) (*bundle.Bundle, []bundle.Notice, Work, error) {
	lim := defaultLimits()
	lim.entryLinks, lim.edges = entryLinks, edges
	return convertWork(context.Background(), w, opts, lim)
}

// Default caps, for the test that pins them.
const (
	MaxNodes        = maxNodes
	MaxMaps         = maxMaps
	MaxImageBytes   = maxImageBytes
	MaxImageLookups = maxImageLookups
	MaxTextBytes    = maxTextBytes
	MaxWork         = maxWork
	MaxSourceBytes  = maxSourceBytes
	MaxEntryLinks   = maxEntryLinks
	MaxEdges        = maxEdges
)

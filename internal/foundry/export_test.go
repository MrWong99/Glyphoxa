package foundry

import (
	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

// ConvertWithLimits is [Convert] under shrunken caps, so a test can reach the
// Map cap and the image budget without building hundreds of megabytes.
func ConvertWithLimits(w *fvtt.World, opts Options, nodes, maps int, imageBytes int64) (*bundle.Bundle, []bundle.Notice, error) {
	return convert(w, opts.Visibility == VisibilityOpen, opts.FallbackName, limits{nodes: nodes, maps: maps, imageBytes: imageBytes})
}

// Default caps, for the test that pins them.
const (
	MaxNodes      = maxNodes
	MaxMaps       = maxMaps
	MaxImageBytes = maxImageBytes
)

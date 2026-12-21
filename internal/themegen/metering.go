package themegen

import (
	"context"

	"github.com/MrWong99/Glyphoxa/internal/observe"
)

type meteringKey struct{}

// WithMetering returns a copy of ctx carrying the caller's usage recorder.
// When [Engine.Generate] runs under a ctx with a caller recorder (such as a
// Butler planning chat exchange invoking propose_theme), it records all LLM and
// image token usage onto that recorder instead of opening a nested
// [billing.OffSession] call (which would double-acquire a paid-call concurrency
// slot and double-count metrics).
func WithMetering(ctx context.Context, rec observe.StageRecorder) context.Context {
	return context.WithValue(ctx, meteringKey{}, rec)
}

// MeteringFrom returns the caller recorder installed by [WithMetering], if any.
func MeteringFrom(ctx context.Context) (observe.StageRecorder, bool) {
	rec, ok := ctx.Value(meteringKey{}).(observe.StageRecorder)
	return rec, ok && rec != nil
}

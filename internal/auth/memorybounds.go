package auth

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/fieldcap"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// This file is the policy's memory-bounds half (ADR-0069 S2b): Gates on work
// that holds memory for as long as it runs — an upload's buffered body, an
// open event stream. Token buckets bound how often such work starts; these
// bound how much of it runs at once. They apply whether or not Rate Limits
// are on: they bound memory, not traffic.

// Upload Gate bounds: worst case buffered is UploadsInFlight ×
// [MaxUploadRequestBytes] = 192 MiB.
const (
	// UploadsPerActor is how many uploads one signed-in user may have in
	// flight.
	UploadsPerActor = 2
	// UploadsInFlight is how many uploads the process reads at once.
	UploadsInFlight = 4
)

// busyRetryAfter is the Retry-After, in seconds, of a Gate refusal: a slot
// frees when a running upload or stream ends, which no bucket predicts.
const busyRetryAfter = "5"

// Gate kinds, the label of glyphoxa_concurrency_refused_total.
const (
	gateKindUpload = "upload"
	gateKindSSE    = "sse"
)

// WithGateMetrics wires the Gate refusal counter. Returns p for chaining.
func (p *Policy) WithGateMetrics(m limits.GateMetrics) *Policy {
	p.gateMetrics = m
	return p
}

func (p *Policy) gateRefused(kind string) {
	if p != nil && p.gateMetrics != nil {
		p.gateMetrics.ConcurrencyRefused(kind)
	}
}

// uploadsBusyError is the Connect refusal of an upload over its Gate.
func uploadsBusyError() *connect.Error {
	err := connect.NewError(connect.CodeResourceExhausted, errors.New("too many uploads in progress, retry shortly"))
	err.Meta().Set(fieldcap.ReasonHeader, "uploads_busy")
	err.Meta().Set("Retry-After", busyRetryAfter)
	return err
}

// gateKey is the Gate key of a signed-in user.
func gateKey(v Verdict) string { return "u:" + v.User.ID.String() }

// refuseBusyStream answers a plain-mount request over its stream Gate.
func refuseBusyStream(w http.ResponseWriter, r *http.Request) {
	abandonBody(w, r)
	w.Header().Set("Retry-After", busyRetryAfter)
	w.Header().Set(fieldcap.ReasonHeader, "streams_busy")
	http.Error(w, "too many open streams, retry shortly", http.StatusTooManyRequests)
}

// rateCheckedKey marks a request whose actor buckets a pre-body check
// ([Stack.UploadHandler]) already drew, so [Policy.Evaluate] does not draw
// them twice. Unexported and bound to the user it was drawn for.
type rateCheckedKey struct{}

func withRateChecked(ctx context.Context, u storage.User) context.Context {
	return context.WithValue(ctx, rateCheckedKey{}, u.ID)
}

func rateChecked(ctx context.Context, u storage.User) bool {
	id, ok := ctx.Value(rateCheckedKey{}).(uuid.UUID)
	return ok && id == u.ID
}

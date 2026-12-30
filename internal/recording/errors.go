package recording

import "errors"

// Canonical sentinel errors shared across internal/recording, internal/session,
// internal/rpc, and internal/presence.
var (
	// ErrAlreadyActive is returned when Start is called while a recording is
	// already running for the Voice Session.
	ErrAlreadyActive = errors.New("recording: already active")

	// ErrNotActive is returned when Stop is called while no recording is
	// running for the Voice Session.
	ErrNotActive = errors.New("recording: not active")

	// ErrQuotaExceeded is returned when persisting a recording chunk exceeds
	// the tenant's blob storage quota (max_blob_bytes).
	ErrQuotaExceeded = errors.New("recording: storage quota exceeded")
)

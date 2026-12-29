// Package scenebackdrop resolves Scene backdrop metadata, serves Scene backdrop
// image bytes over authenticated HTTP, and posts Scene backdrop announcements
// to a Campaign's configured Discord text channel on live Scene switches
// (ADR-0072 amendment).
package scenebackdrop

import (
	"strings"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/blob"
)

// Rev computes the opaque, URL-safe cache-busting revision token for a Scene's
// resolved backdrop blob. Returns "" when blobKey is empty (no backdrop image).
// Derived from blob.ServeETag so it never leaks the raw blob key (which embeds
// the tenant ID) and changes whenever the linked Map/Node or its image changes.
func Rev(blobKey string, updatedAt time.Time) string {
	if blobKey == "" {
		return ""
	}
	return strings.Trim(blob.ServeETag(blobKey, updatedAt), `"`)
}

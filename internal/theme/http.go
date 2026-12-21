package theme

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// AssetCSP is the strict sandboxed Content-Security-Policy emitted on every
// Theme wallpaper asset response (ADR-0076 §6). Even though SVGs are strictly
// sanitized server-side and rendered via <img>, the sandbox directive ensures a
// direct navigation to the asset URL runs with a unique opaque origin and zero
// script or subresource capability.
const AssetCSP = "default-src 'none'; style-src 'unsafe-inline'; sandbox"

// AssetStore is the narrow storage read surface [AssetServer] requires.
// *storage.Store satisfies it.
type AssetStore interface {
	GetThemeAssetInTenant(ctx context.Context, tenantID, themeID uuid.UUID, surface string) (storage.ThemeAsset, error)
	GetCampaignThemeAsset(ctx context.Context, campaignID, themeID uuid.UUID, surface string) (storage.ThemeAsset, error)
}

// AssetServer serves GET /api/v1/themes/{themeId}/assets/{surface} (ADR-0076 §6).
//
// CONTRACT: its mount row MUST be TenantRequired with GuestAny() and
// CampaignScope: true so the shared auth policy authenticates the caller,
// injects TenantID (and GuestScope when acting as a Campaign Guest), and parses
// ?campaign= into the request context.
type AssetServer struct {
	store AssetStore
	blobs blob.Store
	log   *slog.Logger
}

// NewAssetServer wraps the theme asset store and blob store.
func NewAssetServer(store AssetStore, blobs blob.Store, log *slog.Logger) *AssetServer {
	if log == nil {
		log = slog.Default()
	}
	return &AssetServer{store: store, blobs: blobs, log: log}
}

// ServeAsset streams one Theme wallpaper asset with strict multi-tenant and
// Campaign Guest isolation (ADR-0076 §6):
//   - Tenant Members may read assets for any Theme owned by their active Tenant.
//   - Campaign Guests may read assets ONLY when ?campaign= matches their active
//     Workspace's Campaign AND that Campaign's bound theme_id equals {themeId}
//     (404 NotFound otherwise).
func (s *AssetServer) ServeAsset(w http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	tenantID, ok := auth.TenantID(ctx)
	if !ok {
		http.Error(w, "unauthenticated", http.StatusUnauthorized)
		return
	}

	themeID, err := uuid.Parse(req.PathValue("themeId"))
	if err != nil {
		http.NotFound(w, req)
		return
	}
	surface := req.PathValue("surface")
	if !ValidSurface(surface) {
		http.NotFound(w, req)
		return
	}

	var asset storage.ThemeAsset
	if guest, isGuest := auth.Guest(ctx); isGuest {
		// Campaign Guests MUST pass ?campaign=<active-guest-campaign-id> and
		// that Campaign must be bound to {themeId} (ADR-0076 §6).
		reqCampaign, hasReq := auth.RequestedCampaign(ctx)
		if !hasReq || reqCampaign != guest.CampaignID {
			http.NotFound(w, req)
			return
		}
		asset, err = s.store.GetCampaignThemeAsset(ctx, guest.CampaignID, themeID, surface)
	} else {
		asset, err = s.store.GetThemeAssetInTenant(ctx, tenantID, themeID, surface)
	}

	if errors.Is(err, storage.ErrNotFound) {
		http.NotFound(w, req)
		return
	}
	if err != nil {
		s.log.Error("theme asset: load metadata", "err", err, "theme_id", themeID, "surface", surface, "tenant_id", tenantID)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if asset.BlobKey == "" {
		http.NotFound(w, req)
		return
	}

	if err := blob.Serve(w, req, s.blobs, asset.BlobKey, blob.ServeOptions{
		ContentType: asset.ContentType,
		ModTime:     asset.UpdatedAt,
		CSP:         AssetCSP,
	}); err != nil {
		s.log.Error("theme asset: serve blob", "err", err, "theme_id", themeID, "surface", surface)
	}
}

package scenebackdrop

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

// CacheControlVersioned is the Cache-Control header emitted when the request
// carries a ?v=<rev> token matching the current backdrop revision. The URL is
// content-versioned for that exact (blob_key, updated_at) pair, so browsers
// can reuse the cached image across React re-renders without revalidating while
// staying private to the browser cache.
const CacheControlVersioned = "private, max-age=300"

// BackdropCSP is the sandboxed Content-Security-Policy emitted on Scene
// backdrop responses, matching Theme wallpaper assets (ADR-0076 §6).
const BackdropCSP = "default-src 'none'; style-src 'unsafe-inline'; sandbox"

// SceneStore is the narrow storage read surface [Server] needs; *storage.Store
// satisfies it.
type SceneStore interface {
	GetScene(ctx context.Context, campaignID, id uuid.UUID) (storage.Scene, error)
}

// CampaignResolver resolves the request's scoped Campaign server-side,
// honoring ?campaign= (ADR-0075). ok=false means no campaign resolves.
type CampaignResolver func(ctx context.Context) (uuid.UUID, bool, error)

// ActiveSceneResolver reports the currently active live Scene ID for a
// Campaign within tenantID. ok=false means either no Voice Session is live for
// campaignID or no Scene is active on it.
type ActiveSceneResolver func(ctx context.Context, tenantID, campaignID uuid.UUID) (uuid.UUID, bool, error)

// Server serves GET /api/v1/scenes/{id}/backdrop.
//
// CONTRACT: its mount row MUST declare TenantRequired,
// GuestWith(RightTranscriptsRead), and CampaignScope: true.
//
// Authorization:
//   - Tenant Members (GMs): may load the backdrop of any Scene belonging to
//     their resolved/scoped Campaign.
//   - Campaign Guests (transcripts.read): may load the backdrop ONLY when {id}
//     is the currently active Scene of a live Voice Session in their guest
//     Campaign. Guests can never enumerate prepared scenes, maps, or nodes,
//     and never need maps.read or wiki.read to view the active scene backdrop.
//     If the GM explicitly linked a gm_private Map or Node as a Scene's
//     backdrop and activated that Scene live, the image bytes are served to
//     the live session's guests (without exposing the Map/Node ID or metadata).
type Server struct {
	store       SceneStore
	blobs       blob.Store
	resolve     CampaignResolver
	activeScene ActiveSceneResolver
	log         *slog.Logger
}

// NewServer builds a Scene backdrop HTTP server. A nil resolve or nil
// activeScene fails closed (404) for the respective caller tier.
func NewServer(
	store SceneStore,
	blobs blob.Store,
	resolve CampaignResolver,
	activeScene ActiveSceneResolver,
	log *slog.Logger,
) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{
		store:       store,
		blobs:       blobs,
		resolve:     resolve,
		activeScene: activeScene,
		log:         log,
	}
}

// ServeBackdrop streams the linked backdrop image of Scene {id}.
func (s *Server) ServeBackdrop(w http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	tenantID, ok := auth.TenantID(ctx)
	if !ok {
		http.Error(w, "unauthenticated", http.StatusUnauthorized)
		return
	}
	sceneID, err := uuid.Parse(req.PathValue("id"))
	if err != nil {
		http.NotFound(w, req)
		return
	}

	var campaignID uuid.UUID
	if guest, isGuest := auth.Guest(ctx); isGuest {
		if reqCampaign, hasReq := auth.RequestedCampaign(ctx); hasReq && reqCampaign != guest.CampaignID {
			http.NotFound(w, req)
			return
		}
		if s.activeScene == nil {
			http.NotFound(w, req)
			return
		}
		activeID, live, aerr := s.activeScene(ctx, tenantID, guest.CampaignID)
		if aerr != nil {
			s.log.Error("scene backdrop: resolve active scene for guest", "err", aerr, "scene", sceneID, "campaign", guest.CampaignID)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if !live || activeID != sceneID {
			http.NotFound(w, req)
			return
		}
		campaignID = guest.CampaignID
	} else {
		if s.resolve == nil {
			http.NotFound(w, req)
			return
		}
		cid, rok, rerr := s.resolve(ctx)
		if rerr != nil {
			s.log.Error("scene backdrop: resolve active campaign", "err", rerr, "scene", sceneID, "tenant", tenantID)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if !rok {
			http.NotFound(w, req)
			return
		}
		campaignID = cid
	}

	sc, err := s.store.GetScene(ctx, campaignID, sceneID)
	if errors.Is(err, storage.ErrNotFound) {
		http.NotFound(w, req)
		return
	}
	if err != nil {
		s.log.Error("scene backdrop: load scene", "err", err, "scene", sceneID, "campaign", campaignID)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if sc.BackdropBlobKey == "" {
		http.NotFound(w, req)
		return
	}

	rev := Rev(sc.BackdropBlobKey, sc.BackdropUpdatedAt)
	cc := ""
	if v := req.URL.Query().Get("v"); v != "" && v == rev {
		cc = CacheControlVersioned
	}
	if err := blob.Serve(w, req, s.blobs, sc.BackdropBlobKey, blob.ServeOptions{
		ModTime:      sc.BackdropUpdatedAt,
		CSP:          BackdropCSP,
		CacheControl: cc,
	}); err != nil {
		s.log.Error("scene backdrop: serve blob", "err", err, "scene", sceneID)
	}
}

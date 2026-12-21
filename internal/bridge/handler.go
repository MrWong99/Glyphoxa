package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/audit"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

const (
	// DefaultExternalSource is assumed when an external_id is supplied without
	// naming external_source explicitly.
	DefaultExternalSource = "foundry"

	maxPairBodyBytes        = 4 << 10
	maxPartyMarkerBodyBytes = 16 << 10
	maxDocumentBodyBytes    = 512 << 10
)

// TokenAuthenticator is the minimal read seam shared by the bridge handler and
// future machine-token consumers (such as the MCP server in #731).
type TokenAuthenticator interface {
	AuthenticateMachineToken(ctx context.Context, tokenHash string) (storage.MachineToken, error)
}

// Store is the narrow storage seam the VTT bridge handler needs; *storage.Store
// satisfies it.
type Store interface {
	TokenAuthenticator
	RedeemBridgePairingCode(ctx context.Context, codeHash, newTokenHash, lastFour string) (storage.MachineToken, error)
	GetCampaign(ctx context.Context, id uuid.UUID) (storage.Campaign, error)
	GetMap(ctx context.Context, campaignID, id uuid.UUID) (storage.CampaignMap, error)
	ResolveMapByExternalID(ctx context.Context, campaignID uuid.UUID, source, externalID string) (storage.CampaignMap, error)
	GetPin(ctx context.Context, campaignID, id uuid.UUID) (storage.MapPin, error)
	ResolvePinByExternalID(ctx context.Context, campaignID, mapID uuid.UUID, source, externalID string) (storage.MapPin, error)
	GetRunningVoiceSession(ctx context.Context, campaignID uuid.UUID) (storage.VoiceSession, error)
	SetPartyMarker(ctx context.Context, campaignID, sessionID uuid.UUID, mapID, pinID uuid.NullUUID, x, y *float64) error
	GetPartyMarker(ctx context.Context, campaignID, sessionID uuid.UUID) (storage.PartyMarker, error)
	ResolveNodeByExternalID(ctx context.Context, campaignID uuid.UUID, source, externalID string) (storage.KGNode, error)
	CreateNode(ctx context.Context, n storage.NewKGNode) (storage.KGNode, error)
	UpdateNode(ctx context.Context, u storage.KGNodeUpdate) (storage.KGNode, error)
	ReplaceNodeAspects(ctx context.Context, campaignID, nodeID uuid.UUID, w storage.KGNodeAspectWrite) error
	GetButler(ctx context.Context, campaignID uuid.UUID) (storage.Agent, error)
	CreateKnowledgeProposal(ctx context.Context, campaignID, agentID uuid.UUID, proposedWrite []byte, surface storage.ProposalSurface) error
}

// Compile-time assertion: *storage.Store satisfies Store.
var _ Store = (*storage.Store)(nil)

// AuthenticateRequest extracts a Bearer glx_ token from authHeader and resolves
// it against store. Never inspects cookies.
func AuthenticateRequest(ctx context.Context, authHeader string, store TokenAuthenticator) (storage.MachineToken, error) {
	raw, ok := ExtractBearerToken(authHeader)
	if !ok {
		return storage.MachineToken{}, storage.ErrNotFound
	}
	return store.AuthenticateMachineToken(ctx, HashToken(raw))
}

// Handler serves the /api/bridge/v1/... endpoints with strict cookie-free CORS,
// bearer token auth, ADR-0069 rate limiting, and ADR-0068 audit logging.
type Handler struct {
	Store           Store
	Limiter         *limits.Limiter
	LimitCfg        limits.Config
	Quota           *limits.Quota
	Audit           audit.Sink
	TrustedIPHeader string
	Log             *slog.Logger
	// mintToken overrides token generation in tests.
	mintToken func() (raw, hash, lastFour string, err error)
}

func (h *Handler) logger() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

func (h *Handler) limitsCfg() limits.Config {
	if h.LimitCfg.BridgeToken.Burst > 0 {
		return h.LimitCfg
	}
	return limits.DefaultConfig()
}

func (h *Handler) mint() (raw, hash, lastFour string, err error) {
	if h.mintToken != nil {
		return h.mintToken()
	}
	return NewMachineToken()
}

// Mounts returns the ServeMux pattern→handler table for the VTT bridge. Every
// route is wrapped in strict cookie-free CORS headers.
func (h *Handler) Mounts() map[string]http.Handler {
	return map[string]http.Handler{
		"OPTIONS /api/bridge/v1/{path...}": WithCORS(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})),
		"POST /api/bridge/v1/pair":         WithCORS(http.HandlerFunc(h.handlePair)),
		"GET /api/bridge/v1/status":        WithCORS(http.HandlerFunc(h.handleStatus)),
		"PUT /api/bridge/v1/party-marker":  WithCORS(http.HandlerFunc(h.handleSetPartyMarker)),
		"POST /api/bridge/v1/party-marker": WithCORS(http.HandlerFunc(h.handleSetPartyMarker)),
		"POST /api/bridge/v1/documents":    WithCORS(http.HandlerFunc(h.handlePushDocument)),
	}
}

// WithCORS attaches permissive non-credentialed CORS headers for self-hosted
// VTT browser origins (ADR-0016 amendment, #729). Access-Control-Allow-Credentials
// is deliberately NEVER set, and cookies are never read. Exported so outer
// middleware (such as per-IP rate limiting) on /api/bridge/v1/... can emit
// readable CORS headers on 429 responses too.
func WithCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr := w.Header()
		hdr.Set("Access-Control-Allow-Origin", "*")
		hdr.Set("Access-Control-Allow-Methods", "GET, POST, PUT, OPTIONS")
		hdr.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		hdr.Set("Access-Control-Max-Age", "600")
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) forwardedFor(r *http.Request) string {
	if h.TrustedIPHeader != "" {
		if v := strings.TrimSpace(r.Header.Get(h.TrustedIPHeader)); v != "" {
			return v
		}
	}
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		hops := strings.Split(xff[len(xff)-1], ",")
		return strings.TrimSpace(hops[len(hops)-1])
	}
	return ""
}

func (h *Handler) clientKey(r *http.Request) (string, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return "", false
	}
	return limits.ClientKey(peer, h.forwardedFor(r))
}

func (h *Handler) clientIP(r *http.Request) string {
	ip := h.forwardedFor(r)
	if ip == "" {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err == nil {
			ip = host
		} else {
			ip = r.RemoteAddr
		}
	}
	if addr, err := netip.ParseAddr(ip); err == nil {
		ip = addr.String()
	}
	if len(ip) > 64 {
		ip = ip[:64]
	}
	return ip
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{
		"error":   code,
		"message": message,
	})
}

func writeRateLimited(w http.ResponseWriter, retryAfter time.Duration) {
	secs := max(int(math.Ceil(retryAfter.Seconds())), 1)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeErr(w, http.StatusTooManyRequests, "rate_limited", "too many requests; retry later")
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing data after JSON body")
	}
	return nil
}

func (h *Handler) recordAudit(ctx context.Context, r *http.Request, action, outcome string, tok *storage.MachineToken, targets map[string]string, dur time.Duration) {
	if h.Audit == nil {
		return
	}
	cleanTargets := make(map[string]string, len(targets)+1)
	for k, v := range targets {
		if v != "" {
			cleanTargets[k] = audit.Clean(v)
		}
	}
	ev := storage.AuditEvent{
		Source:             storage.AuditSourceBridge,
		Action:             action,
		Outcome:            outcome,
		NoCampaignFallback: true,
		IP:                 audit.Clean(h.clientIP(r)),
		UA:                 audit.Clean(r.UserAgent()),
		Duration:           dur,
	}
	if tok != nil {
		tid := tok.TenantID
		cid := tok.CampaignID
		ev.TenantID = &tid
		ev.CampaignID = &cid
		ev.ActorName = "bridge:" + audit.Clean(tok.Name)
		cleanTargets["token_id"] = tok.ID.String()
	}
	if len(cleanTargets) > 0 {
		ev.Targets = cleanTargets
	}
	h.Audit.Record(ctx, ev)
}

// authenticate verifies Authorization: Bearer glx_... strictly (never cookies),
// enforces per-token + per-tenant (+ daily mutation) rate limits, and checks
// requiredScope. On failure it writes the HTTP error response and returns false.
func (h *Handler) authenticate(w http.ResponseWriter, r *http.Request, action, requiredScope string, isMutation bool) (storage.MachineToken, bool) {
	tok, err := AuthenticateRequest(r.Context(), r.Header.Get("Authorization"), h.Store)
	if errors.Is(err, storage.ErrNotFound) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "missing, invalid, expired, or revoked bearer token")
		return storage.MachineToken{}, false
	}
	if err != nil {
		h.logger().Error("bridge: authenticate machine token failed", "action", action, "err", err)
		writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
		return storage.MachineToken{}, false
	}

	// ADR-0069 rate limiting: per-token + per-tenant (+ daily mutation cap).
	if h.Limiter != nil {
		cfg := h.limitsCfg()
		class := limits.ClassRead.String()
		if isMutation {
			class = limits.ClassWrite.String()
		}
		if ok, wait := h.Limiter.Allow(limits.ScopeBridgeToken, tok.ID.String(), cfg.BridgeToken); !ok {
			h.Limiter.Refused(class, limits.ScopeBridgeToken)
			writeRateLimited(w, wait)
			return storage.MachineToken{}, false
		}
		if ok, wait := h.Limiter.Allow(limits.ScopeBridgeTenant, tok.TenantID.String(), cfg.BridgeTenant); !ok {
			h.Limiter.Refused(class, limits.ScopeBridgeTenant)
			writeRateLimited(w, wait)
			return storage.MachineToken{}, false
		}
		if isMutation {
			if ok, wait := h.Limiter.Allow(limits.ScopeBridgeDaily, tok.TenantID.String(), cfg.BridgeDaily); !ok {
				h.Limiter.Refused(class, limits.ScopeBridgeDaily)
				writeRateLimited(w, wait)
				return storage.MachineToken{}, false
			}
		}
	}

	if requiredScope != "" && !tok.HasScope(requiredScope) {
		if h.Limiter == nil {
			h.recordAudit(r.Context(), r, action, "permission_denied", &tok, nil, 0)
		} else if ok, _ := h.Limiter.Allow(limits.ScopeDenial, "token:"+tok.ID.String(), h.limitsCfg().Denial); ok {
			h.recordAudit(r.Context(), r, action, "permission_denied", &tok, nil, 0)
		} else {
			h.Limiter.DenialSuppressed()
		}
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error":          "insufficient_scope",
			"required_scope": requiredScope,
			"message":        "token lacks required scope " + requiredScope,
		})
		return storage.MachineToken{}, false
	}

	return tok, true
}

// --- POST /api/bridge/v1/pair -----------------------------------------------

type pairRequest struct {
	Code string `json:"code"`
}

type pairResponse struct {
	Token      string     `json:"token"`
	TokenID    string     `json:"token_id"`
	CampaignID string     `json:"campaign_id"`
	Name       string     `json:"name"`
	Visibility string     `json:"visibility"`
	Scopes     []string   `json:"scopes"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
}

func (h *Handler) handlePair(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	const action = "POST /api/bridge/v1/pair"

	// Strict per-IP and process-wide auth rate limits before touching the database.
	if h.Limiter != nil {
		cfg := h.limitsCfg()
		if ip, ok := h.clientKey(r); ok {
			if allowed, wait := h.Limiter.Allow(limits.ScopeAuth, "bridge_pair:"+ip, cfg.Auth); !allowed {
				h.Limiter.Refused("auth", limits.ScopeAuth)
				writeRateLimited(w, wait)
				return
			}
		}
		if cfg.AuthGlobal.Burst > 0 {
			if allowed, wait := h.Limiter.Allow(limits.ScopeAuth, "bridge_pair:global", cfg.AuthGlobal); !allowed {
				h.Limiter.Refused("auth", limits.ScopeAuth)
				writeRateLimited(w, wait)
				return
			}
		}
	}

	var req pairRequest
	if err := decodeJSONBody(w, r, maxPairBodyBytes, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	codeHash := HashPairingCode(req.Code)
	if codeHash == "" {
		writeErr(w, http.StatusBadRequest, "invalid_request", "pairing code is required")
		return
	}

	rawTok, tokHash, lastFour, err := h.mint()
	if err != nil {
		h.logger().Error("bridge: mint token failed", "err", err)
		writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	tok, err := h.Store.RedeemBridgePairingCode(r.Context(), codeHash, tokHash, lastFour)
	if errors.Is(err, storage.ErrNotFound) {
		writeErr(w, http.StatusUnauthorized, "invalid_or_expired_code", "pairing code is invalid, expired, or already used")
		return
	}
	if err != nil {
		h.logger().Error("bridge: redeem pairing code failed", "err", err)
		writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	h.recordAudit(r.Context(), r, action, storage.AuditOutcomeOK, &tok, nil, time.Since(start))
	writeJSON(w, http.StatusOK, pairResponse{
		Token:      rawTok,
		TokenID:    tok.ID.String(),
		CampaignID: tok.CampaignID.String(),
		Name:       tok.Name,
		Visibility: tok.Visibility,
		Scopes:     tok.Scopes,
		ExpiresAt:  tok.ExpiresAt,
	})
}

// --- GET /api/bridge/v1/status ----------------------------------------------

type statusResponse struct {
	TokenID      string     `json:"token_id"`
	CampaignID   string     `json:"campaign_id"`
	CampaignName string     `json:"campaign_name"`
	Name         string     `json:"name"`
	Visibility   string     `json:"visibility"`
	Scopes       []string   `json:"scopes"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
}

func (h *Handler) handleStatus(w http.ResponseWriter, r *http.Request) {
	tok, ok := h.authenticate(w, r, "GET /api/bridge/v1/status", "", false)
	if !ok {
		return
	}
	camp, err := h.Store.GetCampaign(r.Context(), tok.CampaignID)
	if err != nil {
		h.logger().Error("bridge: status load campaign failed", "campaign_id", tok.CampaignID, "err", err)
		writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	writeJSON(w, http.StatusOK, statusResponse{
		TokenID:      tok.ID.String(),
		CampaignID:   tok.CampaignID.String(),
		CampaignName: camp.Name,
		Name:         tok.Name,
		Visibility:   tok.Visibility,
		Scopes:       tok.Scopes,
		ExpiresAt:    tok.ExpiresAt,
	})
}

// --- PUT / POST /api/bridge/v1/party-marker ---------------------------------

type partyMarkerRequest struct {
	MapID          string   `json:"map_id,omitempty"`
	ExternalSource string   `json:"external_source,omitempty"`
	ExternalID     string   `json:"external_id,omitempty"`
	PinID          string   `json:"pin_id,omitempty"`
	PinExternalID  string   `json:"pin_external_id,omitempty"`
	X              *float64 `json:"x,omitempty"`
	Y              *float64 `json:"y,omitempty"`
	Clear          bool     `json:"clear,omitempty"`
}

type partyMarkerResponse struct {
	SessionID string   `json:"session_id"`
	MapID     string   `json:"map_id,omitempty"`
	MapName   string   `json:"map_name,omitempty"`
	PinID     string   `json:"pin_id,omitempty"`
	PinLabel  string   `json:"pin_label,omitempty"`
	X         *float64 `json:"x,omitempty"`
	Y         *float64 `json:"y,omitempty"`
}

func (h *Handler) handleSetPartyMarker(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	const action = "PUT /api/bridge/v1/party-marker"

	tok, ok := h.authenticate(w, r, action, storage.TokenScopeMapWrite, true)
	if !ok {
		return
	}

	var req partyMarkerRequest
	if err := decodeJSONBody(w, r, maxPartyMarkerBodyBytes, &req); err != nil {
		h.recordAudit(r.Context(), r, action, "400", &tok, nil, time.Since(start))
		writeErr(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}

	var mapID, pinID uuid.NullUUID
	var x, y *float64
	targets := map[string]string{}

	if !req.Clear {
		src := strings.TrimSpace(req.ExternalSource)
		if src == "" {
			src = DefaultExternalSource
		}

		// Resolve Map by UUID or external_id.
		var cm storage.CampaignMap
		switch {
		case strings.TrimSpace(req.MapID) != "":
			id, err := uuid.Parse(strings.TrimSpace(req.MapID))
			if err != nil {
				h.recordAudit(r.Context(), r, action, "400", &tok, nil, time.Since(start))
				writeErr(w, http.StatusBadRequest, "invalid_map_id", "map_id must be a valid UUID")
				return
			}
			cm, err = h.Store.GetMap(r.Context(), tok.CampaignID, id)
			if errors.Is(err, storage.ErrNotFound) {
				h.recordAudit(r.Context(), r, action, "404", &tok, map[string]string{"map_id": id.String()}, time.Since(start))
				writeErr(w, http.StatusNotFound, "map_not_found", "map not found in this campaign")
				return
			}
			if err != nil {
				h.logger().Error("bridge: get map failed", "campaign_id", tok.CampaignID, "map_id", id, "err", err)
				h.recordAudit(r.Context(), r, action, "500", &tok, map[string]string{"map_id": id.String()}, time.Since(start))
				writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
				return
			}
		case strings.TrimSpace(req.ExternalID) != "":
			extID := strings.TrimSpace(req.ExternalID)
			var err error
			cm, err = h.Store.ResolveMapByExternalID(r.Context(), tok.CampaignID, src, extID)
			if errors.Is(err, storage.ErrNotFound) {
				h.recordAudit(r.Context(), r, action, "404", &tok, map[string]string{"external_id": extID}, time.Since(start))
				writeErr(w, http.StatusNotFound, "map_not_found", "no map matches external_id in this campaign")
				return
			}
			if errors.Is(err, storage.ErrConflict) {
				h.recordAudit(r.Context(), r, action, "409", &tok, map[string]string{"external_id": extID}, time.Since(start))
				writeErr(w, http.StatusConflict, "ambiguous_external_id", "multiple maps match external_id in this campaign")
				return
			}
			if err != nil {
				h.logger().Error("bridge: resolve map by external_id failed", "campaign_id", tok.CampaignID, "err", err)
				h.recordAudit(r.Context(), r, action, "500", &tok, map[string]string{"external_id": extID}, time.Since(start))
				writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
				return
			}
		default:
			h.recordAudit(r.Context(), r, action, "400", &tok, nil, time.Since(start))
			writeErr(w, http.StatusBadRequest, "missing_map", "either map_id, external_id, or clear=true is required")
			return
		}

		// Player-visibility tokens cannot see or target GM-private maps.
		if tok.Visibility != storage.TokenVisibilityGM && cm.GMPrivate {
			h.recordAudit(r.Context(), r, action, "404", &tok, map[string]string{"map_id": cm.ID.String()}, time.Since(start))
			writeErr(w, http.StatusNotFound, "map_not_found", "map not found in this campaign")
			return
		}
		mapID = uuid.NullUUID{UUID: cm.ID, Valid: true}
		targets["map_id"] = cm.ID.String()

		// Optional Pin resolution (by UUID or external_id).
		switch {
		case strings.TrimSpace(req.PinID) != "":
			pid, err := uuid.Parse(strings.TrimSpace(req.PinID))
			if err != nil {
				h.recordAudit(r.Context(), r, action, "400", &tok, targets, time.Since(start))
				writeErr(w, http.StatusBadRequest, "invalid_pin_id", "pin_id must be a valid UUID")
				return
			}
			pin, err := h.Store.GetPin(r.Context(), tok.CampaignID, pid)
			if errors.Is(err, storage.ErrNotFound) || (err == nil && pin.MapID != cm.ID) || (err == nil && tok.Visibility != storage.TokenVisibilityGM && pin.Hidden()) {
				h.recordAudit(r.Context(), r, action, "404", &tok, targets, time.Since(start))
				writeErr(w, http.StatusNotFound, "pin_not_found", "pin not found on this map")
				return
			}
			if err != nil {
				h.logger().Error("bridge: get pin failed", "campaign_id", tok.CampaignID, "pin_id", pid, "err", err)
				h.recordAudit(r.Context(), r, action, "500", &tok, targets, time.Since(start))
				writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
				return
			}
			pinID = uuid.NullUUID{UUID: pin.ID, Valid: true}
			targets["pin_id"] = pin.ID.String()
		case strings.TrimSpace(req.PinExternalID) != "":
			pExt := strings.TrimSpace(req.PinExternalID)
			pin, err := h.Store.ResolvePinByExternalID(r.Context(), tok.CampaignID, cm.ID, src, pExt)
			if errors.Is(err, storage.ErrNotFound) || (err == nil && tok.Visibility != storage.TokenVisibilityGM && pin.Hidden()) {
				h.recordAudit(r.Context(), r, action, "404", &tok, targets, time.Since(start))
				writeErr(w, http.StatusNotFound, "pin_not_found", "pin not found on this map")
				return
			}
			if errors.Is(err, storage.ErrConflict) {
				h.recordAudit(r.Context(), r, action, "409", &tok, targets, time.Since(start))
				writeErr(w, http.StatusConflict, "ambiguous_pin_external_id", "multiple pins match pin_external_id on this map")
				return
			}
			if err != nil {
				h.logger().Error("bridge: resolve pin by external_id failed", "campaign_id", tok.CampaignID, "err", err)
				h.recordAudit(r.Context(), r, action, "500", &tok, targets, time.Since(start))
				writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
				return
			}
			pinID = uuid.NullUUID{UUID: pin.ID, Valid: true}
			targets["pin_id"] = pin.ID.String()
		}

		// Optional normalized (x, y) coordinates.
		if (req.X != nil) != (req.Y != nil) {
			h.recordAudit(r.Context(), r, action, "400", &tok, targets, time.Since(start))
			writeErr(w, http.StatusBadRequest, "invalid_coordinates", "x and y must both be provided together")
			return
		}
		if req.X != nil && req.Y != nil {
			xv, yv := *req.X, *req.Y
			if math.IsNaN(xv) || math.IsInf(xv, 0) || math.IsNaN(yv) || math.IsInf(yv, 0) ||
				xv < 0 || xv > 1 || yv < 0 || yv > 1 {
				h.recordAudit(r.Context(), r, action, "400", &tok, targets, time.Since(start))
				writeErr(w, http.StatusBadRequest, "invalid_coordinates", "x and y must be finite numbers between 0 and 1")
				return
			}
			x, y = &xv, &yv
		}
	}

	// Find the Campaign's live Voice Session.
	vs, err := h.Store.GetRunningVoiceSession(r.Context(), tok.CampaignID)
	if errors.Is(err, storage.ErrNotFound) {
		h.recordAudit(r.Context(), r, action, "409", &tok, targets, time.Since(start))
		writeErr(w, http.StatusConflict, "no_active_session", "no live voice session is running for this campaign")
		return
	}
	if err != nil {
		h.logger().Error("bridge: get running voice session failed", "campaign_id", tok.CampaignID, "err", err)
		h.recordAudit(r.Context(), r, action, "500", &tok, targets, time.Since(start))
		writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	targets["session_id"] = vs.ID.String()

	if err := h.Store.SetPartyMarker(r.Context(), tok.CampaignID, vs.ID, mapID, pinID, x, y); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			h.recordAudit(r.Context(), r, action, "404", &tok, targets, time.Since(start))
			writeErr(w, http.StatusNotFound, "marker_target_not_found", "voice session, map, or pin no longer exists")
			return
		}
		h.logger().Error("bridge: set party marker failed", "session_id", vs.ID, "err", err)
		h.recordAudit(r.Context(), r, action, "500", &tok, targets, time.Since(start))
		writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	resp := partyMarkerResponse{SessionID: vs.ID.String(), X: x, Y: y}
	if mapID.Valid {
		resp.MapID = mapID.UUID.String()
	}
	if pinID.Valid {
		resp.PinID = pinID.UUID.String()
	}
	if pm, err := h.Store.GetPartyMarker(r.Context(), tok.CampaignID, vs.ID); err == nil {
		resp.MapName = pm.MapName
		resp.PinLabel = pm.PinLabel
		resp.X, resp.Y = pm.X, pm.Y
	}

	h.recordAudit(r.Context(), r, action, storage.AuditOutcomeOK, &tok, targets, time.Since(start))
	writeJSON(w, http.StatusOK, resp)
}

package mcp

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
	"github.com/MrWong99/Glyphoxa/internal/bridge"
	"github.com/MrWong99/Glyphoxa/internal/glyphoxatools"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/recap"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

const (
	maxMCPBodyBytes = 256 << 10 // 256 KiB per JSON-RPC request
)

// Store is the narrow storage seam the Glyphoxa MCP server needs; *storage.Store
// satisfies it.
type Store interface {
	bridge.TokenAuthenticator
	SearchNodes(ctx context.Context, campaignID uuid.UUID, query string, limit int) ([]storage.KGNode, error)
	SearchPublicNodes(ctx context.Context, campaignID uuid.UUID, query string, limit int) ([]storage.KGNode, error)
	SearchTranscriptLines(ctx context.Context, campaignID uuid.UUID, query string, limit int) ([]storage.TranscriptLine, error)
	ListVoiceSessions(ctx context.Context, campaignID uuid.UUID, limit int) ([]storage.VoiceSession, error)
	ListMaps(ctx context.Context, campaignID uuid.UUID) ([]storage.CampaignMap, error)
	ListPlayerMaps(ctx context.Context, campaignID uuid.UUID) ([]storage.CampaignMap, error)
	GetMap(ctx context.Context, campaignID, id uuid.UUID) (storage.CampaignMap, error)
	ResolveMapByExternalID(ctx context.Context, campaignID uuid.UUID, source, externalID string) (storage.CampaignMap, error)
	ListPins(ctx context.Context, campaignID, mapID uuid.UUID) ([]storage.MapPin, error)
	ListPlayerPins(ctx context.Context, campaignID, mapID uuid.UUID) ([]storage.MapPin, error)
	GetPin(ctx context.Context, campaignID, id uuid.UUID) (storage.MapPin, error)
	ResolvePinByExternalID(ctx context.Context, campaignID, mapID uuid.UUID, source, externalID string) (storage.MapPin, error)
	GetRunningVoiceSession(ctx context.Context, campaignID uuid.UUID) (storage.VoiceSession, error)
	SetPartyMarker(ctx context.Context, campaignID, sessionID uuid.UUID, mapID, pinID uuid.NullUUID, x, y *float64) error
	GetButler(ctx context.Context, campaignID uuid.UUID) (storage.Agent, error)
	CreateKnowledgeProposal(ctx context.Context, campaignID, agentID uuid.UUID, proposedWrite []byte, surface storage.ProposalSurface) error
}

// RecapEngine is the narrow recap seam; *recap.Engine satisfies it.
type RecapEngine interface {
	Recap(ctx context.Context, sessionIDs []uuid.UUID) (recap.Result, error)
}

// Compile-time assertions.
var (
	_ Store       = (*storage.Store)(nil)
	_ RecapEngine = (*recap.Engine)(nil)
)

// Handler serves the Glyphoxa MCP Streamable HTTP endpoint (/mcp).
type Handler struct {
	Store           Store
	Recap           RecapEngine
	Tools           *glyphoxatools.Service
	Limiter         *limits.Limiter
	LimitCfg        limits.Config
	Audit           audit.Sink
	TrustedIPHeader string
	Log             *slog.Logger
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

// Mounts returns the ServeMux pattern→handler table for /mcp.
func (h *Handler) Mounts() map[string]http.Handler {
	methodNotAllowed := WithCORS(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", "POST, OPTIONS")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	return map[string]http.Handler{
		"OPTIONS /mcp": WithCORS(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})),
		"POST /mcp":   WithCORS(http.HandlerFunc(h.handlePost)),
		"GET /mcp":    methodNotAllowed,
		"DELETE /mcp": methodNotAllowed,
	}
}

// WithCORS attaches permissive non-credentialed CORS headers for external
// browser/VTT MCP clients (ADR-0028 amendment, #731). Access-Control-Allow-Credentials
// is deliberately NEVER set, and cookies are never read.
func WithCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr := w.Header()
		hdr.Set("Access-Control-Allow-Origin", "*")
		hdr.Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		hdr.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, MCP-Protocol-Version, Mcp-Session-Id")
		hdr.Set("Access-Control-Max-Age", "600")
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) clientIP(r *http.Request) string {
	var ip string
	if h.TrustedIPHeader != "" {
		ip = strings.TrimSpace(r.Header.Get(h.TrustedIPHeader))
	}
	if ip == "" {
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			hops := strings.Split(xff[len(xff)-1], ",")
			ip = strings.TrimSpace(hops[len(hops)-1])
		}
	}
	if ip == "" {
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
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
		Source:             storage.AuditSourceMCP,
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
		ev.ActorName = "mcp:" + audit.Clean(tok.Name)
		cleanTargets["token_id"] = tok.ID.String()
	}
	if len(cleanTargets) > 0 {
		ev.Targets = cleanTargets
	}
	h.Audit.Record(ctx, ev)
}

func (h *Handler) recordDeniedAudit(ctx context.Context, r *http.Request, action string, tok storage.MachineToken) {
	if h.Limiter == nil {
		h.recordAudit(ctx, r, action, "permission_denied", &tok, nil, 0)
		return
	}
	if ok, _ := h.Limiter.Allow(limits.ScopeDenial, "mcp_token:"+tok.ID.String(), h.limitsCfg().Denial); ok {
		h.recordAudit(ctx, r, action, "permission_denied", &tok, nil, 0)
	} else {
		h.Limiter.DenialSuppressed()
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	writeJSON(w, http.StatusOK, jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func writeRPCError(w http.ResponseWriter, httpStatus int, id json.RawMessage, code int, msg string, data any) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	writeJSON(w, httpStatus, jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &jsonRPCError{
			Code:    code,
			Message: msg,
			Data:    data,
		},
	})
}

func writeRateLimited(w http.ResponseWriter, id json.RawMessage, retryAfter time.Duration) {
	secs := max(int(math.Ceil(retryAfter.Seconds())), 1)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeRPCError(w, http.StatusTooManyRequests, id, -32029, "rate limit exceeded; retry later", map[string]int{"retry_after_seconds": secs})
}

func (h *Handler) authenticate(w http.ResponseWriter, r *http.Request) (storage.MachineToken, bool) {
	tok, err := bridge.AuthenticateRequest(r.Context(), r.Header.Get("Authorization"), h.Store)
	if errors.Is(err, storage.ErrNotFound) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="glyphoxa-mcp"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error":   "unauthorized",
			"message": "missing, invalid, expired, or revoked bearer token",
		})
		return storage.MachineToken{}, false
	}
	if err != nil {
		h.logger().Error("mcp: authenticate machine token failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":   "internal_error",
			"message": "internal error",
		})
		return storage.MachineToken{}, false
	}

	if h.Limiter != nil {
		cfg := h.limitsCfg()
		if ok, wait := h.Limiter.Allow(limits.ScopeBridgeToken, tok.ID.String(), cfg.BridgeToken); !ok {
			h.Limiter.Refused(limits.ClassRead.String(), limits.ScopeBridgeToken)
			writeRateLimited(w, nil, wait)
			return storage.MachineToken{}, false
		}
		if ok, wait := h.Limiter.Allow(limits.ScopeBridgeTenant, tok.TenantID.String(), cfg.BridgeTenant); !ok {
			h.Limiter.Refused(limits.ClassRead.String(), limits.ScopeBridgeTenant)
			writeRateLimited(w, nil, wait)
			return storage.MachineToken{}, false
		}
	}

	return tok, true
}

func (h *Handler) checkDailyBudget(w http.ResponseWriter, id json.RawMessage, tok storage.MachineToken, class limits.Class) bool {
	if h.Limiter == nil {
		return true
	}
	cfg := h.limitsCfg()
	if ok, wait := h.Limiter.Allow(limits.ScopeBridgeDaily, tok.TenantID.String(), cfg.BridgeDaily); !ok {
		h.Limiter.Refused(class.String(), limits.ScopeBridgeDaily)
		writeRateLimited(w, id, wait)
		return false
	}
	return true
}

func (h *Handler) handlePost(w http.ResponseWriter, r *http.Request) {
	tok, ok := h.authenticate(w, r)
	if !ok {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxMCPBodyBytes)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		writeRPCError(w, http.StatusBadRequest, nil, codeParseError, "failed to read request body", nil)
		return
	}

	var req jsonRPCRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeRPCError(w, http.StatusBadRequest, nil, codeParseError, "invalid JSON-RPC payload", nil)
		return
	}
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		writeRPCError(w, http.StatusBadRequest, req.ID, codeInvalidRequest, "invalid JSON-RPC 2.0 request", nil)
		return
	}

	// MCP Streamable HTTP: client notifications (no id) get 202 Accepted.
	if req.isNotification() {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		var params initializeParams
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &params)
		}
		writeRPCResult(w, req.ID, initializeResult{
			ProtocolVersion: negotiateProtocolVersion(params.ProtocolVersion),
			Capabilities: serverCapabilities{
				Tools: &toolsCapability{ListChanged: false},
			},
			ServerInfo: implementationInfo{
				Name:    serverName,
				Version: serverVersion,
			},
		})
	case "ping":
		writeRPCResult(w, req.ID, map[string]any{})
	case "tools/list":
		writeRPCResult(w, req.ID, listToolsResult{
			Tools: toolsForToken(tok),
		})
	case "tools/call":
		h.handleToolCall(w, r, tok, req)
	default:
		writeRPCError(w, http.StatusOK, req.ID, codeMethodNotFound, "method not found: "+req.Method, nil)
	}
}

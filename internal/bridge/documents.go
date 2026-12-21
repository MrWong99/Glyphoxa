package bridge

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/foundry/htmlmd"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

const (
	maxDocNameRunes       = 200
	maxDocBodyRunes       = 100000
	maxDocExternalIDRunes = 256
	maxDocSourceRunes     = 64
	maxDocHTMLOutputBytes = 400000
)

type pushDocumentRequest struct {
	Source     string `json:"source,omitempty"`
	Kind       string `json:"kind"`                 // "journal" | "actor"
	ExternalID string `json:"external_id"`          // VTT document ID (e.g. Foundry _id)
	Name       string `json:"name"`                 // Display name
	NodeType   string `json:"node_type,omitempty"`  // Optional explicit KG node type
	ActorType  string `json:"actor_type,omitempty"` // Optional Foundry actor type ("npc", "character", ...)
	Body       string `json:"body,omitempty"`       // Optional plain/markdown text
	BodyHTML   string `json:"body_html,omitempty"`  // Optional Foundry HTML (secret blocks extracted)
	GMPrivate  bool   `json:"gm_private,omitempty"`
	Mode       string `json:"mode,omitempty"` // "proposal" (default, ADR-0052) | "node" (GM visibility only)
}

type pushDocumentResponse struct {
	Status       string `json:"status"` // "proposed" | "created" | "updated"
	NodeID       string `json:"node_id,omitempty"`
	ProposalKind string `json:"proposal_kind,omitempty"`
	ExternalID   string `json:"external_id,omitempty"`
}

func resolveDocumentNodeType(kind, explicitNodeType, actorType string) (storage.KGNodeType, bool) {
	if t := strings.TrimSpace(explicitNodeType); t != "" {
		if !kgvocab.ValidNodeType(t) {
			return "", false
		}
		return storage.KGNodeType(t), true
	}
	if kind == "actor" {
		switch strings.ToLower(strings.TrimSpace(actorType)) {
		case "character", "pc", "hero", "player", "investigator":
			return storage.KGNodeCharacter, true
		default:
			return storage.KGNodeNPC, true
		}
	}
	return storage.KGNodeNote, true
}

// handlePushDocument handles POST /api/bridge/v1/documents (gated by kg:write).
//
// Two modes:
//   - "proposal" (default, and mandatory for player-visibility tokens): files a
//     pending Knowledge Proposal under the Campaign's Butler (ADR-0052), never
//     writing canon directly.
//   - "node" (requires gm visibility): upserts a KG Node keyed by
//     (external_source, external_id), converting Foundry HTML via
//     internal/foundry/htmlmd and extracting <section class="secret"> blocks as
//     gm_private Aspects.
func (h *Handler) handlePushDocument(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	const action = "POST /api/bridge/v1/documents"

	tok, ok := h.authenticate(w, r, action, storage.TokenScopeKGWrite, true)
	if !ok {
		return
	}

	var req pushDocumentRequest
	if err := decodeJSONBody(w, r, maxDocumentBodyBytes, &req); err != nil {
		h.recordAudit(r.Context(), r, action, "400", &tok, nil, time.Since(start))
		writeErr(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}

	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind != "journal" && kind != "actor" {
		h.recordAudit(r.Context(), r, action, "400", &tok, nil, time.Since(start))
		writeErr(w, http.StatusBadRequest, "invalid_kind", "kind must be 'journal' or 'actor'")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || utf8.RuneCountInString(name) > maxDocNameRunes {
		h.recordAudit(r.Context(), r, action, "400", &tok, nil, time.Since(start))
		writeErr(w, http.StatusBadRequest, "invalid_name", "name is required and must be at most 200 characters")
		return
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = DefaultExternalSource
	}
	if utf8.RuneCountInString(source) > maxDocSourceRunes {
		h.recordAudit(r.Context(), r, action, "400", &tok, nil, time.Since(start))
		writeErr(w, http.StatusBadRequest, "invalid_source", "source is too long")
		return
	}
	extID := strings.TrimSpace(req.ExternalID)
	if utf8.RuneCountInString(extID) > maxDocExternalIDRunes {
		h.recordAudit(r.Context(), r, action, "400", &tok, nil, time.Since(start))
		writeErr(w, http.StatusBadRequest, "invalid_external_id", "external_id is too long")
		return
	}
	nodeType, validType := resolveDocumentNodeType(kind, req.NodeType, req.ActorType)
	if !validType {
		h.recordAudit(r.Context(), r, action, "400", &tok, nil, time.Since(start))
		writeErr(w, http.StatusBadRequest, "invalid_node_type", "unsupported node_type")
		return
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "proposal"
	}
	if mode != "proposal" && mode != "node" {
		h.recordAudit(r.Context(), r, action, "400", &tok, nil, time.Since(start))
		writeErr(w, http.StatusBadRequest, "invalid_mode", "mode must be 'proposal' or 'node'")
		return
	}
	if mode == "node" && tok.Visibility != storage.TokenVisibilityGM {
		h.recordAudit(r.Context(), r, action, "permission_denied", &tok, map[string]string{"external_id": extID}, time.Since(start))
		writeErr(w, http.StatusForbidden, "gm_visibility_required", "direct node writes require a gm-visibility token; use mode='proposal'")
		return
	}

	// Convert Foundry HTML (if provided) using the shared htmlmd converter so
	// <section class="secret"> blocks stay separated as GM-private aspects.
	body := strings.TrimSpace(req.Body)
	var secrets []string
	if strings.TrimSpace(req.BodyHTML) != "" {
		res := htmlmd.FromHTML(req.BodyHTML, htmlmd.Options{MaxOutput: maxDocHTMLOutputBytes})
		if md := strings.TrimSpace(res.Markdown); md != "" {
			if body != "" {
				body = body + "\n\n" + md
			} else {
				body = md
			}
		}
		for _, s := range res.Secrets {
			if s = strings.TrimSpace(s); s != "" {
				secrets = append(secrets, s)
			}
		}
	}
	if utf8.RuneCountInString(body) > maxDocBodyRunes {
		h.recordAudit(r.Context(), r, action, "400", &tok, nil, time.Since(start))
		writeErr(w, http.StatusBadRequest, "body_too_long", "body exceeds maximum length")
		return
	}

	targets := map[string]string{}
	if extID != "" {
		targets["external_id"] = extID
	}

	if mode == "proposal" {
		h.handlePushProposal(w, r, start, action, tok, source, extID, name, nodeType, body, targets)
		return
	}

	h.handlePushNode(w, r, start, action, tok, source, extID, name, nodeType, body, secrets, req.GMPrivate, targets)
}

func (h *Handler) handlePushProposal(
	w http.ResponseWriter, r *http.Request, start time.Time, action string,
	tok storage.MachineToken, source, extID, name string, nodeType storage.KGNodeType,
	body string, targets map[string]string,
) {
	butler, err := h.Store.GetButler(r.Context(), tok.CampaignID)
	if err != nil {
		h.logger().Error("bridge: push proposal load butler failed", "campaign_id", tok.CampaignID, "err", err)
		h.recordAudit(r.Context(), r, action, "500", &tok, targets, time.Since(start))
		writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	// Bound proposal prose to tool.MaxProposalTextRunes.
	proposalText := truncateRunes(body, tool.MaxProposalTextRunes)
	var pw tool.ProposedWrite
	var targetNodeID string

	if extID != "" {
		existing, err := h.Store.ResolveNodeByExternalID(r.Context(), tok.CampaignID, source, extID)
		if err == nil {
			// A player-visibility token must never learn whether a gm_private
			// node exists or harvest its UUID (ADR-0016 amendment, #729).
			if tok.Visibility == storage.TokenVisibilityGM || !existing.GMPrivate {
				targetNodeID = existing.ID.String()
				targets["node_id"] = targetNodeID
				fact := proposalText
				if fact == "" {
					fact = name
				}
				pw = tool.ProposedWrite{
					V:         kgvocab.ProposalWriteVersion,
					Kind:      kgvocab.KindFact,
					NodeID:    existing.ID.String(),
					Subject:   existing.Name,
					AspectKey: kgvocab.DefaultAspectKey,
					Fact:      fact,
				}
			}
		} else if !errors.Is(err, storage.ErrNotFound) && !errors.Is(err, storage.ErrConflict) {
			h.logger().Error("bridge: resolve external node failed", "campaign_id", tok.CampaignID, "err", err)
			h.recordAudit(r.Context(), r, action, "500", &tok, targets, time.Since(start))
			writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	}
	if pw.Kind == "" {
		pw = tool.ProposedWrite{
			V:        kgvocab.ProposalWriteVersion,
			Kind:     kgvocab.KindNode,
			NodeType: string(nodeType),
			Name:     name,
			Body:     proposalText,
		}
	}

	raw, err := json.Marshal(pw)
	if err != nil {
		h.logger().Error("bridge: marshal proposal failed", "err", err)
		h.recordAudit(r.Context(), r, action, "500", &tok, targets, time.Since(start))
		writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	// Fail-closed 'chat' surface so bridged proposals are never echoed into
	// player-audible voice surfaces (#646).
	if err := h.Store.CreateKnowledgeProposal(r.Context(), tok.CampaignID, butler.ID, raw, storage.ProposalSurfaceChat); err != nil {
		h.logger().Error("bridge: create proposal failed", "campaign_id", tok.CampaignID, "err", err)
		h.recordAudit(r.Context(), r, action, "500", &tok, targets, time.Since(start))
		writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	h.recordAudit(r.Context(), r, action, storage.AuditOutcomeOK, &tok, targets, time.Since(start))
	writeJSON(w, http.StatusAccepted, pushDocumentResponse{
		Status:       "proposed",
		NodeID:       targetNodeID,
		ProposalKind: pw.Kind,
		ExternalID:   extID,
	})
}

func (h *Handler) handlePushNode(
	w http.ResponseWriter, r *http.Request, start time.Time, action string,
	tok storage.MachineToken, source, extID, name string, nodeType storage.KGNodeType,
	body string, secrets []string, gmPrivate bool, targets map[string]string,
) {
	var existing *storage.KGNode
	if extID != "" {
		found, err := h.Store.ResolveNodeByExternalID(r.Context(), tok.CampaignID, source, extID)
		switch {
		case err == nil:
			existing = &found
		case errors.Is(err, storage.ErrNotFound):
		case errors.Is(err, storage.ErrConflict):
			h.recordAudit(r.Context(), r, action, "409", &tok, targets, time.Since(start))
			writeErr(w, http.StatusConflict, "ambiguous_external_id", "multiple wiki entries match external_id in this campaign")
			return
		default:
			h.logger().Error("bridge: resolve external node failed", "campaign_id", tok.CampaignID, "err", err)
			h.recordAudit(r.Context(), r, action, "500", &tok, targets, time.Since(start))
			writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	}

	secretBytes := secretTextBytes(secrets)

	if existing != nil {
		targets["node_id"] = existing.ID.String()
		// Preserve Player Profile protection (ADR-0066): a Character-linked
		// node's body is owned by the player and not overwritten by wiki saves.
		updatedBody := body
		if existing.CharacterID.Valid {
			updatedBody = existing.Body
		}
		err := h.Quota.Guard(r.Context(), tok.TenantID, limits.Usage{
			TextBytes: int64(len(name)+len(updatedBody)) + secretBytes,
		}, func() error {
			_, uerr := h.Store.UpdateNode(r.Context(), storage.KGNodeUpdate{
				ID:         existing.ID,
				CampaignID: tok.CampaignID,
				Name:       name,
				Body:       updatedBody,
				GMPrivate:  gmPrivate,
			})
			return uerr
		})
		if errors.Is(err, limits.ErrLimitReached) {
			h.recordAudit(r.Context(), r, action, "429", &tok, targets, time.Since(start))
			writeErr(w, http.StatusTooManyRequests, "plan_limit_reached", "campaign plan limit reached")
			return
		}
		if err != nil {
			h.logger().Error("bridge: update node failed", "node_id", existing.ID, "err", err)
			h.recordAudit(r.Context(), r, action, "500", &tok, targets, time.Since(start))
			writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		if len(secrets) > 0 {
			if err := h.writeSecretAspects(r, tok, existing.ID, existing.Aspects, secrets); err != nil {
				h.logger().Error("bridge: update secret aspects failed", "node_id", existing.ID, "err", err)
				h.recordAudit(r.Context(), r, action, "500", &tok, targets, time.Since(start))
				writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
				return
			}
		}
		h.recordAudit(r.Context(), r, action, storage.AuditOutcomeOK, &tok, targets, time.Since(start))
		writeJSON(w, http.StatusOK, pushDocumentResponse{
			Status:     "updated",
			NodeID:     existing.ID.String(),
			ExternalID: extID,
		})
		return
	}

	var extSource string
	if extID != "" {
		extSource = source
	}
	createFn := func() (storage.KGNode, error) {
		return h.Store.CreateNode(r.Context(), storage.NewKGNode{
			CampaignID:     tok.CampaignID,
			Type:           nodeType,
			Name:           name,
			Body:           body,
			GMPrivate:      gmPrivate,
			ExternalSource: extSource,
			ExternalID:     extID,
		})
	}

	var created storage.KGNode
	err := h.Quota.Guard(r.Context(), tok.TenantID, limits.Usage{
		Nodes:     1,
		TextBytes: int64(len(name)+len(body)) + secretBytes,
	}, func() error {
		var cerr error
		created, cerr = createFn()
		return cerr
	})
	if errors.Is(err, limits.ErrLimitReached) {
		h.recordAudit(r.Context(), r, action, "429", &tok, targets, time.Since(start))
		writeErr(w, http.StatusTooManyRequests, "plan_limit_reached", "campaign plan limit reached")
		return
	}
	if err != nil {
		h.logger().Error("bridge: create node failed", "campaign_id", tok.CampaignID, "err", err)
		h.recordAudit(r.Context(), r, action, "500", &tok, targets, time.Since(start))
		writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	targets["node_id"] = created.ID.String()
	if len(secrets) > 0 {
		if err := h.writeSecretAspects(r, tok, created.ID, nil, secrets); err != nil {
			h.logger().Error("bridge: write secret aspects failed", "node_id", created.ID, "err", err)
			h.recordAudit(r.Context(), r, action, "500", &tok, targets, time.Since(start))
			writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	}

	h.recordAudit(r.Context(), r, action, storage.AuditOutcomeOK, &tok, targets, time.Since(start))
	writeJSON(w, http.StatusCreated, pushDocumentResponse{
		Status:     "created",
		NodeID:     created.ID.String(),
		ExternalID: extID,
	})
}

func (h *Handler) writeSecretAspects(r *http.Request, tok storage.MachineToken, nodeID uuid.UUID, existing []storage.KGNodeAspect, secrets []string) error {
	rows := make([]storage.NewKGNodeAspect, 0, len(existing)+len(secrets))
	for _, a := range existing {
		if a.GMPrivate && a.Key == "GM note" {
			continue // replace prior bridged GM notes cleanly on re-push
		}
		rows = append(rows, storage.NewKGNodeAspect{
			Key:       a.Key,
			Value:     a.Value,
			GMPrivate: a.GMPrivate,
		})
	}
	for _, s := range secrets {
		if len(rows) >= kgvocab.MaxAspectsPerNode {
			break
		}
		rows = append(rows, storage.NewKGNodeAspect{
			Key:       "GM note",
			Value:     truncateRunes(s, kgvocab.MaxAspectValueRunes),
			GMPrivate: true,
		})
	}
	return h.Store.ReplaceNodeAspects(r.Context(), tok.CampaignID, nodeID, storage.KGNodeAspectWrite{Rows: rows})
}

func secretTextBytes(secrets []string) int64 {
	var total int64
	for i, s := range secrets {
		if i >= kgvocab.MaxAspectsPerNode {
			break
		}
		total += int64(len(truncateRunes(s, kgvocab.MaxAspectValueRunes)))
	}
	return total
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes])
}

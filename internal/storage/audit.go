package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Audit Trail sources (ADR-0068): which entry point recorded an [AuditEvent].
const (
	AuditSourceWeb     = "web"     // a Connect procedure
	AuditSourceHTTP    = "http"    // a guarded plain mount
	AuditSourceAuth    = "auth"    // a Discord OAuth sign-in outcome
	AuditSourceDiscord = "discord" // a Discord slash command
	AuditSourceBridge  = "bridge"  // a machine-token VTT bridge endpoint (#729)
	AuditSourceMCP     = "mcp"     // a machine-token MCP tool call (#731)
)

// AuditOutcomeOK is the outcome of an event that succeeded.
const AuditOutcomeOK = "ok"

// AuditOutcomePanic and AuditOutcomeAborted are recorded when a handler panics
// or aborts with http.ErrAbortHandler before returning normally (ADR-0068, #750).
const (
	AuditOutcomePanic   = "panic"
	AuditOutcomeAborted = "aborted"
)

// AuditOutcomeCategory values bucket the raw outcome strings recorded across
// Connect RPCs, plain mounts, OAuth callbacks, and Discord slash commands into
// the three filterable UI categories (ADR-0068 amendment).
const (
	AuditOutcomeCategoryOK     = "ok"
	AuditOutcomeCategoryDenied = "denied"
	AuditOutcomeCategoryError  = "error"
)

// ClassifyAuditOutcome maps a raw audit_event.outcome string into one of
// AuditOutcomeCategoryOK, AuditOutcomeCategoryDenied, or
// AuditOutcomeCategoryError. Keep in sync with the SQL filter in
// [Store.ListAuditEvents].
func ClassifyAuditOutcome(outcome string) string {
	if outcome == AuditOutcomeOK {
		return AuditOutcomeCategoryOK
	}
	if outcome == "denied" ||
		(strings.HasPrefix(outcome, "denied_") && outcome != "denied_unavailable") ||
		outcome == "permission_denied" ||
		outcome == "unauthenticated" ||
		outcome == "401" ||
		outcome == "403" {
		return AuditOutcomeCategoryDenied
	}
	return AuditOutcomeCategoryError
}

// AuditEvent is one row of the Audit Trail (ADR-0068): who did what, when,
// from where, and how it ended. Every id is a copy, not a reference — the
// table has no foreign keys so an event outlives what it names.
type AuditEvent struct {
	ID     int64
	At     time.Time // zero = the database's now()
	Source string
	Action string
	// Outcome is [AuditOutcomeOK] or why it did not succeed.
	Outcome string

	ActorUserID    *uuid.UUID
	ActorDiscordID string
	ActorName      string
	TenantID       *uuid.UUID
	// TenantName is resolved on read via LEFT JOIN tenant; empty when deleted or unscoped.
	TenantName string
	// CampaignID is the guest Campaign for a Campaign Guest, else the Campaign
	// the handler resolved (the request's Campaign Scope or the ambient Active
	// Campaign walk, #692). Left nil, the insert fills in the actor's Active
	// Campaign at the time unless NoCampaignFallback is set.
	CampaignID *uuid.UUID
	// CampaignName is resolved on read via LEFT JOIN campaign; empty when deleted or unscoped.
	CampaignName string
	// NoCampaignFallback: CampaignID is final as given (nil stays NULL); the
	// insert must not fill in the actor's Active Campaign. Set for a request
	// that named its Campaign Scope (#692): it acted on that Campaign or on
	// none, never on the actor's durable selection.
	NoCampaignFallback bool
	Guest              bool
	// Targets are the identifier fields of the request ("id", "node.id", …);
	// never payload values.
	Targets  map[string]string
	IP       string
	UA       string
	Duration time.Duration
}

// AppendAuditEvent writes one Audit Trail row. What the caller left unset is
// resolved in the same statement when the actor is known: the users row from
// the Discord id, the display name, and — when e.CampaignID is nil — the
// actor's Active Campaign, since most mutations act on it without naming it
// (unless e.NoCampaignFallback says the request named its own, #692).
func (s *Store) AppendAuditEvent(ctx context.Context, e AuditEvent) error {
	var targets []byte
	if len(e.Targets) > 0 {
		b, err := json.Marshal(e.Targets)
		if err != nil {
			return fmt.Errorf("storage: append audit event: encode targets: %w", err)
		}
		targets = b
	}
	var at *time.Time
	if !e.At.IsZero() {
		at = &e.At
	}
	var duration *int64
	if e.Duration > 0 {
		ms := e.Duration.Milliseconds()
		duration = &ms
	}
	// The actor CTE fills in what a caller only knows by Discord id (a slash
	// command): the users row, its display name, and its Active Campaign.
	_, err := s.db.Exec(ctx,
		`WITH actor AS (
		     SELECT u.id, u.name, u.active_campaign_id
		       FROM (SELECT COALESCE($5::uuid,
		                    (SELECT id FROM users WHERE discord_user_id = NULLIF($6, ''))) AS uid) a
		       LEFT JOIN users u ON u.id = a.uid
		 )
		 INSERT INTO audit_event
		     (at, source, action, outcome, actor_user_id, actor_discord_id, actor_name,
		      tenant_id, campaign_id, guest, targets, ip, ua, duration_ms)
		 SELECT COALESCE($1, now()), $2, $3, $4, COALESCE($5::uuid, actor.id), NULLIF($6, ''),
		        COALESCE(NULLIF($7, ''), actor.name),
		        $8, CASE WHEN $15 THEN $9::uuid ELSE COALESCE($9::uuid, actor.active_campaign_id) END,
		        $10, $11, NULLIF($12, ''), NULLIF($13, ''), $14
		   FROM actor`,
		at, e.Source, e.Action, e.Outcome, e.ActorUserID, e.ActorDiscordID, e.ActorName,
		e.TenantID, e.CampaignID, e.Guest, targets, e.IP, e.UA, duration, e.NoCampaignFallback)
	if err != nil {
		return fmt.Errorf("storage: append audit event: %w", err)
	}
	return nil
}

// MaxAuditListLimit is the defensive upper bound enforced by
// [Store.ListAuditEvents]. UI RPCs enforce a stricter page-size cap on top.
const MaxAuditListLimit = 500

// AuditFilter narrows [Store.ListAuditEvents]. Zero fields do not filter.
type AuditFilter struct {
	Since time.Time
	Until time.Time
	// ActorDiscordID matches actor_discord_id exactly.
	ActorDiscordID string
	// ActorQuery matches actor_name or actor_discord_id case-insensitively.
	ActorQuery string
	TenantID   *uuid.UUID
	CampaignID *uuid.UUID
	// ActionQuery matches action case-insensitively as a substring.
	ActionQuery string
	// OutcomeCategory narrows to "ok", "denied", or "error" when non-empty.
	OutcomeCategory string
	// BeforeAt / BeforeID form a keyset cursor strictly older than the last
	// seen row in (at DESC, id DESC) order. Ignored when BeforeAt is zero.
	BeforeAt time.Time
	BeforeID int64
	// Limit caps the rows returned (newest first); <= 0 means 100, capped at MaxAuditListLimit.
	Limit int
}

func escapeAuditLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(s) + "%"
}

// ListAuditEvents returns Audit Trail rows matching f, newest first.
func (s *Store) ListAuditEvents(ctx context.Context, f AuditFilter) ([]AuditEvent, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > MaxAuditListLimit {
		limit = MaxAuditListLimit
	}
	var since, until, beforeAt *time.Time
	if !f.Since.IsZero() {
		t := f.Since.UTC()
		since = &t
	}
	if !f.Until.IsZero() {
		t := f.Until.UTC()
		until = &t
	}
	if !f.BeforeAt.IsZero() {
		t := f.BeforeAt.UTC()
		beforeAt = &t
	}
	var actorLike, actionLike string
	if q := strings.TrimSpace(f.ActorQuery); q != "" {
		actorLike = escapeAuditLike(q)
	}
	if q := strings.TrimSpace(f.ActionQuery); q != "" {
		actionLike = escapeAuditLike(q)
	}
	rows, err := s.db.Query(ctx,
		`SELECT ae.id, ae.at, ae.source, ae.action, ae.outcome, ae.actor_user_id,
		        COALESCE(ae.actor_discord_id, ''), COALESCE(ae.actor_name, ''),
		        ae.tenant_id, COALESCE(t.name, ''),
		        ae.campaign_id, COALESCE(c.name, ''),
		        ae.guest, ae.targets,
		        COALESCE(ae.ip, ''), COALESCE(ae.ua, ''), COALESCE(ae.duration_ms, 0)
		   FROM audit_event ae
		   LEFT JOIN tenant t ON t.id = ae.tenant_id
		   LEFT JOIN campaign c ON c.id = ae.campaign_id
		  WHERE ($1::timestamptz IS NULL OR ae.at >= $1)
		    AND ($2::timestamptz IS NULL OR ae.at <= $2)
		    AND ($3 = '' OR ae.actor_discord_id = $3)
		    AND ($4 = '' OR COALESCE(ae.actor_name, '') ILIKE $4 ESCAPE '\' OR COALESCE(ae.actor_discord_id, '') ILIKE $4 ESCAPE '\')
		    AND ($5::uuid IS NULL OR ae.tenant_id = $5)
		    AND ($6::uuid IS NULL OR ae.campaign_id = $6)
		    AND ($7 = '' OR ae.action ILIKE $7 ESCAPE '\')
		    AND (
		          $8 = ''
		       OR ($8 = 'ok' AND ae.outcome = 'ok')
		       OR ($8 = 'denied' AND (
		              ae.outcome = 'denied'
		           OR (ae.outcome LIKE 'denied\_%' ESCAPE '\' AND ae.outcome <> 'denied_unavailable')
		           OR ae.outcome IN ('permission_denied', 'unauthenticated', '401', '403')
		          ))
		       OR ($8 = 'error' AND ae.outcome <> 'ok' AND NOT (
		              ae.outcome = 'denied'
		           OR (ae.outcome LIKE 'denied\_%' ESCAPE '\' AND ae.outcome <> 'denied_unavailable')
		           OR ae.outcome IN ('permission_denied', 'unauthenticated', '401', '403')
		          ))
		    )
		    AND ($9::timestamptz IS NULL OR (ae.at, ae.id) < ($9::timestamptz, $10::bigint))
		  ORDER BY ae.at DESC, ae.id DESC
		  LIMIT $11`,
		since, until, f.ActorDiscordID, actorLike, f.TenantID, f.CampaignID, actionLike,
		f.OutcomeCategory, beforeAt, f.BeforeID, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list audit events: %w", err)
	}
	defer rows.Close()
	var out []AuditEvent
	for rows.Next() {
		var (
			e       AuditEvent
			targets []byte
			ms      int64
		)
		if err := rows.Scan(&e.ID, &e.At, &e.Source, &e.Action, &e.Outcome, &e.ActorUserID,
			&e.ActorDiscordID, &e.ActorName, &e.TenantID, &e.TenantName,
			&e.CampaignID, &e.CampaignName, &e.Guest, &targets,
			&e.IP, &e.UA, &ms); err != nil {
			return nil, fmt.Errorf("storage: list audit events: scan: %w", err)
		}
		if len(targets) > 0 {
			if err := json.Unmarshal(targets, &e.Targets); err != nil {
				return nil, fmt.Errorf("storage: list audit events: decode targets: %w", err)
			}
		}
		e.Duration = time.Duration(ms) * time.Millisecond
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list audit events: %w", err)
	}
	return out, nil
}

// PurgeAuditEventsBefore deletes every Audit Trail row older than cutoff and
// returns how many went. The trail carries IP addresses and user agents, so
// it is kept for a bounded retention, not forever (ADR-0068).
func (s *Store) PurgeAuditEventsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := s.db.Exec(ctx, `DELETE FROM audit_event WHERE at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("storage: purge audit events: %w", err)
	}
	return tag.RowsAffected(), nil
}

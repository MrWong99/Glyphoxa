package auth

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/audit"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// This file is the policy's Audit Trail half (ADR-0068). Both adapters — the
// Connect interceptor and the plain-mount guard — already hold the verdict
// that says who the caller is, so they are where "who did what" is known for
// every request without each handler having to say so. Reads are not
// recorded: the trail answers "who changed this", and recording every read
// RPC, SSE reconnect and image fetch would make it a traffic log.

// unmarkedReads are reads whose proto lacks the NO_SIDE_EFFECTS marker, so
// the idempotency level alone would audit them as mutations. GetActiveCampaign
// is fetched on nearly every screen; recording it would bury the trail.
// SuggestMapPins and PreviewVoice are unmarked on purpose (they spend provider
// money) and stay audited.
var unmarkedReads = map[string]struct{}{
	managementv1connect.CampaignServiceGetActiveCampaignProcedure: {},
}

// auditedProcedure reports whether a Connect call belongs in the trail.
func auditedProcedure(procedure string, idem connect.IdempotencyLevel) bool {
	if idem == connect.IdempotencyNoSideEffects {
		return false
	}
	_, read := unmarkedReads[procedure]
	return !read
}

// auditor is the policy's wired audit sink plus the edge configuration that
// decides which client address is recorded.
type auditor struct {
	sink audit.Sink
	edge EdgeConfig
	// budget spends one of the actor's audited denials (ADR-0069, #737
	// item 1); false skips the row. Nil records every denial.
	budget func(Verdict) bool
}

// denialOutcome is how a refused request reads in the trail.
func denialOutcome(d Denial) string {
	switch d {
	case DenyCSRF:
		return "denied_csrf"
	case DenyGuest:
		return "denied_guest"
	case DenyUnavailable:
		return "denied_unavailable"
	}
	return "denied_unauthenticated"
}

// connectOutcome is how a finished Connect call reads in the trail.
func connectOutcome(err error) string {
	if err == nil {
		return storage.AuditOutcomeOK
	}
	return connect.CodeOf(err).String()
}

// event builds the common part of an audit row from a verdict, the request's
// Campaign Scope and its transport evidence. The row's Campaign is the guest
// Campaign for a Campaign Guest, else the Campaign the handler resolved
// (#692), else none. A request that named its scope never falls back to the
// actor's Active Campaign: it acted on the Campaign it named or on none. A nil
// scope (a refusal, a stream, a mount without one) keeps the fallback.
func (a *auditor) event(source, action string, v Verdict, scope *CampaignScope, header http.Header, remoteAddr string) storage.AuditEvent {
	e := storage.AuditEvent{
		Source: source,
		Action: action,
		IP:     a.edge.clientIPFrom(header, remoteAddr),
		UA:     clampAudit(header.Get("User-Agent"), maxSessionUALen),
	}
	if v.HasUser {
		id := v.User.ID
		e.ActorUserID = &id
		e.ActorDiscordID = v.User.DiscordUserID
		e.ActorName = v.User.Name
	}
	if v.HasTenant {
		t := v.Tenant
		e.TenantID = &t
	}
	if scope != nil {
		if c, ok := scope.Resolved(); ok {
			e.CampaignID = &c
		}
		e.NoCampaignFallback = scope.Explicit()
	}
	if v.IsGuest {
		c := v.Guest.CampaignID
		e.CampaignID = &c
		e.Guest = true
	}
	return e
}

// recordDenial records a refused state-changing request — only when the
// caller is known. An anonymous refusal is noise any scanner can produce at
// will; an authenticated one (a guest probing a GM-only call, a forged
// cross-site POST riding a real session) is exactly what an audit is for.
// A rate-limit refusal is never recorded, and other denials only up to the
// actor's deny budget (ADR-0069): a flood of refusals must not become a flood
// of rows kept 180 days.
func (a *auditor) recordDenial(ctx context.Context, source, action string, v Verdict, header http.Header, remoteAddr string, targets map[string]string) {
	if a == nil || !v.HasUser || v.Deny == DenyRateLimited {
		return
	}
	if a.budget != nil && !a.budget(v) {
		return
	}
	// Denied before the Campaign Scope exists: no scope (#737 owns these rows).
	e := a.event(source, action, v, nil, header, remoteAddr)
	e.Outcome = denialOutcome(v.Deny)
	e.Targets = targets
	a.sink.Record(ctx, e)
}

// recordDone records a state-changing request that reached its handler (or
// was refused for a malformed Campaign Scope). scope is the request's Campaign
// Scope holder, nil when it has none.
func (a *auditor) recordDone(ctx context.Context, source, action, outcome string, v Verdict, scope *CampaignScope, header http.Header, remoteAddr string, targets map[string]string, took time.Duration) {
	if a == nil {
		return
	}
	e := a.event(source, action, v, scope, header, remoteAddr)
	e.Outcome = outcome
	e.Targets = targets
	e.Duration = took
	a.sink.Record(ctx, e)
}

// patternWildcard finds the {name} / {name...} wildcards of a ServeMux pattern.
var patternWildcard = regexp.MustCompile(`\{([A-Za-z_][A-Za-z0-9_]*)(?:\.\.\.)?\}`)

// mountTargets returns the request's path wildcards as audit targets, e.g.
// {"id": "…"} for "DELETE /api/blob/{id}". Path values are identifiers by
// construction of the mount table.
func mountTargets(pattern string, r *http.Request) map[string]string {
	var out map[string]string
	for _, m := range patternWildcard.FindAllStringSubmatch(pattern, -1) {
		if v := r.PathValue(m[1]); v != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[m[1]] = clampAudit(v, 80)
		}
	}
	return out
}

// statusWriter remembers the status a plain-mount handler answered with.
// Unwrap keeps http.ResponseController (body deadlines, flushing) working
// through it.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// httpOutcome is how a finished plain-mount request reads in the trail.
func httpOutcome(status int) string {
	if status == 0 || status < 400 {
		return storage.AuditOutcomeOK
	}
	return strconv.Itoa(status)
}

// login records one sign-in outcome from the OAuth callback (ADR-0068).
// route is what admitted (or refused) them, e.g. "platform_admin",
// "campaign_join", "rejected"; userID is nil when no user row was written.
func (a *auditor) login(ctx context.Context, r *http.Request, route, outcome string, discordID, name string, userID, campaignID *uuid.UUID) {
	if a == nil {
		return
	}
	e := storage.AuditEvent{
		Source:         storage.AuditSourceAuth,
		Action:         "login." + route,
		Outcome:        outcome,
		ActorUserID:    userID,
		ActorDiscordID: discordID,
		ActorName:      name,
		CampaignID:     campaignID,
		Guest:          campaignID != nil,
		IP:             a.edge.clientIP(r),
		UA:             auditUA(r),
	}
	a.sink.Record(ctx, e)
}

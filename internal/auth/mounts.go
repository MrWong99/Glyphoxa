package auth

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// This file is the declarative policy table for the plain (non-Connect)
// net/http mounts (issue #446) — the SSE relay + snapshot, the highlight
// clip/image byte streams, and the campaign bundle export/import. Which
// checks each mount requires is declared as data in ONE place (the
// composition root's []GuardedMount) and enforced by [MustGuardMounts], so a
// mount cannot silently compose a wrapper subset that differs from the
// Connect gate — the drift that shipped #408.

// GuardedMount is one row of the plain-mount policy table: a Go 1.22
// method+path ServeMux pattern, the tenant posture the handler needs, and the
// handler itself. The session check is unconditional — every guarded mount is
// operator-only (ADR-0041) — and the CSRF check derives from the request
// method (see [MustGuardMounts]), so the tenant mode is the only per-mount
// decision left to declare. Its zero value is invalid on purpose: a row that
// forgets to declare it fails loudly at startup instead of shipping the #408
// subset.
type GuardedMount struct {
	Pattern string
	Tenant  TenantMode
	Handler http.Handler
	// Guest is what the mount requires of a Campaign Guest (ADR-0065). The
	// zero value is GM-only — unlike Tenant it needs no validation, because
	// forgetting it denies instead of exposing.
	Guest GuestPosture

	// BodyReadTimeout, when set, is the body read deadline the guard arms once
	// the request has PASSED the policy gate, replacing the listener's short
	// default — for the one mount that receives a large upload (the campaign
	// bundle import, [UploadBodyReadTimeout]). Armed after auth on purpose: an
	// unauthenticated caller never gets more than the default to hold a
	// connection open. Zero keeps the default.
	BodyReadTimeout time.Duration

	// Class is the mount's Rate Limit Class (ADR-0069). Zero derives it from
	// the method: write for a state-changing request, read otherwise.
	Class limits.Class

	// MaxStreamsPerActor, when set, bounds how many requests of one signed-in
	// user the mount serves at once (ADR-0069 S2b): for a long-lived stream
	// (the SSE relay), which a token bucket counts only when it opens. Over
	// the bound the request is 429 before the handler runs. Zero is no bound.
	MaxStreamsPerActor int
	// CampaignScope marks a mount whose handler resolves a Campaign (#692):
	// the guard reads ?campaign= into the request's Campaign Scope, so the
	// resolver serves the named Campaign instead of the ambient one. An
	// unparsable value is 400. Opt-in on purpose: a mount that resolves no
	// Campaign (an import, the SSE relay) must not fail on a stray parameter.
	CampaignScope bool
}

// guardedMethods are the method verbs a guarded pattern must lead with. The
// method requirement keeps the table honest: every row states what it serves,
// and the ServeMux registration then enforces it.
var guardedMethods = map[string]struct{}{
	http.MethodGet:    {},
	http.MethodHead:   {},
	http.MethodPost:   {},
	http.MethodPut:    {},
	http.MethodPatch:  {},
	http.MethodDelete: {},
}

// validate rejects a row that under-declares its policy. Returned errors are
// programmer errors — MustGuardMounts turns them into a boot panic.
func (g GuardedMount) validate() error {
	if g.Pattern == "" {
		return fmt.Errorf("auth: guarded mount with empty pattern")
	}
	method, _, ok := strings.Cut(g.Pattern, " ")
	if _, known := guardedMethods[method]; !ok || !known {
		return fmt.Errorf("auth: guarded mount %q must lead with an explicit method (e.g. %q)", g.Pattern, "GET "+g.Pattern)
	}
	if g.Handler == nil {
		return fmt.Errorf("auth: guarded mount %q has a nil handler", g.Pattern)
	}
	switch g.Tenant {
	case TenantNone, TenantOptional, TenantRequired:
		return nil
	case tenantUnspecified:
		return fmt.Errorf("auth: guarded mount %q does not declare a tenant mode — set Tenant to TenantNone, TenantOptional or TenantRequired (the undeclared-subset drift is what shipped #408)", g.Pattern)
	default:
		return fmt.Errorf("auth: guarded mount %q has an unknown tenant mode %d", g.Pattern, g.Tenant)
	}
}

// MustGuardMounts validates the plain-mount policy table and returns a copy
// with every handler wrapped in the shared policy gate ([Policy.Evaluate] —
// the same evaluation the Connect interceptor runs). It panics on an invalid
// table (undeclared tenant mode, missing method, nil handler, duplicate
// pattern): the table is static boot configuration, and a mount without a
// declared policy must fail the boot, not serve.
//
// Per request the guard requires a valid session, requires the CSRF
// double-submit pair for state-changing methods (everything but GET/HEAD/
// OPTIONS — the plain-HTTP spelling of the Connect NO_SIDE_EFFECTS
// exemption, ADR-0016), and applies the row's declared [TenantMode]. Denials
// map to 401/403 via [WriteDenial]; on success the resolved operator and
// tenant ride the request context ([CurrentUser] / [TenantID]).
func MustGuardMounts(p *Policy, rows []GuardedMount) []GuardedMount {
	if p == nil {
		panic("auth: MustGuardMounts requires a non-nil Policy")
	}
	seen := make(map[string]struct{}, len(rows))
	guarded := make([]GuardedMount, 0, len(rows))
	for _, row := range rows {
		if err := row.validate(); err != nil {
			panic(err.Error())
		}
		if _, dup := seen[row.Pattern]; dup {
			panic(fmt.Sprintf("auth: guarded mount %q declared twice", row.Pattern))
		}
		seen[row.Pattern] = struct{}{}
		guarded = append(guarded, GuardedMount{
			Pattern:            row.Pattern,
			Tenant:             row.Tenant,
			Guest:              row.Guest,
			Handler:            p.guard(row),
			BodyReadTimeout:    row.BodyReadTimeout,
			Class:              row.Class,
			MaxStreamsPerActor: row.MaxStreamsPerActor,
			CampaignScope:      row.CampaignScope,
		})
	}
	return guarded
}

// guard wraps one row's handler in the policy gate.
func (p *Policy) guard(row GuardedMount) http.Handler {
	var streams *limits.Gate // nil admits everything
	if row.MaxStreamsPerActor > 0 {
		streams = limits.NewGate(row.MaxStreamsPerActor, 0)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := p.Evaluate(r.Context(), InputFromHeader(r.Header), Check{
			CSRF:   !safeMethod(r.Method),
			Tenant: row.Tenant,
			Guest:  row.Guest,
			Class:  row.Class,
		})
		audited := p.audit != nil && !safeMethod(r.Method)
		if v.Deny != DenyNone {
			if audited {
				p.audit.recordDenial(r.Context(), storage.AuditSourceHTTP, row.Pattern, v, r.Header, r.RemoteAddr, mountTargets(row.Pattern, r))
			}
			// Refused before the handler read anything: do not sit draining a
			// body the caller may never send.
			abandonBody(w, r)
			WriteVerdictDenial(w, v)
			return
		}
		release, ok := streams.Acquire(gateKey(v))
		if !ok {
			p.gateRefused(gateKindSSE)
			refuseBusyStream(w, r)
			return
		}
		defer release()
		ctx := v.Context(r.Context())
		var scope *CampaignScope
		if row.CampaignScope {
			var ok bool
			if scope, ok = mountCampaignScope(r); !ok {
				if audited {
					p.audit.recordDone(r.Context(), storage.AuditSourceHTTP, row.Pattern, httpOutcome(http.StatusBadRequest), v, scope,
						r.Header, r.RemoteAddr, mountTargets(row.Pattern, r), 0)
				}
				abandonBody(w, r)
				http.Error(w, "invalid campaign", http.StatusBadRequest)
				return
			}
			ctx = WithCampaignScope(ctx, scope)
		}
		extendBodyDeadline(w, row.BodyReadTimeout)
		if !audited {
			row.Handler.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		sw := &statusWriter{ResponseWriter: w}
		start := time.Now()
		defer func() {
			outcome := httpOutcome(sw.status)
			rec := recover()
			if rec != nil {
				outcome = panicOutcome(rec)
			}
			p.audit.recordDone(r.Context(), storage.AuditSourceHTTP, row.Pattern, outcome, v, scope,
				r.Header, r.RemoteAddr, mountTargets(row.Pattern, r), time.Since(start))
			if rec != nil {
				panic(rec)
			}
		}()
		row.Handler.ServeHTTP(sw, r.WithContext(ctx))
	})
}

// mountCampaignScope reads a scoped mount's ?campaign= (#692): absent or empty
// is the ambient scope; anything but a non-nil UUID is refused (ok=false, with
// an explicit unresolved holder for the Audit Trail), exactly like an
// unparsable campaign_id on the Connect side.
func mountCampaignScope(r *http.Request) (*CampaignScope, bool) {
	raw := r.URL.Query().Get("campaign")
	if raw == "" {
		return NewCampaignScope(uuid.Nil), true
	}
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		// Named but unusable: an explicit holder that never resolves.
		return &CampaignScope{explicit: true}, false
	}
	return NewCampaignScope(id), true
}

// safeMethod reports whether the request method is read-only in the ADR-0016
// sense — exempt from the CSRF double-submit exactly like a NO_SIDE_EFFECTS
// Connect procedure. Derived at request time from the live method (not the
// pattern), so a future state-changing mount cannot forget its CSRF gate.
func safeMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

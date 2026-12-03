package auth

import (
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// This file is the policy's Rate Limit half (ADR-0069 S2). The buckets live
// in [limits.Limiter]; this file decides which of them a request draws from,
// inside [Policy.Evaluate] so both transports limit identically (the #446
// no-drift rule):
//
//	session → actor bucket "u:<user>/<class>" (+ actor-daily "u:<user>" on a
//	          mutation)
//	        → CSRF → workspace / guest gate
//	        → an ADMITTED guest also draws the host Tenant's guest bucket
//	          "g:<tenant>/<class>" (+ guests-daily "g:<tenant>" on a mutation).
//
// The class is part of the bucket key, so two classes configured at the same
// rate still keep separate buckets; the daily bucket is one per actor (or
// Tenant) across all classes.
//
// An operator draws only on their own actor buckets. An anonymous caller
// draws on nothing here: the per-address guard ([Policy.GuardIP]) in front of
// every mount is what bounds them.

// policyLimits is the wired limiter plus the rates it draws with.
type policyLimits struct {
	lim  *limits.Limiter
	cfg  limits.Config
	edge EdgeConfig
}

// WithLimits makes the policy enforce the Rate Limits of cfg with l, and
// budgets audited denials per actor (cfg.Denial). edge decides the client
// address of [Policy.GuardIP]. A nil l leaves the policy unlimited. Returns p
// for chaining.
func (p *Policy) WithLimits(l *limits.Limiter, cfg limits.Config, edge EdgeConfig) *Policy {
	if l == nil {
		p.limits = nil
		return p
	}
	p.limits = &policyLimits{lim: l, cfg: cfg, edge: edge}
	return p
}

// class resolves a check's Rate Limit Class.
func (c Check) class() limits.Class {
	switch {
	case c.Class != 0:
		return c.Class
	case c.CSRF:
		return limits.ClassWrite
	}
	return limits.ClassRead
}

// mutation reports whether the check draws on the daily buckets: a
// state-changing request that is not an unmarked read. The daily buckets bound
// the Audit Trail rows one actor can cause (ADR-0068 / ADR-0069).
func (c Check) mutation() bool {
	return c.CSRF && c.class() != limits.ClassRead
}

// limitActor draws the signed-in caller's actor buckets.
func (p *Policy) limitActor(u storage.User, hasUser bool, c Check) (Verdict, bool) {
	if p.limits == nil || !hasUser {
		return Verdict{}, false
	}
	key := "u:" + u.ID.String()
	class := c.class()
	if after, ok := p.limits.draw(limits.ScopeActor, key+"/"+class.String(), class, p.limits.cfg.Actor[class]); !ok {
		return Verdict{Deny: DenyRateLimited, User: u, HasUser: true, RetryAfter: after}, true
	}
	if c.mutation() {
		if after, ok := p.limits.draw(limits.ScopeActorDaily, key, class, p.limits.cfg.ActorDaily); !ok {
			return Verdict{Deny: DenyRateLimited, User: u, HasUser: true, RetryAfter: after}, true
		}
	}
	return Verdict{}, false
}

// limitGuests draws an ADMITTED guest's host-Tenant guest buckets: all the
// Campaign Guests of one Tenant share them, so inviting more guests does not
// multiply what a Tenant can make the deployment do.
func (p *Policy) limitGuests(v Verdict, c Check) Verdict {
	if p.limits == nil || v.Deny != DenyNone || !v.IsGuest {
		return v
	}
	key := "g:" + v.hostTenant.String()
	class := c.class()
	if after, ok := p.limits.draw(limits.ScopeGuests, key+"/"+class.String(), class, p.limits.cfg.Guests[class]); !ok {
		return Verdict{Deny: DenyRateLimited, User: v.User, HasUser: v.HasUser, RetryAfter: after}
	}
	if c.mutation() {
		if after, ok := p.limits.draw(limits.ScopeGuestsDaily, key, class, p.limits.cfg.GuestsDaily); !ok {
			return Verdict{Deny: DenyRateLimited, User: v.User, HasUser: v.HasUser, RetryAfter: after}
		}
	}
	return v
}

// draw takes one token and counts a refusal.
func (pl *policyLimits) draw(scope limits.Scope, key string, class limits.Class, r limits.Rate) (time.Duration, bool) {
	ok, after := pl.lim.Allow(scope, key, r)
	if !ok {
		pl.lim.Refused(class.String(), scope)
	}
	return after, ok
}

// allowDenialAudit spends one of the actor's audited-denial budget (#737
// item 1). Unlimited without a limiter.
func (p *Policy) allowDenialAudit(v Verdict) bool {
	if p.limits == nil || !v.HasUser {
		return true
	}
	ok, _ := p.limits.lim.Allow(limits.ScopeDenial, "u:"+v.User.ID.String(), p.limits.cfg.Denial)
	if !ok {
		p.limits.lim.DenialSuppressed()
	}
	return ok
}

// retryAfterSeconds is the Retry-After value for d: whole seconds, rounded up,
// at least 1.
func retryAfterSeconds(d time.Duration) string {
	s := int64(math.Ceil(d.Seconds()))
	if s < 1 {
		s = 1
	}
	return strconv.FormatInt(s, 10)
}

// WriteVerdictDenial writes a denied verdict on the HTTP transport:
// [WriteDenial], plus Retry-After on a rate-limit refusal.
func WriteVerdictDenial(w http.ResponseWriter, v Verdict) {
	if v.Deny == DenyRateLimited {
		w.Header().Set("Retry-After", retryAfterSeconds(v.RetryAfter))
	}
	WriteDenial(w, v.Deny)
}

// GuardIP bounds requests per client address BEFORE the body is read (and
// before any session lookup): r per address ([limits.ClientKey]), and, when
// global is set, global for the whole process across all addresses (the OAuth
// callback). A caller with no public address (in-cluster) skips the
// per-address bucket; the global one still applies. Over a limit: 429 plain
// text with Retry-After. Without a limiter it is next.
func (p *Policy) GuardIP(next http.Handler, r limits.Rate, global *limits.Rate) http.Handler {
	if p == nil || p.limits == nil {
		return next
	}
	pl := p.limits
	// The OAuth mounts (drawn at cfg.Auth) keep their own key map, so a scan
	// of the API cannot crowd the sign-in buckets and vice versa.
	scope := limits.ScopeIP
	if global != nil || r == pl.cfg.Auth {
		scope = limits.ScopeAuth
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if key, ok := pl.clientKey(req); ok {
			if allowed, after := pl.lim.Allow(scope, key, r); !allowed {
				pl.lim.Refused("none", scope)
				refuseIP(w, req, after)
				return
			}
		}
		if global != nil {
			if allowed, after := pl.lim.Allow(limits.ScopeAuth, "global", *global); !allowed {
				pl.lim.Refused("none", limits.ScopeAuth)
				refuseIP(w, req, after)
				return
			}
		}
		next.ServeHTTP(w, req)
	})
}

func refuseIP(w http.ResponseWriter, r *http.Request, after time.Duration) {
	abandonBody(w, r)
	WriteVerdictDenial(w, Verdict{Deny: DenyRateLimited, RetryAfter: after})
}

// clientKey is the per-address bucket key of r: the socket peer, and the
// forwarded address only when the peer is the deployment's own proxy. The
// forwarded address is the trusted client-IP header when configured, else the
// LAST X-Forwarded-For hop (the one the nearest proxy appended).
func (pl *policyLimits) clientKey(r *http.Request) (string, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return "", false
	}
	return limits.ClientKey(peer, forwardedFor(r.Header, pl.edge))
}

func forwardedFor(h http.Header, edge EdgeConfig) string {
	if edge.ClientIPHeader != "" {
		if v := strings.TrimSpace(h.Get(edge.ClientIPHeader)); v != "" {
			return v
		}
	}
	if xff := h.Values("X-Forwarded-For"); len(xff) > 0 {
		hops := strings.Split(xff[len(xff)-1], ",")
		return strings.TrimSpace(hops[len(hops)-1])
	}
	return ""
}

// Package limits holds the in-process request Rate Limits of ADR-0069 (S2):
// token buckets keyed per scope, and the default rates of every Rate Limit
// Class. It is a leaf package: the auth policy, the plain-mount guards and the
// slash-command registry decide WHICH bucket a request draws from; this
// package only keeps the buckets.
//
// Everything here lives in the web process and resets on every pod restart.
// It is exact only because the web tier is one pod (ADR-0039).
package limits

import (
	"context"
	"math"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Class is a procedure's Rate Limit Class (ADR-0069). The zero value is not a
// class: callers map it to a default before drawing.
type Class uint8

const (
	ClassRead Class = iota + 1
	ClassWrite
	ClassSearch
	ClassPaid
	ClassHeavy
	ClassImport
)

// String is the class's metric label.
func (c Class) String() string {
	switch c {
	case ClassRead:
		return "read"
	case ClassWrite:
		return "write"
	case ClassSearch:
		return "search"
	case ClassPaid:
		return "paid"
	case ClassHeavy:
		return "heavy"
	case ClassImport:
		return "import"
	}
	return "none"
}

// Classes lists every class, in declaration order.
func Classes() []Class {
	return []Class{ClassRead, ClassWrite, ClassSearch, ClassPaid, ClassHeavy, ClassImport}
}

// Rate is one bucket's refill rate and burst. Burst is also the bucket's
// size: a full bucket admits Burst calls at once.
type Rate struct {
	PerMinute float64
	Burst     int
}

// Scope is one independent key space of buckets. Each scope has its own map,
// so a flood in one (an IP scan) cannot touch the buckets of another.
type Scope string

const (
	ScopeActor        Scope = "actor"
	ScopeActorDaily   Scope = "actor_daily"
	ScopeGuests       Scope = "guests"
	ScopeGuestsDaily  Scope = "guests_daily"
	ScopeIP           Scope = "ip"
	ScopeAuth         Scope = "auth"
	ScopeDenial       Scope = "deny"
	ScopeSlash        Scope = "slash"
	ScopeBridgeToken  Scope = "bridge_token"
	ScopeBridgeTenant Scope = "bridge_tenant"
	ScopeBridgeDaily  Scope = "bridge_daily"
)

// dailyIdleTTL is how long an untouched daily bucket is kept.
const dailyIdleTTL = 26 * time.Hour

// Config is every Rate Limit of the deployment.
type Config struct {
	// Actor is per signed-in user, by class.
	Actor map[Class]Rate
	// Guests is per host Tenant, by class: ALL its Campaign Guests share it.
	Guests map[Class]Rate
	// ActorDaily and GuestsDaily bound mutations per day.
	ActorDaily, GuestsDaily Rate
	// IP is per client address on every mount, before the body is read.
	IP Rate
	// Auth is per client address on the OAuth mounts; AuthGlobal is the
	// process-wide bound on the callback.
	Auth, AuthGlobal Rate
	// Denial bounds audited denials per actor.
	Denial Rate
	// Slash bounds slash commands per Discord user.
	Slash Rate
	// BridgeToken and BridgeTenant bound VTT bridge API requests per token and
	// per tenant (ADR-0069, #729); BridgeDaily bounds bridge mutations per day.
	BridgeToken, BridgeTenant, BridgeDaily Rate
	// MaxKeysPerScope bounds each scope's key map. Past it, new keys share
	// one overflow bucket per rate.
	MaxKeysPerScope int
	// IdleTTL is how long an untouched, full bucket is kept (daily scopes
	// keep theirs 26 h).
	IdleTTL time.Duration
}

// DefaultConfig is the ADR-0069 table.
func DefaultConfig() Config {
	daily := Rate{PerMinute: 3.5, Burst: 5000}
	return Config{
		Actor: map[Class]Rate{
			ClassRead:   {PerMinute: 600, Burst: 300},
			ClassWrite:  {PerMinute: 60, Burst: 120},
			ClassSearch: {PerMinute: 60, Burst: 30},
			ClassPaid:   {PerMinute: 10, Burst: 5},
			ClassHeavy:  {PerMinute: 6, Burst: 6},
			ClassImport: {PerMinute: 0.1, Burst: 3},
		},
		Guests: map[Class]Rate{
			ClassRead:   {PerMinute: 1200, Burst: 400},
			ClassWrite:  {PerMinute: 60, Burst: 120},
			ClassSearch: {PerMinute: 60, Burst: 30},
			ClassPaid:   {PerMinute: 10, Burst: 5},
			ClassHeavy:  {PerMinute: 6, Burst: 6},
			ClassImport: {PerMinute: 0.1, Burst: 3},
		},
		ActorDaily:      daily,
		GuestsDaily:     daily,
		IP:              Rate{PerMinute: 1200, Burst: 600},
		Auth:            Rate{PerMinute: 20, Burst: 10},
		AuthGlobal:      Rate{PerMinute: 120, Burst: 60},
		Denial:          Rate{PerMinute: 1, Burst: 10},
		Slash:           Rate{PerMinute: 20, Burst: 10},
		BridgeToken:     Rate{PerMinute: 120, Burst: 60},
		BridgeTenant:    Rate{PerMinute: 300, Burst: 150},
		BridgeDaily:     daily,
		MaxKeysPerScope: 50000,
		IdleTTL:         10 * time.Minute,
	}
}

// Scaled multiplies every rate and burst by f (GLYPHOXA_RATE_LIMIT_SCALE). A
// scaled burst is never below 1. f <= 0 returns c unchanged.
func (c Config) Scaled(f float64) Config {
	if f <= 0 || f == 1 {
		return c
	}
	s := func(r Rate) Rate {
		b := int(math.Round(float64(r.Burst) * f))
		if b < 1 {
			b = 1
		}
		return Rate{PerMinute: r.PerMinute * f, Burst: b}
	}
	sm := func(m map[Class]Rate) map[Class]Rate {
		out := make(map[Class]Rate, len(m))
		for k, r := range m {
			out[k] = s(r)
		}
		return out
	}
	c.Actor, c.Guests = sm(c.Actor), sm(c.Guests)
	c.ActorDaily, c.GuestsDaily = s(c.ActorDaily), s(c.GuestsDaily)
	c.IP, c.Auth, c.AuthGlobal = s(c.IP), s(c.Auth), s(c.AuthGlobal)
	c.Denial, c.Slash = s(c.Denial), s(c.Slash)
	c.BridgeToken, c.BridgeTenant, c.BridgeDaily = s(c.BridgeToken), s(c.BridgeTenant), s(c.BridgeDaily)
	return c
}

// Metrics observes refusals. The Prometheus recorder satisfies it.
type Metrics interface {
	// RateLimited counts one rate-limit refusal.
	RateLimited(class, scope string)
	// AuditDenialSuppressed counts one denial not written to the Audit Trail
	// because the actor's deny budget was spent.
	AuditDenialSuppressed()
}

// Limiter keeps the buckets. A nil *Limiter allows everything (rate limiting
// off). Safe for concurrent use.
type Limiter struct {
	now     func() time.Time
	maxKeys int
	idleTTL time.Duration

	mu      sync.Mutex
	scopes  map[Scope]*scopeMap
	metrics Metrics
}

type bucketKey struct {
	key  string
	rate Rate
}

type entry struct {
	lim  *rate.Limiter
	last time.Time
}

type scopeMap struct {
	mu       sync.Mutex
	keys     map[bucketKey]*entry
	overflow map[Rate]*entry
}

// New builds a Limiter over cfg's key bounds. now is the clock (time.Now in
// production).
func New(cfg Config, now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	maxKeys := cfg.MaxKeysPerScope
	if maxKeys <= 0 {
		maxKeys = DefaultConfig().MaxKeysPerScope
	}
	ttl := cfg.IdleTTL
	if ttl <= 0 {
		ttl = DefaultConfig().IdleTTL
	}
	return &Limiter{now: now, maxKeys: maxKeys, idleTTL: ttl, scopes: map[Scope]*scopeMap{}}
}

// SetMetrics wires the refusal counters. Nil-safe.
func (l *Limiter) SetMetrics(m Metrics) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.metrics = m
	l.mu.Unlock()
}

// Refused counts one refusal in the metrics. Nil-safe.
func (l *Limiter) Refused(class string, scope Scope) {
	if m := l.getMetrics(); m != nil {
		m.RateLimited(class, string(scope))
	}
}

// DenialSuppressed counts one audit row not written. Nil-safe.
func (l *Limiter) DenialSuppressed() {
	if m := l.getMetrics(); m != nil {
		m.AuditDenialSuppressed()
	}
}

func (l *Limiter) getMetrics() Metrics {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.metrics
}

func (l *Limiter) scope(s Scope) *scopeMap {
	l.mu.Lock()
	defer l.mu.Unlock()
	m, ok := l.scopes[s]
	if !ok {
		m = &scopeMap{keys: map[bucketKey]*entry{}, overflow: map[Rate]*entry{}}
		l.scopes[s] = m
	}
	return m
}

// Allow draws one token from key's bucket in scope at rate r. When it is
// refused, retryAfter is how long until a token is available (zero for a
// bucket that never refills). A nil Limiter allows.
func (l *Limiter) Allow(scope Scope, key string, r Rate) (ok bool, retryAfter time.Duration) {
	if l == nil {
		return true, 0
	}
	now := l.now()
	m := l.scope(scope)
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.get(bucketKey{key: key, rate: r}, l.maxKeys, now)
	e.last = now
	if e.lim.AllowN(now, 1) {
		return true, 0
	}
	return false, wait(e.lim, now)
}

// get returns key's bucket, creating it while the scope is under its key
// bound. Past the bound a new key shares the scope's overflow bucket for its
// rate: no existing bucket is evicted, because eviction would reset another
// caller's bucket and is itself a lever.
func (m *scopeMap) get(k bucketKey, maxKeys int, now time.Time) *entry {
	if e, ok := m.keys[k]; ok {
		return e
	}
	if len(m.keys) < maxKeys {
		e := newEntry(k.rate, now)
		m.keys[k] = e
		return e
	}
	e, ok := m.overflow[k.rate]
	if !ok {
		e = newEntry(k.rate, now)
		m.overflow[k.rate] = e
	}
	return e
}

func newEntry(r Rate, now time.Time) *entry {
	lim := rate.NewLimiter(rate.Limit(r.PerMinute/60), r.Burst)
	lim.SetLimitAt(now, rate.Limit(r.PerMinute/60)) // anchor the bucket at the fake clock
	return &entry{lim: lim, last: now}
}

// wait is how long until lim holds one token.
func wait(lim *rate.Limiter, now time.Time) time.Duration {
	perSec := float64(lim.Limit())
	if perSec <= 0 {
		return 0
	}
	missing := 1 - lim.TokensAt(now)
	if missing <= 0 {
		return 0
	}
	return time.Duration(math.Ceil(missing / perSec * float64(time.Second)))
}

// Run sweeps idle buckets once a minute until ctx ends. Nil-safe.
func (l *Limiter) Run(ctx context.Context) {
	if l == nil {
		return
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.sweep()
		}
	}
}

// sweep drops every bucket untouched for longer than its scope's idle TTL
// AND full again, so dropping it changes nothing for its caller.
func (l *Limiter) sweep() {
	now := l.now()
	l.mu.Lock()
	scopes := make(map[Scope]*scopeMap, len(l.scopes))
	for s, m := range l.scopes {
		scopes[s] = m
	}
	l.mu.Unlock()
	for s, m := range scopes {
		ttl := l.idleTTL
		if s == ScopeActorDaily || s == ScopeGuestsDaily || s == ScopeBridgeDaily {
			ttl = dailyIdleTTL
		}
		m.mu.Lock()
		for k, e := range m.keys {
			if now.Sub(e.last) > ttl && e.lim.TokensAt(now) >= float64(e.lim.Burst()) {
				delete(m.keys, k)
			}
		}
		m.mu.Unlock()
	}
}

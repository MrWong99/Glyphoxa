package websearch

import (
	"sync"
	"time"

	"github.com/google/uuid"
)

// Per-session search limits (ADR-0071). Nothing else limits in-session Tool
// calls, and for a Tenant on its own key with no spend cap the session has no
// meter at all: there these two numbers are the only bound on what a session
// can search.
const (
	// MaxSearchesPerSession caps one Voice Session: about $0.36 of search at
	// the v1 backend's price.
	MaxSearchesPerSession = 30
	// MaxSearchesPerMinute caps the rate within a session.
	MaxSearchesPerMinute = 4
)

const (
	// budgetWindow is the rate window [MaxSearchesPerMinute] counts over.
	budgetWindow = time.Minute
	// budgetIdleTTL is how long a session's counter is kept after its last
	// search. A Voice Session does not run a day without one, so a swept
	// counter belongs to a session that has ended.
	budgetIdleTTL = 24 * time.Hour
	// budgetSweepEvery spaces the sweeps, so a take is not a full map scan.
	budgetSweepEvery = time.Hour
)

// budgets counts searches per Voice Session. It lives inside the [Service],
// keyed by session id, rather than on the session's ctx: the session package
// would then have to import this one, and this one reads the session identity.
type budgets struct {
	mu         sync.Mutex
	now        func() time.Time
	perSession int
	perMinute  int
	sessions   map[uuid.UUID]*sessionBudget
	lastSweep  time.Time
}

// sessionBudget is one session's count: the total, and the times of the
// searches inside the current rate window.
type sessionBudget struct {
	total  int
	recent []time.Time
	last   time.Time
}

func newBudgets(now func() time.Time) *budgets {
	return &budgets{
		now:        now,
		perSession: MaxSearchesPerSession,
		perMinute:  MaxSearchesPerMinute,
		sessions:   map[uuid.UUID]*sessionBudget{},
		lastSweep:  now(),
	}
}

// take counts one search attempt for the session and reports whether it is
// within both limits. A refused attempt is not counted.
func (b *budgets) take(sessionID uuid.UUID) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	b.sweep(now)

	sb := b.sessions[sessionID]
	if sb == nil {
		sb = &sessionBudget{}
		b.sessions[sessionID] = sb
	}
	sb.last = now

	// Drop the searches that have left the rate window.
	keep := sb.recent[:0]
	for _, t := range sb.recent {
		if now.Sub(t) < budgetWindow {
			keep = append(keep, t)
		}
	}
	sb.recent = keep

	if sb.total >= b.perSession || len(sb.recent) >= b.perMinute {
		return false
	}
	sb.total++
	sb.recent = append(sb.recent, now)
	return true
}

// sweep forgets sessions idle for [budgetIdleTTL], at most once per
// [budgetSweepEvery]. Called with the lock held.
func (b *budgets) sweep(now time.Time) {
	if now.Sub(b.lastSweep) < budgetSweepEvery {
		return
	}
	b.lastSweep = now
	for id, sb := range b.sessions {
		if now.Sub(sb.last) >= budgetIdleTTL {
			delete(b.sessions, id)
		}
	}
}

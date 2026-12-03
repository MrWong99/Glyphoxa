package limits

import "sync"

// Gate bounds how many of one kind of work are in flight at once (ADR-0069
// S2b): per key (an actor) and in total (the process). Token buckets count
// how often work starts; a Gate counts how much is running, which is what
// bounds buffered request bodies and open streams. A nil *Gate admits
// everything. Safe for concurrent use.
type Gate struct {
	perKey, total int

	mu    sync.Mutex
	held  map[string]int
	count int
}

// NewGate returns a Gate admitting at most perKey holders per key and total
// holders overall. Zero leaves that axis unbounded.
func NewGate(perKey, total int) *Gate {
	return &Gate{perKey: perKey, total: total, held: map[string]int{}}
}

// GateMetrics counts work a Gate refused. The Prometheus recorder satisfies
// it.
type GateMetrics interface {
	// ConcurrencyRefused counts one refusal; kind names the gated work
	// (upload, sse).
	ConcurrencyRefused(kind string)
}

// Acquire takes one slot for key. When ok, release frees it; calling release
// more than once frees it once. When !ok nothing is held and release is a
// no-op.
func (g *Gate) Acquire(key string) (release func(), ok bool) {
	if g == nil {
		return func() {}, true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if (g.total > 0 && g.count >= g.total) || (g.perKey > 0 && g.held[key] >= g.perKey) {
		return func() {}, false
	}
	g.count++
	g.held[key]++
	var once sync.Once
	return func() { once.Do(func() { g.release(key) }) }, true
}

func (g *Gate) release(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.count--
	if g.held[key] <= 1 {
		delete(g.held, key)
		return
	}
	g.held[key]--
}

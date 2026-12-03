package spend

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
)

// ceilingCacheTTL is how long one deployment-wide month sum is reused. The sum
// already lags the ledger flush (60 s for a live session); ten more seconds
// keep the month-wide scan off every paid call's path.
const ceilingCacheTTL = 10 * time.Second

// CeilingReader is the storage behind the Platform Spend Ceiling.
// *storage.Store satisfies it.
type CeilingReader interface {
	// PlatformMonthUsageUSD sums the ledger over the days in [from, to) that
	// lie inside a platform-key subscription of the row's Tenant.
	PlatformMonthUsageUSD(ctx context.Context, from, to time.Time) (float64, error)
	// TenantHasPlatformKeySource reports an active platform-key Plan.
	TenantHasPlatformKeySource(ctx context.Context, tenantID uuid.UUID) (bool, error)
}

// Ceiling is the deployment's Platform Spend Ceiling (#685): a monthly bound
// on the estimated spend of every Tenant on the operator's Platform Keys
// together. It is what stops a run of trial Tenants that each stay inside
// their own allowance. Safe for concurrent use; share one per process.
type Ceiling struct {
	// USD is the monthly ceiling.
	USD    float64
	Reader CeilingReader
	// Now is the clock; nil = time.Now. Injected for tests.
	Now func() time.Time

	mu     sync.Mutex
	cached float64
	at     time.Time
	from   time.Time
}

// MonthUSD is the deployment-wide Platform Key spend this UTC month, read at
// most once per ten seconds. A read error is returned (and not cached): the
// caller fails closed.
func (c *Ceiling) MonthUSD(ctx context.Context) (float64, error) {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	from, to := monthWindow(now)
	c.mu.Lock()
	defer c.mu.Unlock()
	t := now()
	if !c.at.IsZero() && c.from.Equal(from) && t.Sub(c.at) < ceilingCacheTTL {
		return c.cached, nil
	}
	sum, err := c.Reader.PlatformMonthUsageUSD(ctx, from, to)
	if err != nil {
		return 0, fmt.Errorf("spend: platform month usage: %w", err)
	}
	c.cached, c.at, c.from = sum, t, from
	return sum, nil
}

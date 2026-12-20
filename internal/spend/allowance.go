package spend

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Monthly plan-allowance gate (ADR-0054 seam (b), ADR-0055): compares a
// tenant's month-to-date estimated usage against the ACTIVE plan's
// included_usage_usd. The Usage Ledger itself stays attribution-only ("never a
// gate", ADR-0054) — this is the separate spend-meter-style mechanism that
// READS it. It has two decision points: session.Manager.Start (refuse a start
// on an exhausted allowance; tighten the session's hard cap to the remainder —
// exactly the ADR-0046 cap mechanics), and billing.OffSession, the one seam
// every off-session paid call opens (refuse before the provider is reached;
// #658, ADR-0054 amendment 2026-11-20). Off-session usage is ledgered by that
// same seam, so the month-to-date sum the gate reads covers it.

// ErrPlatformCeiling marks a refusal because the deployment's monthly Platform
// Spend Ceiling is reached (#685): the bound is the operator's total Platform
// Key spend, not this Tenant's allowance. It always travels wrapped together
// with the caller's exhausted-allowance sentinel, so every consumer that
// handles an exhausted allowance handles the ceiling too.
var ErrPlatformCeiling = errors.New("spend: the deployment's monthly platform spend ceiling is reached")

// AllowanceReader is the two storage reads behind the gate. *storage.Store
// satisfies it.
type AllowanceReader interface {
	// TenantIncludedUsageUSD is the active plan's monthly allowance, joined
	// live from the plan row; nil = no allowance configured (no gate).
	TenantIncludedUsageUSD(ctx context.Context, tenantID uuid.UUID) (*float64, error)
	// TenantMonthUsageUSD sums the ledger's estimated USD over [from, to).
	TenantMonthUsageUSD(ctx context.Context, tenantID uuid.UUID, from, to time.Time) (float64, error)
}

// AllowanceState is a Start-time snapshot of a tenant's monthly allowance.
// Snapshot semantics mirror the ADR-0046 caps: computed once per session
// start; the running session's own spend is bounded by the meter, not by
// re-reads.
type AllowanceState struct {
	// IncludedUSD is the plan's monthly allowance; nil = no gate applies.
	IncludedUSD *float64
	// MonthUSD is the flushed ledger's month-to-date estimate at Start. The
	// running session is never in the ledger (it flushes at loop exit), which
	// is exactly right: MTD-at-start + the session meter covers the month.
	MonthUSD float64
	// CeilingUSD is the deployment's monthly Platform Spend Ceiling when it
	// binds this Tenant; nil = no ceiling applies.
	CeilingUSD *float64
	// PlatformMonthUSD is the deployment-wide month-to-date Platform Key spend
	// the ceiling is compared against.
	PlatformMonthUSD float64
}

// RemainingUSD is what may still be spent this month: the smaller of the
// allowance's and the Platform Spend Ceiling's remainders, each floored at
// zero; nil when neither applies.
func (s AllowanceState) RemainingUSD() *float64 {
	a, c := s.allowanceRemaining(), s.ceilingRemaining()
	switch {
	case a == nil:
		return c
	case c == nil || *a <= *c:
		return a
	default:
		return c
	}
}

// CeilingTighter reports whether the Platform Spend Ceiling, not the plan
// allowance, is the bound [AllowanceState.RemainingUSD] returns.
func (s AllowanceState) CeilingTighter() bool {
	a, c := s.allowanceRemaining(), s.ceilingRemaining()
	return c != nil && (a == nil || *c < *a)
}

func (s AllowanceState) allowanceRemaining() *float64 {
	if s.IncludedUSD == nil {
		return nil
	}
	r := max(*s.IncludedUSD-s.MonthUSD, 0)
	return &r
}

func (s AllowanceState) ceilingRemaining() *float64 {
	if s.CeilingUSD == nil {
		return nil
	}
	r := max(*s.CeilingUSD-s.PlatformMonthUSD, 0)
	return &r
}

// CeilingReached reports the deployment's Platform Spend Ceiling, where it
// binds this Tenant, fully spent.
func (s AllowanceState) CeilingReached() bool {
	return s.CeilingUSD != nil && s.PlatformMonthUSD >= *s.CeilingUSD
}

// Exhausted reports a configured allowance fully spent, or the Platform Spend
// Ceiling reached.
func (s AllowanceState) Exhausted() bool {
	return (s.IncludedUSD != nil && s.MonthUSD >= *s.IncludedUSD) || s.CeilingReached()
}

// PlanAllowance reads a tenant's [AllowanceState] over the current UTC
// calendar month — [first-of-month, first-of-next-month), the BillingReport
// window convention. Ledger days are UTC (internal/billing).
type PlanAllowance struct {
	Reader AllowanceReader
	// Ceiling is the deployment's Platform Spend Ceiling (#685); nil = off.
	// Build ONE per process and share it, so its cached month sum is shared.
	Ceiling *Ceiling
	// Now is the clock; nil = time.Now. Injected for tests.
	Now func() time.Time
}

// AllowanceState loads the plan allowance and the month-to-date ledger sum,
// and the Platform Spend Ceiling where it binds the Tenant. A tenant with no
// allowance skips its own ledger read — the common (BYOK / self-host) case
// costs one query, plus the key-source read when a ceiling is configured.
func (p PlanAllowance) AllowanceState(ctx context.Context, tenantID uuid.UUID) (AllowanceState, error) {
	included, err := p.Reader.TenantIncludedUsageUSD(ctx, tenantID)
	if err != nil {
		return AllowanceState{}, fmt.Errorf("spend: plan allowance for tenant %s: %w", tenantID, err)
	}
	var state AllowanceState
	if included != nil {
		from, to := monthWindow(p.Now)
		mtd, err := p.Reader.TenantMonthUsageUSD(ctx, tenantID, from, to)
		if err != nil {
			return AllowanceState{}, fmt.Errorf("spend: month-to-date usage for tenant %s: %w", tenantID, err)
		}
		state = AllowanceState{IncludedUSD: included, MonthUSD: mtd}
	}
	if p.Ceiling == nil {
		return state, nil
	}
	// The ceiling binds every Tenant spending the operator's keys: one with an
	// allowance, or one on a platform-key Plan without one. BYOK never.
	binds := included != nil
	if !binds {
		if binds, err = p.Ceiling.Reader.TenantHasPlatformKeySource(ctx, tenantID); err != nil {
			return AllowanceState{}, fmt.Errorf("spend: platform key source for tenant %s: %w", tenantID, err)
		}
	}
	if !binds {
		return state, nil
	}
	month, err := p.Ceiling.MonthUSD(ctx)
	if err != nil {
		return AllowanceState{}, err // fails CLOSED: the caller refuses
	}
	ceiling := p.Ceiling.USD
	state.CeilingUSD = &ceiling
	state.PlatformMonthUSD = month
	return state, nil
}

// RecordCeilingRefusal records one refusal caused by the Platform Spend Ceiling
// (#780), delegating to the shared [Ceiling] so off-session calls, Voice
// Sessions and Planning Calls share the once-per-month ERROR log and counter.
func (p PlanAllowance) RecordCeilingRefusal(monthUSD float64) {
	if p.Ceiling != nil {
		p.Ceiling.RecordRefusal(monthUSD)
	}
}

// monthWindow is the current UTC calendar month under the clock now (nil =
// time.Now).
func monthWindow(now func() time.Time) (from, to time.Time) {
	if now == nil {
		now = time.Now
	}
	t := now().UTC()
	from = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return from, from.AddDate(0, 1, 0)
}

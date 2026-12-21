package auth

import (
	"context"
	"errors"
	"log/slog"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/MrWong99/Glyphoxa/internal/fieldcap"
	"github.com/MrWong99/Glyphoxa/internal/limits"
)

// This file is the Plan Limit step of the Connect adapter (ADR-0069 S3). A
// procedure whose limit-table row lists Quota resources runs, for a caller
// with a Tenant, only after the Tenant's usage plus what this call adds fits
// the Plan. Unary calls run check + handler under the Tenant's in-process
// lock ([limits.Quota.Guard]), so concurrent creates cannot each pass the
// check; a stream (PlanningExchange) is checked without the lock, because it
// is long-lived and would stall the Tenant's other writes. So is a call that
// counts only blob bytes (the uploads and the image renders): blob Put is
// exact by itself, and a render holds a provider call of up to 90 s. And so is
// a row marked CheckOnly (StartPlanningCall): it writes nothing that counts,
// and its handler waits on Discord.

// WithQuota makes the Connect adapter enforce the Plan Limits (ADR-0069). A
// nil quota leaves the policy unlimited. Returns p for chaining.
func (p *Policy) WithQuota(q *limits.Quota) *Policy {
	p.quota = q
	return p
}

// quotaAdd is what one call adds to its row's resources: the row's Count when
// it has one, else one of each counted resource; text by the request's wire
// size; blob bytes by 1 (headroom only — the blob seam's Put is exact).
func quotaAdd(row ProcedureLimit, msg proto.Message, streaming bool) limits.Usage {
	var add limits.Usage
	if row.Count != nil && msg != nil {
		add = row.Count(msg)
	}
	for _, r := range row.Quota {
		switch r {
		case limits.MaxTextBytes:
			n := int64(1)
			if !streaming && msg != nil {
				n = max(int64(proto.Size(msg)), 1)
			}
			add.TextBytes += n
		case limits.MaxBlobBytes:
			if row.Count == nil {
				add.BlobBytes++
			}
		default:
			if row.Count == nil {
				add.Add(r, 1)
			}
		}
	}
	return add
}

// quotaRow is the procedure's quota row, or false when the call is not
// limited: no quota wired, no Tenant, or no resources listed.
func (i policyInterceptor) quotaRow(v Verdict, procedure string, idem connect.IdempotencyLevel) (ProcedureLimit, bool) {
	if i.p.quota == nil || !v.HasTenant {
		return ProcedureLimit{}, false
	}
	row := LimitFor(procedure, idem)
	return row, len(row.Quota) > 0
}

// needsTenantLock reports whether a row's check must hold the Tenant lock
// across its handler. A row counting only blob bytes does not: Put is exact on
// its own, and the generate procedures would otherwise hold every other gated
// write of the Tenant across a provider call of up to 90 s.
//
// Nor does a CheckOnly row: there is no write of its own for the lock to keep
// exact.
func needsTenantLock(row ProcedureLimit) bool {
	if row.CheckOnly {
		return false
	}
	for _, r := range row.Quota {
		if r != limits.MaxBlobBytes {
			return true
		}
	}
	return false
}

// guardQuota runs next under the Tenant's Plan Limits and maps a refusal to
// its connect error. Handler errors pass through untouched. A row that needs
// no lock is checked (headroom) and then run.
func guardQuota(ctx context.Context, q *limits.Quota, row ProcedureLimit, tenant uuid.UUID, add limits.Usage, next func() error) error {
	if !needsTenantLock(row) {
		if err := q.Check(ctx, tenant, add); err != nil {
			return quotaError(tenant, err)
		}
		return next()
	}
	ran := false
	err := q.Guard(ctx, tenant, add, func() error {
		ran = true
		return next()
	})
	if ran {
		return err
	}
	return quotaError(tenant, err)
}

// quotaError maps a refused or failed quota check: a Plan Limit refusal is
// ResourceExhausted naming the limit; a read failure is Unavailable (fail
// closed); a cancelled wait for the Tenant lock keeps its context code.
func quotaError(tenant uuid.UUID, err error) error {
	var ex *limits.ExceededError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &ex):
		ce := connect.NewError(connect.CodeResourceExhausted, errors.New(ex.Error()))
		ce.Meta().Set(fieldcap.ReasonHeader, limits.ReasonPlanLimitReached)
		ce.Meta().Set(limits.LimitHeader, string(ex.Resource))
		return ce
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	}
	slog.Default().Warn("plan limits: quota read failed", "tenant_id", tenant, "err", err)
	return connect.NewError(connect.CodeUnavailable, errors.New("plan limit check temporarily unavailable, retry"))
}

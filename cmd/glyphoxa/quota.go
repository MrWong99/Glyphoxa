package main

import (
	"context"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The Plan Limits wiring (ADR-0069 S3). In open Admission Mode a Tenant
// without an active Plan gets the beta defaults — not unlimited, or `billing
// cancel` would un-limit it; in allowlist mode a grant-founded, Plan-less
// Tenant is operator-vetted and unlimited (ADR-0065).
func newPlanQuota(s limits.QuotaStore, admission auth.AdmissionMode) *limits.Quota {
	noPlan := limits.Limits{}
	if admission == auth.AdmissionOpen {
		noPlan = limits.BetaDefaults()
	}
	return limits.NewQuota(s, limits.BetaDefaults(), noPlan)
}

// quotaBlobStore holds every Tenant's blob writes to its max_blob_bytes Plan
// Limit. Both process roots (web and voice worker) wrap their store with it;
// the operator CLI paths (seed, export) do not, by intent.
func quotaBlobStore(b *blob.Postgres, q *limits.Quota) *blob.Postgres {
	return b.WithTenantQuota(func(ctx context.Context, tenantID uuid.UUID) (int64, error) {
		l, err := q.For(ctx, tenantID)
		return l.BlobBytes, err
	})
}

// campaignGetter is the read guestLimitFor needs. *storage.Store satisfies it.
type campaignGetter interface {
	GetCampaign(ctx context.Context, id uuid.UUID) (storage.Campaign, error)
}

// guestLimitFor is the OAuth callback's max_guests read: the limit of the
// Tenant owning the Campaign a join link names.
func guestLimitFor(cs campaignGetter, q *limits.Quota) func(context.Context, uuid.UUID) (int, error) {
	return func(ctx context.Context, campaignID uuid.UUID) (int, error) {
		c, err := cs.GetCampaign(ctx, campaignID)
		if err != nil {
			return 0, err
		}
		l, err := q.For(ctx, c.TenantID)
		return int(l.Guests), err
	}
}

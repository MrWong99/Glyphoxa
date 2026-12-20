//go:build integration

// The shared Postgres harness for internal/rpc's integration suites: the
// pgvector testcontainer + the seeded store the suites drive real handlers
// against, tag-isolated behind `integration` so the default `go test ./...`
// stays Docker-free (ADR-0021 / ADR-0033). The harness is duplicated here in
// miniature because internal/storage's harness_test.go is package-private to
// storage_test. The plain GetActiveCampaign round-trip that used to live here
// is unit coverage now (#445) — the handlers' mapping is proven keyless over
// per-feature fakes, and only SQL-shaped behavior stays DB-bound.

package rpc_test

import (
	"context"
	"os"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/pgtest"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.Cleanup()
	os.Exit(code)
}

// startPostgres returns a DSN to a fresh, isolated, already-migrated Postgres
// database via internal/pgtest.
func startPostgres(t *testing.T) string {
	t.Helper()
	return pgtest.MigratedDB(t)
}

// seedStore migrates the schema and inserts a single campaign, returning a
// Store over the DB plus the seeded campaign's id.
func seedStore(t *testing.T, dsn string) (st *storage.Store, campaignID uuid.UUID) {
	st, _, campaignID = seedStoreTenant(t, dsn)
	return st, campaignID
}

// seedStoreTenant is seedStore that also returns the seeded tenant id — needed now
// the RPC tier is tenant-scoped (#473): a test must inject the SEEDED tenant (not a
// random one) so the scoped resolver resolves the seeded campaign.
func seedStoreTenant(t *testing.T, dsn string) (st *storage.Store, tenantID, campaignID uuid.UUID) {
	t.Helper()
	ctx := context.Background()

	pool := pgtest.OpenPool(t, dsn)

	if err := pool.QueryRow(ctx,
		`INSERT INTO tenant (name) VALUES ('Acme TTRPG') RETURNING id`).
		Scan(&tenantID); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO campaign (tenant_id, name, system, language)
		 VALUES ($1, 'Lost Mine', 'dnd5e', 'en') RETURNING id`, tenantID).
		Scan(&campaignID); err != nil {
		t.Fatalf("insert campaign: %v", err)
	}
	return storage.New(pool), tenantID, campaignID
}

// tenantOperatorInterceptor injects the resolved tenant + an operator into the RPC
// context, the way the auth interceptor stack does (ADR-0039). Integration tests
// that mount a bare CampaignServer use it so the tenant-scoped handlers (#473)
// resolve the seeded tenant's campaign.
func tenantOperatorInterceptor(tenantID uuid.UUID, discordUserID string) connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx = auth.WithTenant(ctx, tenantID)
			if discordUserID != "" {
				ctx = auth.WithUser(ctx, storage.User{ID: uuid.New(), DiscordUserID: discordUserID})
			}
			return next(ctx, req)
		}
	})
}

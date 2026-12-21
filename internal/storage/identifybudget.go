package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Discord gateway IDENTIFY token-bucket persistence (#686): every process
// sharing a Bot token draws from the same per-application row in
// discord_identify_budget via a single atomic upsert clocked by Postgres now().
// Concurrent callers serialize on the row lock so reservations queue behind one
// another across a voice-worker pool and survive pod restarts.

// ReserveIdentifyToken atomically refills appID's token bucket up to burst at
// one token per refill interval (clocked by Postgres now()), deducts one token,
// and returns the post-deduction token balance and the Postgres timestamp at
// which it was computed. A balance >= 0 means the IDENTIFY may proceed at once;
// a negative balance means the caller must wait (-tokens * refill) before
// sending.
func (s *Store) ReserveIdentifyToken(ctx context.Context, appID string, burst int, refill time.Duration) (float64, time.Time, error) {
	if appID == "" {
		return 0, time.Time{}, fmt.Errorf("storage: reserve identify token: app_id must not be empty")
	}
	if burst <= 0 {
		return 0, time.Time{}, fmt.Errorf("storage: reserve identify token: burst must be positive, got %d", burst)
	}
	if refill <= 0 {
		return 0, time.Time{}, fmt.Errorf("storage: reserve identify token: refill must be positive, got %s", refill)
	}

	var tokens float64
	var updatedAt time.Time
	err := s.db.QueryRow(ctx,
		`INSERT INTO discord_identify_budget AS b (app_id, tokens, updated_at)
		 VALUES ($1, $2::double precision - 1.0, now())
		 ON CONFLICT (app_id) DO UPDATE
		    SET tokens = LEAST(
		                     $2::double precision,
		                     b.tokens + GREATEST(0.0, EXTRACT(EPOCH FROM (now() - b.updated_at))) / $3::double precision
		                 ) - 1.0,
		        updated_at = now()
		 RETURNING b.tokens, b.updated_at`,
		appID, float64(burst), refill.Seconds(),
	).Scan(&tokens, &updatedAt)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("storage: reserve identify token for %s: %w", appID, err)
	}
	return tokens, updatedAt, nil
}

// RefundIdentifyToken atomically refills appID's token bucket and returns one
// unsent reservation (capped at burst). If no row exists for appID the bucket
// is already full, so it returns burst with a zero timestamp and no error.
func (s *Store) RefundIdentifyToken(ctx context.Context, appID string, burst int, refill time.Duration) (float64, time.Time, error) {
	if appID == "" {
		return 0, time.Time{}, fmt.Errorf("storage: refund identify token: app_id must not be empty")
	}
	if burst <= 0 {
		return 0, time.Time{}, fmt.Errorf("storage: refund identify token: burst must be positive, got %d", burst)
	}
	if refill <= 0 {
		return 0, time.Time{}, fmt.Errorf("storage: refund identify token: refill must be positive, got %s", refill)
	}

	var tokens float64
	var updatedAt time.Time
	err := s.db.QueryRow(ctx,
		`UPDATE discord_identify_budget
		    SET tokens = LEAST(
		                     $2::double precision,
		                     tokens + GREATEST(0.0, EXTRACT(EPOCH FROM (now() - updated_at))) / $3::double precision + 1.0
		                 ),
		        updated_at = now()
		  WHERE app_id = $1
		 RETURNING tokens, updated_at`,
		appID, float64(burst), refill.Seconds(),
	).Scan(&tokens, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return float64(burst), time.Time{}, nil
	}
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("storage: refund identify token for %s: %w", appID, err)
	}
	return tokens, updatedAt, nil
}

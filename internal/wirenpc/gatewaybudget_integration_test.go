//go:build integration

package wirenpc

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/disgoorg/disgo/gateway"

	"github.com/MrWong99/Glyphoxa/internal/pgtest"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestIdentifyCounter_PostgresCrossProcessAndRestart exercises the real
// identifyCounter against Postgres (via pgtest):
//   - Two counters with independent in-memory pacers (modelling two processes)
//     share one durable burst of 4.
//   - A third counter created after the burst is spent (modelling a pod
//     restart) is still held back instead of receiving a fresh burst.
//   - A failed dial refunds the token in Postgres so the next process can use it.
//   - Closing the Postgres pool triggers seamless fallback to the in-memory
//     pacer without losing track of the exhausted burst.
func TestIdentifyCounter_PostgresCrossProcessAndRestart(t *testing.T) {
	dsn := pgtest.MigratedDB(t)
	pool1 := pgtest.OpenPool(t, dsn)
	pool2 := pgtest.OpenPool(t, dsn)
	store1 := storage.New(pool1)
	store2 := storage.New(pool2)

	const appID = "888777666555444333"
	clock := time.Unix(1_800_000_000, 0)
	newCounter := func(st IdentifyBudgetStore, spy *budgetSpy) *identifyCounter {
		return &identifyCounter{
			inner:     gateway.NewNoopIdentifyRateLimiter(),
			appID:     appID,
			budget:    spy,
			pacer:     NewIdentifyPacer(func() time.Time { return clock }),
			store:     st,
			dbTimeout: time.Second,
		}
	}

	dialOK := func(c *identifyCounter) {
		t.Helper()
		d := c.dialer(func(context.Context, string, string) (net.Conn, error) {
			conn, peer := net.Pipe()
			t.Cleanup(func() { _ = conn.Close(); _ = peer.Close() })
			return conn, nil
		})
		if _, err := d.NetDialContext(context.Background(), "tcp", "gateway.discord.gg:443"); err != nil {
			t.Fatalf("dialOK: %v", err)
		}
	}
	dialErr := errors.New("dial tcp: connection refused")
	dialFail := func(c *identifyCounter) {
		t.Helper()
		d := c.dialer(func(context.Context, string, string) (net.Conn, error) {
			return nil, dialErr
		})
		if _, err := d.NetDialContext(context.Background(), "tcp", "gateway.discord.gg:443"); !errors.Is(err, dialErr) {
			t.Fatalf("dialFail = %v, want %v", err, dialErr)
		}
	}

	// Process 1 takes 2 tokens, Process 2 takes 2 tokens -> burst of 4 exhausted.
	c1 := newCounter(store1, &budgetSpy{})
	c2 := newCounter(store2, &budgetSpy{})
	for range 2 {
		waitNow(t, c1)
		dialOK(c1)
		c1.Unlock(0)
	}
	for range 2 {
		waitNow(t, c2)
		dialOK(c2)
		c2.Unlock(0)
	}

	// Process 3 ("restarted pod" with a brand-new full in-memory pacer) must
	// still be held back by Postgres.
	c3 := newCounter(store2, &budgetSpy{})
	shortCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if err := c3.Wait(shortCtx, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("restarted process Wait = %v, want DeadlineExceeded (burst already spent in Postgres)", err)
	}

	// Process 1 fails a dial after refunding one token in Postgres:
	// first refund one token directly to simulate a freed slot, take it and fail
	// the dial, then verify Process 2 can still take that refunded slot immediately.
	if _, _, err := store1.RefundIdentifyToken(context.Background(), appID, identifyBurst, identifyRefill); err != nil {
		t.Fatalf("seed refund: %v", err)
	}
	waitNow(t, c1)
	dialFail(c1)
	c1.Unlock(0)

	// Because c1's failed dial refunded in Postgres, c2 can take that slot immediately.
	waitNow(t, c2)
	dialOK(c2)
	c2.Unlock(0)

	// Now kill Postgres (close pool2): c2's in-memory fallback was synced to ~0
	// tokens from the last Postgres response, so it still holds back instead of
	// granting a fresh burst during a DB outage!
	pool2.Close()
	outageCtx, outageCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer outageCancel()
	if err := c2.Wait(outageCtx, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait during DB outage = %v, want DeadlineExceeded (in-memory fallback synced to 0)", err)
	}

	// Advance c2's clock past one refill interval while DB is still closed:
	// in-memory fallback admits one IDENTIFY.
	clock = clock.Add(identifyRefill)
	waitNow(t, c2)
	dialOK(c2)
	c2.Unlock(0)
}

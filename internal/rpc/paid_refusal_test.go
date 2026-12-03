package rpc

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// One mapping for every paid refusal (#685): ceiling, busy, exhausted — in
// that order, since the ceiling also matches the exhausted sentinel.
func TestPaidRefusal_ReasonPerSentinel(t *testing.T) {
	t.Parallel()
	decoded, ok := session.DecodeStartFailure(session.EncodeStartFailure(session.ErrPlatformBudgetExhausted))
	if !ok {
		t.Fatal("split-mode ceiling refusal did not decode")
	}
	cases := []struct {
		name       string
		err        error
		reason     string
		retryAfter string
	}{
		{"billing ceiling", fmt.Errorf("assist: %w", fmt.Errorf("%w: %w", billing.ErrAllowanceExhausted, spend.ErrPlatformCeiling)), reasonPlatformBudgetExhausted, ""},
		{"session ceiling", session.ErrPlatformBudgetExhausted, reasonPlatformBudgetExhausted, ""},
		{"split-mode decoded ceiling", decoded, reasonPlatformBudgetExhausted, ""},
		{"busy", fmt.Errorf("recap: %w", billing.ErrPaidCallsBusy), reasonPaidCallsBusy, "5"},
		{"billing exhausted", billing.ErrAllowanceExhausted, reasonAllowanceExhausted, ""},
		{"session exhausted", session.ErrAllowanceExhausted, reasonAllowanceExhausted, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ce, ok := paidRefusal(c.err)
			if !ok {
				t.Fatalf("paidRefusal(%v) not recognised", c.err)
			}
			if ce.Code() != connect.CodeResourceExhausted {
				t.Errorf("code = %v, want ResourceExhausted", ce.Code())
			}
			if got := ce.Meta().Get(errorReasonHeader); got != c.reason {
				t.Errorf("reason = %q, want %q", got, c.reason)
			}
			if got := ce.Meta().Get("Retry-After"); got != c.retryAfter {
				t.Errorf("Retry-After = %q, want %q", got, c.retryAfter)
			}
		})
	}
	if _, ok := paidRefusal(errors.New("provider down")); ok {
		t.Error("an unrelated error must not be a paid refusal")
	}
}

// paidCtx marks a Campaign Guest's request so it holds the guest share of
// the in-flight slots; a GM's request is left alone.
func TestPaidCtx_MarksGuests(t *testing.T) {
	t.Parallel()
	ctx := auth.WithGuest(context.Background(), auth.GuestScope{CampaignID: uuid.New()})
	seam := billing.NewOffSession(nopUsage{}, roomyAllowance{}, nil)
	tenant := uuid.New()
	if _, err := seam.Begin(paidCtx(ctx), tenant, nil); err != nil {
		t.Fatalf("first guest call: %v", err)
	}
	if _, err := seam.Begin(paidCtx(ctx), tenant, nil); !errors.Is(err, billing.ErrPaidCallsBusy) {
		t.Fatalf("second guest call = %v, want ErrPaidCallsBusy", err)
	}
	if _, err := seam.Begin(paidCtx(context.Background()), tenant, nil); err != nil {
		t.Fatalf("GM call: %v", err)
	}
}

type nopUsage struct{}

func (nopUsage) AddUsage(context.Context, []storage.UsageRow) error { return nil }

// roomyAllowance has plenty left: only the slot rule can refuse.
type roomyAllowance struct{}

func (roomyAllowance) AllowanceState(context.Context, uuid.UUID) (spend.AllowanceState, error) {
	included := 100.0
	return spend.AllowanceState{IncludedUSD: &included}, nil
}

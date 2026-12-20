package billing

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// allowanceAt is a fixed allowance: included USD with mtd already spent.
func allowanceAt(included, mtd float64) *fixedAllowance {
	return &fixedAllowance{state: spend.AllowanceState{IncludedUSD: &included, MonthUSD: mtd}}
}

// Reserve-then-settle (#685 S4): five concurrent calls against an allowance
// with room for only one in-flight reservation — exactly one passes.
func TestBegin_ConcurrentCallsNearLimitOnlyOnePasses(t *testing.T) {
	seam := NewOffSession(&usageRecorder{}, allowanceAt(1.00, 0.96), nil, WithInFlight(10, 1, 0.05))
	tenant := uuid.New()

	var wg sync.WaitGroup
	var mu sync.Mutex
	passed, exhaustedN := 0, 0
	for range 5 {
		wg.Go(func() {
			_, err := seam.Begin(context.Background(), tenant, nil)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				passed++
			case errors.Is(err, ErrAllowanceExhausted):
				exhaustedN++
			default:
				t.Errorf("Begin = %v", err)
			}
		})
	}
	wg.Wait()
	if passed != 1 || exhaustedN != 4 {
		t.Fatalf("passed = %d, exhausted = %d; want 1 and 4", passed, exhaustedN)
	}
}

// roomy is an allowance with plenty left: only the slot rule can refuse.
func roomy() *fixedAllowance { return allowanceAt(100, 0) }

func mustBegin(t *testing.T, seam *OffSession, ctx context.Context, tenant uuid.UUID) *Call {
	t.Helper()
	call, err := seam.Begin(ctx, tenant, nil)
	if err != nil {
		t.Fatalf("Begin = %v, want a call", err)
	}
	return call
}

// The fourth concurrent paid call of one Tenant is busy, and busy is NOT an
// exhausted allowance: it is retryable.
func TestBegin_InFlightCapReturnsBusy(t *testing.T) {
	seam := NewOffSession(&usageRecorder{}, roomy(), nil)
	tenant := uuid.New()
	for range 3 {
		mustBegin(t, seam, context.Background(), tenant)
	}
	_, err := seam.Begin(context.Background(), tenant, nil)
	if !errors.Is(err, ErrPaidCallsBusy) {
		t.Fatalf("4th Begin = %v, want ErrPaidCallsBusy", err)
	}
	if errors.Is(err, ErrAllowanceExhausted) {
		t.Fatal("busy must not read as an exhausted allowance")
	}
	// Another Tenant is not affected.
	mustBegin(t, seam, context.Background(), uuid.New())
}

// Campaign Guests together hold at most one slot, so the GM keeps two.
func TestBegin_GuestHoldsAtMostOneSlot(t *testing.T) {
	seam := NewOffSession(&usageRecorder{}, roomy(), nil)
	tenant := uuid.New()
	guest := AsGuest(context.Background())

	mustBegin(t, seam, guest, tenant) // a guest's planning stream
	if _, err := seam.Begin(guest, tenant, nil); !errors.Is(err, ErrPaidCallsBusy) {
		t.Fatalf("2nd guest Begin = %v, want ErrPaidCallsBusy", err)
	}
	mustBegin(t, seam, context.Background(), tenant)
	mustBegin(t, seam, context.Background(), tenant)
}

// A background job never counts toward, nor is refused by, the slot cap, but
// its reservation still counts against the allowance.
func TestBegin_BackgroundExemptFromSlotsButReserves(t *testing.T) {
	seam := NewOffSession(&usageRecorder{}, allowanceAt(1.00, 0.80), nil, WithInFlight(3, 1, 0.05))
	tenant := uuid.New()
	for range 3 {
		mustBegin(t, seam, context.Background(), tenant)
	}
	bg := Background(context.Background())
	mustBegin(t, seam, bg, tenant) // 0.80 + 3*0.05 = 0.95 < 1.00
	_, err := seam.Begin(bg, tenant, nil)
	if !errors.Is(err, ErrAllowanceExhausted) {
		t.Fatalf("background Begin past the reservations = %v, want ErrAllowanceExhausted", err)
	}
}

// Close lands the usage BEFORE it releases the slot and the reservation.
func TestClose_ReleasesAfterFlush(t *testing.T) {
	tenant := uuid.New()
	var seam *OffSession
	var openAtFlush int
	usage := usageFunc(func(rows []storage.UsageRow) error {
		seam.mu.Lock()
		openAtFlush = len(seam.open[tenant])
		seam.mu.Unlock()
		return nil
	})
	seam = NewOffSession(usage, roomy(), nil, WithInFlight(1, 1, 0.05))
	call := mustBegin(t, seam, context.Background(), tenant)
	call.Recorder().LLMTokens(observe.ProviderGroq, "llama-3.3-70b-versatile", 10, 10)
	if _, err := seam.Begin(context.Background(), tenant, nil); !errors.Is(err, ErrPaidCallsBusy) {
		t.Fatalf("Begin while one is open = %v, want ErrPaidCallsBusy", err)
	}
	if err := call.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if openAtFlush != 1 {
		t.Errorf("open calls during the flush = %d, want 1 (released only after it)", openAtFlush)
	}
	mustBegin(t, seam, context.Background(), tenant)
	_ = call.Close(context.Background()) // a second Close must not release another call's slot
	if _, err := seam.Begin(context.Background(), tenant, nil); !errors.Is(err, ErrPaidCallsBusy) {
		t.Fatalf("Begin after a double Close = %v, want ErrPaidCallsBusy", err)
	}
}

type usageFunc func([]storage.UsageRow) error

func (f usageFunc) AddUsage(_ context.Context, rows []storage.UsageRow) error { return f(rows) }

// A call never closed stops holding its slot after ten minutes.
func TestBegin_StaleReservationExpires(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	seam := NewOffSession(&usageRecorder{}, roomy(), nil, WithInFlight(1, 1, 0.05))
	seam.now = func() time.Time { return now }
	tenant := uuid.New()
	mustBegin(t, seam, context.Background(), tenant) // never closed
	if _, err := seam.Begin(context.Background(), tenant, nil); !errors.Is(err, ErrPaidCallsBusy) {
		t.Fatalf("Begin = %v, want ErrPaidCallsBusy", err)
	}
	now = now.Add(10*time.Minute + time.Second)
	mustBegin(t, seam, context.Background(), tenant)
}

// A BYOK Tenant (no allowance, no ceiling) is never capped.
func TestBegin_BYOKTenantNeverCapped(t *testing.T) {
	seam := NewOffSession(&usageRecorder{}, &fixedAllowance{state: spend.AllowanceState{MonthUSD: 1000}}, nil)
	tenant := uuid.New()
	for range 10 {
		mustBegin(t, seam, context.Background(), tenant)
	}
}

// Without a gate (allowlist mode) nothing is reserved or capped.
func TestBegin_NoGateUnchanged(t *testing.T) {
	seam := NewOffSession(&usageRecorder{}, nil, nil)
	tenant := uuid.New()
	for range 10 {
		mustBegin(t, seam, context.Background(), tenant)
	}
	if len(seam.open) != 0 {
		t.Errorf("ungated seam holds %d reservations, want none", len(seam.open))
	}
}

// Check counts the open calls' reservations, without taking one itself.
func TestCheck_CountsPendingReservations(t *testing.T) {
	seam := NewOffSession(&usageRecorder{}, allowanceAt(1.00, 0.90), nil, WithInFlight(3, 1, 0.05))
	tenant := uuid.New()
	if err := seam.Check(context.Background(), tenant); err != nil {
		t.Fatalf("Check with nothing open = %v", err)
	}
	if err := seam.Check(context.Background(), tenant); err != nil {
		t.Fatalf("second Check = %v: Check must not reserve", err)
	}
	mustBegin(t, seam, context.Background(), tenant)
	mustBegin(t, seam, context.Background(), tenant) // 0.90 + 0.05 < 1.00
	if err := seam.Check(context.Background(), tenant); !errors.Is(err, ErrAllowanceExhausted) {
		t.Fatalf("Check with two open = %v, want ErrAllowanceExhausted", err)
	}
}

// The Platform Spend Ceiling refuses with BOTH sentinels: consumers that skip
// on an exhausted allowance skip on the ceiling too.
func TestBegin_CeilingWrapsBothSentinels(t *testing.T) {
	ceiling := 50.0
	seam := NewOffSession(&usageRecorder{}, &fixedAllowance{state: spend.AllowanceState{
		CeilingUSD: &ceiling, PlatformMonthUSD: 50,
	}}, nil)
	_, err := seam.Begin(context.Background(), uuid.New(), nil)
	if !errors.Is(err, ErrAllowanceExhausted) || !errors.Is(err, spend.ErrPlatformCeiling) {
		t.Fatalf("Begin at the ceiling = %v, want both ErrAllowanceExhausted and spend.ErrPlatformCeiling", err)
	}
	if errors.Is(err, ErrPaidCallsBusy) {
		t.Fatal("ceiling must not read as busy")
	}
}

type reportingAllowance struct {
	state    spend.AllowanceState
	reported []float64
}

func (r *reportingAllowance) AllowanceState(context.Context, uuid.UUID) (spend.AllowanceState, error) {
	return r.state, nil
}

func (r *reportingAllowance) RecordCeilingRefusal(monthUSD float64) {
	r.reported = append(r.reported, monthUSD)
}

// TestOffSession_ReportsCeilingRefusalOnlyOnCeiling (#780).
func TestOffSession_ReportsCeilingRefusalOnlyOnCeiling(t *testing.T) {
	ceiling := 50.0
	rep := &reportingAllowance{state: spend.AllowanceState{CeilingUSD: &ceiling, PlatformMonthUSD: 52.5}}
	seam := NewOffSession(&usageRecorder{}, rep, nil)
	if _, err := seam.Begin(context.Background(), uuid.New(), nil); !errors.Is(err, spend.ErrPlatformCeiling) {
		t.Fatalf("Begin = %v, want ErrPlatformCeiling", err)
	}
	if err := seam.Check(context.Background(), uuid.New()); !errors.Is(err, spend.ErrPlatformCeiling) {
		t.Fatalf("Check = %v, want ErrPlatformCeiling", err)
	}
	if len(rep.reported) != 2 || rep.reported[0] != 52.5 || rep.reported[1] != 52.5 {
		t.Fatalf("reported = %v, want [52.5 52.5]", rep.reported)
	}

	// Tenant's own allowance exhaustion must NOT report a ceiling refusal.
	inc := 5.0
	rep2 := &reportingAllowance{state: spend.AllowanceState{IncludedUSD: &inc, MonthUSD: 5.0, CeilingUSD: &ceiling, PlatformMonthUSD: 10}}
	seam2 := NewOffSession(&usageRecorder{}, rep2, nil)
	if _, err := seam2.Begin(context.Background(), uuid.New(), nil); !errors.Is(err, ErrAllowanceExhausted) {
		t.Fatalf("Begin = %v, want ErrAllowanceExhausted", err)
	}
	if len(rep2.reported) != 0 {
		t.Fatalf("allowance exhaustion reported ceiling refusal: %v", rep2.reported)
	}
}

// InFlight reports the Tenant's open calls: a call that closed holds nothing.
func TestInFlight_CountsOpenCallsUntilClose(t *testing.T) {
	seam := NewOffSession(&usageRecorder{}, roomy(), nil)
	tenant := uuid.New()
	if n := seam.InFlight(tenant); n != 0 {
		t.Fatalf("InFlight with nothing open = %d, want 0", n)
	}
	a := mustBegin(t, seam, context.Background(), tenant)
	mustBegin(t, seam, Background(context.Background()), tenant)
	if n := seam.InFlight(tenant); n != 2 {
		t.Fatalf("InFlight with two open = %d, want 2", n)
	}
	_ = a.Close(context.Background())
	if n := seam.InFlight(tenant); n != 1 {
		t.Fatalf("InFlight after one Close = %d, want 1", n)
	}
}

// An open background call takes no slot: three interactive calls still pass
// next to it.
func TestBegin_BackgroundDoesNotCountTowardSlots(t *testing.T) {
	seam := NewOffSession(&usageRecorder{}, roomy(), nil)
	tenant := uuid.New()
	mustBegin(t, seam, Background(context.Background()), tenant)
	for range 3 {
		mustBegin(t, seam, context.Background(), tenant)
	}
}

// readThenSettle is an allowance read that a concurrent call's flush-and-close
// lands right AFTER: it returns the month as it was when read, then runs
// settle (the other call closing) before the reader continues.
type readThenSettle struct {
	state  spend.AllowanceState
	settle func()
}

func (r *readThenSettle) AllowanceState(context.Context, uuid.UUID) (spend.AllowanceState, error) {
	state := r.state
	if r.settle != nil {
		settle := r.settle
		r.settle = nil
		settle()
	}
	return state, nil
}

// settleDuringRead opens a call X and arranges for it to flush and close
// right after the next allowance read: the window the ordering in Begin and
// Check exists for.
func settleDuringRead(t *testing.T) (*OffSession, uuid.UUID) {
	t.Helper()
	included := 1.00
	gate := &readThenSettle{state: spend.AllowanceState{IncludedUSD: &included, MonthUSD: 0.96}}
	seam := NewOffSession(&usageRecorder{}, gate, nil, WithInFlight(10, 1, 0.05))
	tenant := uuid.New()
	x := mustBegin(t, seam, context.Background(), tenant)
	gate.settle = func() { _ = x.Close(context.Background()) }
	return seam, tenant
}

// A call that settles while Begin reads the allowance is still counted: the
// read predates its ledger row, so its reservation must be in the snapshot.
func TestBegin_CallSettlingDuringTheReadIsCounted(t *testing.T) {
	seam, tenant := settleDuringRead(t)
	// 0.96 read before X's row + X's 0.05 reservation >= 1.00.
	if _, err := seam.Begin(context.Background(), tenant, nil); !errors.Is(err, ErrAllowanceExhausted) {
		t.Fatalf("Begin = %v, want ErrAllowanceExhausted (the settling call counted)", err)
	}
}

// Check takes the same snapshot-before-read order as Begin.
func TestCheck_CallSettlingDuringTheReadIsCounted(t *testing.T) {
	seam, tenant := settleDuringRead(t)
	if err := seam.Check(context.Background(), tenant); !errors.Is(err, ErrAllowanceExhausted) {
		t.Fatalf("Check = %v, want ErrAllowanceExhausted (the settling call counted)", err)
	}
}

// parkingAllowance parks every Campaign Guest's allowance read once parking
// is on, until release is closed: attempts that will be refused sit between
// registering and deciding.
type parkingAllowance struct {
	state   spend.AllowanceState
	mu      sync.Mutex
	parking bool
	parked  chan struct{}
	release chan struct{}
}

func newParkingAllowance(state spend.AllowanceState) *parkingAllowance {
	return &parkingAllowance{state: state, parked: make(chan struct{}, 16), release: make(chan struct{})}
}

func (p *parkingAllowance) park() { p.mu.Lock(); p.parking = true; p.mu.Unlock() }

func (p *parkingAllowance) AllowanceState(ctx context.Context, _ uuid.UUID) (spend.AllowanceState, error) {
	p.mu.Lock()
	parking := p.parking
	p.mu.Unlock()
	if parking && isGuest(ctx) {
		p.parked <- struct{}{}
		<-p.release
	}
	return p.state, nil
}

// parkGuestAttempts opens one real guest call, then starts n more guest
// attempts and waits until all are parked in the allowance read; the returned
// func releases them and reports their errors.
func parkGuestAttempts(t *testing.T, seam *OffSession, gate *parkingAllowance, tenant uuid.UUID, n int) func() []error {
	t.Helper()
	guest := AsGuest(context.Background())
	mustBegin(t, seam, guest, tenant)
	gate.park()
	errs := make(chan error, n)
	for range n {
		go func() { _, err := seam.Begin(guest, tenant, nil); errs <- err }()
	}
	for range n {
		<-gate.parked
	}
	return func() []error {
		close(gate.release)
		out := make([]error, 0, n)
		for range n {
			out = append(out, <-errs)
		}
		return out
	}
}

// Guest attempts that are still reading the allowance (and will be refused
// busy) take no slot from the GM: the GM keeps two while a guest call runs.
func TestBegin_PendingGuestAttemptsTakeNoGMSlot(t *testing.T) {
	gate := newParkingAllowance(roomy().state)
	seam := NewOffSession(&usageRecorder{}, gate, nil)
	tenant := uuid.New()
	finish := parkGuestAttempts(t, seam, gate, tenant, 3)

	mustBegin(t, seam, context.Background(), tenant)
	mustBegin(t, seam, context.Background(), tenant)
	for _, err := range finish() {
		if !errors.Is(err, ErrPaidCallsBusy) {
			t.Errorf("parked guest Begin = %v, want ErrPaidCallsBusy", err)
		}
	}
	if n := seam.InFlight(tenant); n != 3 {
		t.Errorf("InFlight = %d, want 3 (one guest, two GM)", n)
	}
}

// Attempts still reading the allowance reserve nothing: a job next to one
// real call is not refused for money that is not being spent.
func TestBegin_PendingAttemptsReserveNothing(t *testing.T) {
	gate := newParkingAllowance(allowanceAt(1.00, 0.80).state)
	seam := NewOffSession(&usageRecorder{}, gate, nil)
	tenant := uuid.New()
	finish := parkGuestAttempts(t, seam, gate, tenant, 3)

	// 0.80 + one real call's 0.05 = 0.85: room for a background reservation.
	mustBegin(t, seam, Background(context.Background()), tenant)
	finish()
}

// A refused Begin leaves nothing in flight, whatever refused it: a phantom
// registration would hold a slot and a reservation for ten minutes.
func TestBegin_RefusalLeavesNothingInFlight(t *testing.T) {
	ceiling := 50.0
	cases := map[string]struct {
		gate AllowanceChecker
		open int // calls opened first, still in flight
	}{
		"exhausted":  {gate: exhausted()},
		"ceiling":    {gate: &fixedAllowance{state: spend.AllowanceState{CeilingUSD: &ceiling, PlatformMonthUSD: 50}}},
		"read error": {gate: &fixedAllowance{err: errors.New("db down")}},
		"busy":       {gate: roomy(), open: 3},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			seam := NewOffSession(&usageRecorder{}, tc.gate, nil)
			tenant := uuid.New()
			for range tc.open {
				mustBegin(t, seam, context.Background(), tenant)
			}
			if _, err := seam.Begin(context.Background(), tenant, nil); err == nil {
				t.Fatal("Begin passed, want a refusal")
			}
			if n := seam.InFlight(tenant); n != tc.open {
				t.Fatalf("InFlight after the refusal = %d, want %d", n, tc.open)
			}
			seam.mu.Lock()
			watches := len(seam.watches)
			seam.mu.Unlock()
			if watches != 0 {
				t.Fatalf("watches leaked after refusal: %d, want 0", watches)
			}
		})
	}
	t.Run("Check releases watch", func(t *testing.T) {
		seam := NewOffSession(&usageRecorder{}, exhausted(), nil)
		_ = seam.Check(context.Background(), uuid.New())
		seam.mu.Lock()
		watches := len(seam.watches)
		seam.mu.Unlock()
		if watches != 0 {
			t.Fatalf("watches leaked after Check: %d, want 0", watches)
		}
	})
}

// attemptName tags a test attempt's ctx so namedParking can park its
// allowance read by name.
type attemptName struct{}

func named(name string) context.Context {
	return context.WithValue(context.Background(), attemptName{}, name)
}

// namedParking parks the allowance read of every named attempt until that
// name is released, so a test can order registrations, reads and decisions.
type namedParking struct {
	state   spend.AllowanceState
	parked  chan string
	release map[string]chan struct{}
}

func newNamedParking(state spend.AllowanceState, names ...string) *namedParking {
	p := &namedParking{state: state, parked: make(chan string, len(names)), release: map[string]chan struct{}{}}
	for _, n := range names {
		p.release[n] = make(chan struct{})
	}
	return p
}

func (p *namedParking) AllowanceState(ctx context.Context, _ uuid.UUID) (spend.AllowanceState, error) {
	if n, ok := ctx.Value(attemptName{}).(string); ok {
		p.parked <- n
		<-p.release[n]
	}
	return p.state, nil
}

// beginAsync starts Begin for a named attempt and waits until it is parked in
// its allowance read; the returned channel carries the outcome.
func beginAsync(seam *OffSession, gate *namedParking, tenant uuid.UUID, name string) <-chan beginResult {
	out := make(chan beginResult, 1)
	go func() { c, err := seam.Begin(named(name), tenant, nil); out <- beginResult{c, err} }()
	<-gate.parked
	return out
}

type beginResult struct {
	call *Call
	err  error
}

// admitAndSettleDuring runs the window finding 1 of the S4 review found: A
// registers (unadmitted), then the attempt under test snapshots and reads,
// then A is admitted, spends and closes before that attempt decides. decide
// starts the attempt under test (parked as "B") and returns its outcome once
// released.
func admitAndSettleDuring(t *testing.T, start func(*OffSession, *namedParking, uuid.UUID) func() error) error {
	t.Helper()
	gate := newNamedParking(allowanceAt(1.00, 0.96).state, "A", "B")
	seam := NewOffSession(&usageRecorder{}, gate, nil, WithInFlight(10, 1, 0.05))
	tenant := uuid.New()

	a := beginAsync(seam, gate, tenant, "A")
	finishB := start(seam, gate, tenant)
	close(gate.release["A"])
	ra := <-a
	if ra.err != nil {
		t.Fatalf("A Begin = %v", ra.err)
	}
	if err := ra.call.Close(context.Background()); err != nil {
		t.Fatalf("A Close: %v", err)
	}
	close(gate.release["B"])
	return finishB()
}

// A call admitted and settled while Begin was reading is still counted: B's
// read predates A's ledger row, and A was unadmitted in B's snapshot.
func TestBegin_CallAdmittedAndSettledDuringTheReadIsCounted(t *testing.T) {
	err := admitAndSettleDuring(t, func(seam *OffSession, gate *namedParking, tenant uuid.UUID) func() error {
		b := beginAsync(seam, gate, tenant, "B")
		return func() error { return (<-b).err }
	})
	if !errors.Is(err, ErrAllowanceExhausted) {
		t.Fatalf("B Begin = %v, want ErrAllowanceExhausted (A's spend is in neither B's read nor its pending)", err)
	}
}

// Check counts such a call the same way.
func TestCheck_CallAdmittedAndSettledDuringTheReadIsCounted(t *testing.T) {
	err := admitAndSettleDuring(t, func(seam *OffSession, gate *namedParking, tenant uuid.UUID) func() error {
		b := make(chan error, 1)
		go func() { b <- seam.Check(named("B"), tenant) }()
		<-gate.parked
		return func() error { return <-b }
	})
	if !errors.Is(err, ErrAllowanceExhausted) {
		t.Fatalf("B Check = %v, want ErrAllowanceExhausted (A's spend is in neither B's read nor its pending)", err)
	}
}

// Two attempts that both registered before either was admitted cannot both
// pass near the limit: the one deciding second counts the first as admitted
// now (the original allowance race, pinned deterministically).
func TestBegin_TwoAttemptsRegisteredBeforeEitherAdmittedOnlyOnePasses(t *testing.T) {
	gate := newNamedParking(allowanceAt(1.00, 0.96).state, "A", "B")
	seam := NewOffSession(&usageRecorder{}, gate, nil, WithInFlight(10, 1, 0.05))
	tenant := uuid.New()
	a := beginAsync(seam, gate, tenant, "A")
	b := beginAsync(seam, gate, tenant, "B")
	close(gate.release["A"])
	ra := <-a
	close(gate.release["B"])
	rb := <-b
	if ra.err != nil {
		t.Fatalf("A Begin = %v, want a call", ra.err)
	}
	if !errors.Is(rb.err, ErrAllowanceExhausted) {
		t.Fatalf("B Begin = %v, want ErrAllowanceExhausted", rb.err)
	}
}

// A refused attempt is never handed to concurrent watches: only admitted calls
// count against a parked attempt's allowance decision (ADR-0069).
func TestBegin_RefusedAttemptNotHandedToWatches(t *testing.T) {
	gate := newNamedParking(allowanceAt(1.00, 0.90).state, "B")
	seam := NewOffSession(&usageRecorder{}, gate, nil, WithInFlight(3, 1, 0.05))
	tenant := uuid.New()
	mustBegin(t, seam, AsGuest(context.Background()), tenant) // 0.95
	b := beginAsync(seam, gate, tenant, "B")
	// 2nd guest is refused ErrPaidCallsBusy inside B's window; it must not be
	// handed to B's watch (which would push 0.95 + 0.05 + 0.05 > 1.00).
	if _, err := seam.Begin(AsGuest(context.Background()), tenant, nil); !errors.Is(err, ErrPaidCallsBusy) {
		t.Fatalf("2nd guest Begin = %v, want ErrPaidCallsBusy", err)
	}
	close(gate.release["B"])
	if rb := <-b; rb.err != nil {
		t.Fatalf("B Begin = %v, want nil (refused guest must not count)", rb.err)
	}
}

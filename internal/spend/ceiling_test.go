package spend

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fakeCeilingReader scripts the deployment-wide month sum and the per-Tenant
// platform-key read.
type fakeCeilingReader struct {
	mu       sync.Mutex
	month    float64
	monthErr error
	platform bool
	reads    int
	gotFrom  time.Time
	gotTo    time.Time
}

func (f *fakeCeilingReader) PlatformMonthUsageUSD(_ context.Context, from, to time.Time) (float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	f.gotFrom, f.gotTo = from, to
	return f.month, f.monthErr
}

func (f *fakeCeilingReader) TenantHasPlatformKeySource(context.Context, uuid.UUID) (bool, error) {
	return f.platform, nil
}

func TestAllowanceState_CeilingReachedExhausts(t *testing.T) {
	t.Parallel()
	s := AllowanceState{IncludedUSD: fptr(5), MonthUSD: 1, CeilingUSD: fptr(50), PlatformMonthUSD: 50}
	if !s.CeilingReached() || !s.Exhausted() {
		t.Fatalf("CeilingReached = %v, Exhausted = %v; want both true", s.CeilingReached(), s.Exhausted())
	}
	s.PlatformMonthUSD = 49
	if s.CeilingReached() || s.Exhausted() {
		t.Fatalf("below the ceiling: CeilingReached = %v, Exhausted = %v; want both false", s.CeilingReached(), s.Exhausted())
	}
}

func TestAllowanceState_RemainingUSD_IsMinOfBoth(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		state AllowanceState
		want  *float64
		tight bool
	}{
		{"allowance tighter", AllowanceState{IncludedUSD: fptr(5), MonthUSD: 4, CeilingUSD: fptr(50), PlatformMonthUSD: 10}, fptr(1), false},
		{"ceiling tighter", AllowanceState{IncludedUSD: fptr(5), MonthUSD: 0, CeilingUSD: fptr(50), PlatformMonthUSD: 48}, fptr(2), true},
		{"ceiling only", AllowanceState{CeilingUSD: fptr(50), PlatformMonthUSD: 20}, fptr(30), true},
		{"neither", AllowanceState{MonthUSD: 9}, nil, false},
		{"ceiling over floors at zero", AllowanceState{CeilingUSD: fptr(50), PlatformMonthUSD: 70}, fptr(0), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := c.state.RemainingUSD()
			if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
				t.Fatalf("RemainingUSD = %v, want %v", got, c.want)
			}
			if c.state.CeilingTighter() != c.tight {
				t.Fatalf("CeilingTighter = %v, want %v", c.state.CeilingTighter(), c.tight)
			}
		})
	}
}

// A Tenant on a platform-key Plan without an allowance is still bound by the
// ceiling: it spends the operator's keys.
func TestPlanAllowance_CeilingBindsPlatformKeyTenantWithoutAllowance(t *testing.T) {
	t.Parallel()
	cr := &fakeCeilingReader{month: 12, platform: true}
	p := PlanAllowance{Reader: &fakeAllowanceReader{}, Ceiling: &Ceiling{USD: 50, Reader: cr}}
	state, err := p.AllowanceState(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("AllowanceState: %v", err)
	}
	if state.CeilingUSD == nil || *state.CeilingUSD != 50 || state.PlatformMonthUSD != 12 {
		t.Fatalf("state = %+v, want the ceiling bound at 50 with 12 spent", state)
	}
}

// An allowance-carrying Tenant is bound without the key-source read.
func TestPlanAllowance_CeilingBindsAllowanceTenant(t *testing.T) {
	t.Parallel()
	cr := &fakeCeilingReader{month: 50}
	p := PlanAllowance{Reader: &fakeAllowanceReader{included: fptr(5)}, Ceiling: &Ceiling{USD: 50, Reader: cr}}
	state, err := p.AllowanceState(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("AllowanceState: %v", err)
	}
	if !state.CeilingReached() {
		t.Fatalf("state = %+v, want the ceiling reached", state)
	}
}

func TestPlanAllowance_BYOKIgnoresCeiling(t *testing.T) {
	t.Parallel()
	cr := &fakeCeilingReader{month: 500}
	p := PlanAllowance{Reader: &fakeAllowanceReader{}, Ceiling: &Ceiling{USD: 50, Reader: cr}}
	state, err := p.AllowanceState(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("AllowanceState: %v", err)
	}
	if state.CeilingUSD != nil || state.Exhausted() {
		t.Fatalf("state = %+v, want no bound for a BYOK Tenant", state)
	}
	if cr.reads != 0 {
		t.Errorf("ceiling sum read %d times for a BYOK Tenant, want 0", cr.reads)
	}
}

func TestPlanAllowance_CeilingReadErrorFailsClosed(t *testing.T) {
	t.Parallel()
	boom := errors.New("db down")
	cr := &fakeCeilingReader{monthErr: boom}
	p := PlanAllowance{Reader: &fakeAllowanceReader{included: fptr(5)}, Ceiling: &Ceiling{USD: 50, Reader: cr}}
	if _, err := p.AllowanceState(context.Background(), uuid.New()); !errors.Is(err, boom) {
		t.Fatalf("AllowanceState = %v, want the read error", err)
	}
}

// The month sum is read once per 10 s, over the current UTC month.
func TestCeiling_CachesFor10s(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	cr := &fakeCeilingReader{month: 7}
	c := &Ceiling{USD: 50, Reader: cr, Now: func() time.Time { return now }}
	for range 3 {
		got, err := c.MonthUSD(context.Background())
		if err != nil || got != 7 {
			t.Fatalf("MonthUSD = %v, %v; want 7", got, err)
		}
	}
	if cr.reads != 1 {
		t.Fatalf("reads = %d within 10 s, want 1", cr.reads)
	}
	if want := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC); !cr.gotFrom.Equal(want) || !cr.gotTo.Equal(want.AddDate(0, 1, 0)) {
		t.Errorf("window = [%v, %v), want December", cr.gotFrom, cr.gotTo)
	}
	now = now.Add(11 * time.Second)
	cr.month = 9
	if got, _ := c.MonthUSD(context.Background()); got != 9 || cr.reads != 2 {
		t.Fatalf("after 11 s: MonthUSD = %v, reads = %d; want 9 and 2", got, cr.reads)
	}
}

// The cache never carries last month's sum across midnight UTC on the 1st:
// a new month is a fresh read, even inside the 10 s.
func TestCeiling_NewMonthReadsAfresh(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 30, 23, 59, 58, 0, time.UTC)
	cr := &fakeCeilingReader{month: 49}
	c := &Ceiling{USD: 50, Reader: cr, Now: func() time.Time { return now }}
	if _, err := c.MonthUSD(context.Background()); err != nil {
		t.Fatalf("MonthUSD: %v", err)
	}
	now = now.Add(4 * time.Second) // 1 December, 00:00:02
	cr.month = 0
	if got, _ := c.MonthUSD(context.Background()); got != 0 || cr.reads != 2 {
		t.Fatalf("in the new month: MonthUSD = %v, reads = %d; want 0 and 2", got, cr.reads)
	}
}

type fakeCeilingMetrics struct {
	refused atomic.Int64
}

func (m *fakeCeilingMetrics) PlatformCeilingRefused() { m.refused.Add(1) }

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestCeiling_RecordRefusal_OncePerMonthAndRollover (#780):
//   - logs ONE ERROR line per UTC month per process, naming month sum and ceiling,
//     never a Tenant name;
//   - increments the counter on every refusal;
//   - logs again when the UTC month rolls over;
//   - AllowanceState itself never logs or increments the refusal counter.
func TestCeiling_RecordRefusal_OncePerMonthAndRollover(t *testing.T) {
	t.Parallel()
	var buf syncBuffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	metrics := &fakeCeilingMetrics{}
	var mu sync.Mutex
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	cr := &fakeCeilingReader{month: 52.34, platform: true}
	c := &Ceiling{
		USD:     50,
		Reader:  cr,
		Log:     log,
		Metrics: metrics,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
	}

	// Reading AllowanceState (e.g. usage card) must NOT emit a refusal log or count.
	p := PlanAllowance{Reader: &fakeAllowanceReader{included: fptr(5)}, Ceiling: c, Now: c.Now}
	if _, err := p.AllowanceState(context.Background(), uuid.New()); err != nil {
		t.Fatalf("AllowanceState: %v", err)
	}
	if got := metrics.refused.Load(); got != 0 || buf.String() != "" {
		t.Fatalf("AllowanceState emitted refused=%d log=%q; want 0 and empty", got, buf.String())
	}

	// Concurrent refusals in the same month: exactly one ERROR line, every call counted.
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.RecordCeilingRefusal(52.34)
		}()
	}
	wg.Wait()

	if got := metrics.refused.Load(); got != 10 {
		t.Fatalf("refused metric = %d, want 10", got)
	}
	lines := nonEmptyLines(buf.String())
	if len(lines) != 1 {
		t.Fatalf("got %d log lines in same month, want 1:\n%s", len(lines), buf.String())
	}
	line := lines[0]
	for _, want := range []string{`"level":"ERROR"`, `"month":"2026-12"`, `"month_usd":52.34`, `"ceiling_usd":50`} {
		if !strings.Contains(line, want) {
			t.Errorf("ERROR line missing %s: %s", want, line)
		}
	}
	if strings.Contains(strings.ToLower(line), "tenant") {
		t.Errorf("ERROR line must never mention a tenant: %s", line)
	}

	// Month rollover: logs one fresh ERROR line in the new month.
	mu.Lock()
	now = time.Date(2027, 1, 1, 0, 0, 5, 0, time.UTC)
	mu.Unlock()
	p.RecordCeilingRefusal(50.10)
	p.RecordCeilingRefusal(51.00)

	if got := metrics.refused.Load(); got != 12 {
		t.Fatalf("refused metric after rollover = %d, want 12", got)
	}
	lines = nonEmptyLines(buf.String())
	if len(lines) != 2 {
		t.Fatalf("got %d log lines after rollover, want 2:\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[1], `"month":"2027-01"`) || !strings.Contains(lines[1], `"month_usd":50.1`) {
		t.Errorf("rollover ERROR line = %s; want 2027-01 and month_usd 50.1", lines[1])
	}
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

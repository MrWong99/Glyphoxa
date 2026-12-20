package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// This file is THE seam for off-session paid provider calls (#658, ADR-0054
// amendment 2026-11-20): every model call made outside a live Voice Session —
// a recap, an assist draft, a generated map or portrait, a Highlight image or
// sound, a voice preview, a planning chat exchange — opens an [OffSession]
// call. Opening it is the only way to get a priced recorder off-session, and
// it always does three things together, so a new feature cannot do one and
// forget the others:
//
//  1. checks the Tenant's monthly plan allowance BEFORE anything is spent and
//     refuses with [ErrAllowanceExhausted];
//  2. tees a [Ledger] so the call's usage reaches usage_ledger, flushed when
//     the call closes — on failure paths too;
//  3. prices the usage on a caps-free meter for the call site's attribution
//     log line.
//
// The live Voice Session is NOT a client: session.Manager owns its own meter,
// hard cap and periodically flushed ledger (ADR-0046, ADR-0054).

// ErrAllowanceExhausted is returned when a Tenant's monthly plan allowance
// (ADR-0055 gate (b)) is spent: the paid call is refused BEFORE any provider
// request. The RPC tier maps it to one localizable refusal; a background job
// skips its paid step.
var ErrAllowanceExhausted = errors.New("billing: this month's included usage is exhausted")

// ErrPaidCallsBusy is returned by [OffSession.Begin] when the Tenant already
// has its maximum of paid calls in flight (#685). It is NOT an exhausted
// allowance and does not wrap [ErrAllowanceExhausted]: it is retryable once a
// running call finishes. The RPC tier maps it to `paid_calls_busy`; a
// background job treats it as an ordinary retryable failure.
var ErrPaidCallsBusy = errors.New("billing: too many paid calls in flight for this tenant")

// offSessionFlushTimeout bounds the ledger flush at the end of a call. The
// flush runs detached from the call's context: a client that hung up, or a
// request that timed out, still used what it used.
const offSessionFlushTimeout = 10 * time.Second

// AllowanceChecker is the ADR-0055 monthly allowance read;
// [spend.PlanAllowance] satisfies it.
type AllowanceChecker interface {
	AllowanceState(ctx context.Context, tenantID uuid.UUID) (spend.AllowanceState, error)
}

// UsageWriter persists ledger rows; *storage.Store satisfies it.
type UsageWriter interface {
	AddUsage(ctx context.Context, rows []storage.UsageRow) error
}

// OffSession opens metered off-session calls. Build ONE per process at the
// composition root and hand it to every engine that spends provider money
// outside a live session. Safe for concurrent use.
type OffSession struct {
	usage     UsageWriter
	allowance AllowanceChecker
	log       *slog.Logger

	// In-flight reservations (reserve-then-settle, #685): every open call of a
	// gated Tenant is registered here until it closes, so concurrent callers
	// see each other's spend before any of it reaches the ledger.
	maxInFlight int
	guestMax    int
	reserveUSD  float64
	now         func() time.Time

	mu   sync.Mutex
	open map[uuid.UUID]map[*Call]reservation
	// watches are the Tenant's attempts (Begin or Check) between their
	// snapshot and their decision: an admitted call that closes in that window
	// is handed to each, so it counts even when it was unadmitted (or not yet
	// registered) at the snapshot and its ledger row postdates the read.
	watches map[uuid.UUID]map[*watch]struct{}
}

// watch collects the admitted calls of its Tenant that settled since the
// attempt's snapshot.
type watch struct {
	settled map[*Call]reservation
}

// reservation is one open call's claim on its Tenant's remaining allowance.
// It holds a slot and counts against the allowance only once admitted: an
// attempt still reading the allowance (and maybe about to be refused) takes
// nothing from anyone else.
type reservation struct {
	at         time.Time
	guest      bool
	background bool
	admitted   bool
}

// Reserve-then-settle defaults (#685): at most three paid calls of one Tenant
// in flight, at most one of them a Campaign Guest's (so the GM always keeps
// two), and every open call counts at least five cents against the allowance
// until its real usage is flushed.
const (
	defaultMaxInFlight = 3
	defaultGuestMax    = 1
	defaultReserveUSD  = 0.05
	// staleReservation drops a reservation whose call was never closed.
	staleReservation = 10 * time.Minute
)

// OffSessionOption tunes an [OffSession].
type OffSessionOption func(*OffSession)

// WithInFlight sets the per-Tenant in-flight cap, the share of it Campaign
// Guests may hold together, and the minimum each open call reserves against
// the allowance. They apply only when the allowance gate is wired.
func WithInFlight(maxCalls, guestMax int, reserveUSD float64) OffSessionOption {
	return func(o *OffSession) {
		o.maxInFlight, o.guestMax, o.reserveUSD = maxCalls, guestMax, reserveUSD
	}
}

// NewOffSession builds the seam. usage receives every call's ledger rows and
// must not be nil (a wiring bug: it panics here, not at the first paid call).
// allowance is the plan-allowance gate: nil means no gate, which is the
// `allowlist` Admission Mode posture (self-hosts have no plans); `open` mode
// wires [spend.PlanAllowance]. A Tenant whose plan carries no allowance (every
// BYOK plan: it pays its own provider) is never refused either way, exactly
// like session start. log receives flush failures and the unknown-price
// warning (nil discards).
func NewOffSession(usage UsageWriter, allowance AllowanceChecker, log *slog.Logger, opts ...OffSessionOption) *OffSession {
	if usage == nil {
		panic("billing: NewOffSession: nil usage writer")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	o := &OffSession{
		usage:       usage,
		allowance:   allowance,
		log:         log,
		maxInFlight: defaultMaxInFlight,
		guestMax:    defaultGuestMax,
		reserveUSD:  defaultReserveUSD,
		now:         time.Now,
		open:        map[uuid.UUID]map[*Call]reservation{},
		watches:     map[uuid.UUID]map[*watch]struct{}{},
	}
	for _, opt := range opts {
		opt(o)
	}
	return o
}

// Allowance is the allowance gate this seam was built with (nil = no gate),
// so the process's other readers of the monthly allowance — the session
// start, the usage card — share the one instance and its Platform Spend
// Ceiling cache (#685).
func (o *OffSession) Allowance() AllowanceChecker { return o.allowance }

// Check reports whether the Tenant may start a paid off-session call now:
// nil, or [ErrAllowanceExhausted] (wrapping [spend.ErrPlatformCeiling] when the
// deployment's Platform Spend Ceiling is the bound that is reached). It counts
// the Tenant's open calls' reservations like [OffSession.Begin], without
// registering one. A read error fails CLOSED (the session-start precedent):
// when the gate cannot be evaluated the call must not silently spend platform
// money.
//
// [OffSession.Begin] already runs the gate. Call Check directly only where a
// request SCHEDULES paid work it does not run itself (an RPC that enqueues a
// generation job), so the refusal reaches the person who asked.
func (o *OffSession) Check(ctx context.Context, tenantID uuid.UUID) error {
	if o.allowance == nil {
		return nil
	}
	// Snapshot and watch BEFORE the read, like Begin: a call that settles in
	// between is then in the snapshot or the watch (and maybe the read too:
	// counted twice is the fail-closed side), never in neither.
	o.mu.Lock()
	before := o.snapshotLocked(tenantID)
	w := o.watchLocked(tenantID)
	o.mu.Unlock()
	defer o.unwatch(tenantID, w)
	state, err := o.allowance.AllowanceState(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("billing: allowance check: %w", err)
	}
	o.mu.Lock()
	admitted := o.admittedLocked(tenantID, before, w, nil)
	o.mu.Unlock()
	err = o.gate(state, o.pending(admitted))
	o.reportCeilingRefusal(err, state)
	return err
}

// Begin opens one paid off-session call for the Tenant, BEFORE the provider
// request. base is the production recorder the call's usage should also reach
// (nil discards).
//
// With the allowance gate wired, Begin reserves (#685, reserve-then-settle):
// the call is registered BEFORE the allowance read and admitted or refused
// after it under one lock, so concurrent callers see each other; every other
// ADMITTED open call of the Tenant counts against the allowance at
// max(reserve, its running estimate) until it closes, while attempts still
// reading hold neither money nor a slot. A Tenant
// bound by an allowance or the Platform Spend Ceiling also has at most
// maxInFlight calls open ([ErrPaidCallsBusy] past that); calls under
// [Background] are exempt from that count but still reserve, and Campaign
// Guests ([AsGuest]) together hold at most guestMax of the slots.
//
// The caller records usage on [Call.Recorder] and MUST close the call —
// `defer call.Close(ctx)` right after Begin — or the usage never reaches the
// ledger and the reservation is held until it goes stale.
func (o *OffSession) Begin(ctx context.Context, tenantID uuid.UUID, base observe.StageRecorder) (*Call, error) {
	if base == nil {
		base = observe.Discard{}
	}
	meter := spend.NewMeter(spend.Caps{}, o.log, nil, nil)
	ledger := NewLedger(tenantID, nil)
	call := &Call{
		seam:     o,
		tenantID: tenantID,
		meter:    meter,
		ledger:   ledger,
		rec:      observe.TeeUsage(observe.TeeUsage(base, meter), ledger),
	}
	if o.allowance == nil {
		return call, nil
	}

	res := reservation{at: o.now(), guest: isGuest(ctx), background: isBackground(ctx)}
	before, w := o.register(tenantID, call, res)
	defer o.unwatch(tenantID, w)
	state, err := o.allowance.AllowanceState(ctx, tenantID)
	if err != nil {
		o.unregister(tenantID, call)
		return nil, fmt.Errorf("billing: allowance check: %w", err)
	}
	if err := o.admit(tenantID, call, res, before, w, state); err != nil {
		o.reportCeilingRefusal(err, state)
		return nil, err
	}
	return call, nil
}

// admit decides a registered attempt under the lock, so admissions are
// serialised and the slot cap is exact: it either marks the call admitted or
// unregisters it and returns the refusal. Only admitted calls take a slot;
// what is pending against the allowance is the admitted calls of the
// pre-read snapshot, every call admitted now, and every admitted call that
// settled since the snapshot (one that settled may also be in the read:
// counted twice is the fail-closed side).
func (o *OffSession) admit(tenantID uuid.UUID, call *Call, res reservation, before map[*Call]reservation, w *watch, state spend.AllowanceState) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if state.IncludedUSD != nil || state.CeilingUSD != nil { // else nothing bounds this Tenant (BYOK pays itself)
		if err := o.decideLocked(tenantID, call, res, before, w, state); err != nil {
			o.unregisterLocked(tenantID, call)
			return err
		}
	}
	res.admitted = true
	if o.open[tenantID] == nil {
		o.open[tenantID] = map[*Call]reservation{}
	}
	o.open[tenantID][call] = res
	return nil
}

// decideLocked applies the slot rule and the allowance gate to one attempt.
func (o *OffSession) decideLocked(tenantID uuid.UUID, call *Call, res reservation, before map[*Call]reservation, w *watch, state spend.AllowanceState) error {
	if !res.background {
		var open, guests int
		for c, r := range o.snapshotLocked(tenantID) {
			if c == call || !r.admitted || r.background {
				continue
			}
			open++
			if r.guest {
				guests++
			}
		}
		if open+1 > o.maxInFlight || (res.guest && guests+1 > o.guestMax) {
			return ErrPaidCallsBusy
		}
	}
	return o.gate(state, o.pending(o.admittedLocked(tenantID, before, w, call)))
}

// admittedLocked is the set of the Tenant's calls that count against the
// allowance for a decision whose read followed the snapshot before: those
// admitted in it, those that settled since (w), plus those admitted now. self
// is left out.
func (o *OffSession) admittedLocked(tenantID uuid.UUID, before map[*Call]reservation, w *watch, self *Call) map[*Call]reservation {
	out := make(map[*Call]reservation, len(before)+len(w.settled))
	for c, r := range before {
		if r.admitted && c != self {
			out[c] = r
		}
	}
	for c, r := range w.settled {
		out[c] = r
	}
	for c, r := range o.snapshotLocked(tenantID) {
		if r.admitted && c != self {
			out[c] = r
		}
	}
	return out
}

// register records call as open and returns a snapshot of the Tenant's OTHER
// open calls plus a watch for those that settle before the decision. Stale
// reservations are dropped first. The caller must unwatch.
func (o *OffSession) register(tenantID uuid.UUID, call *Call, res reservation) (map[*Call]reservation, *watch) {
	o.mu.Lock()
	defer o.mu.Unlock()
	calls := o.snapshotLocked(tenantID)
	if o.open[tenantID] == nil {
		o.open[tenantID] = map[*Call]reservation{}
	}
	o.open[tenantID][call] = res
	return calls, o.watchLocked(tenantID)
}

// watchLocked starts collecting the Tenant's admitted calls that settle from
// now on.
func (o *OffSession) watchLocked(tenantID uuid.UUID) *watch {
	w := &watch{settled: map[*Call]reservation{}}
	if o.watches[tenantID] == nil {
		o.watches[tenantID] = map[*watch]struct{}{}
	}
	o.watches[tenantID][w] = struct{}{}
	return w
}

func (o *OffSession) unwatch(tenantID uuid.UUID, w *watch) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.watches[tenantID], w)
	if len(o.watches[tenantID]) == 0 {
		delete(o.watches, tenantID)
	}
}

// snapshotLocked prunes the Tenant's stale reservations and copies the rest.
func (o *OffSession) snapshotLocked(tenantID uuid.UUID) map[*Call]reservation {
	cutoff := o.now().Add(-staleReservation)
	out := make(map[*Call]reservation, len(o.open[tenantID]))
	for c, r := range o.open[tenantID] {
		if r.at.Before(cutoff) {
			delete(o.open[tenantID], c)
			continue
		}
		out[c] = r
	}
	return out
}

// InFlight is how many paid calls the Tenant has open right now (background
// ones included; stale ones are not). A call site that returns without
// closing its call shows up here: the leak that would hold the Tenant's slot
// and reservation until it goes stale.
func (o *OffSession) InFlight(tenantID uuid.UUID) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.snapshotLocked(tenantID))
}

func (o *OffSession) unregister(tenantID uuid.UUID, call *Call) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.unregisterLocked(tenantID, call)
}

func (o *OffSession) unregisterLocked(tenantID uuid.UUID, call *Call) {
	if r, ok := o.open[tenantID][call]; ok && r.admitted {
		for w := range o.watches[tenantID] {
			w.settled[call] = r
		}
	}
	delete(o.open[tenantID], call)
	if len(o.open[tenantID]) == 0 {
		delete(o.open, tenantID)
	}
}

// pending is what the open calls still hold against the allowance: each at
// least the reserve, more once its running estimate passes it.
func (o *OffSession) pending(calls map[*Call]reservation) float64 {
	var sum float64
	for c := range calls {
		sum += max(o.reserveUSD, c.EstimatedUSD())
	}
	return sum
}

// ceilingRefusalReporter is optionally implemented by AllowanceChecker
// (spend.PlanAllowance) to log once per month and count ceiling refusals (#780).
type ceilingRefusalReporter interface {
	RecordCeilingRefusal(monthUSD float64)
}

func (o *OffSession) reportCeilingRefusal(err error, state spend.AllowanceState) {
	if errors.Is(err, spend.ErrPlatformCeiling) {
		if r, ok := o.allowance.(ceilingRefusalReporter); ok {
			r.RecordCeilingRefusal(state.PlatformMonthUSD)
		}
	}
}

// gate refuses when the settled month plus what is in flight reaches the
// allowance or the Platform Spend Ceiling.
func (o *OffSession) gate(state spend.AllowanceState, pending float64) error {
	if state.IncludedUSD != nil && state.MonthUSD+pending >= *state.IncludedUSD {
		return ErrAllowanceExhausted
	}
	if state.CeilingUSD != nil && state.PlatformMonthUSD+pending >= *state.CeilingUSD {
		return fmt.Errorf("%w: %w", ErrAllowanceExhausted, spend.ErrPlatformCeiling)
	}
	return nil
}

// Call is one open off-session paid call: a recorder to meter on, a running
// estimate for the attribution log line, and the flush that lands the usage.
type Call struct {
	seam     *OffSession
	tenantID uuid.UUID
	meter    *spend.Meter
	ledger   *Ledger
	rec      observe.StageRecorder

	mu       sync.Mutex
	soundUSD float64

	release sync.Once
}

// Recorder is the recorder to hand the provider call: it forwards to the
// production recorder AND to this call's meter and ledger.
func (c *Call) Recorder() observe.StageRecorder { return c.rec }

// Sound records one sound generation (sting or music). It is not part of
// [observe.UsageSink] — there is no pipeline capture point for it — so it
// has its own entry here; see [Ledger.SoundGeneration] for the row it writes.
func (c *Call) Sound(provider observe.Provider, model string, d time.Duration, characterCost int64) {
	c.ledger.SoundGeneration(provider, model, d, characterCost)
	c.mu.Lock()
	c.soundUSD += spend.EstimateSoundUSD(provider, model, d)
	c.mu.Unlock()
}

// EstimatedUSD is the call's running price estimate (ADR-0046: an estimate,
// never a billed amount) for the call site's attribution log line.
func (c *Call) EstimatedUSD() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.meter.Status().EstimatedUSD + c.soundUSD
}

// Close flushes the call's usage to the Usage Ledger. Run it on EVERY path
// out once the provider may have been reached: usage accrued before a failure
// was still billed. It is detached from ctx's cancellation and bounded by its
// own timeout, and it is safe to call more than once (a drained ledger
// flushes nothing).
//
// A failed write is retried once, which is safe by construction:
// [Ledger.Flush] only keeps a batch that provably did not commit, and drops
// one whose commit outcome is unknown ([storage.ErrCommitOutcomeUnknown])
// rather than risk counting it twice. Whatever is still unwritten after that
// is lost with the call; the failure is logged here and returned for callers
// that report it.
func (c *Call) Close(ctx context.Context) error {
	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), offSessionFlushTimeout)
	defer cancel()
	err := c.ledger.Flush(flushCtx, c.seam.usage.AddUsage)
	if err != nil && !errors.Is(err, storage.ErrCommitOutcomeUnknown) {
		err = c.ledger.Flush(flushCtx, c.seam.usage.AddUsage)
	}
	if err != nil {
		c.seam.log.Error("billing: off-session usage ledger flush failed; usage estimate lost",
			"tenant_id", c.tenantID, "err", err)
	}
	// Settle: the reservation is released only AFTER the flush, so a
	// concurrent caller never sees neither the reservation nor the ledger row.
	c.release.Do(func() { c.seam.unregister(c.tenantID, c) })
	return err
}

type ctxMarker int

const (
	backgroundMarker ctxMarker = iota
	guestMarker
)

// Background marks ctx as a background job's (#685): its paid calls are exempt
// from the per-Tenant in-flight cap (the job runner bounds its own
// concurrency, and a job refused for a busy Tenant would only burn an attempt)
// but still reserve against the allowance. Set once where job handlers are
// registered, not per call site.
func Background(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundMarker, true)
}

// AsGuest marks ctx as a Campaign Guest's request (#685): all guests of one
// Tenant together hold at most the guest share of its in-flight paid calls,
// so a guest cannot starve the GM. Set by the RPC tier, which knows the
// actor; billing itself never imports auth.
func AsGuest(ctx context.Context) context.Context {
	return context.WithValue(ctx, guestMarker, true)
}

func isBackground(ctx context.Context) bool { v, _ := ctx.Value(backgroundMarker).(bool); return v }

func isGuest(ctx context.Context) bool { v, _ := ctx.Value(guestMarker).(bool); return v }

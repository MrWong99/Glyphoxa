// Package safego provides shared panic recovery for per-session, per-call,
// per-lane, and per-turn voice goroutines (#828).
//
// With web.maxVoiceSessions > 1 on a shared process, an unrecovered panic in
// any voice, wirenpc, session, planvoice, or presence goroutine crashes the
// entire pod and terminates every Tenant's live Voice Session and Planning Call.
//
// Callers attach a per-session or per-call [Scope] to its context via
// [WithScope] and guard spawned goroutines with [Go], [GoWait], [Recover],
// [Call], or [HandlePanic]. On panic, recovery:
//
//  1. Logs the panic value and full stack trace at ERROR, together with any
//     correlation attributes carried by the Scope.
//  2. Increments the panic counter ([Scope.CountPanic], falling back to the
//     process-wide recorder installed via [SetDefaultRecorder] — driving
//     glyphoxa_voice_panics_total{component}).
//  3. Calls [Scope.OnPanic] (if set) to trigger clean teardown of ONLY the
//     affected session or call, leaving sibling sessions untouched.
package safego

import (
	"context"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
)

// Component is the closed, bounded label set for glyphoxa_voice_panics_total
// (ADR-0032 §2.1). Tenant, guild, and session identifiers are never labels.
type Component string

const (
	ComponentSession      Component = "session"
	ComponentPlanningCall Component = "planning_call"
	ComponentWireNPC      Component = "wirenpc"
	ComponentOrchestrator Component = "orchestrator"
	ComponentWire         Component = "wire"
	ComponentTransport    Component = "transport"
	ComponentAgent        Component = "agent"
	ComponentProvider     Component = "provider"
	ComponentPresence     Component = "presence"
)

// KnownComponents returns every bounded [Component] label value. Used by
// internal/observe to clamp any unexpected value to "other".
func KnownComponents() []Component {
	return []Component{
		ComponentSession,
		ComponentPlanningCall,
		ComponentWireNPC,
		ComponentOrchestrator,
		ComponentWire,
		ComponentTransport,
		ComponentAgent,
		ComponentProvider,
		ComponentPresence,
	}
}

// Recorder is the narrow metric interface satisfied by observe.PrometheusRecorder
// so callers can extract a per-scope panic counter from an existing metrics sink
// without adding a method to every voice.MetricsRecorder test fake.
type Recorder interface {
	VoicePanic(component Component)
}

// CounterFrom returns a panic-counting closure if sink implements [Recorder],
// else nil (causing scopes to fall back to the process-wide default recorder).
func CounterFrom(sink any) func(Component) {
	if r, ok := sink.(Recorder); ok && r != nil {
		return r.VoicePanic
	}
	return nil
}

// Scope carries observability and teardown hooks for one isolated voice
// boundary (a Voice Session, a Planning Call, a presence registry, etc.).
// Installed on a context via [WithScope]; child contexts inherit it.
type Scope struct {
	// Logger receives ERROR logs containing the panic value, stack trace, and
	// Attrs. Nil falls back to slog.Default().
	Logger *slog.Logger
	// CountPanic increments the panic counter for component. Nil falls back to
	// the process-wide default recorder set via [SetDefaultRecorder].
	CountPanic func(component Component)
	// OnPanic triggers clean teardown of ONLY the affected session/call. It must
	// not block and must be safe to call concurrently (multiple goroutines inside
	// one failing session may panic while unwinding). Nil logs and meters only.
	OnPanic func(component Component, val any, stack []byte)
	// Attrs are extra correlation fields (e.g. voice_session, planning_call,
	// tenant, guild) included on every panic ERROR log in this scope.
	Attrs []slog.Attr
}

type scopeKey struct{}

var defaultRecorder atomic.Pointer[func(Component)]

// SetDefaultRecorder installs the process-wide fallback panic counter used when
// a context carries no [Scope.CountPanic]. Call once at process boot
// (cmd/glyphoxa/main.go) to wire observe.PrometheusRecorder. Passing nil clears
// the default recorder.
func SetDefaultRecorder(fn func(Component)) {
	if fn == nil {
		defaultRecorder.Store(nil)
		return
	}
	defaultRecorder.Store(&fn)
}

// WithScope attaches scope to ctx, returning a derived context. A nil ctx is
// treated as context.Background().
func WithScope(ctx context.Context, scope Scope) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	cp := scope
	if len(scope.Attrs) > 0 {
		cp.Attrs = slices.Clone(scope.Attrs)
	}
	return context.WithValue(ctx, scopeKey{}, &cp)
}

// ScopeFrom returns the [Scope] carried by ctx, or nil if none is attached.
func ScopeFrom(ctx context.Context) *Scope {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(scopeKey{}).(*Scope)
	return s
}

// WithLogger returns a context that inherits any existing [Scope] on ctx
// (preserving CountPanic, OnPanic, and Attrs) while ensuring Logger is set
// when log is non-nil and appending any extra correlation attrs.
func WithLogger(ctx context.Context, log *slog.Logger, attrs ...slog.Attr) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	var merged Scope
	if cur := ScopeFrom(ctx); cur != nil {
		merged = *cur
		merged.Attrs = slices.Clone(cur.Attrs)
	}
	if log != nil {
		merged.Logger = log
	}
	if len(attrs) > 0 {
		merged.Attrs = append(merged.Attrs, attrs...)
	}
	return context.WithValue(ctx, scopeKey{}, &merged)
}

// WithFallbackOnPanic returns a context that inherits any existing [Scope] on
// ctx; if the parent carries no OnPanic teardown callback, onPanic is installed
// as the fallback. countPanic is likewise installed only when the parent has no
// CountPanic. Logger (if non-nil and parent has none) and attrs are merged in.
//
// This allows inner layers like wirenpc to guarantee clean teardown when run
// standalone (outside session.Manager) while deferring to session.Manager's
// full session/call teardown when hosted inside it.
func WithFallbackOnPanic(ctx context.Context, log *slog.Logger, countPanic func(Component), onPanic func(Component, any, []byte), attrs ...slog.Attr) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	var merged Scope
	if cur := ScopeFrom(ctx); cur != nil {
		merged = *cur
		merged.Attrs = slices.Clone(cur.Attrs)
	}
	if merged.Logger == nil && log != nil {
		merged.Logger = log
	}
	if merged.CountPanic == nil && countPanic != nil {
		merged.CountPanic = countPanic
	}
	if merged.OnPanic == nil && onPanic != nil {
		merged.OnPanic = onPanic
	}
	if len(attrs) > 0 {
		merged.Attrs = append(merged.Attrs, attrs...)
	}
	return context.WithValue(ctx, scopeKey{}, &merged)
}

// Go spawns fn on a new goroutine protected by [Recover].
func Go(ctx context.Context, component Component, fn func()) {
	go func() {
		defer Recover(ctx, component)
		fn()
	}()
}

// GoWait increments wg and spawns fn on a new goroutine whose panic recovery
// runs BEFORE wg.Done(), guaranteeing happens-before visibility of logs,
// metric increments, and OnPanic teardown once wg.Wait() returns.
func GoWait(ctx context.Context, wg *sync.WaitGroup, component Component, fn func()) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer Recover(ctx, component)
		fn()
	}()
}

// Call runs fn synchronously, recovering any panic via [HandlePanic] and
// reporting whether fn panicked.
func Call(ctx context.Context, component Component, fn func()) (panicked bool) {
	defer func() {
		if val := recover(); val != nil {
			panicked = true
			HandlePanic(ctx, component, val)
		}
	}()
	fn()
	return false
}

// Recover must be called directly via defer (`defer safego.Recover(ctx, comp)`).
// If the enclosing goroutine is panicking, it recovers the value, logs it with
// a stack trace at ERROR, increments the panic counter, and invokes any
// scope-bound OnPanic teardown callback.
func Recover(ctx context.Context, component Component) {
	if val := recover(); val != nil {
		HandlePanic(ctx, component, val)
	}
}

// HandlePanic records a panic value already obtained from recover() inside a
// caller's defer, logs value + stack at ERROR, increments the panic counter,
// and triggers any scope-bound OnPanic teardown callback.
func HandlePanic(ctx context.Context, component Component, val any) {
	stack := recordPanic(ctx, component, val)
	scope := ScopeFrom(ctx)
	if scope == nil || scope.OnPanic == nil {
		return
	}
	invokeOnPanic(ctx, scope, component, val, stack)
}

// RecordPanicOnly logs the panic value + stack at ERROR and increments the
// panic counter WITHOUT invoking Scope.OnPanic. Use only when the caller
// intentionally degrades gracefully in-place rather than tearing down the
// session (e.g. Segmenter.newLaneVAD falling back to the default lane).
func RecordPanicOnly(ctx context.Context, component Component, val any) {
	_ = recordPanic(ctx, component, val)
}

func recordPanic(ctx context.Context, component Component, val any) []byte {
	stack := debug.Stack()
	scope := ScopeFrom(ctx)

	var log *slog.Logger
	var extra []slog.Attr
	var count func(Component)
	if scope != nil {
		log = scope.Logger
		extra = scope.Attrs
		count = scope.CountPanic
	}
	if log == nil {
		log = slog.Default()
	}
	if count == nil {
		if ptr := defaultRecorder.Load(); ptr != nil {
			count = *ptr
		}
	}

	if count != nil {
		// Guard the counter itself so a broken test hook can never re-panic.
		func() {
			defer func() { _ = recover() }()
			count(component)
		}()
	}

	attrs := make([]slog.Attr, 0, 3+len(extra))
	attrs = append(attrs,
		slog.String("component", string(component)),
		slog.Any("panic", val),
		slog.String("stack", string(stack)),
	)
	attrs = append(attrs, extra...)
	log.LogAttrs(context.Background(), slog.LevelError, "voice goroutine panicked; recovered", attrs...)

	return stack
}

func invokeOnPanic(_ context.Context, scope *Scope, component Component, val any, stack []byte) {
	defer func() {
		if p2 := recover(); p2 != nil {
			log := scope.Logger
			if log == nil {
				log = slog.Default()
			}
			log.Error("voice panic teardown callback panicked",
				"component", string(component),
				"panic", p2,
				"stack", string(debug.Stack()),
			)
		}
	}()
	scope.OnPanic(component, val, stack)
}

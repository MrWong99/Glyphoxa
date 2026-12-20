// Package audit is the Audit Trail recorder (ADR-0068): it turns "someone
// changed something" into one durable audit_event row plus one structured
// `audit` log line. The entry points — the auth policy (Connect procedures
// and plain mounts), the OAuth callback and the slash-command registry —
// build a [storage.AuditEvent] and hand it to a [Recorder].
//
// Recording never fails or blocks the request it describes: the structured log
// line is emitted synchronously, the row insert is enqueued onto a bounded
// in-memory queue drained by a single writer goroutine on a context detached
// from the request's cancellation, and a failed or dropped write is logged at
// ERROR rather than returned.
package audit

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Store is the write the recorder needs. *storage.Store satisfies it.
type Store interface {
	AppendAuditEvent(ctx context.Context, e storage.AuditEvent) error
}

// Sink records one Audit Trail event. [*Recorder] is the production sink;
// callers accept the interface so a nil sink can mean "not wired".
type Sink interface {
	Record(ctx context.Context, e storage.AuditEvent)
}

// Metrics counts Audit Trail events dropped from the write queue (ADR-0032,
// ADR-0068). [*observe.PrometheusRecorder] satisfies it.
type Metrics interface {
	AuditEventDropped()
}

// DefaultQueueSize bounds the in-memory Audit Trail write queue.
const DefaultQueueSize = 1024

// writeTimeout bounds both a single audit insert and the graceful-shutdown
// queue drain.
const writeTimeout = 5 * time.Second

var (
	errQueueFull      = errors.New("audit queue full")
	errRecorderClosed = errors.New("audit recorder closed")
)

type queuedEvent struct {
	ctx context.Context
	ev  storage.AuditEvent
}

// Option configures a [Recorder].
type Option func(*recorderConfig)

type recorderConfig struct {
	queueSize       int
	metrics         Metrics
	writeTimeout    time.Duration
	shutdownTimeout time.Duration
}

// WithQueueSize overrides [DefaultQueueSize] for the recorder's bounded queue.
// Non-positive values are ignored.
func WithQueueSize(n int) Option {
	return func(c *recorderConfig) {
		if n > 0 {
			c.queueSize = n
		}
	}
}

// WithMetrics installs the drop counter incremented whenever an event cannot be
// enqueued (queue full or recorder already shutting down).
func WithMetrics(m Metrics) Option {
	return func(c *recorderConfig) {
		c.metrics = m
	}
}

// Recorder is the production [Sink]: synchronous log line + bounded async DB
// writer. Call [Recorder.Shutdown] during graceful teardown to drain queued
// events before closing the store.
type Recorder struct {
	store           Store
	log             *slog.Logger
	metrics         Metrics
	writeTimeout    time.Duration
	shutdownTimeout time.Duration

	mu          sync.Mutex
	closed      bool
	queue       chan queuedEvent
	done        chan struct{}
	drainCtx    context.Context
	cancelDrain context.CancelFunc
	once        sync.Once
}

// NewRecorder builds a recorder over store with a single background writer
// goroutine (when store is non-nil). A nil logger discards.
func NewRecorder(store Store, log *slog.Logger, opts ...Option) *Recorder {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	cfg := recorderConfig{
		queueSize:       DefaultQueueSize,
		writeTimeout:    writeTimeout,
		shutdownTimeout: writeTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	r := &Recorder{
		store:           store,
		log:             log,
		metrics:         cfg.metrics,
		writeTimeout:    cfg.writeTimeout,
		shutdownTimeout: cfg.shutdownTimeout,
	}
	if store != nil {
		r.queue = make(chan queuedEvent, cfg.queueSize)
		r.done = make(chan struct{})
		r.drainCtx, r.cancelDrain = context.WithCancel(context.Background())
		go r.writer(r.drainCtx)
	}
	return r
}

func (r *Recorder) writer(drainCtx context.Context) {
	defer close(r.done)
	for item := range r.queue {
		if drainCtx.Err() != nil {
			r.recordDrop(item.ev, drainCtx.Err())
			continue
		}
		wctx, cancel := context.WithTimeout(item.ctx, r.writeTimeout)
		stopCancel := context.AfterFunc(drainCtx, cancel)
		err := r.store.AppendAuditEvent(wctx, item.ev)
		stopCancel()
		cancel()
		if err != nil {
			if drainCtx.Err() != nil {
				r.recordDrop(item.ev, err)
			} else {
				r.log.Error("audit: append failed — the event above is only in the log", "action", item.ev.Action, "err", err)
			}
		}
	}
}

// Shutdown stops accepting new queued events and waits for the writer goroutine
// to drain buffered ones, bounded by writeTimeout. When the drain timer fires,
// the writer's drain context is cancelled so any in-flight insert aborts
// promptly and remaining queued items are counted as dropped. Safe to call
// multiple times or on a recorder with a nil store.
func (r *Recorder) Shutdown() {
	if r == nil || r.store == nil {
		return
	}
	r.once.Do(func() {
		r.mu.Lock()
		r.closed = true
		close(r.queue)
		r.mu.Unlock()

		timer := time.NewTimer(r.shutdownTimeout)
		defer timer.Stop()
		select {
		case <-r.done:
			r.cancelDrain()
		case <-timer.C:
			r.log.Error("audit: shutdown drain timed out; queued events may only be in the log")
			r.cancelDrain()
			// Give the writer a bounded moment to unwind after drainCtx cancel
			// so undrained items are counted and the goroutine exits cleanly.
			grace := time.NewTimer(time.Second)
			defer grace.Stop()
			select {
			case <-r.done:
			case <-grace.C:
			}
		}
	})
}

// Record logs the event synchronously and enqueues it for the single writer
// goroutine without blocking the caller. Rows are durable shortly after, not
// before, the response. When the queue is full (or closed during shutdown), the
// event is dropped from the table, logged at ERROR with the same text as a
// failed append, and counted in the drop metric; the log line remains the
// record of last resort.
func (r *Recorder) Record(ctx context.Context, e storage.AuditEvent) {
	attrs := []any{
		"source", e.Source, "action", e.Action, "outcome", e.Outcome,
	}
	if e.ActorDiscordID != "" {
		attrs = append(attrs, "actor_discord_id", e.ActorDiscordID)
	}
	if e.ActorUserID != nil {
		attrs = append(attrs, "actor_user_id", e.ActorUserID.String())
	}
	if e.TenantID != nil {
		attrs = append(attrs, "tenant_id", e.TenantID.String())
	}
	if e.Guest {
		attrs = append(attrs, "guest", true)
	}
	if len(e.Targets) > 0 {
		attrs = append(attrs, "targets", e.Targets)
	}
	if e.IP != "" {
		attrs = append(attrs, "ip", e.IP)
	}
	r.log.Info("audit", attrs...)
	if r.store == nil {
		return
	}
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		r.recordDrop(e, errRecorderClosed)
		return
	}
	select {
	case r.queue <- queuedEvent{ctx: context.WithoutCancel(ctx), ev: e}:
		r.mu.Unlock()
	default:
		r.mu.Unlock()
		r.recordDrop(e, errQueueFull)
	}
}

func (r *Recorder) recordDrop(e storage.AuditEvent, err error) {
	r.log.Error("audit: append failed — the event above is only in the log", "action", e.Action, "err", err)
	if r.metrics != nil {
		r.metrics.AuditEventDropped()
	}
}

// Bounds on what [Targets] copies out of a request.
const (
	maxTargets     = 12
	maxTargetValue = 80
	maxListItems   = 10
)

// Targets returns the identifier fields of a request message: top-level and
// one-level-nested string fields named `id` / `*_id`, and repeated ones named
// `ids` / `*_ids`, keyed by their (dotted) field name. Nothing else is read,
// so no payload value — a provider key, a token, a note's text — can reach
// the trail. A nil or non-proto request yields nil.
func Targets(msg any) map[string]string {
	m, ok := msg.(proto.Message)
	if !ok || m == nil {
		return nil
	}
	out := map[string]string{}
	collect(m.ProtoReflect(), "", 0, out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func collect(m protoreflect.Message, prefix string, depth int, out map[string]string) {
	if !m.IsValid() {
		return
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if len(out) >= maxTargets {
			return false
		}
		name := string(fd.Name())
		key := prefix + name
		switch {
		case fd.IsMap():
			// Maps carry payload (labels, settings), never identity.
		case fd.IsList():
			if fd.Kind() == protoreflect.StringKind && isIDList(name) {
				l := v.List()
				items := make([]string, 0, min(l.Len(), maxListItems))
				for i := 0; i < l.Len() && i < maxListItems; i++ {
					items = append(items, clamp(l.Get(i).String()))
				}
				if l.Len() > maxListItems {
					items = append(items, "…")
				}
				out[key] = strings.Join(items, ",")
			}
		case fd.Kind() == protoreflect.StringKind:
			if isID(name) {
				if s := v.String(); s != "" {
					out[key] = clamp(s)
				}
			}
		case fd.Kind() == protoreflect.MessageKind && depth == 0:
			collect(v.Message(), key+".", depth+1, out)
		}
		return true
	})
}

func isID(name string) bool { return name == "id" || strings.HasSuffix(name, "_id") }

func isIDList(name string) bool { return name == "ids" || strings.HasSuffix(name, "_ids") }

// clamp makes a request-supplied value safe to store: cut to
// maxTargetValue bytes, invalid UTF-8 dropped, and NUL and other control
// characters removed. Postgres refuses a NUL in jsonb (and text), so without
// this a caller could append one to any id field and make the insert fail —
// opting their own request out of the trail.
func clamp(s string) string {
	if len(s) > maxTargetValue {
		s = s[:maxTargetValue]
	}
	return Clean(s)
}

// Clean drops invalid UTF-8 and every control character (NUL included) from
// s. Shared with the auth package for values it records itself.
func Clean(s string) string {
	s = strings.ToValidUTF8(s, "")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

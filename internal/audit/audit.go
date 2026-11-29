// Package audit is the Audit Trail recorder (ADR-0068): it turns "someone
// changed something" into one durable audit_event row plus one structured
// `audit` log line. The entry points — the auth policy (Connect procedures
// and plain mounts), the OAuth callback and the slash-command registry —
// build a [storage.AuditEvent] and hand it to a [Recorder].
//
// Recording never fails the request it describes: the write runs after the
// handler returned, on a context detached from the request's cancellation,
// and a failed write is logged at ERROR rather than returned.
package audit

import (
	"context"
	"log/slog"
	"strings"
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

// writeTimeout bounds one audit insert. The request it describes has already
// been answered, so this only bounds how long its goroutine lingers.
const writeTimeout = 5 * time.Second

// Recorder is the production [Sink]: durable row + log line.
type Recorder struct {
	store Store
	log   *slog.Logger
}

// NewRecorder builds a recorder over store. A nil logger discards.
func NewRecorder(store Store, log *slog.Logger) *Recorder {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Recorder{store: store, log: log}
}

// Record logs the event and appends it to the trail. It blocks for the insert
// (bounded by writeTimeout) so an event is durable before the call returns.
// The policy calls it after the handler returned and before the response is
// sent, so a slow database delays that response by at most writeTimeout.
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
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	if err := r.store.AppendAuditEvent(wctx, e); err != nil {
		r.log.Error("audit: append failed — the event above is only in the log", "action", e.Action, "err", err)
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

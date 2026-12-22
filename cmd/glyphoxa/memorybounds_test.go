package main

import (
	"bytes"
	"context"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/fieldcap"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The worst rune per codec. JSON: a control character, which JSON.stringify
// (the SPA's transport) escapes as \u00XX, six bytes for one rune. Binary
// protobuf: a rune outside the BMP, four bytes. Distinct map keys and list
// elements vary their tail over U+0001..U+001F, which costs the binary case a
// few bytes per key and nothing on the JSON one.
const (
	worstJSONRune   = '\x01'
	worstBinaryRune = '\U0001F600'
)

// TestReadCaps_FitTheFieldCapWorstCase sizes the per-procedure read caps
// (ADR-0069 S2b) against the Field Caps: for every procedure of every
// service, a request with every field at its cap — every string at its rune
// cap in six-byte escapes, every list and map full, every bytes field full —
// JSON-encoded must fit the read cap its mount applies. Were it not to, a
// request the Field Caps admit would be refused as oversized before the Field
// Cap check could name the field.
func TestReadCaps_FitTheFieldCapWorstCase(t *testing.T) {
	t.Parallel()
	services := managementv1.File_glyphoxa_management_v1_management_proto.Services()
	if services.Len() != 7 {
		t.Fatalf("services = %d, want 7: a new service needs its read cap stated here", services.Len())
	}
	var largestSmall, largestOther int
	var largestSmallProc, largestOtherProc string
	for i := range services.Len() {
		sd := services.Get(i)
		methods := sd.Methods()
		for j := range methods.Len() {
			md := methods.Get(j)
			proc := "/" + string(sd.FullName()) + "/" + string(md.Name())
			readCap := auth.MaxRequestBytes
			campaign := sd.FullName() == managementv1connect.CampaignServiceName
			if campaign {
				readCap = auth.MaxCampaignRequestBytes
				if slices.Contains(campaignUploadProcedures, proc) {
					readCap = auth.MaxUploadRequestBytes
				}
			} else if slices.Contains(voiceAudioProcedures, proc) {
				readCap = auth.MaxAudioRequestBytes
			}
			msg := worstRequest(t, md.Input(), worstJSONRune)
			b, err := protojson.Marshal(msg)
			if err != nil {
				t.Fatalf("%s: marshal: %v", proc, err)
			}
			if len(b) > readCap {
				t.Errorf("%s: worst-case JSON request is %d bytes, over its %d-byte read cap", proc, len(b), readCap)
			}
			if bin := proto.Size(worstRequest(t, md.Input(), worstBinaryRune)); bin > readCap {
				t.Errorf("%s: worst-case binary request is %d bytes, over its %d-byte read cap", proc, bin, readCap)
			}
			switch {
			case campaign && readCap == auth.MaxCampaignRequestBytes && len(b) > largestSmall:
				largestSmall, largestSmallProc = len(b), proc
			case !campaign && len(b) > largestOther:
				largestOther, largestOtherProc = len(b), proc
			}
		}
	}
	t.Logf("largest non-upload CampaignService worst case: %s, %d bytes (cap %d)", largestSmallProc, largestSmall, auth.MaxCampaignRequestBytes)
	t.Logf("largest worst case on the other services: %s, %d bytes (cap %d)", largestOtherProc, largestOther, auth.MaxRequestBytes)
}

// worstRequest is md filled to its Field Caps with r as the string rune.
func worstRequest(t *testing.T, md protoreflect.MessageDescriptor, r rune) proto.Message {
	t.Helper()
	msg := dynamicpb.NewMessage(md)
	worst{r: r}.fill(msg, nil)
	if err := fieldcap.Validate(msg); err != nil {
		t.Fatalf("%s: the worst-case request breaks its own Field Caps: %v", md.FullName(), err)
	}
	return msg
}

// worst fills messages to their Field Caps with r as the string rune.
type worst struct{ r rune }

// fieldCaps is fd's effective cap: declared, or the runtime default the
// fieldcap interceptor applies to an unannotated field.
func fieldCaps(fd protoreflect.FieldDescriptor) (maxLen, maxItems int) {
	if opts := fd.Options(); opts != nil && proto.HasExtension(opts, managementv1.E_Limit) {
		l, _ := proto.GetExtension(opts, managementv1.E_Limit).(*managementv1.FieldLimit)
		return int(l.GetMaxLen()), int(l.GetMaxItems())
	}
	maxLen = fieldcap.DefaultMaxStringRunes
	if fd.Kind() == protoreflect.BytesKind {
		maxLen = fieldcap.DefaultMaxBytes
	}
	return maxLen, fieldcap.DefaultMaxItems
}

// fill sets every field of m to its largest JSON encoding under the
// Field Caps. Of a oneof it keeps the member that encodes largest. stack
// stops a recursive message type at its first repetition.
func (w worst) fill(m protoreflect.Message, stack []protoreflect.FullName) {
	md := m.Descriptor()
	// google.protobuf.Timestamp marshals to RFC 3339 in JSON and rejects
	// out-of-range seconds (like math.MinInt64); use the longest valid instant.
	if md.FullName() == "google.protobuf.Timestamp" {
		m.Set(md.Fields().ByName("seconds"), protoreflect.ValueOfInt64(253402300799))
		m.Set(md.Fields().ByName("nanos"), protoreflect.ValueOfInt32(999999999))
		return
	}
	if slices.Contains(stack, md.FullName()) {
		return
	}
	stack = append(stack, md.FullName())
	fields := md.Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		if od := fd.ContainingOneof(); od != nil && !od.IsSynthetic() {
			continue
		}
		w.set(m, fd, stack)
	}
	oneofs := md.Oneofs()
	for i := range oneofs.Len() {
		od := oneofs.Get(i)
		if od.IsSynthetic() {
			continue
		}
		var best protoreflect.FieldDescriptor
		bestSize := -1
		for j := range od.Fields().Len() {
			fd := od.Fields().Get(j)
			probe := dynamicpb.NewMessage(md)
			w.set(probe, fd, stack)
			if b, _ := protojson.Marshal(probe); len(b) > bestSize {
				best, bestSize = fd, len(b)
			}
		}
		w.set(m, best, stack)
	}
}

func (w worst) set(m protoreflect.Message, fd protoreflect.FieldDescriptor, stack []protoreflect.FullName) {
	maxLen, maxItems := fieldCaps(fd)
	switch {
	case fd.IsList():
		list := m.Mutable(fd).List()
		for k := range maxItems {
			list.Append(w.value(list.NewElement(), fd, maxLen, k, stack))
		}
	case fd.IsMap():
		mp := m.Mutable(fd).Map()
		for k := range maxItems {
			key := w.value(protoreflect.Value{}, fd.MapKey(), maxLen, k, stack).MapKey()
			mp.Set(key, w.value(mp.NewValue(), fd.MapValue(), maxLen, k, stack))
		}
	default:
		var zero protoreflect.Value
		if fd.Message() != nil {
			zero = m.NewField(fd)
		}
		m.Set(fd, w.value(zero, fd, maxLen, 0, stack))
	}
}

// value is the largest value of fd's element kind. k makes repeated
// elements and map keys distinct without making them shorter.
func (w worst) value(msg protoreflect.Value, fd protoreflect.FieldDescriptor, maxLen, k int, stack []protoreflect.FullName) protoreflect.Value {
	switch fd.Kind() {
	case protoreflect.StringKind:
		return protoreflect.ValueOfString(w.distinct(maxLen, k))
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes(make([]byte, maxLen))
	case protoreflect.MessageKind, protoreflect.GroupKind:
		w.fill(msg.Message(), stack)
		return msg
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(true)
	case protoreflect.EnumKind:
		vals := fd.Enum().Values()
		longest := vals.Get(0)
		for i := range vals.Len() {
			if len(vals.Get(i).Name()) > len(longest.Name()) {
				longest = vals.Get(i)
			}
		}
		return protoreflect.ValueOfEnum(longest.Number())
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return protoreflect.ValueOfInt32(math.MinInt32 + int32(k))
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return protoreflect.ValueOfInt64(math.MinInt64 + int64(k))
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return protoreflect.ValueOfUint32(math.MaxUint32 - uint32(k))
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return protoreflect.ValueOfUint64(math.MaxUint64 - uint64(k))
	case protoreflect.FloatKind:
		return protoreflect.ValueOfFloat32(-1.17549435e-38)
	case protoreflect.DoubleKind:
		return protoreflect.ValueOfFloat64(-2.2250738585072014e-308)
	}
	return protoreflect.Value{}
}

// distinct is n runes, the k-th such string: k is spelled in base 31 over
// the control characters U+0001..U+001F at the tail.
func (w worst) distinct(n, k int) string {
	r := []rune(strings.Repeat(string(w.r), n))
	for i := len(r) - 1; i >= 0 && k > 0; i-- {
		r[i] = rune(1 + k%31)
		k /= 31
	}
	return string(r)
}

// TestPlainMountMaxStreams pins the stream bound of the plain mounts
// (ADR-0069 S2b): the live SSE relay holds at most 8 streams per actor;
// every other mount is unbounded (zero).
func TestPlainMountMaxStreams(t *testing.T) {
	t.Parallel()
	const events = "GET /api/v1/sessions/{id}/events"
	if _, ok := plainMountPolicy[events]; !ok {
		t.Fatalf("%s is not a plain mount", events)
	}
	handlers := make(map[string]http.Handler, len(plainMountPolicy))
	for pattern := range plainMountPolicy {
		handlers[pattern] = http.NotFoundHandler()
	}
	for _, row := range plainMountRows(handlers) {
		want := 0
		switch row.Pattern {
		case events:
			want = 8
		case browserPlanningCallWSPattern:
			want = browserPlanningCallMaxStreams
		}
		if row.MaxStreamsPerActor != want {
			t.Errorf("%s: MaxStreamsPerActor %d, want %d", row.Pattern, row.MaxStreamsPerActor, want)
		}
	}
}

// stageOnly is a recorder with none of the limit counters.
type stageOnly struct{ observe.StageRecorder }

// TestLimitMetricsOf_WarnsWhenRecorderCannotCount: a recorder that cannot
// count Rate Limit and Gate refusals is said so at boot, not silently
// dropped (a wrapper around the Prometheus recorder would do exactly that).
func TestLimitMetricsOf_WarnsWhenRecorderCannotCount(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if m := limitMetricsOf(stageOnly{}, log); m != nil {
		t.Errorf("limitMetricsOf(stage-only recorder) = %T, want nil", m)
	}
	if !strings.Contains(logs.String(), "level=WARN") {
		t.Errorf("no warning for a recorder that cannot count refusals; logs: %s", logs.String())
	}
	logs.Reset()
	if m := limitMetricsOf(observe.NewPrometheusRecorder(), log); m == nil {
		t.Error("the Prometheus recorder was not taken as the limit metrics")
	}
	if m := limitMetricsOf(nil, log); m != nil {
		t.Errorf("limitMetricsOf(nil) = %T, want nil", m)
	}
	if logs.Len() != 0 {
		t.Errorf("warned for a recorder that counts, or for none: %s", logs.String())
	}
}

// TestManagementMounts_RateLimitRefusalsReachTheRecorder pins the wiring end
// to end: a refusal at a real mount shows up in the process recorder's
// glyphoxa_rate_limited_total.
func TestManagementMounts_RateLimitRefusalsReachTheRecorder(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("GLYPHOXA_RATE_LIMIT", "on")
	t.Setenv("GLYPHOXA_DEV_MODE", "")
	t.Setenv("GLYPHOXA_RATE_LIMIT_SCALE", "0.0001")
	rec := observe.NewPrometheusRecorder()
	store, log := storage.New(nil), slog.New(slog.DiscardHandler)
	sessions := session.NewIntentControl(store, log, session.IntentControlConfig{})
	mounts := managementMounts(t.Context(), store, nil, nil, rec, log,
		sessions, nil, nil, nil, nil, nil, nil, nil, nil, "", auth.AdmissionAllowlist, auth.PlatformAdmins{}, "", auth.SignupPolicy{}, nil,
		newOffSessionMetering(auth.AdmissionAllowlist, store, log), llmbuild.DeploymentDefault{}, nil)
	var login http.Handler
	for _, m := range mounts {
		if m.Path == oauthLoginPath {
			login = m.Handler
		}
	}
	if login == nil {
		t.Fatal("no login mount")
	}
	for range 2 {
		req := httptest.NewRequest(http.MethodGet, oauthLoginPath, nil)
		req.RemoteAddr = "203.0.113.9:4000"
		login.ServeHTTP(httptest.NewRecorder(), req)
	}
	families, err := rec.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	var refused float64
	for _, f := range families {
		if f.GetName() == "glyphoxa_rate_limited_total" {
			for _, m := range f.GetMetric() {
				refused += m.GetCounter().GetValue()
			}
		}
	}
	if refused != 1 {
		t.Errorf("glyphoxa_rate_limited_total = %v after one refusal, want 1: the limiter is not wired to the recorder", refused)
	}
}

// TestNewRateLimiter_SweepEndsWithContext: the limiter's idle sweep lives as
// long as the context it is given — the process context in production — and
// not forever.
func TestNewRateLimiter_SweepEndsWithContext(t *testing.T) {
	t.Setenv("GLYPHOXA_RATE_LIMIT", "on")
	t.Setenv("GLYPHOXA_DEV_MODE", "")
	ctx, cancel := context.WithCancel(t.Context())
	l, _ := newRateLimiter(ctx, slog.New(slog.DiscardHandler), nil)
	if l == nil {
		t.Fatal("rate limiting is off")
	}
	// Goroutines this test goroutine started that are running the sweep.
	mine := "created by github.com/MrWong99/Glyphoxa/cmd/glyphoxa.newRateLimiter in goroutine " + goroutineID()
	sweeps := func() int {
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		n := 0
		for _, g := range strings.Split(string(buf), "\n\n") {
			if strings.Contains(g, "limits.(*Limiter).Run") && strings.Contains(g, mine) {
				n++
			}
		}
		return n
	}
	// A just-started goroutine may not show its entry frame yet: poll.
	waitFor := func(want int, msg string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for sweeps() != want {
			if time.Now().After(deadline) {
				t.Fatal(msg)
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitFor(1, "the sweep never started")
	cancel()
	waitFor(0, "the sweep outlived its context")
}

// goroutineID is the calling goroutine's id, as runtime stacks print it.
func goroutineID() string {
	buf := make([]byte, 64)
	buf = buf[:runtime.Stack(buf, false)]
	id, _, _ := strings.Cut(strings.TrimPrefix(string(buf), "goroutine "), " ")
	return id
}

// TestLimitedPolicy_GateRefusalsReachTheRecorder pins the Gate half of the
// limit wiring: the policy the composition root builds counts a Gate refusal
// in the process recorder's glyphoxa_concurrency_refused_total. Dropping the
// Gate metrics would leave that series at zero with no other sign.
func TestLimitedPolicy_GateRefusalsReachTheRecorder(t *testing.T) {
	t.Parallel()
	rec := observe.NewPrometheusRecorder()
	policy := limitedPolicy(auth.NewPolicy(anyTokenAuth{id: uuid.New()}, nil), nil, limits.Config{}, auth.EdgeConfig{},
		limitMetricsOf(rec, slog.New(slog.DiscardHandler)))
	entered, release := make(chan struct{}), make(chan struct{})
	guarded := auth.MustGuardMounts(policy, []auth.GuardedMount{{
		Pattern:            "GET /events",
		Tenant:             auth.TenantNone,
		MaxStreamsPerActor: 1,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			entered <- struct{}{}
			<-release
		}),
	}})
	get := func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/events", nil)
		req.Header.Set("Cookie", auth.SessionCookieName+"=tok")
		return req
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		guarded[0].Handler.ServeHTTP(httptest.NewRecorder(), get())
	}()
	<-entered
	refusedRec := httptest.NewRecorder()
	guarded[0].Handler.ServeHTTP(refusedRec, get())
	close(release)
	<-done
	if refusedRec.Code != http.StatusTooManyRequests {
		t.Fatalf("second stream: status %d, want 429", refusedRec.Code)
	}

	families, err := rec.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	var refused float64
	for _, f := range families {
		if f.GetName() == "glyphoxa_concurrency_refused_total" {
			for _, m := range f.GetMetric() {
				refused += m.GetCounter().GetValue()
			}
		}
	}
	if refused != 1 {
		t.Errorf("glyphoxa_concurrency_refused_total = %v after one Gate refusal, want 1: the Gate is not wired to the recorder", refused)
	}
}

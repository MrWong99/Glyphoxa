package auth_test

// The Plan Limits at the Connect edge (ADR-0069 S3): a quota-listed procedure
// runs under the Tenant's lock after a passing check, and a refusal is
// ResourceExhausted naming the limit.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// quotaStore is a scripted limits.QuotaStore.
type quotaStore struct {
	mu    sync.Mutex
	bag   string
	usage limits.Usage
	err   error
}

func (s *quotaStore) TenantPlanLimits(context.Context, uuid.UUID) (json.RawMessage, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return json.RawMessage(s.bag), true, s.err
}

func (s *quotaStore) TenantResourceUsage(context.Context, uuid.UUID, bool) (limits.Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usage, s.err
}

// quotaStub mounts a counting stub at each procedure behind a quota-wired,
// audited stack, and returns a caller plus the handler-call counter.
func quotaStub(t *testing.T, st *quotaStore, sink *recordingSink, procs ...string) (func(proc string, msg *managementv1.CreateNodeRequest) error, *int) {
	t.Helper()
	authn := fakeAuthN{users: map[string]storage.User{validToken: operator()}}
	q := limits.NewQuota(st, limits.Limits{}, limits.Limits{})
	stack := auth.NewPolicy(authn, fakeTenant{id: uuid.New()}).WithAudit(sink, auth.EdgeConfig{}).WithQuota(q).Stack()
	calls := new(int)
	var mu sync.Mutex
	mux := http.NewServeMux()
	for _, proc := range procs {
		mux.Handle(proc, connect.NewUnaryHandler(proc,
			func(_ context.Context, _ *connect.Request[managementv1.CreateNodeRequest]) (*connect.Response[managementv1.CreateNodeResponse], error) {
				mu.Lock()
				*calls++
				mu.Unlock()
				return connect.NewResponse(&managementv1.CreateNodeResponse{}), nil
			}, stack.HandlerOptions()...))
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return func(proc string, msg *managementv1.CreateNodeRequest) error {
		c := connect.NewClient[managementv1.CreateNodeRequest, managementv1.CreateNodeResponse](srv.Client(), srv.URL+proc)
		_, err := c.CallUnary(context.Background(), signedIn(msg))
		return err
	}, calls
}

func TestInterceptor_QuotaRefusal(t *testing.T) {
	t.Parallel()
	st := &quotaStore{bag: `{"max_campaigns": 1}`, usage: limits.Usage{Campaigns: 1}}
	sink := &recordingSink{}
	proc := managementv1connect.CampaignServiceCreateCampaignProcedure
	call, calls := quotaStub(t, st, sink, proc)
	err := call(proc, &managementv1.CreateNodeRequest{})
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("err = %v, want resource_exhausted", err)
	}
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatal(err)
	}
	if got := ce.Meta().Get("Glyphoxa-Error-Reason"); got != "plan_limit_reached" {
		t.Errorf("reason = %q", got)
	}
	if got := ce.Meta().Get("Glyphoxa-Limit"); got != "max_campaigns" {
		t.Errorf("limit = %q", got)
	}
	if ce.Message() != "your plan allows 1 campaigns" {
		t.Errorf("message = %q", ce.Message())
	}
	if *calls != 0 {
		t.Fatal("handler ran past a refused quota")
	}
	events := sink.all()
	if len(events) != 1 || events[0].Outcome != connect.CodeResourceExhausted.String() {
		t.Fatalf("audit = %+v, want one resource_exhausted row", events)
	}
	// Under the cap the handler runs.
	st.usage.Campaigns = 0
	if err := call(proc, &managementv1.CreateNodeRequest{}); err != nil || *calls != 1 {
		t.Fatalf("under cap: err=%v calls=%d", err, *calls)
	}
}

func TestInterceptor_QuotaReadErrorIsUnavailable(t *testing.T) {
	t.Parallel()
	st := &quotaStore{err: errors.New("db down")}
	proc := managementv1connect.CampaignServiceCreateCampaignProcedure
	call, calls := quotaStub(t, st, &recordingSink{}, proc)
	if err := call(proc, &managementv1.CreateNodeRequest{}); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("err = %v, want unavailable", err)
	}
	if *calls != 0 {
		t.Fatal("handler ran without a quota read")
	}
}

func TestInterceptor_TextBytesUsesRequestSize(t *testing.T) {
	t.Parallel()
	msg := &managementv1.CreateNodeRequest{Name: "Grim", Body: "a long body of lore"}
	size := int64(proto.Size(msg))
	st := &quotaStore{bag: `{"max_text_bytes": 1000}`, usage: limits.Usage{TextBytes: 1000 - size + 1}}
	proc := managementv1connect.CampaignServiceUpdateNodeProcedure
	call, calls := quotaStub(t, st, &recordingSink{}, proc)
	err := call(proc, msg)
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Meta().Get("Glyphoxa-Limit") != "max_text_bytes" {
		t.Fatalf("one byte over = %v, want max_text_bytes refusal", err)
	}
	st.usage.TextBytes = 1000 - size
	if err := call(proc, msg); err != nil || *calls != 1 {
		t.Fatalf("exactly at cap: err=%v calls=%d", err, *calls)
	}
}

func TestInterceptor_UnlistedProcedureIsNotChecked(t *testing.T) {
	t.Parallel()
	st := &quotaStore{err: errors.New("never read")}
	proc := managementv1connect.CampaignServiceDeleteNodeProcedure
	call, calls := quotaStub(t, st, &recordingSink{}, proc)
	if err := call(proc, &managementv1.CreateNodeRequest{}); err != nil || *calls != 1 {
		t.Fatalf("delete: err=%v calls=%d", err, *calls)
	}
}

// The stream wrap checks without taking the Tenant lock: PlanningExchange is a
// long stream, and holding the lock for it would stall the Tenant's writes.
// StartPlanningCall is checked for text headroom but must not hold the
// Tenant's quota lock while it runs: its handler asks Discord about the voice
// channel, and the Tenant's other gated writes would wait behind that call
// (ADR-0074). It writes no counted row itself, so there is nothing for the
// lock to keep exact.
func TestInterceptor_PlanningCallStartChecksWithoutLock(t *testing.T) {
	t.Parallel()
	const start = managementv1connect.ChatServiceStartPlanningCallProcedure
	const create = managementv1connect.CampaignServiceCreateNodeProcedure
	st := &quotaStore{bag: `{"max_text_bytes": 1000000}`}
	authn := fakeAuthN{users: map[string]storage.User{validToken: operator()}}
	q := limits.NewQuota(st, limits.Limits{}, limits.Limits{})
	stack := auth.NewPolicy(authn, fakeTenant{id: uuid.New()}).WithQuota(q).Stack()

	entered, release := make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	mux.Handle(start, connect.NewUnaryHandler(start,
		func(context.Context, *connect.Request[managementv1.CreateNodeRequest]) (*connect.Response[managementv1.CreateNodeResponse], error) {
			close(entered)
			<-release // the handler is waiting on Discord
			return connect.NewResponse(&managementv1.CreateNodeResponse{}), nil
		}, stack.HandlerOptions()...))
	mux.Handle(create, connect.NewUnaryHandler(create,
		func(context.Context, *connect.Request[managementv1.CreateNodeRequest]) (*connect.Response[managementv1.CreateNodeResponse], error) {
			return connect.NewResponse(&managementv1.CreateNodeResponse{}), nil
		}, stack.HandlerOptions()...))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	// Registered after srv.Close, so it runs first: a failing test must not
	// leave the server waiting for the parked start handler.
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
	call := func(ctx context.Context, proc string) error {
		c := connect.NewClient[managementv1.CreateNodeRequest, managementv1.CreateNodeResponse](srv.Client(), srv.URL+proc)
		_, err := c.CallUnary(ctx, signedIn(&managementv1.CreateNodeRequest{}))
		return err
	}

	started := make(chan error, 1)
	go func() { started <- call(context.Background(), start) }()
	<-entered

	// Another gated write of the same Tenant goes through while the start waits.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := call(ctx, create); err != nil {
		t.Fatalf("a write of the Tenant during a call start = %v, want it not to wait for the start", err)
	}
	letGo()
	if err := <-started; err != nil {
		t.Fatalf("StartPlanningCall under the cap = %v", err)
	}

	// The start is still refused when the Tenant has no text headroom left.
	st.mu.Lock()
	st.bag, st.usage = `{"max_text_bytes": 10}`, limits.Usage{TextBytes: 10}
	st.mu.Unlock()
	err := call(context.Background(), start)
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeResourceExhausted || ce.Meta().Get("Glyphoxa-Limit") != "max_text_bytes" {
		t.Fatalf("StartPlanningCall at the text cap = %v, want the max_text_bytes refusal", err)
	}
}

func TestInterceptor_StreamChecksWithoutLock(t *testing.T) {
	t.Parallel()
	st := &quotaStore{bag: `{"max_text_bytes": 10}`, usage: limits.Usage{TextBytes: 10}}
	q := limits.NewQuota(st, limits.Limits{}, limits.Limits{})
	stack := auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: operator()}}, fakeTenant{id: uuid.New()}).
		WithQuota(q).Stack()
	probe := &streamProbe{}
	mux := http.NewServeMux()
	mux.Handle(managementv1connect.NewChatServiceHandler(probe, stack.HandlerOptions()...))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := managementv1connect.NewChatServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
	open := func() error {
		stream, err := client.PlanningExchange(context.Background(), exchangeReq(true, true))
		if err == nil {
			err = drainStream(stream)
		}
		return err
	}
	err := open()
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeResourceExhausted || ce.Meta().Get("Glyphoxa-Limit") != "max_text_bytes" {
		t.Fatalf("stream at cap = %v", err)
	}
	if probe.ran {
		t.Fatal("stream handler ran past a refused quota")
	}
	st.mu.Lock()
	st.usage.TextBytes = 0
	st.mu.Unlock()
	if err := open(); err != nil || !probe.ran {
		t.Fatalf("stream under cap: %v", err)
	}
}

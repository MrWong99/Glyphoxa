package auth_test

// Exact at the edge (ADR-0069 S3): the Tenant lock around check + handler is
// what makes concurrent creates exact, and it is held only where it buys
// something — never across a stream or a blob-only call (a provider render).

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// lockServer mounts handlers behind ONE quota-wired stack for ONE Tenant, so
// every call shares the Tenant's lock. unary maps a procedure to its handler
// body; chat, when set, serves the ChatService streams.
type lockServer struct {
	url    string
	client *http.Client
}

func newLockServer(t *testing.T, st *quotaStore, unary map[string]func(context.Context) error, chat managementv1connect.ChatServiceHandler) lockServer {
	t.Helper()
	q := limits.NewQuota(st, limits.Limits{}, limits.Limits{})
	stack := auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: operator()}}, fakeTenant{id: uuid.New()}).
		WithQuota(q).Stack()
	mux := http.NewServeMux()
	for proc, body := range unary {
		mux.Handle(proc, connect.NewUnaryHandler(proc,
			func(ctx context.Context, _ *connect.Request[managementv1.CreateNodeRequest]) (*connect.Response[managementv1.CreateNodeResponse], error) {
				if err := body(ctx); err != nil {
					return nil, err
				}
				return connect.NewResponse(&managementv1.CreateNodeResponse{}), nil
			}, stack.HandlerOptions()...))
	}
	if chat != nil {
		mux.Handle(managementv1connect.NewChatServiceHandler(chat, stack.HandlerOptions()...))
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return lockServer{url: srv.URL, client: srv.Client()}
}

func (s lockServer) call(ctx context.Context, proc string) error {
	c := connect.NewClient[managementv1.CreateNodeRequest, managementv1.CreateNodeResponse](s.client, s.url+proc)
	_, err := c.CallUnary(ctx, signedIn(&managementv1.CreateNodeRequest{}))
	return err
}

// TestInterceptor_ConcurrentCreatesAreExact: 16 concurrent creates against a
// cap that leaves room for 3 run exactly 3 handlers. A check-then-call edge
// lets every check pass before the first handler writes.
func TestInterceptor_ConcurrentCreatesAreExact(t *testing.T) {
	t.Parallel()
	st := &quotaStore{bag: `{"max_campaigns": 5}`, usage: limits.Usage{Campaigns: 2}}
	var ran int
	var mu sync.Mutex
	proc := managementv1connect.CampaignServiceCreateCampaignProcedure
	srv := newLockServer(t, st, map[string]func(context.Context) error{
		proc: func(context.Context) error {
			time.Sleep(5 * time.Millisecond) // the insert takes a while
			st.mu.Lock()
			st.usage.Campaigns++
			st.mu.Unlock()
			mu.Lock()
			ran++
			mu.Unlock()
			return nil
		},
	}, nil)

	var wg sync.WaitGroup
	refused := make(chan error, 16)
	for range 16 {
		wg.Go(func() {
			if err := srv.call(context.Background(), proc); err != nil {
				refused <- err
			}
		})
	}
	wg.Wait()
	close(refused)
	if ran != 3 {
		t.Fatalf("handlers run = %d, want exactly 3", ran)
	}
	for err := range refused {
		if connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("refusal = %v, want resource_exhausted", err)
		}
	}
}

// TestInterceptor_BlobOnlyCallDoesNotHoldTenantLock: a portrait render (a
// provider call of up to 90 s) must not stall the Tenant's other gated writes.
// The blob bytes are exact inside blob Put; the lock buys nothing there.
func TestInterceptor_BlobOnlyCallDoesNotHoldTenantLock(t *testing.T) {
	t.Parallel()
	for _, slow := range []string{
		managementv1connect.CampaignServiceGenerateNodePortraitProcedure,
		managementv1connect.CampaignServiceGenerateMapImageProcedure,
		managementv1connect.CampaignServiceSetNodePortraitProcedure,
		managementv1connect.CampaignServiceReplaceMapImageProcedure,
	} {
		st := &quotaStore{bag: `{}`}
		entered, release := make(chan struct{}), make(chan struct{})
		create := managementv1connect.CampaignServiceCreateNodeProcedure
		srv := newLockServer(t, st, map[string]func(context.Context) error{
			slow: func(context.Context) error {
				close(entered)
				<-release
				return nil
			},
			create: func(context.Context) error { return nil },
		}, nil)

		slowDone := make(chan error, 1)
		go func() { slowDone <- srv.call(context.Background(), slow) }()
		<-entered
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := srv.call(ctx, create)
		cancel()
		close(release)
		if err != nil {
			t.Errorf("%s: CreateNode while it ran = %v, want it to pass", slow, err)
		}
		if err := <-slowDone; err != nil {
			t.Errorf("%s: %v", slow, err)
		}
	}
}

// TestInterceptor_BlobOnlyCallStillRefusedAtCap: no lock, but the headroom
// check still refuses a Tenant at its blob cap before the paid call.
func TestInterceptor_BlobOnlyCallStillRefusedAtCap(t *testing.T) {
	t.Parallel()
	st := &quotaStore{bag: `{"max_blob_bytes": 100}`, usage: limits.Usage{BlobBytes: 100}}
	proc := managementv1connect.CampaignServiceGenerateNodePortraitProcedure
	srv := newLockServer(t, st, map[string]func(context.Context) error{
		proc: func(context.Context) error { return errors.New("handler ran past a refused quota") },
	}, nil)
	err := srv.call(context.Background(), proc)
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeResourceExhausted || ce.Meta().Get("Glyphoxa-Limit") != "max_blob_bytes" {
		t.Fatalf("at blob cap = %v, want max_blob_bytes refusal", err)
	}
}

// blockingChat holds PlanningExchange open until released.
type blockingChat struct {
	managementv1connect.UnimplementedChatServiceHandler
	entered, release chan struct{}
}

func (b *blockingChat) PlanningExchange(context.Context, *connect.Request[managementv1.PlanningExchangeRequest], *connect.ServerStream[managementv1.PlanningExchangeResponse]) error {
	close(b.entered)
	<-b.release
	return nil
}

// TestInterceptor_OpenStreamDoesNotHoldTenantLock: a long PlanningExchange
// leaves the Tenant's unary writes free.
func TestInterceptor_OpenStreamDoesNotHoldTenantLock(t *testing.T) {
	t.Parallel()
	st := &quotaStore{bag: `{}`}
	chat := &blockingChat{entered: make(chan struct{}), release: make(chan struct{})}
	create := managementv1connect.CampaignServiceCreateNodeProcedure
	srv := newLockServer(t, st, map[string]func(context.Context) error{
		create: func(context.Context) error { return nil },
	}, chat)
	client := managementv1connect.NewChatServiceClient(srv.client, srv.url, connect.WithProtoJSON())

	streamDone := make(chan error, 1)
	go func() {
		stream, err := client.PlanningExchange(context.Background(), exchangeReq(true, true))
		if err == nil {
			err = drainStream(stream)
		}
		streamDone <- err
	}()
	<-chat.entered
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err := srv.call(ctx, create)
	cancel()
	close(chat.release)
	if err != nil {
		t.Fatalf("CreateNode while a stream was open = %v, want it to pass", err)
	}
	if err := <-streamDone; err != nil {
		t.Fatalf("stream: %v", err)
	}
}

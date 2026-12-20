package auth_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/web"
)

// ADR-0069 S2b: the upload service is built twice and routed by path, so only
// its upload procedures read up to the 48 MiB upload cap.

const (
	twoProcService = "/glyphoxa.test.Two/"
	uploadProc     = twoProcService + "Upload"
	smallProc      = twoProcService + "Small"
)

// twoProcHandler is a two-procedure service in the shape of a generated
// Handler method: uploadProc stands for CreateMap, smallProc for CreateNode.
// reached counts calls that got past connect's read cap into a handler.
func twoProcHandler(reached *atomic.Int64) func(...connect.HandlerOption) (string, http.Handler) {
	return func(opts ...connect.HandlerOption) (string, http.Handler) {
		mux := http.NewServeMux()
		for _, proc := range []string{uploadProc, smallProc} {
			mux.Handle(proc, connect.NewUnaryHandler(proc,
				func(_ context.Context, _ *connect.Request[managementv1.CreateMapRequest]) (*connect.Response[managementv1.CreateMapResponse], error) {
					reached.Add(1)
					return connect.NewResponse(&managementv1.CreateMapResponse{}), nil
				}, opts...))
		}
		return twoProcService, mux
	}
}

func signedInStack() *auth.Stack {
	return auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: operator()}}, fakeTenant{id: uuid.New()}).Stack()
}

// twoProcClient serves h and returns a signed-in client for proc.
func twoProcClient(t *testing.T, h http.Handler, proc string, opts ...connect.ClientOption) func(size int) error {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(twoProcService, h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := connect.NewClient[managementv1.CreateMapRequest, managementv1.CreateMapResponse](srv.Client(), srv.URL+proc, opts...)
	return func(size int) error {
		req := connect.NewRequest(&managementv1.CreateMapRequest{ImageBytes: make([]byte, size)})
		req.Header().Set("Cookie", auth.SessionCookieName+"="+validToken+"; "+auth.CSRFCookieName+"="+csrfValue)
		req.Header().Set("X-CSRF-Token", csrfValue)
		_, err := client.CallUnary(context.Background(), req)
		return err
	}
}

func TestUploadHandler_NonUploadProcedureCappedSmall(t *testing.T) {
	t.Parallel()
	var reached atomic.Int64
	_, h := signedInStack().UploadHandler(twoProcHandler(&reached), uploadProc)

	call := twoProcClient(t, h, smallProc)
	if err := call(auth.MaxCampaignRequestBytes - 64); err != nil {
		t.Fatalf("message just under the small cap: %v, want success", err)
	}
	reached.Store(0)
	if err := call(auth.MaxCampaignRequestBytes + 1); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("non-upload message over the small cap: err = %v, want ResourceExhausted", err)
	}
	if reached.Load() != 0 {
		t.Error("an over-cap non-upload message reached the handler")
	}

	// A gzip bomb: a small compressed body that inflates past the small cap
	// is refused even though its wire size is far below it.
	var raw bytes.Buffer
	raw.WriteString(`{"name":"`)
	raw.WriteString(strings.Repeat("x", 8<<20))
	raw.WriteString(`"}`)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(raw.Bytes())
	_ = zw.Close()
	if gz.Len() > 100<<10 {
		t.Fatalf("bomb is %d bytes compressed, want under 100 KiB", gz.Len())
	}
	req := httptest.NewRequest(http.MethodPost, smallProc, bytes.NewReader(gz.Bytes()))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Cookie", auth.SessionCookieName+"="+validToken+"; "+auth.CSRFCookieName+"="+csrfValue)
	req.Header.Set("X-CSRF-Token", csrfValue)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"code":"resource_exhausted"`)) {
		t.Errorf("gzip bomb: status=%d body=%.200s, want resource_exhausted", rec.Code, rec.Body.String())
	}
	if reached.Load() != 0 {
		t.Error("the gzip bomb reached the handler")
	}
}

func TestUploadHandler_UploadProcedureAccepts40MiB(t *testing.T) {
	t.Parallel()
	var reached atomic.Int64
	_, h := signedInStack().UploadHandler(twoProcHandler(&reached), uploadProc)
	// The SPA's JSON transport: a 30 MiB image base64-inflates to a 40 MiB
	// message, which only the upload procedures may read.
	if err := twoProcClient(t, h, uploadProc, connect.WithProtoJSON())(30 << 20); err != nil {
		t.Fatalf("40 MiB JSON upload: %v, want success", err)
	}
	if reached.Load() != 1 {
		t.Errorf("handler reached %d times, want 1", reached.Load())
	}
}

func TestUploadHandler_PanicsWithoutUploadProcedures(t *testing.T) {
	t.Parallel()
	defer func() {
		if recover() == nil {
			t.Error("UploadHandler without upload procedures did not panic: every procedure would read at the upload cap")
		}
	}()
	var reached atomic.Int64
	signedInStack().UploadHandler(twoProcHandler(&reached))
}

// TestUploadHandler_PathMatchesGeneratedProcedureConstants pins the routing
// assumption: behind web.APIMount the path UploadHandler sees is /api-stripped,
// so it equals the generated *Procedure constant. Were it not, every upload
// would be routed to the small cap (or, worse, nothing would be).
func TestUploadHandler_PathMatchesGeneratedProcedureConstants(t *testing.T) {
	t.Parallel()
	path, h := signedInStack().UploadHandler(func(opts ...connect.HandlerOption) (string, http.Handler) {
		return managementv1connect.NewCampaignServiceHandler(managementv1connect.UnimplementedCampaignServiceHandler{}, opts...)
	}, managementv1connect.CampaignServiceCreateMapProcedure)
	m := web.APIMount(path, h)
	mux := http.NewServeMux()
	mux.Handle(m.Path, m.Handler)

	post := func(proc string) string {
		body := `{"name":"` + strings.Repeat("x", 3<<20) + `"}`
		req := httptest.NewRequest(http.MethodPost, "/api"+proc, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Cookie", auth.SessionCookieName+"="+validToken+"; "+auth.CSRFCookieName+"="+csrfValue)
		req.Header.Set("X-CSRF-Token", csrfValue)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	// 3 MiB is over the small cap and under the upload cap: the upload
	// procedure reads it (and its over-long name is then refused by the
	// Field Cap), the other one never gets that far.
	if got := post(managementv1connect.CampaignServiceCreateMapProcedure); strings.Contains(got, "resource_exhausted") {
		t.Errorf("CreateMap behind /api was read at the small cap: %.200s", got)
	}
	if got := post(managementv1connect.CampaignServiceCreateNodeProcedure); !strings.Contains(got, `"code":"resource_exhausted"`) {
		t.Errorf("CreateNode behind /api: %.200s, want resource_exhausted at the small cap", got)
	}
}

// gateMetrics records concurrency refusals by kind.
type gateMetrics struct {
	mu    sync.Mutex
	kinds []string
}

func (m *gateMetrics) ConcurrencyRefused(kind string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.kinds = append(m.kinds, kind)
}

func (m *gateMetrics) got() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.kinds...)
}

// blockingUploads is a build func whose upload procedure holds its request
// until release is closed, signalling entered when it starts.
func blockingUploads(entered chan<- struct{}, release <-chan struct{}) func(...connect.HandlerOption) (string, http.Handler) {
	return func(...connect.HandlerOption) (string, http.Handler) {
		return twoProcService, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == uploadProc {
				entered <- struct{}{}
				<-release
			}
			w.WriteHeader(http.StatusOK)
		})
	}
}

func uploadRequest(token string, body *readSpy) *http.Request {
	req := httptest.NewRequest(http.MethodPost, uploadProc, body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", auth.SessionCookieName+"="+token+"; "+auth.CSRFCookieName+"="+csrfValue)
	req.Header.Set("X-CSRF-Token", csrfValue)
	return req
}

func TestUploadHandler_ThirdConcurrentUploadSameActorRefusedBeforeBody(t *testing.T) {
	t.Parallel()
	users := map[string]storage.User{}
	for _, tok := range []string{"tok-a", "tok-b", "tok-c"} {
		users[tok] = operator()
	}
	metrics := &gateMetrics{}
	stack := auth.NewPolicy(fakeAuthN{users: users}, fakeTenant{id: uuid.New()}).WithGateMetrics(metrics).Stack()
	entered, release := make(chan struct{}, 8), make(chan struct{})
	_, h := stack.UploadHandler(blockingUploads(entered, release), uploadProc)

	var wg sync.WaitGroup
	hold := func(token string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.ServeHTTP(httptest.NewRecorder(), uploadRequest(token, &readSpy{Reader: strings.NewReader("{}")}))
		}()
		<-entered
	}
	t.Cleanup(func() {
		close(release)
		wg.Wait()
	})
	hold("tok-a")
	hold("tok-a")

	refused := func(token string) {
		t.Helper()
		body := &readSpy{Reader: strings.NewReader("{}")}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, uploadRequest(token, body))
		if !bytes.Contains(rec.Body.Bytes(), []byte(`"code":"resource_exhausted"`)) {
			t.Errorf("%s: status=%d body=%s, want resource_exhausted", token, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Glyphoxa-Error-Reason"); got != "uploads_busy" {
			t.Errorf("%s: reason = %q, want uploads_busy", token, got)
		}
		if got := rec.Header().Get("Retry-After"); got != "5" {
			t.Errorf("%s: Retry-After = %q, want 5", token, got)
		}
		if body.read.Load() {
			t.Errorf("%s: the refused upload's body was read", token)
		}
	}
	refused("tok-a") // a third upload of one actor

	// Other actors fill the process-wide four, then the fifth is refused.
	hold("tok-b")
	hold("tok-c")
	refused("tok-b")
	if got := metrics.got(); len(got) != 2 || got[0] != "upload" || got[1] != "upload" {
		t.Errorf("concurrency refusals = %v, want [upload upload]", got)
	}

	// A non-upload procedure is not gated.
	rec := httptest.NewRecorder()
	req := uploadRequest("tok-a", &readSpy{Reader: strings.NewReader("{}")})
	req.URL.Path = smallProc
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("non-upload procedure while uploads are busy: status %d, want 200", rec.Code)
	}
}

// TestUploadHandler_CompletedUploadFreesItsSlot: a finished upload gives its
// Gate slot back. Were the slot leaked, an actor would get two uploads and the
// process four, and every upload after that would answer uploads_busy until
// restart.
func TestUploadHandler_CompletedUploadFreesItsSlot(t *testing.T) {
	t.Parallel()
	users := map[string]storage.User{}
	tokens := []string{"tok-a", "tok-b", "tok-c", "tok-d", "tok-e"}
	for _, tok := range tokens {
		users[tok] = operator()
	}
	stack := auth.NewPolicy(fakeAuthN{users: users}, fakeTenant{id: uuid.New()}).Stack()
	var reached atomic.Int64
	_, h := stack.UploadHandler(twoProcHandler(&reached), uploadProc)

	upload := func(token string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, uploadRequest(token, &readSpy{Reader: strings.NewReader("{}")}))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status=%d reason=%q body=%s, want 200 (a leaked Gate slot?)",
				token, rec.Code, rec.Header().Get("Glyphoxa-Error-Reason"), rec.Body.String())
		}
	}
	for range auth.UploadsPerActor + 1 {
		upload("tok-a")
	}
	for _, tok := range tokens {
		upload(tok)
	}
	if want := int64(auth.UploadsPerActor + 1 + len(tokens)); reached.Load() != want {
		t.Errorf("handler reached %d times, want %d", reached.Load(), want)
	}
}

// TestUploadHandler_NonPostToUploadPathDrawsNothing: only a POST is an upload.
// The session cookie is SameSite=Lax, so a cross-site top-level GET carries
// it; that GET (which connect answers 405) must not spend the actor's upload
// budget.
func TestUploadHandler_NonPostToUploadPathDrawsNothing(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	cfg.Actor[limits.ClassPaid] = limits.Rate{PerMinute: 0.001, Burst: 1}
	authn := fakeAuthN{users: map[string]storage.User{validToken: operator()}}
	stack := auth.NewPolicy(authn, fakeTenant{id: uuid.New()}).
		WithLimits(limits.New(cfg, newRLClock().Now), cfg, auth.EdgeConfig{}).Stack()
	var reached atomic.Int64
	_, h := stack.UploadHandler(twoProcHandler(&reached), uploadProc)

	for range auth.UploadsInFlight + 1 {
		req := httptest.NewRequest(http.MethodGet, uploadProc, nil)
		req.Header.Set("Cookie", auth.SessionCookieName+"="+validToken)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET upload procedure: status %d, want 405", rec.Code)
		}
	}
	if err := twoProcClient(t, h, uploadProc)(16); err != nil {
		t.Fatalf("upload after cookie-only GETs: %v, want success (the GETs spent the upload budget)", err)
	}
}

// TestUploadHandler_RateLimitedBeforeBody: an upload draws the actor's Rate
// Limit on its headers, before a body byte is read, and the policy
// interceptor behind it does not draw the same bucket a second time.
func TestUploadHandler_RateLimitedBeforeBody(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	// The test procedure is in no table and not NO_SIDE_EFFECTS: paid.
	cfg.Actor[limits.ClassPaid] = limits.Rate{PerMinute: 0.001, Burst: 1}
	authn := fakeAuthN{users: map[string]storage.User{validToken: operator()}}
	stack := auth.NewPolicy(authn, fakeTenant{id: uuid.New()}).
		WithLimits(limits.New(cfg, newRLClock().Now), cfg, auth.EdgeConfig{}).Stack()
	var reached atomic.Int64
	_, h := stack.UploadHandler(twoProcHandler(&reached), uploadProc)

	// One token: the first upload passes the pre-body draw AND the
	// interceptor, so the bucket was drawn once.
	if err := twoProcClient(t, h, uploadProc)(16); err != nil {
		t.Fatalf("first upload with a burst of 1: %v, want success (a second draw in the interceptor?)", err)
	}
	body := &readSpy{Reader: strings.NewReader("{}")}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, uploadRequest(validToken, body))
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"code":"resource_exhausted"`)) {
		t.Fatalf("second upload: status=%d body=%s, want resource_exhausted", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Glyphoxa-Error-Reason"); got != "rate_limited" {
		t.Errorf("reason = %q, want rate_limited", got)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After on the rate-limited upload")
	}
	if body.read.Load() {
		t.Error("the rate-limited upload's body was read")
	}
	if reached.Load() != 1 {
		t.Errorf("handler reached %d times, want 1", reached.Load())
	}
}

// TestUploadHandler_DailyBudgetBeforeBody pins that the pre-body draw counts
// uploads toward ActorDaily (once each) and refuses past the daily budget
// without reading the request body.
func TestUploadHandler_DailyBudgetBeforeBody(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	cfg.ActorDaily = limits.Rate{PerMinute: 0.0001, Burst: 2}
	authn := fakeAuthN{users: map[string]storage.User{validToken: operator()}}
	stack := auth.NewPolicy(authn, fakeTenant{id: uuid.New()}).
		WithLimits(limits.New(cfg, newRLClock().Now), cfg, auth.EdgeConfig{}).Stack()
	var reached atomic.Int64
	_, h := stack.UploadHandler(twoProcHandler(&reached), uploadProc)

	for i := range 2 {
		if err := twoProcClient(t, h, uploadProc)(16); err != nil {
			t.Fatalf("upload %d with daily burst 2: %v, want success (drawn twice?)", i+1, err)
		}
	}
	body := &readSpy{Reader: strings.NewReader("{}")}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, uploadRequest(validToken, body))
	if got := rec.Header().Get("Glyphoxa-Error-Reason"); got != "rate_limited" {
		t.Errorf("reason = %q, want rate_limited (status=%d body=%s)", got, rec.Code, rec.Body.String())
	}
	if body.read.Load() {
		t.Error("daily-limited upload body was read")
	}
	if reached.Load() != 2 {
		t.Errorf("handler reached %d times, want 2", reached.Load())
	}
}

// TestGuard_MaxStreamsPerActor: a guarded mount with MaxStreamsPerActor holds
// a slot per open request of one actor; past the bound the next is 429 before
// the handler runs, and closing a stream frees its slot. Other actors keep
// their own slots.
func TestGuard_MaxStreamsPerActor(t *testing.T) {
	t.Parallel()
	users := map[string]storage.User{"tok-a": operator(), "tok-b": operator()}
	metrics := &gateMetrics{}
	policy := auth.NewPolicy(fakeAuthN{users: users}, fakeTenant{id: uuid.New()}).WithGateMetrics(metrics)
	entered := make(chan struct{}, 16)
	releases := make(chan chan struct{}, 16)
	guarded := auth.MustGuardMounts(policy, []auth.GuardedMount{{
		Pattern:            "GET /events",
		Tenant:             auth.TenantRequired,
		MaxStreamsPerActor: 2,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			done := make(chan struct{})
			releases <- done
			entered <- struct{}{}
			<-done
			w.WriteHeader(http.StatusOK)
		}),
	}})
	if guarded[0].MaxStreamsPerActor != 2 {
		t.Errorf("MustGuardMounts dropped MaxStreamsPerActor: %d", guarded[0].MaxStreamsPerActor)
	}
	h := guarded[0].Handler
	get := func(token string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/events", nil)
		req.Header.Set("Cookie", auth.SessionCookieName+"="+token)
		return req
	}
	var wg sync.WaitGroup
	open := func(token string) chan struct{} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.ServeHTTP(httptest.NewRecorder(), get(token))
		}()
		<-entered
		return <-releases
	}
	var held []chan struct{}
	t.Cleanup(func() {
		for _, c := range held {
			close(c)
		}
		wg.Wait()
	})
	first := open("tok-a")
	held = append(held, open("tok-a"))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, get("tok-a"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third stream of one actor: status %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After on the refused stream")
	}
	if got := metrics.got(); len(got) != 1 || got[0] != "sse" {
		t.Errorf("concurrency refusals = %v, want [sse]", got)
	}
	held = append(held, open("tok-b")) // another actor is not affected

	close(first) // closing a stream frees its slot
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(done)
			h.ServeHTTP(rec, get("tok-a"))
		}()
		select {
		case <-entered:
			held = append(held, <-releases)
			return
		case <-done:
			if time.Now().After(deadline) {
				t.Fatalf("a closed stream's slot was never freed: status %d", rec.Code)
			}
		}
	}
}

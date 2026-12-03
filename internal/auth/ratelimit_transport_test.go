package auth_test

// The Rate Limits on the wire (ADR-0069 S2): what a refused caller sees on
// each transport, and what the Audit Trail does and does not record.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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

// limitedAuthClient mounts the real AuthServer behind an audited, limited
// stack whose session resolves to u in workspace ws.
func limitedAuthClient(t *testing.T, u storage.User, ws auth.WorkspaceResolver, cfg limits.Config, sink *recordingSink) managementv1connect.AuthServiceClient {
	t.Helper()
	authn := fakeAuthN{users: map[string]storage.User{validToken: u}}
	l := limits.New(cfg, newRLClock().Now)
	stack := auth.NewPolicy(authn, nil).WithWorkspaces(ws).WithAudit(sink, auth.EdgeConfig{}).
		WithLimits(l, cfg, auth.EdgeConfig{}).Stack(managementv1connect.AuthServiceGetCurrentUserProcedure)
	server := auth.NewAuthServer(&fakeDeleter{}, fakeNamer{}, &fakeRenamer{}, auth.AdmissionAllowlist, auth.EdgeConfig{}, slog.New(slog.DiscardHandler))
	mux := http.NewServeMux()
	mux.Handle(server.Handler(stack.HandlerOptions()...))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return managementv1connect.NewAuthServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
}

func TestInterceptor_RateLimitedIsResourceExhausted(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	cfg.Actor[limits.ClassWrite] = limits.Rate{PerMinute: 6, Burst: 1}
	u := operator()
	client := limitedAuthClient(t, u, &fakeWorkspaces{ws: storage.Workspace{TenantID: uuid.New()}}, cfg, &recordingSink{})
	ctx := context.Background()
	if _, err := client.RenameTenant(ctx, signedIn(&managementv1.RenameTenantRequest{Name: "a"})); err != nil {
		t.Fatalf("first RenameTenant: %v", err)
	}
	_, err := client.RenameTenant(ctx, signedIn(&managementv1.RenameTenantRequest{Name: "b"}))
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("second RenameTenant = %v, want resource_exhausted", err)
	}
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("not a connect error: %v", err)
	}
	if got := ce.Meta().Get("Glyphoxa-Error-Reason"); got != "rate_limited" {
		t.Errorf("reason = %q, want rate_limited", got)
	}
	secs, convErr := strconv.Atoi(ce.Meta().Get("Retry-After"))
	if convErr != nil || secs < 1 || secs > 10 {
		t.Errorf("Retry-After = %q, want 1..10 seconds", ce.Meta().Get("Retry-After"))
	}
	if ce.Message() != "too many requests, slow down" {
		t.Errorf("message = %q", ce.Message())
	}
	// Reads have their own bucket.
	if _, err := client.GetAdmissionMode(ctx, signedIn(&managementv1.GetAdmissionModeRequest{})); err != nil {
		t.Fatalf("a read after the write bucket drained: %v", err)
	}
}

func TestRateLimitedIsNeverAudited(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	cfg.Actor[limits.ClassWrite] = limits.Rate{PerMinute: 6, Burst: 1}
	sink := &recordingSink{}
	client := limitedAuthClient(t, operator(), &fakeWorkspaces{ws: storage.Workspace{TenantID: uuid.New()}}, cfg, sink)
	ctx := context.Background()
	for range 5 {
		_, _ = client.RenameTenant(ctx, signedIn(&managementv1.RenameTenantRequest{Name: "a"}))
	}
	got := sink.all()
	if len(got) != 1 || got[0].Outcome != storage.AuditOutcomeOK {
		t.Fatalf("events = %+v, want only the one call that ran", got)
	}
}

func TestRecordDenial_BudgetSuppressesRows(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	cfg.Denial = limits.Rate{PerMinute: 1, Burst: 2}
	sink := &recordingSink{}
	// A guest probing a GM-only mutation over and over.
	client := limitedAuthClient(t, operator(), guestOf(uuid.New(), uuid.New(), auth.RightWikiRead), cfg, sink)
	ctx := context.Background()
	for range 6 {
		_, err := client.RenameTenant(ctx, signedIn(&managementv1.RenameTenantRequest{Name: "x"}))
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("probe = %v, want permission_denied", err)
		}
	}
	got := sink.all()
	if len(got) != 2 {
		t.Fatalf("audited %d denials, want the budget of 2", len(got))
	}
	for _, e := range got {
		if e.Outcome != "denied_guest" {
			t.Errorf("outcome = %q", e.Outcome)
		}
	}
}

func TestWriteVerdictDenial_RateLimited(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	auth.WriteVerdictDenial(rec, auth.Verdict{Deny: auth.DenyRateLimited, RetryAfter: 1500 * time.Millisecond})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After = %q, want 2 (rounded up)", got)
	}
}

// TestAdapterParity_RateLimited is the #446 drift cell for Rate Limits: the
// Connect stack and a guarded plain mount refuse a spent bucket alike —
// ResourceExhausted / 429, the same text, and a Retry-After on both.
func TestAdapterParity_RateLimited(t *testing.T) {
	t.Parallel()
	op := operator()
	authn := fakeAuthN{users: map[string]storage.User{validToken: op}}
	tenants := fakeTenant{id: uuid.New()}
	cfg := roomy()
	cfg.Actor[limits.ClassWrite] = limits.Rate{PerMinute: 6, Burst: 1}
	limited := func() *auth.Policy {
		return auth.NewPolicy(authn, tenants).WithLimits(limits.New(cfg, newRLClock().Now), cfg, auth.EdgeConfig{})
	}

	stack := limited().Stack()
	server := auth.NewAuthServer(&fakeDeleter{}, fakeNamer{}, nil, auth.AdmissionAllowlist, auth.EdgeConfig{}, nil)
	mux := http.NewServeMux()
	mux.Handle(server.Handler(stack.HandlerOptions()...))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := managementv1connect.NewAuthServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())

	mount := auth.MustGuardMounts(limited(), []auth.GuardedMount{{
		Pattern: "POST /write", Tenant: auth.TenantOptional,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
	}})[0].Handler

	var connectErr error
	var rec *httptest.ResponseRecorder
	for range 2 {
		_, connectErr = client.Logout(context.Background(), signedIn(&managementv1.LogoutRequest{}))
		req := httptest.NewRequest(http.MethodPost, "/write", nil)
		req.Header.Set("Cookie", auth.SessionCookieName+"="+validToken+"; "+auth.CSRFCookieName+"="+csrfValue)
		req.Header.Set("X-CSRF-Token", csrfValue)
		rec = httptest.NewRecorder()
		mount.ServeHTTP(rec, req)
	}
	if connect.CodeOf(connectErr) != connect.CodeResourceExhausted {
		t.Errorf("Connect = %v, want resource_exhausted", connectErr)
	}
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("HTTP mount = %d, want 429", rec.Code)
	}
	var ce *connect.Error
	if errors.As(connectErr, &ce) {
		if ce.Meta().Get("Retry-After") == "" || ce.Meta().Get("Retry-After") != rec.Header().Get("Retry-After") {
			t.Errorf("Retry-After: Connect %q, HTTP %q, want the same non-empty value",
				ce.Meta().Get("Retry-After"), rec.Header().Get("Retry-After"))
		}
		if got := strings.TrimSuffix(rec.Body.String(), "\n"); got != ce.Message() {
			t.Errorf("text: Connect %q, HTTP %q", ce.Message(), got)
		}
	}
}

func ipPolicy(cfg limits.Config, edge auth.EdgeConfig) *auth.Policy {
	return auth.NewPolicy(nil, nil).WithLimits(limits.New(cfg, newRLClock().Now), cfg, edge)
}

func serveFrom(h http.Handler, remote, xff string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader("body"))
	req.RemoteAddr = remote
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestGuardIP_ForgedXFFOnPublicPeerStillLimited(t *testing.T) {
	t.Parallel()
	r := limits.Rate{PerMinute: 6, Burst: 2}
	h := ipPolicy(roomy(), auth.EdgeConfig{}).GuardIP(okHandler(), r, nil)
	// A public peer rotating forged X-Forwarded-For values stays one key.
	for i, xff := range []string{"198.51.100.1", "198.51.100.2"} {
		if rec := serveFrom(h, "203.0.113.7:4000", xff); rec.Code != http.StatusOK {
			t.Fatalf("call %d = %d", i+1, rec.Code)
		}
	}
	rec := serveFrom(h, "203.0.113.7:4001", "198.51.100.3")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("third call from the same public peer = %d (Retry-After %q), want 429 with Retry-After",
			rec.Code, rec.Header().Get("Retry-After"))
	}
	// Behind the proxy (private peer) the forwarded address is the key.
	for i := range 2 {
		if rec := serveFrom(h, "10.42.0.2:5000", "198.51.100.9"); rec.Code != http.StatusOK {
			t.Fatalf("proxied call %d = %d", i+1, rec.Code)
		}
	}
	if rec := serveFrom(h, "10.42.0.2:5000", "198.51.100.10"); rec.Code != http.StatusOK {
		t.Fatalf("a different client behind the proxy shared a bucket: %d", rec.Code)
	}
	if rec := serveFrom(h, "10.42.0.2:5000", "198.51.100.9"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third proxied call from one client = %d, want 429", rec.Code)
	}
	// An in-cluster caller has no address to key on and is not limited here.
	for i := range 5 {
		if rec := serveFrom(h, "10.42.0.7:6000", ""); rec.Code != http.StatusOK {
			t.Fatalf("in-cluster call %d = %d", i+1, rec.Code)
		}
	}
}

func TestGuardIP_TrustedHeaderWins(t *testing.T) {
	t.Parallel()
	r := limits.Rate{PerMinute: 6, Burst: 1}
	h := ipPolicy(roomy(), auth.EdgeConfig{ClientIPHeader: "CF-Connecting-IP"}).GuardIP(okHandler(), r, nil)
	send := func(cf, xff string) int {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.RemoteAddr = "127.0.0.1:7000"
		req.Header.Set("CF-Connecting-IP", cf)
		req.Header.Set("X-Forwarded-For", xff)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if c := send("198.51.100.1", "198.51.100.50"); c != http.StatusOK {
		t.Fatalf("first = %d", c)
	}
	if c := send("198.51.100.1", "198.51.100.51"); c != http.StatusTooManyRequests {
		t.Fatalf("same trusted address, other XFF = %d, want 429", c)
	}
}

func TestGuardIP_AuthGlobal(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	per := limits.Rate{PerMinute: 600, Burst: 100}
	global := limits.Rate{PerMinute: 6, Burst: 3}
	h := ipPolicy(cfg, auth.EdgeConfig{}).GuardIP(okHandler(), per, &global)
	// Three different clients spend the process-wide budget…
	for i, peer := range []string{"203.0.113.1:1", "203.0.113.2:1", "10.42.0.9:1"} {
		if rec := serveFrom(h, peer, ""); rec.Code != http.StatusOK {
			t.Fatalf("client %d = %d", i+1, rec.Code)
		}
	}
	// …and a fourth, fresh one, even an in-cluster one, is refused.
	if rec := serveFrom(h, "203.0.113.4:1", ""); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("fourth client = %d, want 429 from the global bucket", rec.Code)
	}
	if rec := serveFrom(h, "10.42.0.10:1", ""); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("in-cluster client = %d, want 429 from the global bucket", rec.Code)
	}
}

func TestGuardIP_NoLimiterPassesThrough(t *testing.T) {
	t.Parallel()
	h := auth.NewPolicy(nil, nil).GuardIP(okHandler(), limits.Rate{Burst: 0}, nil)
	for range 3 {
		if rec := serveFrom(h, "203.0.113.1:1", ""); rec.Code != http.StatusOK {
			t.Fatalf("unlimited policy refused: %d", rec.Code)
		}
	}
}

// classStubCall mounts a stub unary handler at each of the REAL procedure
// paths behind a limited policy stack (signed-in operator) and returns a
// caller for them. The class each call draws is the table's, looked up by the
// procedure the stack sees.
func classStubCall(t *testing.T, cfg limits.Config, procs map[string]connect.IdempotencyLevel) func(proc string) error {
	t.Helper()
	authn := fakeAuthN{users: map[string]storage.User{validToken: operator()}}
	stack := auth.NewPolicy(authn, fakeTenant{id: uuid.New()}).
		WithLimits(limits.New(cfg, newRLClock().Now), cfg, auth.EdgeConfig{}).Stack()
	mux := http.NewServeMux()
	for proc, idem := range procs {
		opts := append(stack.HandlerOptions(), connect.WithIdempotency(idem))
		mux.Handle(proc, connect.NewUnaryHandler(proc,
			func(_ context.Context, _ *connect.Request[managementv1.CreateMapRequest]) (*connect.Response[managementv1.CreateMapResponse], error) {
				return connect.NewResponse(&managementv1.CreateMapResponse{}), nil
			}, opts...))
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return func(proc string) error {
		c := connect.NewClient[managementv1.CreateMapRequest, managementv1.CreateMapResponse](srv.Client(), srv.URL+proc)
		_, err := c.CallUnary(context.Background(), signedIn(&managementv1.CreateMapRequest{}))
		return err
	}
}

// The Connect stack draws each procedure's bucket from the Rate Limit Class
// table, not from its CSRF default: a paid mutation spends the paid bucket
// (a write does not), a search read spends the search bucket (a plain read
// does not), and an unlisted mutation fails closed to paid. Were the table
// lookup off, the paid calls would draw write and the search call read, and
// every call here would pass.
func TestInterceptor_ClassFromTable(t *testing.T) {
	t.Parallel()
	const unlisted = "/glyphoxa.test.Unlisted/Mutate"
	cfg := roomy()
	cfg.Actor[limits.ClassPaid] = limits.Rate{PerMinute: 6, Burst: 1}
	cfg.Actor[limits.ClassSearch] = limits.Rate{PerMinute: 6, Burst: 1}
	call := classStubCall(t, cfg, map[string]connect.IdempotencyLevel{
		managementv1connect.VoiceServicePreviewVoiceProcedure:      connect.IdempotencyUnknown,
		managementv1connect.CampaignServiceCreateCampaignProcedure: connect.IdempotencyUnknown,
		managementv1connect.CampaignServiceSearchNodesProcedure:    connect.IdempotencyNoSideEffects,
		managementv1connect.CampaignServiceListCampaignsProcedure:  connect.IdempotencyNoSideEffects,
		unlisted: connect.IdempotencyUnknown,
	})
	if err := call(managementv1connect.VoiceServicePreviewVoiceProcedure); err != nil {
		t.Fatalf("first PreviewVoice: %v", err)
	}
	if err := call(managementv1connect.VoiceServicePreviewVoiceProcedure); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("second PreviewVoice = %v, want resource_exhausted from the paid bucket", err)
	}
	if err := call(unlisted); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("unlisted mutation after the paid bucket drained = %v, want resource_exhausted (fails closed to paid)", err)
	}
	for i := range 3 {
		if err := call(managementv1connect.CampaignServiceCreateCampaignProcedure); err != nil {
			t.Fatalf("write %d after the paid bucket drained: %v", i+1, err)
		}
	}
	if err := call(managementv1connect.CampaignServiceSearchNodesProcedure); err != nil {
		t.Fatalf("first SearchNodes: %v", err)
	}
	if err := call(managementv1connect.CampaignServiceSearchNodesProcedure); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("second SearchNodes = %v, want resource_exhausted from the search bucket", err)
	}
	for i := range 3 {
		if err := call(managementv1connect.CampaignServiceListCampaignsProcedure); err != nil {
			t.Fatalf("plain read %d after the search bucket drained: %v", i+1, err)
		}
	}
}

// A guarded plain mount draws the bucket of its declared Class, not the
// method's default: an import mount spends the import bucket while the write
// bucket stays roomy.
func TestGuardedMount_ClassReachesTheBucket(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	cfg.Actor[limits.ClassImport] = limits.Rate{PerMinute: 0.1, Burst: 1}
	authn := fakeAuthN{users: map[string]storage.User{validToken: operator()}}
	p := auth.NewPolicy(authn, fakeTenant{id: uuid.New()}).
		WithLimits(limits.New(cfg, newRLClock().Now), cfg, auth.EdgeConfig{})
	mounts := auth.MustGuardMounts(p, []auth.GuardedMount{
		{Pattern: "POST /import", Tenant: auth.TenantRequired, Class: limits.ClassImport, Handler: okHandler()},
		{Pattern: "POST /write", Tenant: auth.TenantRequired, Handler: okHandler()},
	})
	post := func(h http.Handler, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("Cookie", auth.SessionCookieName+"="+validToken+"; "+auth.CSRFCookieName+"="+csrfValue)
		req.Header.Set("X-CSRF-Token", csrfValue)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := post(mounts[0].Handler, "/import"); rec.Code != http.StatusOK {
		t.Fatalf("first import = %d", rec.Code)
	}
	rec := post(mounts[0].Handler, "/import")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("second import = %d (Retry-After %q), want 429 from the import bucket", rec.Code, rec.Header().Get("Retry-After"))
	}
	for i := range 3 {
		if rec := post(mounts[1].Handler, "/write"); rec.Code != http.StatusOK {
			t.Fatalf("write %d after the import bucket drained = %d", i+1, rec.Code)
		}
	}
}

// Behind an appending proxy the key is the LAST X-Forwarded-For hop (the one
// the proxy wrote), on the LAST header line: a client rotating a forged first
// hop, or sending its own earlier header line, stays in one bucket.
func TestGuardIP_LastForwardedHopIsTheKey(t *testing.T) {
	t.Parallel()
	r := limits.Rate{PerMinute: 6, Burst: 2}
	h := ipPolicy(roomy(), auth.EdgeConfig{}).GuardIP(okHandler(), r, nil)
	for i, forged := range []string{"198.51.100.1", "198.51.100.2"} {
		if rec := serveFrom(h, "10.42.0.2:5000", forged+", 203.0.113.9"); rec.Code != http.StatusOK {
			t.Fatalf("call %d = %d", i+1, rec.Code)
		}
	}
	if rec := serveFrom(h, "10.42.0.2:5000", "198.51.100.3, 203.0.113.9"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third call from one client with a rotated first hop = %d, want 429", rec.Code)
	}

	h = ipPolicy(roomy(), auth.EdgeConfig{}).GuardIP(okHandler(), r, nil)
	send := func(forged string) int {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.RemoteAddr = "10.42.0.2:5000"
		req.Header.Add("X-Forwarded-For", forged)
		req.Header.Add("X-Forwarded-For", "203.0.113.9")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for i, forged := range []string{"198.51.100.1", "198.51.100.2"} {
		if c := send(forged); c != http.StatusOK {
			t.Fatalf("two-line call %d = %d", i+1, c)
		}
	}
	if c := send("198.51.100.3"); c != http.StatusTooManyRequests {
		t.Fatalf("third two-line call from one client = %d, want 429", c)
	}
}

// The audited-denial budget is per actor: one guest spending theirs does not
// silence another user's denial rows.
func TestRecordDenial_BudgetIsPerActor(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	cfg.Denial = limits.Rate{PerMinute: 1, Burst: 1}
	sink := &recordingSink{}
	a, b := operator(), operator()
	authn := fakeAuthN{users: map[string]storage.User{validToken: a, "session-b": b}}
	ws := guestOf(uuid.New(), uuid.New(), auth.RightWikiRead)
	stack := auth.NewPolicy(authn, nil).WithWorkspaces(ws).WithAudit(sink, auth.EdgeConfig{}).
		WithLimits(limits.New(cfg, newRLClock().Now), cfg, auth.EdgeConfig{}).Stack(managementv1connect.AuthServiceGetCurrentUserProcedure)
	server := auth.NewAuthServer(&fakeDeleter{}, fakeNamer{}, &fakeRenamer{}, auth.AdmissionAllowlist, auth.EdgeConfig{}, slog.New(slog.DiscardHandler))
	mux := http.NewServeMux()
	mux.Handle(server.Handler(stack.HandlerOptions()...))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := managementv1connect.NewAuthServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
	probe := func(token string) {
		req := connect.NewRequest(&managementv1.RenameTenantRequest{Name: "x"})
		req.Header().Set("Cookie", auth.SessionCookieName+"="+token+"; "+auth.CSRFCookieName+"="+csrfValue)
		req.Header().Set("X-CSRF-Token", csrfValue)
		if _, err := client.RenameTenant(context.Background(), req); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("probe = %v, want permission_denied", err)
		}
	}
	for range 4 {
		probe(validToken)
	}
	probe("session-b")
	got := sink.all()
	if len(got) != 2 {
		t.Fatalf("audited %d denials, want one per actor (2)", len(got))
	}
	if id := got[1].ActorUserID; id == nil || *id != b.ID {
		t.Errorf("second audited denial is by %v, want user B %v", id, b.ID)
	}
}

// The streaming wrap refuses a spent bucket exactly like the unary one:
// ResourceExhausted, the rate_limited reason, and a Retry-After. PlanningExchange
// (paid) is the stream on this path.
func TestStreamingHandler_RateLimited(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	cfg.Actor[limits.ClassPaid] = limits.Rate{PerMinute: 1, Burst: 1}
	stack := auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: operator()}}, fakeTenant{id: uuid.New()}).
		WithLimits(limits.New(cfg, newRLClock().Now), cfg, auth.EdgeConfig{}).Stack()
	mux := http.NewServeMux()
	mux.Handle(managementv1connect.NewChatServiceHandler(&streamProbe{}, stack.HandlerOptions()...))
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
	if err := open(); err != nil {
		t.Fatalf("first stream: %v", err)
	}
	err := open()
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("second stream = %v, want resource_exhausted", err)
	}
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("not a connect error: %v", err)
	}
	if got := ce.Meta().Get("Glyphoxa-Error-Reason"); got != "rate_limited" {
		t.Errorf("reason = %q, want rate_limited", got)
	}
	if secs, convErr := strconv.Atoi(ce.Meta().Get("Retry-After")); convErr != nil || secs < 55 || secs > 60 {
		t.Errorf("Retry-After = %q, want the bucket's refill wait (~60 seconds)", ce.Meta().Get("Retry-After"))
	}
}

package auth_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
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

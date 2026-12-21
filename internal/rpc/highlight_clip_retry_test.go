package rpc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/billing/billingtest"
	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/imagegen"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type stubImageGen struct{}

func (stubImageGen) Generate(context.Context, string) (imagegen.Result, error) {
	return imagegen.Result{}, nil
}

type fakeClipRPCControl struct {
	res         session.ClipResult
	err         error
	lastSeconds int
}

func (f *fakeClipRPCControl) ClipHighlight(_ context.Context, _ uuid.UUID, seconds int) (session.ClipResult, error) {
	f.lastSeconds = seconds
	return f.res, f.err
}

func newClipRetryClient(
	t *testing.T,
	tenantID uuid.UUID,
	hstore rpc.HighlightStore,
	sstore *fakeSessionStore,
	enqueue rpc.HighlightEnqueuer,
	imgFactory highlight.GeneratorFactory,
	clipCtl rpc.ClipControl,
	exhausted bool,
) managementv1connect.SessionServiceClient {
	t.Helper()
	if sstore == nil {
		sstore = activeStore()
	}
	inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx = auth.WithTenant(ctx, tenantID)
			return next(ctx, req)
		}
	})
	srv := rpc.NewSessionServer(&fakeSessionManager{}, sstore, nil, nil)
	if hstore != nil {
		srv.SetHighlights(hstore, &fakeRPCBlobs{}, enqueue)
	}
	if imgFactory != nil {
		srv.SetImageEnrichment(imgFactory)
	}
	if clipCtl != nil {
		srv.SetClips(clipCtl)
	}
	if exhausted {
		srv.SetOffSessionMetering(billingtest.Exhausted(nil))
	} else {
		srv.SetOffSessionMetering(billingtest.Ungated())
	}
	mux := http.NewServeMux()
	mux.Handle(srv.Handler(connect.WithInterceptors(inject)))
	httpSrv := httptest.NewServer(mux)
	t.Cleanup(httpSrv.Close)
	return managementv1connect.NewSessionServiceClient(http.DefaultClient, httpSrv.URL, connect.WithProtoJSON())
}

func TestRPCClipHighlight_HappyPathAndRefusals(t *testing.T) {
	tenantID, campaignID := uuid.New(), uuid.New()
	ctl := &fakeClipRPCControl{res: session.ClipResult{Seconds: 60}}
	client := newClipRetryClient(t, tenantID, nil, campaignSessionStore(campaignID), nil, nil, ctl, false)

	res, err := client.ClipHighlight(context.Background(), connect.NewRequest(&managementv1.ClipHighlightRequest{Seconds: 60}))
	if err != nil {
		t.Fatalf("ClipHighlight: %v", err)
	}
	if res.Msg.GetSeconds() != 60 || ctl.lastSeconds != 60 {
		t.Errorf("seconds = (%d, %d), want (60, 60)", res.Msg.GetSeconds(), ctl.lastSeconds)
	}

	// Refusal mapping.
	refusals := []struct {
		name     string
		err      error
		wantCode connect.Code
	}{
		{"tape_disabled", session.ErrTapeDisabled, connect.CodeFailedPrecondition},
		{"no_consented_audio", session.ErrNoConsentedAudio, connect.CodeFailedPrecondition},
		{"no_active_session", session.ErrNoActiveSession, connect.CodeFailedPrecondition},
		{"control_pending", session.ErrControlPending, connect.CodeUnavailable},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			ctl.err = tc.err
			_, err := client.ClipHighlight(context.Background(), connect.NewRequest(&managementv1.ClipHighlightRequest{}))
			if connect.CodeOf(err) != tc.wantCode {
				t.Errorf("code = %v, want %v (err=%v)", connect.CodeOf(err), tc.wantCode, err)
			}
		})
	}
}

func TestRPCRetryHighlightImage_HappyPathAndPreconditions(t *testing.T) {
	tenantID, campaignID := uuid.New(), uuid.New()
	store := newFakeHighlightStore(tenantID)
	h := seedRPCHighlight(store, tenantID, uuid.New(), campaignID, storage.HighlightPromoted)
	// Simulate a prior settled failure.
	store.setImageEnrichment(h.ID, storage.EnrichmentFailed)
	enq := &fakeHighlightEnqueuer{}
	okFactory := func(context.Context, uuid.UUID) (imagegen.Generator, string, error) {
		return stubImageGen{}, "gemini-2.5-flash-image", nil
	}

	client := newClipRetryClient(t, tenantID, store, campaignSessionStore(campaignID), enq, okFactory, nil, false)
	res, err := client.RetryHighlightImage(context.Background(), connect.NewRequest(&managementv1.RetryHighlightImageRequest{
		Id: h.ID.String(),
	}))
	if err != nil {
		t.Fatalf("RetryHighlightImage: %v", err)
	}
	if got := res.Msg.GetHighlight().GetImageEnrichmentStatus(); got != storage.EnrichmentPending {
		t.Errorf("status = %q, want %q", got, storage.EnrichmentPending)
	}
	if enq.calls != 1 || enq.kind != highlight.JobKindEnrichImage {
		t.Errorf("enqueued = (calls=%d, kind=%q), want (1, %q)", enq.calls, enq.kind, highlight.JobKindEnrichImage)
	}

	// A skipped row is retryable too.
	skipped := seedRPCHighlight(store, tenantID, uuid.New(), campaignID, storage.HighlightPromoted)
	store.setImageEnrichment(skipped.ID, storage.EnrichmentSkipped)
	if _, err := client.RetryHighlightImage(context.Background(), connect.NewRequest(&managementv1.RetryHighlightImageRequest{Id: skipped.ID.String()})); err != nil {
		t.Fatalf("RetryHighlightImage(skipped): %v", err)
	}

	// Candidate refusal.
	cand := seedRPCHighlight(store, tenantID, uuid.New(), campaignID, storage.HighlightCandidate)
	_, err = client.RetryHighlightImage(context.Background(), connect.NewRequest(&managementv1.RetryHighlightImageRequest{Id: cand.ID.String()}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("candidate retry code = %v, want FailedPrecondition", connect.CodeOf(err))
	}

	// Unconfigured Gemini refusal.
	failedAgain := seedRPCHighlight(store, tenantID, uuid.New(), campaignID, storage.HighlightPromoted)
	store.setImageEnrichment(failedAgain.ID, storage.EnrichmentFailed)
	unconfFactory := func(context.Context, uuid.UUID) (imagegen.Generator, string, error) {
		return nil, "", highlight.ErrImageNotConfigured
	}
	unconfClient := newClipRetryClient(t, tenantID, store, campaignSessionStore(campaignID), enq, unconfFactory, nil, false)
	_, err = unconfClient.RetryHighlightImage(context.Background(), connect.NewRequest(&managementv1.RetryHighlightImageRequest{Id: failedAgain.ID.String()}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("unconfigured retry code = %v, want FailedPrecondition", connect.CodeOf(err))
	}

	// Allowance exhausted refusal.
	exhClient := newClipRetryClient(t, tenantID, store, campaignSessionStore(campaignID), enq, okFactory, nil, true)
	_, err = exhClient.RetryHighlightImage(context.Background(), connect.NewRequest(&managementv1.RetryHighlightImageRequest{Id: failedAgain.ID.String()}))
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Errorf("exhausted retry code = %v, want ResourceExhausted", connect.CodeOf(err))
	}
}

// TestRPCRetryHighlightImage_RefusesInFlightAndImaged pins review blocker #1
// (#694, #406): a retry while enrichment is still "pending" (the post-promotion
// job may be running and holding the claim) — or once an image has landed — is
// refused with CodeFailedPrecondition and has NO side effects: no reset of the
// row (so no claim is wiped) and no second enrich job enqueued.
func TestRPCRetryHighlightImage_RefusesInFlightAndImaged(t *testing.T) {
	tenantID, campaignID := uuid.New(), uuid.New()
	store := newFakeHighlightStore(tenantID)
	enq := &fakeHighlightEnqueuer{}
	okFactory := func(context.Context, uuid.UUID) (imagegen.Generator, string, error) {
		return stubImageGen{}, "gemini-2.5-flash-image", nil
	}
	client := newClipRetryClient(t, tenantID, store, campaignSessionStore(campaignID), enq, okFactory, nil, false)

	pending := seedRPCHighlight(store, tenantID, uuid.New(), campaignID, storage.HighlightPromoted)
	store.setImageEnrichment(pending.ID, storage.EnrichmentPending)

	imaged := seedRPCHighlight(store, tenantID, uuid.New(), campaignID, storage.HighlightPromoted)
	store.setImageEnrichment(imaged.ID, storage.EnrichmentFailed)
	store.mu.Lock()
	row := store.rows[imaged.ID]
	row.ImageKey = "t/x/highlight/y/image"
	store.rows[imaged.ID] = row
	store.mu.Unlock()

	for name, id := range map[string]uuid.UUID{"pending": pending.ID, "imaged": imaged.ID} {
		_, err := client.RetryHighlightImage(context.Background(), connect.NewRequest(&managementv1.RetryHighlightImageRequest{Id: id.String()}))
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("%s retry code = %v, want FailedPrecondition (err=%v)", name, connect.CodeOf(err), err)
		}
	}
	if enq.calls != 0 {
		t.Errorf("refused retries enqueued %d jobs, want 0", enq.calls)
	}
	if store.resets != 0 {
		t.Errorf("refused retries reset %d rows, want 0 (a live claim must never be wiped)", store.resets)
	}
	if got := store.rows[pending.ID].ImageEnrichmentStatus; got != storage.EnrichmentPending {
		t.Errorf("pending row status = %q, want untouched %q", got, storage.EnrichmentPending)
	}
}

// TestRPCRetryHighlightImage_DoubleClickEnqueuesOnce pins the TOCTOU half of
// blocker #1: two back-to-back retries on the same settled row enqueue exactly
// one job — the second finds the row already 'pending' and is refused.
func TestRPCRetryHighlightImage_DoubleClickEnqueuesOnce(t *testing.T) {
	tenantID, campaignID := uuid.New(), uuid.New()
	store := newFakeHighlightStore(tenantID)
	h := seedRPCHighlight(store, tenantID, uuid.New(), campaignID, storage.HighlightPromoted)
	store.setImageEnrichment(h.ID, storage.EnrichmentFailed)
	enq := &fakeHighlightEnqueuer{}
	okFactory := func(context.Context, uuid.UUID) (imagegen.Generator, string, error) {
		return stubImageGen{}, "m", nil
	}
	client := newClipRetryClient(t, tenantID, store, campaignSessionStore(campaignID), enq, okFactory, nil, false)

	req := func() error {
		_, err := client.RetryHighlightImage(context.Background(), connect.NewRequest(&managementv1.RetryHighlightImageRequest{Id: h.ID.String()}))
		return err
	}
	if err := req(); err != nil {
		t.Fatalf("first retry: %v", err)
	}
	if err := req(); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("second retry code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
	if enq.calls != 1 {
		t.Fatalf("enqueued %d jobs across a double click, want exactly 1", enq.calls)
	}
}

package auth_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// These tests pin the #592 interceptor upgrade: the policy stack is a full
// connect.Interceptor whose WrapStreamingHandler gates server-streaming
// procedures (the chat exchange is the first) with the SAME session/CSRF/
// tenant policy as every unary call. Before the upgrade a streaming procedure
// mounted on the stack was served with NO check at all — a
// UnaryInterceptorFunc's streaming wrap is a pass-through.

// streamProbe is a ChatService with only the streaming procedure implemented:
// it records whether the policy injected the operator + tenant, then ends the
// stream cleanly.
type streamProbe struct {
	managementv1connect.UnimplementedChatServiceHandler
	ran       bool
	hadUser   bool
	hadTenant bool
	err       error
	panicVal  any
}

func (p *streamProbe) PlanningExchange(
	ctx context.Context,
	_ *connect.Request[managementv1.PlanningExchangeRequest],
	stream *connect.ServerStream[managementv1.PlanningExchangeResponse],
) error {
	p.ran = true
	_, p.hadUser = auth.CurrentUser(ctx)
	_, p.hadTenant = auth.TenantID(ctx)
	if p.panicVal != nil {
		panic(p.panicVal)
	}
	if p.err != nil {
		return p.err
	}
	return stream.Send(&managementv1.PlanningExchangeResponse{})
}

// newStreamProbeClient mounts the probe behind the REAL policy stack.
func newStreamProbeClient(t *testing.T) (managementv1connect.ChatServiceClient, *streamProbe) {
	t.Helper()
	client, probe, _ := newAuditedStreamProbeClient(t, &streamProbe{})
	return client, probe
}

func newAuditedStreamProbeClient(t *testing.T, probe *streamProbe) (managementv1connect.ChatServiceClient, *streamProbe, *recordingSink) {
	t.Helper()
	sink := &recordingSink{}
	op := operator()
	stack := auth.NewPolicy(
		fakeAuthN{users: map[string]storage.User{validToken: op}},
		fakeTenant{id: uuid.New()},
	).WithAudit(sink, auth.EdgeConfig{}).Stack()
	mux := http.NewServeMux()
	mux.Handle(managementv1connect.NewChatServiceHandler(probe, stack.HandlerOptions()...))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return managementv1connect.NewChatServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON()), probe, sink
}

// drainStream consumes the stream and returns its terminal error.
func drainStream(stream *connect.ServerStreamForClient[managementv1.PlanningExchangeResponse]) error {
	for stream.Receive() {
	}
	return stream.Err()
}

func exchangeReq(withSession, withCSRF bool) *connect.Request[managementv1.PlanningExchangeRequest] {
	req := connect.NewRequest(&managementv1.PlanningExchangeRequest{
		CampaignId: "irrelevant", ThreadId: "irrelevant", Message: "hi",
	})
	cookies := ""
	if withSession {
		cookies = auth.SessionCookieName + "=" + validToken
	}
	if withCSRF {
		if cookies != "" {
			cookies += "; "
		}
		cookies += auth.CSRFCookieName + "=csrf-token-value"
		req.Header().Set("X-CSRF-Token", "csrf-token-value")
	}
	if cookies != "" {
		req.Header().Set("Cookie", cookies)
	}
	return req
}

func TestStreamingHandler_NoSession_Unauthenticated(t *testing.T) {
	t.Parallel()
	client, probe := newStreamProbeClient(t)
	stream, err := client.PlanningExchange(context.Background(), exchangeReq(false, false))
	if err == nil {
		err = drainStream(stream)
	}
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("code = %v, want Unauthenticated", err)
	}
	if probe.ran {
		t.Fatalf("handler ran despite missing session")
	}
}

func TestStreamingHandler_NoCSRF_PermissionDenied(t *testing.T) {
	t.Parallel()
	client, probe := newStreamProbeClient(t)
	// A Connect stream open is a POST and PlanningExchange is state-changing:
	// the double-submit CSRF check applies exactly as to a unary mutation.
	stream, err := client.PlanningExchange(context.Background(), exchangeReq(true, false))
	if err == nil {
		err = drainStream(stream)
	}
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("code = %v, want PermissionDenied", err)
	}
	if probe.ran {
		t.Fatalf("handler ran despite missing CSRF token")
	}
}

func TestStreamingHandler_FullPolicy_InjectsIdentity(t *testing.T) {
	t.Parallel()
	client, probe := newStreamProbeClient(t)
	stream, err := client.PlanningExchange(context.Background(), exchangeReq(true, true))
	if err == nil {
		err = drainStream(stream)
	}
	if err != nil {
		t.Fatalf("authorized stream failed: %v", err)
	}
	if !probe.ran || !probe.hadUser || !probe.hadTenant {
		t.Fatalf("ran=%v hadUser=%v hadTenant=%v, want all true", probe.ran, probe.hadUser, probe.hadTenant)
	}
}

func TestStreamingAudit_PlanningExchange(t *testing.T) {
	t.Parallel()
	const (
		campaignID = "11111111-1111-1111-1111-111111111111"
		threadID   = "22222222-2222-2222-2222-222222222222"
		secretMsg  = "do-not-leak-this-planning-message"
	)
	newReq := func() *connect.Request[managementv1.PlanningExchangeRequest] {
		req := connect.NewRequest(&managementv1.PlanningExchangeRequest{
			CampaignId: campaignID, ThreadId: threadID, Message: secretMsg,
		})
		req.Header().Set("Cookie", auth.SessionCookieName+"="+validToken+"; "+auth.CSRFCookieName+"=csrf-token-value")
		req.Header().Set("X-CSRF-Token", "csrf-token-value")
		return req
	}

	t.Run("success records thread_id without payload", func(t *testing.T) {
		t.Parallel()
		client, _, sink := newAuditedStreamProbeClient(t, &streamProbe{})
		stream, err := client.PlanningExchange(context.Background(), newReq())
		if err == nil {
			err = drainStream(stream)
		}
		if err != nil {
			t.Fatalf("PlanningExchange: %v", err)
		}
		got := sink.all()
		if len(got) != 1 {
			t.Fatalf("events = %+v, want 1", got)
		}
		e := got[0]
		if e.Source != storage.AuditSourceWeb || e.Action != managementv1connect.ChatServicePlanningExchangeProcedure || e.Outcome != storage.AuditOutcomeOK {
			t.Errorf("event = %s %s %s, want web PlanningExchange ok", e.Source, e.Action, e.Outcome)
		}
		if e.Targets["thread_id"] != threadID || e.Targets["campaign_id"] != campaignID {
			t.Errorf("targets = %v, want thread_id=%s campaign_id=%s", e.Targets, threadID, campaignID)
		}
		if strings.Contains(fmt.Sprintf("%+v", e), secretMsg) {
			t.Errorf("message payload leaked into audit event: %+v", e)
		}
	})

	t.Run("handler error records connect code and targets", func(t *testing.T) {
		t.Parallel()
		client, _, sink := newAuditedStreamProbeClient(t, &streamProbe{
			err: connect.NewError(connect.CodeFailedPrecondition, errors.New("no provider")),
		})
		stream, err := client.PlanningExchange(context.Background(), newReq())
		if err == nil {
			err = drainStream(stream)
		}
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("code = %v, want FailedPrecondition", err)
		}
		got := sink.all()
		if len(got) != 1 {
			t.Fatalf("events = %+v, want 1", got)
		}
		if got[0].Outcome != connect.CodeFailedPrecondition.String() || got[0].Targets["thread_id"] != threadID {
			t.Errorf("event = %+v, want failed_precondition with thread_id=%s", got[0], threadID)
		}
	})

	t.Run("handler panic records panic row and re-raises", func(t *testing.T) {
		t.Parallel()
		sink := &recordingSink{}
		op := operator()
		stack := auth.NewPolicy(
			fakeAuthN{users: map[string]storage.User{validToken: op}},
			fakeTenant{id: uuid.New()},
		).WithAudit(sink, auth.EdgeConfig{}).Stack()
		mux := http.NewServeMux()
		mux.Handle(managementv1connect.NewChatServiceHandler(&streamProbe{panicVal: "stream-boom"}, stack.HandlerOptions()...))

		payload := []byte(fmt.Sprintf(`{"campaignId":%q,"threadId":%q,"message":%q}`, campaignID, threadID, secretMsg))
		var framed bytes.Buffer
		framed.WriteByte(0) // uncompressed Connect envelope flag
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(payload)))
		framed.Write(lenBuf[:])
		framed.Write(payload)
		req := httptest.NewRequest(http.MethodPost, managementv1connect.ChatServicePlanningExchangeProcedure, &framed)
		req.Header.Set("Content-Type", "application/connect+json")
		req.Header.Set("Connect-Protocol-Version", "1")
		req.Header.Set("Cookie", auth.SessionCookieName+"="+validToken+"; "+auth.CSRFCookieName+"=csrf-token-value")
		req.Header.Set("X-CSRF-Token", "csrf-token-value")

		var rec any
		func() {
			defer func() { rec = recover() }()
			mux.ServeHTTP(httptest.NewRecorder(), req)
		}()
		if rec != "stream-boom" {
			t.Fatalf("recovered = %v, want stream-boom re-raised unchanged", rec)
		}
		got := sink.all()
		if len(got) != 1 || got[0].Outcome != storage.AuditOutcomePanic || got[0].Targets["thread_id"] != threadID {
			t.Fatalf("events = %+v, want one panic row with thread_id=%s", got, threadID)
		}
	})
}

type stubStreamConn struct {
	connect.StreamingHandlerConn
	spec   connect.Spec
	header http.Header
	peer   connect.Peer
	recv   func(any) error
}

func (s *stubStreamConn) Spec() connect.Spec          { return s.spec }
func (s *stubStreamConn) RequestHeader() http.Header  { return s.header }
func (s *stubStreamConn) Peer() connect.Peer          { return s.peer }
func (s *stubStreamConn) Receive(msg any) error       { return s.recv(msg) }

// A stream that ends before any message is received records no targets (#750).
func TestStreamingAudit_EndsBeforeFirstMessage_NoTargets(t *testing.T) {
	t.Parallel()
	sink := &recordingSink{}
	op := operator()
	interceptor := auth.NewPolicyInterceptor(
		auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: op}}, fakeTenant{id: uuid.New()}).
			WithAudit(sink, auth.EdgeConfig{}),
	)
	handler := interceptor.WrapStreamingHandler(func(_ context.Context, conn connect.StreamingHandlerConn) error {
		return conn.Receive(&managementv1.PlanningExchangeRequest{})
	})
	hdr := http.Header{}
	hdr.Set("Cookie", auth.SessionCookieName+"="+validToken+"; "+auth.CSRFCookieName+"=csrf-token-value")
	hdr.Set("X-CSRF-Token", "csrf-token-value")
	conn := &stubStreamConn{
		spec:   connect.Spec{Procedure: managementv1connect.ChatServicePlanningExchangeProcedure, StreamType: connect.StreamTypeServer},
		header: hdr,
		recv:   func(any) error { return io.EOF },
	}
	if err := handler(context.Background(), conn); !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v, want io.EOF", err)
	}
	got := sink.all()
	if len(got) != 1 || len(got[0].Targets) != 0 {
		t.Fatalf("events = %+v, want one row with no targets", got)
	}
}

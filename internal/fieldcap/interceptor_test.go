package fieldcap_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/fieldcap"
)

const (
	unaryProc  = "/glyphoxa.management.v1.CampaignService/CreateAgent"
	streamProc = "/glyphoxa.management.v1.ChatService/PlanningExchange"
)

// serve mounts a unary CreateAgent and a server-streaming PlanningExchange
// behind the fieldcap interceptor and reports whether each handler ran.
func serve(t *testing.T) (url string, unaryRan, streamRan *bool) {
	t.Helper()
	unaryRan, streamRan = new(bool), new(bool)
	opt := connect.WithInterceptors(fieldcap.NewInterceptor())
	mux := http.NewServeMux()
	mux.Handle(unaryProc, connect.NewUnaryHandler(unaryProc,
		func(context.Context, *connect.Request[managementv1.CreateAgentRequest]) (*connect.Response[managementv1.CreateAgentResponse], error) {
			*unaryRan = true
			return connect.NewResponse(&managementv1.CreateAgentResponse{}), nil
		}, opt))
	mux.Handle(streamProc, connect.NewServerStreamHandler(streamProc,
		func(_ context.Context, _ *connect.Request[managementv1.PlanningExchangeRequest], s *connect.ServerStream[managementv1.PlanningExchangeResponse]) error {
			*streamRan = true
			return s.Send(&managementv1.PlanningExchangeResponse{})
		}, opt))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL, unaryRan, streamRan
}

func wantCapRefusal(t *testing.T, err error, reason, field string) {
	t.Helper()
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want *connect.Error", err)
	}
	if ce.Code() != connect.CodeInvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument", ce.Code())
	}
	if got := ce.Meta().Get("Glyphoxa-Error-Reason"); got != reason {
		t.Fatalf("reason = %q, want %q", got, reason)
	}
	if got := ce.Meta().Get("Glyphoxa-Error-Field"); got != field {
		t.Fatalf("field header = %q, want %q", got, field)
	}
}

func TestInterceptor_UnaryOverCapRefusedBeforeHandler(t *testing.T) {
	url, ran, _ := serve(t)
	client := connect.NewClient[managementv1.CreateAgentRequest, managementv1.CreateAgentResponse](http.DefaultClient, url+unaryProc)

	_, err := client.CallUnary(context.Background(), connect.NewRequest(&managementv1.CreateAgentRequest{Persona: strings.Repeat("p", 8001)}))
	wantCapRefusal(t, err, "field_too_long", "persona")
	if *ran {
		t.Fatal("handler ran for an over-cap request")
	}

	_, err = client.CallUnary(context.Background(), connect.NewRequest(&managementv1.CreateAgentRequest{Aliases: make([]string, 17)}))
	wantCapRefusal(t, err, "too_many_items", "aliases")

	if _, err := client.CallUnary(context.Background(), connect.NewRequest(&managementv1.CreateAgentRequest{Name: "Flo"})); err != nil || !*ran {
		t.Fatalf("in-cap request: err=%v ran=%v", err, *ran)
	}
}

func TestInterceptor_StreamRefusedAtFirstReceive(t *testing.T) {
	url, _, ran := serve(t)
	client := connect.NewClient[managementv1.PlanningExchangeRequest, managementv1.PlanningExchangeResponse](http.DefaultClient, url+streamProc)

	stream, err := client.CallServerStream(context.Background(), connect.NewRequest(&managementv1.PlanningExchangeRequest{Message: strings.Repeat("m", 4097)}))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for stream.Receive() {
		t.Fatal("received a message for an over-cap request")
	}
	wantCapRefusal(t, stream.Err(), "field_too_long", "message")
	if *ran {
		t.Fatal("handler ran for an over-cap request")
	}

	stream, err = client.CallServerStream(context.Background(), connect.NewRequest(&managementv1.PlanningExchangeRequest{Message: "hi"}))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for stream.Receive() {
	}
	if err := stream.Err(); err != nil || !*ran {
		t.Fatalf("in-cap stream: err=%v ran=%v", err, *ran)
	}
}

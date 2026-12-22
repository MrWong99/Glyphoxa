package auth_test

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
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type stubVoiceService struct {
	managementv1connect.UnimplementedVoiceServiceHandler
}

func (stubVoiceService) TranscribeAudio(_ context.Context, _ *connect.Request[managementv1.TranscribeAudioRequest]) (*connect.Response[managementv1.TranscribeAudioResponse], error) {
	return connect.NewResponse(&managementv1.TranscribeAudioResponse{Text: "ok"}), nil
}

func (stubVoiceService) ReadAloud(_ context.Context, _ *connect.Request[managementv1.ReadAloudRequest]) (*connect.Response[managementv1.ReadAloudResponse], error) {
	return connect.NewResponse(&managementv1.ReadAloudResponse{}), nil
}

func TestAudioHandler_DedicatedReadCapAndPreBodyAuth(t *testing.T) {
	t.Parallel()
	policy := auth.NewPolicy(fakeAuthN{users: map[string]storage.User{validToken: operator()}}, fakeTenant{id: uuid.New()})
	stack := policy.Stack()
	path, h := stack.AudioHandler(
		func(opts ...connect.HandlerOption) (string, http.Handler) {
			return managementv1connect.NewVoiceServiceHandler(stubVoiceService{}, opts...)
		},
		managementv1connect.VoiceServiceTranscribeAudioProcedure,
	)

	mux := http.NewServeMux()
	mux.Handle(path, h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client := managementv1connect.NewVoiceServiceClient(srv.Client(), srv.URL, connect.WithProtoJSON())

	// Unauthenticated dictation is rejected before reading the body.
	_, err := client.TranscribeAudio(t.Context(), connect.NewRequest(&managementv1.TranscribeAudioRequest{
		Audio: make([]byte, 2<<20),
	}))
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated TranscribeAudio err = %v, want Unauthenticated", err)
	}

	// Authenticated 2 MiB dictation (JSON base64 ~2.67 MiB) succeeds under MaxAudioRequestBytes (3 MiB).
	req := signedIn(&managementv1.TranscribeAudioRequest{Audio: make([]byte, 2<<20)})
	if _, err := client.TranscribeAudio(t.Context(), req); err != nil {
		t.Fatalf("authenticated 2 MiB TranscribeAudio = %v, want success", err)
	}

	// Payload over MaxAudioRequestBytes (3 MiB) is rejected with ResourceExhausted.
	overReq := signedIn(&managementv1.TranscribeAudioRequest{Audio: make([]byte, auth.MaxAudioRequestBytes)})
	if _, err := client.TranscribeAudio(t.Context(), overReq); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("over-cap TranscribeAudio err = %v, want ResourceExhausted", err)
	}
}

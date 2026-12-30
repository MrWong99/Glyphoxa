package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
)

// tableActionProbes sends each Table Action a request its handler answers
// WITHOUT touching the store or the voice loop: a roll (which needs neither),
// and for the other five a request refused for its shape. A handler whose seam
// is not wired answers CodeUnimplemented before it looks at the request, so
// the code tells the two apart.
func tableActionProbes(client managementv1connect.SessionServiceClient) map[string]func(context.Context) (connect.Code, error) {
	code := func(err error) (connect.Code, error) {
		if err == nil {
			return 0, nil
		}
		return connect.CodeOf(err), err
	}
	agent := uuid.NewString()
	return map[string]func(context.Context) (connect.Code, error){
		"RollDice": func(ctx context.Context) (connect.Code, error) {
			resp, err := client.RollDice(ctx, connect.NewRequest(&managementv1.RollDiceRequest{Expression: "2d6"}))
			if err == nil && len(resp.Msg.GetRolls()) != 2 {
				return connect.CodeUnknown, nil
			}
			return code(err)
		},
		"Say": func(ctx context.Context) (connect.Code, error) {
			_, err := client.Say(ctx, connect.NewRequest(&managementv1.SayRequest{AgentId: agent, Text: " "}))
			return code(err)
		},
		"Direct": func(ctx context.Context) (connect.Code, error) {
			_, err := client.Direct(ctx, connect.NewRequest(&managementv1.DirectRequest{AgentId: agent, Note: "x", Turns: 99}))
			return code(err)
		},
		"SetPartyMarker": func(ctx context.Context) (connect.Code, error) {
			_, err := client.SetPartyMarker(ctx, connect.NewRequest(&managementv1.SetPartyMarkerRequest{PinId: uuid.NewString()}))
			return code(err)
		},
		"SetScene": func(ctx context.Context) (connect.Code, error) {
			_, err := client.SetScene(ctx, connect.NewRequest(&managementv1.SetSceneRequest{SceneId: "the pub"}))
			return code(err)
		},
		"SpeakRecap": func(ctx context.Context) (connect.Code, error) {
			_, err := client.SpeakRecap(ctx, connect.NewRequest(&managementv1.SpeakRecapRequest{Text: " "}))
			return code(err)
		},
		"PostRecap": func(ctx context.Context) (connect.Code, error) {
			_, err := client.PostRecap(ctx, connect.NewRequest(&managementv1.PostRecapRequest{Text: " ", ChannelId: "1"}))
			return code(err)
		},
		"ListRecordings": func(ctx context.Context) (connect.Code, error) {
			_, err := client.ListRecordings(ctx, connect.NewRequest(&managementv1.ListRecordingsRequest{VoiceSessionId: "not-a-uuid"}))
			return code(err)
		},
		"DeleteRecording": func(ctx context.Context) (connect.Code, error) {
			_, err := client.DeleteRecording(ctx, connect.NewRequest(&managementv1.DeleteRecordingRequest{Id: "not-a-uuid"}))
			return code(err)
		},
	}
}

// wantTableActionCodes is what a WIRED server answers the probes with.
var wantTableActionCodes = map[string]connect.Code{
	"RollDice":        0,
	"Say":             connect.CodeInvalidArgument,
	"Direct":          connect.CodeInvalidArgument,
	"SetPartyMarker":  connect.CodeInvalidArgument,
	"SetScene":        connect.CodeNotFound,
	"SpeakRecap":      connect.CodeInvalidArgument,
	"PostRecap":       connect.CodeInvalidArgument,
	"ListRecordings":  connect.CodeInvalidArgument,
	"DeleteRecording": connect.CodeInvalidArgument,
}

// serveSessionService mounts srv for a signed-in GM and returns its client.
func serveSessionService(t *testing.T, srv *rpc.SessionServer) managementv1connect.SessionServiceClient {
	t.Helper()
	tenantID := uuid.New()
	inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			return next(auth.WithTenant(ctx, tenantID), req)
		}
	})
	mux := http.NewServeMux()
	mux.Handle(srv.Handler(connect.WithInterceptors(inject)))
	httpSrv := httptest.NewServer(mux)
	t.Cleanup(httpSrv.Close)
	return managementv1connect.NewSessionServiceClient(http.DefaultClient, httpSrv.URL, connect.WithProtoJSON())
}

// TestWireTableActions_BothControlSurfaces pins the Table Actions (ADR-0070) on
// BOTH session controls the web tier can be handed: the in-process Manager of
// `all` Mode and the claim-plane IntentControl of a split deployment, where
// Say, Direct and SpeakRecap relay to the voice worker. The wiring is a list of
// setters, and a dropped one only shows as CodeUnimplemented when a GM uses it.
func TestWireTableActions_BothControlSurfaces(t *testing.T) {
	store, vd := unbackedVoiceDeps(nil)
	log := slog.New(slog.DiscardHandler)
	controls := map[string]sessionControl{
		"all mode":       vd.newManager(store, nil, wirenpc.Config{}, nil, log, false, vd.deps),
		"split web tier": session.NewIntentControl(store, log, session.IntentControlConfig{}),
	}
	for name, ctl := range controls {
		// Built as managementMounts builds it: the sharing seam, then the Table
		// Actions.
		sharer := rpc.NewDeploymentSharer(store, nil, log)
		srv := rpc.NewSessionServer(ctl, store, nil, log)
		srv.SetSharing(sharer, ctl, store)
		wireTableActions(srv, ctl, store, nil, sharer)

		for action, probe := range tableActionProbes(serveSessionService(t, srv)) {
			got, err := probe(context.Background())
			if got != wantTableActionCodes[action] {
				t.Errorf("%s: %s answered %v (%v), want %v: is its seam wired?", name, action, got, err, wantTableActionCodes[action])
			}
		}
	}
}

// TestTableActionProbes_TellAnUnwiredServerApart keeps the pin above honest: the
// same probes against a server with no Table Action seam all read
// CodeUnimplemented, so a wired answer there is not an accident of the probe.
func TestTableActionProbes_TellAnUnwiredServerApart(t *testing.T) {
	store, _ := unbackedVoiceDeps(nil)
	log := slog.New(slog.DiscardHandler)
	srv := rpc.NewSessionServer(session.NewIntentControl(store, log, session.IntentControlConfig{}), store, nil, log)

	for action, probe := range tableActionProbes(serveSessionService(t, srv)) {
		if got, err := probe(context.Background()); got != connect.CodeUnimplemented {
			t.Errorf("%s on an unwired server answered %v (%v), want unimplemented", action, got, err)
		}
	}
}

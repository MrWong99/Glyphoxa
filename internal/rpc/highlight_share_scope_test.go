package rpc_test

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
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// replayClient serves the SessionService with the highlight and sharing seams
// wired, for a GM of the world's Tenant with the request's Campaign Scope.
func (w *sessionScopeWorld) replayClient(t *testing.T, mgr *fakeSessionManager, hstore rpc.HighlightStore, replayer rpc.HighlightReplayer) managementv1connect.SessionServiceClient {
	t.Helper()
	inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx = auth.WithTenant(ctx, w.tenant)
			ctx = auth.WithUser(ctx, storage.User{DiscordUserID: "999"})
			if g, ok := req.Any().(interface{ GetCampaignId() string }); ok {
				id, _ := uuid.Parse(g.GetCampaignId())
				ctx = auth.WithCampaignScope(ctx, auth.NewCampaignScope(id))
			}
			return next(ctx, req)
		}
	})
	log := slog.New(slog.NewTextHandler(&w.logs, &slog.HandlerOptions{Level: slog.LevelError}))
	srv := rpc.NewSessionServer(mgr, w.store, nil, log)
	srv.SetHighlights(hstore, &fakeRPCBlobs{}, nil)
	srv.SetSharing(&fakeSharer{}, replayer, newFakeShareStore())
	mux := http.NewServeMux()
	mux.Handle(srv.Handler(connect.WithInterceptors(inject)))
	httpSrv := httptest.NewServer(mux)
	t.Cleanup(httpSrv.Close)
	return managementv1connect.NewSessionServiceClient(http.DefaultClient, httpSrv.URL, connect.WithProtoJSON())
}

func scopedReplayReq(id, campaignID string) *connect.Request[managementv1.ShareHighlightRequest] {
	return connect.NewRequest(&managementv1.ShareHighlightRequest{
		Id: id, CampaignId: campaignID,
		Mode: &managementv1.ShareHighlightRequest_VoiceReplay{VoiceReplay: true},
	})
}

// A voice replay scoped to campaign B never plays B's clip into the Tenant's
// live session of campaign A: refused as "no active voice session" for B,
// the replayer is never asked (#692).
func TestShareHighlight_ScopedReplayOtherCampaignRefused(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	hstore := newFakeHighlightStore(w.tenant)
	h := seedRPCHighlight(hstore, w.tenant, uuid.New(), w.b.ID, storage.HighlightPromoted)
	replayer := &fakeReplayer{}
	_, err := w.replayClient(t, w.liveA(), hstore, replayer).ShareHighlight(context.Background(), scopedReplayReq(h.ID.String(), w.b.ID.String()))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "no_active_session" {
		t.Fatalf("err = %v (reason %q), want FailedPrecondition no_active_session", err, errorReason(err))
	}
	if len(replayer.clipKeys) != 0 {
		t.Fatalf("replayer played %v, want nothing", replayer.clipKeys)
	}
}

// A voice replay scoped to the live session's own Campaign plays the clip.
func TestShareHighlight_ScopedReplaySameCampaignPlays(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	hstore := newFakeHighlightStore(w.tenant)
	h := seedRPCHighlight(hstore, w.tenant, uuid.New(), w.a.ID, storage.HighlightPromoted)
	replayer := &fakeReplayer{}
	if _, err := w.replayClient(t, w.liveA(), hstore, replayer).ShareHighlight(context.Background(), scopedReplayReq(h.ID.String(), w.a.ID.String())); err != nil {
		t.Fatalf("ShareHighlight: %v", err)
	}
	if len(replayer.clipKeys) != 1 || replayer.clipKeys[0] != h.ClipKey {
		t.Fatalf("replayer clip keys = %v, want [%s]", replayer.clipKeys, h.ClipKey)
	}
}

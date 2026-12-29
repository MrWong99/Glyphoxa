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
	"github.com/MrWong99/Glyphoxa/internal/discordshare"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type fakeTextChannelLister struct {
	channels []discordshare.Channel
	err      error
}

func (f *fakeTextChannelLister) ListTextChannels(context.Context) ([]discordshare.Channel, error) {
	return f.channels, f.err
}

func TestUpdateCampaign_SceneDiscordChannelID(t *testing.T) {
	t.Parallel()
	tenantID, campID := uuid.New(), uuid.New()
	validCh := "123456789012345678"
	foreignCh := "987654321098765432"

	newClient := func(st *fakeManagementStore, lister rpc.TextChannelLister, asGuest bool) managementv1connect.CampaignServiceClient {
		srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: st, Campaigns: st})
		if lister != nil {
			srv.SetTextChannels(lister)
		}
		inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				ctx = auth.WithTenant(ctx, tenantID)
				if asGuest {
					ctx = auth.WithGuest(ctx, auth.GuestScope{CampaignID: campID})
				}
				return next(ctx, req)
			}
		})
		mux := http.NewServeMux()
		mux.Handle(srv.Handler(connect.WithInterceptors(inject)))
		httpSrv := httptest.NewServer(mux)
		t.Cleanup(httpSrv.Close)
		return managementv1connect.NewCampaignServiceClient(http.DefaultClient, httpSrv.URL, connect.WithProtoJSON())
	}

	st := newFakeManagementStore()
	st.campaignsByID[campID] = storage.Campaign{ID: campID, TenantID: tenantID, Name: "Curse of Strahd"}
	st.campaign = st.campaignsByID[campID]
	lister := &fakeTextChannelLister{
		channels: []discordshare.Channel{{ID: validCh, Name: "scene-art"}},
	}
	client := newClient(st, lister, false)
	ctx := context.Background()

	// Set valid linked channel.
	resp, err := client.UpdateCampaign(ctx, connect.NewRequest(&managementv1.UpdateCampaignRequest{
		Id:                    campID.String(),
		Name:                  "Curse of Strahd",
		SceneDiscordChannelId: &validCh,
	}))
	if err != nil {
		t.Fatalf("UpdateCampaign(valid channel): %v", err)
	}
	if resp.Msg.GetCampaign().GetSceneDiscordChannelId() != validCh {
		t.Fatalf("got channel = %q, want %q", resp.Msg.GetCampaign().GetSceneDiscordChannelId(), validCh)
	}

	// Omitting scene_discord_channel_id leaves existing value unchanged.
	resp, err = client.UpdateCampaign(ctx, connect.NewRequest(&managementv1.UpdateCampaignRequest{
		Id:   campID.String(),
		Name: "Curse of Strahd",
	}))
	if err != nil {
		t.Fatalf("UpdateCampaign(omitted): %v", err)
	}
	if resp.Msg.GetCampaign().GetSceneDiscordChannelId() != validCh {
		t.Fatalf("omitted field wiped channel: got %q, want %q", resp.Msg.GetCampaign().GetSceneDiscordChannelId(), validCh)
	}

	// Guest calling GetActiveCampaign must NOT see scene_discord_channel_id.
	guestClient := newClient(st, lister, true)
	gResp, err := guestClient.GetActiveCampaign(ctx, connect.NewRequest(&managementv1.GetActiveCampaignRequest{}))
	if err != nil {
		t.Fatalf("GetActiveCampaign(guest): %v", err)
	}
	if got := gResp.Msg.GetCampaign().GetSceneDiscordChannelId(); got != "" {
		t.Errorf("guest GetActiveCampaign leaked scene_discord_channel_id = %q", got)
	}

	// Non-snowflake is rejected with InvalidArgument.
	bad := "not-a-snowflake"
	if _, err := client.UpdateCampaign(ctx, connect.NewRequest(&managementv1.UpdateCampaignRequest{
		Id: campID.String(), Name: "Curse of Strahd", SceneDiscordChannelId: &bad,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("non-snowflake err = %v, want InvalidArgument", err)
	}

	// Cross-tenant / unlinked channel (ADR-0057) is rejected with InvalidArgument.
	if _, err := client.UpdateCampaign(ctx, connect.NewRequest(&managementv1.UpdateCampaignRequest{
		Id: campID.String(), Name: "Curse of Strahd", SceneDiscordChannelId: &foreignCh,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("foreign channel err = %v, want InvalidArgument", err)
	}

	// Unlinked guild returns FailedPrecondition.
	unlinkedClient := newClient(st, &fakeTextChannelLister{err: rpc.ErrNoGuildLinked}, false)
	if _, err := unlinkedClient.UpdateCampaign(ctx, connect.NewRequest(&managementv1.UpdateCampaignRequest{
		Id: campID.String(), Name: "Curse of Strahd", SceneDiscordChannelId: &validCh,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("unlinked guild err = %v, want FailedPrecondition", err)
	}

	// Clearing with "" succeeds even without a guild linked.
	empty := ""
	resp, err = unlinkedClient.UpdateCampaign(ctx, connect.NewRequest(&managementv1.UpdateCampaignRequest{
		Id: campID.String(), Name: "Curse of Strahd", SceneDiscordChannelId: &empty,
	}))
	if err != nil {
		t.Fatalf("UpdateCampaign(clear): %v", err)
	}
	if resp.Msg.GetCampaign().GetSceneDiscordChannelId() != "" {
		t.Fatalf("clear left channel = %q", resp.Msg.GetCampaign().GetSceneDiscordChannelId())
	}
}

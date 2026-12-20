package rpc_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/disgoorg/snowflake/v2"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/presence"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
)

type voiceMemberLogCapture struct {
	mu      sync.Mutex
	records []slog.Record
}

func (c *voiceMemberLogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *voiceMemberLogCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	c.records = append(c.records, r.Clone())
	c.mu.Unlock()
	return nil
}
func (c *voiceMemberLogCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *voiceMemberLogCapture) WithGroup(string) slog.Handler      { return c }

func (c *voiceMemberLogCapture) aboveDebug() []slog.Record {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []slog.Record
	for _, r := range c.records {
		if r.Level > slog.LevelDebug {
			out = append(out, r)
		}
	}
	return out
}

// voiceMembersClient builds a CampaignService client whose server has an optional
// member lister wired (nil = no standing presence). The Players panel picker
// (#279) reads ListDiscordVoiceMembers, which must degrade to an empty list — not
// an error — whenever the Bot can't answer, so the UI falls back to free-text.
// The RPC touches no store slice, so the server composes empty CampaignStores (#445).
func voiceMembersClient(
	t *testing.T,
	lister func(ctx context.Context) ([]presence.Member, error),
) managementv1connect.CampaignServiceClient {
	t.Helper()
	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{})
	if lister != nil {
		srv.SetMemberLister(lister)
	}
	return campaignClientServe(t, srv)
}

// A nil lister (no standing presence) or a lister failure (offline Bot) yields an
// empty list and NO error — the picker degrades to free-text snowflake entry.
func TestListDiscordVoiceMembers_BotOffline_EmptyNoError(t *testing.T) {
	t.Parallel()

	t.Run("nil lister", func(t *testing.T) {
		t.Parallel()
		client := voiceMembersClient(t, nil)
		resp, err := client.ListDiscordVoiceMembers(context.Background(),
			connect.NewRequest(&managementv1.ListDiscordVoiceMembersRequest{}))
		if err != nil {
			t.Fatalf("ListDiscordVoiceMembers: unexpected error %v", err)
		}
		if got := resp.Msg.GetMembers(); len(got) != 0 {
			t.Errorf("members = %v, want empty", got)
		}
	})

	t.Run("lister error", func(t *testing.T) {
		t.Parallel()
		client := voiceMembersClient(t, func(context.Context) ([]presence.Member, error) {
			return nil, errors.New("bot offline")
		})
		resp, err := client.ListDiscordVoiceMembers(context.Background(),
			connect.NewRequest(&managementv1.ListDiscordVoiceMembersRequest{}))
		if err != nil {
			t.Fatalf("ListDiscordVoiceMembers: unexpected error %v", err)
		}
		if got := resp.Msg.GetMembers(); len(got) != 0 {
			t.Errorf("members = %v, want empty", got)
		}
	})
}

// A lister returning members maps each onto the wire type: snowflake id as a
// decimal string, display name, and avatar url.
func TestListDiscordVoiceMembers_MapsMembers(t *testing.T) {
	t.Parallel()

	client := voiceMembersClient(t, func(context.Context) ([]presence.Member, error) {
		return []presence.Member{
			{ID: snowflake.ID(111111111111111111), DisplayName: "Aravel", AvatarURL: "https://cdn/a.png"},
			{ID: snowflake.ID(222222222222222222), DisplayName: "Borin", AvatarURL: ""},
		}, nil
	})

	resp, err := client.ListDiscordVoiceMembers(context.Background(),
		connect.NewRequest(&managementv1.ListDiscordVoiceMembersRequest{}))
	if err != nil {
		t.Fatalf("ListDiscordVoiceMembers: %v", err)
	}
	got := resp.Msg.GetMembers()
	if len(got) != 2 {
		t.Fatalf("members len = %d, want 2", len(got))
	}
	if got[0].GetDiscordUserId() != "111111111111111111" {
		t.Errorf("member[0] id = %q, want 111111111111111111", got[0].GetDiscordUserId())
	}
	if got[0].GetDisplayName() != "Aravel" {
		t.Errorf("member[0] display_name = %q, want Aravel", got[0].GetDisplayName())
	}
	if got[0].GetAvatarUrl() != "https://cdn/a.png" {
		t.Errorf("member[0] avatar_url = %q", got[0].GetAvatarUrl())
	}
	if got[1].GetDiscordUserId() != "222222222222222222" {
		t.Errorf("member[1] id = %q, want 222222222222222222", got[1].GetDiscordUserId())
	}
}

// TestListDiscordVoiceMembers_Logging verifies #747: an empty idle result
// (nil, nil) emits no log line above Debug, while a malformed non-empty channel
// id error still emits a WARN log.
func TestListDiscordVoiceMembers_Logging(t *testing.T) {
	t.Parallel()

	t.Run("empty default channel logs nothing above debug", func(t *testing.T) {
		t.Parallel()
		logs := &voiceMemberLogCapture{}
		srv := rpc.NewCampaignServerWith(rpc.CampaignStores{})
		srv.SetLogger(slog.New(logs))
		srv.SetMemberLister(func(context.Context) ([]presence.Member, error) {
			return nil, nil
		})
		client := campaignClientServe(t, srv)

		resp, err := client.ListDiscordVoiceMembers(context.Background(),
			connect.NewRequest(&managementv1.ListDiscordVoiceMembersRequest{}))
		if err != nil {
			t.Fatalf("ListDiscordVoiceMembers: unexpected error %v", err)
		}
		if len(resp.Msg.GetMembers()) != 0 {
			t.Fatalf("members = %v, want empty", resp.Msg.GetMembers())
		}
		if got := logs.aboveDebug(); len(got) != 0 {
			t.Fatalf("unexpected log record(s) above Debug: %+v", got)
		}
	})

	t.Run("malformed non-empty channel still warns", func(t *testing.T) {
		t.Parallel()
		logs := &voiceMemberLogCapture{}
		srv := rpc.NewCampaignServerWith(rpc.CampaignStores{})
		srv.SetLogger(slog.New(logs))
		srv.SetMemberLister(func(context.Context) ([]presence.Member, error) {
			return nil, errors.New(`parse voice channel id "bad": invalid snowflake`)
		})
		client := campaignClientServe(t, srv)

		resp, err := client.ListDiscordVoiceMembers(context.Background(),
			connect.NewRequest(&managementv1.ListDiscordVoiceMembersRequest{}))
		if err != nil {
			t.Fatalf("ListDiscordVoiceMembers: unexpected error %v", err)
		}
		if len(resp.Msg.GetMembers()) != 0 {
			t.Fatalf("members = %v, want empty", resp.Msg.GetMembers())
		}
		got := logs.aboveDebug()
		if len(got) != 1 || got[0].Level != slog.LevelWarn {
			t.Fatalf("logs above Debug = %+v, want exactly 1 WARN record", got)
		}
	})
}

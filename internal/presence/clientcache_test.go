package presence

import (
	"context"
	"encoding/base64"
	"log/slog"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	gxvoice "github.com/MrWong99/Glyphoxa/pkg/voice"
)

// TestDefaultClientBuilder_KeepsVoiceStates builds the standing client from the
// REAL option list and checks that its cache keeps voice states. disgo keeps
// nothing by default: with the GuildVoiceStates intent alone the gateway
// delivers who sits in which voice channel and the client throws it away, so
// the member picker lists nobody and a Planning Call's opening — which reads
// this same client's cache in a session that borrows it — never finds the GM.
func TestDefaultClientBuilder_KeepsVoiceStates(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	token := base64.RawStdEncoding.EncodeToString([]byte(snowflake.ID(42).String())) + ".x.y"
	build := defaultClientBuilder(NewRegistry(nil, log), log,
		func(*bot.Client, error) {},
		func(string) []bot.ConfigOpt {
			// disgo's default REST rate limiter starts a goroutine it never stops.
			return []bot.ConfigOpt{bot.WithRestClientConfigOpts(rest.WithRateLimiter(rest.NewNoopRateLimiter()))}
		},
		func() bot.ConfigOpt { return gxvoice.TransportOption(log, nil) })

	client, err := build(token)
	if err != nil {
		t.Fatalf("build the standing client: %v", err)
	}
	t.Cleanup(func() { client.Close(context.Background()) })

	if flags := client.Caches.CacheFlags(); !flags.Has(cache.FlagVoiceStates) {
		t.Fatalf("the standing client's cache flags = %v, want the voice-state flag", flags)
	}
	guild, channel, user := snowflake.ID(10), snowflake.ID(20), snowflake.ID(30)
	client.Caches.AddVoiceState(discord.VoiceState{GuildID: guild, ChannelID: &channel, UserID: user})
	got, ok := client.Caches.VoiceState(guild, user)
	if !ok || got.ChannelID == nil || *got.ChannelID != channel {
		t.Errorf("the standing client's cache dropped a voice state (found %v: %+v)", ok, got)
	}
}

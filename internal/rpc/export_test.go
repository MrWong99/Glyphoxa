package rpc

import (
	"context"
	"log/slog"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/discordshare"
)

// SetShareSeamsForTest overrides the Discord REST seams so a test drives the
// DeploymentSharer against fakes instead of the live Discord API (#310).
// ValidAssistPrompt exposes the prompt gate so its rune-vs-byte rule is pinned
// without driving a whole GeneratePersona call.
var ValidAssistPrompt = validAssistPrompt

func (d *DeploymentSharer) SetShareSeamsForTest(
	list func(ctx context.Context, token, guildID string, log *slog.Logger) ([]discordshare.Channel, error),
	post func(ctx context.Context, token, channelID, caption, filename, contentType string, data []byte, log *slog.Logger) error,
) {
	d.listFn = list
	d.postFn = post
}

// SetPostTextSeamForTest overrides the text-message REST seam so a test drives
// PostText against a fake instead of the live Discord API.
func (d *DeploymentSharer) SetPostTextSeamForTest(
	post func(ctx context.Context, token, channelID, content string, log *slog.Logger) error,
) {
	d.postTextFn = post
}

// SetMemberSeamForTest overrides the guild-member REST seam so a test decides
// whether PostText's caller is in the linked guild without dialing Discord.
func (d *DeploymentSharer) SetMemberSeamForTest(
	member func(ctx context.Context, token, guildID, userID string, log *slog.Logger) error,
) {
	d.memberFn = member
}

// SetVoiceListSeamForTest overrides the voice-channel REST seam so a test
// drives ListVoiceChannels against a fake instead of the live Discord API.
func (d *DeploymentSharer) SetVoiceListSeamForTest(
	list func(ctx context.Context, token, guildID string, log *slog.Logger) ([]discordshare.Channel, error),
) {
	d.listVoiceFn = list
}

// SetGuildProofForTest overrides the #504 guild-admin proof seam so unit tests
// drive SaveDiscordSettings without dialing Discord, mirroring the resolveInvite
// seam pattern.
func (s *ProviderServer) SetGuildProofForTest(fn func(ctx context.Context, token, guildID, userID string) error) {
	s.checkGuildAdmin = func(ctx context.Context, token, guildID, userID string) (string, error) {
		return "", fn(ctx, token, guildID, userID)
	}
}

// SetEnvLookupForTest overrides the deployment env read behind
// provided_by_platform (W9) so a test pins which Platform Keys exist.
func (s *ProviderServer) SetEnvLookupForTest(fn func(string) string) {
	s.lookupEnv = fn
}

// SetVoiceChannelCheckForTest overrides the R9 Default-Voice-Channel-in-guild
// seam so SaveDiscordSettings never dials Discord in unit tests.
func (s *ProviderServer) SetVoiceChannelCheckForTest(fn func(ctx context.Context, token, guildID, channelID string) (bool, error)) {
	s.voiceChannelInGuild = fn
}

// GMText exposes the GM-facing sentinel-text rewrite.
var GMText = gmText

// SetClockForTest pins the AdminServer's clock so invitation expiry and
// liveness are asserted against a known instant.
func (s *AdminServer) SetClockForTest(now func() time.Time) { s.now = now }

// SetAccessClockAndMintForTest pins the Campaign Guest module's clock and its
// invitation-token mint, so a minted link's expiry and token are asserted
// against known values.
func (s *CampaignServer) SetAccessClockAndMintForTest(now func() time.Time, mint func() (string, error)) {
	s.now = now
	s.mint = mint
}

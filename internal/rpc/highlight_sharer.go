package rpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/discordguild"
	"github.com/MrWong99/Glyphoxa/internal/discordmsg"
	"github.com/MrWong99/Glyphoxa/internal/discordrest"
	"github.com/MrWong99/Glyphoxa/internal/discordshare"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
)

// DeploymentSharer is the production [HighlightSharer] (#310): it resolves the
// Discord Bot token + guild from the request Tenant's deployment config (#489 —
// tenant-scoped, never the global-latest read) and its cipher, then makes the
// plain net/http Discord REST calls via internal/discordshare (ADR-0047 — never
// disgo's rest client). A missing/unsaved token is [ErrNoDiscordToken], which the
// RPC renders as "save a Discord Bot token first".
type DeploymentSharer struct {
	deps   deploymentReader
	cipher *crypto.Cipher
	log    *slog.Logger
	// envToken is the deployment's central Bot token (env DISCORD_BOT_TOKEN),
	// the fallback rung when the Tenant has no saved BYOK token (ADR-0057
	// central Bot-token mode); wired via SetEnvBotToken. Empty = no fallback.
	envToken string

	// listFn / listVoiceFn / postFn / postTextFn / memberFn are seams so tests
	// point the Discord calls at a fake server; they default to the live
	// discordshare functions and discordguild.CheckMember.
	listFn      func(ctx context.Context, token, guildID string, log *slog.Logger) ([]discordshare.Channel, error)
	listVoiceFn func(ctx context.Context, token, guildID string, log *slog.Logger) ([]discordshare.Channel, error)
	postFn      func(ctx context.Context, token, channelID, caption, filename, contentType string, data []byte, log *slog.Logger) error
	postTextFn  func(ctx context.Context, token, channelID, content string, log *slog.Logger) error
	memberFn    func(ctx context.Context, token, guildID, userID string, log *slog.Logger) error
}

// deploymentReader is the narrow store surface DeploymentSharer needs; *storage.Store
// satisfies it. The read is tenant-scoped (#489), resolved from the request ctx.
type deploymentReader interface {
	GetDeploymentConfig(ctx context.Context, tenantID uuid.UUID) (storage.DeploymentConfig, error)
}

// NewDeploymentSharer builds the production sharer over deps + cipher. A nil cipher
// makes every share fail with ErrNoDiscordToken (a sealed token cannot be opened),
// matching the keyless-degradation posture. log may be nil.
func NewDeploymentSharer(deps deploymentReader, cipher *crypto.Cipher, log *slog.Logger) *DeploymentSharer {
	if log == nil {
		log = slog.Default()
	}
	return &DeploymentSharer{
		deps:        deps,
		cipher:      cipher,
		log:         log,
		listFn:      discordshare.ListTextChannels,
		listVoiceFn: discordshare.ListVoiceChannels,
		postFn:      discordshare.PostFile,
		postTextFn:  discordshare.PostMessage,
		memberFn:    discordguild.CheckMember,
	}
}

// SetEnvBotToken hands the sharer the deployment's central Bot token (env
// DISCORD_BOT_TOKEN) as the fallback rung of its token ladder, mirroring
// ProviderServer.SetEnvBotToken. Without it a central-token Tenant (ADR-0057:
// guild linked, no saved per-tenant token) could START sessions — Manager.Start
// resolves the same ladder — but could not LIST channels, so the Session
// screen's picker and the Highlight share dialog silently failed with "save a
// Discord Bot token first" on exactly the deployments where saving one is not
// required.
func (d *DeploymentSharer) SetEnvBotToken(token string) {
	d.envToken = token
}

// resolve resolves the request Tenant's Bot token under the SAME hybrid policy
// a session start uses (#87, ADR-0057: the Tenant's resolved Bot) — the saved
// BYOK token when one exists, else the deployment's central env token — and
// reads the linked guild id. Neither token resolving is ErrNoDiscordToken
// ("save a Discord Bot token first", now accurate: there is no env token
// either). A REAL saved token that cannot be opened (no cipher, undecryptable)
// stays a hard error, never a silent env fall-through (the wirenpc AC3
// posture). A missing Tenant in ctx is ErrNoDiscordToken too (the path is
// behind the auth stack, so this only guards a mis-wired test).
func (d *DeploymentSharer) resolve(ctx context.Context) (token, guildID string, err error) {
	tenantID, ok := auth.TenantID(ctx)
	if !ok {
		return "", "", ErrNoDiscordToken
	}
	dep, derr := d.deps.GetDeploymentConfig(ctx, tenantID)
	if derr != nil && !errors.Is(derr, storage.ErrNotFound) {
		return "", "", derr
	}
	// ErrNotFound leaves dep zero: an empty last4 resolves straight to the env
	// token, exactly as a session start would for that Tenant.
	tok, rerr := wirenpc.ResolveDiscordToken(d.cipher, dep.DiscordBotTokenLast4, dep.DiscordBotTokenCiphertext, d.envToken)
	if rerr != nil {
		return "", "", rerr
	}
	if tok == "" {
		return "", "", ErrNoDiscordToken
	}
	return tok, dep.GuildID, nil
}

// ListTextChannels implements [HighlightSharer]. An unlinked guild is
// [ErrNoGuildLinked] — with the env-token rung a token can resolve for a
// Tenant that never linked a server, and "save a Discord Bot token first"
// would be the wrong advice for that state.
func (d *DeploymentSharer) ListTextChannels(ctx context.Context) ([]discordshare.Channel, error) {
	token, guildID, err := d.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if guildID == "" {
		return nil, ErrNoGuildLinked
	}
	return d.listFn(ctx, token, guildID, d.log)
}

// ListVoiceChannels implements [VoiceChannelLister]: the linked guild's voice
// channels for the Session screen's channel picker, resolved with the same
// tenant-scoped token + guild read as the text-channel list.
func (d *DeploymentSharer) ListVoiceChannels(ctx context.Context) ([]discordshare.Channel, error) {
	token, guildID, err := d.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if guildID == "" {
		return nil, ErrNoGuildLinked
	}
	return d.listVoiceFn(ctx, token, guildID, d.log)
}

// PostClip implements [HighlightSharer]. The destination is re-validated against
// the linked guild on every share — the channel picker is the SPA's convenience,
// not the tenancy boundary: with a shared central Bot token (ADR-0057) the token
// alone can reach any Tenant's guild, so a channel id that is not one of THIS
// Tenant's text channels is [ErrChannelNotLinked], and a Tenant that never linked
// a server is [ErrNoGuildLinked].
func (d *DeploymentSharer) PostClip(ctx context.Context, channelID, caption, filename, contentType string, data []byte) error {
	token, guildID, err := d.resolve(ctx)
	if err != nil {
		return err
	}
	if guildID == "" {
		return ErrNoGuildLinked
	}
	channels, err := d.listFn(ctx, token, guildID, d.log)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(channels, func(c discordshare.Channel) bool { return c.ID == channelID }) {
		return ErrChannelNotLinked
	}
	return d.postFn(ctx, token, channelID, caption, filename, contentType, data, d.log)
}

// PostText implements [RecapPoster]: it posts text to channelID as plain
// messages, the body `/glyphoxa recap` posts for its public delivery (the Recap
// itself, no header). A text over Discord's per-message cap is split into
// ordered messages (discordmsg.Split), never truncated. It returns how many
// messages were posted; on a failure that count says how much of the text is
// already in the channel, and nothing further is sent.
//
// Two checks run on every call, before anything is posted:
//
//   - The caller. discordUserID must be a member of the linked guild right now
//     ([ErrNotGuildMember] otherwise). The guild link itself is proven once, at
//     save time (ADR-0058), and the text is the caller's, so without this a
//     saver who was since removed from the server could still have the Bot
//     write there. Membership is the bar, not Manage Server: every GM of the
//     Tenant may post a Recap, as with `/glyphoxa recap` on Discord. This is
//     one REST call per post, not the standing re-verification ADR-0058
//     rejected.
//   - The destination, exactly as [DeploymentSharer.PostClip] checks it and for
//     the same reason: on a central-token deployment (ADR-0057) the one Bot can
//     write in every Tenant's server, so a channel id that is not one of THIS
//     Tenant's text channels is [ErrChannelNotLinked], and a Tenant that never
//     linked a server is [ErrNoGuildLinked].
//
// The channels are listed first, which establishes that the Bot can read the
// guild (so a 404 on the member read means the caller, not the Bot), and the
// caller is checked before the channel id is, so a non-member learns nothing
// about which channels exist. The Bot's own permission in the channel is left
// to Discord: a channel it may not write in refuses the post.
//
// A Discord call that got no answer is wrapped in [ErrDiscordUnreachable]. The
// text is never logged.
func (d *DeploymentSharer) PostText(ctx context.Context, discordUserID, channelID, text string) (posted int, err error) {
	token, guildID, err := d.resolve(ctx)
	if err != nil {
		return 0, err
	}
	if guildID == "" {
		return 0, ErrNoGuildLinked
	}
	channels, err := d.listFn(ctx, token, guildID, d.log)
	if err != nil {
		return 0, discordCallErr(err)
	}
	if err := d.requireMember(ctx, token, guildID, discordUserID); err != nil {
		return 0, err
	}
	if !slices.ContainsFunc(channels, func(c discordshare.Channel) bool { return c.ID == channelID }) {
		return 0, ErrChannelNotLinked
	}
	for _, part := range discordmsg.Split(text, discordmsg.Limit) {
		if err := d.postTextFn(ctx, token, channelID, part, d.log); err != nil {
			return posted, discordCallErr(err)
		}
		posted++
	}
	return posted, nil
}

// requireMember is PostText's caller check: nil when userID is a member of
// guildID now, [ErrNotGuildMember] when it is not or is empty. A check that
// could not decide never passes, and keeps the meaning the RPC maps: the Bot
// losing the guild between the two calls is [discordshare.ErrNoAccess], a
// status Discord answered is a [*discordshare.APIError], no answer is
// [ErrDiscordUnreachable].
func (d *DeploymentSharer) requireMember(ctx context.Context, token, guildID, userID string) error {
	if userID == "" {
		return ErrNotGuildMember
	}
	err := d.memberFn(ctx, token, guildID, userID, d.log)
	var statusErr *discordrest.StatusError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, discordguild.ErrUserNotInGuild):
		return ErrNotGuildMember
	case errors.Is(err, discordguild.ErrBotNotInGuild):
		return discordshare.ErrNoAccess
	case errors.As(err, &statusErr):
		return &discordshare.APIError{Op: "read guild member", Status: statusErr.Status}
	default:
		return fmt.Errorf("%w: %w", ErrDiscordUnreachable, err)
	}
}

// discordCallErr marks a failed Discord call that carries no answer from
// Discord as [ErrDiscordUnreachable]; an answer (an *APIError, ErrNoAccess) is
// returned as it is.
func discordCallErr(err error) error {
	var apiErr *discordshare.APIError
	if errors.As(err, &apiErr) || errors.Is(err, discordshare.ErrNoAccess) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrDiscordUnreachable, err)
}

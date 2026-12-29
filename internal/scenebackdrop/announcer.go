package scenebackdrop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/discordshare"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
)

// AnnouncerStore is the narrow storage read surface [DiscordAnnouncer] needs.
// *storage.Store satisfies it.
type AnnouncerStore interface {
	GetCampaignInTenant(ctx context.Context, tenantID, id uuid.UUID) (storage.Campaign, error)
	GetDeploymentConfig(ctx context.Context, tenantID uuid.UUID) (storage.DeploymentConfig, error)
}

// DiscordAnnouncer posts a spoiler-free Scene announcement and backdrop image
// to the Campaign's configured Discord text channel on live Scene switches.
//
// Security & robustness invariants:
//   - Spoiler-free caption: posts ONLY "**Scene: <name>**" (never GM notes or
//     the NPC line-up), with all mentions suppressed by discordshare.PostFile.
//   - Multi-tenant guild boundary (ADR-0057): re-validates that the configured
//     channelID belongs to the Tenant's currently linked Discord guild before
//     posting, preventing cross-guild posting even if the guild link changed.
//   - Bounded memory: enforces discordshare.MaxUploadBytes (8 MiB) via both
//     blob metadata pre-check and io.LimitReader; oversize images are logged
//     at Warn and skipped rather than failing or allocating unbounded memory.
//   - Best-effort: every failure is logged and swallowed so Discord outages
//     never affect live voice sessions.
type DiscordAnnouncer struct {
	store    AnnouncerStore
	blobs    blob.Store
	cipher   *crypto.Cipher
	envToken string
	log      *slog.Logger

	listChannelsFn func(ctx context.Context, token, guildID string, log *slog.Logger) ([]discordshare.Channel, error)
	postFileFn     func(ctx context.Context, token, channelID, caption, filename, contentType string, data []byte, log *slog.Logger) error
}

// NewDiscordAnnouncer constructs the production Scene backdrop announcer.
func NewDiscordAnnouncer(store AnnouncerStore, blobs blob.Store, cipher *crypto.Cipher, envToken string, log *slog.Logger) *DiscordAnnouncer {
	if log == nil {
		log = slog.Default()
	}
	return &DiscordAnnouncer{
		store:          store,
		blobs:          blobs,
		cipher:         cipher,
		envToken:       envToken,
		log:            log,
		listChannelsFn: discordshare.ListTextChannels,
		postFileFn:     discordshare.PostFile,
	}
}

// AnnounceScene posts the Scene's name and backdrop image to the Campaign's
// configured Discord text channel, if configured and valid.
func (a *DiscordAnnouncer) AnnounceScene(ctx context.Context, tenantID, campaignID uuid.UUID, sceneName, blobKey string) {
	if a == nil || a.store == nil || a.blobs == nil || blobKey == "" {
		return
	}
	campaign, err := a.store.GetCampaignInTenant(ctx, tenantID, campaignID)
	if err != nil {
		a.log.Warn("scene discord auto-post: load campaign failed", "campaign_id", campaignID, "err", err)
		return
	}
	channelID := strings.TrimSpace(campaign.SceneDiscordChannelID)
	if channelID == "" {
		return
	}

	dep, derr := a.store.GetDeploymentConfig(ctx, tenantID)
	if derr != nil && !errors.Is(derr, storage.ErrNotFound) {
		a.log.Warn("scene discord auto-post: load deployment config failed", "tenant_id", tenantID, "err", derr)
		return
	}
	if dep.GuildID == "" {
		a.log.Warn("scene discord auto-post: no Discord guild linked; skipping", "tenant_id", tenantID, "campaign_id", campaignID)
		return
	}
	token, rerr := wirenpc.ResolveDiscordToken(a.cipher, dep.DiscordBotTokenLast4, dep.DiscordBotTokenCiphertext, a.envToken)
	if rerr != nil || token == "" {
		a.log.Warn("scene discord auto-post: Discord bot token unavailable; skipping", "tenant_id", tenantID, "err", rerr)
		return
	}

	// Enforce the multi-tenant guild boundary (ADR-0057): the target channel
	// must belong to THIS Tenant's linked guild before we upload anything.
	channels, cerr := a.listChannelsFn(ctx, token, dep.GuildID, a.log)
	if cerr != nil {
		a.log.Warn("scene discord auto-post: list guild text channels failed", "tenant_id", tenantID, "guild_id", dep.GuildID, "err", cerr)
		return
	}
	if !slices.ContainsFunc(channels, func(c discordshare.Channel) bool { return c.ID == channelID }) {
		a.log.Warn("scene discord auto-post: configured channel is not in linked guild; skipping",
			"tenant_id", tenantID, "campaign_id", campaignID, "channel_id", channelID)
		return
	}

	rc, meta, berr := a.blobs.Get(ctx, blobKey)
	if errors.Is(berr, blob.ErrNotFound) {
		a.log.Debug("scene discord auto-post: backdrop blob missing; skipping", "campaign_id", campaignID)
		return
	}
	if berr != nil {
		a.log.Warn("scene discord auto-post: read backdrop blob failed", "campaign_id", campaignID, "err", berr)
		return
	}
	defer rc.Close()

	if meta.Size > discordshare.MaxUploadBytes {
		a.log.Warn("scene discord auto-post: backdrop exceeds Discord upload limit; skipping",
			"campaign_id", campaignID, "bytes", meta.Size, "limit", discordshare.MaxUploadBytes)
		return
	}

	data, rerr := io.ReadAll(io.LimitReader(rc, discordshare.MaxUploadBytes+1))
	if rerr != nil {
		a.log.Warn("scene discord auto-post: read backdrop bytes failed", "campaign_id", campaignID, "err", rerr)
		return
	}
	if int64(len(data)) > discordshare.MaxUploadBytes {
		a.log.Warn("scene discord auto-post: backdrop exceeds Discord upload limit; skipping",
			"campaign_id", campaignID, "bytes", len(data), "limit", discordshare.MaxUploadBytes)
		return
	}
	if len(data) == 0 {
		return
	}

	contentType := meta.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	filename := filenameForContentType(contentType)
	cleanName := strings.TrimSpace(discordCaptionSanitizer.Replace(sceneName))
	caption := fmt.Sprintf("**Scene: %s**", cleanName)

	if perr := a.postFileFn(ctx, token, channelID, caption, filename, contentType, data, a.log); perr != nil {
		a.log.Warn("scene discord auto-post: PostFile failed",
			"tenant_id", tenantID, "campaign_id", campaignID, "channel_id", channelID, "err", perr)
		return
	}
	a.log.Info("scene discord auto-post: posted scene backdrop",
		"tenant_id", tenantID, "campaign_id", campaignID, "channel_id", channelID, "bytes", len(data))
}

var discordCaptionSanitizer = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

func filenameForContentType(ct string) string {
	base := strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	switch base {
	case "image/png":
		return "scene.png"
	case "image/jpeg", "image/jpg":
		return "scene.jpg"
	case "image/webp":
		return "scene.webp"
	case "image/gif":
		return "scene.gif"
	default:
		return "scene.bin"
	}
}

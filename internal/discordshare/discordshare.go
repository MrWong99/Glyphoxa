// Package discordshare posts a Session Highlight into Discord with the deployment
// Bot token (#310, Epic 8, ADR-0051 GM-only sharing): it lists a guild's text
// channels for the share dialog and uploads a clip as a message attachment — the
// codebase's first file-attachment path. It also posts a plain text message
// ([PostMessage]), which is how a Recap is posted from the web (ADR-0070).
//
// The calls go through internal/discordrest (plain net/http against Discord's
// REST API, never disgo's leaking rest client, ADR-0047).
//
// These are LIVE network calls. The RPC layer hides them behind a seam so unit
// tests fake the sharer and never touch the network; offline tests drive the
// package-private base-URL seam ([ListTextChannelsAt] / [PostFileAt] /
// [PostMessageAt]) at a fake HTTP server.
package discordshare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"sort"

	"github.com/MrWong99/Glyphoxa/internal/discordrest"
)

// guildTextType is Discord's channel type for a standard text channel
// (GUILD_TEXT). Voice (2), category (4), announcement (5), and stage (13) are
// excluded — a clip file goes to a text channel.
const guildTextType = 0

// guildVoiceType is Discord's channel type for a voice channel (GUILD_VOICE),
// matching internal/discordinvite: the only type a Voice Session can join —
// text (0), category (4), announcement (5), and stage (13) are excluded.
const guildVoiceType = 2

// flagSuppressEmbeds is Discord's SUPPRESS_EMBEDS message flag (1 << 2): the
// message is stored and shown without any embed, so a URL in its content stays
// a plain link.
const flagSuppressEmbeds = 1 << 2

// MaxUploadBytes is the clip-size ceiling a share refuses above (#310 decision:
// refuse, never re-encode). It is the Discord unboosted attachment floor (8 MiB),
// a single deliberately conservative named constant so every layer — the RPC's
// pre-flight size check and the operator-facing error text — reads the same
// number. A boosted guild allows more, but sizing to the floor keeps a shared
// clip playable in ANY guild.
const MaxUploadBytes int64 = 8 << 20 // 8 MiB

// ErrNoAccess means the Bot cannot read the guild's channels (403/404 — Discord
// is inconsistent for a non-member), mirroring discordinvite.ErrNoAccess.
var ErrNoAccess = errors.New("discordshare: the Bot is not a member of that guild")

// APIError is a readable Discord REST failure: the HTTP status plus the operation,
// so the RPC can surface a clear CodeUnavailable ("Discord rejected the upload:
// HTTP 413") without leaking the token or the raw body.
type APIError struct {
	Op     string
	Status int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("discordshare: %s: HTTP %d", e.Op, e.Status)
}

// Channel is one guild text channel: its snowflake and name.
type Channel struct {
	ID   string
	Name string
}

// ListTextChannels lists guildID's text channels (type 0), sorted by position then
// name, using token (a Discord Bot token). An empty token fails fast (no dial). A
// ctx deadline bounds the call. log may be nil.
func ListTextChannels(ctx context.Context, token, guildID string, log *slog.Logger) ([]Channel, error) {
	return listTextChannels(ctx, token, guildID, "", log)
}

// ListVoiceChannels lists guildID's voice channels (type 2), sorted by position
// then name — the Session screen's channel-picker source. Same call and error
// posture as ListTextChannels; only the type filter differs.
func ListVoiceChannels(ctx context.Context, token, guildID string, log *slog.Logger) ([]Channel, error) {
	return listVoiceChannels(ctx, token, guildID, "", log)
}

// listVoiceChannels is ListVoiceChannels with a base-URL seam: "" means the
// live Discord API, tests point it at a fake HTTP server.
func listVoiceChannels(ctx context.Context, token, guildID, baseURL string, log *slog.Logger) ([]Channel, error) {
	return listChannelsOfType(ctx, token, guildID, baseURL, guildVoiceType, log)
}

// listTextChannels is ListTextChannels with a base-URL seam: "" means the live
// Discord API, tests point it at a fake HTTP server.
func listTextChannels(ctx context.Context, token, guildID, baseURL string, log *slog.Logger) ([]Channel, error) {
	return listChannelsOfType(ctx, token, guildID, baseURL, guildTextType, log)
}

// listChannelsOfType is the shared GET /guilds/{id}/channels read behind the
// text and voice listers: one REST call, keep only channelType, sort by
// position then name.
func listChannelsOfType(ctx context.Context, token, guildID, baseURL string, channelType int, log *slog.Logger) ([]Channel, error) {
	if token == "" {
		return nil, errors.New("discordshare: empty bot token")
	}
	if guildID == "" {
		return nil, errors.New("discordshare: empty guild id")
	}
	if log == nil {
		log = slog.Default()
	}
	baseURL = discordrest.BaseURL(baseURL)

	var channels []struct {
		ID       string `json:"id"`
		Type     int    `json:"type"`
		Name     string `json:"name"`
		Position int    `json:"position"`
	}
	status, err := discordrest.GetJSON(ctx, token, baseURL+"/guilds/"+url.PathEscape(guildID)+"/channels", &channels)
	if err != nil {
		return nil, fmt.Errorf("discordshare: GET /guilds/channels: %w", err)
	}
	if status == http.StatusForbidden || status == http.StatusNotFound {
		return nil, ErrNoAccess
	}
	if status != http.StatusOK {
		return nil, &APIError{Op: "list channels", Status: status}
	}

	type positioned struct {
		ch  Channel
		pos int
	}
	kept := make([]positioned, 0, len(channels))
	for _, c := range channels {
		if c.Type != channelType {
			continue
		}
		kept = append(kept, positioned{ch: Channel{ID: c.ID, Name: c.Name}, pos: c.Position})
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if kept[i].pos != kept[j].pos {
			return kept[i].pos < kept[j].pos
		}
		return kept[i].ch.Name < kept[j].ch.Name
	})
	out := make([]Channel, len(kept))
	for i, k := range kept {
		out[i] = k.ch
	}

	log.Debug("listed Discord channels", "guild", guildID, "type", channelType, "channels", len(out))
	return out, nil
}

// PostFile uploads data as a single message attachment to channelID with caption
// as the message content, using token. filename + contentType describe the
// attachment (files[0] in Discord's multipart form). An empty token fails fast. A
// non-2xx response is an *APIError (413 oversize, 4xx/5xx) so the RPC maps it to a
// readable CodeUnavailable. log may be nil.
func PostFile(ctx context.Context, token, channelID, caption, filename, contentType string, data []byte, log *slog.Logger) error {
	return postFile(ctx, token, channelID, caption, filename, contentType, data, "", log)
}

// postFile is PostFile with a base-URL seam.
func postFile(ctx context.Context, token, channelID, caption, filename, contentType string, data []byte, baseURL string, log *slog.Logger) error {
	if token == "" {
		return errors.New("discordshare: empty bot token")
	}
	if channelID == "" {
		return errors.New("discordshare: empty channel id")
	}
	if log == nil {
		log = slog.Default()
	}
	baseURL = discordrest.BaseURL(baseURL)

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	// payload_json carries the message content + the attachment descriptor Discord
	// pairs with files[0] by index. allowed_mentions suppresses EVERY mention: the
	// caption is a raw transcript/LLM excerpt and this is the codebase's first public
	// post — an "@everyone" (or a user/role mention) in an excerpt must NOT ping the
	// guild. An empty parse list disables all four mention types (Discord's docs).
	payload, err := json.Marshal(map[string]any{
		"content": caption,
		"attachments": []map[string]any{
			{"id": 0, "filename": filename},
		},
		"allowed_mentions": map[string]any{"parse": []string{}},
	})
	if err != nil {
		return fmt.Errorf("discordshare: marshal payload: %w", err)
	}
	if err := mw.WriteField("payload_json", string(payload)); err != nil {
		return fmt.Errorf("discordshare: write payload field: %w", err)
	}

	// files[0] is the attachment part; set an explicit Content-Type so Discord
	// stores the clip as audio/wav rather than octet-stream (the multipart helper's
	// CreateFormFile hard-codes octet-stream, so build the part header by hand).
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="files[0]"; filename=%q`, filename))
	h.Set("Content-Type", contentType)
	part, err := mw.CreatePart(h)
	if err != nil {
		return fmt.Errorf("discordshare: create file part: %w", err)
	}
	if _, err := part.Write(data); err != nil {
		return fmt.Errorf("discordshare: write file part: %w", err)
	}
	if err := mw.Close(); err != nil {
		return fmt.Errorf("discordshare: close multipart: %w", err)
	}

	req, err := discordrest.NewRequest(ctx, http.MethodPost,
		baseURL+"/channels/"+url.PathEscape(channelID)+"/messages", token, &body)
	if err != nil {
		return fmt.Errorf("discordshare: build request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := discordrest.UploadClient.Do(req)
	if err != nil {
		return fmt.Errorf("discordshare: POST /channels/messages: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{Op: "post file", Status: resp.StatusCode}
	}
	log.Debug("posted Discord highlight file", "channel", channelID, "bytes", len(data))
	return nil
}

// PostMessage posts content as one plain text message to channelID, using token.
// The caller keeps content within Discord's per-message cap (discordmsg.Split);
// nothing is truncated here. Every mention is suppressed, exactly as [PostFile]
// does: a public post must not ping the guild. Link embeds are suppressed too
// ([flagSuppressEmbeds]): the content reaches this call from a web client (a
// Recap the browser sends back, ADR-0070), so it is the caller's text, and a
// link in it must not unfurl into a preview card under the Bot's name. An
// empty token or channel fails fast (no dial). A non-2xx response is an
// *APIError, the same mapping PostFile gives, so the RPC renders one readable
// CodeUnavailable for both. The content is never logged. log may be nil.
func PostMessage(ctx context.Context, token, channelID, content string, log *slog.Logger) error {
	return postMessage(ctx, token, channelID, content, "", log)
}

// postMessage is PostMessage with a base-URL seam.
func postMessage(ctx context.Context, token, channelID, content, baseURL string, log *slog.Logger) error {
	if token == "" {
		return errors.New("discordshare: empty bot token")
	}
	if channelID == "" {
		return errors.New("discordshare: empty channel id")
	}
	if log == nil {
		log = slog.Default()
	}
	baseURL = discordrest.BaseURL(baseURL)

	// An empty parse list disables all four mention types (see postFile).
	payload, err := json.Marshal(map[string]any{
		"content":          content,
		"allowed_mentions": map[string]any{"parse": []string{}},
		"flags":            flagSuppressEmbeds,
	})
	if err != nil {
		return fmt.Errorf("discordshare: marshal payload: %w", err)
	}

	req, err := discordrest.NewRequest(ctx, http.MethodPost,
		baseURL+"/channels/"+url.PathEscape(channelID)+"/messages", token, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("discordshare: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := discordrest.Client.Do(req)
	if err != nil {
		return fmt.Errorf("discordshare: POST /channels/messages: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{Op: "post message", Status: resp.StatusCode}
	}
	log.Debug("posted Discord message", "channel", channelID, "bytes", len(content))
	return nil
}

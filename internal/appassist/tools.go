package appassist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/glyphoxatools"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/search"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/textnorm"
	"github.com/MrWong99/Glyphoxa/internal/transcript"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

const (
	toolResultBudget   = 4000
	defaultSearchLimit = 8
	maxSearchLimit     = 20
	defaultNodeLimit   = 5
	maxNodeLimit       = 10
	nodeBodyExcerptMax = 600
	queryMaxRunes      = 300
)

func limitArg(v, fallback, maxVal int) int {
	if v <= 0 {
		return fallback
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return "unknown date"
	}
	return t.UTC().Format("2006-01-02")
}

func speakerLabel(who, kind string) string {
	who = strings.TrimSpace(who)
	if who == "" {
		return ""
	}
	if kind == string(transcript.KindStandIn) {
		return who + storage.StandInChunkMark
	}
	return who + ": "
}

// --- glyphoxatools adapter --------------------------------------------------

type glyphoxaToolAdapter struct {
	svc    *glyphoxatools.Service
	caller glyphoxatools.Caller
	spec   glyphoxatools.ToolSpec
}

// glyphoxaDirectWriteAdapter wraps non-read-only GM glyphoxatools so they
// satisfy tool.DirectWrite and run inline when Loop.AllowButlerDirectWrite is
// true (ADR-0030 amendment 2026-12-27).
type glyphoxaDirectWriteAdapter struct {
	glyphoxaToolAdapter
}

func (glyphoxaDirectWriteAdapter) DirectWrite() bool { return true }

func newGlyphoxaToolAdapter(svc *glyphoxatools.Service, caller glyphoxatools.Caller, name string) tool.Tool {
	spec, ok := glyphoxatools.LookupSpec(name)
	if !ok {
		panic("appassist: unknown glyphoxatools spec: " + name)
	}
	base := glyphoxaToolAdapter{svc: svc, caller: caller, spec: spec}
	if !spec.ReadOnly {
		return glyphoxaDirectWriteAdapter{glyphoxaToolAdapter: base}
	}
	return base
}

func (t glyphoxaToolAdapter) Name() string                 { return t.spec.Name }
func (t glyphoxaToolAdapter) Description() string          { return t.spec.Description }
func (t glyphoxaToolAdapter) InputSchema() json.RawMessage { return t.spec.InputSchema }
func (t glyphoxaToolAdapter) ReadOnly() bool               { return t.spec.ReadOnly }
func (t glyphoxaToolAdapter) SupportsScope() bool          { return false }

func (t glyphoxaToolAdapter) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	res, err := t.svc.Execute(ctx, t.caller, t.spec.Name, args)
	if err != nil {
		return "", err
	}
	return res.Text, nil
}

// --- GM tenant-wide: list_campaigns -----------------------------------------

type listCampaignsTool struct {
	store            Store
	tenantID         uuid.UUID
	activeCampaignID uuid.UUID
}

func (listCampaignsTool) Name() string { return "list_campaigns" }

func (listCampaignsTool) Description() string {
	return "List all active (non-archived) campaigns in this GM workspace with their IDs, names, TTRPG systems, languages, and which campaign is currently selected."
}

func (listCampaignsTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type": "object", "properties": {}, "additionalProperties": false}`)
}

func (listCampaignsTool) ReadOnly() bool      { return true }
func (listCampaignsTool) SupportsScope() bool { return false }

func (t listCampaignsTool) Execute(ctx context.Context, _ json.RawMessage, _ any) (string, error) {
	campaigns, err := t.store.ListCampaignsInTenant(ctx, t.tenantID)
	if err != nil {
		return "", fmt.Errorf("list_campaigns: %w", err)
	}
	if len(campaigns) == 0 {
		return "No active campaigns exist in this workspace yet. The GM can create one from the Campaigns screen (campaigns.new).", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Active campaigns (%d):\n", len(campaigns))
	for _, c := range campaigns {
		mark := ""
		if c.ID == t.activeCampaignID {
			mark = " [current]"
		}
		fmt.Fprintf(&b, "- %s (id: %s, system: %s, language: %s)%s\n",
			c.Name, c.ID, orDash(c.System), orDash(c.Language), mark)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// --- GM tenant-wide: get_setup_status ---------------------------------------

type getSetupStatusTool struct {
	store       Store
	cipher      *crypto.Cipher
	keyEnt      llmbuild.PlatformKeyEntitlement
	llmDefault  llmbuild.DeploymentDefault
	live        LiveSessionReader
	envBotToken string
	caller      Caller
}

func (getSetupStatusTool) Name() string { return "get_setup_status" }

func (getSetupStatusTool) Description() string {
	return "Check this workspace's readiness to run Glyphoxa Voice Sessions and AI features: linked Discord server, default voice channel, Discord bot token, LLM/chat LLM/STT/TTS provider readiness, active campaign, and live Voice Session status."
}

func (getSetupStatusTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type": "object", "properties": {}, "additionalProperties": false}`)
}

func (getSetupStatusTool) ReadOnly() bool      { return true }
func (getSetupStatusTool) SupportsScope() bool { return false }

func (t getSetupStatusTool) Execute(ctx context.Context, _ json.RawMessage, _ any) (string, error) {
	tenantID := t.caller.TenantID
	dep, depErr := t.store.GetDeploymentConfig(ctx, tenantID)
	if depErr != nil && !errors.Is(depErr, storage.ErrNotFound) {
		return "", fmt.Errorf("get_setup_status: deployment config: %w", depErr)
	}
	configs, cfgErr := t.store.ListProviderConfigs(ctx, tenantID)
	if cfgErr != nil {
		return "", fmt.Errorf("get_setup_status: provider configs: %w", cfgErr)
	}

	var b strings.Builder
	b.WriteString("Workspace setup status:\n")

	// 1. Discord status
	guildLinked := strings.TrimSpace(dep.GuildID) != ""
	defaultChannel := strings.TrimSpace(dep.VoiceChannelID)
	hasBYOKDiscord := len(dep.DiscordBotTokenCiphertext) > 0
	hasCentralBot := strings.TrimSpace(t.envBotToken) != ""
	botReady := hasBYOKDiscord || hasCentralBot
	fmt.Fprintf(&b, "- Discord server linked: %t", guildLinked)
	if guildLinked {
		if strings.TrimSpace(dep.GuildName) != "" {
			fmt.Fprintf(&b, " (guild: %s, guild_id: %s)", dep.GuildName, dep.GuildID)
		} else {
			fmt.Fprintf(&b, " (guild_id: %s)", dep.GuildID)
		}
	}
	b.WriteByte('\n')
	if defaultChannel != "" {
		fmt.Fprintf(&b, "- Default Discord voice channel: %s\n", defaultChannel)
	} else {
		b.WriteString("- Default Discord voice channel: unset\n")
	}
	fmt.Fprintf(&b, "- Discord Bot token ready: %t\n", botReady)

	// 2. Voice LLM & Chat LLM readiness (never exposes raw secrets).
	chatSel := t.llmDefault.SelectChat(nil, configs)
	_, chatKeyErr := llmbuild.ResolveKeyGated(ctx, t.keyEnt, tenantID, t.cipher, chatSel.KeyConfig, chatSel.KeyComponent)
	fmt.Fprintf(&b, "- Chat LLM: %s / %s (ready: %t, key_source: %s)\n",
		chatSel.Provider, chatSel.Model, chatKeyErr == nil, chatSel.KeySource)

	voiceCfg := findComponentConfig(configs, storage.ComponentLLM)
	voiceReady := checkComponentKeyReady(ctx, t.keyEnt, tenantID, t.cipher, voiceCfg, storage.ComponentLLM)
	voiceProvider := t.llmDefault.Provider()
	if voiceCfg != nil && voiceCfg.Provider != "" {
		voiceProvider = voiceCfg.Provider
	}
	fmt.Fprintf(&b, "- Voice LLM (%s): ready=%t\n", voiceProvider, voiceReady)

	// 3. Speech (STT / TTS) readiness
	sttCfg := findComponentConfig(configs, storage.ComponentSTT)
	ttsCfg := findComponentConfig(configs, storage.ComponentTTS)
	sttReady := checkComponentKeyReady(ctx, t.keyEnt, tenantID, t.cipher, sttCfg, storage.ComponentSTT)
	ttsReady := checkComponentKeyReady(ctx, t.keyEnt, tenantID, t.cipher, ttsCfg, storage.ComponentTTS)
	fmt.Fprintf(&b, "- Speech STT ready: %t\n", sttReady)
	fmt.Fprintf(&b, "- Speech TTS ready: %t\n", ttsReady)

	// 4. Active campaign
	if t.caller.Campaign != nil {
		fmt.Fprintf(&b, "- Active campaign: %s (id: %s)\n", t.caller.Campaign.Name, t.caller.Campaign.ID)
	} else if active, err := t.store.GetActiveCampaignInTenant(ctx, tenantID); err == nil {
		fmt.Fprintf(&b, "- Active campaign: %s (id: %s)\n", active.Name, active.ID)
	} else {
		b.WriteString("- Active campaign: none\n")
	}

	// 5. Live Voice Session
	if t.live != nil {
		vs, active, err := t.live.Active(ctx, tenantID)
		if err != nil {
			b.WriteString("- Live Voice Session: status unavailable\n")
		} else if active {
			fmt.Fprintf(&b, "- Live Voice Session: RUNNING (session_id: %s, campaign_id: %s)\n", vs.ID, vs.CampaignID)
		} else {
			b.WriteString("- Live Voice Session: idle (no session running)\n")
		}
	} else {
		b.WriteString("- Live Voice Session: voice control not attached on this server\n")
	}

	return strings.TrimRight(b.String(), "\n"), nil
}

func findComponentConfig(configs []storage.ProviderConfig, comp storage.Component) *storage.ProviderConfig {
	for i := range configs {
		if configs[i].Component == comp {
			return &configs[i]
		}
	}
	return nil
}

func checkComponentKeyReady(ctx context.Context, ent llmbuild.PlatformKeyEntitlement, tenantID uuid.UUID, cipher *crypto.Cipher, cfg *storage.ProviderConfig, comp storage.Component) bool {
	_, err := llmbuild.ResolveKeyGated(ctx, ent, tenantID, cipher, cfg, comp)
	return err == nil
}

// --- GM tenant-wide: list_voice_channels ------------------------------------

type listVoiceChannelsTool struct {
	store    Store
	lister   VoiceChannelLister
	tenantID uuid.UUID
}

func (listVoiceChannelsTool) Name() string { return "list_voice_channels" }

func (listVoiceChannelsTool) Description() string {
	return "List the Discord voice channels in the GM's linked Discord server along with the configured default voice channel ID. Use before proposing start_session."
}

func (listVoiceChannelsTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type": "object", "properties": {}, "additionalProperties": false}`)
}

func (listVoiceChannelsTool) ReadOnly() bool      { return true }
func (listVoiceChannelsTool) SupportsScope() bool { return false }

func (t listVoiceChannelsTool) Execute(ctx context.Context, _ json.RawMessage, _ any) (string, error) {
	if t.lister == nil {
		return "Voice channel listing is not enabled on this server.", nil
	}
	dep, err := t.store.GetDeploymentConfig(ctx, t.tenantID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return "", fmt.Errorf("list_voice_channels: deployment config: %w", err)
	}
	if strings.TrimSpace(dep.GuildID) == "" {
		return "No Discord server is linked yet. Guide the GM to Setup -> Discord (setup.discord) to link a server first.", nil
	}
	channels, err := t.lister.ListVoiceChannels(ctx)
	if err != nil {
		return "", fmt.Errorf("list_voice_channels: %w", err)
	}
	if len(channels) == 0 {
		return "The linked Discord server has no voice channels visible to the Bot.", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Discord voice channels (%d):\n", len(channels))
	for _, ch := range channels {
		mark := ""
		if ch.ID == dep.VoiceChannelID && dep.VoiceChannelID != "" {
			mark = " [default]"
		}
		fmt.Fprintf(&b, "- #%s (id: %s)%s\n", ch.Name, ch.ID, mark)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// --- Campaign-scoped: find_node ---------------------------------------------

type findNodeTool struct {
	eng         Searcher
	campaignID  uuid.UUID
	allowSecret bool
}

func (findNodeTool) Name() string { return "find_node" }

func (findNodeTool) Description() string {
	return "Look up entries in the campaign's World wiki / Knowledge Graph (characters, NPCs, locations, factions, items, plot threads, notes) by name or topic."
}

func (findNodeTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "Entry name or topic to search for."},
    "limit": {"type": "integer", "minimum": 1, "maximum": 10, "description": "Maximum number of entries to return (default 5)."}
  },
  "required": ["query"],
  "additionalProperties": false
}`)
}

func (findNodeTool) ReadOnly() bool      { return true }
func (findNodeTool) SupportsScope() bool { return false }

func (t findNodeTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("find_node: invalid arguments: %w", err)
	}
	query := strings.TrimSpace(a.Query)
	if query == "" {
		return "", errors.New("find_node: query must not be empty")
	}
	query = textnorm.TruncateRunesEllipsis(query, queryMaxRunes)

	access := search.AccessCampaignHighlights // public-only SearchPublicNodes
	if t.allowSecret {
		access = search.AccessOperator
	}
	nodes, err := t.eng.SearchNodes(ctx, t.campaignID, access, query, limitArg(a.Limit, defaultNodeLimit, maxNodeLimit))
	if err != nil {
		return "", fmt.Errorf("find_node: %w", err)
	}
	// Belt-and-braces privacy redaction for callers without wiki.secrets.
	if !t.allowSecret {
		nodes = redactPrivateNodes(nodes)
	}
	if len(nodes) == 0 {
		return "No wiki entries matched.", nil
	}
	var b strings.Builder
	for _, n := range nodes {
		b.WriteString(formatNode(n, t.allowSecret))
		if utf8.RuneCountInString(b.String()) > toolResultBudget {
			break
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func redactPrivateNodes(nodes []storage.KGNode) []storage.KGNode {
	out := make([]storage.KGNode, 0, len(nodes))
	for _, n := range nodes {
		if n.GMPrivate {
			continue
		}
		if len(n.Aspects) > 0 {
			pub := make([]storage.KGNodeAspect, 0, len(n.Aspects))
			for _, a := range n.Aspects {
				if !a.GMPrivate {
					pub = append(pub, a)
				}
			}
			n.Aspects = pub
		}
		out = append(out, n)
	}
	return out
}

func formatNode(n storage.KGNode, allowSecret bool) string {
	var b strings.Builder
	b.WriteString("## ")
	b.WriteString(n.Name)
	b.WriteString(" (")
	b.WriteString(string(n.Type))
	if allowSecret && n.GMPrivate {
		b.WriteString(", GM-only")
	}
	b.WriteString(")\n")
	for _, a := range n.Aspects {
		if !allowSecret && a.GMPrivate {
			continue
		}
		v := strings.TrimSpace(a.Value)
		if v == "" {
			continue
		}
		b.WriteString("- ")
		if a.Key != "" {
			b.WriteString(a.Key)
			b.WriteString(": ")
		}
		b.WriteString(textnorm.TruncateRunesEllipsis(v, nodeBodyExcerptMax))
		b.WriteString("\n")
	}
	if body := strings.TrimSpace(n.Body); body != "" {
		b.WriteString(textnorm.TruncateRunesEllipsis(body, nodeBodyExcerptMax))
		b.WriteString("\n")
	}
	b.WriteString("\n")
	return b.String()
}

// --- Campaign-scoped: search_transcripts ------------------------------------

type searchTranscriptsTool struct {
	eng        Searcher
	campaignID uuid.UUID
	access     search.Access
}

func (searchTranscriptsTool) Name() string { return "search_transcripts" }

func (searchTranscriptsTool) Description() string {
	return "Search past voice session transcripts in this campaign for matching passages with speaker and date."
}

func (searchTranscriptsTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "Phrase, name, or topic to search for in transcripts."},
    "limit": {"type": "integer", "minimum": 1, "maximum": 20, "description": "Maximum number of passages to return (default 8)."}
  },
  "required": ["query"],
  "additionalProperties": false
}`)
}

func (searchTranscriptsTool) ReadOnly() bool      { return true }
func (searchTranscriptsTool) SupportsScope() bool { return false }

func (t searchTranscriptsTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("search_transcripts: invalid arguments: %w", err)
	}
	query := strings.TrimSpace(a.Query)
	if query == "" {
		return "", errors.New("search_transcripts: query must not be empty")
	}
	query = textnorm.TruncateRunesEllipsis(query, queryMaxRunes)

	res, err := t.eng.SearchTranscripts(ctx, t.campaignID, t.access, query, limitArg(a.Limit, defaultSearchLimit, maxSearchLimit))
	if err != nil {
		return "", fmt.Errorf("search_transcripts: %w", err)
	}
	if len(res.Hits) == 0 {
		return "No transcript passages matched.", nil
	}
	var b strings.Builder
	for _, h := range res.Hits {
		line := fmt.Sprintf("- [%s] %s%s\n", stamp(h.At), speakerLabel(h.Who, h.Kind), h.Snippet)
		if utf8.RuneCountInString(b.String())+utf8.RuneCountInString(line) > toolResultBudget {
			break
		}
		b.WriteString(line)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

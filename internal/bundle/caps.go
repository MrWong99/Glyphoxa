package bundle

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"google.golang.org/protobuf/reflect/protoreflect"

	// The Field Caps are read from the management descriptors, registered by
	// this import.
	_ "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/fieldcap"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/theme"
)

// The import's text caps (ADR-0069 S3). Every field a write RPC also accepts
// reads its cap from the proto declaration through [fieldcap.MustCap], so the
// import and the RPC cannot drift. The History fields have no request field;
// their structural caps are stated here.
const (
	maxLineRunes         = 16000
	maxLineWhoRunes      = 128
	maxChunkRunes        = 32000
	maxJournalRunes      = 4096
	maxSessionsPerBundle = 500
	maxUserMessageRunes  = 4096
	maxAssistantMsgRunes = 32000
	maxVoiceJSONBytes    = 4096
	// Stored verbatim without a request field that writes them: a relay line
	// id or kind is a short key.
	maxKeyRunes           = 64
	maxExternalSource     = 64
	maxExternalID         = 256
	maxEndReasonRunes     = 512
	maxGrantsPerAgent     = 64
	maxChunkRefs          = 64
	managementPackageName = "glyphoxa.management.v1."
)

// capOf reads one request field's declared caps.
func capOf(field string) textCap {
	l, n := fieldcap.MustCap(protoreflect.FullName(managementPackageName + field))
	return textCap{runes: l, items: n}
}

type textCap struct{ runes, items int }

// The caps, read once at init: a missing declaration panics at boot.
var (
	capCampaignName       = capOf("CreateCampaignRequest.name")
	capCampaignSystem     = capOf("CreateCampaignRequest.system")
	capCampaignLanguage   = capOf("CreateCampaignRequest.language")
	capCampaignRecapStyle = capOf("UpdateCampaignRequest.recap_style")
	capAgentName          = capOf("CreateAgentRequest.name")
	capAgentTitle         = capOf("CreateAgentRequest.title")
	capAgentPersona       = capOf("CreateAgentRequest.persona")
	capAgentAliases       = capOf("CreateAgentRequest.aliases")
	capNodeName           = capOf("CreateNodeRequest.name")
	capNodeBody           = capOf("CreateNodeRequest.body")
	capNodeAspects        = capOf("CreateNodeRequest.aspects")
	capAspectKey          = capOf("NodeAspect.key")
	capAspectValue        = capOf("NodeAspect.value")
	capNodeTags           = capOf("SetNodeTagsRequest.tags")
	capEdgeNote           = capOf("UpdateEdgeDetailsRequest.note")
	capMapName            = capOf("CreateMapRequest.name")
	capMapContentType     = capOf("CreateMapRequest.content_type")
	capPinLabel           = capOf("CreatePinRequest.label_override")
	capBoardName          = capOf("CreateBoardRequest.name")
	capBoardNodeIDs       = capOf("UpdateBoardRequest.node_ids")
	capCharacterName      = capOf("CreateCharacterRequest.name")
	capCharacterAliases   = capOf("CreateCharacterRequest.aliases")
	capThreadTitle        = capOf("CreatePlanningThreadRequest.title")
	capSceneName          = capOf("CreateSceneRequest.name")
	capSceneNote          = capOf("CreateSceneRequest.note")
	capSceneAgentIDs      = capOf("CreateSceneRequest.agent_ids")
	capGrantToolName      = capOf("UpdateToolGrantRequest.tool_name")
	capGrantConfig        = capOf("UpdateToolGrantRequest.config")
	// Every Discord id in a bundle names a Character's player, so each is held
	// to the cap the Character's id is written with.
	capDiscordID = capOf("CreateCharacterRequest.discord_user_id")
	// Theme caps (ADR-0076 §7, v8), read from the Theme RPC request fields so
	// bundle import and Theme RPCs share identical caps.
	capThemeManifest      = capOf("CreateThemeRequest.manifest_json")
	capThemeAssets        = capOf("CreateThemeRequest.assets")
	capThemeAssetSurface  = capOf("ThemeAssetUpload.surface")
	capThemeAssetFilename = capOf("ThemeAssetUpload.filename")
	capThemeAssetData     = capOf("ThemeAssetUpload.data")
)

// capCheck collects the first violation.
type capCheck struct{ err error }

func (c *capCheck) text(path, v string, maxRunes int) {
	if c.err == nil && maxRunes > 0 && utf8.RuneCountInString(v) > maxRunes {
		c.err = fmt.Errorf("%w: %s is longer than %d characters", ErrInvalidBundle, path, maxRunes)
	}
}

func (c *capCheck) bytes(path string, n, maxBytes int) {
	if c.err == nil && n > maxBytes {
		c.err = fmt.Errorf("%w: %s is larger than %d bytes", ErrInvalidBundle, path, maxBytes)
	}
}

func (c *capCheck) count(path string, n, maxItems int) {
	if c.err == nil && maxItems > 0 && n > maxItems {
		c.err = fmt.Errorf("%w: %s has more than %d entries", ErrInvalidBundle, path, maxItems)
	}
}

func (c *capCheck) externalRef(path, src, id string) {
	if c.err != nil {
		return
	}
	if (src == "") != (id == "") {
		c.err = fmt.Errorf("%w: %s: external_source and external_id must both be set or both empty", ErrInvalidBundle, path)
		return
	}
	c.text(path+".external_source", src, maxExternalSource)
	c.text(path+".external_id", id, maxExternalID)
}

func (c *capCheck) list(path string, vs []string, tc textCap) {
	c.count(path, len(vs), tc.items)
	for i, v := range vs {
		c.text(fmt.Sprintf("%s[%d]", path, i), v, tc.runes)
	}
}

// ValidateCaps holds every text field of a bundle to the Field Cap of the
// request field that writes it, and the History to its structural caps
// (ADR-0069 S3). A violation is [ErrInvalidBundle] naming the entity and
// field. It runs before anything is written, for bundle and Foundry-converted
// uploads alike.
func ValidateCaps(b *Bundle) error {
	var c capCheck
	cp := &b.Campaign
	c.text("campaign.name", cp.Name, capCampaignName.runes)
	c.text("campaign.system", cp.System, capCampaignSystem.runes)
	c.text("campaign.language", cp.Language, capCampaignLanguage.runes)
	c.text("campaign.recap_style", cp.RecapStyle, capCampaignRecapStyle.runes)
	for i, a := range cp.Agents {
		p := fmt.Sprintf("agents[%d]", i)
		c.text(p+".name", a.Name, capAgentName.runes)
		c.text(p+".title", a.Title, capAgentTitle.runes)
		c.text(p+".persona", a.Persona, capAgentPersona.runes)
		c.bytes(p+".voice", len(a.Voice), maxVoiceJSONBytes)
		c.list(p+".aliases", a.Aliases, capAgentAliases)
		c.count(p+".grants", len(a.Grants), maxGrantsPerAgent)
		for j, g := range a.Grants {
			gp := fmt.Sprintf("%s.grants[%d]", p, j)
			c.text(gp+".tool_name", g.ToolName, capGrantToolName.runes)
			c.text(gp+".config", compactJSONText(g.Config), capGrantConfig.runes)
		}
	}
	for i, n := range cp.Nodes {
		p := fmt.Sprintf("nodes[%d]", i)
		c.text(p+".name", n.Name, capNodeName.runes)
		c.text(p+".body", n.Body, capNodeBody.runes)
		c.count(p+".aspects", len(n.Aspects), capNodeAspects.items)
		for j, a := range n.Aspects {
			ap := fmt.Sprintf("%s.aspects[%d]", p, j)
			c.text(ap+".key", a.Key, capAspectKey.runes)
			c.text(ap+".value", a.Value, capAspectValue.runes)
		}
		c.list(p+".tags", n.Tags, capNodeTags)
		c.externalRef(p, n.ExternalSource, n.ExternalID)
	}
	for i, e := range cp.Edges {
		c.text(fmt.Sprintf("edges[%d].note", i), e.Note, capEdgeNote.runes)
	}
	for i, m := range cp.Maps {
		p := fmt.Sprintf("maps[%d]", i)
		c.text(p+".name", m.Name, capMapName.runes)
		c.text(p+".content_type", m.ContentType, capMapContentType.runes)
		c.externalRef(p, m.ExternalSource, m.ExternalID)
		for j, pin := range m.Pins {
			pp := fmt.Sprintf("%s.pins[%d]", p, j)
			c.text(pp+".label_override", pin.LabelOverride, capPinLabel.runes)
			c.externalRef(pp, pin.ExternalSource, pin.ExternalID)
		}
	}
	for i, bd := range cp.Boards {
		c.text(fmt.Sprintf("boards[%d].name", i), bd.Name, capBoardName.runes)
		c.count(fmt.Sprintf("boards[%d].node_ids", i), len(bd.NodeIDs), capBoardNodeIDs.items)
	}
	for i, ch := range cp.Characters {
		p := fmt.Sprintf("characters[%d]", i)
		c.text(p+".name", ch.Name, capCharacterName.runes)
		c.list(p+".aliases", ch.Aliases, capCharacterAliases)
		c.text(p+".discord_user_id", ch.DiscordUserID, capDiscordID.runes)
		c.bytes(p+".standin_voice", len(ch.StandInVoice), maxVoiceJSONBytes)
	}
	for i, th := range cp.PlanningThreads {
		p := fmt.Sprintf("planning_threads[%d]", i)
		c.text(p+".title", th.Title, capThreadTitle.runes)
		for j, m := range th.Messages {
			limit := maxUserMessageRunes
			if m.Role == "assistant" {
				limit = maxAssistantMsgRunes
			}
			c.text(fmt.Sprintf("%s.messages[%d].content", p, j), m.Content, limit)
		}
	}
	c.count("scenes", len(cp.Scenes), storage.MaxScenesPerCampaign)
	for i, sc := range cp.Scenes {
		p := fmt.Sprintf("scenes[%d]", i)
		c.text(p+".name", sc.Name, capSceneName.runes)
		c.text(p+".note", sc.Note, capSceneNote.runes)
		c.list(p+".agent_ids", sc.AgentIDs, textCap{runes: maxKeyRunes, items: capSceneAgentIDs.items})
		c.text(p+".backdrop_map_id", sc.BackdropMapID, maxKeyRunes)
		c.text(p+".backdrop_node_id", sc.BackdropNodeID, maxKeyRunes)
	}
	if cp.Theme != nil {
		c.text("theme.builtin_id", cp.Theme.BuiltinID, maxKeyRunes)
		if len(cp.Theme.Manifest) > 0 {
			// Guard against multi-megabyte whitespace-padded JSON before compacting.
			c.bytes("theme.manifest", len(cp.Theme.Manifest), 2*theme.MaxManifestBytes)
			c.bytes("theme.manifest", len(compactJSONText(cp.Theme.Manifest)), capThemeManifest.runes)
		}
		c.count("theme.assets", len(cp.Theme.Assets), capThemeAssets.items)
		maxB64 := base64.StdEncoding.EncodedLen(capThemeAssetData.runes)
		for i, a := range cp.Theme.Assets {
			ap := fmt.Sprintf("theme.assets[%d]", i)
			c.text(ap+".surface", a.Surface, capThemeAssetSurface.runes)
			c.text(ap+".filename", a.Filename, capThemeAssetFilename.runes)
			c.text(ap+".content_type", a.ContentType, capMapContentType.runes)
			c.bytes(ap+".data_base64", len(a.DataBase64), maxB64)
		}
	}
	if cp.History != nil {
		c.count("history.sessions", len(cp.History.Sessions), maxSessionsPerBundle)
		for i, s := range cp.History.Sessions {
			p := fmt.Sprintf("history.sessions[%d]", i)
			if s.EndReason != nil {
				c.text(p+".end_reason", *s.EndReason, maxEndReasonRunes)
			}
			for j, l := range s.Lines {
				lp := fmt.Sprintf("%s.lines[%d]", p, j)
				c.text(lp+".line_id", l.LineID, maxKeyRunes)
				c.text(lp+".kind", l.Kind, maxKeyRunes)
				c.text(lp+".text", l.Text, maxLineRunes)
				c.text(lp+".who", l.Who, maxLineWhoRunes)
				c.text(lp+".tag", l.Tag, maxLineWhoRunes)
				c.text(lp+".speaker_discord_user_id", l.SpeakerDiscordUserID, capDiscordID.runes)
			}
			for j, ch := range s.Chunks {
				cp := fmt.Sprintf("%s.chunks[%d]", p, j)
				c.text(cp+".content", ch.Content, maxChunkRunes)
				c.list(cp+".speaker_discord_user_ids", ch.SpeakerDiscordUserIDs, textCap{runes: capDiscordID.runes, items: maxChunkRefs})
				c.count(cp+".participated_agent_ids", len(ch.ParticipatedAgentIDs), maxChunkRefs)
				c.count(cp+".excluded_agent_ids", len(ch.ExcludedAgentIDs), maxChunkRefs)
			}
			for j, a := range s.Appearances {
				c.text(fmt.Sprintf("%s.appearances[%d].line_id", p, j), a.LineID, maxKeyRunes)
			}
			for j, je := range s.Journal {
				jp := fmt.Sprintf("%s.journal[%d]", p, j)
				c.text(jp+".character_discord_user_id", je.CharacterDiscordUserID, capDiscordID.runes)
				c.text(jp+".discord_user_id", je.DiscordUserID, capDiscordID.runes)
				c.text(jp+".was_at", je.WasAt, maxJournalRunes)
				c.text(jp+".wanted", je.Wanted, maxJournalRunes)
				c.text(jp+".last_did", je.LastDid, maxJournalRunes)
			}
		}
	}
	return c.err
}

// compactJSONText removes Encode's pretty-printing whitespace before measuring
// a grant config against the RPC's Field Cap so an exported bundle can always
// be re-imported (ADR-0069 S3). Invalid JSON falls back to the raw bytes.
func compactJSONText(raw json.RawMessage) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return string(raw)
	}
	return buf.String()
}

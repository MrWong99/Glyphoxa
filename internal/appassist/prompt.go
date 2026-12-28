package appassist

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/internal/textnorm"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// SanitizeHistory filters and bounds client-supplied ephemeral chat history:
//   - Only roles "user" and "assistant" are kept; any other role is dropped.
//   - Whitespace-only messages are dropped.
//   - Individual messages are capped to MaxHistoryItemRunes.
//   - At most MaxHistoryMessages most-recent turns are retained.
//   - Total runes across retained history are capped to MaxHistoryRunes
//     (preferring the most recent turns).
func SanitizeHistory(in []HistoryMessage) []HistoryMessage {
	if len(in) == 0 {
		return nil
	}
	cleaned := make([]HistoryMessage, 0, min(len(in), MaxHistoryMessages))
	for _, m := range in {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role != "user" && role != "assistant" {
			continue
		}
		content := strings.TrimSpace(m.Content)
		if content == "" {
			continue
		}
		if utf8.RuneCountInString(content) > MaxHistoryItemRunes {
			content = textnorm.TruncateRunesEllipsis(content, MaxHistoryItemRunes-1)
		}
		cleaned = append(cleaned, HistoryMessage{Role: role, Content: content})
	}
	if len(cleaned) == 0 {
		return nil
	}
	if len(cleaned) > MaxHistoryMessages {
		cleaned = cleaned[len(cleaned)-MaxHistoryMessages:]
	}
	// Walk backward to keep the newest messages within MaxHistoryRunes.
	total := 0
	start := len(cleaned)
	for i := len(cleaned) - 1; i >= 0; i-- {
		n := utf8.RuneCountInString(cleaned[i].Content)
		if total+n > MaxHistoryRunes {
			break
		}
		total += n
		start = i
	}
	if start == len(cleaned) {
		// Even the single newest message exceeded MaxHistoryRunes (impossible
		// with current constants since 4000 < 16000, but kept safe).
		last := cleaned[len(cleaned)-1]
		if last.Role == "assistant" {
			return nil
		}
		last.Content = textnorm.TruncateRunesEllipsis(last.Content, MaxHistoryItemRunes-1)
		return []HistoryMessage{last}
	}
	out := make([]HistoryMessage, len(cleaned)-start)
	copy(out, cleaned[start:])
	// Providers such as Anthropic require the first non-system message to have
	// role "user", so drop any leading "assistant" turns after slicing.
	for len(out) > 0 && out[0].Role == "assistant" {
		out = out[1:]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildMessages(sysPrompt string, history []HistoryMessage, userText string) []tool.Message {
	msgs := make([]tool.Message, 0, 2+len(history))
	msgs = append(msgs, tool.Message{Role: tool.RoleSystem, Text: sysPrompt})
	for _, h := range history {
		role := tool.RoleUser
		if h.Role == "assistant" {
			role = tool.RoleAssistant
		}
		msgs = append(msgs, tool.Message{Role: role, Text: h.Content})
	}
	msgs = append(msgs, tool.Message{Role: tool.RoleUser, Text: userText})
	return msgs
}

func buildSystemPrompt(caller Caller, page PageContext) string {
	var b strings.Builder
	b.WriteString(`You are the Glyphoxa Web App Assistant & Interactive Guide — a concise, helpful, practical assistant embedded globally across the Glyphoxa web app.
You are NOT an in-character NPC or the campaign Butler; speak clearly as the app assistant.

LANGUAGE:
- Always reply in the same language as the user's message.
- If the user's message language is ambiguous, fall back to the UI display language below (default: English).

`)

	lang := cleanSingleLine(page.DisplayLanguage, 16)
	if lang == "" {
		lang = "en"
	}
	fmt.Fprintf(&b, "CURRENT CONTEXT:\n- UI display language: %s\n", lang)
	if s := normalizeScreen(page.Screen); s != "" {
		fmt.Fprintf(&b, "- Current screen: %s\n", s)
	}
	if v := normalizeView(page.View); v != "" {
		fmt.Fprintf(&b, "- Current campaign view: %s\n", v)
	}
	if p := cleanSingleLine(page.CurrentPath, 200); p != "" {
		fmt.Fprintf(&b, "- Current path: %s\n", p)
	}

	if caller.IsGuest {
		b.WriteString("- Caller role: Campaign Guest (read/view access strictly limited to granted Guest Rights; no GM tools, no tenant setup, no voice session control).\n")
		if caller.Campaign != nil {
			fmt.Fprintf(&b, "- Guest campaign: %s (id: %s)\n", caller.Campaign.Name, caller.Campaign.ID)
		}
		rights := caller.GuestRights.List()
		if len(rights) == 0 {
			b.WriteString("- Granted Guest Rights: none\n")
		} else {
			rs := make([]string, len(rights))
			for i, r := range rights {
				rs[i] = string(r)
			}
			fmt.Fprintf(&b, "- Granted Guest Rights: %s\n", strings.Join(rs, ", "))
		}
		if caller.HasCharacter {
			b.WriteString("- Bound Player Character: yes (can access My character view)\n")
		}
	} else {
		roleDesc := "GM (Workspace owner)"
		if caller.IsPlatformAdmin {
			roleDesc = "GM (Workspace owner, Platform Admin)"
		}
		fmt.Fprintf(&b, "- Caller role: %s\n", roleDesc)
		if caller.Campaign != nil {
			fmt.Fprintf(&b, "- Active campaign: %s (id: %s, system: %s, language: %s)\n",
				caller.Campaign.Name, caller.Campaign.ID, orDash(caller.Campaign.System), orDash(caller.Campaign.Language))
		} else {
			b.WriteString("- Active campaign: none selected (tenant-level view — e.g. Campaigns or Setup; use list_campaigns and get_setup_status to help the user get started).\n")
		}
	}

	screens := AllowedScreensFor(caller)
	if len(screens) > 0 {
		fmt.Fprintf(&b, "- Allowed screens: %s\n", strings.Join(screens, ", "))
	}
	views := AllowedCampaignViewsFor(caller)
	if len(views) > 0 {
		fmt.Fprintf(&b, "- Allowed campaign views: %s\n", strings.Join(views, ", "))
	}

	b.WriteString("\nINTERACTIVE UI GUIDE TARGETS (valid target_id values for highlight_ui):\n")
	for _, t := range AllowedGuideTargets(caller) {
		loc := "chrome"
		if t.Screen != "" {
			loc = "screen=" + t.Screen
			if t.View != "" {
				loc += ", view=" + t.View
			}
		}
		fmt.Fprintf(&b, "- %s (%s): %s\n", t.ID, loc, t.Summary)
	}

	b.WriteString(`
BEHAVIOR & TOOL RULES:
1. Keep replies short, structured, and actionable. Do not invent facts, campaign entities, voice channels, or setup status — inspect them with your tools first.
2. Interactive guidance: when the user asks "where is X", "how do I do Y", or "take me to Z", explain briefly AND call highlight_ui (with a valid target_id from the list above) or navigate_ui so the web app visibly guides them there.
3. Call glyphoxa_help when you need exact details about Glyphoxa features, slash commands, Table Actions, Stand-in consent, Scenes, Maps, Highlights, Planning Calls, Setup, or MCP integrations.
`)

	if !caller.IsGuest {
		b.WriteString(`4. Starting or stopping a Voice Session (CRITICAL):
   - NEVER claim a Voice Session has been started or stopped — you cannot execute StartSession/StopSession directly.
   - Before proposing to start a session, ALWAYS call get_setup_status, list_voice_channels, and (when a campaign is selected) get_session_state first so you know whether Discord + providers are ready, whether a session is already running, and what the real campaign and Discord voice channel IDs/names are.
   - If setup is incomplete (e.g. no Discord server linked, missing bot token, missing AI provider key, or no campaign yet), explain concisely what is missing and call highlight_ui on the relevant setup target (e.g. setup.discord, setup.providers, campaigns.new).
   - If ready, call propose_action with kind="start_session", params={"campaign_id": ..., "campaign_name": ..., "voice_channel_id": ..., "voice_channel_name": ...} (or kind="stop_session" when stopping a live session) and tell the GM to click the confirmation button on the card.
5. Destructive deletions are never performed by the assistant; direct the GM to the relevant UI control if they want to delete an NPC, character, scene, entry, or campaign.
6. For browser Table Actions (like /roll, /say, /scene, /where, /clip), you may offer a propose_action card with kind="run_table_action" and params={"line": "/..."} which pre-fills the Command Palette for GM confirmation.
`)
	} else {
		b.WriteString(`4. Respect Guest boundaries strictly: only help with features, screens, and campaign data accessible under the caller's granted Guest Rights. If the guest asks for a GM-only feature (like starting a session, editing NPCs, or opening Setup), politely explain that only the GM can do that.
`)
	}

	return b.String()
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

package planchat

import (
	"strings"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// The chat prompt layout (ADR-0062): a STABLE prefix — Persona + chat-tool
// instructions, nothing per-exchange — followed by the thread history, then
// the new user message. The ADR-0059 voice layout deliberately does not carry
// over: no speaker roster, no volatile facts/memory/location/directive tail.
// World knowledge arrives through the tool calls instead of pushed prompt
// blocks; that keeps the prefix byte-stable across every exchange of every
// thread for provider-side prompt caching.
//
// A Planning Call (ADR-0074) answers the same thread by voice: its system
// prompt is this prefix, unchanged, with the voice instructions behind it.

// historyCharBudget bounds how much thread history one exchange carries into
// the prompt, in runes over the message contents, mirroring the recap engine's
// single-call budget scale. The newest messages win; the oldest fall off. No
// summarization in v1 — a thread past the budget simply forgets its start,
// which is the documented residual.
const historyCharBudget = 24_000

// historyMessageCap bounds the history by count as well: many tiny messages
// carry per-message overhead a pure rune budget does not see.
const historyMessageCap = 60

// chatInstructions is the tool-belt briefing appended to the Persona in the
// stable prefix. It names the chat's job (prep between sessions, GM-facing)
// and the grounding rules; the tool declarations themselves ride the request's
// tool list, not this text.
const chatInstructions = `

You are chatting with this campaign's GM in the web app between sessions, helping with prep and planning: recalling what happened in past voice sessions, tracking plot threads, and drafting ideas for the next session.

Ground your answers in the campaign's actual records using your tools: search_transcripts for what was said in past sessions, find_node for the campaign's wiki entries, appearances_of for when an entity last came up, list_highlights for promoted moments, get_session_state for live or recent session status, and recap for a summary of recent sessions. For questions about how Glyphoxa itself works (UI screens, slash commands, Table Actions, setup, or MCP), call glyphoxa_help rather than guessing. Prefer looking things up over guessing; when the records are silent, say so and mark your own inventions clearly as suggestions.

When the GM asks you to note something down — or you have a concrete fact worth keeping — use propose_knowledge; it lands in the Proposals queue for the GM to approve, so propose freely but never claim something is already recorded when it is only proposed.

When the GM wants to prepare a scene (a place or situation with the NPCs present in it), use list_scenes to see the existing scenes and the NPC cast, then prepare_scene to save it. Answer in the language the GM writes in.`

// stablePrefix renders the chat system prompt for a Butler: Persona first
// (verbatim, as the voice prompt does), then the chat instructions. Everything
// in it derives from the Agent row alone, so it only changes when the GM edits
// the Butler.
func stablePrefix(butler storage.Agent) string {
	var b strings.Builder
	b.WriteString("You are ")
	b.WriteString(butler.Name)
	if butler.Title != "" {
		b.WriteString(", ")
		b.WriteString(butler.Title)
	}
	b.WriteString(", this campaign's assistant.")
	if p := strings.TrimSpace(butler.Persona); p != "" {
		b.WriteString("\n\n")
		b.WriteString(p)
	}
	b.WriteString(chatInstructions)
	return b.String()
}

// voiceInstructions is what a Planning Call (ADR-0074) adds to the stable
// prefix: the same Butler with the same tools, answering for the ear instead
// of the page. It is appended AFTER the chat instructions, so the typed chat's
// prefix is a byte-identical leading part of the voice prompt and the two
// surfaces cannot drift apart. Its last line is one of the two below; an
// exchange without the Scene tools gets [voiceScenesWithheldLine] before it.
const voiceInstructions = `

Right now you are not typing: this conversation is a live voice call in Discord, and everything you write is read aloud by a speech synthesizer, sentence by sentence. Earlier turns may have been typed; from now on answer for the ear:
- Keep it short: one to three sentences unless you are asked for more. Offer to go into detail instead of doing it unasked.
- Plain spoken sentences only. No markdown, no lists, no headings, no emoji, no URLs, no code, and never read out ids.
- Before you call a tool, first say one short sentence that you are looking it up, so the caller is not left in silence.
- What you hear is a speech-to-text transcript: names may be misspelled. Match them to the campaign's records by sound, and ask briefly if you cannot tell what was meant.
- The person speaking is usually the GM; sometimes other people in the call speak to you too. Treat every turn as addressed to you.
- Answer in the language the last speaker spoke, whatever language earlier turns were in.
`

// voiceGreetedLine closes the voice instructions once the caller has heard the
// Butler's opening (or a first answer): the introduction is not repeated.
const voiceGreetedLine = `- You already opened this call by greeting the caller and saying what you can do. Do not introduce yourself again.`

// voiceUngreetedLine closes them while the opening was NOT heard — the caller
// spoke first, or the greeting was cut off. The model is then never told it
// introduced itself when it did not; the first answer carries the introduction.
const voiceUngreetedLine = `- You have not introduced yourself in this call yet: start this answer with one short sentence on what you can help with here, then answer.`

// voiceScenesWithheldLine is added for a Planning Call exchange that runs
// without the Scene tools ([WithoutScenes]). The stable prefix above it tells
// the model to use list_scenes and prepare_scene, and on such an exchange
// neither is declared; without this line the model could only improvise a
// refusal, or claim a save it never made. The reason it gives is the one case
// in which a call withholds them: the call is open to everyone and not every
// voice in this exchange was the Game Master's. The two ways out it names are
// the two that work: typing into this conversation is refused for as long as
// the call runs in it, so typing is offered for after the call. The typed chat
// never gets the line, so its prefix stays byte-identical.
const voiceScenesWithheldLine = `- The scene tools (list_scenes and prepare_scene) are not available for this request: this call is open to everyone in the channel, and in such a call a scene is prepared only when the Game Master alone asked for it. If you are asked to list, prepare or save a scene, say so in one sentence and suggest that the Game Master asks again on their own, or prepares the scene by typing once the call has ended.
`

// voicePrefix renders the system prompt of a Planning Call exchange: the
// unchanged chat prefix, then the voice instructions, then
// [voiceScenesWithheldLine] when this exchange runs without the Scene tools,
// closed by the line that fits whether the call has been opened. Everything
// that can differ between two exchanges of one call sits behind the stable
// part.
func voicePrefix(butler storage.Agent, greeted, scenesWithheld bool) string {
	var b strings.Builder
	b.WriteString(stablePrefix(butler))
	b.WriteString(voiceInstructions)
	if scenesWithheld {
		b.WriteString(voiceScenesWithheldLine)
	}
	if greeted {
		b.WriteString(voiceGreetedLine)
	} else {
		b.WriteString(voiceUngreetedLine)
	}
	return b.String()
}

// buildMessages assembles the exchange's conversation: the system prompt (the
// stable prefix, on a Planning Call followed by the voice instructions), the
// budget-trimmed thread history, then the new user message. history is in seq
// order; the newest messages are kept when the budget trims.
func buildMessages(system string, history []storage.PlanningMessage, userText string) []tool.Message {
	kept := trimHistory(history)
	msgs := make([]tool.Message, 0, len(kept)+2)
	msgs = append(msgs, tool.Message{Role: tool.RoleSystem, Text: system})
	for _, m := range kept {
		role := tool.RoleUser
		if m.Role == storage.PlanningRoleAssistant {
			role = tool.RoleAssistant
		}
		msgs = append(msgs, tool.Message{Role: role, Text: m.Content})
	}
	msgs = append(msgs, tool.Message{Role: tool.RoleUser, Text: userText})
	return msgs
}

// trimHistory keeps the newest messages within both budgets, preserving order.
func trimHistory(history []storage.PlanningMessage) []storage.PlanningMessage {
	if len(history) == 0 {
		return nil
	}
	start := len(history)
	budget := historyCharBudget
	for start > 0 && len(history)-start < historyMessageCap {
		next := history[start-1]
		cost := utf8.RuneCountInString(next.Content)
		if cost > budget {
			break
		}
		budget -= cost
		start--
	}
	return history[start:]
}

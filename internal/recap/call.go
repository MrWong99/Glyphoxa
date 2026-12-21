package recap

import (
	"strings"
)

// recapInstruction is the Butler-flavoured recap directive appended after the
// Butler's Persona. Fixed text: the cassette prompt hash (ADR-0021) depends on it.
const recapInstruction = "You are recapping a past tabletop RPG voice session for the players. " +
	"Summarize what happened as a single coherent narrative recap in your own voice, " +
	"preserving the key events, characters, and decisions in the order they occurred. " +
	"Do not invent details that are not in the transcript."

// neutralInstruction is the map-step directive: a plain factual condensation with no
// persona, used per window before the Butler-flavoured reduce.
const neutralInstruction = "Condense the following transcript excerpt into a factual, concise summary. " +
	"Preserve the key events, characters, names, and decisions in order. " +
	"Do not add commentary, flavor, or details not present in the excerpt."

// recapStyleBlock, when the Campaign carries a GM-written Recap style, adds it
// as the primary tone/framing/format directive while keeping the Butler as
// narrator and preserving fidelity to the transcript. Empty/whitespace input
// returns "" so campaigns without a custom style produce the exact legacy prompt
// (preserving cassette prompt hashes, ADR-0021).
func recapStyleBlock(style string) string {
	style = strings.TrimSpace(style)
	if style == "" {
		return ""
	}
	return "\n\nCampaign recap style instructions (prioritize this tone, framing, and format over the default narrative style while remaining the narrator in your own voice and sticking to events from the transcript):\n" + style
}

// answerLanguageLine, when a Campaign Language is set, pins the output language.
func answerLanguageLine(language string) string {
	if language == "" {
		return ""
	}
	return "\n\nAnswer in " + language + "."
}

// butlerSystemPrompt is the Persona-flavoured system prompt for a single-call recap
// or the reduce step: Persona + recap instruction + optional campaign recap style +
// language pin.
func butlerSystemPrompt(persona, recapStyle, language string) string {
	var b strings.Builder
	if persona != "" {
		b.WriteString(persona)
		b.WriteString("\n\n")
	}
	b.WriteString(recapInstruction)
	b.WriteString(recapStyleBlock(recapStyle))
	b.WriteString(answerLanguageLine(language))
	return b.String()
}

// neutralSystemPrompt is the persona-free factual system prompt for the map step.
func neutralSystemPrompt(language string) string {
	return neutralInstruction + answerLanguageLine(language)
}

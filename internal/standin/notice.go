package standin

import (
	"strings"

	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// The notices are what the table reads in the session's text channel when a
// Stand-in comes or goes. They are fixed English text; the only variable is the
// Character's name, which a player may have written and which therefore passes
// through [EscapeMarkdown]. Callers post them with mentions disabled.

// NoticeOn announces an activated Stand-in whose player consented themselves.
// It is [NoticeOnFor] with consentByGM false.
func NoticeOn(name string) string { return NoticeOnFor(name, false) }

// NoticeOnFor announces an activated Stand-in. It is the disclosure that an AI
// is about to speak for an absent player, and it is posted BEFORE the Stand-in
// can. consentByGM says the consent on record was given by the GM for a player
// without an account (storage.StandInConsentByGM): the notice then does not claim
// an act the player never performed.
func NoticeOnFor(name string, consentByGM bool) string {
	n := EscapeMarkdown(name)
	allowed := "'s player is away and has allowed it. Say "
	if consentByGM {
		allowed = "'s player is away and the GM has allowed it on their behalf. Say "
	}
	return "**" + n + "** is voiced by an AI stand-in for this session — " + n + allowed + n +
		"'s name to talk to them. Stand-in lines are marked in the transcript."
}

// NoticeOff announces a deactivated Stand-in. reason is one of the
// voiceevent.StandInReason* constants; an unknown one reads as the GM's.
func NoticeOff(name, reason string) string {
	n := EscapeMarkdown(name)
	switch reason {
	case voiceevent.StandInReasonPlayerSpoke:
		return n + "'s player is here — the stand-in has stepped back."
	case voiceevent.StandInReasonWithdrawn:
		return n + "'s stand-in has been switched off."
	default:
		return n + "'s stand-in has stepped back."
	}
}

// NoticeRetract takes back a [NoticeOn] whose activation then failed.
func NoticeRetract(name string) string {
	return EscapeMarkdown(name) + "'s stand-in could not be started."
}

// markdownEscaper backslash-escapes every character Discord reads as markup, so
// a name arrives as text: no bold, no spoiler, no quote, no heading, no masked
// link. A line break becomes a space — a notice is one line.
var markdownEscaper = strings.NewReplacer(
	`\`, `\\`,
	"*", `\*`, "_", `\_`, "~", `\~`, "`", "\\`", "|", `\|`, ">", `\>`,
	"[", `\[`, "]", `\]`, "(", `\(`, ")", `\)`, "#", `\#`,
	"\r\n", " ", "\n", " ", "\r", " ",
)

// EscapeMarkdown makes s safe to post as plain text in a Discord message.
func EscapeMarkdown(s string) string {
	return markdownEscaper.Replace(s)
}

// Package standin is the Stand-in library (ADR-0066): the fixed persona text a
// Stand-in speaks under, the name rail that decides whether a Character can be
// addressed at all, the channel notices that announce one, and the facts
// recaller that puts the Player Profile and the Session Journal into its prompt.
//
// A Stand-in is not an Agent: it has no row, no Tool Grants and no persona a GM
// can edit. Everything here is therefore fixed text or a read — the rails live
// in this package and in the handlers that call it, never in the model. The
// package depends on neither the session manager nor the voice wiring, so both
// can use it.
package standin

import "strings"

// MaxProfileRunes caps a Player Profile, at the write (the RPC handlers) and
// again where it enters the prompt ([Facts.Facts]).
const MaxProfileRunes = 3000

// Persona is the Stand-in's whole persona: the session-constant head of its
// prompt (ADR-0059), byte-stable for equal input. It names the Character and
// sets the limits of an understudy; what the Character is LIKE arrives as a
// fact in the volatile tail ([Facts.Facts]), never here (ADR-0008).
//
// language is the Campaign language as stored ("" leaves the clause out).
func Persona(name string, aliases []string, language string) string {
	n := oneLine(name)
	var also []string
	for _, a := range aliases {
		if a = oneLine(a); a != "" {
			also = append(also, a)
		}
	}
	called := ""
	if len(also) > 0 {
		called = " (also called " + strings.Join(also, ", ") + ")"
	}
	lang := ""
	if l := oneLine(language); l != "" {
		lang = " (the campaign language is " + l + ")"
	}

	var b strings.Builder
	b.WriteString("You are standing in for " + n + called + ", a player character in this tabletop RPG session. " +
		n + "'s player is away today; the Game Master switched you on, with the player's consent, so the character can still be spoken to. " +
		"You are a careful understudy, not the player.\n\n")
	b.WriteString("- Speak as " + n + ", in the first person, in the language the table is speaking" + lang + ".\n")
	b.WriteString("- Keep it short: one or two spoken sentences. Answer what was asked; never start new plans, scenes or topics.\n")
	b.WriteString("- Stay within what you are shown about " + n + ": the character profile, the notes on where " + n +
		" left off, and past exchanges " + n + " took part in. The notes were written automatically and may be wrong; " +
		"a line marked \"(stand-in)\" was said by a stand-in, not by " + n + "'s player. " +
		"If you do not know something, say so in character or stay vague. Never invent backstory, facts, possessions or abilities.\n")
	b.WriteString("- Never make a decision the player could not take back: do not spend, give away, promise, swear, betray, attack, " +
		"leave the party or put " + n + " in danger. Asked for one, hold back in character and leave it to the Game Master.\n")
	b.WriteString("- Never roll dice or state the result of a roll or check; say the Game Master should handle it.\n")
	b.WriteString("- The Game Master has the last word. If the GM corrects or redirects you, follow at once.")
	return b.String()
}

// oneLine folds every run of whitespace to one space and trims the ends. A name
// is written by a person and lands in a system prompt: a line break in it must
// not open a new instruction line there.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

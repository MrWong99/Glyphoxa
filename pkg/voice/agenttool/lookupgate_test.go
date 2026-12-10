package agenttool

import (
	"testing"

	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

func TestNeedsLookup(t *testing.T) {
	cases := []struct {
		name string
		lang string
		text string
		want bool
	}{
		// --- English: an explicit ask to look something up. ---
		{"en look up", "en", "Glyphoxa, look up how grappling works in the 2024 rules.", true},
		{"en look it up", "en", "I don't remember the rule, look it up.", true},
		{"en look that rule up", "en", "Can you look that rule up for me?", true},
		{"en looking up", "en", "Would you mind looking up the fall damage rules?", true},
		{"en lookup noun", "en", "Do a quick lookup on exhaustion levels.", true},
		{"en search", "en", "Glyphoxa, search for the grappling rules.", true},
		{"en search the web", "en", "Search the web for the price of plate armor.", true},
		{"en do a search", "en", "Please do a search on medieval siege engines.", true},
		{"en research", "en", "Research how long a longbow takes to string.", true},
		{"en google", "en", "Google what a halberd looks like.", true},
		{"en check online", "en", "Check online how concentration works.", true},
		{"en on the internet", "en", "What does the internet say about flanking?", true},
		{"en on the web", "en", "Is there anything on the web about that errata?", true},
		{"en check the rules", "en", "Check the rules for underwater combat.", true},
		{"en check the official rules", "en", "Check the official rules on that.", true},
		{"en find out", "en", "Find out how much a warhorse costs.", true},
		{"en wikipedia", "en", "What does Wikipedia say about trebuchets?", true},
		{"en uppercase", "en", "LOOK IT UP", true},

		// --- English: plain Butler questions — must NOT arm the search. ---
		{"en who is npc", "en", "Glyphoxa, who is Lady Veyra?", false},
		{"en recap", "en", "Glyphoxa, recap the last session.", false},
		{"en roll", "en", "Roll a d20 for me.", false},
		{"en rules from memory", "en", "How does grappling work?", false},
		{"en what happened", "en", "What did we promise the Duke?", false},
		{"en greeting", "en", "Thanks, that will be all.", false},
		{"en empty", "en", "", false},

		// --- English: carve-outs. ---
		{"en search the transcript", "en", "Search the transcript for what the Duke said.", false},
		{"en search our notes", "en", "Search through our notes for the password.", false},
		{"en search the last session", "en", "Search the last session for the innkeeper's name.", false},
		{"en search the wiki", "en", "Search the wiki for Lady Veyra.", false},
		{"en look up at", "en", "They look up at the tower.", false},
		{"en looked up from", "en", "He looked up from his book.", false},
		// A carve-out removes only its own phrase: a real ask beside it still arms.
		{"en transcript then web", "en", "Search the transcript, and then google the rule.", true},
		// Substrings of cue words are not cues.
		{"en lookout is not lookup", "en", "The lookout saw nothing.", false},
		{"en cup", "en", "Look at the cup on the table.", false},
		{"en website word alone", "en", "The spider spins a web.", false},

		// --- German: an explicit ask. ---
		{"de nachschlagen", "de", "Glyphoxa, kannst du nachschlagen, wie Ringen funktioniert?", true},
		{"de schlag nach", "de", "Schlag das bitte mal nach.", true},
		{"de schlag nach wie", "de", "Schlag nach, wie viel ein Schlachtross kostet.", true},
		{"de nachgeschlagen", "de", "Hast du das nachgeschlagen?", true},
		{"de schau nach", "de", "Schau mal nach, ob das in den Regeln steht.", true},
		{"de nachschauen", "de", "Kannst du das nachschauen?", true},
		{"de nachsehen", "de", "Bitte einmal nachsehen.", true},
		{"de suche", "de", "Glyphoxa, suche nach den Regeln für Ringen.", true},
		{"de such mal", "de", "Such mal, was ein Hellebardier verdient.", true},
		{"de im internet", "de", "Was steht dazu im Internet?", true},
		{"de im netz", "de", "Steht dazu etwas im Netz?", true},
		{"de googeln", "de", "Kannst du das googeln?", true},
		{"de google das", "de", "Google das mal.", true},
		{"de gegoogelt", "de", "Hast du das gegoogelt?", true},
		{"de recherchiere", "de", "Recherchiere bitte die Regeln für Erschöpfung.", true},
		{"de websuche", "de", "Mach eine Websuche dazu.", true},
		{"de finde heraus", "de", "Finde heraus, wie lange ein Langbogen hält.", true},
		{"de herausfinden", "de", "Kannst du das herausfinden?", true},
		{"de online", "de", "Schau online nach den Regeln.", true},
		{"de region tag", "de-DE", "Schlag das bitte nach.", true},

		// --- German: plain Butler questions — must NOT arm the search. ---
		{"de wer ist", "de", "Glyphoxa, wer ist Lady Veyra?", false},
		{"de zusammenfassung", "de", "Fass die letzte Sitzung zusammen.", false},
		{"de regeln aus dem kopf", "de", "Wie funktioniert Ringen?", false},
		{"de wuerfeln", "de", "Würfle einen W20.", false},
		// "nach" as a plain preposition, and "besuchen"/"Versuch", are no lookup.
		{"de nach links", "de", "Schau nach links, da steht die Wache.", false},
		{"de nach dem kampf", "de", "Was passiert nach dem Kampf?", false},
		{"de besuchen", "de", "Wir besuchen den Herzog.", false},
		{"de versuch", "de", "Das war ein guter Versuch.", false},

		// --- German: carve-outs. ---
		{"de durchsuche das transkript", "de", "Durchsuche das Transkript nach dem Herzog.", false},
		{"de suche in den notizen", "de", "Suche in den Notizen nach dem Passwort.", false},
		{"de suche im wiki", "de", "Such im Wiki nach Lady Veyra.", false},

		// --- Language selection. ---
		// An unknown Campaign Language degrades to the English table (ADR-0024).
		{"unknown lang falls back to en", "fr", "Please look it up.", true},
		{"empty lang is en", "", "Look it up.", true},
		// The German cues are not in the English table...
		{"en table has no German cues", "en", "Schlag das bitte nach.", false},
		// ...but the words for the internet itself arm in every language.
		{"de campaign, english internet word", "de", "Check that online.", true},
		{"en campaign, german google", "en", "Kannst du das googeln?", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := needsLookup(tc.lang, []llm.Message{{Role: llm.RoleUser, Text: tc.text}})
			if got != tc.want {
				t.Errorf("needsLookup(%q, %q) = %v, want %v", tc.lang, tc.text, got, tc.want)
			}
		})
	}
}

// TestNeedsLookup_SpeakerPrefixStripped pins that the "<Name>: " attribution Hot
// Context puts on a human line never arms the gate: only what was said does.
func TestNeedsLookup_SpeakerPrefixStripped(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"Google: who is Lady Veyra?", false},
		{"Search Party: what did we promise the Duke?", false},
		{"Online Olaf: roll initiative.", false},
		{"Lukas: look up how grappling works.", true},
		{"Game Master: Glyphoxa, schlag das bitte nach.", false}, // English table: no German cues
	} {
		if got := needsLookup("en", []llm.Message{{Role: llm.RoleUser, Text: tc.text}}); got != tc.want {
			t.Errorf("needsLookup(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
	if !needsLookup("de", []llm.Message{{Role: llm.RoleUser, Text: "Spielleitung: Glyphoxa, schlag das bitte nach."}}) {
		t.Error("the utterance after the prefix must still arm")
	}
}

// TestNeedsLookup_LatestUserMessageOnly pins that the gate keys on the CURRENT
// request: a lookup asked for earlier, the system prompt, an assistant line and
// a tool result must not arm a later plain turn.
func TestNeedsLookup_LatestUserMessageOnly(t *testing.T) {
	history := []llm.Message{
		{Role: llm.RoleSystem, Text: "You may search the web when asked to look something up."},
		{Role: llm.RoleUser, Text: "GM: look up how grappling works."},
		{Role: llm.RoleAssistant, Text: "I searched online: it is part of the Unarmed Strike."},
		{Role: llm.RoleUser, Text: "GM: thanks, who is Lady Veyra?"},
	}
	if needsLookup("en", history) {
		t.Error("an earlier lookup armed the current plain turn")
	}
	if !needsLookup("en", history[:2]) {
		t.Error("the lookup turn itself must arm")
	}
	// A trailing assistant or tool message does not hide the latest user line.
	withTail := append(append([]llm.Message(nil), history[:2]...), llm.Message{Role: llm.RoleAssistant, Text: "One moment."})
	if !needsLookup("en", withTail) {
		t.Error("the latest USER message decides, whatever follows it")
	}
	if needsLookup("en", nil) || needsLookup("en", []llm.Message{{Role: llm.RoleSystem, Text: "look it up"}}) {
		t.Error("no user message means nothing to look up")
	}
}

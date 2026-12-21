package agent

import (
	"strings"
	"unicode"
)

// spokenOutputRule tells the model its words are synthesized, not rendered. It
// is session-constant, so it rides the stable system prompt (ADR-0059's
// cacheable prefix), in English like every other prompt block here. Without it a
// chat-trained model formats for a screen — bold, bullet lists, headings — and a
// TTS voice either reads the markers out or stumbles over them. The
// deterministic [scrubSpoken] in the delivery path is the guarantee; this only
// makes the mistake rarer.
//
// It is rendered only for an Agent whose every reply is spoken: a voiced
// Persona without a [Config.TextSink]. A Butler that may answer in channel text
// (#299) is not told that everything it writes is read aloud, because that is
// not true of it (see [selfPrefixRule]). [spokenOutputParagraph] assembles it
// with the sentences below.
const spokenOutputRule = "Everything you write is spoken aloud by a voice, never shown on a screen. " +
	"Write the way people talk: plain sentences, no markdown, no asterisks, no headings, " +
	"no bullet or numbered lists, no emojis, no code."

// spokenOutputMarkupExemption follows [spokenOutputRule] directly when the
// Voice has an audio-markup instruction (ADR-0022), so the "no markup" rule
// does not read as forbidding the bracketed audio tags the next block asks for.
// It qualifies the markup sentence and nothing else: placed behind
// [stageDirectionRule] it read as exempting actions too. It is worded
// conditionally because the block may instead say "plain prose only" (a voice
// on an ElevenLabs model without tag support, #702).
const spokenOutputMarkupExemption = " Any audio tags the voice instructions below allow are the one exception."

// stageDirectionRule forbids narrated actions and third-person narration (#702):
// the character speaks directly in the first person unless its Persona
// explicitly asks for third-person speech. Paired with [scrubStageDirections]
// in the delivery path, which drops asterisk- and parenthesis-wrapped stage
// directions that still slip through.
const stageDirectionRule = " Speak strictly in character using direct first-person spoken dialogue " +
	"(unless your persona explicitly instructs you to refer to yourself in the third person). " +
	"Say only the words your character says out loud: no stage directions, no narration, " +
	"and no described actions, expressions, or gestures (never narrate what your character does, " +
	"such as \"laughs softly and waves\" or \"*smiles*\")."

// stageDirectionTagRule connects vocal reactions directly to the voice's inline
// audio tags while closing the bracketed-gesture loophole: told "no actions",
// models either narrated them in prose or moved them into square brackets
// ("[leans on the bar]"), which is not a tag of any vocabulary and which a TTS
// engine may read aloud.
const stageDirectionTagRule = " Never describe laughs, sighs, whispers, or tone in narration or asterisks — " +
	"express them only with the supported inline audio tags in square brackets below, " +
	"and never put physical actions or gestures in square brackets."

// spokenOutputParagraph is the spoken-output paragraph of the stable system
// prompt: the format rule, the audio-tag exemption directly behind it when the
// Voice has an audio-markup instruction, then the stage-direction rule.
func spokenOutputParagraph(audioMarkup bool) string {
	if audioMarkup {
		return spokenOutputRule + spokenOutputMarkupExemption + stageDirectionRule + stageDirectionTagRule
	}
	return spokenOutputRule + stageDirectionRule
}

// scrubSpoken removes markdown formatting and wrapped stage directions from one
// sentence on its way to TTS (O12): emphasis markers, heading and bullet
// markers at a line start, blockquote markers, backticks, code fences, and
// single-asterisk or parenthetical stage directions ("*lacht leise*",
// "(winkt ab)"). It is the delivery-path half of [spokenOutputRule] and
// [stageDirectionRule], applied to every spoken sentence — and therefore to
// what is committed to history and recorded in the Transcript, which is what
// the room heard.
//
// It is deliberately conservative:
//
//   - Square brackets are never touched here: valid ElevenLabs v3/v4 audio tags
//     ("[cheerfully]", "[laughs]") are preserved, while out-of-vocabulary
//     brackets are filtered separately by [scrubAudioTags] when the Synthesizer
//     exposes a [tts.AudioTagVocabulary].
//   - Single-asterisk ("*...*") and parenthetical ("(...)") spans containing a
//     known stage-direction action verb (German or English, e.g. "*lacht leise*",
//     "*Flo winkt ab*", "(sighs)") are dropped completely so TTS never reads
//     narrated actions aloud. Bold ("**...**") and emphasized non-action words
//     ("*wirklich*", "*Halt!*") keep their words.
//   - A "*" or "_" run is emphasis only where it OPENS on a word (after a
//     space or at the start: "**Wichtig", "*wirklich*") or CLOSES one — and a
//     closer counts only if an opener came before it on the line, or if it
//     follows punctuation ("Gefahr im Verzug.**": the sentence boundary
//     routinely separates a closer from its opener). Everything else is content
//     and stays: "2*3", "M*A*S*H", "snake_case", "3 * 4", "5*(2+1)", "F*** off".
//   - A "- ", "+ " or "> " in front of a digit is a sign, not a bullet or a
//     quote: "- 5 Grad draußen", "+ 2 auf den Wurf", "> 5 Gold?".
//   - A numbered list keeps its number ("1. Geh nach Norden"): the number is
//     speakable and carries the order.
//
// A sentence with no formatting or stage directions is returned unchanged.
func scrubSpoken(sentence string) string {
	if !strings.ContainsAny(sentence, "*_#`>-+•(") {
		return sentence
	}
	lines := strings.Split(sentence, "\n")
	for i, line := range lines {
		line = strings.ReplaceAll(scrubFence(line), "`", "")
		line = scrubStageDirections(line)
		lines[i] = scrubEmphasis(scrubLineStart(line))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// stageDirectionVerbs are German and English physical/non-verbal action verbs
// that appear inside wrapped roleplay stage directions ("*lacht leise*",
// "*Flo winkt ab*", "(sighs deeply)", "*leans on the bar*"). Ordinary
// auxiliary or speech verbs ("bin", "ist", "hat", "am", "is", "says") are
// deliberately excluded so emphasized spoken words stay intact.
var stageDirectionVerbs = map[string]bool{
	// German
	"atmet": true, "beugt": true, "blickt": true, "blinzelt": true, "brummt": true,
	"deutet": true, "dreht": true, "faltet": true, "flüstert": true, "gähnt": true,
	"geht": true, "greift": true, "grinst": true, "guckt": true, "hebt": true,
	"holt": true, "hustet": true, "keucht": true, "kichert": true, "klatscht": true,
	"klopft": true, "knurrt": true, "kramt": true, "kratzt": true, "lächelt": true,
	"lacht": true, "legt": true, "lehnt": true, "murmelt": true, "nickt": true,
	"nimmt": true, "pfeift": true, "poliert": true, "putzt": true, "räuspert": true,
	"reibt": true, "rollt": true, "runzelt": true, "schaut": true, "schenkt": true,
	"schluckt": true, "schmunzelt": true, "schnaubt": true, "schüttelt": true,
	"senkt": true, "setzt": true, "seufzt": true, "singt": true, "starrt": true,
	"steht": true, "stellt": true, "stemmt": true, "stöhnt": true, "summt": true,
	"tippt": true, "tritt": true, "trommelt": true, "verschränkt": true,
	"wendet": true, "winkt": true, "wirft": true, "wischt": true, "würfelt": true,
	"zeigt": true, "zieht": true, "zuckt": true, "zwinkert": true,
	// English
	"bends": true, "breathes": true, "chuckles": true, "chuckling": true, "claps": true,
	"clears": true, "coughs": true, "crosses": true, "exhales": true, "folds": true,
	"frowns": true, "gasps": true, "giggles": true, "glances": true, "grabs": true,
	"grinning": true, "grins": true, "groans": true, "growls": true, "hums": true,
	"inhales": true, "knocks": true, "laughing": true, "laughs": true, "leaning": true,
	"leans": true, "lifts": true, "looks": true, "lowers": true, "mumbles": true,
	"mutters": true, "nodding": true, "nods": true, "picks": true, "places": true,
	"points": true, "polishes": true, "pours": true, "pulls": true, "raises": true,
	"reaches": true, "rolls": true, "rubs": true, "scratches": true, "sets": true,
	"shakes": true, "shrugging": true, "shrugs": true, "sighing": true, "sighs": true,
	"smiles": true, "smiling": true, "smirks": true, "snorts": true, "stands": true,
	"stares": true, "steps": true, "swallows": true, "takes": true, "taps": true,
	"throws": true, "turns": true, "walks": true, "waves": true, "waving": true,
	"whispering": true, "whispers": true, "whistles": true, "winking": true,
	"winks": true, "wipes": true, "yawns": true,
}

// hasStageDirectionVerb reports whether s contains at least one Unicode word in
// [stageDirectionVerbs].
func hasStageDirectionVerb(s string) bool {
	runes := []rune(s)
	for i := 0; i < len(runes); {
		if !unicode.IsLetter(runes[i]) {
			i++
			continue
		}
		j := i + 1
		for j < len(runes) && unicode.IsLetter(runes[j]) {
			j++
		}
		if stageDirectionVerbs[strings.ToLower(string(runes[i:j]))] {
			return true
		}
		i = j
	}
	return false
}

// scrubStageDirections drops single-asterisk ("*lacht leise*", "*Flo winkt ab*")
// and parenthetical ("(seufzt)", "(smiles softly)") stage directions from one
// line. Double-asterisk bold ("**...**") and emphasized non-action words
// ("*wirklich*", "*Halt!*") are left untouched for [scrubEmphasis].
func scrubStageDirections(line string) string {
	if !strings.ContainsAny(line, "*(") {
		return line
	}
	changed := false
	line, c1 := stripAsteriskStageDirections(line)
	changed = changed || c1
	line, c2 := stripParenStageDirections(line)
	changed = changed || c2
	if !changed {
		return line
	}
	return normalizeDroppedSpaces(line)
}

func stripAsteriskStageDirections(line string) (string, bool) {
	if !strings.ContainsRune(line, '*') {
		return line, false
	}
	runes := []rune(line)
	var b strings.Builder
	b.Grow(len(line))
	dropped := false
	for i := 0; i < len(runes); {
		if runes[i] != '*' {
			b.WriteRune(runes[i])
			i++
			continue
		}
		// Only a single '*' (not '**' or '***') can open an inline stage direction.
		prevIsStar := i > 0 && runes[i-1] == '*'
		nextIsStar := i+1 < len(runes) && runes[i+1] == '*'
		opens := !prevIsStar && !nextIsStar &&
			(i == 0 || unicode.IsSpace(runes[i-1]) || isOpeningPunct(runes[i-1])) &&
			i+1 < len(runes) && isWordRune(runes[i+1])
		if !opens {
			b.WriteRune(runes[i])
			i++
			continue
		}
		// Find the matching single closing '*' on this line.
		closeIdx := -1
		for k := i + 2; k < len(runes); k++ {
			if runes[k] != '*' {
				continue
			}
			// A run of multiple '*' (e.g. '**') is bold markdown, not our closer.
			if (k > 0 && runes[k-1] == '*') || (k+1 < len(runes) && runes[k+1] == '*') {
				break
			}
			if !unicode.IsSpace(runes[k-1]) &&
				(k+1 == len(runes) || unicode.IsSpace(runes[k+1]) || isClosingPunct(runes[k+1])) {
				closeIdx = k
				break
			}
		}
		if closeIdx > i+1 && hasStageDirectionVerb(string(runes[i+1:closeIdx])) {
			dropped = true
			i = closeIdx + 1
			continue
		}
		b.WriteRune(runes[i])
		i++
	}
	if !dropped {
		return line, false
	}
	return b.String(), true
}

func stripParenStageDirections(line string) (string, bool) {
	if !strings.ContainsRune(line, '(') {
		return line, false
	}
	runes := []rune(line)
	var b strings.Builder
	b.Grow(len(line))
	dropped := false
	for i := 0; i < len(runes); {
		if runes[i] != '(' {
			b.WriteRune(runes[i])
			i++
			continue
		}
		closeIdx := -1
		for k := i + 1; k < len(runes); k++ {
			if runes[k] == '(' {
				break // nested parens (e.g. math): leave alone
			}
			if runes[k] == ')' {
				closeIdx = k
				break
			}
		}
		if closeIdx > i+1 && hasStageDirectionVerb(string(runes[i+1:closeIdx])) {
			dropped = true
			i = closeIdx + 1
			continue
		}
		b.WriteRune(runes[i])
		i++
	}
	if !dropped {
		return line, false
	}
	return b.String(), true
}

// scrubAudioTags removes square-bracket spans ("[...]") from sentence unless
// their lower-cased, trimmed inner name is in allowed. When allowed is empty
// (a voice on a model with no audio-tag support), every bracketed span is
// removed. A sentence with no disallowed brackets is returned unchanged.
func scrubAudioTags(sentence string, allowed map[string]bool) string {
	if !strings.ContainsRune(sentence, '[') {
		return sentence
	}
	lines := strings.Split(sentence, "\n")
	droppedAny := false
	for li, line := range lines {
		if !strings.ContainsRune(line, '[') {
			continue
		}
		runes := []rune(line)
		var b strings.Builder
		b.Grow(len(line))
		droppedLine := false
		for i := 0; i < len(runes); {
			if runes[i] != '[' {
				b.WriteRune(runes[i])
				i++
				continue
			}
			closeIdx := -1
			for k := i + 1; k < len(runes); k++ {
				if runes[k] == '[' {
					break
				}
				if runes[k] == ']' {
					closeIdx = k
					break
				}
			}
			if closeIdx > i {
				key := strings.ToLower(strings.TrimSpace(string(runes[i+1 : closeIdx])))
				if key != "" && allowed[key] {
					b.WriteString(string(runes[i : closeIdx+1]))
				} else {
					droppedLine = true
					droppedAny = true
				}
				i = closeIdx + 1
				continue
			}
			b.WriteRune(runes[i])
			i++
		}
		if droppedLine {
			lines[li] = normalizeDroppedSpaces(b.String())
		}
	}
	if !droppedAny {
		return sentence
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// normalizeDroppedSpaces collapses runs of horizontal spaces left behind after
// a dropped stage direction or bracket tag and removes spaces directly before
// punctuation (e.g. "Hallo *lacht*." -> "Hallo.").
func normalizeDroppedSpaces(line string) string {
	trimmed := strings.TrimSpace(line)
	var out []rune
	out = make([]rune, 0, len(trimmed))
	prevSpace := false
	for _, r := range trimmed {
		if r == ' ' || r == '\t' {
			if !prevSpace {
				out = append(out, ' ')
				prevSpace = true
			}
			continue
		}
		if prevSpace && strings.ContainsRune(".,;:!?", r) && len(out) > 0 {
			out = out[:len(out)-1]
		}
		prevSpace = false
		out = append(out, r)
	}
	return string(out)
}

// scrubFence blanks a code-fence line ("```" or "```json"): the fence and its
// language tag are markup with nothing to say. A line that merely opens with
// three backticks and goes on ("```Hallo Welt```") keeps its words — the
// backticks themselves are removed by the caller.
func scrubFence(line string) string {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "```") {
		return line
	}
	tag := strings.TrimLeft(trimmed, "`")
	for _, r := range tag {
		if !isWordRune(r) && r != '+' && r != '-' {
			return line
		}
	}
	return ""
}

// scrubLineStart strips the block markers markdown recognizes at the start of a
// line: a "> " blockquote, a "# " … "###### " heading, and a "- " / "* " /
// "+ " / "• " bullet. Each marker needs the whitespace after it, so "#1",
// "-5 Grad" and "*lacht*" are left for [scrubEmphasis] or left alone; and "-",
// "+" and ">" are left alone in front of a digit, where they are a sign or a
// comparison the sentence needs ("- 5 Grad draußen").
func scrubLineStart(line string) string {
	trimmed := strings.TrimLeft(line, " \t")
	rest := trimmed
	for strings.HasPrefix(rest, "> ") && !startsWithDigit(rest[1:]) {
		rest = strings.TrimLeft(rest[1:], " \t")
	}
	switch {
	case strings.HasPrefix(rest, "#"):
		n := 0
		for n < len(rest) && rest[n] == '#' {
			n++
		}
		if n <= 6 && n < len(rest) && (rest[n] == ' ' || rest[n] == '\t') {
			rest = strings.TrimLeft(rest[n:], " \t")
		}
	case strings.HasPrefix(rest, "- "), strings.HasPrefix(rest, "+ "):
		if !startsWithDigit(rest[1:]) {
			rest = strings.TrimLeft(rest[1:], " \t")
		}
	case strings.HasPrefix(rest, "* "):
		rest = strings.TrimLeft(rest[1:], " \t")
	case strings.HasPrefix(rest, "• "):
		rest = strings.TrimLeft(rest[len("•"):], " \t")
	}
	if len(rest) == len(trimmed) {
		return line // nothing stripped: keep the line byte-identical
	}
	return rest
}

// startsWithDigit reports whether the first non-space rune of s is a digit.
func startsWithDigit(s string) bool {
	for _, r := range s {
		if r == ' ' || r == '\t' {
			continue
		}
		return unicode.IsDigit(r)
	}
	return false
}

// scrubEmphasis drops the runs of "*" and "_" that markdown would read as
// emphasis and keeps the ones that are content (see [scrubSpoken] for the
// rule).
func scrubEmphasis(line string) string {
	if !strings.ContainsAny(line, "*_") {
		return line
	}
	runes := []rune(line)
	var b strings.Builder
	b.Grow(len(line))
	open := 0 // openers dropped on this line and not yet closed
	for i := 0; i < len(runes); {
		r := runes[i]
		if r != '*' && r != '_' {
			b.WriteRune(r)
			i++
			continue
		}
		j := i
		for j < len(runes) && runes[j] == r {
			j++
		}
		atStart, atEnd := i == 0, j == len(runes)
		var prev, next rune
		if !atStart {
			prev = runes[i-1]
		}
		if !atEnd {
			next = runes[j]
		}
		opens := (atStart || unicode.IsSpace(prev) || isOpeningPunct(prev)) && !atEnd && isWordRune(next)
		closes := !atStart && !unicode.IsSpace(prev) && (atEnd || unicode.IsSpace(next) || isClosingPunct(next))
		switch {
		case opens:
			open++
		case closes && open > 0:
			open--
		case closes && !isWordRune(prev):
			// an orphaned closer behind punctuation: its opener was in the
			// previous sentence
		default:
			b.WriteString(string(runes[i:j])) // content
		}
		i = j
	}
	return b.String()
}

// isOpeningPunct reports whether r can stand directly in front of an emphasized
// word.
func isOpeningPunct(r rune) bool { return strings.ContainsRune("(\"'„“‚‘«»", r) }

// isClosingPunct reports whether r can stand directly behind an emphasized
// word.
func isClosingPunct(r rune) bool { return strings.ContainsRune(".,;:!?)\"'“”‘’«»…", r) }

// isWordRune reports whether r is part of a word for the emphasis test.
func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

package agenttool

import (
	"regexp"

	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

// The lookup-intent gate (ADR-0071) is the dice gate's twin for web_search: the
// [Engine] declares the Tool only on a turn whose latest user utterance asks for
// a lookup. On every other turn the model cannot search, whatever it decides.
//
// That is what makes a default-on web search defensible. Without the gate a
// miss in the campaign's own tools ("who is Lady Veyra?") could send a campaign
// name to the Search Backend and cost the table seconds of silence; with it, a
// search needs the Game Master to say "look it up", "search", "check online".
//
// Like the dice gate it is RECALL-biased, and more cheaply so: arming only
// DECLARES the Tool, whose description still tells the model to search on an
// explicit ask alone, while a missed arm leaves the GM to rephrase. So cues are
// matched broadly and only two everyday shapes are carved out: searching the
// campaign's own stores ("search the transcript"), which other Tools serve, and
// "look up at/from/to", which is no lookup. Tune here; a language is a data
// change. Go's \b is ASCII-only, so no pattern puts \b next to an umlaut.

// lookupAnyLanguage are the cues that mean the same in every table language:
// the words a GM uses for the internet itself.
var lookupAnyLanguage = regexp.MustCompile(`(?i)\b(goog(le|el)\w*|gegoogelt|internet\w*|online|wikipedia|web\s*search|web-?suche)\b`)

// lookupKeywords maps a gate language to its lookup cues. The language key is
// the one [gateLanguage] yields (a language with no table degrades to "en").
var lookupKeywords = map[string][]*regexp.Regexp{
	"en": {
		// "look up X", "look it up", "look the rule up", "a lookup".
		regexp.MustCompile(`(?i)\blook(s|ed|ing)?\s+(\S+\s+){0,4}?up\b`),
		regexp.MustCompile(`(?i)\blook-?up\b`),
		// "search", "search for", "do a search", "research", "browse".
		regexp.MustCompile(`(?i)\b(search(es|ed|ing)?|research(es|ed|ing)?|brows(e|es|ed|ing))\b`),
		// "on the web", "check the rules", "find out".
		regexp.MustCompile(`(?i)\b(on|in|from|check|across)\s+the\s+(web|net)\b`),
		regexp.MustCompile(`(?i)\bcheck\s+(the\s+|what\s+the\s+)?(official\s+)?(rules?|rulebooks?|srd|errata)\b`),
		regexp.MustCompile(`(?i)\bfind\s+out\b`),
	},
	"de": {
		// nachschlagen, nachgeschlagen, nachzuschlagen; nachschauen, nachsehen,
		// nachgucken, nachlesen and their participles.
		regexp.MustCompile(`(?i)nach(ge|zu)?(schlag|schlug|schau|seh|sieh|guck|les|lies)`),
		// The separated forms: "schlag das mal nach", "schau bitte nach, wie …".
		// "nach" must END its clause or lead into a question word, so the
		// preposition ("schau nach links") does not arm.
		regexp.MustCompile(`(?i)\b(schlag|schlage|schlagt|schlagen|schau|schaue|schaut|schauen|sieh|seht|sehen|guck|gucke|guckt|gucken|lies|lest|lesen)\b[^.!?]{0,60}?\bnach\s*([.!?,;:]|$|\s+(wie|was|ob|wann|wo|wer|welch\w*|warum|wieso|bitte|mal)\b)`),
		// suchen and Suche: "such mal", "suche nach …", "eine Suche".
		regexp.MustCompile(`(?i)\b(such|suche|suchst|sucht|suchen|gesucht)\b`),
		// recherchieren, Recherche; herausfinden, "finde heraus".
		regexp.MustCompile(`(?i)recherch`),
		regexp.MustCompile(`(?i)herausfind|herauszufind|rausfind|\bfind(e|et|en)?\b[^.!?]{0,60}?\b(he)?raus\b`),
		// "im Netz", "im Web".
		regexp.MustCompile(`(?i)\bim\s+(netz|web)\b`),
	},
}

// lookupCarveOuts are removed from the utterance before the cues are tried, per
// gate language: phrases that contain a cue word but ask for something else.
var lookupCarveOuts = map[string][]*regexp.Regexp{
	"en": {
		// Searching the campaign's own stores is transcript_search / kg_query.
		regexp.MustCompile(`(?i)\b(search(es|ed|ing)?|research(es|ed|ing)?|brows(e|es|ed|ing))\s+(through\s+|in\s+|within\s+)?((the|our|your|my|this|last|that)\s+)*(transcripts?|notes?|wiki|knowledge(\s+graph)?|campaign|logs?|sessions?|recaps?|journal)\b`),
		// Looking up at, from, to or into something is not a lookup.
		regexp.MustCompile(`(?i)\blook(s|ed|ing)?\s+up\s+(at|from|to|into|toward|towards)\b`),
	},
	"de": {
		regexp.MustCompile(`(?i)\b(durch)?(such|suche|suchst|sucht|suchen|gesucht)\s+(in\s+|im\s+)?((de[nmrs]|das|die|unser\w*|dein\w*|mein\w*|letzte\w*)\s+)*(transkript\w*|notizen|wiki|wissens\w*|kampagne\w*|protokoll\w*|sitzung\w*|aufzeichnung\w*|journal\w*)`),
	},
}

// needsLookup reports whether the latest user utterance asks for a lookup, so
// the [Engine] declares web_search only then.
//
// Like [needsDice] it inspects ONLY the most recent user message, with its
// "<Name>: " speaker prefix removed: a lookup three turns ago must not keep the
// Tool declared, and a speaker's name must not arm it. An empty or absent user
// message yields false.
func needsLookup(lang string, messages []llm.Message) bool {
	text := stripSpeakerPrefix(latestUserText(messages))
	if text == "" {
		return false
	}
	gl := gateLanguage(lang)
	for _, re := range lookupCarveOuts[gl] {
		text = re.ReplaceAllString(text, " ")
	}
	if lookupAnyLanguage.MatchString(text) {
		return true
	}
	for _, re := range lookupKeywords[gl] {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

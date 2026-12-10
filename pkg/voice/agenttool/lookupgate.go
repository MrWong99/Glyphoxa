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
// A cue is an ASK, in the forms an ask takes: the imperative, the infinitive
// after "can you", the -ing form after "would you mind". The same verbs in the
// past tense or the third person tell of the campaign ("we searched the crypt",
// "wen sucht die Stadtwache?") and are not cues. Where one form serves both
// ("find out", "research", "suche"), the carve-outs remove the recall shapes
// before the cues are tried:
//
//   - a lookup IN the campaign's own stores ("look it up in the transcript",
//     "schlag das im Wiki nach"), which transcript_search and kg_query serve;
//   - a cue word governed by the table's own past ("what did we find out",
//     "was the party searching for", "our research", "die Suche nach …",
//     "haben wir nachgelesen");
//   - "look up at/from/to", which is no lookup.
//
// A carve-out removes only its own phrase, so a real ask beside it still arms.
//
// Arming only DECLARES the Tool, whose description still tells the model to
// search on an explicit ask alone, while a missed arm leaves the Game Master to
// rephrase. A campaign-recall question that arms, though, is the case the gate
// exists to exclude, so recall shapes are carved out rather than tolerated.
// Tune here; a language is a data change. Go's \b and \w are ASCII-only, so no
// pattern puts \b next to an umlaut or expects \w to cross one.

// lookupAnyLanguage are the cues that mean the same in every table language:
// the words a GM uses for the internet itself.
var lookupAnyLanguage = regexp.MustCompile(`(?i)\b(goog(le|el)\w*|gegoogelt|internet\w*|online|wikipedia|web\s*search|web-?suche)\b`)

// Fragments shared by the cue and carve-out tables.
const (
	// enWord is one word of a clause: punctuation ends the run, so a cue never
	// reaches across a sentence or a comma for its second half.
	enWord = `[^\s.!?,;]+\s+`
	// enRulebook is what "check …" and "what do … say" may name.
	enRulebook = `(rules?|rulebooks?|srd|errata|(player['’]?s\s+)?handbook|phb|dmg)`
	// enStoreDet and enStore name one of the campaign's own stores, as in
	// "in our notes". "wiki" is a whole word: Wikipedia is the web.
	enStoreDet = `((the|our|your|my|this|last|that|previous|earlier)\s+)*`
	enStore    = `(transcripts?|notes?|wiki|knowledge(\s+(graph|base))?|logs?|sessions?|recaps?|journal)\b`

	// deStoreDet and deStore are the German counterparts.
	deStoreDet = `((de[nmrs]|das|die|unser\w*|dein\w*|mein\w*|letzte\w*)\s+)*`
	deStore    = `(transkript\w*|notizen|wiki\b|wissens\w*|kampagne\w*|protokoll\w*|sitzung\w*|aufzeichnung\w*|journal\w*)`
	// deNachVerb is nachschlagen, nachschauen, nachsehen, nachgucken, nachlesen
	// in every joined form (nachgeschlagen, nachzusehen, …).
	deNachVerb = `nach(ge|zu)?(schlag|schlug|schau|seh|sieh|guck|les|lies)`
	// deRules names the rules as a thing to consult: "die Regeln", "das
	// Regelwerk", "in den Regeln", "im Regelbuch". "Hausregeln" is one word and
	// does not match: house rules are the campaign's own.
	deRules = `(die\s+(offiziellen\s+)?regeln|das\s+(offizielle\s+)?regel\w+|in\s+den\s+(offiziellen\s+)?regeln|im\s+(offiziellen\s+)?regel\w+)\b`
)

// lookupKeywords maps a gate language to its lookup cues. The language key is
// the one [gateLanguage] yields (a language with no table degrades to "en").
// The English cues are also tried for every other language ([needsLookup]).
var lookupKeywords = map[string][]*regexp.Regexp{
	"en": {
		// "look up X", "look it up", "look the rule up", "looking that up", "a
		// lookup". Not "looked up" or "looks up": those narrate.
		regexp.MustCompile(`(?i)\blook(ing)?\s+(` + enWord + `){0,4}?up\b`),
		regexp.MustCompile(`(?i)\blook-?up\b`),
		// "search", "search for", "do a search", "searching", "research",
		// "browse". Not "searched" or "searches".
		regexp.MustCompile(`(?i)\b(search(ing)?|research(ing)?|brows(e|ing))\b`),
		// "on the web", "check the rules", "what do the rules say", "find out".
		regexp.MustCompile(`(?i)\b(on|in|from|check|across)\s+the\s+(web|net)\b`),
		regexp.MustCompile(`(?i)\bcheck\s+(the\s+|what\s+the\s+)?(official\s+)?` + enRulebook + `\b`),
		regexp.MustCompile(`(?i)\bwhat\s+(do|does|did)\s+the\s+(official\s+)?` + enRulebook + `\s+say\b`),
		regexp.MustCompile(`(?i)\bfind\s+out\b`),
	},
	"de": {
		// nachschlagen, nachgeschlagen, nachzuschlagen; nachschauen, nachsehen,
		// nachgucken, nachlesen and their participles.
		regexp.MustCompile(`(?i)` + deNachVerb),
		// The separated forms: "schlag das mal nach", "schau bitte nach, wie …".
		// "nach" must END its clause or lead into a question word, so the
		// preposition ("schau nach links") does not arm.
		regexp.MustCompile(`(?i)\b(schlag|schlage|schlagt|schlagen|schau|schaue|schaut|schauen|sieh|seht|sehen|guck|gucke|guckt|gucken|lies|lest|lesen)\b[^.!?]{0,60}?\bnach\s*([.!?,;:]|$|\s+(wie|was|ob|wann|wo|wer|welch\w*|warum|wieso|bitte|mal)\b)`),
		// "schau nach den Regeln für …": "nach" as a preposition, but of the rules.
		regexp.MustCompile(`(?i)\b(schau\w*|guck\w*|sieh|seht|lies|lest)\b[^.!?,;]{0,30}?\bnach\s+(de[nmr]\s+)?(offiziellen\s+)?regel\w*`),
		// "prüf das in den Regeln", "guck im Regelwerk".
		regexp.MustCompile(`(?i)\b(prüf\w*|pruef\w*|check\w*|schau\w*|guck\w*|sieh|seht|lies|lest)\b[^.!?,;]{0,40}?\b(in\s+den\s+(offiziellen\s+)?regeln|im\s+(offiziellen\s+)?regel\w+)\b`),
		// "was sagen die Regeln zu …", "was steht im Regelwerk".
		regexp.MustCompile(`(?i)\bwas\s+(sagen|sagt|steht)\b[^.!?,;]{0,20}?\b` + deRules),
		// suchen as an ask: the imperative and second person ("such mal", "suche
		// nach …", "suchst du …"), the infinitive after a second-person modal
		// ("kannst du … suchen"). Not "sucht", "gesucht" or a bare "suchen",
		// which tell what someone in the fiction is looking for.
		regexp.MustCompile(`(?i)\b(such|suche|suchst)\b`),
		regexp.MustCompile(`(?i)\b(kannst|könntest|koenntest|könnt|koennt|würdest|wuerdest|magst|willst|sollst|bitte)\b[^.!?]{0,60}?\bsuchen\b`),
		// recherchieren, Recherche; herausfinden, "finde heraus".
		regexp.MustCompile(`(?i)recherch`),
		regexp.MustCompile(`(?i)herausfind|herauszufind|rausfind|\bfind(e|et|en)?\b[^.!?]{0,60}?\b(he)?raus\b`),
		// "im Netz", "im Web", "durchsuche das Netz".
		regexp.MustCompile(`(?i)\bim\s+(netz|web)\b`),
		regexp.MustCompile(`(?i)durchsuch\w*\s+das\s+(netz|web)\b`),
	},
}

// lookupCarveOuts are removed from the utterance before the cues are tried, per
// gate language: phrases that contain a cue word but ask for something else.
var lookupCarveOuts = map[string][]*regexp.Regexp{
	"en": {
		// Searching the campaign's own stores is transcript_search / kg_query.
		regexp.MustCompile(`(?i)\b(search(es|ed|ing)?|research(es|ed|ing)?|brows(e|es|ed|ing))\s+(through\s+|in\s+|within\s+)?((the|our|your|my|this|last|that)\s+)*(transcripts?|notes?|wiki|knowledge(\s+graph)?|campaign|logs?|sessions?|recaps?|journal)\b`),
		// So is any lookup IN one of them: "look up Lady Veyra in the
		// transcript", "find out from our notes what …".
		regexp.MustCompile(`(?i)\b(look(ing)?\s+(` + enWord + `){0,4}?up|look-?up|search(ing)?|research(ing)?|brows(e|ing)|find\s+out|check)\b[^.!?,;]{0,80}?\b(in|from|through|within)\s+` + enStoreDet + enStore),
		// Looking up at, from, to or into something is not a lookup.
		regexp.MustCompile(`(?i)\blook(s|ed|ing)?\s+up\s+(at|from|to|into|toward|towards)\b`),
		// The table's own past and future: "what did we find out", "did the
		// party ever find out", "when do we find out". "Can we find out how …"
		// is an ask and stays.
		regexp.MustCompile(`(?i)\b(did|didn['’]?t|do|does|will|would|when|where|how|what|until|before|after|once|if)\s+(we|they|he|she|i|the\s+[^\s.!?,;]+|our\s+[^\s.!?,;]+)\s+(ever\s+|finally\s+|even\s+|already\s+)?finds?\s+out\b`),
		// "did we search the crypt", "did you look that up".
		regexp.MustCompile(`(?i)\b(did|didn['’]?t)\s+(` + enWord + `){1,3}?(search|research|browse|look)\b`),
		// "who was the party searching for", "what were we researching".
		regexp.MustCompile(`(?i)\b(was|were|is|are|am|been|be)\s+(` + enWord + `){0,3}?(searching|researching|browsing)\b`),
		// "our research in the library": the noun, owned by the table.
		regexp.MustCompile(`(?i)\b(our|their|his|her|my|your|the\s+party['’]?s)\s+research\b`),
	},
	"de": {
		// Searching the campaign's own stores is transcript_search / kg_query.
		regexp.MustCompile(`(?i)\b(durch)?(such|suche|suchst|sucht|suchen|gesucht)\s+(in\s+|im\s+)?` + deStoreDet + deStore),
		// So is any lookup IN one of them, with the separated verb ("schlag das
		// im Transkript nach") or the joined one ("im Wiki nachsehen").
		regexp.MustCompile(`(?i)\b(schlag\w*|schau\w*|sieh|seht|sehen|guck\w*|lies|lest|lesen|such\w*|find\w*|prüf\w*|pruef\w*)\b[^.!?,;]{0,60}?\b(im|in|ins|aus)\s+` + deStoreDet + deStore + `(\s+nach\b)?`),
		regexp.MustCompile(`(?i)\b(im|in|ins|aus)\s+` + deStoreDet + deStore + `[^.!?,;]{0,40}?` + deNachVerb + `\w*`),
		// "die Nachlese" is a recap, not nachlesen.
		regexp.MustCompile(`(?i)\bnachlese\b`),
		// The table's own past: "was haben wir nachgelesen", "wir haben dazu
		// recherchiert". "Hast du das nachgeschlagen?" asks the Butler and stays.
		regexp.MustCompile(`(?i)\b(haben|hatten|hat|hatte|habt)\s+(wir|sie|er|die\s+\S+|der\s+\S+)\b[^.!?]{0,60}?(nachge(schlag|schau|seh|guck|les)\w*|recherchiert)`),
		regexp.MustCompile(`(?i)\b(wir|sie)\s+(haben|hatten)\b[^.!?]{0,60}?(nachge(schlag|schau|seh|guck|les)\w*|recherchiert)`),
		// "die Suche nach dem Herzog", "unsere Recherche": the noun, owned by
		// the table. "eine Suche" and "Websuche" are asks and stay.
		regexp.MustCompile(`(?i)\b(die|der|unsere[rn]?|eure[rn]?|ihre[rn]?|seine[rn]?|meine[rn]?|deine[rn]?)\s+(suche|recherche\w*)\b`),
		// "wann finden wir heraus, wer …".
		regexp.MustCompile(`(?i)\bfinden\s+(wir|sie)\b[^.!?]{0,40}?\b(he)?raus\b`),
		regexp.MustCompile(`(?i)\b(wir|sie)\s+finden\b[^.!?]{0,40}?\b(he)?raus\b`),
	},
}

// needsLookup reports whether the latest user utterance asks for a lookup, so
// the [Engine] declares web_search only then.
//
// Like [needsDice] it inspects ONLY the most recent user message, with its
// "<Name>: " speaker prefix removed: a lookup three turns ago must not keep the
// Tool declared, and a speaker's name must not arm it. An empty or absent user
// message yields false.
//
// The campaign language picks the cue table, and the English table is tried as
// well for every other language: a German table says "look that up" too, and
// the English cue words are no German words, so the extra recall costs no
// precision. The reverse does not hold, so an English campaign reads the
// English table alone.
func needsLookup(lang string, messages []llm.Message) bool {
	text := stripSpeakerPrefix(latestUserText(messages))
	if text == "" {
		return false
	}
	langs := []string{gateLanguage(lang)}
	if langs[0] != "en" {
		langs = append(langs, "en")
	}
	// Every carve-out first, so a recall phrase is gone before any cue is tried.
	for _, gl := range langs {
		for _, re := range lookupCarveOuts[gl] {
			text = re.ReplaceAllString(text, " ")
		}
	}
	if lookupAnyLanguage.MatchString(text) {
		return true
	}
	for _, gl := range langs {
		for _, re := range lookupKeywords[gl] {
			if re.MatchString(text) {
				return true
			}
		}
	}
	return false
}

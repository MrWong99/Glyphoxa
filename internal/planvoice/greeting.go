package planvoice

import (
	"context"
	"slices"
	"strings"
)

// The Butler's opening line. When the first person the call listens to is in
// the channel, the Butler greets them, says what it can do here and offers a
// few things they could simply say. The line is assembled from fixed phrases,
// not generated: it must be ready the instant somebody joins, it must never
// promise a tool this Butler was not granted, and an opening that costs a
// model call before anyone has asked anything is spend nobody chose.
//
// It is spoken, not written to the Planning Thread: it is ceremony, it would
// repeat on every call, and an assistant row at the head of an empty thread
// is a role order some providers refuse.

// capability is one thing the Butler can offer in a Planning Call, tied to the
// chat tool that makes it true. can completes "I can …" / "Ich kann …";
// starter is something the caller could say to use it.
type capability struct {
	tool                 string
	canEN, canDE         string
	starterEN, starterDE string
}

// capabilities are listed in the order the Butler names them.
var capabilities = []capability{
	{
		tool:  "search_transcripts",
		canEN: "look up what was said in past sessions", canDE: "in vergangenen Sessions nachschlagen",
		starterEN: "What happened last session?", starterDE: "Was ist in der letzten Session passiert?",
	},
	{
		tool:  "find_node",
		canEN: "search the campaign wiki", canDE: "im Kampagnen-Wiki suchen",
		starterEN: "What do we know about a certain place?", starterDE: "Was wissen wir über einen bestimmten Ort?",
	},
	{
		tool:  "appearances_of",
		canEN: "tell you when someone last came up", canDE: "das letzte Auftreten einer Figur finden",
		starterEN: "When did a certain character last come up?", starterDE: "Wann kam eine bestimmte Figur zuletzt vor?",
	},
	{
		tool:  "recap",
		canEN: "summarise recent sessions", canDE: "die letzten Sessions zusammenfassen",
		starterEN: "What happened last session?", starterDE: "Was ist in der letzten Session passiert?",
	},
	{
		// Worded without saying who approves: in the GM's own call that is the
		// listener, in a call open to all it is somebody else.
		tool:  "propose_knowledge",
		canEN: "note things down for approval", canDE: "Dinge zur Freigabe notieren",
		starterEN: "Note down an idea for me.", starterDE: "Notiere eine Idee für mich.",
	},
	{
		// Preparing a scene is prepare_scene's work; list_scenes alone only
		// reads, and is not worth a clause of its own.
		tool:  "prepare_scene",
		canEN: "prepare scenes", canDE: "Szenen vorbereiten",
		starterEN: "Help me prepare a scene.", starterDE: "Hilf mir, eine Szene vorzubereiten.",
	},
	{
		tool:  "create_npc",
		canEN: "manage NPCs", canDE: "NPCs verwalten",
		starterEN: "Create an NPC.", starterDE: "Leg einen NPC an.",
	},
	{
		tool:  "web_search",
		canEN: "search the web", canDE: "im Web suchen",
		starterEN: "Look something up online.", starterDE: "Schlag etwas online nach.",
	},
}

// starterOrder is which capabilities' starters are offered first: the ones a
// GM most often opens with, so the two or three that fit are the useful ones.
var starterOrder = []string{"recap", "create_npc", "search_transcripts", "prepare_scene", "web_search", "appearances_of", "find_node", "propose_knowledge"}

// manyCapabilities is the count from which the capability sentence is long
// enough that only two starters follow it; below it there is room for three.
const manyCapabilities = 4

// Starters that need no tool: what the Butler offers when its capabilities
// give fewer than two.
const (
	ideasStarterEN = "Give me three ideas for the next session."
	ideasStarterDE = "Gib mir drei Ideen für die nächste Session."
	planStarterEN  = "Help me plan how the next session opens."
	planStarterDE  = "Hilf mir, den Einstieg in die nächste Session zu planen."
)

// isGerman reports whether a campaign language code selects the German
// wording. Everything else gets English.
func isGerman(language string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(language)), "de")
}

// Greeting words the Butler's opening line in the campaign's language
// (a code starting with "de" is German, everything else English): one
// sentence of greeting that names the Butler, one that lists what it can do —
// ONLY the capabilities whose chat tool is in granted — and two or three
// things the caller could say, drawn from those same capabilities. granted is
// the list of usable chat tool names ([planchat.GreetingFacts.Tools]); names
// it does not know are ignored. An empty butlerName leaves the name out. The
// result is never empty and stays under about sixty words.
func Greeting(language, butlerName string, granted []string) string {
	german := isGerman(language)
	has := make(map[string]bool, len(granted))
	for _, name := range granted {
		has[name] = true
	}

	var can []string
	for _, c := range capabilities {
		if !has[c.tool] {
			continue
		}
		if german {
			can = append(can, c.canDE)
		} else {
			can = append(can, c.canEN)
		}
	}

	wanted := 3
	if len(can) >= manyCapabilities {
		wanted = 2
	}
	var starters []string
	for _, name := range starterOrder {
		if len(starters) == wanted {
			break
		}
		if !has[name] {
			continue
		}
		starter := capabilityOf(name).starterEN
		if german {
			starter = capabilityOf(name).starterDE
		}
		// Two capabilities may share a starter (a recap and a transcript
		// search both answer "what happened last session").
		if !slices.Contains(starters, starter) {
			starters = append(starters, starter)
		}
	}
	fillers := []string{ideasStarterEN, planStarterEN}
	if german {
		fillers = []string{ideasStarterDE, planStarterDE}
	}
	for _, filler := range fillers {
		if len(starters) >= 2 {
			break
		}
		starters = append(starters, filler)
	}

	name := strings.TrimSpace(butlerName)
	var b strings.Builder
	if german {
		if name != "" {
			b.WriteString("Hallo, ich bin " + name + " und helfe dir bei der Vorbereitung.")
		} else {
			b.WriteString("Hallo, ich helfe dir bei der Vorbereitung.")
		}
		if len(can) > 0 {
			b.WriteString(" Ich kann " + list(can, " und ") + ".")
		} else {
			b.WriteString(" Erzähl mir, woran du arbeitest, und wir denken es gemeinsam durch.")
		}
		b.WriteString(" Sag zum Beispiel: " + strings.Join(starters, " Oder: "))
		return b.String()
	}
	if name != "" {
		b.WriteString("Hello, I am " + name + ", here to help you plan.")
	} else {
		b.WriteString("Hello, I am here to help you plan.")
	}
	if len(can) > 0 {
		// Three or more take the serial comma: read aloud it is the pause that
		// keeps the last two items apart.
		and := " and "
		if len(can) > 2 {
			and = ", and "
		}
		b.WriteString(" I can " + list(can, and) + ".")
	} else {
		b.WriteString(" Tell me what you are working on, and we will think it through together.")
	}
	b.WriteString(" You could say: " + strings.Join(starters, " Or: "))
	return b.String()
}

// list joins items with commas and puts and before the last one.
func list(items []string, and string) string {
	if len(items) == 1 {
		return items[0]
	}
	return strings.Join(items[:len(items)-1], ", ") + and + items[len(items)-1]
}

// capabilityOf returns the capability a chat tool grants; the zero value for a
// tool that grants none.
func capabilityOf(tool string) capability {
	for _, c := range capabilities {
		if c.tool == tool {
			return c
		}
	}
	return capability{}
}

// The generic opening line, for when the Butler's name and grants cannot be
// read: it names no one and assumes the default belt.
const (
	staticGreetingEN = "Hello, I am here to help you plan. I can look up what happened in past sessions, find things in your campaign wiki, give you a recap, note things down for you to approve, and prepare scenes. You could ask: what happened last session? Or: when did a certain character last come up? Or just tell me what you want to prepare."
	staticGreetingDE = "Hallo, ich helfe dir bei der Vorbereitung. Ich kann nachschlagen, was in vergangenen Sessions passiert ist, Einträge in eurem Kampagnen-Wiki finden, eine Zusammenfassung geben, Dinge zur Freigabe notieren und Szenen vorbereiten. Frag mich zum Beispiel: Was ist in der letzten Session passiert? Oder: Wann kam eine bestimmte Figur zuletzt vor? Oder sag einfach, was du vorbereiten möchtest."
)

// StaticGreeting is the generic opening line in the campaign's language: what
// the Butler says when [Greeting] has nothing to be assembled from.
func StaticGreeting(language string) string {
	if isGerman(language) {
		return staticGreetingDE
	}
	return staticGreetingEN
}

// openBelt is the default chat belt of a call open to all: the default grants
// without the Scene tools, which such a call withholds.
var openBelt = []string{"search_transcripts", "find_node", "appearances_of", "recap", "propose_knowledge"}

// Greeting is the opening line of this call: [Greeting] over the Butler's name
// and the chat tools this call's exchanges can actually use — read through the
// engine under the same marks the exchanges run with, so a call open to all
// does not offer to prepare scenes. When that read fails or takes too long the
// Butler still greets, with the generic line. It asks no model, spends
// nothing, and never returns "".
//
// The line is only worded here. Whether the caller heard it is the voice
// loop's to say ([Brain.MarkGreeted]).
func (b *Brain) Greeting(ctx context.Context) string {
	language := b.cfg.Campaign.Language
	// Nobody has spoken yet, so a call open to all words its opening without the
	// Scene tools whoever is in the channel.
	ctx, cancel := context.WithTimeout(b.scoped(ctx, !b.cfg.OpenToAll), b.factsTimeout)
	defer cancel()
	facts, err := b.cfg.Engine.VoiceGreetingFacts(ctx, b.cfg.TenantID, b.cfg.Campaign)
	if err != nil {
		b.log.Warn("planvoice: greeting facts unavailable; using the generic greeting",
			"tenant_id", b.cfg.TenantID, "campaign_id", b.cfg.Campaign.ID, "err", err)
		if b.cfg.OpenToAll {
			// The generic line offers scenes; this call cannot prepare them.
			return Greeting(language, "", openBelt)
		}
		return StaticGreeting(language)
	}
	return Greeting(language, facts.ButlerName, facts.Tools)
}

package htmlmd

import (
	"strings"
)

// The game systems add enrichers of their own: dnd5e writes checks, saves and
// damage as `[[/check ability=dex dc=15]]` and rules as `&Reference[prone]`,
// pf2e writes `@Check[type:reflex|dc:24|basic:true]`, `@Damage[4d6[fire]]` and
// `@Template[type:line|distance:60]`. In Foundry each renders as a button whose
// caption carries the rule ("DC 24 basic Reflex"). Without a {label} that
// caption is rebuilt here from the options, because it is the game-relevant
// part of the sentence: an imported trap has to keep its DC. Options that only
// steer the button (formatting, roll options, traits) are left out, and the
// syntax itself never reaches the output.

// option is one option of a system enricher: `key=value`, `key:value`, or a
// bare value with an empty key.
type option struct{ key, val string }

// parseOptions splits the content of a system enricher. pf2e separates options
// with `|` (values may hold spaces), dnd5e with whitespace (values with spaces
// are quoted).
func parseOptions(body string) []option {
	pipes := strings.ContainsRune(body, '|') || (strings.ContainsRune(body, ':') && !strings.ContainsRune(body, '='))
	var out []option
	add := func(tok string) {
		tok = strings.TrimFunc(tok, jsSpace)
		if tok == "" {
			return
		}
		if eq := strings.IndexAny(tok, "=:"); eq > 0 && eq+1 < len(tok) && optionKey(tok[:eq]) {
			out = append(out, option{strings.ToLower(tok[:eq]), unquote(tok[eq+1:])})
			return
		}
		out = append(out, option{"", unquote(tok)})
	}
	start, quote := 0, rune(0)
	for i, r := range body {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '"' || r == '\'':
			quote = r
		case r == '|' || (!pipes && jsSpace(r)):
			add(body[start:i])
			start = i + len(string(r))
		}
	}
	add(body[start:])
	return out
}

// optionKey reports whether s can be an option's key. A dice formula in front
// of a colon or an equals sign (`2d6[fire]`, `(1d4+1)`) is not one.
func optionKey(s string) bool {
	if !isLetter(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if b := s[i]; !isLetter(b) && (b < '0' || b > '9') && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

func unquote(s string) string {
	return strings.TrimFunc(strings.Trim(strings.TrimFunc(s, jsSpace), `"'`), jsSpace)
}

func isNumber(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// buttonOptions are the option keys that configure the rendered button and
// say nothing a reader needs.
var buttonOptions = map[string]bool{
	"average": true, "format": true, "apply": true, "traits": true, "options": true, "showdc": true,
	"immutable": true, "rolloptions": true, "overridetraits": true, "adjustment": true, "activity": true,
	"against": true, "defense": true, "roller": true, "extended": true, "name": true, "damaging": true,
}

func isFlag(v string) bool {
	v = strings.ToLower(v)
	return v == "true" || v == "false"
}

// plainOptions is the reading of an enricher this package has no form for:
// every value that is not a switch, with a DC marked as one.
func plainOptions(opts []option) string {
	var parts []string
	for _, o := range opts {
		switch {
		case isFlag(o.val) || buttonOptions[o.key]:
		case o.key == "dc" && isNumber(o.val):
			parts = append(parts, "DC "+o.val)
		default:
			parts = append(parts, o.val)
		}
	}
	return strings.Join(parts, " ")
}

// titleWords capitalizes an identifier for reading: "reflex" → "Reflex",
// "sleight-of-hand" → "Sleight Of Hand".
func titleWords(s string) string {
	words := strings.FieldsFunc(s, func(r rune) bool { return r == '-' || r == '_' || jsSpace(r) })
	for i, w := range words {
		if w[0] >= 'a' && w[0] <= 'z' {
			words[i] = string(w[0]-'a'+'A') + w[1:]
		}
	}
	return strings.Join(words, " ")
}

// dnd5e's keys for abilities and skills, which its enrichers accept beside
// the full names.
var (
	abilityNames = map[string]string{
		"str": "Strength", "dex": "Dexterity", "con": "Constitution", "int": "Intelligence", "wis": "Wisdom", "cha": "Charisma",
		"strength": "Strength", "dexterity": "Dexterity", "constitution": "Constitution",
		"intelligence": "Intelligence", "wisdom": "Wisdom", "charisma": "Charisma",
	}
	skillNames = map[string]string{
		"acr": "Acrobatics", "ani": "Animal Handling", "arc": "Arcana", "ath": "Athletics", "dec": "Deception",
		"his": "History", "ins": "Insight", "itm": "Intimidation", "inv": "Investigation", "med": "Medicine",
		"nat": "Nature", "prc": "Perception", "prf": "Performance", "per": "Persuasion", "rel": "Religion",
		"slt": "Sleight of Hand", "ste": "Stealth", "sur": "Survival",
		"acrobatics": "Acrobatics", "arcana": "Arcana", "athletics": "Athletics", "deception": "Deception",
		"history": "History", "insight": "Insight", "intimidation": "Intimidation", "investigation": "Investigation",
		"medicine": "Medicine", "nature": "Nature", "perception": "Perception", "performance": "Performance",
		"persuasion": "Persuasion", "religion": "Religion", "stealth": "Stealth", "survival": "Survival",
	}
)

func named(names map[string]string, v string) string {
	if n, ok := names[strings.ToLower(v)]; ok {
		return n
	}
	return titleWords(v)
}

// systemRoll reads an unlabelled `[[/command options]]` that is not a dice
// roll.
func systemRoll(command, body string) string {
	opts := parseOptions(body)
	switch command {
	case "check", "skill", "tool", "save":
		return dnd5eCheck(command, opts)
	case "damage", "heal":
		var parts []string
		for _, o := range opts {
			switch {
			case o.key == "" && !strings.EqualFold(o.val, "average"), o.key == "formula", o.key == "type":
				if !isFlag(o.val) {
					parts = append(parts, o.val)
				}
			}
		}
		return strings.Join(parts, " ")
	}
	return plainOptions(opts)
}

// dnd5eCheck writes a check or save the way dnd5e captions it: "DC 15
// Dexterity (Acrobatics)", with "check" or "saving throw" behind it only when
// the enricher asks for the long format — the short one is written into
// sentences that go on to say it.
func dnd5eCheck(command string, opts []option) string {
	var dc, ability, skill, tool string
	var rest []string
	long, passive := false, false
	for _, o := range opts {
		lower := strings.ToLower(o.val)
		switch o.key {
		case "dc":
			dc = o.val
		case "ability":
			ability = o.val
		case "skill":
			skill = o.val
		case "tool":
			tool = o.val
		case "format":
			long = lower == "long"
		case "passive":
			passive = lower == "true"
		case "":
			_, isAbility := abilityNames[lower]
			_, isSkill := skillNames[lower]
			switch {
			case isNumber(o.val) && dc == "":
				dc = o.val
			case lower == "passive":
				passive = true
			case isFlag(o.val):
			case isAbility && ability == "":
				ability = o.val
			case isSkill && skill == "":
				skill = o.val
			case command == "tool" && tool == "":
				tool = o.val
			default:
				rest = append(rest, o.val)
			}
		}
	}
	var parts []string
	if isNumber(dc) {
		parts = append(parts, "DC "+dc)
	}
	if passive {
		parts = append(parts, "passive")
	}
	what := named(skillNames, skill)
	if what == "" {
		what = titleWords(tool)
	}
	switch {
	case ability != "" && what != "":
		parts = append(parts, named(abilityNames, ability)+" ("+what+")")
	case ability != "":
		parts = append(parts, named(abilityNames, ability))
	case what != "":
		parts = append(parts, what)
	}
	for _, r := range rest {
		parts = append(parts, titleWords(r))
	}
	if long {
		if command == "save" {
			parts = append(parts, "saving throw")
		} else {
			parts = append(parts, "check")
		}
	}
	return strings.Join(parts, " ")
}

// lookupText reads dnd5e's `[[lookup @path style]]`, which shows a value of
// the actor the text belongs to. That actor is not known here; its name — by
// far the usual lookup, in stat block prose — reads as "the creature" does in
// the rulebooks, anything else is left out.
func lookupText(body string) (text string, ok bool) {
	fields := strings.Fields(body)
	if len(fields) == 0 || fields[0] != "lookup" {
		return "", false
	}
	if len(fields) < 2 || fields[1] != "@name" {
		return "", true
	}
	switch {
	case len(fields) > 2 && fields[2] == "lowercase":
		return "creature", true
	case len(fields) > 2 && fields[2] == "uppercase":
		return "CREATURE", true
	}
	return "Creature", true
}

// systemEnricher reads an unlabelled `@Word[...]` or `&Word[...]` that is not
// a document link.
func systemEnricher(word, body string) string {
	switch word {
	case "Damage":
		// The formula, as written: its brackets are damage types. Options
		// follow a pipe.
		formula, _, _ := strings.Cut(body, "|")
		return strings.TrimSpace(formula)
	case "Localize":
		return localizeText(body)
	}
	opts := parseOptions(body)
	text := ""
	switch word {
	case "Check":
		text = pf2eCheck(opts)
	case "Template":
		text = pf2eTemplate(opts)
	case "Reference":
		var parts []string
		for _, o := range opts {
			if o.key != "apply" {
				parts = append(parts, o.val)
			}
		}
		text = strings.Join(parts, " ")
	}
	if text == "" {
		text = plainOptions(opts)
	}
	return text
}

// pf2eCheck writes `@Check[type:reflex|dc:24|basic:true]` as pf2e captions it:
// "DC 24 basic Reflex". A DC that is a formula (`dc:resolve(@actor.level)`) has
// no value outside the game and is left out.
func pf2eCheck(opts []option) string {
	for _, o := range opts {
		if o.key == "ability" || o.key == "skill" || o.key == "tool" {
			return dnd5eCheck("check", opts)
		}
	}
	var dc, kind string
	basic := false
	for _, o := range opts {
		switch {
		case o.key == "type", o.key == "" && kind == "" && !isNumber(o.val) && !strings.EqualFold(o.val, "basic") && !isFlag(o.val):
			kind = o.val
		case o.key == "dc":
			dc = o.val
		case o.key == "basic":
			basic = !strings.EqualFold(o.val, "false")
		case o.key == "" && strings.EqualFold(o.val, "basic"):
			basic = true
		}
	}
	var parts []string
	if isNumber(dc) {
		parts = append(parts, "DC "+dc)
	}
	if basic {
		parts = append(parts, "basic")
	}
	if kind != "" {
		kinds := strings.Split(kind, ",")
		for i, k := range kinds {
			kinds[i] = titleWords(k)
		}
		parts = append(parts, strings.Join(kinds, " or "))
	}
	return strings.Join(parts, " ")
}

// pf2eTemplate writes `@Template[type:line|distance:60]` as "60-foot line".
func pf2eTemplate(opts []option) string {
	var kind, distance string
	for _, o := range opts {
		switch {
		case o.key == "type", o.key == "" && kind == "" && !isNumber(o.val):
			kind = o.val
		case o.key == "distance":
			distance = o.val
		}
	}
	if kind != "" && isNumber(distance) {
		return distance + "-foot " + kind
	}
	return kind
}

// localizeText stands in for `@Localize[KEY]`, whose text lives in the
// system's translation files: the last part of the key, spelled out
// ("PF2E.NPC.Abilities.Glossary.AttackOfOpportunity" reads "Attack Of
// Opportunity"). It is a hint at what stood there, not the text.
func localizeText(key string) string {
	key = strings.TrimSpace(key)
	if dot := strings.LastIndexByte(key, '.'); dot >= 0 {
		key = key[dot+1:]
	}
	var b strings.Builder
	for i := 0; i < len(key); i++ {
		c := key[i]
		if i > 0 && c >= 'A' && c <= 'Z' && key[i-1] >= 'a' && key[i-1] <= 'z' {
			b.WriteByte(' ')
		}
		b.WriteByte(c)
	}
	return titleWords(b.String())
}

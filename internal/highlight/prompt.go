package highlight

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

// classifyInstruction is the fixed TTRPG-calibrated classifier directive (the
// RoleSystem prompt, #694). Fixed text: the cassette prompt hash (ADR-0021)
// depends on it byte-for-byte, so a wording change is a genuine prompt change
// that must miss its cassette.
const classifyInstruction = "You are spotting clip-worthy Session Highlights during a live tabletop RPG voice session. " +
	"You see human players, delivered NPC/Butler/Stand-in replies, dice/tool results, and per-speaker audio excitement signals " +
	"(1-second peak-to-baseline RMS spikes and multi-speaker overlap).\n" +
	"Score the recent moment strictly from 0 to 10 using this TTRPG calibration rubric:\n" +
	"- 0-3 (none): Mundane table chatter, mic checks, scheduling, routine travel/shopping, rules/inventory bookkeeping, quiet filler.\n" +
	"- 4-6 (none): Normal combat round, standard exposition, or everyday roleplay — fun to play, not a standout clip.\n" +
	"- 7-8: Genuine highlight worth clipping — hilarious table comedy/banter, tense dramatic reveal, clutch dice roll (nat 20/nat 1 or life-or-death check), iconic NPC line or sharp comeback, or moving emotional beat.\n" +
	"- 9-10: Unforgettable campaign peak — legendary clutch roll felling a boss, jaw-dropping betrayal/twist, uproarious comedic payoff, or iconic speech.\n" +
	"Weigh BOTH what was said (including NPC replies and dice rolls) AND audio excitement (vocal spikes and overlapping laughter/cheering). " +
	"Do NOT inflate mundane chatter. " +
	"Each transcript line is stamped [T-Ns] showing how many seconds before the latest line it occurred; use those offsets to pick tight clip bounds.\n" +
	"Respond with ONLY a single JSON object and nothing else:\n" +
	`{"score": <number 0-10>, "category": "<comedy|dramatic_reveal|clutch_roll|iconic_npc_line|emotional_beat|none>", "title": "<short 3-7 word title>", "excerpt": "<short quote capturing the moment>", "reason": "<one short sentence>", "start_offset_sec": <seconds before latest line where moment starts, 0-120>, "end_offset_sec": <seconds before latest line where moment ends, 0-120>}`

// classification is a parsed classifier verdict for one window.
type classification struct {
	score          float64
	category       string
	title          string
	excerpt        string
	reason         string
	startOffsetSec *float64
	endOffsetSec   *float64
}

// buildRequest renders the classifier [llm.Request] for a window: the fixed
// system instruction plus a user message carrying the recent transcript lines
// (with deterministic relative [T-Ns] timestamps) and the per-lane audio
// excitement summary. Deterministic in its inputs (no wall-clock, no map
// iteration) so the prompt hash is stable for cassette replay (ADR-0021).
func buildRequest(model string, lines []finalLine, featureSummary string) llm.Request {
	var b strings.Builder
	b.WriteString("Recent transcript:\n")
	if len(lines) == 0 {
		b.WriteString("(no transcript)\n")
	} else {
		var latest time.Time
		for _, l := range lines {
			if !l.at.IsZero() && l.at.After(latest) {
				latest = l.at
			}
		}
		for _, l := range lines {
			if !latest.IsZero() && !l.at.IsZero() {
				off := int(latest.Sub(l.at).Seconds())
				if off < 0 {
					off = 0
				}
				fmt.Fprintf(&b, "[T-%ds] ", off)
			}
			b.WriteString(l.render())
			b.WriteByte('\n')
		}
	}
	b.WriteString("\n")
	b.WriteString(featureSummary)
	return llm.Request{
		Model:     model,
		MaxTokens: 256,
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Text: classifyInstruction},
			{Role: llm.RoleUser, Text: b.String()},
		},
	}
}

// promptRunes counts the utf8 runes across a request's message texts, for the
// ceil(chars/4) input-token estimate when the provider reports no usage (ADR-0045).
func promptRunes(req llm.Request) int {
	n := 0
	for _, m := range req.Messages {
		n += utf8.RuneCountInString(m.Text)
	}
	return n
}

// parseClassification extracts the classifier's JSON verdict from the model's
// prose. It is deliberately tolerant (a classifier that wraps the object in prose
// or fences still parses): it slices from the first '{' to the last '}' and
// unmarshals. Optional structured fields (category, title, start_offset_sec,
// end_offset_sec) default cleanly when omitted. It reports parse success as the
// second return: a malformed or absent object yields a zero score AND ok=false.
func parseClassification(text string) (classification, bool) {
	start := strings.IndexByte(text, '{')
	end := strings.LastIndexByte(text, '}')
	if start < 0 || end <= start {
		return classification{}, false
	}
	var raw struct {
		Score          float64  `json:"score"`
		Category       string   `json:"category"`
		Title          string   `json:"title"`
		Excerpt        string   `json:"excerpt"`
		Reason         string   `json:"reason"`
		StartOffsetSec *float64 `json:"start_offset_sec"`
		EndOffsetSec   *float64 `json:"end_offset_sec"`
	}
	if err := json.Unmarshal([]byte(text[start:end+1]), &raw); err != nil {
		return classification{}, false
	}
	return classification{
		score:          raw.Score,
		category:       strings.TrimSpace(raw.Category),
		title:          strings.TrimSpace(raw.Title),
		excerpt:        strings.TrimSpace(raw.Excerpt),
		reason:         strings.TrimSpace(raw.Reason),
		startOffsetSec: raw.StartOffsetSec,
		endOffsetSec:   raw.EndOffsetSec,
	}, true
}

// estimateTokens is the ceil(chars/4) per-direction token estimate (ADR-0045),
// used when the classifier provider reports no usage.
func estimateTokens(runes int) int { return (runes + 3) / 4 }

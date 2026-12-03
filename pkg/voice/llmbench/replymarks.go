package llmbench

import (
	"strings"

	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

// roundRec is one completed provider stream of a turn: its prose (trimmed)
// and the tool calls it made.
type roundRec struct {
	text  string
	calls []llm.ToolCall
}

// ReplyMarks counts a turn's proposal-answer rounds: rounds with prose whose
// calls are ALL proposal-mediated Tools (#687), by the reply_complete mark
// their calls carried.
type ReplyMarks struct {
	AnswerRounds int `json:"answer_rounds"`
	// True: at least one call marked the reply complete.
	True int `json:"true"`
	// False: none complete, at least one call carries the key.
	False int `json:"false"`
	// Absent: no call carries the key.
	Absent int `json:"absent"`
	// UnmarkedFollowUps: answer rounds not marked true whose next round
	// streamed prose — the double-answer shape. A legitimate filler followed
	// by the answer also lands here; read PreToolText to tell them apart.
	UnmarkedFollowUps int `json:"unmarked_follow_ups"`
}

// Add sums o into m.
func (m *ReplyMarks) Add(o ReplyMarks) {
	m.AnswerRounds += o.AnswerRounds
	m.True += o.True
	m.False += o.False
	m.Absent += o.Absent
	m.UnmarkedFollowUps += o.UnmarkedFollowUps
}

// classifyReplyMarks counts the answer rounds of one turn. Proposal Tools are
// identified through isProposal (the registry), not through the declared
// arg, so a run without the mark declared still counts today's double
// answers as unmarked follow-ups.
func classifyReplyMarks(rounds []roundRec, isProposal func(name string) bool) ReplyMarks {
	var m ReplyMarks
	for i, r := range rounds {
		if r.text == "" || len(r.calls) == 0 {
			continue
		}
		present, complete, answer := false, false, true
		for _, c := range r.calls {
			if !isProposal(c.Name) {
				answer = false
				break
			}
			p, ok := tool.ReadReplyComplete(c.Input)
			present = present || p
			complete = complete || ok
		}
		if !answer {
			continue
		}
		m.AnswerRounds++
		switch {
		case complete:
			m.True++
			continue
		case present:
			m.False++
		default:
			m.Absent++
		}
		if i+1 < len(rounds) && strings.TrimSpace(rounds[i+1].text) != "" {
			m.UnmarkedFollowUps++
		}
	}
	return m
}

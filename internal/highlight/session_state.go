package highlight

import (
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const sessionLineRingCap = 120

// resolvedLine is one recent speaker/agent/tool utterance stored on
// [SessionState] with its already-resolved display name so manual `/clip` can
// attach a readable transcript excerpt without re-querying storage.
type resolvedLine struct {
	at          time.Time
	speakerID   string
	displayName string
	text        string
}

// SessionState holds highlight detector state that must survive Voice Session
// reconnect cycles (#694): the per-session candidate count, cooldown timestamp,
// spend-gate disarm latch, and a bounded ring of recent resolved lines for
// manual `/clip` excerpts.
//
// Construct once per Voice Session (in wirenpc.RunFromDB alongside the Rollover
// Tape) and pass via [Config.State]. Safe for concurrent use from the detector
// worker and a manual `/clip` request.
type SessionState struct {
	mu             sync.Mutex
	candidateCount int
	lastTriggerAt  time.Time
	disarmed       bool
	lines          []resolvedLine
}

// NewSessionState returns an empty session-scoped highlight state.
func NewSessionState() *SessionState {
	return &SessionState{}
}

// CanClassify checks the session-wide candidate cap, spend-gate disarm latch,
// and cooldown window. When inCooldown is true, the caller should clear any
// in-progress confirmation streak.
func (s *SessionState) CanClassify(now time.Time, maxCandidates int, cooldown time.Duration) (ok bool, inCooldown bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.candidateCount >= maxCandidates || s.disarmed {
		return false, false
	}
	if !s.lastTriggerAt.IsZero() && now.Sub(s.lastTriggerAt) < cooldown {
		return false, true
	}
	return true, false
}

// MarkDisarmed latches the spend-gate disarm flag for the rest of the session.
func (s *SessionState) MarkDisarmed() {
	s.mu.Lock()
	s.disarmed = true
	s.mu.Unlock()
}

// RecordTrigger increments the auto-detected candidate count and records the
// trigger timestamp for cooldown enforcement across reconnects.
func (s *SessionState) RecordTrigger(now time.Time) {
	s.mu.Lock()
	s.candidateCount++
	s.lastTriggerAt = now
	s.mu.Unlock()
}

// Counts returns the current auto-candidate count, last trigger time, and
// spend-gate disarm status (for observability and tests).
func (s *SessionState) Counts() (candidates int, lastTrigger time.Time, disarmed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.candidateCount, s.lastTriggerAt, s.disarmed
}

// AddLine appends a resolved transcript/agent/tool line to the bounded ring.
func (s *SessionState) AddLine(at time.Time, speakerID, displayName, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, resolvedLine{
		at:          at,
		speakerID:   speakerID,
		displayName: displayName,
		text:        text,
	})
	if len(s.lines) > sessionLineRingCap {
		s.lines = s.lines[len(s.lines)-sessionLineRingCap:]
	}
}

// RecentExcerpt builds a human-readable excerpt from lines falling in
// [from, to] (with a small 2-second grace margin on both ends for STT arrival
// jitter), capped to maxRunes. Returns "" if no lines were recorded in range.
func (s *SessionState) RecentExcerpt(from, to time.Time, maxRunes int) string {
	if s == nil {
		return ""
	}
	if maxRunes <= 0 {
		maxRunes = 400
	}
	lo := from.Add(-2 * time.Second)
	hi := to.Add(2 * time.Second)

	s.mu.Lock()
	var matched []resolvedLine
	for _, l := range s.lines {
		if !l.at.IsZero() && (l.at.Before(lo) || l.at.After(hi)) {
			continue
		}
		matched = append(matched, l)
	}
	s.mu.Unlock()

	if len(matched) == 0 {
		return ""
	}
	// Take from the end backwards if there are many lines so the punchline stays
	// inside maxRunes, then render chronologically.
	var parts []string
	total := 0
	for i := len(matched) - 1; i >= 0; i-- {
		l := matched[i]
		entry := l.text
		if l.displayName != "" {
			entry = l.displayName + ": " + l.text
		}
		entryRunes := utf8.RuneCountInString(entry)
		sep := 0
		if len(parts) > 0 {
			sep = 3 // " / "
		}
		if len(parts) > 0 && total+sep+entryRunes > maxRunes {
			break
		}
		parts = append(parts, entry)
		total += sep + entryRunes
	}
	// Reverse back to chronological order.
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	out := strings.Join(parts, " / ")
	if utf8.RuneCountInString(out) > maxRunes {
		r := []rune(out)
		if maxRunes > 1 {
			return string(r[:maxRunes-1]) + "…"
		}
		return string(r[:maxRunes])
	}
	return out
}

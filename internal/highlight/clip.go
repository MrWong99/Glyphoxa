package highlight

import (
	"fmt"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/tape"
)

// Manual clip duration bounds (#694): the Rollover Tape holds 120 seconds
// (ADR-0051), so manual `/clip [seconds]` clamps into [15, 120] and defaults
// to 45 seconds when omitted or non-positive.
const (
	DefaultClipSeconds = 45
	MinClipSeconds     = 15
	MaxClipSeconds     = int(tape.Window / time.Second)
	ManualClipScore    = 10.0
	ManualClipReason   = "Manually clipped by GM"
)

// ClampClipSeconds normalizes a manual clip duration in seconds: <=0 uses
// [DefaultClipSeconds] (45s), values below [MinClipSeconds] clamp to 15s, and
// values above [MaxClipSeconds] clamp to 120s.
func ClampClipSeconds(seconds int) int {
	if seconds <= 0 {
		return DefaultClipSeconds
	}
	if seconds < MinClipSeconds {
		return MinClipSeconds
	}
	if seconds > MaxClipSeconds {
		return MaxClipSeconds
	}
	return seconds
}

// ManualClipTrigger constructs a deterministic [Trigger] for a GM-initiated
// `/clip [seconds]` snapshot. The caller is responsible for checking
// snap.HasAudio() before submitting to the Saver.
func ManualClipTrigger(now time.Time, seconds int, snap tape.Snapshot, state *SessionState) Trigger {
	sec := ClampClipSeconds(seconds)
	from := now.Add(-time.Duration(sec) * time.Second)
	excerpt := ""
	if state != nil {
		excerpt = state.RecentExcerpt(from, now, 320)
	}
	if excerpt == "" {
		excerpt = fmt.Sprintf("Manual clip (last %ds)", sec)
	}
	return Trigger{
		At:         now,
		From:       from,
		To:         now,
		Score:      ManualClipScore,
		Title:      fmt.Sprintf("GM Clip (%ds)", sec),
		Category:   "manual",
		SpeakerIDs: snap.SpeakerIDs(),
		Excerpt:    excerpt,
		Reason:     ManualClipReason,
		Snapshot:   snap,
	}
}

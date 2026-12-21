package session

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/tape"
)

// ClipResult summarizes a manual GM `/clip [seconds]` snapshot (#694).
type ClipResult struct {
	// Seconds is the clamped duration (15..120) captured from the Rollover Tape.
	Seconds int
}

// ClipHighlight cuts the last [seconds] (clamped to 15..120, default 45) of
// consented audio from this session's Rollover Tape and hands it to the
// Highlight Saver as a Highlight Candidate (#694).
//
// Refusals:
//   - [ErrNoActiveSession] if the session handle is stale.
//   - [ErrTapeDisabled] if Rollover Tape or Highlights are not armed for this session.
//   - [ErrNoConsentedAudio] if no consented Speaker or agent audio exists in the window.
func (l *LiveSession) ClipHighlight(_ context.Context, seconds int) (ClipResult, error) {
	var (
		tp    *tape.Tape
		state *highlight.SessionState
		sink  highlight.Sink
	)
	if err := l.revalidate(func() {
		tp = l.as.tape
		state = l.as.highlightState
		sink = l.as.highlightSink
		if l.as.idle != nil {
			l.as.idle.Mark()
		}
	}); err != nil {
		return ClipResult{}, err
	}
	if tp == nil || sink == nil {
		return ClipResult{}, ErrTapeDisabled
	}

	sec := highlight.ClampClipSeconds(seconds)
	now := time.Now()
	from := now.Add(-time.Duration(sec) * time.Second)
	snap := tp.Snapshot(from, now)
	if !snap.HasAudio() {
		return ClipResult{}, ErrNoConsentedAudio
	}

	trig := highlight.ManualClipTrigger(now, sec, snap, state)
	sink.HandleTrigger(trig)
	return ClipResult{Seconds: sec}, nil
}

// ClipHighlight routes to [LiveSession.ClipHighlight] on tenantID's active
// session; no session is [ErrNoActiveSession].
func (m *Manager) ClipHighlight(ctx context.Context, tenantID uuid.UUID, seconds int) (ClipResult, error) {
	l := m.Live(tenantID)
	if l == nil {
		return ClipResult{}, ErrNoActiveSession
	}
	return l.ClipHighlight(ctx, seconds)
}

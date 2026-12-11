package session

import (
	"context"
	"fmt"
	"strings"

	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
)

// The scene clause of the volatile Hot Context tail (ADR-0072). It rides the
// location slot (ADR-0059 amendment, #540): the NPCs present learn where they
// are, what the GM noted about the place, who else is here, and that every
// other NPC is elsewhere. The Party Marker clause follows it. With no Scene
// active the slot is exactly the marker clause, byte for byte.

// markerClauseMax bounds the Party Marker clause inside the combined slot, the
// bound it had on its own before the slot also carried the scene clause.
const markerClauseMax = 160

// sceneNameMax and sceneListMax bound the names the clause lists, so the
// largest Scene the caps allow still fits agent.MaxLocationChars whole.
const (
	sceneNameMax = 40
	sceneListMax = 12
)

// sceneLocation is the Manager's [agent.LocationRecaller]: it prefixes the
// wrapped Party Marker recaller's clause with the scene clause of the session
// the turn runs in. Like every tail recaller it never errors and never blocks
// on I/O: the scene is an in-memory snapshot.
type sceneLocation struct {
	m      *Manager
	marker agent.LocationRecaller
}

// Location implements [agent.LocationRecaller].
func (l sceneLocation) Location(ctx context.Context, agentID string) string {
	var marker string
	if l.marker != nil {
		marker = strings.TrimSpace(l.marker.Location(ctx, agentID))
		if r := []rune(marker); len(r) > markerClauseMax {
			marker = string(r[:markerClauseMax]) + "…"
		}
	}
	scene := l.m.sceneClause(ctx, agentID)
	switch {
	case scene == "":
		return marker
	case marker == "":
		return scene
	default:
		return scene + "\n" + marker
	}
}

// sceneClause renders the scene clause for agentID in the session on ctx, or
// "" when that session has no Scene.
func (m *Manager) sceneClause(ctx context.Context, agentID string) string {
	id, ok := FromContext(ctx)
	if !ok {
		return ""
	}
	var snap *ActiveScene
	m.mu.Lock()
	for _, as := range m.active {
		if as.sessionID == id.SessionID && !as.ended {
			snap = as.scene
			break
		}
	}
	m.mu.Unlock()
	if snap == nil {
		return ""
	}
	return renderSceneClause(snap, agentID)
}

// renderSceneClause writes the clause from a snapshot. A member hears the
// other NPCs present; anyone else (the Butler) hears the whole line-up.
func renderSceneClause(s *ActiveScene, agentID string) string {
	member := false
	others := make([]string, 0, len(s.Members))
	for _, mb := range s.Members {
		if mb.ID == agentID {
			member = true
			continue
		}
		others = append(others, clip(collapse(mb.Name), sceneNameMax))
	}
	var b strings.Builder
	name := collapse(s.Name)
	if member {
		fmt.Fprintf(&b, "You are in the scene %q.", name)
	} else {
		fmt.Fprintf(&b, "The scene is %q.", name)
	}
	if note := collapse(s.Note); note != "" {
		b.WriteString(" ")
		b.WriteString(note)
		if !strings.ContainsAny(note[len(note)-1:], ".!?…") {
			b.WriteString(".")
		}
	}
	switch {
	case member && len(others) == 0:
		b.WriteString(" No other NPC is here.")
	case member:
		b.WriteString(" Also here: " + listNames(others) + ".")
	case len(others) == 0:
		b.WriteString(" No NPC is here.")
	default:
		b.WriteString(" The NPCs here: " + listNames(others) + ".")
	}
	b.WriteString(" Every other NPC is elsewhere and cannot hear or answer.")
	return b.String()
}

// listNames joins names as "A, B and C", listing at most sceneListMax.
func listNames(names []string) string {
	more := 0
	if len(names) > sceneListMax {
		more = len(names) - sceneListMax
		names = names[:sceneListMax]
	}
	if more > 0 {
		return strings.Join(names, ", ") + fmt.Sprintf(" and %d more", more)
	}
	if len(names) == 1 {
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

func collapse(s string) string { return strings.Join(strings.Fields(s), " ") }

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// Compile-time assertion that the wrapper satisfies the tail seam.
var _ agent.LocationRecaller = sceneLocation{}

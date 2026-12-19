package session

import (
	"time"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// PlanningCallFromRowForTest exposes the mapping of a claim-plane row onto the
// Planning Call a status read reports, under c's config. Test-only.
func (c *PlanningIntentControl) PlanningCallFromRowForTest(row storage.VoiceSessionIntent, beatAge time.Duration) (PlanningCall, bool) {
	return planningCallFromRow(row, beatAge, c.cfg)
}

package bundle

import (
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/MrWong99/Glyphoxa/internal/limits"
)

// usageOf is what importing b adds to a Tenant's Plan Limits (ADR-0069 S3):
// one Campaign, every row it carries, the decoded map image bytes, and the
// authored text and History bytes by the storage formulas
// (storage.TenantResourceUsage): History weighs every row it writes — Lines,
// Chunks, Appearances (256 each) and Journal Entries (text + 256).
func usageOf(b *Bundle) limits.Usage {
	c := &b.Campaign
	u := limits.Usage{
		Campaigns:       1,
		Agents:          int64(len(c.Agents)),
		Nodes:           int64(len(c.Nodes)),
		Maps:            int64(len(c.Maps)),
		Edges:           int64(len(c.Edges)),
		Boards:          int64(len(c.Boards)),
		PlanningThreads: int64(len(c.PlanningThreads)),
		Characters:      int64(len(c.Characters)),
	}
	for _, ch := range c.Characters {
		if ch.NodeID == "" {
			u.Nodes++ // the create rule gives it an entry
		}
	}
	for _, n := range c.Nodes {
		u.TextBytes += int64(len(n.Body))
		for _, a := range n.Aspects {
			u.TextBytes += int64(len(a.Value))
		}
	}
	for _, m := range c.Maps {
		u.Pins += int64(len(m.Pins))
		u.BlobBytes += int64(base64.StdEncoding.DecodedLen(len(m.ImageBase64)))
	}
	if hasCustomManifest(c.Theme) {
		u.Themes++
		for _, a := range c.Theme.Assets {
			u.BlobBytes += int64(base64.StdEncoding.DecodedLen(len(a.DataBase64)))
		}
	}
	for _, th := range c.PlanningThreads {
		for _, m := range th.Messages {
			u.TextBytes += int64(len(m.Content)) + 256
		}
	}
	if c.History != nil {
		for _, s := range c.History.Sessions {
			for _, l := range s.Lines {
				u.HistoryBytes += int64(len(l.Text)) + 256
			}
			for _, ch := range s.Chunks {
				u.HistoryBytes += int64(len(ch.Content)) + 4096
			}
			u.HistoryBytes += int64(len(s.Appearances)) * 256
			for _, je := range s.Journal {
				u.HistoryBytes += int64(len(je.WasAt)+len(je.Wanted)+len(je.LastDid)) + 256
			}
		}
	}
	return u
}

// importLimitMessage names the limit an import would pass: "this import
// needs N <things>; your plan allows M".
func importLimitMessage(err error, add limits.Usage) (string, bool) {
	var ex *limits.ExceededError
	if !errors.As(err, &ex) {
		return "", false
	}
	need := ex.Used + addFor(add, ex.Resource)
	allows := ex.Error() // "your plan allows M <things>"
	switch ex.Resource {
	case limits.MaxBlobBytes, limits.MaxTextBytes, limits.MaxHistoryBytes:
		return fmt.Sprintf("this import needs %s %s; %s", byteCount(need), ex.Resource.Noun(), allows), true
	}
	return fmt.Sprintf("this import needs %d %s; %s", need, ex.Resource.Noun(), allows), true
}

func addFor(u limits.Usage, r limits.Resource) int64 {
	switch r {
	case limits.MaxCampaigns:
		return u.Campaigns
	case limits.MaxAgents:
		return u.Agents
	case limits.MaxNodes:
		return u.Nodes
	case limits.MaxMaps:
		return u.Maps
	case limits.MaxEdges:
		return u.Edges
	case limits.MaxPins:
		return u.Pins
	case limits.MaxBoards:
		return u.Boards
	case limits.MaxPlanningThreads:
		return u.PlanningThreads
	case limits.MaxCharacters:
		return u.Characters
	case limits.MaxThemes:
		return u.Themes
	case limits.MaxBlobBytes:
		return u.BlobBytes
	case limits.MaxTextBytes:
		return u.TextBytes
	case limits.MaxHistoryBytes:
		return u.HistoryBytes
	}
	return 0
}

func byteCount(n int64) string {
	if n < 1<<20 {
		return fmt.Sprintf("%d bytes", n)
	}
	return fmt.Sprintf("%.4g MiB", float64(n)/(1<<20))
}

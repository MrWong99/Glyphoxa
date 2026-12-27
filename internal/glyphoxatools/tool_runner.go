package glyphoxatools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

type toolRunner struct {
	svc *Service
}

// ToolRunner adapts *Service to pkg/tool.GlyphoxaToolRunner without creating a
// pkg→internal import cycle.
func (s *Service) ToolRunner() tool.GlyphoxaToolRunner {
	if s == nil {
		return nil
	}
	return toolRunner{svc: s}
}

func (r toolRunner) Execute(ctx context.Context, caller tool.GlyphoxaCaller, name string, args json.RawMessage) (string, error) {
	c, err := fromToolCaller(caller)
	if err != nil {
		return "", err
	}
	res, err := r.svc.Execute(ctx, c, name, args)
	if err != nil {
		return "", err
	}
	return res.Text, nil
}

func fromToolCaller(tc tool.GlyphoxaCaller) (Caller, error) {
	c := Caller{
		IsGM:    tc.IsGM,
		Surface: Surface(tc.Surface),
	}
	if c.Surface == "" {
		c.Surface = SurfaceVoice
	}
	if s := strings.TrimSpace(tc.TenantID); s != "" {
		id, err := uuid.Parse(s)
		if err != nil {
			return Caller{}, fmt.Errorf("%w: invalid tenant_id on caller", ErrInvalidArgs)
		}
		c.TenantID = id
	}
	if s := strings.TrimSpace(tc.CampaignID); s != "" {
		id, err := uuid.Parse(s)
		if err != nil {
			return Caller{}, fmt.Errorf("%w: invalid campaign_id on caller", ErrInvalidArgs)
		}
		c.CampaignID = id
	}
	if s := strings.TrimSpace(tc.AgentID); s != "" {
		id, err := uuid.Parse(s)
		if err != nil {
			return Caller{}, fmt.Errorf("%w: invalid agent_id on caller", ErrInvalidArgs)
		}
		c.AgentID = id
	}
	return c, nil
}

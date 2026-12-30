package planchat

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/glyphoxatools"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// glyphoxaToolWrapper adapts one tool from internal/glyphoxatools to pkg/tool.Tool
// bound to a single planning exchange's authenticated Caller.
type glyphoxaToolWrapper struct {
	svc    *glyphoxatools.Service
	spec   glyphoxatools.ToolSpec
	caller glyphoxatools.Caller
}

func (t glyphoxaToolWrapper) Name() string                 { return t.spec.Name }
func (t glyphoxaToolWrapper) Description() string          { return t.spec.Description }
func (t glyphoxaToolWrapper) InputSchema() json.RawMessage { return t.spec.InputSchema }
func (t glyphoxaToolWrapper) ReadOnly() bool               { return t.spec.ReadOnly }
func (t glyphoxaToolWrapper) SupportsScope() bool          { return false }

func (t glyphoxaToolWrapper) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	res, err := t.svc.Execute(ctx, t.caller, t.spec.Name, args)
	if err != nil {
		return "", fmt.Errorf("%s: %w", t.spec.Name, err)
	}
	return res.Text, nil
}

// glyphoxaDirectWriteWrapper wraps non-read-only live-session control tools
// (switch_scene, set_agent_mute, set_standin, set_party_marker, set_recording)
// so they satisfy tool.DirectWrite and execute inline only when
// Loop.AllowButlerDirectWrite is enabled on a GM-authorized exchange.
type glyphoxaDirectWriteWrapper struct {
	glyphoxaToolWrapper
}

func (glyphoxaDirectWriteWrapper) DirectWrite() bool { return true }

// newGlyphoxaTool returns a tool.Tool for the named glyphoxatools spec, or
// nil if the spec is unknown.
func newGlyphoxaTool(svc *glyphoxatools.Service, caller glyphoxatools.Caller, name string) tool.Tool {
	spec, ok := glyphoxatools.LookupSpec(name)
	if !ok {
		return nil
	}
	base := glyphoxaToolWrapper{svc: svc, spec: spec, caller: caller}
	if spec.ReadOnly {
		return base
	}
	return glyphoxaDirectWriteWrapper{glyphoxaToolWrapper: base}
}

// resolvedGlyphoxaService returns e.glyphoxaTools when explicitly injected, or
// constructs a default *glyphoxatools.Service from e's wired dependencies. The
// returned booleans report whether a backing store and live session control are
// available so exchangeGrantSet never advertises tools that would unconditionally
// fail as unavailable.
func (e *Engine) resolvedGlyphoxaService() (svc *glyphoxatools.Service, hasStore, hasSessionCtl bool) {
	if e.glyphoxaTools != nil {
		return e.glyphoxaTools, true, e.sessionCtl != nil || e.glyphoxaHasSession
	}
	var st glyphoxatools.Store
	if gs, ok := e.mgmt.(glyphoxatools.Store); ok {
		st = gs
	} else if gs, ok := e.store.(glyphoxatools.Store); ok {
		st = gs
	}
	var voices glyphoxatools.VoiceLister
	if e.voices != nil {
		voices = glyphoxatools.VoiceLister(e.voices)
	}
	svc = glyphoxatools.New(glyphoxatools.Deps{
		Store:    st,
		Session:  e.sessionCtl,
		Voices:   voices,
		Speakers: e.speakers,
		Blobs:    e.blobs,
	})
	return svc, st != nil, e.sessionCtl != nil
}

// buildGlyphoxaCaller constructs the chat-surface Caller bound to the active
// exchange's tenant, campaign, butler agent, and GM authorization bit.
func buildGlyphoxaCaller(tenantID, campaignID, butlerID uuid.UUID, isGM bool) glyphoxatools.Caller {
	return glyphoxatools.Caller{
		TenantID:   tenantID,
		CampaignID: campaignID,
		AgentID:    butlerID,
		IsGM:       isGM,
		Surface:    glyphoxatools.SurfaceChat,
	}
}

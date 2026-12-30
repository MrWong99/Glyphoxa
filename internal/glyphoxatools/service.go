package glyphoxatools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts/elevenlabs"
)

const (
	toolResultBudget = 3200
	maxListedVoices  = 30
	maxHelpRunes     = 2400
	maxQueryRunes    = 500
	personaExcerpt   = 240
	noteExcerpt      = 240
	excerptMaxRunes  = 300
)

// Service executes Glyphoxa domain tools with caller role, visibility, and
// surface enforcement.
type Service struct {
	store    Store
	session  SessionControl
	voices   VoiceLister
	speakers SpeakerInvalidator
	blobs    BlobDeleter
}

// New constructs a Service from deps.
func New(deps Deps) *Service {
	return &Service{
		store:    deps.Store,
		session:  deps.Session,
		voices:   deps.Voices,
		speakers: deps.Speakers,
		blobs:    deps.Blobs,
	}
}

// Specs returns all tool specs.
func (*Service) Specs() []ToolSpec { return AllSpecs() }

// SpecsFor returns the tool specs accessible to caller.
func (*Service) SpecsFor(caller Caller) []ToolSpec { return SpecsFor(caller) }

// LookupSpec returns the tool spec for name.
func (*Service) LookupSpec(name string) (ToolSpec, bool) { return LookupSpec(name) }

// Execute validates authorization and surface rules for caller, then dispatches
// to the named tool handler.
func (s *Service) Execute(ctx context.Context, caller Caller, name string, args json.RawMessage) (Result, error) {
	spec, ok := specByName[name]
	if !ok {
		return Result{}, fmt.Errorf("%w: %s", ErrUnknownTool, name)
	}
	if spec.GMOnly && !caller.IsGM {
		return Result{}, fmt.Errorf("%w: %s", ErrForbidden, name)
	}
	if spec.DisallowVoice && caller.Surface == SurfaceVoice {
		return Result{}, fmt.Errorf("%w: %s", ErrVoiceDeleteForbidden, name)
	}

	if name == ToolHelp {
		return s.execHelp(caller, args)
	}

	if s.store == nil {
		return Result{}, ErrStoreUnavailable
	}
	if caller.CampaignID == uuid.Nil {
		return Result{}, fmt.Errorf("%w: campaign_id is required on caller", ErrInvalidArgs)
	}
	if requiresTenantID(name) && caller.TenantID == uuid.Nil {
		return Result{}, fmt.Errorf("%w: tenant_id is required on caller", ErrInvalidArgs)
	}

	switch name {
	// Read / Info
	case ToolListAgents:
		return s.execListAgents(ctx, caller, args)
	case ToolListCharacters:
		return s.execListCharacters(ctx, caller, args)
	case ToolListScenes:
		return s.execListScenes(ctx, caller, args)
	case ToolGetCampaign:
		return s.execGetCampaign(ctx, caller, args)
	case ToolGetSessionState:
		return s.execGetSessionState(ctx, caller, args)
	case ToolListProposals:
		return s.execListProposals(ctx, caller, args)
	case ToolListHighlights:
		return s.execListHighlights(ctx, caller, args)

	// Management read
	case ToolListVoices:
		return s.execListVoices(ctx, caller, args)

	// Management writes
	case ToolCreateNPC:
		return s.execCreateNPC(ctx, caller, args)
	case ToolUpdateAgent:
		return s.execUpdateAgent(ctx, caller, args)
	case ToolDeleteAgent:
		return s.execDeleteAgent(ctx, caller, args)
	case ToolSetToolGrant:
		return s.execSetToolGrant(ctx, caller, args)
	case ToolCreateCharacter:
		return s.execCreateCharacter(ctx, caller, args)
	case ToolUpdateCharacter:
		return s.execUpdateCharacter(ctx, caller, args)
	case ToolDeleteCharacter:
		return s.execDeleteCharacter(ctx, caller, args)
	case ToolUpdateCampaign:
		return s.execUpdateCampaign(ctx, caller, args)
	case ToolPrepareScene:
		return s.execPrepareScene(ctx, caller, args)
	case ToolDeleteScene:
		return s.execDeleteScene(ctx, caller, args)
	case ToolCreateNode:
		return s.execCreateNode(ctx, caller, args)
	case ToolUpdateNode:
		return s.execUpdateNode(ctx, caller, args)
	case ToolDeleteNode:
		return s.execDeleteNode(ctx, caller, args)
	case ToolManageEdge:
		return s.execManageEdge(ctx, caller, args)

	// Live-session control writes
	case ToolSwitchScene:
		return s.execSwitchScene(ctx, caller, args)
	case ToolSetAgentMute:
		return s.execSetAgentMute(ctx, caller, args)
	case ToolSetStandIn:
		return s.execSetStandIn(ctx, caller, args)
	case ToolSetPartyMarker:
		return s.execSetPartyMarker(ctx, caller, args)
	case ToolSetRecording:
		return s.execSetRecording(ctx, caller, args)
	default:
		return Result{}, fmt.Errorf("%w: %s", ErrUnknownTool, name)
	}
}

// decodeStrict decodes JSON args with DisallowUnknownFields and rejects
// trailing tokens. Empty or whitespace-only input is treated as "{}".
func decodeStrict(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgs, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("%w: unexpected trailing input", ErrInvalidArgs)
	}
	return nil
}

// campaignLanguage fetches the campaign language for default voice JSON,
// returning "" silently if unavailable.
func (s *Service) campaignLanguage(ctx context.Context, caller Caller) string {
	if caller.TenantID == uuid.Nil || s.store == nil {
		return ""
	}
	c, err := s.store.GetCampaignInTenant(ctx, caller.TenantID, caller.CampaignID)
	if err != nil {
		return ""
	}
	return c.Language
}

func applyVoiceSelection(existing json.RawMessage, voiceID, campaignLanguage string) []byte {
	voiceID = strings.TrimSpace(voiceID)
	if voiceID == "" {
		return []byte(`{}`)
	}
	current, err := storage.VoiceFromJSON(existing)
	if err != nil || current.VoiceID == "" {
		return defaultVoiceJSON(voiceID, campaignLanguage)
	}
	if current.VoiceID == voiceID {
		return existing
	}
	current.VoiceID = voiceID
	current.Name = ""
	b, err := storage.VoiceToJSON(current)
	if err != nil {
		return defaultVoiceJSON(voiceID, campaignLanguage)
	}
	return b
}

func defaultVoiceJSON(voiceID, language string) []byte {
	b, err := storage.VoiceToJSON(elevenlabs.DefaultVoice(voiceID, language))
	if err != nil {
		return []byte(`{}`)
	}
	return b
}

func unmarshalVoice(raw []byte) string {
	v, err := storage.VoiceFromJSON(raw)
	if err != nil {
		return ""
	}
	return v.VoiceID
}

func cleanStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func isDiscordSnowflake(s string) bool {
	if len(s) < 15 || len(s) > 22 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func orUnset(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(unset)"
	}
	return s
}

func voiceToolCatalog() *tool.Registry {
	return tool.BuiltinRegistry(tool.Deps{})
}

func requiresTenantID(name string) bool {
	switch name {
	case ToolGetCampaign, ToolUpdateCampaign, ToolGetSessionState, ToolListHighlights,
		ToolListVoices, ToolSwitchScene, ToolSetAgentMute, ToolSetStandIn, ToolSetRecording:
		return true
	default:
		return false
	}
}

func requireEmptyArgs(args json.RawMessage) error {
	var empty struct{}
	return decodeStrict(args, &empty)
}

func mapStoreErr(op string, err error) error {
	if errors.Is(err, storage.ErrNotFound) {
		return fmt.Errorf("%s: %w", op, ErrNotFound)
	}
	if errors.Is(err, storage.ErrConflict) {
		return fmt.Errorf("%s: %w", op, ErrConflict)
	}
	if errors.Is(err, storage.ErrButlerUndeletable) {
		return fmt.Errorf("%s: %w", op, ErrButlerProtected)
	}
	return fmt.Errorf("%s: %w", op, err)
}

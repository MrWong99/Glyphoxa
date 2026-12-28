package appassist

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// --- navigate_ui ------------------------------------------------------------

type navigateUITool struct {
	store  Store
	caller Caller
	sink   Events
}

func (navigateUITool) Name() string { return "navigate_ui" }

func (navigateUITool) Description() string {
	return "Navigate the user's web app to an allowed screen (campaign, session, campaigns, configuration, admin) and optional campaign view."
}

func (navigateUITool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "screen": {"type": "string", "description": "Target screen: campaign, session, campaigns, configuration, or admin."},
    "view": {"type": "string", "description": "Optional campaign view when screen is campaign (overview, cast, scenes, knowledge, maps, players, proposals, planning, sharing, settings, character)."},
    "campaign_id": {"type": "string", "description": "Optional campaign UUID to open."}
  },
  "required": ["screen"],
  "additionalProperties": false
}`)
}

func (navigateUITool) ReadOnly() bool      { return true }
func (navigateUITool) SupportsScope() bool { return false }

func (t navigateUITool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Screen     string `json:"screen"`
		View       string `json:"view"`
		CampaignID string `json:"campaign_id"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("navigate_ui: invalid arguments: %w", err)
	}
	screen, view, cid, err := ValidateNavigation(ctx, t.store, t.caller, a.Screen, a.View, a.CampaignID)
	if err != nil {
		return "", fmt.Errorf("navigate_ui: %w", err)
	}
	if err := t.sink.UIDirective(UIDirective{
		Kind:       DirectiveNavigate,
		Screen:     screen,
		View:       view,
		CampaignID: cid,
	}); err != nil {
		return "", fmt.Errorf("navigate_ui: stream send: %w", err)
	}
	if view != "" {
		return fmt.Sprintf("Navigated user to %s/%s.", screen, view), nil
	}
	return fmt.Sprintf("Navigated user to %s.", screen), nil
}

// --- highlight_ui -----------------------------------------------------------

type highlightUITool struct {
	store  Store
	caller Caller
	sink   Events
}

func (highlightUITool) Name() string { return "highlight_ui" }

func (highlightUITool) Description() string {
	return "Spotlight and highlight a specific canonical UI element (data-guide-target) with a short callout title and description, auto-navigating to its screen/view if needed."
}

func (highlightUITool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "target_id": {"type": "string", "description": "Canonical data-guide-target ID from the allowed UI Guide Target catalog."},
    "title": {"type": "string", "description": "Short callout heading shown next to the highlighted element."},
    "description": {"type": "string", "description": "Concise explanation of what the element does or what to click next."},
    "screen": {"type": "string", "description": "Optional screen override (auto-inferred from target_id when omitted)."},
    "view": {"type": "string", "description": "Optional campaign view override (auto-inferred from target_id when omitted)."}
  },
  "required": ["target_id", "title", "description"],
  "additionalProperties": false
}`)
}

func (highlightUITool) ReadOnly() bool      { return true }
func (highlightUITool) SupportsScope() bool { return false }

func (t highlightUITool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		TargetID    string `json:"target_id"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Screen      string `json:"screen"`
		View        string `json:"view"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("highlight_ui: invalid arguments: %w", err)
	}
	targetID := strings.TrimSpace(a.TargetID)
	target, ok := LookupGuideTarget(targetID)
	if !ok {
		return "", fmt.Errorf("highlight_ui: unknown target_id %q", targetID)
	}
	if !targetAllowed(t.caller, target) {
		return "", fmt.Errorf("highlight_ui: target_id %q is not accessible to this user", targetID)
	}

	title := cleanSingleLine(a.Title, maxHighlightTitleRunes)
	desc := cleanSingleLine(a.Description, maxHighlightDescRunes)
	if title == "" {
		title = target.Summary
	}

	// Pin screen & view from the canonical catalog when the target lives on a
	// specific screen; only allow optional overrides for always-present chrome
	// targets (target.Screen == ""). Always validate against caller permissions.
	screen := target.Screen
	view := target.View
	if screen == "" {
		screen = strings.TrimSpace(a.Screen)
		view = strings.TrimSpace(a.View)
	}

	var campaignID string
	if screen != "" {
		var err error
		screen, view, campaignID, err = ValidateNavigation(ctx, t.store, t.caller, screen, view, "")
		if err != nil {
			return "", fmt.Errorf("highlight_ui: %w", err)
		}
	}

	if err := t.sink.UIDirective(UIDirective{
		Kind:        DirectiveHighlight,
		Screen:      screen,
		View:        view,
		CampaignID:  campaignID,
		TargetID:    target.ID,
		Title:       title,
		Description: desc,
	}); err != nil {
		return "", fmt.Errorf("highlight_ui: stream send: %w", err)
	}
	return fmt.Sprintf("Highlighted UI target %q.", target.ID), nil
}

// --- open_ui ----------------------------------------------------------------

type openUITool struct {
	caller Caller
	sink   Events
}

func (openUITool) Name() string { return "open_ui" }

func (openUITool) Description() string {
	return "Open a built-in UI surface: command_palette, appearance, new_campaign (GM-only), or new_npc (GM-only, requires active campaign)."
}

func (openUITool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "ui_action": {"type": "string", "enum": ["command_palette", "appearance", "new_campaign", "new_npc"], "description": "UI dialog or surface to open."}
  },
  "required": ["ui_action"],
  "additionalProperties": false
}`)
}

func (openUITool) ReadOnly() bool      { return true }
func (openUITool) SupportsScope() bool { return false }

func (t openUITool) Execute(_ context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		UIAction string `json:"ui_action"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("open_ui: invalid arguments: %w", err)
	}
	act, err := ValidateUIAction(t.caller, a.UIAction)
	if err != nil {
		return "", fmt.Errorf("open_ui: %w", err)
	}
	if err := t.sink.UIDirective(UIDirective{
		Kind:     DirectiveOpenUI,
		UIAction: act,
	}); err != nil {
		return "", fmt.Errorf("open_ui: stream send: %w", err)
	}
	return fmt.Sprintf("Opened UI surface %q.", act), nil
}

// --- propose_action ---------------------------------------------------------

type proposeActionTool struct {
	store  Store
	caller Caller
	sink   Events
}

func (proposeActionTool) Name() string { return "propose_action" }

func (proposeActionTool) Description() string {
	return "Present a 1-click confirmation card in the assistant UI so the user can execute an action safely after reviewing it. Required for starting or stopping a Voice Session."
}

func (proposeActionTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "kind": {"type": "string", "enum": ["start_session", "stop_session", "switch_campaign", "navigate", "open_ui", "run_table_action"], "description": "Action kind."},
    "title": {"type": "string", "description": "Short card heading."},
    "description": {"type": "string", "description": "Clear summary of what clicking Confirm will do (e.g. campaign name and voice channel)."},
    "confirm_label": {"type": "string", "description": "Button label (e.g. Start session, Stop session, Switch campaign)."},
    "params": {"type": "object", "additionalProperties": {"type": "string"}, "description": "Action parameters: start_session {campaign_id, campaign_name, voice_channel_id, voice_channel_name}; stop_session {campaign_id, campaign_name}; switch_campaign {campaign_id, campaign_name}; navigate {screen, view?, campaign_id?}; open_ui {ui_action}; run_table_action {line}."},
    "destructive": {"type": "boolean", "description": "Whether the card should use destructive styling (e.g. stop_session)."}
  },
  "required": ["kind", "title", "description", "confirm_label", "params"],
  "additionalProperties": false
}`)
}

func (proposeActionTool) ReadOnly() bool      { return true }
func (proposeActionTool) SupportsScope() bool { return false }

func (t proposeActionTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Kind         string            `json:"kind"`
		Title        string            `json:"title"`
		Description  string            `json:"description"`
		ConfirmLabel string            `json:"confirm_label"`
		Params       map[string]string `json:"params"`
		Destructive  bool              `json:"destructive"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("propose_action: invalid arguments: %w", err)
	}
	card, err := ValidateActionCard(ctx, t.store, t.caller, a.Kind, a.Title, a.Description, a.ConfirmLabel, a.Params, a.Destructive)
	if err != nil {
		return "", fmt.Errorf("propose_action: %w", err)
	}
	if err := t.sink.ActionCard(card); err != nil {
		return "", fmt.Errorf("propose_action: stream send: %w", err)
	}
	return fmt.Sprintf("Proposed %s action card (%q) for user confirmation.", card.Kind, card.Title), nil
}

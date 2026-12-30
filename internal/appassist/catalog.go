package appassist

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
)

// Canonical UI directive kinds.
const (
	DirectiveNavigate  = "navigate"
	DirectiveHighlight = "highlight"
	DirectiveOpenUI    = "open_ui"
)

// Canonical open_ui actions.
const (
	UIActionCommandPalette = "command_palette"
	UIActionAppearance     = "appearance"
	UIActionNewCampaign    = "new_campaign"
	UIActionNewNPC         = "new_npc"
)

// Canonical Action Card kinds.
const (
	ActionStartSession   = "start_session"
	ActionStopSession    = "stop_session"
	ActionSwitchCampaign = "switch_campaign"
	ActionNavigate       = "navigate"
	ActionOpenUI         = "open_ui"
	ActionRunTableAction = "run_table_action"
)

// Canonical web ScreenName values (matching web/src/app/destinations.ts).
const (
	ScreenCampaign      = "campaign"
	ScreenSession       = "session"
	ScreenCampaigns     = "campaigns"
	ScreenConfiguration = "configuration"
	ScreenAdmin         = "admin"
)

// Canonical CampaignView values (matching web/src/app/destinations.ts).
const (
	ViewOverview  = "overview"
	ViewCast      = "cast"
	ViewScenes    = "scenes"
	ViewKnowledge = "knowledge"
	ViewMaps      = "maps"
	ViewPlayers   = "players"
	ViewProposals = "proposals"
	ViewPlanning  = "planning"
	ViewSharing   = "sharing"
	ViewSettings  = "settings"
	ViewCharacter = "character"
)

// GuideTarget describes one canonical data-guide-target anchor in the web app.
type GuideTarget struct {
	ID             string
	Screen         string // "" for always-present AppShell chrome
	View           string // populated when Screen == ScreenCampaign
	Summary        string
	GMOnly         bool
	AdminOnly      bool
	GuestOnly      bool
	NeedsCampaign  bool
	GuestNeeds     auth.GuestRight
	GuestNeedsAny  []auth.GuestRight
	NeedsCharacter bool
}

// guideCatalog is the single source of truth for all canonical data-guide-target
// IDs shared with the web SPA (ADR-0080).
var guideCatalog = []GuideTarget{
	// Sidebar & AppShell chrome
	{ID: "nav.overview", Screen: "", Summary: "Sidebar link to Campaign Overview", GMOnly: true, NeedsCampaign: true},
	{ID: "nav.cast", Screen: "", Summary: "Sidebar link to Cast (Butler & NPCs)", GMOnly: true, NeedsCampaign: true},
	{ID: "nav.scenes", Screen: "", Summary: "Sidebar link to Scenes", GMOnly: true, NeedsCampaign: true},
	{ID: "nav.knowledge", Screen: "", Summary: "Sidebar link to World wiki", NeedsCampaign: true, GuestNeeds: auth.RightWikiRead},
	{ID: "nav.maps", Screen: "", Summary: "Sidebar link to Maps", NeedsCampaign: true, GuestNeeds: auth.RightMapsRead},
	{ID: "nav.players", Screen: "", Summary: "Sidebar link to Players & PCs", GMOnly: true, NeedsCampaign: true},
	{ID: "nav.proposals", Screen: "", Summary: "Sidebar link to Suggestions (Knowledge Proposals)", GMOnly: true, NeedsCampaign: true},
	{ID: "nav.planning", Screen: "", Summary: "Sidebar link to Planning chat", NeedsCampaign: true, GuestNeeds: auth.RightPlanningUse},
	{ID: "nav.sharing", Screen: "", Summary: "Sidebar link to Sharing (Campaign Guests & invite links)", GMOnly: true, NeedsCampaign: true},
	{ID: "nav.settings", Screen: "", Summary: "Sidebar link to Campaign Settings", GMOnly: true, NeedsCampaign: true},
	{ID: "nav.character", Screen: "", Summary: "Sidebar link to My character (Player Profile & Stand-in Consent)", GuestOnly: true, NeedsCampaign: true, NeedsCharacter: true},
	{ID: "nav.session", Screen: "", Summary: "Sidebar link to Session (live desk for GM, archive for guests)", GuestNeedsAny: []auth.GuestRight{auth.RightTranscriptsRead, auth.RightHighlightsRead}},
	{ID: "nav.campaigns", Screen: "", Summary: "Sidebar link to Campaigns list", GMOnly: true},
	{ID: "nav.configuration", Screen: "", Summary: "Sidebar link to Setup / Providers", GMOnly: true},
	{ID: "nav.admin", Screen: "", Summary: "Sidebar link to Platform Admin", AdminOnly: true},
	{ID: "topbar.search", Screen: "", Summary: "Topbar search / Command Palette trigger (Ctrl+K)"},
	{ID: "topbar.campaign-switcher", Screen: "", Summary: "Topbar active campaign / workspace switcher"},
	{ID: "topbar.sidebar-toggle", Screen: "", Summary: "Sidebar collapse/expand button"},
	{ID: "sidebar.user-menu", Screen: "", Summary: "User account, Appearance, and sign-out menu"},

	// Session screen
	{ID: "session.channel-select", Screen: ScreenSession, Summary: "Discord voice channel picker on Session screen", GMOnly: true},
	{ID: "session.start", Screen: ScreenSession, Summary: "Start Voice Session button", GMOnly: true},
	{ID: "session.stop", Screen: ScreenSession, Summary: "Stop Voice Session button", GMOnly: true},
	{ID: "session.voice-controls", Screen: ScreenSession, Summary: "Live NPC voice & mute controls panel", GMOnly: true},
	{ID: "session.action-bar", Screen: ScreenSession, Summary: "Live Table Actions bar (/roll, /say, /scene, /where, /clip)", GMOnly: true},
	{ID: "session.voice-desk", Screen: ScreenSession, Summary: "GM Push-to-Talk Voice Desk", GMOnly: true},
	{ID: "session.transcript", Screen: ScreenSession, Summary: "Session transcript pane", GuestNeeds: auth.RightTranscriptsRead},
	{ID: "session.highlights", Screen: ScreenSession, Summary: "Session Highlights strip", GuestNeeds: auth.RightHighlightsRead},

	// Campaign views
	{ID: "cast.new-npc", Screen: ScreenCampaign, View: ViewCast, Summary: "Add Character NPC button", GMOnly: true, NeedsCampaign: true},
	{ID: "cast.butler", Screen: ScreenCampaign, View: ViewCast, Summary: "Campaign Butler card & settings", GMOnly: true, NeedsCampaign: true},
	{ID: "scenes.new", Screen: ScreenCampaign, View: ViewScenes, Summary: "Create new Scene button", GMOnly: true, NeedsCampaign: true},
	{ID: "wiki.new-entry", Screen: ScreenCampaign, View: ViewKnowledge, Summary: "Create new World wiki entry button", NeedsCampaign: true, GuestNeeds: auth.RightWikiEdit},
	{ID: "wiki.search", Screen: ScreenCampaign, View: ViewKnowledge, Summary: "World wiki search bar", NeedsCampaign: true, GuestNeeds: auth.RightWikiRead},
	{ID: "maps.new", Screen: ScreenCampaign, View: ViewMaps, Summary: "Upload or generate new Map button", GMOnly: true, NeedsCampaign: true},
	{ID: "players.add", Screen: ScreenCampaign, View: ViewPlayers, Summary: "Add Player Character button", GMOnly: true, NeedsCampaign: true},
	{ID: "planning.composer", Screen: ScreenCampaign, View: ViewPlanning, Summary: "Butler planning chat composer", NeedsCampaign: true, GuestNeeds: auth.RightPlanningUse},
	{ID: "planning.call", Screen: ScreenCampaign, View: ViewPlanning, Summary: "Start/stop Planning Call controls", GMOnly: true, NeedsCampaign: true},

	// Tenant screens
	{ID: "campaigns.new", Screen: ScreenCampaigns, Summary: "Create new Campaign button", GMOnly: true},
	{ID: "campaigns.import", Screen: ScreenCampaigns, Summary: "Import Campaign Bundle / Foundry archive button", GMOnly: true},
	{ID: "setup.discord", Screen: ScreenConfiguration, Summary: "Discord Bot token & server link section", GMOnly: true},
	{ID: "setup.providers", Screen: ScreenConfiguration, Summary: "LLM & Speech (ElevenLabs) API keys section", GMOnly: true},
	{ID: "setup.models", Screen: ScreenConfiguration, Summary: "Voice, Planning Chat, and Planning Voice model selection", GMOnly: true},
	{ID: "setup.spend", Screen: ScreenConfiguration, Summary: "Spend caps & monthly plan usage section", GMOnly: true},
}

var guideTargetByID = func() map[string]GuideTarget {
	m := make(map[string]GuideTarget, len(guideCatalog))
	for _, t := range guideCatalog {
		m[t.ID] = t
	}
	return m
}()

// LookupGuideTarget returns the canonical target definition for id.
func LookupGuideTarget(id string) (GuideTarget, bool) {
	t, ok := guideTargetByID[id]
	return t, ok
}

// AllowedGuideTargets returns the subset of canonical UI guide targets that
// caller is allowed to see and interact with.
func AllowedGuideTargets(caller Caller) []GuideTarget {
	out := make([]GuideTarget, 0, len(guideCatalog))
	for _, t := range guideCatalog {
		if targetAllowed(caller, t) {
			out = append(out, t)
		}
	}
	return out
}

func targetAllowed(caller Caller, t GuideTarget) bool {
	if t.AdminOnly {
		return caller.IsPlatformAdmin
	}
	if t.NeedsCampaign && caller.Campaign == nil && !caller.IsGuest {
		return false
	}
	if !caller.IsGuest {
		// GM sees everything except GuestOnly ("My character" is guest-only; GM uses Players).
		return !t.GuestOnly
	}
	// Campaign Guest rules:
	if t.GMOnly {
		return false
	}
	if t.NeedsCharacter && !caller.HasCharacter {
		return false
	}
	if t.GuestNeeds != "" && !caller.GuestRights.Has(t.GuestNeeds) {
		return false
	}
	if len(t.GuestNeedsAny) > 0 {
		ok := false
		for _, r := range t.GuestNeedsAny {
			if caller.GuestRights.Has(r) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// normalizeScreen maps common LLM aliases ("setup", "providers") onto canonical
// web ScreenName values.
func normalizeScreen(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "setup", "providers", "config":
		return ScreenConfiguration
	default:
		return s
	}
}

// normalizeView maps common LLM aliases ("wiki", "suggestions") onto canonical
// CampaignView values.
func normalizeView(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	switch v {
	case "wiki":
		return ViewKnowledge
	case "suggestions":
		return ViewProposals
	case "my_character", "my-character":
		return ViewCharacter
	default:
		return v
	}
}

// AllowedScreensFor returns the canonical screens accessible to caller.
func AllowedScreensFor(caller Caller) []string {
	var screens []string
	if !caller.IsGuest {
		if caller.Campaign != nil {
			screens = append(screens, ScreenCampaign)
		}
		screens = append(screens, ScreenSession, ScreenCampaigns, ScreenConfiguration)
		if caller.IsPlatformAdmin {
			screens = append(screens, ScreenAdmin)
		}
		return screens
	}
	if len(AllowedCampaignViewsFor(caller)) > 0 {
		screens = append(screens, ScreenCampaign)
	}
	if caller.GuestRights.Has(auth.RightTranscriptsRead) || caller.GuestRights.Has(auth.RightHighlightsRead) {
		screens = append(screens, ScreenSession)
	}
	if caller.IsPlatformAdmin {
		screens = append(screens, ScreenAdmin)
	}
	return screens
}

// AllowedCampaignViewsFor returns the canonical Campaign views accessible to caller.
func AllowedCampaignViewsFor(caller Caller) []string {
	if !caller.IsGuest {
		if caller.Campaign == nil {
			return nil
		}
		return []string{
			ViewOverview, ViewCast, ViewScenes, ViewKnowledge, ViewMaps,
			ViewPlayers, ViewProposals, ViewPlanning, ViewSharing, ViewSettings,
		}
	}
	var views []string
	if caller.GuestRights.Has(auth.RightWikiRead) {
		views = append(views, ViewKnowledge)
	}
	if caller.GuestRights.Has(auth.RightMapsRead) {
		views = append(views, ViewMaps)
	}
	if caller.GuestRights.Has(auth.RightPlanningUse) {
		views = append(views, ViewPlanning)
	}
	if caller.HasCharacter {
		views = append(views, ViewCharacter)
	}
	return views
}

// ValidateNavigation validates and normalizes a navigation destination against
// caller's role, Guest Rights, and (when campaignID is provided) campaign ownership.
func ValidateNavigation(
	ctx context.Context,
	store Store,
	caller Caller,
	rawScreen, rawView, rawCampaignID string,
) (screen, view, campaignID string, err error) {
	screen = normalizeScreen(rawScreen)
	view = normalizeView(rawView)
	rawCampaignID = strings.TrimSpace(rawCampaignID)

	if screen == "" {
		return "", "", "", errors.New("screen is required")
	}

	// Validate optional campaign_id ownership first so callers with no active
	// campaign can still navigate to a specific owned campaign.
	var resolvedCampaignID uuid.UUID
	if rawCampaignID != "" {
		parsed, perr := uuid.Parse(rawCampaignID)
		if perr != nil {
			return "", "", "", fmt.Errorf("invalid campaign_id %q", rawCampaignID)
		}
		if caller.IsGuest {
			if parsed != caller.GuestCampaignID {
				return "", "", "", errors.New("cannot navigate to another campaign")
			}
			resolvedCampaignID = parsed
		} else {
			if store == nil {
				return "", "", "", errors.New("campaign lookup unavailable")
			}
			c, serr := store.GetCampaignInTenant(ctx, caller.TenantID, parsed)
			if serr != nil {
				return "", "", "", fmt.Errorf("campaign %q not found in your workspace", rawCampaignID)
			}
			if c.ArchivedAt != nil {
				return "", "", "", fmt.Errorf("campaign %q is archived", rawCampaignID)
			}
			resolvedCampaignID = c.ID
		}
		campaignID = resolvedCampaignID.String()
	} else if caller.IsGuest && caller.GuestCampaignID != uuid.Nil && screen == ScreenCampaign {
		campaignID = caller.GuestCampaignID.String()
	} else if caller.Campaign != nil && screen == ScreenCampaign {
		campaignID = caller.Campaign.ID.String()
	}

	switch screen {
	case ScreenCampaign:
		if !caller.IsGuest && caller.Campaign == nil && resolvedCampaignID == uuid.Nil {
			return "", "", "", errors.New("no campaign selected; pick a campaign first or navigate to campaigns")
		}
		if view == "" {
			if caller.IsGuest {
				allowed := AllowedCampaignViewsFor(caller)
				if len(allowed) == 0 {
					return "", "", "", errors.New("no campaign views are shared with this guest workspace")
				}
				view = allowed[0]
			} else {
				view = ViewOverview
			}
		}
		if caller.IsGuest {
			if !slices.Contains(AllowedCampaignViewsFor(caller), view) {
				return "", "", "", fmt.Errorf("campaign view %q is not accessible to this guest", view)
			}
		} else {
			validGMViews := []string{
				ViewOverview, ViewCast, ViewScenes, ViewKnowledge, ViewMaps,
				ViewPlayers, ViewProposals, ViewPlanning, ViewSharing, ViewSettings,
			}
			if !slices.Contains(validGMViews, view) {
				return "", "", "", fmt.Errorf("unknown campaign view %q", view)
			}
		}
		return screen, view, campaignID, nil

	case ScreenSession:
		if caller.IsGuest && !caller.GuestRights.Has(auth.RightTranscriptsRead) && !caller.GuestRights.Has(auth.RightHighlightsRead) {
			return "", "", "", errors.New("session archive is not accessible without transcripts.read or highlights.read")
		}
		return screen, "", campaignID, nil

	case ScreenCampaigns:
		if caller.IsGuest {
			return "", "", "", errors.New("campaigns screen is GM-only")
		}
		return screen, "", "", nil

	case ScreenConfiguration:
		if caller.IsGuest {
			return "", "", "", errors.New("configuration screen is GM-only")
		}
		return screen, "", "", nil

	case ScreenAdmin:
		if !caller.IsPlatformAdmin {
			return "", "", "", errors.New("admin screen is Platform Admin only")
		}
		return screen, "", "", nil

	default:
		return "", "", "", fmt.Errorf("unknown screen %q", rawScreen)
	}
}

// ValidateUIAction validates an open_ui action against caller's role.
func ValidateUIAction(caller Caller, rawAction string) (string, error) {
	action := strings.ToLower(strings.TrimSpace(rawAction))
	switch action {
	case UIActionCommandPalette, UIActionAppearance:
		return action, nil
	case UIActionNewCampaign:
		if caller.IsGuest {
			return "", errors.New("new_campaign is GM-only")
		}
		return action, nil
	case UIActionNewNPC:
		if caller.IsGuest {
			return "", errors.New("new_npc is GM-only")
		}
		if caller.Campaign == nil {
			return "", errors.New("new_npc requires an active campaign")
		}
		return action, nil
	default:
		return "", fmt.Errorf("unknown ui_action %q", rawAction)
	}
}

// allowedTableActionCommands are the canonical browser Table Action prefixes
// (ADR-0070) accepted by run_table_action action cards.
var allowedTableActionCommands = []string{
	"/roll", "/say", "/direct", "/where", "/scene", "/clip", "/record", "/standin",
	"/use", "/start", "/end", "/stop", "/mute", "/muteall", "/recap", "/search",
}

const (
	maxCardTitleRunes       = 120
	maxCardDescriptionRunes = 400
	maxCardLabelRunes       = 64
	maxCardParamRunes       = 400
	maxHighlightTitleRunes  = 100
	maxHighlightDescRunes   = 320
)

func isSnowflake(s string) bool {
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

func cleanSingleLine(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	if utf8.RuneCountInString(s) > maxRunes {
		r := []rune(s)
		s = string(r[:maxRunes])
	}
	return strings.TrimSpace(s)
}

// ValidateActionCard validates an ActionCard proposal's kind, role permissions,
// and params strictly, returning a sanitized ActionCard ready to emit.
func ValidateActionCard(
	ctx context.Context,
	store Store,
	caller Caller,
	kind, title, description, confirmLabel string,
	rawParams map[string]string,
	destructive bool,
) (ActionCard, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	title = cleanSingleLine(title, maxCardTitleRunes)
	description = cleanSingleLine(description, maxCardDescriptionRunes)
	confirmLabel = cleanSingleLine(confirmLabel, maxCardLabelRunes)
	if title == "" {
		return ActionCard{}, errors.New("title is required")
	}
	if confirmLabel == "" {
		confirmLabel = "Confirm"
	}

	params := make(map[string]string)

	switch kind {
	case ActionStartSession:
		if caller.IsGuest {
			return ActionCard{}, errors.New("start_session is GM-only")
		}
		cid := strings.TrimSpace(rawParams["campaign_id"])
		cname := cleanSingleLine(rawParams["campaign_name"], maxCardParamRunes)
		if cid == "" && caller.Campaign != nil {
			cid = caller.Campaign.ID.String()
			cname = caller.Campaign.Name
		}
		if cid == "" {
			return ActionCard{}, errors.New("start_session requires campaign_id")
		}
		parsed, err := uuid.Parse(cid)
		if err != nil {
			return ActionCard{}, fmt.Errorf("invalid campaign_id %q", cid)
		}
		if store != nil {
			c, err := store.GetCampaignInTenant(ctx, caller.TenantID, parsed)
			if err != nil {
				return ActionCard{}, fmt.Errorf("campaign %q not found in your workspace", cid)
			}
			if c.ArchivedAt != nil {
				return ActionCard{}, fmt.Errorf("campaign %q is archived", cid)
			}
			cid = c.ID.String()
			cname = c.Name
		}
		params["campaign_id"] = cid
		if cname != "" {
			params["campaign_name"] = cname
		}
		if vcid := strings.TrimSpace(rawParams["voice_channel_id"]); vcid != "" {
			if !isSnowflake(vcid) {
				return ActionCard{}, fmt.Errorf("invalid voice_channel_id %q", vcid)
			}
			params["voice_channel_id"] = vcid
		}
		if vcname := cleanSingleLine(rawParams["voice_channel_name"], maxCardParamRunes); vcname != "" {
			params["voice_channel_name"] = vcname
		}
		destructive = false

	case ActionStopSession:
		if caller.IsGuest {
			return ActionCard{}, errors.New("stop_session is GM-only")
		}
		cid := strings.TrimSpace(rawParams["campaign_id"])
		cname := cleanSingleLine(rawParams["campaign_name"], maxCardParamRunes)
		if cid == "" && caller.Campaign != nil {
			cid = caller.Campaign.ID.String()
			cname = caller.Campaign.Name
		}
		if cid != "" {
			parsed, err := uuid.Parse(cid)
			if err != nil {
				return ActionCard{}, fmt.Errorf("invalid campaign_id %q", cid)
			}
			if store != nil {
				c, err := store.GetCampaignInTenant(ctx, caller.TenantID, parsed)
				if err != nil {
					return ActionCard{}, fmt.Errorf("campaign %q not found in your workspace", cid)
				}
				cid = c.ID.String()
				cname = c.Name
			}
			params["campaign_id"] = cid
		}
		if cname != "" {
			params["campaign_name"] = cname
		}
		destructive = true

	case ActionSwitchCampaign:
		if caller.IsGuest {
			return ActionCard{}, errors.New("switch_campaign is GM-only")
		}
		cid := strings.TrimSpace(rawParams["campaign_id"])
		if cid == "" {
			return ActionCard{}, errors.New("switch_campaign requires campaign_id")
		}
		parsed, err := uuid.Parse(cid)
		if err != nil {
			return ActionCard{}, fmt.Errorf("invalid campaign_id %q", cid)
		}
		cname := cleanSingleLine(rawParams["campaign_name"], maxCardParamRunes)
		if store != nil {
			c, err := store.GetCampaignInTenant(ctx, caller.TenantID, parsed)
			if err != nil {
				return ActionCard{}, fmt.Errorf("campaign %q not found in your workspace", cid)
			}
			if c.ArchivedAt != nil {
				return ActionCard{}, fmt.Errorf("campaign %q is archived", cid)
			}
			cid = c.ID.String()
			cname = c.Name
		}
		params["campaign_id"] = cid
		if cname != "" {
			params["campaign_name"] = cname
		}
		destructive = false

	case ActionNavigate:
		scr, vw, cid, err := ValidateNavigation(ctx, store, caller, rawParams["screen"], rawParams["view"], rawParams["campaign_id"])
		if err != nil {
			return ActionCard{}, err
		}
		params["screen"] = scr
		if vw != "" {
			params["view"] = vw
		}
		if cid != "" {
			params["campaign_id"] = cid
		}
		destructive = false

	case ActionOpenUI:
		act, err := ValidateUIAction(caller, rawParams["ui_action"])
		if err != nil {
			return ActionCard{}, err
		}
		params["ui_action"] = act
		destructive = false

	case ActionRunTableAction:
		if caller.IsGuest {
			return ActionCard{}, errors.New("run_table_action is GM-only")
		}
		rawLine := strings.TrimSpace(rawParams["line"])
		if rawLine == "" {
			return ActionCard{}, errors.New("run_table_action requires params.line")
		}
		if strings.ContainsAny(rawLine, "\r\n") {
			return ActionCard{}, errors.New("run_table_action line must be single-line")
		}
		if utf8.RuneCountInString(rawLine) > maxCardParamRunes {
			return ActionCard{}, errors.New("run_table_action line is too long")
		}
		fields := strings.Fields(rawLine)
		if len(fields) == 0 || !slices.Contains(allowedTableActionCommands, strings.ToLower(fields[0])) {
			return ActionCard{}, fmt.Errorf("unsupported table action command %q", rawLine)
		}
		params["line"] = rawLine

	default:
		return ActionCard{}, fmt.Errorf("unknown action card kind %q", kind)
	}

	return ActionCard{
		ID:           uuid.NewString(),
		Kind:         kind,
		Title:        title,
		Description:  description,
		ConfirmLabel: confirmLabel,
		Params:       params,
		Destructive:  destructive,
	}, nil
}

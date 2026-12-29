package rpc

import (
	"context"
	"errors"
	"math"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Campaign management handlers (#264, Epic 2/8) on the campaignManagement module:
// list, create,
// update, and durable-select the operator's campaigns. They follow the same error
// mapping the agent CRUD uses (ErrNotFound→CodeNotFound, empty name→
// CodeInvalidArgument, generic CodeInternal with a server-side slog). Reads are
// NO_SIDE_EFFECTS; mutations are CSRF-guarded by the interceptor stack.

// ListCampaigns returns the operator's campaigns in name order (the store's stable
// name-then-id ordering). By default only ACTIVE campaigns are returned; when
// include_archived is set the archived ones are included too — the archive-
// management panel's view (#269). A storage failure is CodeInternal.
func (s *campaignManagement) ListCampaigns(
	ctx context.Context,
	req *connect.Request[managementv1.ListCampaignsRequest],
) (*connect.Response[managementv1.ListCampaignsResponse], error) {
	tenantID, err := requireTenant(ctx)
	if err != nil {
		return nil, err
	}
	list := s.store.ListCampaignsInTenant
	if req.Msg.GetIncludeArchived() {
		list = s.store.ListAllCampaignsInTenant
	}
	campaigns, err := list(ctx, tenantID)
	if err != nil {
		return nil, internalErr(s.active.logger(), "ListCampaigns: store list failed", err)
	}

	out := make([]*managementv1.Campaign, 0, len(campaigns))
	for _, c := range campaigns {
		out = append(out, s.toProtoCampaignWithTheme(ctx, c))
	}
	return connect.NewResponse(&managementv1.ListCampaignsResponse{Campaigns: out}), nil
}

// CreateCampaign creates a campaign in the operator's tenant and returns it. name
// is required (empty is CodeInvalidArgument); system/language are optional
// free-text stored verbatim. The tenant is resolved server-side from the auth
// interceptor's context (ADR-0039), never a client-supplied id. The ADR-0009
// auto-Butler trigger fires on the insert, so the new campaign gets its Butler
// (with the dice grant) as a database invariant. The created row is read back so
// the response carries the server-assigned id and timestamps.
func (s *campaignManagement) CreateCampaign(
	ctx context.Context,
	req *connect.Request[managementv1.CreateCampaignRequest],
) (*connect.Response[managementv1.CreateCampaignResponse], error) {
	m := req.Msg
	name := strings.TrimSpace(m.GetName())
	if name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name must not be empty"))
	}

	tenantID, err := requireTenant(ctx)
	if err != nil {
		return nil, err
	}

	id, err := s.store.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: tenantID,
		Name:     name,
		System:   m.GetSystem(),
		Language: m.GetLanguage(),
	})
	if err != nil {
		return nil, internalErr(s.active.logger(), "CreateCampaign: store create failed", err)
	}

	// Read the row back so the response carries the canonical persisted shape
	// (server-assigned id, created_at/updated_at), mirroring CreateAgent. The
	// read-back is tenant-scoped (#473) — the row was just created under this tenant.
	created, err := s.store.GetCampaignInTenant(ctx, tenantID, id)
	if err != nil {
		return nil, internalErr(s.active.logger(), "CreateCampaign: read-back failed", err, "campaign_id", id)
	}
	return connect.NewResponse(&managementv1.CreateCampaignResponse{Campaign: toProtoCampaign(created)}), nil
}

// UpdateCampaign writes a campaign's name/system/language (plus tape_armed and
// the Session-Highlights knobs when present) and returns the updated row. id is
// required (unparsable is CodeInvalidArgument) and name must be non-empty
// (CodeInvalidArgument). This handler is the knobs' range authority: an
// out-of-range or NaN highlight_bar / highlight_confirm_windows (valid: 0-10)
// is a third CodeInvalidArgument cause, refused before any write (#632
// follow-up). System/Language are written opaquely, exactly
// as stored today — no validation, no vocabulary curation (that is the settings
// editor slice's call). An unknown id is CodeNotFound.
func (s *campaignManagement) UpdateCampaign(
	ctx context.Context,
	req *connect.Request[managementv1.UpdateCampaignRequest],
) (*connect.Response[managementv1.UpdateCampaignResponse], error) {
	m := req.Msg
	id, err := uuid.Parse(m.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid campaign id"))
	}
	name := strings.TrimSpace(m.GetName())
	if name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name must not be empty"))
	}

	// Session-Highlights tuning (#632 follow-up): the RPC layer is the range
	// authority (the store writes verbatim by design). 0 is a valid write — it
	// restores the engine default (8.0 / 2, highlight.Config.withDefaults).
	if hb := m.HighlightBar; hb != nil {
		if math.IsNaN(*hb) || *hb < 0 || *hb > 10 {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("highlight_bar must be between 0 and 10"))
		}
	}
	var confirmWindows *int
	if cw := m.HighlightConfirmWindows; cw != nil {
		if *cw < 0 || *cw > 10 {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("highlight_confirm_windows must be between 0 and 10"))
		}
		v := int(*cw)
		confirmWindows = &v
	}
	var recapStyle *string
	if rs := m.RecapStyle; rs != nil {
		trimmed := strings.TrimSpace(*rs)
		recapStyle = &trimmed
	}
	var sceneDiscordChannelID *string
	if ch := m.SceneDiscordChannelId; ch != nil {
		trimmed := strings.TrimSpace(*ch)
		if trimmed != "" {
			if !isSnowflake(trimmed) {
				return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("scene_discord_channel_id must be a Discord channel id"))
			}
			if s.textChannels != nil {
				if err := textChannelLinked(ctx, s.textChannels, s.active.logger(), "UpdateCampaign", trimmed); err != nil {
					return nil, err
				}
			}
		}
		sceneDiscordChannelID = &trimmed
	}

	tenantID, err := requireTenant(ctx)
	if err != nil {
		return nil, err
	}

	updated, err := s.store.UpdateCampaign(ctx, storage.CampaignUpdate{
		TenantID: tenantID,
		ID:       id,
		Name:     name,
		System:   m.GetSystem(),
		Language: m.GetLanguage(),
		// tape_armed is `optional` on the wire: forward the pointer as-is so a
		// request that omits it leaves the current opt-in unchanged (ADR-0051).
		TapeArmed: m.TapeArmed,
		// The highlight knobs are `optional` the same way: absent = unchanged.
		HighlightBar:            m.HighlightBar,
		HighlightConfirmWindows: confirmWindows,
		// recap_style is `optional` too: absent leaves it unchanged, "" clears it.
		RecapStyle: recapStyle,
		// scene_discord_channel_id is `optional`: absent leaves unchanged, "" clears.
		SceneDiscordChannelID: sceneDiscordChannelID,
	})
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("campaign not found"))
		}
		return nil, internalErr(s.active.logger(), "UpdateCampaign: store update failed", err, "campaign_id", id)
	}
	return connect.NewResponse(&managementv1.UpdateCampaignResponse{Campaign: s.toProtoCampaignWithTheme(ctx, updated)}), nil
}

// SetActiveCampaign records the operator's durable Active Campaign selection and
// returns the resulting resolved Active Campaign. The campaign_id is validated via
// GetCampaign first (an unparsable id is CodeInvalidArgument; an unknown id is
// CodeNotFound) so a bogus selection is never persisted. The selection is written
// to users.active_campaign_id keyed on the operator's DiscordUserID — the IDENTICAL
// row `/glyphoxa use` writes (migration 00014), keeping both surfaces in lockstep.
// The resolved campaign is read back through the shared live-first policy, so while
// a Voice Session is live its campaign still wins (#222) and the returned campaign
// may differ from the one just selected.
func (s *campaignManagement) SetActiveCampaign(
	ctx context.Context,
	req *connect.Request[managementv1.SetActiveCampaignRequest],
) (*connect.Response[managementv1.SetActiveCampaignResponse], error) {
	id, err := uuid.Parse(req.Msg.GetCampaignId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid campaign id"))
	}

	u, ok := auth.CurrentUser(ctx)
	if !ok || u.DiscordUserID == "" {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("no operator in context"))
	}
	tenantID, err := requireTenant(ctx)
	if err != nil {
		return nil, err
	}

	// Validate the target exists WITHIN THE CALLER'S TENANT before persisting the
	// pointer (#473): a campaign outside the tenant resolves to ErrNotFound
	// (CodeNotFound), so a stranger can never durably select the victim's campaign
	// and pivot every campaign-scoped surface onto it (self-signup design §0a). An
	// unknown id is likewise CodeNotFound, never a silently-stored dangling selection.
	target, err := s.store.GetCampaignInTenant(ctx, tenantID, id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("campaign not found"))
		}
		return nil, internalErr(s.active.logger(), "SetActiveCampaign: validate campaign failed", err, "campaign_id", id)
	}
	// An archived campaign cannot be the Active Campaign (#269): it is excluded from
	// every resolution surface, so selecting it would resolve to a DIFFERENT campaign
	// (the fallback) — refuse up front with a clear precondition failure instead.
	if target.ArchivedAt != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("campaign is archived"))
	}

	if err := s.store.SetActiveCampaign(ctx, u.DiscordUserID, id); err != nil {
		// The write re-checks existence via the active_campaign_id FK, so a campaign
		// deleted between the validation above and this write is still CodeNotFound,
		// never a stored dangling pointer or a misleading CodeInternal.
		if errors.Is(err, storage.ErrNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("campaign not found"))
		}
		return nil, internalErr(s.active.logger(), "SetActiveCampaign: store write failed", err, "campaign_id", id)
	}

	// Return the resolved Active Campaign via the one shared live-first policy, so
	// this surface agrees with GetActiveCampaign/GetCampaignRoster/ListNodes (#222).
	resolved, err := s.active.campaignFor(ctx, "SetActiveCampaign")
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&managementv1.SetActiveCampaignResponse{Campaign: s.toProtoCampaignWithTheme(ctx, resolved)}), nil
}

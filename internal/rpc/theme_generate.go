package rpc

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/imagegen"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/themegen"
)

// ThemeGenerator generates transient declarative Theme drafts (ADR-0076 §8,
// #876). *themegen.Engine satisfies it; nil leaves GenerateTheme reporting
// CodeUnavailable.
type ThemeGenerator interface {
	Generate(ctx context.Context, tenantID uuid.UUID, in themegen.Input) (themegen.Draft, error)
}

// themeCampaignReader optionally resolves campaign context (name, System) for
// GenerateTheme scoped strictly to the caller's Tenant.
type themeCampaignReader interface {
	GetCampaignInTenant(ctx context.Context, tenantID, id uuid.UUID) (storage.Campaign, error)
}

// GenerateTheme produces a transient Theme draft from a GM's prompt without
// writing anything to Postgres or blob storage (ADR-0076 §8, #876).
//
// GM / Tenant Member only (Campaign Guests rejected with CodePermissionDenied).
// Rate-limited under ClassPaid. The Audit Trail records actor, Tenant, and
// optional Campaign ID — never prompt text, manifest JSON, or asset bytes.
func (s *tenantThemes) GenerateTheme(
	ctx context.Context,
	req *connect.Request[managementv1.GenerateThemeRequest],
) (*connect.Response[managementv1.GenerateThemeResponse], error) {
	if _, guest := auth.Guest(ctx); guest {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New(auth.DenyGuest.Message()))
	}
	tenantID, err := requireTenant(ctx)
	if err != nil {
		return nil, err
	}
	if s.gen == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("theme generation is unavailable in this mode"))
	}

	prompt := strings.TrimSpace(req.Msg.GetPrompt())
	if prompt == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("prompt must not be empty"))
	}
	if utf8.RuneCountInString(prompt) > themegen.MaxPromptRunes {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("prompt is too long"))
	}
	baseManifest := strings.TrimSpace(req.Msg.GetBaseManifestJson())
	if len(baseManifest) > themegen.MaxBaseManifestBytes {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("base_manifest_json exceeds 64 KiB limit"))
	}

	var campaignName, campaignSystem string
	if rawCID := strings.TrimSpace(req.Msg.GetCampaignId()); rawCID != "" {
		cid, err := uuid.Parse(rawCID)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid campaign_id"))
		}
		if s.campaigns != nil {
			c, err := s.campaigns.GetCampaignInTenant(ctx, tenantID, cid)
			if errors.Is(err, storage.ErrNotFound) {
				return nil, connect.NewError(connect.CodeNotFound, errors.New("campaign not found"))
			}
			if err != nil {
				return nil, internalErr(s.active.logger(), "GenerateTheme: load campaign context failed", err, "campaign_id", cid)
			}
			campaignName = c.Name
			campaignSystem = c.System
			auth.NoteResolvedCampaign(ctx, cid)
			auth.NoteAuditTarget(ctx, "campaign_id", cid.String())
		}
	}

	draft, err := s.gen.Generate(paidCtx(ctx), tenantID, themegen.Input{
		Prompt:           prompt,
		BaseManifestJSON: []byte(baseManifest),
		Mode:             req.Msg.GetMode(),
		WallpaperMode:    req.Msg.GetWallpaperMode(),
		Surfaces:         req.Msg.GetSurfaces(),
		CampaignName:     campaignName,
		CampaignSystem:   campaignSystem,
	})
	if err != nil {
		return nil, s.themeGenerateErr(err)
	}

	return connect.NewResponse(&managementv1.GenerateThemeResponse{
		Draft: toProtoThemeDraft(draft),
	}), nil
}

func (s *tenantThemes) themeGenerateErr(err error) *connect.Error {
	if ce, ok := paidRefusal(err); ok {
		return ce
	}
	switch {
	case errors.Is(err, themegen.ErrInvalidInput):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement):
		return connect.NewError(connect.CodeFailedPrecondition,
			errors.New("no LLM provider is available: save an API key in Configuration or choose a plan that includes usage"))
	case errors.Is(err, themegen.ErrUnpricedOnPlatformKey):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, imagegen.ErrImageTooLarge):
		return connect.NewError(connect.CodeInvalidArgument,
			errors.New("the generated wallpaper image came back too large to store — try a simpler prompt or SVG mode"))
	case errors.Is(err, themegen.ErrGenerationFailed):
		return connect.NewError(connect.CodeUnavailable,
			errors.New("generated theme did not pass contrast or safety validation — try refining your prompt"))
	}
	if ce := upstreamErr("GenerateTheme", "theme generation", err); ce != nil {
		return ce
	}
	s.active.logger().Error("GenerateTheme: theme generation failed", "err", err)
	return connect.NewError(connect.CodeUnavailable, errors.New("theme generation failed — try again in a moment"))
}

// toProtoThemeDraft maps a transient [themegen.Draft] onto its wire message,
// shared between GenerateThemeResponse and PlanningExchangeResponse.theme_draft.
func toProtoThemeDraft(d themegen.Draft) *managementv1.ThemeDraft {
	pb := &managementv1.ThemeDraft{
		ManifestJson:    string(d.ManifestJSON),
		Warnings:        d.Warnings,
		DegradationHint: d.DegradationHint,
		Model:           d.Model,
		ImageModel:      d.ImageModel,
	}
	if len(d.Assets) > 0 {
		pb.Assets = make([]*managementv1.ThemeDraftAsset, 0, len(d.Assets))
		for _, a := range d.Assets {
			pb.Assets = append(pb.Assets, &managementv1.ThemeDraftAsset{
				Surface:     a.Surface,
				Filename:    a.Filename,
				ContentType: a.ContentType,
				Data:        a.Data,
				Sha256:      a.SHA256,
			})
		}
	}
	return pb
}

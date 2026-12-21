package rpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/theme"
)

// themeBlobCleanupTimeout bounds detached best-effort blob cleanup/rollback
// after a canceled or timed-out request context.
const themeBlobCleanupTimeout = 10 * time.Second

// themeLockEntry is a reference-counted per-theme mutex so concurrent
// UpdateTheme / DeleteTheme calls on the same Theme serialize across
// read → blob put → DB update → rollback/delete without leaking entries.
type themeLockEntry struct {
	mu   sync.Mutex
	refs int
}

type themeLockMap struct {
	mu    sync.Mutex
	locks map[uuid.UUID]*themeLockEntry
}

func (m *themeLockMap) lock(id uuid.UUID) func() {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = make(map[uuid.UUID]*themeLockEntry)
	}
	e, ok := m.locks[id]
	if !ok {
		e = &themeLockEntry{}
		m.locks[id] = e
	}
	e.refs++
	m.mu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		m.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(m.locks, id)
		}
		m.mu.Unlock()
	}
}

// tenantThemes is the Tenant Theme library, Theme Package import/export,
// Campaign Theme binding, and personal default Theme feature module (ADR-0076,
// #874) composed onto CampaignServer.
type tenantThemes struct {
	store     themeStore
	campaigns themeCampaignReader
	blobs     blob.Store
	gen       ThemeGenerator
	active    *activeCampaignSource
	ownTenant func(ctx context.Context, u storage.User) (uuid.UUID, error)
	locks     themeLockMap
}

// themeStore is the narrow persistence slice [tenantThemes] requires.
// *storage.Store satisfies it.
type themeStore interface {
	ListThemes(ctx context.Context, tenantID uuid.UUID) ([]storage.Theme, error)
	GetTheme(ctx context.Context, tenantID, themeID uuid.UUID) (storage.Theme, error)
	GetThemeByID(ctx context.Context, themeID uuid.UUID) (storage.Theme, error)
	CreateTheme(ctx context.Context, in storage.NewTheme) (storage.Theme, error)
	UpdateTheme(ctx context.Context, in storage.ThemeUpdate) (storage.Theme, []string, error)
	DeleteTheme(ctx context.Context, tenantID, themeID uuid.UUID) ([]string, error)
	SetCampaignTheme(ctx context.Context, tenantID, campaignID uuid.UUID, themeID *uuid.UUID) (storage.Campaign, error)
	SetUserDefaultTheme(ctx context.Context, userID uuid.UUID, themeID string) error
}

// ListThemes returns all custom Themes in the caller's active Tenant library.
func (s *tenantThemes) ListThemes(
	ctx context.Context,
	_ *connect.Request[managementv1.ListThemesRequest],
) (*connect.Response[managementv1.ListThemesResponse], error) {
	if _, guest := auth.Guest(ctx); guest {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New(auth.DenyGuest.Message()))
	}
	tenantID, err := requireTenant(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.store.ListThemes(ctx, tenantID)
	if err != nil {
		return nil, internalErr(s.active.logger(), "ListThemes: store list failed", err, "tenant_id", tenantID)
	}
	out := make([]*managementv1.Theme, 0, len(rows))
	for _, t := range rows {
		out = append(out, toProtoTheme(t))
	}
	return connect.NewResponse(&managementv1.ListThemesResponse{Themes: out}), nil
}

// GetTheme returns one custom Theme from the caller's active Tenant library.
func (s *tenantThemes) GetTheme(
	ctx context.Context,
	req *connect.Request[managementv1.GetThemeRequest],
) (*connect.Response[managementv1.GetThemeResponse], error) {
	if _, guest := auth.Guest(ctx); guest {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New(auth.DenyGuest.Message()))
	}
	tenantID, err := requireTenant(ctx)
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(strings.TrimSpace(req.Msg.GetId()))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid theme id"))
	}
	t, err := s.store.GetTheme(ctx, tenantID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("theme not found"))
	}
	if err != nil {
		return nil, internalErr(s.active.logger(), "GetTheme: load theme failed", err, "theme_id", id)
	}
	return connect.NewResponse(&managementv1.GetThemeResponse{Theme: toProtoTheme(t)}), nil
}

// CreateTheme validates a Theme manifest and optional wallpaper assets, stores
// wallpaper bytes through the blob seam, and persists the Theme row.
func (s *tenantThemes) CreateTheme(
	ctx context.Context,
	req *connect.Request[managementv1.CreateThemeRequest],
) (*connect.Response[managementv1.CreateThemeResponse], error) {
	if _, guest := auth.Guest(ctx); guest {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New(auth.DenyGuest.Message()))
	}
	tenantID, err := requireTenant(ctx)
	if err != nil {
		return nil, err
	}
	manifest, err := theme.ParseManifest([]byte(req.Msg.GetManifestJson()))
	if err != nil {
		return nil, s.themeValidationErr("CreateTheme", err)
	}

	uploads, err := s.validateUploadedAssets("CreateTheme", req.Msg.GetAssets())
	if err != nil {
		return nil, err
	}
	// Every uploaded asset must be declared in manifest.wallpapers, and every
	// declared wallpaper surface must have a matching uploaded asset.
	for surface := range uploads {
		if _, ok := manifest.Wallpapers[surface]; !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("uploaded asset for surface %q is not referenced in manifest.wallpapers", surface))
		}
	}
	for surface, spec := range manifest.Wallpapers {
		a, ok := uploads[surface]
		if !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("wallpaper surface %q requires an uploaded asset", surface))
		}
		if err := verifyManifestExtMatches(surface, spec.Src, a.Ext); err != nil {
			return nil, err
		}
		spec.Src = "assets/" + surface + "." + a.Ext
		manifest.Wallpapers[surface] = spec
	}

	return s.persistNewTheme(ctx, tenantID, manifest, uploads, "CreateTheme")
}

// UpdateTheme validates and updates an existing Tenant Theme, uploading new
// wallpaper assets, retaining unchanged ones, and deleting superseded/removed
// blobs explicitly through blob.Delete (ADR-0048 / ADR-0076 §6).
func (s *tenantThemes) UpdateTheme(
	ctx context.Context,
	req *connect.Request[managementv1.UpdateThemeRequest],
) (*connect.Response[managementv1.UpdateThemeResponse], error) {
	if _, guest := auth.Guest(ctx); guest {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New(auth.DenyGuest.Message()))
	}
	tenantID, err := requireTenant(ctx)
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(strings.TrimSpace(req.Msg.GetId()))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid theme id"))
	}

	// Serialize mutations to this Theme across read → blob put → DB update →
	// rollback/delete so concurrent in-place overwrites cannot race.
	unlock := s.locks.lock(id)
	defer unlock()

	existing, err := s.store.GetTheme(ctx, tenantID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("theme not found"))
	}
	if err != nil {
		return nil, internalErr(s.active.logger(), "UpdateTheme: load theme failed", err, "theme_id", id)
	}

	manifest, err := theme.ParseManifest([]byte(req.Msg.GetManifestJson()))
	if err != nil {
		return nil, s.themeValidationErr("UpdateTheme", err)
	}

	removeSet := make(map[string]bool, len(req.Msg.GetRemoveSurfaces()))
	for _, raw := range req.Msg.GetRemoveSurfaces() {
		surf := strings.ToLower(strings.TrimSpace(raw))
		if !theme.ValidSurface(surf) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid remove_surfaces entry %q", raw))
		}
		removeSet[surf] = true
	}

	uploads, err := s.validateUploadedAssets("UpdateTheme", req.Msg.GetAssets())
	if err != nil {
		return nil, err
	}
	for surface := range uploads {
		if removeSet[surface] {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("surface %q cannot be both uploaded and removed", surface))
		}
		if _, ok := manifest.Wallpapers[surface]; !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("uploaded asset for surface %q is not referenced in manifest.wallpapers", surface))
		}
	}

	existingBySurface := make(map[string]storage.ThemeAsset, len(existing.Assets))
	for _, a := range existing.Assets {
		existingBySurface[a.Surface] = a
	}

	var (
		assetInputs  []storage.ThemeAssetInput
		blobsToWrite []struct {
			key   string
			asset theme.ValidatedAsset
		}
		newDistinctKeys []string
	)

	for _, surface := range theme.Surfaces() {
		spec, wanted := manifest.Wallpapers[surface]
		if !wanted {
			continue
		}
		if removeSet[surface] {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("surface %q is listed in remove_surfaces but still referenced in manifest.wallpapers", surface))
		}

		if up, replacing := uploads[surface]; replacing {
			if err := verifyManifestExtMatches(surface, spec.Src, up.Ext); err != nil {
				return nil, err
			}
			key, err := blob.Key(tenantID, "theme", id, surface+"."+up.Ext)
			if err != nil {
				return nil, internalErr(s.active.logger(), "UpdateTheme: build blob key", err, "theme_id", id)
			}
			spec.Src = "assets/" + surface + "." + up.Ext
			manifest.Wallpapers[surface] = spec
			blobsToWrite = append(blobsToWrite, struct {
				key   string
				asset theme.ValidatedAsset
			}{key: key, asset: up})
			if old, hadOld := existingBySurface[surface]; !hadOld || old.BlobKey != key {
				newDistinctKeys = append(newDistinctKeys, key)
			}
			assetInputs = append(assetInputs, storage.ThemeAssetInput{
				Surface:     surface,
				BlobKey:     key,
				ContentType: up.ContentType,
				ByteSize:    int64(len(up.Data)),
				SHA256:      up.SHA256,
			})
			continue
		}

		// Surface not re-uploaded: preserve existing stored asset.
		old, hadOld := existingBySurface[surface]
		if !hadOld {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("wallpaper surface %q requires an uploaded asset", surface))
		}
		oldExt := theme.ExtForContentType(old.ContentType)
		if oldExt != "" {
			if err := verifyManifestExtMatches(surface, spec.Src, oldExt); err != nil {
				return nil, err
			}
			spec.Src = "assets/" + surface + "." + oldExt
			manifest.Wallpapers[surface] = spec
		}
		assetInputs = append(assetInputs, storage.ThemeAssetInput{
			Surface:     surface,
			BlobKey:     old.BlobKey,
			ContentType: old.ContentType,
			ByteSize:    old.ByteSize,
			SHA256:      old.SHA256,
		})
	}

	if len(blobsToWrite) > 0 && s.blobs == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("blob storage is not configured"))
	}

	canonManifest, err := manifest.MarshalCanonical()
	if err != nil {
		return nil, s.themeValidationErr("UpdateTheme", err)
	}

	writtenDistinct := make([]string, 0, len(newDistinctKeys))
	distinctSet := make(map[string]bool, len(newDistinctKeys))
	for _, k := range newDistinctKeys {
		distinctSet[k] = true
	}
	// Snapshot any in-place overwritten blob (same surface + same extension) so
	// we can restore it on a detached bounded context if the DB transaction
	// fails (e.g. duplicate name or canceled request context).
	type blobBackup struct {
		key         string
		contentType string
		data        []byte
	}
	var backups []blobBackup
	rollbackBlobs := func() {
		s.deleteBlobs(ctx, writtenDistinct)
		if len(backups) == 0 || s.blobs == nil {
			return
		}
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), themeBlobCleanupTimeout)
		defer cancel()
		for _, bk := range backups {
			if rerr := s.blobs.Put(cleanCtx, bk.key, bk.contentType, bytes.NewReader(bk.data), int64(len(bk.data))); rerr != nil {
				s.active.logger().Warn("UpdateTheme: failed to restore overwritten blob on rollback", "key", bk.key, "err", rerr)
			}
		}
	}

	for _, w := range blobsToWrite {
		if !distinctSet[w.key] {
			if rc, meta, gerr := s.blobs.Get(ctx, w.key); gerr == nil {
				if prev, rerr := io.ReadAll(rc); rerr == nil {
					backups = append(backups, blobBackup{key: w.key, contentType: meta.ContentType, data: prev})
				}
				_ = rc.Close()
			}
		}
		if err := s.putThemeBlob(ctx, w.key, w.asset.ContentType, w.asset.Data); err != nil {
			rollbackBlobs()
			return nil, err
		}
		if distinctSet[w.key] {
			writtenDistinct = append(writtenDistinct, w.key)
		}
	}

	updated, removedKeys, err := s.store.UpdateTheme(ctx, storage.ThemeUpdate{
		ID:           id,
		TenantID:     tenantID,
		Name:         manifest.Name,
		Description:  manifest.Description,
		Mode:         manifest.Mode,
		ManifestJSON: canonManifest,
		Assets:       assetInputs,
	})
	if err != nil {
		rollbackBlobs()
		switch {
		case errors.Is(err, storage.ErrNotFound):
			return nil, connect.NewError(connect.CodeNotFound, errors.New("theme not found"))
		case errors.Is(err, storage.ErrConflict):
			return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("a theme with that name already exists"))
		default:
			return nil, internalErr(s.active.logger(), "UpdateTheme: store update failed", err, "theme_id", id)
		}
	}

	// Explicitly delete superseded or removed wallpaper blobs through the seam.
	s.deleteBlobs(ctx, removedKeys)
	auth.NoteAuditTarget(ctx, "theme_id", updated.ID.String())
	return connect.NewResponse(&managementv1.UpdateThemeResponse{Theme: toProtoTheme(updated)}), nil
}

// DeleteTheme deletes a Tenant Theme, clears Campaign and User references, and
// explicitly removes all associated wallpaper blobs via blob.Delete.
func (s *tenantThemes) DeleteTheme(
	ctx context.Context,
	req *connect.Request[managementv1.DeleteThemeRequest],
) (*connect.Response[managementv1.DeleteThemeResponse], error) {
	if _, guest := auth.Guest(ctx); guest {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New(auth.DenyGuest.Message()))
	}
	tenantID, err := requireTenant(ctx)
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(strings.TrimSpace(req.Msg.GetId()))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid theme id"))
	}

	unlock := s.locks.lock(id)
	defer unlock()

	blobKeys, err := s.store.DeleteTheme(ctx, tenantID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("theme not found"))
	}
	if err != nil {
		return nil, internalErr(s.active.logger(), "DeleteTheme: store delete failed", err, "theme_id", id)
	}

	s.deleteBlobs(ctx, blobKeys)
	auth.NoteAuditTarget(ctx, "theme_id", id.String())
	return connect.NewResponse(&managementv1.DeleteThemeResponse{}), nil
}

// SetCampaignTheme binds a Tenant Theme to the target Campaign or clears it
// when theme_id is empty.
func (s *tenantThemes) SetCampaignTheme(
	ctx context.Context,
	req *connect.Request[managementv1.SetCampaignThemeRequest],
) (*connect.Response[managementv1.SetCampaignThemeResponse], error) {
	if _, guest := auth.Guest(ctx); guest {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New(auth.DenyGuest.Message()))
	}
	tenantID, err := requireTenant(ctx)
	if err != nil {
		return nil, err
	}
	c, err := s.active.campaignFor(ctx, "SetCampaignTheme")
	if err != nil {
		return nil, err
	}

	var themePtr *uuid.UUID
	if raw := strings.TrimSpace(req.Msg.GetThemeId()); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				errors.New("theme_id must be a custom theme UUID or empty to clear"))
		}
		themePtr = &parsed
	}

	updated, err := s.store.SetCampaignTheme(ctx, tenantID, c.ID, themePtr)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("campaign or theme not found"))
	}
	if err != nil {
		return nil, internalErr(s.active.logger(), "SetCampaignTheme: store update failed", err, "campaign_id", c.ID)
	}

	pb := toProtoCampaign(updated)
	if updated.ThemeID.Valid {
		if th, err := s.store.GetTheme(ctx, tenantID, updated.ThemeID.UUID); err == nil {
			pb.Theme = toProtoTheme(th)
		}
	}
	return connect.NewResponse(&managementv1.SetCampaignThemeResponse{Campaign: pb}), nil
}

// SetUserDefaultTheme updates or clears the caller's personal default Theme
// (users.default_theme_id, ADR-0076 §5):
//   - Empty string clears the default (falls back to arcane-dark).
//   - Built-in IDs ("arcane-dark", "arcane-light") are allowed for any
//     authenticated user, including Campaign Guests.
//   - A custom Theme UUID is allowed ONLY when it belongs to the caller's OWN
//     Tenant (never a host Tenant when acting as a Campaign Guest), preventing
//     cross-Tenant IDOR.
func (s *tenantThemes) SetUserDefaultTheme(
	ctx context.Context,
	req *connect.Request[managementv1.SetUserDefaultThemeRequest],
) (*connect.Response[managementv1.SetUserDefaultThemeResponse], error) {
	u, ok := auth.CurrentUser(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}

	raw := strings.TrimSpace(req.Msg.GetThemeId())
	if raw == "" || theme.IsBuiltinID(raw) {
		if err := s.store.SetUserDefaultTheme(ctx, u.ID, raw); err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return nil, connect.NewError(connect.CodeNotFound, errors.New("user not found"))
			}
			return nil, internalErr(s.active.logger(), "SetUserDefaultTheme: save built-in preference failed", err, "user_id", u.ID)
		}
		return connect.NewResponse(&managementv1.SetUserDefaultThemeResponse{DefaultThemeId: raw}), nil
	}

	themeID, err := uuid.Parse(raw)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			errors.New("theme_id must be empty, a built-in theme id (arcane-dark, arcane-light), or a theme UUID"))
	}

	// Resolve the caller's OWN Tenant — never the host Tenant of a Guest Workspace.
	ownTenantID, hasOwn, err := s.resolveOwnTenant(ctx, u)
	if err != nil {
		return nil, internalErr(s.active.logger(), "SetUserDefaultTheme: resolve own tenant failed", err, "user_id", u.ID)
	}
	if !hasOwn {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("theme not found"))
	}

	th, err := s.store.GetTheme(ctx, ownTenantID, themeID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("theme not found"))
	}
	if err != nil {
		return nil, internalErr(s.active.logger(), "SetUserDefaultTheme: load theme failed", err, "theme_id", themeID)
	}

	canonicalID := themeID.String()
	if err := s.store.SetUserDefaultTheme(ctx, u.ID, canonicalID); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("user not found"))
		}
		return nil, internalErr(s.active.logger(), "SetUserDefaultTheme: save custom preference failed", err, "user_id", u.ID)
	}
	return connect.NewResponse(&managementv1.SetUserDefaultThemeResponse{
		DefaultThemeId: canonicalID,
		DefaultTheme:   toProtoTheme(th),
	}), nil
}

// ImportThemePackage imports a portable Theme Package (.json or .zip) into the
// caller's active Tenant library.
func (s *tenantThemes) ImportThemePackage(
	ctx context.Context,
	req *connect.Request[managementv1.ImportThemePackageRequest],
) (*connect.Response[managementv1.ImportThemePackageResponse], error) {
	if _, guest := auth.Guest(ctx); guest {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New(auth.DenyGuest.Message()))
	}
	tenantID, err := requireTenant(ctx)
	if err != nil {
		return nil, err
	}

	pkg, err := theme.ImportPackage(req.Msg.GetFilename(), req.Msg.GetData())
	if err != nil {
		return nil, s.themeValidationErr("ImportThemePackage", err)
	}

	if override := strings.TrimSpace(req.Msg.GetNameOverride()); override != "" {
		pkg.Manifest.Name = override
		pkg.Manifest, err = theme.ValidateManifest(pkg.Manifest)
		if err != nil {
			return nil, s.themeValidationErr("ImportThemePackage", err)
		}
	}

	// Normalize wallpaper src paths to canonical assets/<surface>.<ext>.
	for surface, a := range pkg.Assets {
		spec := pkg.Manifest.Wallpapers[surface]
		spec.Src = "assets/" + surface + "." + a.Ext
		pkg.Manifest.Wallpapers[surface] = spec
	}

	resp, err := s.persistNewTheme(ctx, tenantID, pkg.Manifest, pkg.Assets, "ImportThemePackage")
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&managementv1.ImportThemePackageResponse{Theme: resp.Msg.GetTheme()}), nil
}

// ExportThemePackage exports a Tenant Theme as a standalone .json (color-only)
// or .zip (with wallpaper assets).
func (s *tenantThemes) ExportThemePackage(
	ctx context.Context,
	req *connect.Request[managementv1.ExportThemePackageRequest],
) (*connect.Response[managementv1.ExportThemePackageResponse], error) {
	if _, guest := auth.Guest(ctx); guest {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New(auth.DenyGuest.Message()))
	}
	tenantID, err := requireTenant(ctx)
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(strings.TrimSpace(req.Msg.GetId()))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid theme id"))
	}

	t, err := s.store.GetTheme(ctx, tenantID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("theme not found"))
	}
	if err != nil {
		return nil, internalErr(s.active.logger(), "ExportThemePackage: load theme failed", err, "theme_id", id)
	}

	manifest, err := theme.ParseManifest(t.ManifestJSON)
	if err != nil {
		return nil, internalErr(s.active.logger(), "ExportThemePackage: parse stored manifest failed", err, "theme_id", id)
	}

	var assets map[string]theme.ValidatedAsset
	if len(t.Assets) > 0 {
		if s.blobs == nil {
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("blob storage is not configured"))
		}
		assets = make(map[string]theme.ValidatedAsset, len(t.Assets))
		for _, a := range t.Assets {
			rc, _, gerr := s.blobs.Get(ctx, a.BlobKey)
			if gerr != nil {
				return nil, internalErr(s.active.logger(), "ExportThemePackage: read asset blob failed", gerr, "theme_id", id, "surface", a.Surface)
			}
			raw, rerr := io.ReadAll(rc)
			_ = rc.Close()
			if rerr != nil {
				return nil, internalErr(s.active.logger(), "ExportThemePackage: stream asset blob failed", rerr, "theme_id", id, "surface", a.Surface)
			}
			ext := theme.ExtForContentType(a.ContentType)
			if ext == "" {
				ext = strings.TrimPrefix(strings.ToLower(path.Ext(a.BlobKey)), ".")
			}
			assets[a.Surface] = theme.ValidatedAsset{
				Surface:     a.Surface,
				Ext:         ext,
				ContentType: a.ContentType,
				Data:        raw,
				SHA256:      a.SHA256,
			}
		}
	}

	exported, err := theme.ExportPackage(manifest, assets)
	if err != nil {
		return nil, internalErr(s.active.logger(), "ExportThemePackage: build package failed", err, "theme_id", id)
	}
	return connect.NewResponse(&managementv1.ExportThemePackageResponse{
		Filename:    exported.Filename,
		ContentType: exported.ContentType,
		Data:        exported.Data,
	}), nil
}

func (s *tenantThemes) persistNewTheme(
	ctx context.Context,
	tenantID uuid.UUID,
	manifest theme.Manifest,
	assets map[string]theme.ValidatedAsset,
	op string,
) (*connect.Response[managementv1.CreateThemeResponse], error) {
	if len(assets) > 0 && s.blobs == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("blob storage is not configured"))
	}

	canonManifest, err := manifest.MarshalCanonical()
	if err != nil {
		return nil, s.themeValidationErr(op, err)
	}

	themeID := uuid.New()
	surfaces := make([]string, 0, len(assets))
	for surf := range assets {
		surfaces = append(surfaces, surf)
	}
	sort.Strings(surfaces)

	assetInputs := make([]storage.ThemeAssetInput, 0, len(surfaces))
	writtenKeys := make([]string, 0, len(surfaces))

	for _, surf := range surfaces {
		a := assets[surf]
		key, err := blob.Key(tenantID, "theme", themeID, surf+"."+a.Ext)
		if err != nil {
			s.deleteBlobs(ctx, writtenKeys)
			return nil, internalErr(s.active.logger(), op+": build blob key", err, "theme_id", themeID)
		}
		if err := s.putThemeBlob(ctx, key, a.ContentType, a.Data); err != nil {
			s.deleteBlobs(ctx, writtenKeys)
			return nil, err
		}
		writtenKeys = append(writtenKeys, key)
		assetInputs = append(assetInputs, storage.ThemeAssetInput{
			Surface:     surf,
			BlobKey:     key,
			ContentType: a.ContentType,
			ByteSize:    int64(len(a.Data)),
			SHA256:      a.SHA256,
		})
	}

	created, err := s.store.CreateTheme(ctx, storage.NewTheme{
		ID:           themeID,
		TenantID:     tenantID,
		Name:         manifest.Name,
		Description:  manifest.Description,
		Mode:         manifest.Mode,
		ManifestJSON: canonManifest,
		Assets:       assetInputs,
	})
	if err != nil {
		s.deleteBlobs(ctx, writtenKeys)
		if errors.Is(err, storage.ErrConflict) {
			return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("a theme with that name already exists"))
		}
		return nil, internalErr(s.active.logger(), op+": store create failed", err, "tenant_id", tenantID)
	}

	auth.NoteAuditTarget(ctx, "theme_id", created.ID.String())
	return connect.NewResponse(&managementv1.CreateThemeResponse{Theme: toProtoTheme(created)}), nil
}

func (s *tenantThemes) resolveOwnTenant(ctx context.Context, u storage.User) (uuid.UUID, bool, error) {
	if s.ownTenant != nil {
		id, err := s.ownTenant(ctx, u)
		if errors.Is(err, storage.ErrNotFound) {
			return uuid.Nil, false, nil
		}
		if err != nil {
			return uuid.Nil, false, err
		}
		return id, id != uuid.Nil, nil
	}
	// When no ownTenant resolver is wired (isolated unit tests): a Campaign
	// Guest never owns the context's host Tenant; a non-guest owns TenantID(ctx).
	if _, guest := auth.Guest(ctx); guest {
		return uuid.Nil, false, nil
	}
	id, ok := auth.TenantID(ctx)
	return id, ok, nil
}

func (s *tenantThemes) putThemeBlob(ctx context.Context, key, contentType string, data []byte) error {
	err := s.blobs.Put(ctx, key, contentType, bytes.NewReader(data), int64(len(data)))
	switch {
	case errors.Is(err, blob.ErrTooLarge):
		return connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("wallpaper asset exceeds maximum blob size (%d MiB)", blob.MaxSize>>20))
	case errors.Is(err, limits.ErrLimitReached):
		return limitReachedErr(err)
	case err != nil:
		return internalErr(s.active.logger(), "theme asset: blob put failed", err, "key", key)
	}
	return nil
}

func (s *tenantThemes) deleteBlobs(ctx context.Context, keys []string) {
	if s.blobs == nil || len(keys) == 0 {
		return
	}
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), themeBlobCleanupTimeout)
	defer cancel()
	for _, k := range keys {
		if k == "" {
			continue
		}
		if err := s.blobs.Delete(cleanCtx, k); err != nil {
			s.active.logger().Warn("theme asset: blob delete failed", "key", k, "err", err)
		}
	}
}

func (s *tenantThemes) validateUploadedAssets(op string, uploads []*managementv1.ThemeAssetUpload) (map[string]theme.ValidatedAsset, error) {
	if len(uploads) == 0 {
		return nil, nil
	}
	out := make(map[string]theme.ValidatedAsset, len(uploads))
	for _, up := range uploads {
		surface := strings.ToLower(strings.TrimSpace(up.GetSurface()))
		if !theme.ValidSurface(surface) {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("invalid wallpaper surface %q (allowed: app, session, planning)", up.GetSurface()))
		}
		if _, dup := out[surface]; dup {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("duplicate wallpaper upload for surface %q", surface))
		}
		validated, err := theme.ValidateAsset(surface, up.GetFilename(), up.GetData())
		if err != nil {
			return nil, s.themeValidationErr(op, err)
		}
		out[surface] = validated
	}
	return out, nil
}

func verifyManifestExtMatches(surface, manifestSrc, assetExt string) error {
	srcExt := strings.TrimPrefix(strings.ToLower(path.Ext(manifestSrc)), ".")
	if srcExt == "jpeg" {
		srcExt = "jpg"
	}
	if srcExt != assetExt {
		return connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("wallpapers.%s.src extension (.%s) does not match asset type (.%s)", surface, srcExt, assetExt))
	}
	return nil
}

func (s *tenantThemes) themeValidationErr(op string, err error) error {
	if errors.Is(err, theme.ErrValidation) {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	return internalErr(s.active.logger(), op+": unexpected validation error", err)
}

// toProtoTheme maps a storage.Theme (and its assets) onto its wire message.
func toProtoTheme(t storage.Theme) *managementv1.Theme {
	pb := &managementv1.Theme{
		Id:           t.ID.String(),
		TenantId:     t.TenantID.String(),
		Name:         t.Name,
		Description:  t.Description,
		Mode:         t.Mode,
		ManifestJson: string(t.ManifestJSON),
		CreatedAt:    timestamppb.New(t.CreatedAt),
		UpdatedAt:    timestamppb.New(t.UpdatedAt),
	}
	if len(t.Assets) > 0 {
		pb.Assets = make([]*managementv1.ThemeAsset, 0, len(t.Assets))
		for _, a := range t.Assets {
			pb.Assets = append(pb.Assets, &managementv1.ThemeAsset{
				Surface:     a.Surface,
				ContentType: a.ContentType,
				ByteSize:    a.ByteSize,
				Sha256:      a.SHA256,
				Etag:        blob.ServeETag(a.BlobKey, a.UpdatedAt),
				UpdatedAt:   timestamppb.New(a.UpdatedAt),
			})
		}
	}
	return pb
}

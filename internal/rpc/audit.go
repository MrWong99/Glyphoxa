package rpc

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Audit Trail read defaults and server-side bounds (ADR-0068 amendment).
const (
	defaultAuditWindow   = 30 * 24 * time.Hour
	defaultAuditPageSize = 50
	maxAuditPageSize     = 100
)

// ListAuditEvents returns the deployment-wide GDPR-minimal Audit Trail for
// Platform Admins (ADR-0068 amendment). IP addresses, user agents, and request
// payloads stay strictly SQL-only and are never mapped onto the response.
func (s *AdminServer) ListAuditEvents(
	ctx context.Context,
	req *connect.Request[managementv1.ListAuditEventsRequest],
) (*connect.Response[managementv1.ListAuditEventsResponse], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	msg := req.Msg
	filter, pageSize, err := buildAuditFilter(
		s.now(),
		msg.GetSince(),
		msg.GetUntil(),
		msg.GetCampaignId(),
		msg.GetAction(),
		msg.GetOutcomeCategory(),
		msg.GetActor(),
		msg.GetPageSize(),
		msg.GetPageToken(),
	)
	if err != nil {
		return nil, err
	}
	rows, err := s.store.ListAuditEvents(ctx, filter)
	if err != nil {
		return nil, internalErr(s.log, "admin: list audit events", err)
	}
	events, nextToken := buildAuditPage(rows, pageSize, true)
	return connect.NewResponse(&managementv1.ListAuditEventsResponse{
		Events:        events,
		NextPageToken: nextToken,
	}), nil
}

// ListTenantAuditEvents returns the caller's Tenant-scoped GDPR-minimal Audit
// Trail ("who changed what and when", ADR-0068 amendment). Campaign Guests are
// refused by the Guest Gate and again here; the Tenant ID is always taken from
// the authenticated context and cannot be overridden by the request.
func (s *ProviderServer) ListTenantAuditEvents(
	ctx context.Context,
	req *connect.Request[managementv1.ListTenantAuditEventsRequest],
) (*connect.Response[managementv1.ListTenantAuditEventsResponse], error) {
	if _, guest := auth.Guest(ctx); guest {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("audit trail is not available to campaign guests"))
	}
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	msg := req.Msg
	filter, pageSize, err := buildAuditFilter(
		s.now(),
		msg.GetSince(),
		msg.GetUntil(),
		msg.GetCampaignId(),
		msg.GetAction(),
		msg.GetOutcomeCategory(),
		"",
		msg.GetPageSize(),
		msg.GetPageToken(),
	)
	if err != nil {
		return nil, err
	}
	filter.TenantID = &tenantID
	rows, err := s.store.ListAuditEvents(ctx, filter)
	if err != nil {
		return nil, internalErr(s.log, "ListTenantAuditEvents: list audit events failed", err)
	}
	events, nextToken := buildAuditPage(rows, pageSize, false)
	return connect.NewResponse(&managementv1.ListTenantAuditEventsResponse{
		Events:        events,
		NextPageToken: nextToken,
	}), nil
}

func buildAuditFilter(
	now time.Time,
	sincePB, untilPB *timestamppb.Timestamp,
	campaignIDRaw, actionRaw string,
	outcomeCat managementv1.AuditOutcomeCategory,
	actorRaw string,
	rawPageSize int32,
	pageToken string,
) (storage.AuditFilter, int, error) {
	if rawPageSize < 0 {
		return storage.AuditFilter{}, 0, connect.NewError(connect.CodeInvalidArgument, errors.New("page_size must not be negative"))
	}
	pageSize := int(rawPageSize)
	if pageSize == 0 {
		pageSize = defaultAuditPageSize
	}
	if pageSize > maxAuditPageSize {
		pageSize = maxAuditPageSize
	}

	nowUTC := now.UTC()
	var until time.Time
	if untilPB != nil {
		if err := untilPB.CheckValid(); err != nil {
			return storage.AuditFilter{}, 0, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid until timestamp"))
		}
		until = untilPB.AsTime().UTC()
	}
	var since time.Time
	if sincePB != nil {
		if err := sincePB.CheckValid(); err != nil {
			return storage.AuditFilter{}, 0, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid since timestamp"))
		}
		since = sincePB.AsTime().UTC()
	} else {
		since = nowUTC.Add(-defaultAuditWindow)
		if !until.IsZero() && until.Before(since) {
			since = until.Add(-defaultAuditWindow)
		}
	}
	if !until.IsZero() && until.Before(since) {
		return storage.AuditFilter{}, 0, connect.NewError(connect.CodeInvalidArgument, errors.New("until must not be before since"))
	}

	var campaignID *uuid.UUID
	if trimmed := strings.TrimSpace(campaignIDRaw); trimmed != "" {
		id, err := uuid.Parse(trimmed)
		if err != nil {
			return storage.AuditFilter{}, 0, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid campaign_id"))
		}
		campaignID = &id
	}

	cat, err := outcomeCategoryFromPB(outcomeCat)
	if err != nil {
		return storage.AuditFilter{}, 0, err
	}

	var beforeAt time.Time
	var beforeID int64
	if tok := strings.TrimSpace(pageToken); tok != "" {
		beforeAt, beforeID, err = decodeAuditPageToken(tok)
		if err != nil {
			return storage.AuditFilter{}, 0, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
		}
	}

	return storage.AuditFilter{
		Since:           since,
		Until:           until,
		ActorQuery:      strings.TrimSpace(actorRaw),
		CampaignID:      campaignID,
		ActionQuery:     strings.TrimSpace(actionRaw),
		OutcomeCategory: cat,
		BeforeAt:        beforeAt,
		BeforeID:        beforeID,
		Limit:           pageSize + 1,
	}, pageSize, nil
}

func outcomeCategoryFromPB(c managementv1.AuditOutcomeCategory) (string, error) {
	switch c {
	case managementv1.AuditOutcomeCategory_AUDIT_OUTCOME_CATEGORY_UNSPECIFIED:
		return "", nil
	case managementv1.AuditOutcomeCategory_AUDIT_OUTCOME_CATEGORY_OK:
		return storage.AuditOutcomeCategoryOK, nil
	case managementv1.AuditOutcomeCategory_AUDIT_OUTCOME_CATEGORY_DENIED:
		return storage.AuditOutcomeCategoryDenied, nil
	case managementv1.AuditOutcomeCategory_AUDIT_OUTCOME_CATEGORY_ERROR:
		return storage.AuditOutcomeCategoryError, nil
	default:
		return "", connect.NewError(connect.CodeInvalidArgument, errors.New("invalid outcome_category"))
	}
}

func outcomeCategoryToPB(outcome string) managementv1.AuditOutcomeCategory {
	switch storage.ClassifyAuditOutcome(outcome) {
	case storage.AuditOutcomeCategoryOK:
		return managementv1.AuditOutcomeCategory_AUDIT_OUTCOME_CATEGORY_OK
	case storage.AuditOutcomeCategoryDenied:
		return managementv1.AuditOutcomeCategory_AUDIT_OUTCOME_CATEGORY_DENIED
	default:
		return managementv1.AuditOutcomeCategory_AUDIT_OUTCOME_CATEGORY_ERROR
	}
}

func buildAuditPage(rows []storage.AuditEvent, pageSize int, includeAdminFields bool) ([]*managementv1.AuditEvent, string) {
	var nextToken string
	if len(rows) > pageSize {
		rows = rows[:pageSize]
		last := rows[len(rows)-1]
		nextToken = encodeAuditPageToken(last.At, last.ID)
	}
	events := make([]*managementv1.AuditEvent, 0, len(rows))
	for _, r := range rows {
		events = append(events, auditEventPB(r, includeAdminFields))
	}
	return events, nextToken
}

// auditEventPB projects a storage row onto the GDPR-minimal wire message.
// Client IP, User-Agent, and request payloads are intentionally absent.
func auditEventPB(e storage.AuditEvent, includeAdminFields bool) *managementv1.AuditEvent {
	pb := &managementv1.AuditEvent{
		Id:              e.ID,
		At:              timestamppb.New(e.At.UTC()),
		Source:          e.Source,
		Action:          e.Action,
		Outcome:         e.Outcome,
		OutcomeCategory: outcomeCategoryToPB(e.Outcome),
		ActorName:       e.ActorName,
		Guest:           e.Guest,
		CampaignName:    e.CampaignName,
	}
	if e.CampaignID != nil {
		pb.CampaignId = e.CampaignID.String()
	}
	if len(e.Targets) > 0 {
		pb.Targets = maps.Clone(e.Targets)
	}
	if includeAdminFields {
		pb.ActorDiscordId = e.ActorDiscordID
		if e.TenantID != nil {
			pb.TenantId = e.TenantID.String()
		}
		pb.TenantName = e.TenantName
	}
	return pb
}

func encodeAuditPageToken(at time.Time, id int64) string {
	raw := fmt.Sprintf("%d:%d", at.UTC().UnixMicro(), id)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeAuditPageToken(tok string) (time.Time, int64, error) {
	b, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return time.Time{}, 0, err
	}
	parts := strings.Split(string(b), ":")
	if len(parts) != 2 {
		return time.Time{}, 0, errors.New("malformed cursor")
	}
	us, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return time.Time{}, 0, err
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || id <= 0 {
		return time.Time{}, 0, errors.New("invalid cursor id")
	}
	return time.UnixMicro(us).UTC(), id, nil
}

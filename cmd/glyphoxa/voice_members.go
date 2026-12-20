package main

import (
	"context"
	"fmt"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/presence"
)

// newVoiceMemberLister resolves the request Tenant's voice channel (live session
// first, stored Default Voice Channel as idle fallback) and lists its Discord
// occupants (#279, #489). When no session is live and no Default Voice Channel
// is stored, it returns an empty slice and nil error so ListDiscordVoiceMembers
// does not warn on every poll (#747). A non-empty malformed id still returns an
// error so the RPC logs it at WARN.
func newVoiceMemberLister(
	activeChannel func(tenantID uuid.UUID) (string, bool),
	getDefaultChannel func(ctx context.Context, tenantID uuid.UUID) (string, error),
	listMembers func(ctx context.Context, tenantID uuid.UUID, channelID snowflake.ID) ([]presence.Member, error),
) func(context.Context) ([]presence.Member, error) {
	return func(ctx context.Context) ([]presence.Member, error) {
		tenantID, ok := auth.TenantID(ctx)
		if !ok {
			return nil, fmt.Errorf("resolve voice channel: no tenant in context")
		}
		rawChannel, live := activeChannel(tenantID)
		if !live {
			var err error
			rawChannel, err = getDefaultChannel(ctx, tenantID)
			if err != nil {
				return nil, fmt.Errorf("resolve voice channel: %w", err)
			}
			if rawChannel == "" {
				return nil, nil
			}
		}
		channelID, err := snowflake.Parse(rawChannel)
		if err != nil {
			return nil, fmt.Errorf("parse voice channel id %q: %w", rawChannel, err)
		}
		return listMembers(ctx, tenantID, channelID)
	}
}

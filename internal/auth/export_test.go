package auth

import "context"

// CampaignScopeOf exposes the request's Campaign Scope holder to the external
// tests, which need to tell "no holder" from "ambient holder" (#692).
func CampaignScopeOf(ctx context.Context) *CampaignScope { return campaignScopeOf(ctx) }

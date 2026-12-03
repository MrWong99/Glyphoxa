package auth_test

import (
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
)

// campaignUnscoped lists the CampaignService / SessionService procedures
// whose request carries NO Campaign Scope (#692): Tenant-level reads and
// writes, and the procedures that act on a campaign they name by id.
var campaignUnscoped = map[string]bool{
	"CampaignService.ListCampaigns":           true,
	"CampaignService.CreateCampaign":          true,
	"CampaignService.UpdateCampaign":          true,
	"CampaignService.ListSupportedLanguages":  true,
	"CampaignService.ArchiveCampaign":         true,
	"CampaignService.UnarchiveCampaign":       true,
	"CampaignService.DeleteCampaign":          true,
	"CampaignService.ListDiscordVoiceMembers": true,
	"SessionService.ListSessionVoiceChannels": true,
}

// campaignTarget lists procedures whose existing campaign_id SELECTS a
// campaign (the write target) and never scopes the request.
var campaignTarget = map[string]bool{
	"CampaignService.SetActiveCampaign": true,
}

// TestCampaignScope_ProtoContract walks the two campaign-scoped services:
// every method outside the literal lists above carries a singular string
// campaign_id on its request, and every listed name still exists. The
// interceptor reads the field through a type-asserted getter, which is silent
// when a message lacks it; this test is the guard.
func TestCampaignScope_ProtoContract(t *testing.T) {
	t.Parallel()
	services := managementv1.File_glyphoxa_management_v1_management_proto.Services()
	seen := map[string]bool{}
	for _, name := range []protoreflect.Name{"CampaignService", "SessionService"} {
		svc := services.ByName(name)
		if svc == nil {
			t.Fatalf("service %s not found", name)
		}
		methods := svc.Methods()
		for j := 0; j < methods.Len(); j++ {
			m := methods.Get(j)
			key := string(name) + "." + string(m.Name())
			seen[key] = true
			f := m.Input().Fields().ByName("campaign_id")
			if campaignUnscoped[key] {
				if f != nil {
					t.Errorf("%s is listed unscoped but its request has campaign_id", key)
				}
				continue
			}
			if f == nil || f.Kind() != protoreflect.StringKind || f.Cardinality() == protoreflect.Repeated {
				t.Errorf("%s request lacks a singular string campaign_id (add it, or list the procedure as unscoped)", key)
			}
		}
	}
	for _, list := range []map[string]bool{campaignUnscoped, campaignTarget} {
		for key := range list {
			if !seen[key] {
				t.Errorf("list names %s, which is not a CampaignService/SessionService procedure", key)
			}
		}
	}
}

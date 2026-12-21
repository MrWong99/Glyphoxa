package auth_test

import (
	"os"
	"strings"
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
	"CampaignService.ListThemes":              true,
	"CampaignService.GetTheme":                true,
	"CampaignService.CreateTheme":             true,
	"CampaignService.UpdateTheme":             true,
	"CampaignService.DeleteTheme":             true,
	"CampaignService.SetUserDefaultTheme":     true,
	"CampaignService.ImportThemePackage":      true,
	"CampaignService.ExportThemePackage":      true,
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

// staleScopeClaims are phrases from before #692 that told a client it could
// never name the Campaign. A request message carrying a Campaign Scope must
// not still say so.
var staleScopeClaims = []string{"never supplies a campaign", "client-supplied", "never a client", "resolved server-side"}

// TestCampaignScope_RequestCommentsNameTheScope reads the proto source: the
// transcript search and session list requests (#692 S1 review) document the
// Campaign Scope instead of the old "resolved server-side, never by the client"
// claim, which their campaign_id field now contradicts.
func TestCampaignScope_RequestCommentsNameTheScope(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("../../proto/glyphoxa/management/v1/management.proto")
	if err != nil {
		t.Fatalf("read proto: %v", err)
	}
	for _, msg := range []string{"ListSessionsRequest", "SearchTranscriptLinesRequest", "SearchTranscriptsRequest"} {
		comment := leadingComment(t, string(src), msg)
		for _, stale := range staleScopeClaims {
			if strings.Contains(comment, stale) {
				t.Errorf("%s comment still says %q: %s", msg, stale, comment)
			}
		}
		if !strings.Contains(comment, "Campaign Scope") {
			t.Errorf("%s comment does not name the Campaign Scope: %s", msg, comment)
		}
	}
}

// leadingComment returns the // lines directly above "message <name> {".
func leadingComment(t *testing.T, src, name string) string {
	t.Helper()
	lines := strings.Split(src, "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) != "message "+name+" {" {
			continue
		}
		var out []string
		for j := i - 1; j >= 0 && strings.HasPrefix(strings.TrimSpace(lines[j]), "//"); j-- {
			out = append([]string{strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[j]), "//"))}, out...)
		}
		return strings.Join(out, " ")
	}
	t.Fatalf("message %s not found", name)
	return ""
}

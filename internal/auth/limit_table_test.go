package auth_test

// The Rate Limit Class table (ADR-0069). Like the guest gate, it fails closed:
// every procedure that is not NO_SIDE_EFFECTS must be classified on purpose,
// and an unclassified one is treated as paid (the tightest class) at runtime.

import (
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/descriptorpb"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/limits"
)

// managementIdempotency maps every management procedure to its declared
// idempotency level, straight from the generated descriptor.
func managementIdempotency(t *testing.T) map[string]descriptorpb.MethodOptions_IdempotencyLevel {
	t.Helper()
	out := map[string]descriptorpb.MethodOptions_IdempotencyLevel{}
	services := managementv1.File_glyphoxa_management_v1_management_proto.Services()
	for i := 0; i < services.Len(); i++ {
		svc := services.Get(i)
		methods := svc.Methods()
		for j := 0; j < methods.Len(); j++ {
			m := methods.Get(j)
			var level descriptorpb.MethodOptions_IdempotencyLevel
			if opts, ok := m.Options().(*descriptorpb.MethodOptions); ok {
				level = opts.GetIdempotencyLevel()
			}
			out["/"+string(svc.FullName())+"/"+string(m.Name())] = level
		}
	}
	if len(out) < 100 {
		t.Fatalf("descriptor walk found only %d procedures — the walk is broken", len(out))
	}
	return out
}

func TestLimitTable_EveryMutationIsClassified(t *testing.T) {
	t.Parallel()
	table := auth.ProcedureLimits()
	var missing []string
	for proc, level := range managementIdempotency(t) {
		if level == descriptorpb.MethodOptions_NO_SIDE_EFFECTS {
			continue
		}
		if _, ok := table[proc]; !ok {
			missing = append(missing, proc)
		}
	}
	slices.Sort(missing)
	for _, proc := range missing {
		t.Errorf("%s changes state but has no Rate Limit Class. Add it to procedureLimits "+
			"(internal/auth/limit_table.go); until then it is limited as paid, the tightest class.", proc)
	}
}

func TestLimitTable_NoStaleEntries(t *testing.T) {
	t.Parallel()
	real := managementIdempotency(t)
	for proc, pl := range auth.ProcedureLimits() {
		if _, ok := real[proc]; !ok {
			t.Errorf("limit table names %s, which is not a management procedure", proc)
		}
		if pl.Class == 0 {
			t.Errorf("%s is listed without a class", proc)
		}
	}
}

// wantByClass restates the non-write classes as literals: moving a procedure
// into or out of these must change this test too.
var wantByClass = map[limits.Class][]string{
	limits.ClassPaid: {
		"/glyphoxa.management.v1.CampaignService/GenerateKnowledge",
		"/glyphoxa.management.v1.CampaignService/GenerateMapImage",
		"/glyphoxa.management.v1.CampaignService/GenerateNodePortrait",
		"/glyphoxa.management.v1.CampaignService/GeneratePersona",
		"/glyphoxa.management.v1.CampaignService/GenerateTheme",
		"/glyphoxa.management.v1.CampaignService/SuggestMapPins",
		"/glyphoxa.management.v1.ChatService/AppAssistantExchange",
		"/glyphoxa.management.v1.ChatService/PlanningExchange",
		"/glyphoxa.management.v1.ChatService/StartPlanningCall",
		"/glyphoxa.management.v1.SessionService/GenerateRecap",
		"/glyphoxa.management.v1.SessionService/PromoteHighlight",
		"/glyphoxa.management.v1.SessionService/RetryHighlightImage",
		"/glyphoxa.management.v1.SessionService/SetHighlightSound",
		"/glyphoxa.management.v1.VoiceService/PreviewVoice",
		"/glyphoxa.management.v1.VoiceService/ReadAloud",
		"/glyphoxa.management.v1.VoiceService/TranscribeAudio",
	},
	limits.ClassHeavy: {
		"/glyphoxa.management.v1.AdminService/EraseTenant",
		"/glyphoxa.management.v1.AuthService/DeleteTenant",
		"/glyphoxa.management.v1.CampaignService/CreateMap",
		"/glyphoxa.management.v1.CampaignService/ReplaceMapImage",
		"/glyphoxa.management.v1.CampaignService/SetNodePortrait",
		"/glyphoxa.management.v1.SessionService/PostRecap",
		"/glyphoxa.management.v1.SessionService/ShareHighlight",
		"/glyphoxa.management.v1.SessionService/SpeakRecap",
	},
	limits.ClassSearch: {
		"/glyphoxa.management.v1.CampaignService/FindDuplicateEntries",
		"/glyphoxa.management.v1.CampaignService/ListSimilarKnowledge",
		"/glyphoxa.management.v1.CampaignService/SearchNodes",
		"/glyphoxa.management.v1.SessionService/SearchHighlights",
		"/glyphoxa.management.v1.SessionService/SearchTranscriptLines",
		"/glyphoxa.management.v1.SessionService/SearchTranscripts",
	},
	// Theme Package import is the Connect procedure in ClassImport (ADR-0076 §6).
	limits.ClassImport: {
		"/glyphoxa.management.v1.CampaignService/ImportThemePackage",
	},
	// No row is a plain read: a read is NO_SIDE_EFFECTS and LimitFor classes
	// it read without a row (GetActiveCampaign, #752).
	limits.ClassRead: nil,
}

func TestLimitTable_Pinned(t *testing.T) {
	t.Parallel()
	got := map[limits.Class][]string{}
	for proc, pl := range auth.ProcedureLimits() {
		got[pl.Class] = append(got[pl.Class], proc)
	}
	for class, want := range wantByClass {
		g := got[class]
		slices.Sort(g)
		if !slices.Equal(g, want) {
			t.Errorf("class %s: got %v, want %v", class, g, want)
		}
	}
}

func TestLimitFor_UnlistedFallsClosed(t *testing.T) {
	t.Parallel()
	if got := auth.LimitFor("/x.Y/Unknown", connect.IdempotencyUnknown).Class; got != limits.ClassPaid {
		t.Errorf("unlisted mutation: class %s, want paid", got)
	}
	if got := auth.LimitFor("/x.Y/Unknown", connect.IdempotencyIdempotent).Class; got != limits.ClassPaid {
		t.Errorf("unlisted idempotent mutation: class %s, want paid", got)
	}
	if got := auth.LimitFor("/x.Y/Unknown", connect.IdempotencyNoSideEffects).Class; got != limits.ClassRead {
		t.Errorf("unlisted read: class %s, want read", got)
	}
	if got := auth.LimitFor("/glyphoxa.management.v1.CampaignService/GetActiveCampaign", connect.IdempotencyNoSideEffects).Class; got != limits.ClassRead {
		t.Errorf("GetActiveCampaign: class %s, want read", got)
	}
	if got := auth.LimitFor("/glyphoxa.management.v1.CampaignService/SearchNodes", connect.IdempotencyNoSideEffects).Class; got != limits.ClassSearch {
		t.Errorf("listed read: class %s, want search", got)
	}
	if got := auth.LimitFor("/glyphoxa.management.v1.CampaignService/UpdateNode", connect.IdempotencyUnknown).Class; got != limits.ClassWrite {
		t.Errorf("UpdateNode: class %s, want write", got)
	}
	if got := auth.LimitFor("/glyphoxa.management.v1.CampaignService/ListAgentMemory", connect.IdempotencyNoSideEffects).Class; got != limits.ClassRead {
		t.Errorf("ListAgentMemory: class %s, want read", got)
	}
	if got := auth.LimitFor("/glyphoxa.management.v1.CampaignService/DetachAgentMemory", connect.IdempotencyUnknown).Class; got != limits.ClassWrite {
		t.Errorf("DetachAgentMemory: class %s, want write", got)
	}
	if got := auth.LimitFor("/glyphoxa.management.v1.SessionService/ForgetSessionMemory", connect.IdempotencyUnknown).Class; got != limits.ClassWrite {
		t.Errorf("ForgetSessionMemory: class %s, want write", got)
	}
	if got := auth.LimitFor("/glyphoxa.management.v1.SessionService/StartRecording", connect.IdempotencyUnknown).Class; got != limits.ClassWrite {
		t.Errorf("StartRecording: class %s, want write", got)
	}
	if got := auth.LimitFor("/glyphoxa.management.v1.SessionService/StopRecording", connect.IdempotencyUnknown).Class; got != limits.ClassWrite {
		t.Errorf("StopRecording: class %s, want write", got)
	}
	if got := auth.LimitFor("/glyphoxa.management.v1.SessionService/ListRecordings", connect.IdempotencyNoSideEffects).Class; got != limits.ClassRead {
		t.Errorf("ListRecordings: class %s, want read", got)
	}
	if got := auth.LimitFor("/glyphoxa.management.v1.SessionService/DeleteRecording", connect.IdempotencyUnknown).Class; got != limits.ClassWrite {
		t.Errorf("DeleteRecording: class %s, want write", got)
	}
}

// wantQuota pins the Plan Limit half of the table (ADR-0069 S3): moving a
// procedure into or out of a quota must change this test too.
var wantQuota = map[string][]limits.Resource{
	"/glyphoxa.management.v1.CampaignService/CreateCampaign":           {limits.MaxCampaigns},
	"/glyphoxa.management.v1.CampaignService/CreateAgent":              {limits.MaxAgents, limits.MaxNodes},
	"/glyphoxa.management.v1.CampaignService/CreateNode":               {limits.MaxNodes, limits.MaxTextBytes},
	"/glyphoxa.management.v1.CampaignService/UpdateNode":               {limits.MaxTextBytes},
	"/glyphoxa.management.v1.CampaignService/ApplyGeneratedKnowledge":  {limits.MaxNodes, limits.MaxEdges, limits.MaxTextBytes},
	"/glyphoxa.management.v1.CampaignService/CreateCharacter":          {limits.MaxCharacters, limits.MaxNodes},
	"/glyphoxa.management.v1.CampaignService/CreateEdge":               {limits.MaxEdges},
	"/glyphoxa.management.v1.CampaignService/CreatePin":                {limits.MaxPins},
	"/glyphoxa.management.v1.CampaignService/CreateBoard":              {limits.MaxBoards},
	"/glyphoxa.management.v1.CampaignService/CreateMap":                {limits.MaxMaps, limits.MaxBlobBytes},
	"/glyphoxa.management.v1.CampaignService/ReplaceMapImage":          {limits.MaxBlobBytes},
	"/glyphoxa.management.v1.CampaignService/SetNodePortrait":          {limits.MaxBlobBytes},
	"/glyphoxa.management.v1.CampaignService/GenerateNodePortrait":     {limits.MaxBlobBytes},
	"/glyphoxa.management.v1.CampaignService/GenerateMapImage":         {limits.MaxBlobBytes},
	"/glyphoxa.management.v1.ChatService/CreatePlanningThread":         {limits.MaxPlanningThreads},
	"/glyphoxa.management.v1.ChatService/PlanningExchange":             {limits.MaxTextBytes},
	"/glyphoxa.management.v1.ChatService/StartPlanningCall":            {limits.MaxTextBytes},
	"/glyphoxa.management.v1.CampaignService/AddCampaignGuest":         {limits.MaxGuests},
	"/glyphoxa.management.v1.CampaignService/CreateCampaignInvitation": {limits.MaxGuests},
	"/glyphoxa.management.v1.CampaignService/CreateTheme":              {limits.MaxThemes, limits.MaxBlobBytes},
	"/glyphoxa.management.v1.CampaignService/UpdateTheme":              {limits.MaxBlobBytes},
	"/glyphoxa.management.v1.CampaignService/ImportThemePackage":       {limits.MaxThemes, limits.MaxBlobBytes},
}

// quotaExempt lists the creating procedures that count against no Plan
// Limit, each with its reason.
var quotaExempt = map[string]string{
	"/glyphoxa.management.v1.AdminService/CreateAccessInvitation":     "Platform Admin only; founds Tenants, bounded by the Signup Throttle",
	"/glyphoxa.management.v1.CampaignService/CreateScene":             "capped per Campaign in storage (MaxScenesPerCampaign, ADR-0072), so max_campaigns bounds it",
	"/glyphoxa.management.v1.CampaignService/CreateMachineToken":      "GM-only bridge access credential (ADR-0016 amendment, #729); rate-limited per tenant (ClassWrite) and not a campaign content quota",
	"/glyphoxa.management.v1.CampaignService/CreateBridgePairingCode": "GM-only 10-minute single-use VTT pairing code (ADR-0016 amendment, #729); rate-limited per tenant (ClassWrite) and auto-expiring",
}

func TestQuotaTable_Pinned(t *testing.T) {
	t.Parallel()
	table := auth.ProcedureLimits()
	for proc, want := range wantQuota {
		got := table[proc].Quota
		if !slices.Equal(got, want) {
			t.Errorf("%s quota = %v, want %v", proc, got, want)
		}
	}
	for proc, pl := range table {
		if _, ok := wantQuota[proc]; !ok && len(pl.Quota) > 0 {
			t.Errorf("%s has quota %v not pinned here", proc, pl.Quota)
		}
	}
}

func TestQuotaTable_EveryCreateIsQuotaListedOrExempt(t *testing.T) {
	t.Parallel()
	table := auth.ProcedureLimits()
	for proc := range managementIdempotency(t) {
		name := proc[strings.LastIndex(proc, "/")+1:]
		if !strings.HasPrefix(name, "Create") && !strings.HasPrefix(name, "Add") {
			continue
		}
		if len(table[proc].Quota) == 0 && quotaExempt[proc] == "" {
			t.Errorf("%s creates rows but counts against no Plan Limit: add a Quota to its row "+
				"(internal/auth/limit_table.go) or list it in quotaExempt with a reason", proc)
		}
	}
}

func TestQuotaTable_CountsDraftsAndInvitations(t *testing.T) {
	t.Parallel()
	table := auth.ProcedureLimits()
	apply := table["/glyphoxa.management.v1.CampaignService/ApplyGeneratedKnowledge"].Count(
		&managementv1.ApplyGeneratedKnowledgeRequest{
			Nodes: []*managementv1.DraftNode{{}, {}, {}},
			Edges: []*managementv1.DraftEdge{{}, {}},
		})
	if apply.Nodes != 3 || apply.Edges != 2 {
		t.Errorf("ApplyGeneratedKnowledge counts %+v, want 3 nodes, 2 edges", apply)
	}
	inv := table["/glyphoxa.management.v1.CampaignService/CreateCampaignInvitation"].Count(&managementv1.CreateCampaignInvitationRequest{})
	if inv != (limits.Usage{Invitations: 1}) {
		t.Errorf("CreateCampaignInvitation counts %+v, want one invitation", inv)
	}
	// Theme quota counters request max_blob_bytes headroom ONLY when wallpaper
	// uploads / zip packages are present, never on color-only writes or removals.
	if got := table["/glyphoxa.management.v1.CampaignService/CreateTheme"].Count(&managementv1.CreateThemeRequest{}); got != (limits.Usage{Themes: 1}) {
		t.Errorf("color-only CreateTheme counts %+v, want {Themes:1}", got)
	}
	if got := table["/glyphoxa.management.v1.CampaignService/CreateTheme"].Count(&managementv1.CreateThemeRequest{Assets: []*managementv1.ThemeAssetUpload{{}}}); got != (limits.Usage{Themes: 1, BlobBytes: 1}) {
		t.Errorf("asset CreateTheme counts %+v, want {Themes:1, BlobBytes:1}", got)
	}
	if got := table["/glyphoxa.management.v1.CampaignService/UpdateTheme"].Count(&managementv1.UpdateThemeRequest{RemoveSurfaces: []string{"app"}}); got != (limits.Usage{}) {
		t.Errorf("remove-only UpdateTheme counts %+v, want zero", got)
	}
	if got := table["/glyphoxa.management.v1.CampaignService/UpdateTheme"].Count(&managementv1.UpdateThemeRequest{Assets: []*managementv1.ThemeAssetUpload{{}}}); got != (limits.Usage{BlobBytes: 1}) {
		t.Errorf("asset UpdateTheme counts %+v, want {BlobBytes:1}", got)
	}
	if got := table["/glyphoxa.management.v1.CampaignService/ImportThemePackage"].Count(&managementv1.ImportThemePackageRequest{Filename: "t.json", Data: []byte(`{}`)}); got != (limits.Usage{Themes: 1}) {
		t.Errorf("json ImportThemePackage counts %+v, want {Themes:1}", got)
	}
	if got := table["/glyphoxa.management.v1.CampaignService/ImportThemePackage"].Count(&managementv1.ImportThemePackageRequest{Filename: "t.zip", Data: []byte("PK\x03\x04")}); got != (limits.Usage{Themes: 1, BlobBytes: 1}) {
		t.Errorf("zip ImportThemePackage counts %+v, want {Themes:1, BlobBytes:1}", got)
	}
}

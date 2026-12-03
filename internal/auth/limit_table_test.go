package auth_test

// The Rate Limit Class table (ADR-0069). Like the guest gate, it fails closed:
// every procedure that is not NO_SIDE_EFFECTS must be classified on purpose,
// and an unclassified one is treated as paid (the tightest class) at runtime.

import (
	"sort"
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
	sort.Strings(missing)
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
		"/glyphoxa.management.v1.CampaignService/SuggestMapPins",
		"/glyphoxa.management.v1.ChatService/PlanningExchange",
		"/glyphoxa.management.v1.SessionService/GenerateRecap",
		"/glyphoxa.management.v1.SessionService/PromoteHighlight",
		"/glyphoxa.management.v1.SessionService/SetHighlightSound",
		"/glyphoxa.management.v1.VoiceService/PreviewVoice",
	},
	limits.ClassHeavy: {
		"/glyphoxa.management.v1.CampaignService/CreateMap",
		"/glyphoxa.management.v1.CampaignService/ReplaceMapImage",
		"/glyphoxa.management.v1.CampaignService/SetNodePortrait",
		"/glyphoxa.management.v1.SessionService/ShareHighlight",
	},
	limits.ClassSearch: {
		"/glyphoxa.management.v1.CampaignService/FindDuplicateEntries",
		"/glyphoxa.management.v1.CampaignService/ListSimilarKnowledge",
		"/glyphoxa.management.v1.CampaignService/SearchNodes",
		"/glyphoxa.management.v1.SessionService/SearchHighlights",
		"/glyphoxa.management.v1.SessionService/SearchTranscriptLines",
		"/glyphoxa.management.v1.SessionService/SearchTranscripts",
	},
	// Import is for the two import mounts only, never a Connect procedure.
	limits.ClassImport: nil,
	// GetActiveCampaign is an unmarked read (audit.go unmarkedReads).
	limits.ClassRead: {
		"/glyphoxa.management.v1.CampaignService/GetActiveCampaign",
	},
}

func TestLimitTable_Pinned(t *testing.T) {
	t.Parallel()
	got := map[limits.Class][]string{}
	for proc, pl := range auth.ProcedureLimits() {
		got[pl.Class] = append(got[pl.Class], proc)
	}
	for class, want := range wantByClass {
		g := got[class]
		sort.Strings(g)
		if len(g) != len(want) {
			t.Errorf("class %s: got %v, want %v", class, g, want)
			continue
		}
		for i := range g {
			if g[i] != want[i] {
				t.Errorf("class %s: got %v, want %v", class, g, want)
				break
			}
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
	if got := auth.LimitFor("/glyphoxa.management.v1.CampaignService/SearchNodes", connect.IdempotencyNoSideEffects).Class; got != limits.ClassSearch {
		t.Errorf("listed read: class %s, want search", got)
	}
	if got := auth.LimitFor("/glyphoxa.management.v1.CampaignService/UpdateNode", connect.IdempotencyUnknown).Class; got != limits.ClassWrite {
		t.Errorf("UpdateNode: class %s, want write", got)
	}
}

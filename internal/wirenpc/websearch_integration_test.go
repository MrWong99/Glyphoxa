//go:build integration

// The DB half of the ADR-0071 Butler-only guarantee, against a real Postgres
// (testcontainers). Tag-isolated behind `integration` (ADR-0033); the container
// harness (startDB, testCipher) lives in agentspec_test.go, the seed in
// credentials_integration_test.go and the cycle seam in
// run_sessionconfig_test.go.
package wirenpc

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// TestRunFromDB_NarrowsWebSearchGrantsAtSessionStart drives the PRODUCTION entry
// point up to its first connect-and-serve cycle and reads the roster that cycle
// is handed. It pins the ADR-0071 (amended 2026-12-26) session-start promises:
//
//   - Offered with a backend: both the Butler (default-on) and an opted-in
//     Character NPC keep their web_search grants when Config.WebSearchAvailable
//     says a search could run for the Tenant.
//   - Offered only with a backend: when no backend resolves (or web search is
//     unwired), nobody receives web_search.
//
// scopeGrants has its own unit tests, and they would stay green if RunFromDB
// stopped calling it. This test would not.
func TestRunFromDB_NarrowsWebSearchGrantsAtSessionStart(t *testing.T) {
	pool := startDB(t)
	st := storage.New(pool)
	cipher := testCipher(t)
	tenantID, campaignID, _ := seedRealKeyNPC(t, t.Context(), st, cipher)

	// The Butler holds web_search by default (migration 00067). Plant the same
	// grant on the Character NPC, as a stale row would.
	agents, err := st.ListAgents(t.Context(), campaignID)
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	var planted bool
	for _, a := range agents {
		if a.Role != storage.AgentRoleCharacter {
			continue
		}
		if _, err := st.CreateToolGrant(t.Context(), storage.NewToolGrant{AgentID: a.ID, ToolName: tool.WebSearchName}); err != nil {
			t.Fatalf("plant web_search on %s: %v", a.Name, err)
		}
		planted = true
	}
	if !planted {
		t.Fatal("the seed has no Character NPC to plant a grant on")
	}

	// searchers runs RunFromDB with the given availability and returns, by role,
	// whether each loaded Agent was handed the web_search grant.
	searchers := func(t *testing.T, available func(context.Context, uuid.UUID) bool) map[string]bool {
		t.Helper()
		ctx, served := captureFirstCycle(t)
		err := RunFromDB(ctx, Config{CampaignID: campaignID, Guild: "1", Channel: "2", WebSearchAvailable: available}, pool, cipher)
		if err != nil {
			t.Fatalf("RunFromDB: %v", err)
		}
		cfg, ok := served()
		if !ok {
			t.Fatal("RunFromDB never reached a connect-and-serve cycle")
		}
		got := map[string]bool{}
		for _, spec := range cfg.npcs {
			// The key is spelled out, not taken from spec.role: a missing key
			// would read as "no grant" and pass the Character check for free.
			role := "character"
			if spec.role == string(storage.AgentRoleButler) {
				role = "butler"
			}
			if _, dup := got[role]; dup {
				t.Fatalf("two loaded Agents of role %q; the seed has one of each", role)
			}
			got[role] = slices.ContainsFunc(spec.grants, func(g tool.Grant) bool { return g.ToolName == tool.WebSearchName })
		}
		if _, ok := got["butler"]; !ok || len(got) != 2 {
			t.Fatalf("loaded roles = %v, want a butler and a character", got)
		}
		return got
	}

	t.Run("backend resolves: both Butler and opted-in Character NPC search", func(t *testing.T) {
		var asked []uuid.UUID
		got := searchers(t, func(_ context.Context, id uuid.UUID) bool {
			asked = append(asked, id)
			return true
		})
		if !got["butler"] {
			t.Error("the Butler lost its web_search grant although a backend resolves")
		}
		if !got["character"] {
			t.Error("an opted-in Character NPC lost its web_search grant although a backend resolves")
		}
		if len(asked) != 1 || asked[0] != tenantID {
			t.Errorf("availability asked for %v, want once for the Campaign's Tenant %s", asked, tenantID)
		}
	})

	t.Run("no backend for the Tenant: nobody searches", func(t *testing.T) {
		got := searchers(t, func(context.Context, uuid.UUID) bool { return false })
		if got["butler"] || got["character"] {
			t.Errorf("web_search handed out with no backend: %v", got)
		}
	})

	t.Run("web search not wired: nobody searches", func(t *testing.T) {
		got := searchers(t, nil)
		if got["butler"] || got["character"] {
			t.Errorf("web_search handed out with web search off for the deployment: %v", got)
		}
	})
}

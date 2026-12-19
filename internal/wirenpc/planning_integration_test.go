//go:build integration

// The DB half of a Planning Call (ADR-0074), against a real Postgres
// (testcontainers). Tag-isolated behind `integration` (ADR-0033); the container
// harness (startDB, testCipher) lives in agentspec_test.go, the seed in
// credentials_integration_test.go and the cycle seam in
// run_sessionconfig_test.go.
package wirenpc

import (
	"slices"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestRunPlanningFromDB_LoadsTheButlerAloneAndTheSpeechKeys drives the
// PRODUCTION entry point up to its first connect-and-serve cycle and reads
// what that cycle is handed: the Campaign's auto-created, voiceless Butler as
// the whole roster — no longer Address-Only, with the default voice — the
// saved TTS and STT keys decrypted, no voice-LLM key at all although the Tenant
// has one saved, and the Campaign's names for the recognizer.
func TestRunPlanningFromDB_LoadsTheButlerAloneAndTheSpeechKeys(t *testing.T) {
	pool := startDB(t)
	st := storage.New(pool)
	cipher := testCipher(t)
	_, campaignID, want := seedRealKeyNPC(t, t.Context(), st, cipher)
	if _, err := st.CreateCharacter(t.Context(), storage.NewCharacter{
		CampaignID:    campaignID,
		Name:          "Artusas",
		DiscordUserID: "100000000000000001",
	}); err != nil {
		t.Fatalf("CreateCharacter: %v", err)
	}

	ctx, served := captureFirstCycle(t)
	err := RunPlanningFromDB(ctx, Config{CampaignID: campaignID, Guild: "1", Channel: "2", STTKeyterms: true, GMSpeaker: anyone},
		pool, cipher, PlanningCall{Engine: silentEngine{}, OpenToAll: true})
	if err != nil {
		t.Fatalf("RunPlanningFromDB: %v", err)
	}
	cfg, ok := served()
	if !ok {
		t.Fatal("RunPlanningFromDB never reached a connect-and-serve cycle")
	}

	if len(cfg.npcs) != 1 {
		t.Fatalf("the cycle's roster = %d Agents, want the Butler alone", len(cfg.npcs))
	}
	butler := cfg.npcs[0]
	if butler.role != string(storage.AgentRoleButler) || butler.addressOnly {
		t.Errorf("the roster's Agent = {role %q, addressOnly %v}, want a Butler that is not Address-Only", butler.role, butler.addressOnly)
	}
	if butler.voice.VoiceID != elevenGeorgeVoiceID || butler.voice.Language != "en" {
		t.Errorf("the voiceless Butler's voice = %+v, want the default voice in the Campaign Language", butler.voice)
	}
	if cfg.keys.tts != want.tts || cfg.keys.stt != want.stt {
		t.Errorf("speech keys = {tts %q, stt %q}, want the Tenant's saved keys decrypted", cfg.keys.tts, cfg.keys.stt)
	}
	if cfg.keys.llm != "" {
		t.Errorf("the call resolved a voice-LLM key (%q); it has no voice LLM", cfg.keys.llm)
	}
	for _, name := range []string{butler.name, "Bart", "Artusas"} {
		if !slices.Contains(cfg.sttHints.terms, name) {
			t.Errorf("keyterms %q lack %q", cfg.sttHints.terms, name)
		}
	}
	if cfg.planning == nil || !cfg.planning.call.OpenToAll {
		t.Errorf("the call was not threaded onto the cycle's Config: %+v", cfg.planning)
	}
}

// TestRunPlanningFromDB_NeedsNoCharacterNPC: a Voice Session refuses a Campaign
// with no Character NPC. A Planning Call is how such a Campaign gets prepared,
// so it starts.
func TestRunPlanningFromDB_NeedsNoCharacterNPC(t *testing.T) {
	pool := startDB(t)
	st := storage.New(pool)
	cipher := testCipher(t)
	tenantID, _, _ := seedRealKeyNPC(t, t.Context(), st, cipher)
	empty, err := st.CreateCampaign(t.Context(), storage.NewCampaign{TenantID: tenantID, Name: "Unprepared", System: "dnd5e", Language: "de"})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}

	ctx, served := captureFirstCycle(t)
	err = RunPlanningFromDB(ctx, Config{CampaignID: empty, Guild: "1", Channel: "2", GMSpeaker: anyone},
		pool, cipher, PlanningCall{Engine: silentEngine{}})
	if err != nil {
		t.Fatalf("RunPlanningFromDB on a Campaign with no Character NPC: %v", err)
	}
	cfg, ok := served()
	if !ok {
		t.Fatal("RunPlanningFromDB never reached a connect-and-serve cycle")
	}
	if len(cfg.npcs) != 1 || cfg.npcs[0].voice.Language != "de" {
		t.Errorf("roster = %+v, want the Butler alone with the default voice in German", cfg.npcs)
	}
}

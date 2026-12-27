package tool

// BuiltinRegistry returns a Registry holding every built-in Tool (ADR-0028):
// `dice`, plus the two read-only knowledge Tools `transcript_search` and
// `kg_query` (#296). It is the single source of truth for "which Tools exist" —
// the live voice loop (wirenpc), the benchmark rig, and the grant editor RPC
// (#117) all build from it, so the Tools an operator can toggle on the Campaign
// screen are exactly the Tools a Voice Session can actually run. When a new
// built-in lands it is registered here once and appears everywhere.
//
// The catalog is mode-independent but not role-independent: a Butler-only Tool
// ([IsButlerOnly], the 16 GM-only read, management, and live-session Tools,
// ADR-0028 amendment 2026-12-27) is registered here like any other, and the
// grant editor, the bundle import and the session hydration each filter it out
// for every Agent that is not the Butler.
//
// deps injects the knowledge Tools' read sources (S1). A nil source leaves the
// Tool REGISTERED — the grant editor's catalog is identical in every mode — but
// its Execute reports it is unavailable, so a mode with no live retrieval (the
// standalone bench, the grant-editor RPC) still lists the full Tool set without
// panicking. dice is registered with a non-deterministic production roller; tests
// that need a pinned roll construct their own Registry with [NewDiceWithRand].
func BuiltinRegistry(deps Deps) *Registry {
	r := NewRegistry()
	r.MustRegister(NewDice())
	r.MustRegister(NewTranscriptSearch(deps.Transcripts))
	r.MustRegister(NewKGQuery(deps.KG))
	r.MustRegister(NewRememberKnowledge(deps.KGW))
	r.MustRegister(NewRecap(deps.Recap))
	// The spatial reads (#539, ADR-0060). Read-only and grant-scoped, so they run
	// inline and cost nothing when unused — the alternative was widening every NPC
	// prompt, which would silently evict world knowledge from the capped fact block.
	r.MustRegister(NewLocateEntity(deps.Spatial))
	r.MustRegister(NewWhatsNearby(deps.Spatial))
	// The Butler's web search (ADR-0071). Registered in every mode; offered only
	// to a Butler whose Tenant has a Search Backend (wirenpc scopeGrants).
	r.MustRegister(NewWebSearch(deps.WebSearch))
	// Unified Glyphoxa self-knowledge, read, management, and live-session tools
	// (ADR-0028 amendment 2026-12-27). Destructive delete_* tools are never
	// registered on the voice surface.
	registerGlyphoxaTools(r, deps.GlyphoxaTools)
	return r
}

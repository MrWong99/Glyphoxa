// Package recall is the NPC memory-recall component (#122, ADR-0011/0042): the
// production [agent.MemoryRecaller] the voice loop consults each turn to fill the
// Hot Context memory slot.
//
// Two paths, one contract (recall NEVER stalls the turn and NEVER errors):
//
//   - Speculative: during speech, the recaller subscribes to [voiceevent.STTPartial]
//     and, off the turn path, embeds the stabilized interim text and prefetches the
//     world-context ANN chunks (ADR-0011's campaign-scoped mode). At [Recaller.Recall]
//     time, if the final utterance matches the speculated query (normalized), the
//     prefetched vector and world chunks are reused and only the NPC-knowledge ANN
//     (target-agent-scoped, unknown during speech) runs — a single indexed query — so
//     memory injects at effectively zero added latency (a "hit").
//   - Inline: no usable speculation (mismatch, no partials, batch STT) falls back to
//     embedding the utterance and running BOTH ANN modes within a hard budget
//     (ADR-0042) inside the turn ctx (a "miss"). The recaller also subscribes to
//     [voiceevent.STTFinal] and starts the embed under its OWN context when the
//     final is published; Recall joins that call, so a turn that runs out of
//     budget no longer cancels the request (which aborted every cold model load).
//
// A slow or unavailable embeddings/DB path, or the budget elapsing, degrades to a
// zero [agent.Memory] ("skip", counted). A barge cancels the turn ctx, which
// cancels retrieval and yields zero Memory WITHOUT counting a skip — the turn is
// gone, nothing was wasted (ADR-0042). With no configured recaller the agent loop
// never constructs one, so the turn behaves exactly as before (AC6).
package recall

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/embeddings"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// Retriever is the ANN retrieval surface the recaller needs (#119, ADR-0011,
// #902): NPC-knowledge (participated-agent filter), world-context (campaign-wide
// speculative prefetch excluding recall_excluded, and per-agent world retrieval
// excluding recall_excluded and excluded_agent_ids), and the Stand-in's
// player-scoped memory (speaker filter, ADR-0066). *storage.Store satisfies it.
type Retriever interface {
	SearchChunksByAgent(ctx context.Context, campaignID, agentID uuid.UUID, query []float32, k int) ([]storage.ChunkMatch, error)
	SearchChunksBySpeaker(ctx context.Context, campaignID uuid.UUID, discordUserID string, query []float32, k int) ([]storage.ChunkMatch, error)
	SearchRecallWorldChunks(ctx context.Context, campaignID uuid.UUID, query []float32, k int) ([]storage.ChunkMatch, error)
	SearchRecallWorldChunksForAgent(ctx context.Context, campaignID, agentID uuid.UUID, query []float32, k int) ([]storage.ChunkMatch, error)
}

// Sessions is the narrow read the SPECULATIVE (bus) path needs (#487): resolve a
// stamped [voiceevent.STTPartial]'s SessionID to its Campaign, so a prefetch is
// scoped to the session the partial came from — never a global snapshot that
// could belong to a different concurrent session. *session.Registry satisfies it
// via Resolve. The per-turn [Recaller.Recall] path instead reads the Campaign
// from the run context's [session.Identity].
type Sessions interface {
	Resolve(sessionID uuid.UUID) (storage.VoiceSession, bool)
}

// Metrics records recall outcomes and how long each took (#122/#604, ADR-0032).
// *observe.PrometheusRecorder satisfies it; a nil Metrics is replaced with a no-op
// so call sites never check.
//
// The duration is the WHOLE Recall call, measured from entry — including the
// defensive early exits, which are the ones that must be visibly instant rather
// than silently slow. It exists to size the distance to the hard budget; taking it
// is a time.Since, so measurement never blocks the turn path (ADR-0042).
type Metrics interface {
	MemoryRecall(o observe.RecallOutcome, d time.Duration)
}

// Config tunes the recaller. Zero values take the package defaults.
type Config struct {
	// Budget is the hard inline-retrieval budget inside the turn ctx (ADR-0042):
	// embed + both ANN searches must finish within it or recall degrades to
	// no-memory. Default 500ms (GLYPHOXA_RECALL_BUDGET).
	Budget time.Duration
	// K is the number of chunks fetched per retrieval mode. Default 3.
	K int
}

const (
	// defaultBudget is the ceiling a turn waits for memory, not the usual cost: a
	// speculation hit returns in a millisecond or two. It was 250ms until the
	// 2026-11-20 production check, where one sentence took the CPU-only embeddings
	// node ~340ms to embed and so NO batch-STT turn ever recalled anything.
	defaultBudget = 500 * time.Millisecond
	defaultK      = 3

	// minSpeculateWords is the shortest normalized partial worth embedding: a one-
	// or two-word interim ("do you") carries no retrieval signal and would only
	// churn the provider.
	minSpeculateWords = 3
	// minEmbedInterval rate-limits speculative embeds so a fast partial stream does
	// not fire an embed per interim; the latest text is picked up on the next tick.
	minEmbedInterval = 200 * time.Millisecond
	// speculateTimeout bounds one off-path speculative embed+prefetch so a wedged
	// provider cannot pin the single speculator goroutine forever (it just misses
	// the chance to help; the inline path self-heals at the final).
	speculateTimeout = 5 * time.Second
	// warmTimeout bounds [Recaller.Warm]: generous, because pulling a model into
	// memory on a small CPU-only node is the slow case it exists for.
	warmTimeout = 2 * time.Minute
	// warmRetry spaces Warm's attempts while the embeddings server is not up yet.
	warmRetry = 15 * time.Second
	// cacheTTL bounds how long a speculated entry is served.
	cacheTTL = 2 * time.Minute
	// budgetWarnFraction is the share of the recall budget above which a
	// completed recall logs a WARN so operators see approaching-budget latency
	// before recalls start timing out and degrading to no-memory (#691).
	budgetWarnFraction = 0.75
	// maxPartialSpeculations bounds concurrent partial-transcript speculations
	// across all live sessions in the process (#691) so concurrent tables do not
	// starve each other while keeping load on the embeddings provider bounded.
	maxPartialSpeculations = 4
	// maxFinalSpeculations bounds concurrent final embeds across all sessions in
	// the process; past it a final is simply not speculated.
	maxFinalSpeculations = 4
)

func (c Config) withDefaults() Config {
	if c.Budget <= 0 {
		c.Budget = defaultBudget
	}
	if c.K <= 0 {
		c.K = defaultK
	}
	return c
}

// Recaller is the production [agent.MemoryRecaller]. Construct with [New]; it
// subscribes to the bus and starts one speculator goroutine at construction, both
// released by [Recaller.Close]. Safe for concurrent use.
type Recaller struct {
	embedder  embeddings.Provider
	retriever Retriever
	sessions  Sessions
	metrics   Metrics
	log       *slog.Logger
	budget    time.Duration
	k         int

	now   func() time.Time                                 // injected in tests; time.Now in production
	sleep func(ctx context.Context, d time.Duration) error // injected in tests; a ctx-aware timer in production

	// speculation state (see speculate.go)
	ctx         context.Context
	cancel      context.CancelFunc
	unsubscribe func()
	speculated  chan struct{} // buffered test notify: a speculation pass completed

	mailMu       sync.Mutex
	started      bool
	closed       bool
	mailSeq      uint64
	sessionSpecs map[string]*sessionSpec // per-session partial mailboxes (#691)

	partialSlots chan struct{}  // bounds concurrent partial speculations (#691)
	specWG       sync.WaitGroup // active per-session speculator goroutines, awaited by Close

	cacheMu sync.Mutex
	cache   map[uuid.UUID]specCache // per campaign
	flights map[uuid.UUID]*flight   // per campaign: the latest final's speculation, joined by Recall
	// specs tracks each campaign's in-flight partial speculation (at most one
	// per campaign), so concurrent sessions never overwrite each other and a
	// final joins or cancels only its own campaign's partial (#691, #700).
	specs map[uuid.UUID]*flight

	finalSlots chan struct{}  // bounds concurrent final speculations
	finals     sync.WaitGroup // their goroutines, awaited by Close
}

// New builds a Recaller wired to the embeddings provider, the ANN retriever, the
// session source (for the active Campaign), the process bus (for STTPartial
// speculation), and the metrics sink. It subscribes to the bus and launches the
// speculator goroutine immediately; call [Recaller.Close] on shutdown to release
// both.
func New(embedder embeddings.Provider, retriever Retriever, sessions Sessions, bus *voiceevent.Bus, metrics Metrics, log *slog.Logger, cfg Config) *Recaller {
	r := newRecaller(embedder, retriever, sessions, metrics, log, cfg)
	r.start(bus)
	return r
}

// newRecaller builds the Recaller struct with production seams but does NOT
// subscribe or start the goroutine — the split lets white-box tests inject the
// now/sleep clock seams BEFORE the speculator goroutine reads them (no data race),
// then call [Recaller.start]. Production goes through [New].
func newRecaller(embedder embeddings.Provider, retriever Retriever, sessions Sessions, metrics Metrics, log *slog.Logger, cfg Config) *Recaller {
	cfg = cfg.withDefaults()
	if log == nil {
		log = slog.Default()
	}
	if metrics == nil {
		metrics = discardMetrics{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Recaller{
		embedder:     embedder,
		retriever:    retriever,
		sessions:     sessions,
		metrics:      metrics,
		log:          log,
		budget:       cfg.Budget,
		k:            cfg.K,
		now:          time.Now,
		sleep:        sleepCtx,
		ctx:          ctx,
		cancel:       cancel,
		speculated:   make(chan struct{}, 16),
		sessionSpecs: make(map[string]*sessionSpec),
		partialSlots: make(chan struct{}, maxPartialSpeculations),
		cache:        make(map[uuid.UUID]specCache),
		flights:      make(map[uuid.UUID]*flight),
		specs:        make(map[uuid.UUID]*flight),
		finalSlots:   make(chan struct{}, maxFinalSpeculations),
	}
}

// start subscribes to the bus and enables per-session speculator goroutines.
// Called once by [New] (production) or a white-box test after seams are set.
func (r *Recaller) start(bus *voiceevent.Bus) {
	r.mailMu.Lock()
	r.started = true
	r.mailMu.Unlock()
	offPartial := voiceevent.On(bus, r.onPartial)
	offFinal := voiceevent.On(bus, r.onFinal)
	r.unsubscribe = func() { offPartial(); offFinal() }
}

// Warm loads the embeddings model before the first turn needs it. A cold local
// model takes seconds to load — far past the recall budget — and the first
// utterances of a session would otherwise all degrade to no-memory. It retries
// until it succeeds, warmTimeout passes or ctx ends, because the embeddings
// server commonly comes up after this process. Blocking: run it in a goroutine.
func (r *Recaller) Warm(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, warmTimeout)
	defer cancel()
	for {
		_, err := r.embedder.Embed(ctx, []string{"warm-up"})
		if err == nil {
			return
		}
		if r.sleep(ctx, warmRetry) != nil {
			r.log.Warn("memory recall: embeddings warm-up failed; the first turns may run without memory", "err", err)
			return
		}
	}
}

// sleepCtx blocks for d or until ctx is cancelled, returning ctx.Err() on cancel.
// A timer (not time.Sleep) so a cancelled ctx returns immediately.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Close unsubscribes from the bus and waits for all active per-session partial
// and final speculation goroutines to exit. Idempotent: unsubscribe and cancel
// are each no-ops on a second call.
func (r *Recaller) Close() {
	if r.unsubscribe != nil {
		r.unsubscribe()
	}
	r.mailMu.Lock()
	r.closed = true
	r.mailMu.Unlock()
	r.cancel()
	r.specWG.Wait()
	r.finals.Wait()
}

// Recall implements [agent.MemoryRecaller]. It returns the Hot Context memory for
// this turn, honoring the bounded-sync budget and degrading to a zero Memory
// rather than stalling. It never returns an error and never panics.
func (r *Recaller) Recall(ctx context.Context, agentID, utterance string) agent.Memory {
	// Wall-clock span of the whole call, recorded with every counted outcome (#604):
	// what the counter cannot say is how much of the budget a hit or miss
	// actually spent. Deliberately time.Now, not the injected r.now seam — that seam
	// is the speculator's fake clock, which only advances on sleep and would report
	// every recall as instantaneous.
	start := time.Now()

	aid, err := uuid.Parse(agentID)
	if err != nil {
		// Defensive, consistent with the chunker's posture: an unparseable agent id
		// is a wiring bug, not a turn failure — skip and move on.
		r.log.Warn("memory recall: unparseable agent id; skipping", "agent_id", agentID, "err", err)
		r.metrics.MemoryRecall(observe.RecallSkip, time.Since(start))
		return agent.Memory{}
	}
	id, ok := session.FromContext(ctx)
	if !ok {
		// No session Identity on the run context to scope retrieval — recall runs
		// during a live turn descended from the Manager's run context, so this is
		// defensive; count it as a skip.
		r.metrics.MemoryRecall(observe.RecallSkip, time.Since(start))
		return agent.Memory{}
	}
	campaignID := id.CampaignID

	ctx, cancel := context.WithTimeout(ctx, r.budget)
	defer cancel()
	if err := ctx.Err(); err != nil {
		// The turn ctx was already cancelled (a barge before recall even started):
		// yield nothing and count nothing.
		return r.degrade(ctx, campaignID, time.Since(start), err)
	}

	q, err := r.queryVector(ctx, campaignID, utterance)
	if err != nil {
		return r.degrade(ctx, campaignID, time.Since(start), err)
	}

	var world []storage.ChunkMatch
	switch {
	case q.hit && q.cached.worldOK && !hasExcludedAgent(q.cached.world, aid):
		// Full speculation hit with no chunks excluded for this NPC: reuse the
		// vector AND the prefetched world chunks at zero extra latency.
		world = q.cached.world
	case q.hit && q.cached.worldOK:
		// A prefetched world chunk is excluded for this specific NPC (#902):
		// re-query world chunks excluding this agent so we preserve a clean
		// top-k without leaking detached memory or shrinking below k.
		w, err := r.retriever.SearchRecallWorldChunksForAgent(ctx, campaignID, aid, q.vec, r.k)
		if err != nil {
			return r.degrade(ctx, campaignID, time.Since(start), fmt.Errorf("search world chunks for agent (hit, excluded chunk): %w", err))
		}
		world = w
	case q.hit:
		// The vector was cached but its world prefetch had failed (worldOK false):
		// reuse the vector (skip the embed) and fetch world inline within the budget,
		// so a hit never silently returns empty world.
		w, err := r.retriever.SearchRecallWorldChunksForAgent(ctx, campaignID, aid, q.vec, r.k)
		if err != nil {
			return r.degrade(ctx, campaignID, time.Since(start), fmt.Errorf("search world chunks (hit, prefetch had failed): %w", err))
		}
		world = w
	default:
		// Miss: the utterance was embedded inline; run BOTH modes under the budget.
		w, err := r.retriever.SearchRecallWorldChunksForAgent(ctx, campaignID, aid, q.vec, r.k)
		if err != nil {
			return r.degrade(ctx, campaignID, time.Since(start), fmt.Errorf("search world chunks: %w", err))
		}
		world = w
	}

	// NPC-knowledge is always run at Recall time: the target agent is unknown
	// during speech, so a hit still owes this one indexed, sub-ms query.
	personal, err := r.retriever.SearchChunksByAgent(ctx, campaignID, aid, q.vec, r.k)
	if err != nil {
		return r.degrade(ctx, campaignID, time.Since(start), fmt.Errorf("search agent chunks: %w", err))
	}

	// A chunk the NPC participated in can also land in the campaign-wide top-k;
	// drop it from World so a fact is never framed BOTH as personally witnessed and
	// as possibly-not-witnessed (ADR-0011). Personal wins.
	world = excludeByID(world, chunkIDSet(personal))

	r.recordCompleted(q.outcome(), campaignID, time.Since(start))
	return agent.Memory{
		Personal: chunkContents(personal),
		World:    chunkContents(world),
	}
}

// queryVec is the query vector of one turn and where it came from.
type queryVec struct {
	vec []float32
	// hit: vec was reused from a speculation (over partials, or the final's own
	// embed) rather than embedded by this call. cached is then that speculation,
	// including its prefetched world chunks.
	hit    bool
	cached specCache
	// joined marks a result that came from the final's own embed: it reuses the
	// vector like a hit, but the turn waited for it, so it is COUNTED as a miss —
	// "hit" stays the measure of speculation over partials (zero added latency).
	joined bool
}

// outcome is the counted outcome of a recall served from q.
func (q queryVec) outcome() observe.RecallOutcome {
	if q.hit && !q.joined {
		return observe.RecallHit
	}
	return observe.RecallMiss
}

// queryVector resolves the utterance's query vector for a turn in campaignID,
// cheapest source first: a speculation hit, the final's own embed in flight, or
// an inline embed. ctx carries the recall budget; an error is the cause to
// degrade with. Shared by [Recaller.Recall] and the Stand-in's
// [Recaller.ForSpeaker] recall, so both pay for at most one embed.
func (r *Recaller) queryVector(ctx context.Context, campaignID uuid.UUID, utterance string) (queryVec, error) {
	norm := normalize(utterance)
	// A speculation hit requires the SAME campaign the partial prefetched for
	// (#487): a cross-session partial that happened to normalize identically must
	// not serve another session's prefetched world chunks.
	if cached, ok := r.cacheLookup(norm, campaignID); ok {
		return queryVec{vec: cached.vec, hit: true, cached: cached}, nil
	}
	// The final's own speculation started when the final was published and is
	// usually still embedding: join it instead of embedding the same text again
	// behind it (one local model serves both calls in turn).
	if fl := r.flightFor(norm, campaignID); fl != nil {
		select {
		case <-fl.done:
			if fl.result.valid {
				return queryVec{vec: fl.result.vec, hit: true, cached: fl.result, joined: true}, nil
			}
		case <-ctx.Done():
			return queryVec{}, fmt.Errorf("embed utterance: %w", ctx.Err())
		}
	}
	// Miss: embed the utterance inline under the budget.
	vecs, err := r.embedder.Embed(ctx, []string{utterance})
	if err != nil {
		return queryVec{}, fmt.Errorf("embed utterance: %w", err)
	}
	if len(vecs) != 1 {
		return queryVec{}, fmt.Errorf("embed returned %d vectors, want 1", len(vecs))
	}
	return queryVec{vec: vecs[0]}, nil
}

// ForSpeaker returns the Stand-in's memory (ADR-0066): a recaller that serves
// ONLY the Transcript Chunks the player discordUserID spoke in, as Personal.
// World context and NPC knowledge are suppressed — a Stand-in may draw on what
// its player was part of and nothing else — so it never searches the Campaign
// and never hands out a speculation's prefetched world chunks. It shares this
// Recaller's speculation, budget and metrics. An empty discordUserID (a
// Character with no bound player) yields nil: no memory slot at all.
func (r *Recaller) ForSpeaker(discordUserID string) agent.MemoryRecaller {
	if discordUserID == "" {
		return nil
	}
	return speakerRecaller{r: r, discordUserID: discordUserID}
}

// speakerRecaller is the [agent.MemoryRecaller] behind [Recaller.ForSpeaker].
type speakerRecaller struct {
	r             *Recaller
	discordUserID string
}

// Recall implements [agent.MemoryRecaller] under the same contract as
// [Recaller.Recall]: bounded by the budget, never an error, zero Memory on
// degradation. The agentID is the Character's and is not consulted — the scope
// is the player, fixed at construction.
func (s speakerRecaller) Recall(ctx context.Context, _, utterance string) agent.Memory {
	r := s.r
	start := time.Now()

	id, ok := session.FromContext(ctx)
	if !ok {
		r.metrics.MemoryRecall(observe.RecallSkip, time.Since(start))
		return agent.Memory{}
	}

	ctx, cancel := context.WithTimeout(ctx, r.budget)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return r.degrade(ctx, id.CampaignID, time.Since(start), err)
	}

	q, err := r.queryVector(ctx, id.CampaignID, utterance)
	if err != nil {
		return r.degrade(ctx, id.CampaignID, time.Since(start), err)
	}
	personal, err := r.retriever.SearchChunksBySpeaker(ctx, id.CampaignID, s.discordUserID, q.vec, r.k)
	if err != nil {
		return r.degrade(ctx, id.CampaignID, time.Since(start), fmt.Errorf("search speaker chunks: %w", err))
	}

	r.recordCompleted(q.outcome(), id.CampaignID, time.Since(start))
	return agent.Memory{Personal: chunkContents(personal)}
}

// recordCompleted records a finished recall's metric and emits a structured
// WARN when elapsed reaches budgetWarnFraction (75%) of the recall budget so
// approaching-budget latency is visible before turns start timing out (#691).
func (r *Recaller) recordCompleted(outcome observe.RecallOutcome, campaignID uuid.UUID, elapsed time.Duration) {
	r.metrics.MemoryRecall(outcome, elapsed)
	if threshold := time.Duration(float64(r.budget) * budgetWarnFraction); threshold > 0 && elapsed >= threshold {
		r.log.Warn("memory recall approached budget",
			"campaign_id", campaignID,
			"outcome", outcome,
			"elapsed", elapsed.Round(time.Millisecond),
			"budget", r.budget)
	}
}

// degrade yields a zero Memory. A cancelled ctx is a barge (ADR-0042): silent,
// NOT counted — the turn is gone, nothing was wasted. Any other failure (budget
// elapsed, provider/DB error) logs a structured WARN and counts a skip (#691).
//
// elapsed is passed in rather than measured here: a skip's duration is meant to
// answer "did this burn the whole budget, or fail instantly?", and measuring after
// the Warn would fold the log write into that answer.
func (r *Recaller) degrade(ctx context.Context, campaignID uuid.UUID, elapsed time.Duration, cause error) agent.Memory {
	if errors.Is(ctx.Err(), context.Canceled) {
		return agent.Memory{}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(cause, context.DeadlineExceeded) {
		r.log.Warn("memory recall skipped: budget exceeded",
			"campaign_id", campaignID,
			"elapsed", elapsed.Round(time.Millisecond),
			"budget", r.budget,
			"err", cause)
	} else {
		r.log.Warn("memory recall degraded to no-memory",
			"campaign_id", campaignID,
			"elapsed", elapsed.Round(time.Millisecond),
			"budget", r.budget,
			"err", cause)
	}
	r.metrics.MemoryRecall(observe.RecallSkip, elapsed)
	return agent.Memory{}
}

// chunkContents projects ANN matches to their chunk contents in rank order
// (nearest first). Tolerant of fewer than k results (the HNSW post-filter can
// return fewer — normal, ADR-0011).
func chunkContents(matches []storage.ChunkMatch) []string {
	if len(matches) == 0 {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m.Chunk.Content)
	}
	return out
}

// chunkIDSet collects the chunk ids of a match set.
func chunkIDSet(matches []storage.ChunkMatch) map[uuid.UUID]bool {
	if len(matches) == 0 {
		return nil
	}
	s := make(map[uuid.UUID]bool, len(matches))
	for _, m := range matches {
		s[m.Chunk.ID] = true
	}
	return s
}

// hasExcludedAgent reports whether any match in matches lists agentID in its
// ExcludedAgentIDs (#902).
func hasExcludedAgent(matches []storage.ChunkMatch, agentID uuid.UUID) bool {
	for _, m := range matches {
		if slices.Contains(m.Chunk.ExcludedAgentIDs, agentID) {
			return true
		}
	}
	return false
}

// excludeByID returns the matches whose chunk id is not in exclude, preserving
// order. It allocates a fresh slice so the cached prefetch slice is never mutated.
func excludeByID(matches []storage.ChunkMatch, exclude map[uuid.UUID]bool) []storage.ChunkMatch {
	if len(matches) == 0 || len(exclude) == 0 {
		return matches
	}
	out := make([]storage.ChunkMatch, 0, len(matches))
	for _, m := range matches {
		if !exclude[m.Chunk.ID] {
			out = append(out, m)
		}
	}
	return out
}

// discardMetrics is the no-op Metrics used when none is configured.
type discardMetrics struct{}

func (discardMetrics) MemoryRecall(observe.RecallOutcome, time.Duration) {}

// Static assertion that Recaller is a MemoryRecaller.
var _ agent.MemoryRecaller = (*Recaller)(nil)

package recall

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// specCache holds one campaign's speculated utterance (latest only): the
// normalized query text, the embedded vector, and the world-context chunks
// prefetched with that vector. A Recall whose normalized final matches norm reuses
// vec (skipping the inline embed) and, when worldOK, the prefetched world chunks —
// the "hit" path. worldOK is false when the vector embedded but the world prefetch
// failed, so a hit knows to fetch world inline rather than return empty. Guarded by
// cacheMu.
type specCache struct {
	norm string
	// campaignID scopes the entry to the session the partial came from (#487): a
	// Recall in a DIFFERENT campaign that normalizes to the same text must miss, so
	// it never serves another concurrent session's prefetched world chunks.
	campaignID uuid.UUID
	vec        []float32
	world      []storage.ChunkMatch
	worldOK    bool
	valid      bool
	// at is when the entry was stored; an entry older than [cacheTTL] is not
	// served (the same words said again minutes later get a fresh retrieval).
	at time.Time
}

// sessionSpec holds one streaming-STT session's partial-speculation state (#691).
// Giving each session its own 1-slot latest-wins mailbox, rate-limit window,
// and on-demand drainer goroutine prevents concurrent sessions from overwriting
// or starving one another, while exiting the drainer as soon as the mailbox is
// empty avoids leaking idle goroutines for ended sessions.
type sessionSpec struct {
	sessionID string

	// Mailbox and lifecycle fields guarded by Recaller.mailMu.
	pending      string
	pendingSeq   uint64
	hasPending   bool
	lastFinalSeq uint64
	running      bool
	lastActivity time.Time

	// Rate-limit / dedup state owned exclusively by this session's single
	// active runSessionSpec goroutine (running == true enforces single-flight
	// per session, so no mutex is needed while running).
	lastEmbedNorm string
	lastEmbedAt   time.Time
}

// sessionSpecLocked returns sessionID's sessionSpec, creating one if absent and
// sweeping idle entries older than cacheTTL. Caller holds r.mailMu.
func (r *Recaller) sessionSpecLocked(sessionID string, wallNow time.Time) *sessionSpec {
	for id, st := range r.sessionSpecs {
		if id != sessionID && !st.running && !st.hasPending && wallNow.Sub(st.lastActivity) > cacheTTL {
			delete(r.sessionSpecs, id)
		}
	}
	st, ok := r.sessionSpecs[sessionID]
	if !ok {
		st = &sessionSpec{sessionID: sessionID}
		r.sessionSpecs[sessionID] = st
	}
	st.lastActivity = wallNow
	return st
}

// onPartial is the bus callback for [voiceevent.STTPartial]. The bus delivers
// synchronously and callbacks MUST NOT block (relay/chunker precedent), so it
// only stows the latest text in this session's 1-slot latest-wins mailbox and
// launches its on-demand drainer if not already running; all embedding and
// retrieval happens off the bus callback (#691).
func (r *Recaller) onPartial(p voiceevent.STTPartial) {
	wallNow := time.Now()
	r.mailMu.Lock()
	defer r.mailMu.Unlock()
	if r.closed {
		return
	}
	s := r.sessionSpecLocked(p.SessionID, wallNow)
	r.mailSeq++
	s.pending = p.Text
	s.pendingSeq = r.mailSeq
	s.hasPending = true
	if r.started && !s.running {
		s.running = true
		r.specWG.Add(1)
		go r.runSessionSpec(s)
	}
}

// flight is one embed-and-prefetch of a FINAL or PARTIAL utterance, started off
// the turn path. Recall joins the flight rather than embedding the same text a
// second time behind it; done is closed when the result is in the cache, or
// will never be.
type flight struct {
	norm string
	done chan struct{}
	// campaignID, cancel, and started are set on a SPECULATIVE flight (a
	// partial's embed, tracked in Recaller.specs[campaignID]): the campaign
	// scopes which final may join or preempt it, cancel is how a final of a
	// different text (or a final arriving before partialSlots is acquired)
	// preempts it, and started (guarded by cacheMu) records that the partial
	// holds a partialSlots permit so finalPreempts never promotes an unstarted
	// partial that would block a final behind other sessions' partials (#691, #700).
	campaignID uuid.UUID
	cancel     context.CancelFunc
	started    bool
	// result is the flight's own outcome, valid once done is closed (result.valid
	// false = the embed failed). Recall reads it from here, not from the cache: a
	// later final of the same campaign may have replaced the cache slot meanwhile.
	result specCache
}

// onFinal is the bus callback for [voiceevent.STTFinal]. Finals do not wait for
// partial speculation: each gets its own goroutine (bounded by finalSlots), so
// one table's chatter cannot queue ahead of another turn's recall. Like
// onPartial it must not block.
func (r *Recaller) onFinal(f voiceevent.STTFinal) {
	r.finalArrived(f.SessionID)
	norm := normalize(f.Text)
	if norm == "" {
		return
	}
	sid, err := uuid.Parse(f.SessionID)
	if err != nil {
		return // nothing to scope a prefetch to; Recall embeds inline
	}
	vs, ok := r.sessions.Resolve(sid)
	if !ok {
		return
	}
	campaignID := vs.CampaignID
	if r.finalPreempts(norm, campaignID) {
		return // the partials already speculated (or are speculating) this exact text
	}
	select {
	case r.finalSlots <- struct{}{}:
	default:
		return // saturated: Recall embeds inline, as it did before finals speculated
	}
	r.mailMu.Lock()
	if r.closed {
		r.mailMu.Unlock()
		<-r.finalSlots
		return
	}
	r.finals.Add(1)
	r.mailMu.Unlock()

	fl := &flight{norm: norm, done: make(chan struct{})}
	r.cacheMu.Lock()
	r.flights[campaignID] = fl
	r.cacheMu.Unlock()

	go func() {
		defer r.finals.Done()
		defer func() { <-r.finalSlots }()
		defer close(fl.done)
		fl.result = r.embedAndCache(r.ctx, f.Text, norm, campaignID)
	}()
}

// finalPreempts settles a final against its campaign's partial speculation
// (#700) and reports whether the final needs no embed of its own:
//
//   - the cache already holds this exact text: nothing to do;
//   - the in-flight partial speculation of this campaign is for this exact text:
//     it becomes the campaign's flight, so Recall joins it instead of embedding
//     it again;
//   - the in-flight partial speculation of this campaign is for another text (an
//     earlier partial): it is cancelled, freeing the slot for the final's own
//     embed.
//
// One critical section, so a speculation finishing between the cache check and
// the in-flight check cannot be missed by both.
func (r *Recaller) finalPreempts(norm string, campaignID uuid.UUID) bool {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if c := r.cache[campaignID]; c.valid && c.norm == norm && time.Since(c.at) <= cacheTTL {
		return true
	}
	sp := r.specs[campaignID]
	if sp == nil {
		return false
	}
	delete(r.specs, campaignID)
	if sp.norm == norm && sp.started {
		r.flights[campaignID] = sp
		return true
	}
	sp.cancel()
	return false
}

// flightFor returns the campaign's in-flight final speculation when it is for
// exactly this query.
func (r *Recaller) flightFor(norm string, campaignID uuid.UUID) *flight {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if fl := r.flights[campaignID]; fl != nil && fl.norm == norm {
		return fl
	}
	return nil
}

// finalArrived ends this session's speculation over partials (#700): once the
// final text is known, a partial of that utterance can no longer help. Only
// THIS session's waiting partial is dropped and stamped, so another concurrent
// session's partial is never affected (#691).
func (r *Recaller) finalArrived(sessionID string) {
	wallNow := time.Now()
	r.mailMu.Lock()
	defer r.mailMu.Unlock()
	s := r.sessionSpecLocked(sessionID, wallNow)
	r.mailSeq++
	s.lastFinalSeq = r.mailSeq
	s.hasPending = false
}

// supersededByFinal reports whether a partial taken from sessionID's mailbox at
// seq predates the latest final of that same session.
func (r *Recaller) supersededByFinal(sessionID string, seq uint64) bool {
	r.mailMu.Lock()
	defer r.mailMu.Unlock()
	s := r.sessionSpecs[sessionID]
	return s != nil && seq < s.lastFinalSeq
}

// takeSessionPending drains one session's latest-wins mailbox.
func (r *Recaller) takeSessionPending(s *sessionSpec) (text string, seq uint64, ok bool) {
	r.mailMu.Lock()
	defer r.mailMu.Unlock()
	if !s.hasPending {
		return "", 0, false
	}
	s.hasPending = false
	return s.pending, s.pendingSeq, true
}

// takePendingFor drains sessionID's latest-wins mailbox directly (used by
// white-box mailbox tests before start is called).
func (r *Recaller) takePendingFor(sessionID string) (text string, seq uint64, ok bool) {
	r.mailMu.Lock()
	defer r.mailMu.Unlock()
	s := r.sessionSpecs[sessionID]
	if s == nil || !s.hasPending {
		return "", 0, false
	}
	s.hasPending = false
	return s.pending, s.pendingSeq, true
}

// runSessionSpec drains one session's partial mailbox until it is empty (or the
// recaller closes), then clears s.running and exits so ended sessions keep zero
// idle goroutines (#691).
func (r *Recaller) runSessionSpec(s *sessionSpec) {
	defer r.specWG.Done()
	for {
		if r.ctx.Err() != nil {
			r.mailMu.Lock()
			s.running = false
			s.lastActivity = time.Now()
			r.mailMu.Unlock()
			return
		}
		text, seq, ok := r.takeSessionPending(s)
		if !ok {
			r.mailMu.Lock()
			if !s.hasPending || r.ctx.Err() != nil {
				s.running = false
				s.lastActivity = time.Now()
				r.mailMu.Unlock()
				return
			}
			r.mailMu.Unlock()
			continue
		}
		r.drainSessionSpec(s, text, seq)
		// Notify a white-box test that one pass completed (non-blocking).
		select {
		case r.speculated <- struct{}{}:
		default:
		}
	}
}

// drainSessionSpec speculates on one session's latest pending text, honoring
// that session's embed rate limit WITHOUT dropping the candidate: when
// [maybeSpeculateSession] reports the interval has not elapsed, it waits out
// the remainder and retries on the latest text for this session.
func (r *Recaller) drainSessionSpec(s *sessionSpec, text string, seq uint64) {
	for {
		wait := r.maybeSpeculateSession(s, text, seq)
		if wait <= 0 {
			return
		}
		if err := r.sleep(r.ctx, wait); err != nil {
			return // Close cancelled the recaller
		}
		if newer, newSeq, ok := r.takeSessionPending(s); ok {
			text, seq = newer, newSeq
		}
	}
}

// maybeSpeculateSession embeds text and prefetches its world-context chunks for
// session s when the text is worth it: ends a sentence, has at least
// [minSpeculateWords] words, and changed since this session's last embed. It
// returns 0 when the pass is done, or a positive duration when this session's
// [minEmbedInterval] has not elapsed yet. Concurrent partial embeds across all
// sessions are bounded by r.partialSlots (#691).
func (r *Recaller) maybeSpeculateSession(s *sessionSpec, text string, seq uint64) time.Duration {
	if r.supersededByFinal(s.sessionID, seq) {
		return 0 // the utterance's final is already known; nothing can use this
	}
	if !endsSentence(text) {
		return 0 // a mid-sentence prefix cannot equal the final (#700)
	}
	norm := normalize(text)
	if wordCount(norm) < minSpeculateWords {
		return 0 // no retrieval signal in a one/two-word interim
	}
	if norm == s.lastEmbedNorm {
		return 0 // unchanged since this session's last embed
	}
	now := r.now()
	if !s.lastEmbedAt.IsZero() {
		if since := now.Sub(s.lastEmbedAt); since < minEmbedInterval {
			return minEmbedInterval - since // defer, do not drop (finding 2)
		}
	}
	// Resolve the Campaign from the partial's OWN session (#487): an empty or
	// unparsable SessionID (a pre-stamp / session-local straggler), or a session
	// the registry no longer resolves, has nothing to scope the prefetch to.
	sid, err := uuid.Parse(s.sessionID)
	if err != nil {
		return 0
	}
	vs, ok := r.sessions.Resolve(sid)
	if !ok {
		return 0
	}
	campaignID := vs.CampaignID

	// Re-check before registering so a final that arrived during Resolve does
	// not race ahead of our registration.
	if r.supersededByFinal(s.sessionID, seq) {
		return 0
	}

	// Register this speculation in r.specs[campaignID] BEFORE acquiring a
	// partialSlots permit so a final for this campaign can join or cancel it
	// immediately even while waiting for a permit (#700).
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	fl := &flight{norm: norm, done: make(chan struct{}), campaignID: campaignID, cancel: cancel}
	r.cacheMu.Lock()
	if prev := r.specs[campaignID]; prev != nil {
		prev.cancel()
	}
	r.specs[campaignID] = fl
	r.cacheMu.Unlock()
	defer func() {
		r.cacheMu.Lock()
		if r.specs[campaignID] == fl {
			delete(r.specs, campaignID)
		}
		r.cacheMu.Unlock()
		close(fl.done)
	}()

	select {
	case r.partialSlots <- struct{}{}:
		defer func() { <-r.partialSlots }()
	case <-ctx.Done():
		return 0
	}

	// Atomically check cancellation and mark started under cacheMu so
	// finalPreempts either sees started==false and cancels us (letting onFinal
	// take finalSlots immediately) or sees started==true and promotes our active
	// embed (#691).
	r.cacheMu.Lock()
	if ctx.Err() != nil {
		if r.specs[campaignID] == fl {
			delete(r.specs, campaignID)
		}
		r.cacheMu.Unlock()
		return 0
	}
	fl.started = true
	r.cacheMu.Unlock()

	// Commit to this attempt BEFORE the call so a failing/hung provider is not
	// hammered and the same text is not re-embedded on the next tick.
	s.lastEmbedNorm = norm
	s.lastEmbedAt = now

	fl.result = r.embedAndCache(ctx, text, norm, campaignID)
	return 0
}

// embedAndCache embeds text and prefetches its world-context chunks off the turn
// path, replacing the campaign's cache slot on success. It returns the stored
// entry (valid false when the embed failed).
func (r *Recaller) embedAndCache(ctx context.Context, text, norm string, campaignID uuid.UUID) specCache {
	ctx, cancel := context.WithTimeout(ctx, speculateTimeout)
	defer cancel()

	vecs, err := r.embedder.Embed(ctx, []string{text})
	if errors.Is(err, context.Canceled) {
		// Preempted by a final (or the recaller is closing): not a failure, and
		// logging it would print the #700 warning for every turn.
		return specCache{}
	}
	if err != nil || len(vecs) != 1 {
		r.log.Warn("memory speculation: embed failed; will retry on the next utterance", "err", err)
		return specCache{}
	}
	// Prefetch world context with the vector. A failure still caches the vector
	// (worldOK false) so a later hit skips the (expensive) embed and fetches world
	// inline, rather than silently returning empty world.
	world, err := r.retriever.SearchRecallWorldChunks(ctx, campaignID, vecs[0], r.k)
	if errors.Is(ctx.Err(), context.Canceled) {
		// Preempted while the search ran (or just after): the text is stale, so it
		// must not take the campaign's cache slot, and it is no failed prefetch.
		return specCache{}
	}
	worldOK := err == nil
	if err != nil {
		r.log.Warn("memory speculation: world prefetch failed; caching vector only", "err", err)
		world = nil
	}
	return r.storeCache(norm, campaignID, vecs[0], world, worldOK)
}

// storeCache replaces the campaign's speculated entry (latest utterance only).
// One slot per campaign (#487): concurrent sessions neither serve nor evict each
// other's prefetch. The map is bounded by the campaigns live in this process;
// entries past their TTL are dropped here so an ended session's slot goes too.
func (r *Recaller) storeCache(norm string, campaignID uuid.UUID, vec []float32, world []storage.ChunkMatch, worldOK bool) specCache {
	now := time.Now()
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	for id, c := range r.cache {
		if now.Sub(c.at) > cacheTTL {
			delete(r.cache, id)
		}
	}
	c := specCache{norm: norm, campaignID: campaignID, vec: vec, world: world, worldOK: worldOK, valid: true, at: now}
	r.cache[campaignID] = c
	return c
}

// cacheLookup returns the campaign's cached entry when it is fresh and norm
// matches the speculated query, and whether it was a hit.
func (r *Recaller) cacheLookup(norm string, campaignID uuid.UUID) (specCache, bool) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if c := r.cache[campaignID]; c.valid && c.norm == norm && time.Since(c.at) <= cacheTTL {
		return c, true
	}
	return specCache{}, false
}

// endsSentence reports whether a RAW partial ends in sentence punctuation. Checked
// before [normalize] strips it. Partials are growing prefixes of the utterance
// (about one a second on Scribe v2 Realtime), and in the live traces behind #700
// the only ones that ever equalled the final were those that already closed a
// sentence — so every other one is an embed the final can never reuse.
func endsSentence(text string) bool {
	t := strings.TrimSpace(text)
	return strings.HasSuffix(t, ".") || strings.HasSuffix(t, "?") ||
		strings.HasSuffix(t, "!") || strings.HasSuffix(t, "…")
}

// wordCount counts whitespace-separated tokens in an already-normalized string.
func wordCount(s string) int { return len(strings.Fields(s)) }

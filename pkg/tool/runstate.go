package tool

import (
	"context"
	"sync"
)

// runStateKey is the ctx key of one loop run's [runState].
type runStateKey struct{}

// runState is the state one [Loop.Run] / [Loop.RunStream] shares between its
// rounds and the Tools it executes (ADR-0071): per-Tool call claims (the "at
// most N calls per run" cap) and the untrusted-content taint.
//
// It rides the ctx rather than the Loop because a Loop is built once per Agent
// and reused by every turn, concurrently for different turns; the ctx is the
// only per-run value both the loop and a Tool handler see.
type runState struct {
	mu        sync.Mutex
	claims    map[string]int
	untrusted bool
}

// withRunState returns ctx carrying a fresh [runState], or ctx unchanged when it
// already carries one. [Loop.Run] and [Loop.RunStream] call it first thing, so
// RunStream's non-streaming fallback (which calls Run) shares ONE state rather
// than resetting the caps halfway.
func withRunState(ctx context.Context) context.Context {
	if _, ok := ctx.Value(runStateKey{}).(*runState); ok {
		return ctx
	}
	return context.WithValue(ctx, runStateKey{}, &runState{claims: map[string]int{}})
}

func runStateFrom(ctx context.Context) *runState {
	rs, _ := ctx.Value(runStateKey{}).(*runState)
	return rs
}

// claimPerRun takes one of name's max call slots in this run and reports
// whether one was left. A Tool whose every call is slow, paid or both
// (web_search) claims before doing anything, so a model that calls it again in
// a later round of the same run is told no instead of waiting and paying twice.
//
// A ctx without run state (a Tool executed outside a Loop: a unit test, a bench
// harness) has nothing to count against, so the claim succeeds.
func claimPerRun(ctx context.Context, name string, max int) bool {
	rs := runStateFrom(ctx)
	if rs == nil {
		return true
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.claims[name] >= max {
		return false
	}
	rs.claims[name]++
	return true
}

// markUntrusted records that this run now holds content the platform did not
// write and cannot vouch for (a web_search result). From then on the loop
// refuses [ProposalMediated] Tools and stops promoting pseudo-XML tool calls
// for the rest of the run (see [runUntrusted]). No-op without run state.
func markUntrusted(ctx context.Context) {
	if rs := runStateFrom(ctx); rs != nil {
		rs.mu.Lock()
		rs.untrusted = true
		rs.mu.Unlock()
	}
}

// runUntrusted reports whether [markUntrusted] was called in this run. It is
// the deterministic half of the prompt-injection containment (ADR-0071): the
// sanitiser strips tool-call markup from web text, but a model can still be
// talked into re-emitting it, so after a web result nothing the model says can
// file a Knowledge Proposal or be promoted from text to a real call.
func runUntrusted(ctx context.Context) bool {
	rs := runStateFrom(ctx)
	if rs == nil {
		return false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.untrusted
}

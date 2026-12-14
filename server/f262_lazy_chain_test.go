package server

// F262/R317 — the breaker failover read the task's chain on EVERY LLM call.
//
// F251 wired the hook as
//
//	failover: func(sel taskLLMSelection) (taskLLMSelection, bool) {
//	    return r.s.circuitFailover(sel, r.chainState())   // ← evaluated eagerly
//	}
//
// so chainState() — a GetTask, i.e. the task row plus hydrateTaskContext's three
// queries — ran as an ARGUMENT on every call, before circuitFailover could look at
// the breaker at all. The doc comment in llm_circuit.go claimed "no DB call on the
// decision path"; the wiring made that untrue, and the cost was paid on the ~100%
// of calls whose profile is perfectly healthy and needs no chain.
//
// RED before the fix: the lookup runs even with the breaker closed.
// GREEN after: it does not run at all until the breaker is actually open.
//
// ④ is the cost assertion, ⑤ is the compatibility assertion: a closed breaker must
// not call it, an open one must still fail over to the next healthy chain member.

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
)

// TestF262ClosedBreakerSkipsChainLookup is ④ RED/GREEN.
func TestF262ClosedBreakerSkipsChainLookup(t *testing.T) {
	s := circuitTestServer(2, time.Minute) // gate enabled, nothing tripped → closed
	var lookups atomic.Int32

	_, ok := s.circuitFailover(taskLLMSelection{profileID: 1}, func() taskLLMState {
		lookups.Add(1)
		return taskLLMState{ProfileIDs: []int64{1, 2}}
	})

	if ok {
		t.Fatal("a healthy profile must not fail over")
	}
	if n := lookups.Load(); n != 0 {
		t.Fatalf("R317: the chain lookup ran %d times while the breaker was CLOSED, want 0 — "+
			"chainState() is a 4-query GetTask, so this is 3+ SQL round-trips per LLM call", n)
	}
}

// TestF262OpenBreakerStillFailsOver is ⑤: laziness must not break the failover.
func TestF262OpenBreakerStillFailsOver(t *testing.T) {
	s := circuitTestServer(2, time.Minute)
	s.llmHealth.Trip(1, "status 502", false)
	s.llmHealth.Trip(1, "status 502", false)
	if !s.llmHealth.IsOpen(1) {
		t.Fatal("setup: profile 1 should be open")
	}
	s.provByProfile[2] = &provEntry{prov: stubNoopProvider{}, cfg: agent.Config{}}
	var lookups atomic.Int32

	next, ok := s.circuitFailover(taskLLMSelection{profileID: 1}, func() taskLLMState {
		lookups.Add(1)
		return taskLLMState{ProfileIDs: []int64{1, 2}}
	})

	if !ok {
		t.Fatal("an open breaker must still fail over to the next chain member")
	}
	if next.profileID != 2 || next.borrowed {
		t.Fatalf("got profile=%d borrowed=%v, want 2/false", next.profileID, next.borrowed)
	}
	if n := lookups.Load(); n != 1 {
		t.Fatalf("chain lookup ran %d times for one failover, want exactly 1", n)
	}
}

// TestF262NilChainLookupIsSafe pins the defensive shape: a nil lookup (tests, and
// any caller with no chain source) must not panic — it degrades to the zero state,
// exactly like an unreadable task.
func TestF262NilChainLookupIsSafe(t *testing.T) {
	s := circuitTestServer(2, time.Minute)
	s.llmHealth.Trip(1, "status 502", false)
	s.llmHealth.Trip(1, "status 502", false)
	_, ok := s.circuitFailover(taskLLMSelection{profileID: 1}, nil)
	if ok {
		t.Fatal("no chain and no borrowable candidate → no failover")
	}
}
